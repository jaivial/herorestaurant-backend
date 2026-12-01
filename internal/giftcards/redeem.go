package giftcards

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

type ScanResult struct {
	Result string         `json:"result"`
	Card   *Card          `json:"card"`
	Order  *Order         `json:"order"`
	Rules  map[string]any `json:"rules"`
}

// Scan evaluates a QR token for the reader (no side effects). menuID>0
// checks the card covers that menu.
func (s *Service) Scan(ctx context.Context, rid int, baseURL, token string, menuID int) (*ScanResult, error) {
	c, err := s.CardByQR(ctx, rid, baseURL, token)
	if IsNotFound(err) {
		return &ScanResult{Result: "not_found", Rules: map[string]any{}}, nil
	}
	if err != nil {
		return nil, err
	}
	o, err := s.OrderBy(ctx, rid, "id", c.OrderID)
	if err != nil {
		return nil, err
	}
	res := &ScanResult{Card: c, Order: o, Rules: map[string]any{}}
	p, _ := s.GetProduct(ctx, rid, ProductFilter{ID: c.ProductID})
	if p != nil {
		res.Rules = map[string]any{"allowHolidays": p.AllowHolidays, "menus": p.Menus, "peoplePerCard": c.PeoplePerCard, "validityMonths": p.ValidityMonths}
	}
	switch c.Status {
	case "pending_payment":
		res.Result = "pending_payment"
	case "voided":
		// The card exists: say it is voided, not "not found" (QA prod 2026-12-01).
		// Clients without the "voided" view fall back to their not_found view.
		res.Result = "voided"
	case "used":
		res.Result = "already_used"
	case "expired":
		res.Result = "expired"
	default:
		res.Result = "valid"
		today := time.Now().In(Loc).Format("2006-01-02")
		if hol, _ := s.blockingHolidays(ctx, rid, today, today); hol[today] != "" && p != nil && !holidayAllowedFor([]*Product{p}, today) {
			res.Result, res.Rules["holidayName"] = "holiday_not_allowed", hol[today]
		} else if menuID > 0 && p != nil && len(p.Menus) > 0 && !hasMenu(p.Menus, menuID) {
			res.Result = "menu_not_included"
		}
	}
	return res, nil
}

func hasMenu(ms []MenuRef, id int) bool {
	for _, m := range ms {
		if m.ID == id {
			return true
		}
	}
	return false
}

type RedeemInput struct {
	Override bool   `json:"override"`
	Reason   string `json:"reason"`
	Actor    string `json:"-"`
	MemberID *int64 `json:"-"`
	IsAdmin  bool   `json:"-"`
}

var ErrOverrideNotAllowed = errors.New("solo un administrador puede forzar el canje y debe indicar motivo")

// Redeem marks a card used inside a row-locked transaction. Calling it again
// on a used card returns alreadyRedeemed=true without changing anything.
func (s *Service) Redeem(ctx context.Context, rid int, cardID int64, in RedeemInput) (alreadyRedeemed bool, err error) {
	if in.Override && (!in.IsAdmin || in.Reason == "") {
		return false, ErrOverrideNotAllowed
	}
	return s.mutateCard(ctx, rid, cardID, func(tx *sql.Tx, c *lockedCard) (bool, string, error) {
		if c.redeemed {
			return true, "", nil
		}
		if c.voided || c.orderStatus != "paid" {
			return false, "", ErrNotRedeemable
		}
		if time.Now().After(c.expires) && !in.Override {
			return false, "", fmt.Errorf("%w: caducada", ErrNotRedeemable)
		}
		_, err := tx.ExecContext(ctx, s.q("UPDATE gift_cards SET redeemed = 1, redeemed_at = "+s.now()+", redeemed_by_member_id = ? WHERE id = ?"), in.MemberID, cardID)
		typ := "redeemed"
		if in.Override {
			typ = "redeemed_override"
		}
		return false, typ, err
	}, in)
}

func (s *Service) Unredeem(ctx context.Context, rid int, cardID int64, in RedeemInput) error {
	if !in.IsAdmin || in.Reason == "" {
		return ErrOverrideNotAllowed
	}
	_, err := s.mutateCard(ctx, rid, cardID, func(tx *sql.Tx, c *lockedCard) (bool, string, error) {
		if !c.redeemed {
			return true, "", nil
		}
		_, err := tx.ExecContext(ctx, s.q("UPDATE gift_cards SET redeemed = 0, redeemed_at = NULL, redeemed_by_member_id = NULL WHERE id = ?"), cardID)
		return false, "unredeemed", err
	}, in)
	return err
}

