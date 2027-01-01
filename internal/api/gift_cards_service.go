package api

// Coordination id: gift_cards_v1 - wiring between the giftcards domain and
// the existing integrations (booking calendar, Bunny, email, WhatsApp, Stripe).

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"preactvillacarmen/internal/giftcards"
	"preactvillacarmen/internal/httpx"
)

func (s *Server) giftCards() *giftcards.Service { return giftcards.New(s.db, sqlDialect) }

// giftBaseURL is the public origin the QR and links point at.
func (s *Server) giftBaseURL(ctx context.Context, rid int) string {
	if u := strings.TrimRight(resolveRestaurantPublicBaseURL(ctx, s, rid), "/"); u != "" {
		return u
	}
	return strings.TrimRight(os.Getenv("PUBLIC_BASE_URL"), "/")
}

// giftCapacity adapts the booking calendar to giftcards.CapacityProvider.
type giftCapacity struct{ s *Server }

func (g giftCapacity) MonthCapacity(ctx context.Context, rid, year, month int) (map[string]giftcards.DayCapacity, error) {
	out := map[string]giftcards.DayCapacity{}
	avail, err := g.s.buildMonthAvailability(ctx, rid, year, month)
	if err != nil {
		// Capacity unknown (Free=-1) degrades to "available"; closures still apply.
		log.Printf("[gift_cards_v1] capacity restaurant=%d %d-%02d unavailable: %v", rid, year, month, err)
		avail = nil
	}
	for date, v := range avail {
		free := -1
		if f, ok := v["freeBookingSeats"]; ok {
			fmt.Sscan(fmt.Sprint(f), &free)
		}
		out[date] = giftcards.DayCapacity{Free: free}
	}
	first := time.Date(year, time.Month(month), 1, 0, 0, 0, 0, time.UTC)
	from, to := first.Format("2006-01-02"), first.AddDate(0, 1, -1).Format("2006-01-02")
	closed, opened, err := g.s.loadClosedDayOverrides(ctx, rid, from, to)
	if err != nil {
		return nil, err
	}
	isClosed, isOpened := map[string]bool{}, map[string]bool{}
	for _, d := range closed {
		isClosed[d] = true
	}
	for _, d := range opened {
		isOpened[d] = true
	}
	defaultHours, weekdayOpen := giftDefaultSlots(), map[string]bool(nil)
	if def, err := g.s.loadReservationDefaults(ctx, rid); err == nil {
		weekdayOpen = def.WeekdayOpen
		if h := mergeHoursByMode(def.OpeningMode, def.MorningHours, def.NightHours); len(h) > 0 {
			defaultHours = h
		}
	}
	perDate := g.openingHoursByDate(ctx, rid, from, to)
	for d := first; d.Month() == first.Month(); d = d.AddDate(0, 0, 1) {
		key := d.Format("2006-01-02")
		c, ok := out[key]
		if !ok {
			c = giftcards.DayCapacity{Free: -1}
		}
		wd := strings.ToLower(d.Weekday().String())
		c.Closed = isClosed[key] || (weekdayOpen != nil && !weekdayOpen[wd] && !isOpened[key])
		c.Hours = defaultHours
		if h := perDate[key]; len(h) > 0 {
			c.Hours = h
		}
		out[key] = c
	}
	return out, nil
}

// giftMirrorStripeAccount keeps restaurant_stripe_accounts (contract table)
// in sync with the sealed Connect row.
func (s *Server) giftMirrorStripeAccount(ctx context.Context, row *connectAccountRow) {
	if row == nil {
		return
	}
	if _, err := s.db.ExecContext(ctx, nativeSQL(`INSERT INTO restaurant_stripe_accounts (restaurant_id, account_id, charges_enabled, payouts_enabled, details_submitted)
		VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE account_id = VALUES(account_id), charges_enabled = VALUES(charges_enabled),
		payouts_enabled = VALUES(payouts_enabled), details_submitted = VALUES(details_submitted)`,
		`INSERT INTO restaurant_stripe_accounts (restaurant_id, account_id, charges_enabled, payouts_enabled, details_submitted)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (restaurant_id) DO UPDATE SET account_id = EXCLUDED.account_id, charges_enabled = EXCLUDED.charges_enabled,
		payouts_enabled = EXCLUDED.payouts_enabled, details_submitted = EXCLUDED.details_submitted,
		updated_at = (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC')`),
		row.RestaurantID, row.AccountID, boolToTinyint(row.ChargesEnabled), boolToTinyint(row.PayoutsEnabled), boolToTinyint(row.DetailsSubmitted)); err != nil {
		log.Printf("[gift_cards_v1] stripe mirror restaurant=%d: %v", row.RestaurantID, err)
	}
}

