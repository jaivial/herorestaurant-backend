package giftcards

import (
	"context"
	"crypto/rand"
	"database/sql"
	"fmt"
	"math/big"
	"net/mail"
	"preactvillacarmen/internal/sqldb"
	"strings"
	"time"

	"github.com/google/uuid"
)

type CheckoutItem struct {
	ProductID int64 `json:"productId"`
	Quantity  int   `json:"quantity"`
}

type CheckoutRequest struct {
	Items []CheckoutItem `json:"items"`
	Buyer struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		Phone string `json:"phone"`
	} `json:"buyer"`
	Recipient *struct {
		Name  string `json:"name"`
		Email string `json:"email"`
		Send  bool   `json:"send"`
	} `json:"recipient"`
	SenderName string `json:"senderName"`
	Dedication string `json:"dedication"`
	Booking    *struct {
		Date string `json:"date"`
		Time string `json:"time"`
	} `json:"booking"`
	AcceptTerms bool `json:"acceptTerms"`
}

func clip(s string, n int) string {
	s = strings.TrimSpace(s)
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

func invalid(msg string) error { return fmt.Errorf("%w: %s", ErrInvalid, msg) }

// PrepareOrder validates the cart against the rules and stores a pending order.
func (s *Service) PrepareOrder(ctx context.Context, rid int, cp CapacityProvider, req CheckoutRequest) (*Order, []*Product, error) {
	if !req.AcceptTerms {
		return nil, nil, invalid("debes aceptar las condiciones")
	}
	o := &Order{RestaurantID: rid, BuyerName: clip(req.Buyer.Name, 160), BuyerEmail: strings.ToLower(clip(req.Buyer.Email, 255)),
		BuyerPhone: clip(req.Buyer.Phone, 32), SenderName: clip(req.SenderName, 160), Dedication: clip(req.Dedication, 500), Currency: "EUR"}
	if o.BuyerName == "" {
		return nil, nil, invalid("nombre obligatorio")
	}
	if _, err := mail.ParseAddress(o.BuyerEmail); err != nil {
		return nil, nil, invalid("email inválido")
	}
	if req.Recipient != nil {
		o.RecipientName, o.RecipientEmail, o.SendToRecipient = clip(req.Recipient.Name, 160), strings.ToLower(clip(req.Recipient.Email, 255)), req.Recipient.Send
		if o.SendToRecipient {
			if _, err := mail.ParseAddress(o.RecipientEmail); err != nil {
				return nil, nil, invalid("email del destinatario inválido")
			}
		}
	}
	if len(req.Items) == 0 || len(req.Items) > 20 {
		return nil, nil, invalid("carrito vacío")
	}
	all, err := s.ListProducts(ctx, rid, ProductFilter{OnlyActive: true})
	if err != nil {
		return nil, nil, err
	}
	byID := map[int64]*Product{}
	for _, p := range all {
		byID[p.ID] = p
	}
	var products []*Product
	requireDate, allowDate := false, true
	for i, it := range req.Items {
		p := byID[it.ProductID]
		if p == nil || it.Quantity <= 0 || it.Quantity > p.MaxPerOrder {
			return nil, nil, invalid(fmt.Sprintf("producto o cantidad no válida (línea %d)", i+1))
		}
		if p.SoldOut {
			return nil, nil, invalid(p.Name + " está agotado")
		}
		if i == 0 {
			o.Currency = p.Currency
		} else if p.Currency != o.Currency {
			return nil, nil, invalid("monedas distintas en el carrito")
		}
		o.PeopleTotal += it.Quantity * p.PeoplePerCard
		o.TotalCents += it.Quantity * p.PriceCents
		o.Items = append(o.Items, OrderItem{ProductID: p.ID, ProductName: p.Name, Quantity: it.Quantity, UnitPriceCents: p.PriceCents, PeoplePerCard: p.PeoplePerCard})
		products = append(products, p)
		requireDate = requireDate || p.RequireDateSelection
		allowDate = allowDate && p.AllowDateSelection
	}
	if o.TotalCents <= 0 {
		return nil, nil, invalid("importe inválido")
	}
	if req.Booking != nil && strings.TrimSpace(req.Booking.Date) != "" {
		if !allowDate {
			return nil, nil, invalid("este producto no permite elegir fecha")
		}
		if err := s.CheckBookingDate(ctx, rid, cp, req.Booking.Date, clip(req.Booking.Time, 5), o.PeopleTotal, products); err != nil {
			return nil, nil, err
		}
		o.BookingDate, o.BookingTime = req.Booking.Date, clip(req.Booking.Time, 5)
	} else if requireDate {
		return nil, nil, invalid("la fecha es obligatoria")
	}
	tok, err := uuid.NewV7()
	if err != nil {
		return nil, nil, err
	}
	o.PurchaseToken, o.Status = tok.String(), "pending"
	ctx2, cancel := withTimeout(ctx)
	defer cancel()
	tx, err := s.DB.BeginTx(ctx2, nil)
	if err != nil {
		return nil, nil, err
	}
	defer tx.Rollback()
	var bd, bt any
	if o.BookingDate != "" {
		bd, bt = o.BookingDate, o.BookingTime
	}
	o.ID, err = sqldb.InsertID(ctx2, s.Dialect, tx, s.q(`INSERT INTO gift_card_orders (restaurant_id, purchase_token, buyer_name, buyer_email, buyer_phone,
		recipient_name, sender_name, dedication, send_to_recipient, recipient_email, booking_date, booking_time, people_total, total_cents, currency, status)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,'pending')`), "id", rid, o.PurchaseToken, o.BuyerName, o.BuyerEmail, o.BuyerPhone, o.RecipientName,
		o.SenderName, o.Dedication, b2i(o.SendToRecipient), o.RecipientEmail, bd, bt, o.PeopleTotal, o.TotalCents, o.Currency)
	if err != nil {
		return nil, nil, err
	}
	o.Number = OrderNumber(o.ID)
	for _, it := range o.Items {
		if _, err := tx.ExecContext(ctx2, s.q("INSERT INTO gift_card_order_items (order_id, product_id, quantity, unit_price_cents, people_per_card) VALUES (?,?,?,?,?)"),
			o.ID, it.ProductID, it.Quantity, it.UnitPriceCents, it.PeoplePerCard); err != nil {
			return nil, nil, err
		}
	}
	s.LogEvent(ctx2, tx, nil, &o.ID, "order_created", "public", "")
	if err := tx.Commit(); err != nil {
		return nil, nil, err
	}
	logf("order_created restaurant=%d order=%d total=%d people=%d", rid, o.ID, o.TotalCents, o.PeopleTotal)
	return o, products, nil
}

func (s *Service) AttachSession(ctx context.Context, orderID int64, sessionID string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	_, err := s.DB.ExecContext(ctx, s.q("UPDATE gift_card_orders SET stripe_session_id = ? WHERE id = ?"), sessionID, orderID)
	return err
}

func (s *Service) orderCols() string {
	return `o.id, o.restaurant_id, o.purchase_token, o.buyer_name, o.buyer_email, o.buyer_phone, o.recipient_name, o.sender_name,
	o.dedication, o.send_to_recipient, o.recipient_email, COALESCE(` + s.ymd("o.booking_date") + `,''), COALESCE(o.booking_time,''),
	o.people_total, o.total_cents, o.currency, o.status, o.stripe_session_id, o.stripe_payment_intent_id, o.receipt_pdf_url,
	o.cards_image_url, o.paid_at, o.created_at,
	(SELECT COUNT(*) FROM gift_cards gc WHERE gc.order_id = o.id), (SELECT COUNT(*) FROM gift_cards gc WHERE gc.order_id = o.id AND gc.redeemed = 1)`
}

func scanOrder(sc scanner) (*Order, error) {
	var o Order
	var paid sql.NullTime
	var created time.Time
	if err := sc.Scan(&o.ID, &o.RestaurantID, &o.PurchaseToken, &o.BuyerName, &o.BuyerEmail, &o.BuyerPhone, &o.RecipientName, &o.SenderName,
		&o.Dedication, &o.SendToRecipient, &o.RecipientEmail, &o.BookingDate, &o.BookingTime, &o.PeopleTotal, &o.TotalCents, &o.Currency,
		&o.Status, &o.StripeSessionID, &o.StripePaymentIntentID, &o.ReceiptPDFURL, &o.CardsImageURL, &paid, &created,
		&o.CardsCount, &o.RedeemedCount); err != nil {
		return nil, err
	}
	o.Number, o.PaidAt, o.CreatedAt = OrderNumber(o.ID), fmtTimePtr(paid), FmtTime(created)
	return &o, nil
}

// OrderBy loads one order by a single column (id, purchase_token, stripe_session_id).
// rid=0 means "any tenant" (webhook path, verified against Stripe later).
func (s *Service) OrderBy(ctx context.Context, rid int, col string, val any) (*Order, error) {
	switch col {
	case "id", "purchase_token", "stripe_session_id", "stripe_payment_intent_id":
	default:
		return nil, ErrInvalid
	}
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	q := "SELECT " + s.orderCols() + " FROM gift_card_orders o WHERE o." + col + " = ?"
	args := []any{val}
	if rid > 0 {
		q += " AND o.restaurant_id = ?"
		args = append(args, rid)
	}
	o, err := scanOrder(s.DB.QueryRowContext(ctx, s.q(q+" LIMIT 1"), args...))
	if err == sql.ErrNoRows {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	return o, s.loadItems(ctx, o)
}

func (s *Service) loadItems(ctx context.Context, o *Order) error {
	rows, err := s.DB.QueryContext(ctx, s.q(`SELECT i.product_id, COALESCE(p.name,''), i.quantity, i.unit_price_cents, i.people_per_card
		FROM gift_card_order_items i LEFT JOIN gift_card_products p ON p.id = i.product_id WHERE i.order_id = ? ORDER BY i.id`), o.ID)
	if err != nil {
		return err
	}
	defer rows.Close()
	o.Items = []OrderItem{}
	for rows.Next() {
		var it OrderItem
		if err := rows.Scan(&it.ProductID, &it.ProductName, &it.Quantity, &it.UnitPriceCents, &it.PeoplePerCard); err != nil {
			return err
		}
		o.Items = append(o.Items, it)
	}
	return rows.Err()
}

type OrderQuery struct {
	Q, Status, Email, Phone, Code string
	Page                          int
}

// ListOrders powers admin search and the internal search (email/phone/code).
func (s *Service) ListOrders(ctx context.Context, rid int, f OrderQuery) ([]*Order, int, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	where := " WHERE o.restaurant_id = ?"
	args := []any{rid}
	// MySQL utf8mb4_unicode_ci compares case-insensitively; PG needs ILIKE/LOWER.
	like, email := " LIKE ", "o.buyer_email = ? OR o.recipient_email = ?"
	if s.pg() {
		like, email = " ILIKE ", "LOWER(o.buyer_email) = ? OR LOWER(o.recipient_email) = ?"
	}
	if f.Status != "" {
		where += " AND o.status = ?"
		args = append(args, f.Status)
	}
	if f.Email != "" {
		where += " AND (" + email + ")"
		args = append(args, strings.ToLower(f.Email), strings.ToLower(f.Email))
	}
	if f.Phone != "" {
		where += " AND REPLACE(REPLACE(o.buyer_phone,' ',''),'+','') LIKE ?"
		args = append(args, "%"+strings.NewReplacer(" ", "", "+", "").Replace(f.Phone))
	}
	if f.Code != "" {
		where += " AND o.id IN (SELECT order_id FROM gift_cards WHERE code = ? AND restaurant_id = ?)"
		args = append(args, strings.ToUpper(f.Code), rid)
	}
	if q := strings.TrimSpace(f.Q); q != "" {
		pat := "%" + q + "%"
		n := int64(-1)
		_, _ = fmt.Sscanf(strings.TrimPrefix(strings.ToUpper(q), "TR-"), "%d", &n)
		where += " AND (o.id = ? OR o.buyer_name" + like + "? OR o.buyer_email" + like + "? OR o.buyer_phone" + like + "? OR o.recipient_name" + like + "? OR o.id IN (SELECT order_id FROM gift_cards WHERE code" + like + "? AND restaurant_id = ?))"
		args = append(args, n, pat, pat, pat, pat, pat, rid)
	}
	var total int
	if err := s.DB.QueryRowContext(ctx, s.q("SELECT COUNT(*) FROM gift_card_orders o"+where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	page := f.Page
	if page < 1 {
		page = 1
	}
	rows, err := s.DB.QueryContext(ctx, s.q("SELECT "+s.orderCols()+" FROM gift_card_orders o"+where+" ORDER BY o.id DESC LIMIT 25 OFFSET ?"), append(args, (page-1)*25)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []*Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, o)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, s.attachDeliveries(ctx, out)
}

// attachDeliveries fills Order.Deliveries in one query.
func (s *Service) attachDeliveries(ctx context.Context, orders []*Order) error {
	if len(orders) == 0 {
		return nil
	}
	byID := map[int64]*Order{}
	ph, args := make([]string, 0, len(orders)), make([]any, 0, len(orders))
	for _, o := range orders {
		o.Deliveries = []Delivery{}
		byID[o.ID] = o
		ph, args = append(ph, "?"), append(args, o.ID)
	}
	rows, err := s.DB.QueryContext(ctx, s.q("SELECT order_id, id, channel, status, attempts, last_error, sent_at FROM gift_card_deliveries WHERE order_id IN ("+strings.Join(ph, ",")+") ORDER BY id"), args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var oid int64
		var d Delivery
		var sent sql.NullTime
		if rows.Scan(&oid, &d.ID, &d.Channel, &d.Status, &d.Attempts, &d.LastError, &sent) == nil {
			d.SentAt = fmtTimePtr(sent)
			byID[oid].Deliveries = append(byID[oid].Deliveries, d)
		}
	}
	return rows.Err()
}

type Redemption struct {
	CardID         int64  `json:"cardId"`
	Code           string `json:"code"`
	ProductName    string `json:"productName"`
	People         int    `json:"people"`
	RedeemedAt     string `json:"redeemedAt"`
	RedeemedByName string `json:"redeemedByName"`
	Override       bool   `json:"override"`
	Reason         string `json:"reason"`
}

// Redemptions lists redeemed cards (optionally one day), newest first, 50/page.
func (s *Service) Redemptions(ctx context.Context, rid int, date string, page int) ([]Redemption, int, error) {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	where, args := " WHERE c.restaurant_id = ? AND c.redeemed = 1", []any{rid}
	if isISODate(date) {
		where += " AND DATE(c.redeemed_at) = ?"
		args = append(args, date)
	}
	var total int
	if err := s.DB.QueryRowContext(ctx, s.q("SELECT COUNT(*) FROM gift_cards c"+where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	if page < 1 {
		page = 1
	}
	override, reason := "COALESCE((SELECT e.type = 'redeemed_override'", "JSON_UNQUOTE(JSON_EXTRACT(e.payload,'$.reason'))"
	if s.pg() {
		override, reason = "COALESCE((SELECT (e.type = 'redeemed_override')::int", "e.payload->>'reason'"
	}
	rows, err := s.DB.QueryContext(ctx, s.q(`SELECT c.id, c.code, COALESCE(p.name,''), COALESCE(p.people_per_card,1), c.redeemed_at,
		COALESCE(TRIM(CONCAT(COALESCE(rm.first_name,''),' ',COALESCE(rm.last_name,''))),''),
		`+override+` FROM gift_card_events e WHERE e.gift_card_id = c.id AND e.type LIKE 'redeemed%' ORDER BY e.id DESC LIMIT 1), 0),
		COALESCE((SELECT `+reason+` FROM gift_card_events e WHERE e.gift_card_id = c.id AND e.type LIKE 'redeemed%' ORDER BY e.id DESC LIMIT 1), '')
		FROM gift_cards c LEFT JOIN gift_card_products p ON p.id = c.product_id LEFT JOIN restaurant_members rm ON rm.id = c.redeemed_by_member_id`+
		where+" ORDER BY c.redeemed_at DESC LIMIT 50 OFFSET ?"), append(args, (page-1)*50)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	out := []Redemption{}
	for rows.Next() {
		var r Redemption
		var at sql.NullTime
		if err := rows.Scan(&r.CardID, &r.Code, &r.ProductName, &r.People, &at, &r.RedeemedByName, &r.Override, &r.Reason); err != nil {
			return nil, 0, err
		}
		if at.Valid {
			r.RedeemedAt = FmtTime(at.Time)
		}
		out = append(out, r)
	}
	return out, total, rows.Err()
}

const codeAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"

// NewCode returns VC-XXXX-XXXX without ambiguous characters.
func NewCode() string {
	b := make([]byte, 8)
	for i := range b {
		n, _ := rand.Int(rand.Reader, big.NewInt(int64(len(codeAlphabet))))
		b[i] = codeAlphabet[n.Int64()]
	}
	return "VC-" + string(b[:4]) + "-" + string(b[4:])
}

// MarkPaid flips a pending order to paid and issues its cards exactly once
// (row lock). created=false means it was already paid (idempotent).
func (s *Service) MarkPaid(ctx context.Context, orderID int64, paymentIntent string) (o *Order, created bool, err error) {
	ctx2, cancel := withTimeout(ctx)
	defer cancel()
	tx, err := s.DB.BeginTx(ctx2, nil)
	if err != nil {
		return nil, false, err
	}
	defer tx.Rollback()
	var status string
	if err := tx.QueryRowContext(ctx2, s.q("SELECT status FROM gift_card_orders WHERE id = ? FOR UPDATE"), orderID).Scan(&status); err != nil {
		return nil, false, err
	}
	if status == "pending" || status == "failed" {
		if _, err := tx.ExecContext(ctx2, s.q("UPDATE gift_card_orders SET status = 'paid', paid_at = "+s.now()+", stripe_payment_intent_id = ? WHERE id = ?"), paymentIntent, orderID); err != nil {
			return nil, false, err
		}
		rows, err := tx.QueryContext(ctx2, s.q(`SELECT i.product_id, i.quantity, o.restaurant_id, COALESCE(p.validity_months, 12)
			FROM gift_card_order_items i JOIN gift_card_orders o ON o.id = i.order_id LEFT JOIN gift_card_products p ON p.id = i.product_id WHERE i.order_id = ?`), orderID)
		if err != nil {
			return nil, false, err
		}
		type line struct {
			pid              int64
			qty, rid, months int
		}
		var lines []line
		for rows.Next() {
			var l line
			if err := rows.Scan(&l.pid, &l.qty, &l.rid, &l.months); err != nil {
				rows.Close()
				return nil, false, err
			}
			lines = append(lines, l)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, false, err
		}
		for _, l := range lines {
			for i := 0; i < l.qty; i++ {
				tok, _ := uuid.NewV7()
				if err := s.insertCard(ctx2, tx, orderID, l, tok.String()); err != nil {
					return nil, false, err
				}
			}
		}
		if _, err := tx.ExecContext(ctx2, s.q(`INSERT INTO gift_card_deliveries (order_id, channel) SELECT id, 'email' FROM gift_card_orders WHERE id = ?
			UNION ALL SELECT id, 'whatsapp' FROM gift_card_orders WHERE id = ? AND buyer_phone <> ''`), orderID, orderID); err != nil {
			return nil, false, err
		}
		s.LogEvent(ctx2, tx, nil, &orderID, "order_paid", "stripe", "")
		created = true
	}
	if err := tx.Commit(); err != nil {
		return nil, false, err
	}
	o, err = s.OrderBy(ctx, 0, "id", orderID)
	return o, created, err
}

func (s *Service) insertCard(ctx context.Context, tx *sql.Tx, orderID int64, l struct {
	pid              int64
	qty, rid, months int
}, tok string) error {
	expires := "DATE_ADD(NOW(), INTERVAL ? MONTH)"
	if s.pg() {
		expires = s.now() + " + make_interval(months => CAST(? AS integer))"
	}
	for attempt := 0; attempt < 5; attempt++ {
		// PG: a failed statement aborts the tx, so each try runs in a savepoint.
		err := sqldb.TxStatementScope(ctx, s.Dialect, tx, func() error {
			_, err := tx.ExecContext(ctx, s.q(`INSERT INTO gift_cards (order_id, restaurant_id, product_id, code, qr_token, expires_at)
			VALUES (?, ?, ?, ?, ?, `+expires+`)`), orderID, l.rid, l.pid, NewCode(), tok, l.months)
			return err
		})
		if err == nil {
			return nil
		}
		if !sqldb.IsUniqueViolation(err) {
			return err
		}
	}
	return fmt.Errorf("no se pudo generar un código único")
}

// SetOrderStatus updates payment status (failed/refunded/partially_refunded).
func (s *Service) SetOrderStatus(ctx context.Context, orderID int64, status, actor string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	if _, err := s.DB.ExecContext(ctx, s.q("UPDATE gift_card_orders SET status = ? WHERE id = ?"), status, orderID); err != nil {
		return err
	}
	if status == "refunded" {
		_, _ = s.DB.ExecContext(ctx, s.q("UPDATE gift_cards SET voided = 1 WHERE order_id = ? AND redeemed = 0"), orderID)
	}
	s.LogEvent(ctx, s.DB, nil, &orderID, "order_"+status, actor, "")
	return nil
}

func (s *Service) SetOrderAssets(ctx context.Context, orderID int64, receiptURL, imageURL string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	_, err := s.DB.ExecContext(ctx, s.nq("UPDATE gift_card_orders SET receipt_pdf_url = IF(? <> '', ?, receipt_pdf_url), cards_image_url = IF(? <> '', ?, cards_image_url) WHERE id = ?",
		"UPDATE gift_card_orders SET receipt_pdf_url = CASE WHEN CAST(? AS varchar) <> '' THEN ? ELSE receipt_pdf_url END, cards_image_url = CASE WHEN CAST(? AS varchar) <> '' THEN ? ELSE cards_image_url END WHERE id = ?"),
		receiptURL, receiptURL, imageURL, imageURL, orderID)
	return err
}

func (s *Service) SetCardQRImage(ctx context.Context, cardID int64, url string) error {
	ctx, cancel := withTimeout(ctx)
	defer cancel()
	_, err := s.DB.ExecContext(ctx, s.q("UPDATE gift_cards SET qr_image_url = ? WHERE id = ?"), url, cardID)
	return err
}
