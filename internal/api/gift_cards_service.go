package api

// Coordination id: gift_cards_v1 - wiring between the giftcards domain and
// the existing integrations (booking calendar, Bunny, email, WhatsApp, Stripe).

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"preactvillacarmen/internal/giftcards"
	"preactvillacarmen/internal/httpx"
)

func (s *Server) giftCards() *giftcards.Service { return giftcards.New(s.db) }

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
	closed, _, err := g.s.loadClosedDayOverrides(ctx, rid, first.Format("2006-01-02"), first.AddDate(0, 1, -1).Format("2006-01-02"))
	if err != nil {
		return nil, err
	}
	for _, d := range closed {
		c := out[d]
		c.Closed = true
		out[d] = c
	}
	return out, nil
}

// giftMirrorStripeAccount keeps restaurant_stripe_accounts (contract table)
// in sync with the sealed Connect row.
func (s *Server) giftMirrorStripeAccount(ctx context.Context, row *connectAccountRow) {
	if row == nil {
		return
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO restaurant_stripe_accounts (restaurant_id, account_id, charges_enabled, payouts_enabled, details_submitted)
		VALUES (?, ?, ?, ?, ?) ON DUPLICATE KEY UPDATE account_id = VALUES(account_id), charges_enabled = VALUES(charges_enabled),
		payouts_enabled = VALUES(payouts_enabled), details_submitted = VALUES(details_submitted)`,
		row.RestaurantID, row.AccountID, boolToTinyint(row.ChargesEnabled), boolToTinyint(row.PayoutsEnabled), boolToTinyint(row.DetailsSubmitted)); err != nil {
		log.Printf("[gift_cards_v1] stripe mirror restaurant=%d: %v", row.RestaurantID, err)
	}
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
	if err := s.db.QueryRowContext(ctx, "SELECT account_id FROM restaurant_stripe_accounts WHERE restaurant_id = ? AND charges_enabled = 1", rid).Scan(&acct); err != nil || acct == "" {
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

// giftFulfill marks an order paid (idempotent) and prepares its assets; the
// delivery worker sends email/WhatsApp from gift_card_deliveries.
func (s *Server) giftFulfill(ctx context.Context, rid int, orderID int64, paymentIntent string) error {
	o, created, err := s.giftCards().MarkPaid(ctx, orderID, paymentIntent)
	if err != nil {
		return err
	}
	if created {
		log.Printf("[gift_cards_v1] order_paid restaurant=%d order=%d", rid, o.ID)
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
		return pdf, summary, nil
	}
	dir := "gift-cards/" + o.PurchaseToken + "/"
	for _, c := range cards {
		if c.QRImageURL != "" {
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

func (d giftDispatcher) Deliver(ctx context.Context, rid int, channel string, o *giftcards.Order) error {
	pdf, _, err := d.s.giftEnsureAssets(ctx, rid, o)
	if err != nil {
		return err
	}
	link := d.s.giftBaseURL(ctx, rid) + "/tarjetas-regalo/t/" + o.PurchaseToken
	brand := restaurantBrandNameOrDefault(ctx, d.s, rid)
	if channel == "whatsapp" {
		return d.s.giftSendWhatsApp(ctx, rid, o, brand, link)
	}
	return d.s.giftSendEmail(ctx, rid, o, brand, link, pdf)
}

func (s *Server) giftSendEmail(ctx context.Context, rid int, o *giftcards.Order, brand, link string, pdf []byte) error {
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
	if err := sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, o.BuyerEmail, subject, body(o.BuyerName), att); err != nil {
		return err
	}
	if o.SendToRecipient && o.RecipientEmail != "" {
		from := o.SenderName
		if from == "" {
			from = o.BuyerName
		}
		return sendViaConfigWithAttachments(ctx, cfg, fromName, fromAddr, o.RecipientEmail, from+" te regala una experiencia en "+brand, body(o.RecipientName), att)
	}
	return nil
}

func (s *Server) giftSendWhatsApp(ctx context.Context, rid int, o *giftcards.Order, brand, link string) error {
	_, _, to, ok := normalizePhoneParts("", o.BuyerPhone)
	if !ok || to == "" {
		return fmt.Errorf("teléfono inválido")
	}
	gw, ok := s.botGatewayFor(ctx, rid)
	if !ok {
		return fmt.Errorf("WhatsApp no configurado")
	}
	text := fmt.Sprintf("¡Gracias por tu compra en %s! Pedido %s · %d personas.\nTus tarjetas regalo y códigos QR: %s", brand, o.Number, o.PeopleTotal, link)
	if err := gw.SendText(ctx, to, text); err != nil {
		return err
	}
	if o.CardsImageURL != "" {
		if err := gw.SendMedia(ctx, to, waMedia{Kind: "image", URL: o.CardsImageURL, Caption: "Tarjetas regalo " + o.Number}); err != nil {
			return err
		}
	}
	if o.ReceiptPDFURL != "" {
		return gw.SendMedia(ctx, to, waMedia{Kind: "document", URL: o.ReceiptPDFURL, Filename: "recibo-" + o.Number + ".pdf", Caption: "Recibo"})
	}
	return nil
}

// runGiftCardDeliveryLoop drains the delivery queue with retries.
func (s *Server) runGiftCardDeliveryLoop(ctx context.Context) {
	s.giftCards().RunDeliveryWorker(ctx, giftDispatcher{s}, time.Minute)
}