// openingHoursByDate reads per-day hour overrides (openinghours) for a range.
func (g giftCapacity) openingHoursByDate(ctx context.Context, rid int, from, to string) map[string][]string {
	out := map[string][]string{}
	rows, err := g.s.db.QueryContext(ctx, nativeSQL("SELECT DATE_FORMAT(dateselected,'%Y-%m-%d'), hoursarray FROM openinghours WHERE restaurant_id = ? AND dateselected BETWEEN ? AND ?",
		"SELECT to_char(dateselected,'YYYY-MM-DD'), hoursarray::text FROM openinghours WHERE restaurant_id = ? AND dateselected BETWEEN ? AND ?"), rid, from, to)
	if err != nil {
		log.Printf("[gift_cards_v1] opening hours restaurant=%d: %v", rid, err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var d string
		var raw sql.NullString
		if rows.Scan(&d, &raw) == nil && raw.Valid {
			var h []string
			if json.Unmarshal([]byte(raw.String), &h) == nil {
				out[d] = h
			}
		}
	}
	return out
}

// giftDefaultSlots: GIFT_CARD_DEFAULT_SLOTS="13:30,14:00,...,21:30" when the
// restaurant has no hours configured (lunch + dinner by default).
func giftDefaultSlots() []string {
	raw := strings.TrimSpace(os.Getenv("GIFT_CARD_DEFAULT_SLOTS"))
	if raw == "" {
		raw = "13:30,14:00,14:30,15:00,20:30,21:00,21:30"
	}
	out := []string{}
	for _, h := range strings.Split(raw, ",") {
		if h = strings.TrimSpace(h); len(h) == 5 {
			out = append(out, h)
		}
	}
	return out
}

// giftReturnBaseURL extends checkoutReturnBaseURL for local dev: a
// localhost/127.0.0.1 Origin is trusted only when the request itself hits a
// local host (Vite proxy), so production never redirects to localhost.
func (s *Server) giftReturnBaseURL(r *http.Request, rid int) string {
	origin := strings.TrimRight(strings.TrimSpace(r.Header.Get("Origin")), "/")
	if u, err := url.Parse(origin); err == nil && (u.Scheme == "http" || u.Scheme == "https") && giftIsLocalHost(u.Hostname()) &&
		giftIsLocalHost(stripPort(r.Host)) && giftIsLocalHost(stripPort(firstForwardedHost(r))) {
		log.Printf("[gift_cards_v1] return_url source=local_origin base=%s", origin)
		return origin
	}
	return s.checkoutReturnBaseURL(r, rid)
}

func giftIsLocalHost(h string) bool {
	h = strings.Trim(strings.ToLower(h), "[]")
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

// giftStripeReady gates the whole public feature on Connect charges.
func (s *Server) giftStripeReady(ctx context.Context, rid int) bool {
	_, _, ok := s.giftConnect(ctx, rid)
	return ok
}

// giftConnect resolves the tenant's connected account. The sealed Connect row
// wins; restaurant_stripe_accounts (charges_enabled=1) is the fallback used by
// local/demo seeds without BACKOFFICE_VAULT_KEY. account "acct_demo" = demo.
func (s *Server) giftConnect(ctx context.Context, rid int) (accountID string, demo, ok bool) {
	if row, ready := s.connectReady(ctx, rid); ready {
		return row.AccountID, row.Demo, true
	}
	var acct string
	if err := s.db.QueryRowContext(ctx, portableSQL("SELECT account_id FROM restaurant_stripe_accounts WHERE restaurant_id = ? AND charges_enabled = 1"), rid).Scan(&acct); err != nil || acct == "" {
		return "", false, false
	}
	return acct, acct == connectDemoAccountID, true
}

func giftWriteErr(w http.ResponseWriter, err error) {
	switch {
	case giftcards.IsNotFound(err):
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "No encontrado"})
	case errors.Is(err, giftcards.ErrInvalid), errors.Is(err, giftcards.ErrNotRedeemable), errors.Is(err, giftcards.ErrOverrideNotAllowed):
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": err.Error()})
	default:
		log.Printf("[gift_cards_v1] error: %v", err)
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error interno"})
	}
}

