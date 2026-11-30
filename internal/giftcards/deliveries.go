package giftcards

import (
	"context"
	"time"
)

// Dispatcher sends one order through one channel (implemented by api).
type Dispatcher interface {
	Deliver(ctx context.Context, rid int, channel string, o *Order) error
}

const maxDeliveryAttempts = 5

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

// ProcessDeliveries runs one pass of the queue with exponential backoff.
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
		o, err := s.OrderBy(ctx, j.rid, "id", j.orderID)
		if err == nil {
			sctx, scancel := context.WithTimeout(ctx, 60*time.Second)
			err = d.Deliver(sctx, j.rid, j.channel, o)
			scancel()
		}
		uctx, ucancel := withTimeout(ctx)
		if err == nil {
			_, _ = s.DB.ExecContext(uctx, s.q("UPDATE gift_card_deliveries SET status = 'sent', attempts = attempts + 1, sent_at = "+s.now()+", last_error = '' WHERE id = ?"), j.id)
			logf("delivery_sent order=%d channel=%s", j.orderID, j.channel)
		} else {
			status := "retrying"
			if j.attempts+1 >= maxDeliveryAttempts {
				status = "failed"
			}
			backoff := time.Duration(1<<uint(j.attempts)) * time.Minute
			_, _ = s.DB.ExecContext(uctx, s.q("UPDATE gift_card_deliveries SET status = ?, attempts = attempts + 1, last_error = ?, next_attempt_at = ? WHERE id = ?"),
				status, clip(err.Error(), 500), s.wallArg(time.Now().Add(backoff)), j.id)
			logf("delivery_%s order=%d channel=%s err=%v", status, j.orderID, j.channel, err)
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