func (s *Service) Void(ctx context.Context, rid int, cardID int64, in RedeemInput) error {
	_, err := s.mutateCard(ctx, rid, cardID, func(tx *sql.Tx, c *lockedCard) (bool, string, error) {
		if c.voided {
			return true, "", nil
		}
		_, err := tx.ExecContext(ctx, s.q("UPDATE gift_cards SET voided = 1 WHERE id = ?"), cardID)
		return false, "voided", err
	}, in)
	return err
}

// VoidOrder voids every unredeemed card of an order.
func (s *Service) VoidOrder(ctx context.Context, rid int, orderID int64, in RedeemInput) (int, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	res, err := s.DB.ExecContext(ctx, s.q("UPDATE gift_cards SET voided = 1 WHERE order_id = ? AND restaurant_id = ? AND redeemed = 0 AND voided = 0"), orderID, rid)
	if err != nil {
		return 0, err
	}
	n, _ := res.RowsAffected()
	s.LogEvent(ctx, s.DB, nil, &orderID, "order_voided", in.Actor, reasonJSON(in.Reason))
	return int(n), nil
}

type lockedCard struct {
	redeemed, voided bool
	expires          time.Time
	orderStatus      string
}

func (s *Service) mutateCard(ctx context.Context, rid int, cardID int64, fn func(*sql.Tx, *lockedCard) (bool, string, error), in RedeemInput) (bool, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	var c lockedCard
	err = tx.QueryRowContext(ctx, s.q(`SELECT c.redeemed, c.voided, c.expires_at, o.status FROM gift_cards c JOIN gift_card_orders o ON o.id = c.order_id
		WHERE c.id = ? AND c.restaurant_id = ? FOR UPDATE`), cardID, rid).Scan(&c.redeemed, &c.voided, &c.expires, &c.orderStatus)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrNotFound
	}
	if err != nil {
		return false, err
	}
	c.expires = AsLocal(c.expires)
	noop, typ, err := fn(tx, &c)
	if err != nil || noop {
		return noop, err
	}
	s.LogEvent(ctx, tx, &cardID, nil, typ, in.Actor, reasonJSON(in.Reason))
	if err := tx.Commit(); err != nil {
		return false, err
	}
	logf("card_%s restaurant=%d card=%d actor=%s", typ, rid, cardID, in.Actor)
	return false, nil
}

func reasonJSON(reason string) string {
	b, _ := json.Marshal(map[string]string{"reason": reason})
	return string(b)
}

type Stats struct {
	SoldLast30         int `json:"soldLast30"`
	RevenueLast30Cents int `json:"revenueLast30Cents"`
	PendingCards       int `json:"pendingCards"`
	PendingPeople      int `json:"pendingPeople"`
	RedeemedToday      int `json:"redeemedToday"`
}

func (s *Service) Stats(ctx context.Context, rid int) (Stats, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	var st Stats
	now, ago30, today := s.now(), "NOW() - INTERVAL 30 DAY", "CURDATE()"
	if s.pg() {
		ago30, today = now+" - INTERVAL '30 days'", "CAST("+now+" AS date)"
	}
	err := s.DB.QueryRowContext(ctx, s.q(`SELECT
		(SELECT COUNT(*) FROM gift_cards c JOIN gift_card_orders o ON o.id = c.order_id WHERE c.restaurant_id = ? AND o.status = 'paid' AND o.paid_at >= `+ago30+`),
		(SELECT COALESCE(SUM(total_cents),0) FROM gift_card_orders WHERE restaurant_id = ? AND status = 'paid' AND paid_at >= `+ago30+`),
		(SELECT COUNT(*) FROM gift_cards c JOIN gift_card_orders o ON o.id = c.order_id WHERE c.restaurant_id = ? AND o.status = 'paid' AND c.redeemed = 0 AND c.voided = 0 AND c.expires_at > `+now+`),
		(SELECT COALESCE(SUM(COALESCE(p.people_per_card,1)),0) FROM gift_cards c JOIN gift_card_orders o ON o.id = c.order_id LEFT JOIN gift_card_products p ON p.id = c.product_id WHERE c.restaurant_id = ? AND o.status = 'paid' AND c.redeemed = 0 AND c.voided = 0 AND c.expires_at > `+now+`),
		(SELECT COUNT(*) FROM gift_cards WHERE restaurant_id = ? AND redeemed = 1 AND CAST(redeemed_at AS DATE) = `+today+`)`),
		rid, rid, rid, rid, rid).Scan(&st.SoldLast30, &st.RevenueLast30Cents, &st.PendingCards, &st.PendingPeople, &st.RedeemedToday)
	return st, err
}