// giftFulfill commits the payment, cards and delivery jobs together. A
// blue/green standby leaves all provider calls to the current executor.
func (s *Server) giftFulfill(ctx context.Context, rid int, orderID int64, paymentIntent string) error {
	o, created, err := s.giftCards().MarkPaid(ctx, orderID, paymentIntent)
	if err != nil {
		return err
	}
	if created {
		log.Printf("[gift_cards_v1] order_paid restaurant=%d order=%d", rid, o.ID)
		if s.giftCardsQueueOnly {
			return nil
		}
		go func() {
			bg, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			if _, _, err := s.giftEnsureAssets(bg, rid, o); err != nil {
				log.Printf("[gift_cards_v1] assets order=%d: %v", o.ID, err)
			}
			s.giftCards().ProcessDeliveries(bg, giftDispatcher{s})
		}()
	}
	return nil
}

// giftEnsureAssets renders QR PNGs, the summary PNG and the receipt PDF and
// uploads them to the tenant's BunnyCDN (URLs only, never blobs in DB).
// Returns the PDF and summary bytes for attachments.
func (s *Server) giftEnsureAssets(ctx context.Context, rid int, o *giftcards.Order) (pdf, summary []byte, err error) {
	svc := s.giftCards()
	cards, err := svc.OrderCards(ctx, rid, s.giftBaseURL(ctx, rid), o.ID)
	if err != nil {
		return nil, nil, err
	}
	brand := restaurantBrandNameOrDefault(ctx, s, rid)
	conditions := ""
	if len(o.Items) > 0 {
		if p, err := svc.GetProduct(ctx, rid, giftcards.ProductFilter{ID: o.Items[0].ProductID}); err == nil {
			conditions = p.ConditionsMD
		}
	}
	if pdf, err = giftcards.ReceiptPDF(brand, o, cards, conditions); err != nil {
		return nil, nil, err
	}
	if summary, err = giftcards.SummaryPNG(brand, o, cards); err != nil {
		return nil, nil, err
	}
	if !s.bunnyConfigured(ctx, rid) {
		for _, c := range cards { // persist the backend-rendered fallback URL
			_ = svc.SetCardQRImage(ctx, c.ID, giftcards.QRImagePath(c.QRToken))
		}
		return pdf, summary, nil
	}
	dir := "gift-cards/" + o.PurchaseToken + "/"
	for _, c := range cards {
		if c.QRImageURL != "" && c.QRImageURL != giftcards.QRImagePath(c.QRToken) {
			continue
		}
		if b, err := giftcards.QRPNG(c.QRURL, 512); err == nil && s.bunnyPut(ctx, rid, dir+"qr-"+c.Code+".png", b, "image/png") == nil {
			_ = svc.SetCardQRImage(ctx, c.ID, s.bunnyPullURL(ctx, rid, dir+"qr-"+c.Code+".png"))
		}
	}
	var receiptURL, imageURL string
	if o.ReceiptPDFURL == "" && s.bunnyPut(ctx, rid, dir+"recibo.pdf", pdf, "application/pdf") == nil {
		receiptURL = s.bunnyPullURL(ctx, rid, dir+"recibo.pdf")
		o.ReceiptPDFURL = receiptURL
	}
	if o.CardsImageURL == "" && s.bunnyPut(ctx, rid, dir+"tarjetas.png", summary, "image/png") == nil {
		imageURL = s.bunnyPullURL(ctx, rid, dir+"tarjetas.png")
		o.CardsImageURL = imageURL
	}
	return pdf, summary, svc.SetOrderAssets(ctx, o.ID, receiptURL, imageURL)
}

// giftDispatcher implements giftcards.Dispatcher with booking_email + WhatsApp.
type giftDispatcher struct{ s *Server }

func (d giftDispatcher) Deliver(ctx context.Context, rid int, channel string, o *giftcards.Order, step giftcards.DeliveryStep) error {
	pdf, _, err := d.s.giftEnsureAssets(ctx, rid, o)
	if err != nil {
		return err
	}
	link := d.s.giftBaseURL(ctx, rid) + "/tarjetas-regalo/t/" + o.PurchaseToken
	brand := restaurantBrandNameOrDefault(ctx, d.s, rid)
	if channel == "whatsapp" {
		return d.s.giftSendWhatsApp(ctx, rid, o, brand, link, step)
	}
	return d.s.giftSendEmail(ctx, rid, o, brand, link, pdf, step)
}

