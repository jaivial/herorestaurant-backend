package giftcards

import (
	"context"
	"database/sql"
	"strings"
	"time"
)

func (s *Service) cardCols() string {
	return `c.id, c.order_id, c.product_id, c.code, c.qr_token, COALESCE(p.name,''), COALESCE(i.people_per_card, p.people_per_card, 1),
	c.qr_image_url, c.redeemed, c.redeemed_at, c.voided, c.expires_at, o.status, COALESCE(` + s.ymd("o.booking_date") + `,''),
	COALESCE(o.booking_time,''), o.recipient_name, o.sender_name, o.dedication,
	COALESCE(TRIM(CONCAT(COALESCE(rm.first_name,''),' ',COALESCE(rm.last_name,''))),'')`
}

const cardFrom = ` FROM gift_cards c JOIN gift_card_orders o ON o.id = c.order_id
	LEFT JOIN gift_card_products p ON p.id = c.product_id
	LEFT JOIN restaurant_members rm ON rm.id = c.redeemed_by_member_id
	LEFT JOIN gift_card_order_items i ON i.id = (SELECT MIN(id) FROM gift_card_order_items WHERE order_id = c.order_id AND product_id = c.product_id)`

// QRURL is what the QR encodes: https://{host}/gc/v/{qrToken}.
func QRURL(baseURL, token string) string { return strings.TrimRight(baseURL, "/") + "/gc/v/" + token }

// QRImagePath is the backend-rendered QR PNG (relative, same-origin /api).
func QRImagePath(token string) string { return "/api/gift-cards/qr/" + token + ".png" }

func scanCard(sc scanner, baseURL string) (*Card, error) {
	var c Card
	var redeemedAt sql.NullTime
	if err := sc.Scan(&c.ID, &c.OrderID, &c.ProductID, &c.Code, &c.QRToken, &c.ProductName, &c.PeoplePerCard, &c.QRImageURL,
		&c.redeemed, &redeemedAt, &c.voided, &c.expires, &c.orderStatus, &c.BookingDate, &c.BookingTime, &c.RecipientName,
		&c.SenderName, &c.Dedication, &c.RedeemedByName); err != nil {
		return nil, err
	}
	c.expires = AsLocal(c.expires)
	c.RedeemedAt, c.ExpiresAt, c.QRURL, c.Menus = fmtTimePtr(redeemedAt), c.expires.Format(time.RFC3339), QRURL(baseURL, c.QRToken), []string{}
	if c.QRImageURL == "" {
		c.QRImageURL = QRImagePath(c.QRToken)
	}
	c.Status = cardStatus(&c, time.Now())
	return &c, nil
}

func cardStatus(c *Card, now time.Time) string {
	switch {
	case c.orderStatus == "pending" || c.orderStatus == "failed":
		return "pending_payment"
	case c.voided || c.orderStatus == "refunded":
		return "voided"
	case c.redeemed:
		return "used"
	case now.After(c.expires):
		return "expired"
	}
	return "available"
}

func (s *Service) queryCards(ctx context.Context, rid int, baseURL, where string, args ...any) ([]*Card, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := s.DB.QueryContext(ctx, s.q("SELECT "+s.cardCols()+cardFrom+" WHERE c.restaurant_id = ? AND "+where+" ORDER BY c.id"), append([]any{rid}, args...)...)
	if err != nil {
		return nil, err
	}
	out := []*Card{}
	for rows.Next() {
		c, err := scanCard(rows, baseURL)
		if err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, c)
	}
	rows.Close()
	if err := rows.Err(); err != nil || len(out) == 0 {
		return out, err
	}
	menus, err := s.productMenuNames(ctx, rid)
	for _, c := range out {
		if m := menus[c.ProductID]; m != nil {
			c.Menus = m
		}
	}
	return out, err
}

func (s *Service) productMenuNames(ctx context.Context, rid int) (map[int64][]string, error) {
	rows, err := s.DB.QueryContext(ctx, s.q(`SELECT pm.product_id, COALESCE(m.menu_title,'') FROM gift_card_product_menus pm
		JOIN gift_card_products p ON p.id = pm.product_id JOIN menus m ON m.id = pm.menu_id WHERE p.restaurant_id = ?`), rid)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64][]string{}
	for rows.Next() {
		var id int64
		var n string
		if rows.Scan(&id, &n) == nil {
			out[id] = append(out[id], n)
		}
	}
	return out, rows.Err()
}

func (s *Service) OrderCards(ctx context.Context, rid int, baseURL string, orderID int64) ([]*Card, error) {
	return s.queryCards(ctx, rid, baseURL, "c.order_id = ?", orderID)
}

func (s *Service) one(list []*Card, err error) (*Card, error) {
	if err != nil {
		return nil, err
	}
	if len(list) == 0 {
		return nil, ErrNotFound
	}
	return list[0], nil
}

func (s *Service) CardByCode(ctx context.Context, rid int, baseURL, code string) (*Card, error) {
	return s.one(s.queryCards(ctx, rid, baseURL, "c.code = ?", strings.ToUpper(strings.TrimSpace(code))))
}

func (s *Service) CardByQR(ctx context.Context, rid int, baseURL, token string) (*Card, error) {
	return s.one(s.queryCards(ctx, rid, baseURL, "c.qr_token = ?", strings.TrimSpace(token)))
}

func (s *Service) CardByID(ctx context.Context, rid int, baseURL string, id int64) (*Card, error) {
	return s.one(s.queryCards(ctx, rid, baseURL, "c.id = ?", id))
}

func (s *Service) OrderDetail(ctx context.Context, rid int, orderID int64) ([]Delivery, []Event, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	rows, err := s.DB.QueryContext(ctx, s.q(`SELECT d.id, d.channel, d.status, d.attempts, d.last_error, d.sent_at FROM gift_card_deliveries d
		JOIN gift_card_orders o ON o.id = d.order_id WHERE d.order_id = ? AND o.restaurant_id = ? ORDER BY d.id`), orderID, rid)
	if err != nil {
		return nil, nil, err
	}
	dels := []Delivery{}
	for rows.Next() {
		var d Delivery
		var sent sql.NullTime
		if rows.Scan(&d.ID, &d.Channel, &d.Status, &d.Attempts, &d.LastError, &sent) == nil {
			d.SentAt = fmtTimePtr(sent)
			dels = append(dels, d)
		}
	}
	rows.Close()
	payload := "CAST(e.payload AS CHAR)"
	if s.pg() {
		payload = "e.payload::text"
	}
	rows, err = s.DB.QueryContext(ctx, s.q(`SELECT e.id, e.gift_card_id, e.type, e.actor, COALESCE(`+payload+`,'{}'), e.created_at FROM gift_card_events e
		WHERE (e.order_id = ? OR e.gift_card_id IN (SELECT id FROM gift_cards WHERE order_id = ? AND restaurant_id = ?)) AND e.type <> 'delivery_step' ORDER BY e.id`), orderID, orderID, rid)
	if err != nil {
		return dels, nil, err
	}
	defer rows.Close()
	evs := []Event{}
	for rows.Next() {
		var e Event
		var cid sql.NullInt64
		var at time.Time
		if rows.Scan(&e.ID, &cid, &e.Type, &e.Actor, &e.Payload, &at) == nil {
			if cid.Valid {
				e.GiftCardID = &cid.Int64
			}
			e.CreatedAt = FmtTime(at)
			evs = append(evs, e)
		}
	}
	return dels, evs, rows.Err()
}
