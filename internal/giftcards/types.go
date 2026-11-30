// Package giftcards is the reusable gift-card domain (products, orders,
// cards, redemption, availability, rendering, deliveries). HTTP handlers,
// Forky tools and the WhatsApp bot all call this same service.
// Coordination id: gift_cards_v1
package giftcards

import (
	"context"
	"database/sql"
	"errors"
	"log"
	"preactvillacarmen/internal/sqldb"
	"time"
)

const CoordID = "gift_cards_v1"

var (
	ErrNotFound      = errors.New("no encontrado")
	ErrInvalid       = errors.New("datos inválidos")
	ErrNotRedeemable = errors.New("la tarjeta no se puede canjear")
)

// dbTimeout bounds every DB call made by the service.
const dbTimeout = 8 * time.Second

func withTimeout(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, dbTimeout)
}

// Service is the gift-card domain entry point.
type Service struct {
	DB      *sql.DB
	Dialect sqldb.Dialect
}

func New(db *sql.DB, d sqldb.Dialect) *Service { return &Service{DB: db, Dialect: d} }

// Coordination id: gift_cards_v1.pg - explicit per-dialect SQL (no transpiler).
// q rebinds a statement audited as portable; nq picks the native PG text.
func (s *Service) q(my string) string { return sqldb.Rebind(s.Dialect, my) }

func (s *Service) nq(my, pg string) string {
	if s.pg() {
		return sqldb.Rebind(sqldb.Postgres, pg)
	}
	return my
}

func (s *Service) pg() bool { return s.Dialect == sqldb.Postgres }

// now is MySQL NOW() for these naive DATETIME columns. On PG it is the
// Madrid wall clock, matching tz.go (every read goes through AsLocal).
func (s *Service) now() string {
	if s.pg() {
		return "(date_trunc('second', statement_timestamp()) AT TIME ZONE 'Europe/Madrid')"
	}
	return "NOW()"
}

// ymd formats a DATE column as YYYY-MM-DD on either dialect.
func (s *Service) ymd(col string) string {
	if s.pg() {
		return "to_char(" + col + ",'YYYY-MM-DD')"
	}
	return "DATE_FORMAT(" + col + ",'%Y-%m-%d')"
}

// wallArg binds a Go time for a naive column as Madrid wall clock on PG
// (pgx stores the value's wall clock); MySQL keeps the driver behaviour.
func (s *Service) wallArg(t time.Time) any {
	if s.pg() {
		return t.In(Loc)
	}
	return t
}

func logf(format string, args ...any) { log.Printf("["+CoordID+"] "+format, args...) }

type SEO struct {
	Title         string `json:"title"`
	Description   string `json:"description"`
	H1            string `json:"h1"`
	CanonicalURL  string `json:"canonicalUrl"`
	OGImageURL    string `json:"ogImageUrl"`
	Noindex       bool   `json:"noindex"`
	JSONLDEnabled bool   `json:"jsonldEnabled"`
}

type MenuRef struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
}

type Product struct {
	ID                   int64     `json:"id"`
	RestaurantID         int       `json:"-"`
	Slug                 string    `json:"slug"`
	Name                 string    `json:"name"`
	Description          string    `json:"description"`
	PriceCents           int       `json:"priceCents"`
	Currency             string    `json:"currency"`
	PeoplePerCard        int       `json:"peoplePerCard"`
	ValidityMonths       int       `json:"validityMonths"`
	MaxPerOrder          int       `json:"maxPerOrder"`
	Stock                *int      `json:"stock"`
	SoldOut              bool      `json:"soldOut"`
	AllowDateSelection   bool      `json:"allowDateSelection"`
	RequireDateSelection bool      `json:"requireDateSelection"`
	AllowHolidays        bool      `json:"allowHolidays"`
	HolidayExceptions    []string  `json:"holidayExceptions"`
	Menus                []MenuRef `json:"menus"`
	ConditionsMD         string    `json:"conditionsMd"`
	ImageURL             string    `json:"imageUrl"`
	SEO                  SEO       `json:"seo"`
	IsActive             bool      `json:"isActive"`
	Archived             bool      `json:"archived"`
	SortOrder            int       `json:"sortOrder"`
}