func (s *Server) giftSendEmail(ctx context.Context, rid int, o *giftcards.Order, brand, link string, pdf []byte, step giftcards.DeliveryStep) error {
	cfg, err := resolveSMTPConfigForRestaurant(ctx, s, rid)
	if err != nil || cfg.ID == 0 || !cfg.IsActive {
		return fmt.Errorf("email no configurado")
	}
	branding, _ := s.loadRestaurantBranding(ctx, rid)
	fromName, fromAddr := branding.EmailFromName, branding.EmailFromAddress
	if fromName == "" {
		fromName = brand
	}
	if fromAddr == "" {
		fromAddr = cfg.SMTPFromEmail
		if strings.EqualFold(cfg.Provider, "gmail") {
			fromAddr = cfg.GmailFromEmail
		}
	}
	if fromAddr == "" {
		return fmt.Errorf("email de origen no configurado")
	}
	att := []emailAttachment{{Filename: "tarjetas-regalo-" + o.Number + ".pdf", ContentType: "application/pdf", Data: pdf}}
	body := func(name string) string {
		html := "<p>Hola " + htmlEscape(name) + ",</p><p>Aquí tienes tus tarjetas regalo de <b>" + htmlEscape(brand) + "</b> (pedido " + o.Number + ", " +
			fmt.Sprint(o.PeopleTotal) + " personas).</p>"
		if o.Dedication != "" {
			html += "<blockquote>" + htmlEscape(o.Dedication) + "</blockquote>"
		}
		if o.CardsImageURL != "" {
			html += "<p><img src=\"" + htmlEscape(o.CardsImageURL) + "\" alt=\"Tarjetas regalo\" style=\"max-width:100%\"></p>"
		}
		return html + "<p><a href=\"" + htmlEscape(link) + "\">Ver mis tarjetas y códigos QR</a></p><p>Adjuntamos el recibo en PDF.</p>"
	}
	subject := "Tus tarjetas regalo - " + brand
	if err := step("email_buyer", func() error {
		return sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, o.BuyerEmail, subject, body(o.BuyerName), att)
	}); err != nil {
		return err
	}
	if o.SendToRecipient && o.RecipientEmail != "" {
		from := o.SenderName
		if from == "" {
			from = o.BuyerName
		}
		return step("email_recipient", func() error {
			return sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, o.RecipientEmail, from+" te regala una experiencia en "+brand, body(o.RecipientName), att)
		})
	}
	return nil
}

func (s *Server) giftSendWhatsApp(ctx context.Context, rid int, o *giftcards.Order, brand, link string, step giftcards.DeliveryStep) error {
	_, _, to, ok := normalizePhoneParts("", o.BuyerPhone)
	if !ok || to == "" {
		return fmt.Errorf("teléfono inválido")
	}
	gw, ok := s.botGatewayFor(ctx, rid)
	if !ok {
		return fmt.Errorf("WhatsApp no configurado")
	}
	text := fmt.Sprintf("¡Gracias por tu compra en %s! Pedido %s · %d personas.\nTus tarjetas regalo y códigos QR: %s", brand, o.Number, o.PeopleTotal, link)
	if err := step("whatsapp_text", func() error { return gw.SendText(ctx, to, text) }); err != nil {
		return err
	}
	if o.CardsImageURL != "" {
		if err := step("whatsapp_image", func() error {
			return gw.SendMedia(ctx, to, waMedia{Kind: "image", URL: o.CardsImageURL, Caption: "Tarjetas regalo " + o.Number})
		}); err != nil {
			return err
		}
	}
	if o.ReceiptPDFURL != "" {
		return step("whatsapp_receipt", func() error {
			return gw.SendMedia(ctx, to, waMedia{Kind: "document", URL: o.ReceiptPDFURL, Filename: "recibo-" + o.Number + ".pdf", Caption: "Recibo"})
		})
	}
	return nil
}

// runGiftCardDeliveryLoop drains the delivery queue with retries.
func (s *Server) runGiftCardDeliveryLoop(ctx context.Context) {
	s.giftCards().RunDeliveryWorker(ctx, giftDispatcher{s}, time.Minute)
}
