package giftcards

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// DeliveryStep runs one provider call of a delivery (one email, one WhatsApp
// message) at most once per confirmed success: a retry skips the steps that
// already went out, and a worker that lost its claim sends nothing.
type DeliveryStep func(name string, send func() error) error

// Dispatcher sends one order through one channel (implemented by api).
type Dispatcher interface {
	Deliver(ctx context.Context, rid int, channel string, o *Order, step DeliveryStep) error
}

const maxDeliveryAttempts = 5

var errDeliveryLost = errors.New("el envío ya no está reservado por este proceso")

// QueueDelivery adds a (re)send job; the worker picks it up.
func (s *Service) QueueDelivery(ctx context.Context, rid int, orderID int64, channel, actor string) error {
	if channel != "email" && channel != "whatsapp" {
		return ErrInvalid
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	res, err := s.DB.ExecContext(ctx, s.nq(`INSERT INTO gift_card_deliveries (order_id, channel) SELECT id, ? FROM gift_card_orders
		WHERE id = ? AND restaurant_id = ? AND status = 'paid'`, `INSERT INTO gift_card_deliveries (order_id, channel) SELECT id, CAST(? AS varchar) FROM gift_card_orders
		WHERE id = ? AND restaurant_id = ? AND status = 'paid'`), channel, orderID, rid)
	if err := affected(res, err); err != nil {
		return err
	}
	s.LogEvent(ctx, s.DB, nil, &orderID, "resend_"+channel, actor, "")
	return nil
}

// claimEnd is when a claim taken now can be recovered by another worker: 5
// minutes, as whatsappOutboxLockTTL; every step renews it. On PG the latest of
// both readings, so a clock change never shortens it.
func (s *Service) claimEnd() string {
	if s.pg() {
		return "GREATEST(" + s.now() + " + INTERVAL '5 minutes', (date_trunc('second', statement_timestamp()) + INTERVAL '5 minutes') AT TIME ZONE 'Europe/Madrid')"
	}
	return "NOW() + INTERVAL 5 MINUTE"
}

// claimDelivery reserves a due row before sending it: of several workers, only
// one matches attempts. A claimed row is 'pending' with next_attempt_at in the
// future, which versions without claims skip too (a backoff is 'retrying').
// deploy/bluegreen/comun.sh (a_medias) reads the same state.
// Coordination id: gift_cards_v1.claim
func (s *Service) claimDelivery(ctx context.Context, id int64, attempts int) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	return affected(s.DB.ExecContext(ctx, s.q("UPDATE gift_card_deliveries SET status = 'pending', attempts = attempts + 1, next_attempt_at = "+s.claimEnd()+
		" WHERE id = ? AND attempts = ? AND status IN ('pending','retrying') AND next_attempt_at <= "+s.now()), id, attempts))
}

// deliveryStep renews the claim, skips the step if it already went out and
// records it once the provider accepts it. attempts identifies the claim.
func (s *Service) deliveryStep(ctx context.Context, id, orderID int64, attempts int, name string, send func() error) error {
	key := fmt.Sprintf("%d:%s", id, name)
	dbctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := s.DB.ExecContext(dbctx, s.q("UPDATE gift_card_deliveries SET next_attempt_at = "+s.claimEnd()+" WHERE id = ? AND attempts = ? AND status = 'pending'"), id, attempts); err != nil {
		return err
	}
	// Ownership is read back: MySQL reports 0 rows when the value did not change.
	var owned, done int
	if err := s.DB.QueryRowContext(dbctx, s.q(`SELECT (SELECT COUNT(*) FROM gift_card_deliveries WHERE id = ? AND attempts = ? AND status = 'pending'),
		(SELECT COUNT(*) FROM gift_card_events WHERE order_id = ? AND type = 'delivery_step' AND actor = ?)`), id, attempts, orderID, key).Scan(&owned, &done); err != nil {
		return err
	}
	if owned == 0 {
		return errDeliveryLost
	}
	if done > 0 {
		return nil
	}
	if err := send(); err != nil {
		return err
	}
	ectx, ecancel := withTimeout(context.WithoutCancel(ctx))
	defer ecancel()
	s.LogEvent(ectx, s.DB, nil, &orderID, "delivery_step", key, "")
	return nil
}

// ProcessDeliveries runs one pass of the queue with exponential backoff. Each
// row is claimed right before it is sent, so concurrent passes never share one.
func (s *Service) ProcessDeliveries(ctx context.Context, d Dispatcher) {
	qctx, cancel := withTimeout(ctx)
	rows, err := s.DB.QueryContext(qctx, `SELECT d.id, d.order_id, d.channel, d.attempts, o.restaurant_id FROM gift_card_deliveries d
		JOIN gift_card_orders o ON o.id = d.order_id WHERE d.status IN ('pending','retrying') AND d.next_attempt_at <= `+s.now()+` ORDER BY d.id LIMIT 20`)
	if err != nil {
		cancel()
		logf("deliveries query: %v", err)
		return
	}
	type job struct {
		id, orderID   int64
		channel       string
		attempts, rid int
	}
	var jobs []job
	for rows.Next() {
		var j job
		if rows.Scan(&j.id, &j.orderID, &j.channel, &j.attempts, &j.rid) == nil {
			jobs = append(jobs, j)
		}
	}
	rows.Close()
	cancel()
	for _, j := range jobs {
		if err := s.claimDelivery(ctx, j.id, j.attempts); err != nil {
			if !errors.Is(err, ErrNotFound) {
				logf("delivery_claim order=%d channel=%s err=%v", j.orderID, j.channel, err)
			}
			continue
		}
		// Claimed: finish and record it even if the caller's ctx ends.
		jctx := context.WithoutCancel(ctx)
		err := errors.New("envío interrumpido")
		if j.attempts < maxDeliveryAttempts {
			var o *Order
			if o, err = s.OrderBy(jctx, j.rid, "id", j.orderID); err == nil {
				sctx, scancel := context.WithTimeout(jctx, 60*time.Second)
				err = d.Deliver(sctx, j.rid, j.channel, o, func(name string, send func() error) error {
					return s.deliveryStep(sctx, j.id, j.orderID, j.attempts+1, name, send)
				})
				scancel()
			}
		}
		uctx, ucancel := withTimeout(jctx)
		var uerr error
		if err == nil {
			_, uerr = s.DB.ExecContext(uctx, s.q("UPDATE gift_card_deliveries SET status = 'sent', sent_at = "+s.now()+", last_error = '' WHERE id = ?"), j.id)
			logf("delivery_sent order=%d channel=%s", j.orderID, j.channel)
		} else {
			status := "retrying"
			if j.attempts+1 >= maxDeliveryAttempts {
				status = "failed"
			}
			backoff := time.Duration(1<<uint(j.attempts)) * time.Minute
			_, uerr = s.DB.ExecContext(uctx, s.q("UPDATE gift_card_deliveries SET status = ?, last_error = ?, next_attempt_at = ? WHERE id = ? AND attempts = ? AND status = 'pending'"),
				status, clip(err.Error(), 500), s.wallArg(time.Now().Add(backoff)), j.id, j.attempts+1)
			logf("delivery_%s order=%d channel=%s err=%v", status, j.orderID, j.channel, err)
		}
		if uerr != nil {
			logf("delivery_record order=%d channel=%s err=%v", j.orderID, j.channel, uerr)
		}
		ucancel()
	}
}

// RunDeliveryWorker polls the queue until ctx ends.
func (s *Service) RunDeliveryWorker(ctx context.Context, d Dispatcher, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		s.ProcessDeliveries(ctx, d)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