type Card struct {
	ID               int64    `json:"id"`
	OrderID          int64    `json:"orderId"`
	ProductID        int64    `json:"productId"`
	Code             string   `json:"code"`
	QRToken          string   `json:"-"`
	ProductName      string   `json:"productName"`
	PeoplePerCard    int      `json:"peoplePerCard"`
	Menus            []string `json:"menus"`
	QRImageURL       string   `json:"qrImageUrl"`
	QRURL            string   `json:"qrUrl"`
	Status           string   `json:"status"`
	RedeemedAt       *string  `json:"redeemedAt,omitempty"`
	ExpiresAt        string   `json:"expiresAt"`
	BookingDate      string   `json:"bookingDate,omitempty"`
	BookingTime      string   `json:"bookingTime,omitempty"`
	RecipientName    string   `json:"recipientName,omitempty"`
	SenderName       string   `json:"senderName,omitempty"`
	Dedication       string   `json:"dedication,omitempty"`
	RedeemedByName   string   `json:"redeemedByName,omitempty"`
	redeemed, voided bool
	expires          time.Time
	orderStatus      string
}

type OrderItem struct {
	ProductID      int64  `json:"productId"`
	ProductName    string `json:"productName"`
	Quantity       int    `json:"quantity"`
	UnitPriceCents int    `json:"unitPriceCents"`
	PeoplePerCard  int    `json:"peoplePerCard"`
}

type Order struct {
	ID                    int64       `json:"id"`
	RestaurantID          int         `json:"-"`
	Number                string      `json:"number"`
	PurchaseToken         string      `json:"-"`
	BuyerName             string      `json:"buyerName"`
	BuyerEmail            string      `json:"buyerEmail"`
	BuyerPhone            string      `json:"buyerPhone"`
	RecipientName         string      `json:"recipientName"`
	SenderName            string      `json:"senderName"`
	Dedication            string      `json:"dedication"`
	SendToRecipient       bool        `json:"sendToRecipient"`
	RecipientEmail        string      `json:"recipientEmail"`
	BookingDate           string      `json:"bookingDate,omitempty"`
	BookingTime           string      `json:"bookingTime,omitempty"`
	PeopleTotal           int         `json:"peopleTotal"`
	TotalCents            int         `json:"totalCents"`
	Currency              string      `json:"currency"`
	Status                string      `json:"status"`
	StripeSessionID       string      `json:"stripeSessionId"`
	StripePaymentIntentID string      `json:"stripePaymentIntentId"`
	ReceiptPDFURL         string      `json:"receiptPdfUrl"`
	CardsImageURL         string      `json:"cardsImageUrl"`
	PaidAt                *string     `json:"paidAt,omitempty"`
	CreatedAt             string      `json:"createdAt"`
	Items                 []OrderItem `json:"items,omitempty"`
	CardsCount            int         `json:"cardsCount"`
	RedeemedCount         int         `json:"redeemedCount"`
	Deliveries            []Delivery  `json:"deliveries,omitempty"`
}

type Delivery struct {
	ID        int64   `json:"id"`
	Channel   string  `json:"channel"`
	Status    string  `json:"status"`
	Attempts  int     `json:"attempts"`
	LastError string  `json:"lastError"`
	SentAt    *string `json:"sentAt,omitempty"`
}

type Event struct {
	ID         int64  `json:"id"`
	GiftCardID *int64 `json:"giftCardId,omitempty"`
	Type       string `json:"type"`
	Actor      string `json:"actor"`
	Payload    string `json:"payload"`
	CreatedAt  string `json:"createdAt"`
}

// OrderNumber is the human-facing order reference.
func OrderNumber(id int64) string { return "TR-" + padInt(id, 6) }

func padInt(v int64, n int) string {
	s := []byte{}
	for v > 0 || len(s) == 0 {
		s = append([]byte{byte('0' + v%10)}, s...)
		v /= 10
	}
	for len(s) < n {
		s = append([]byte{'0'}, s...)
	}
	return string(s)
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func nullStr(ns sql.NullString) string {
	if ns.Valid {
		return ns.String
	}
	return ""
}

// Event records an audit row; failures are logged, never fatal.
func (s *Service) LogEvent(ctx context.Context, ex execer, cardID, orderID *int64, typ, actor string, payload string) {
	if payload == "" {
		payload = "{}"
	}
	if _, err := ex.ExecContext(ctx, s.nq(`INSERT INTO gift_card_events (gift_card_id, order_id, type, actor, payload) VALUES (?, ?, ?, ?, ?)`,
		`INSERT INTO gift_card_events (gift_card_id, order_id, type, actor, payload) VALUES (?, ?, ?, ?, CAST(? AS jsonb))`), cardID, orderID, typ, actor, payload); err != nil {
		logf("event %s failed: %v", typ, err)
	}
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}
