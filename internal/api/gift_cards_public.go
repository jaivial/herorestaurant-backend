package api

// Coordination id: gift_cards_v1.public - /api/gift-cards/* (tenant by host).

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/giftcards"
	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/integrations"
)

func (s *Server) mountGiftCardsPublic(r chi.Router) {
	r.Get("/gift-cards", s.handleGiftCardsList)
	r.Get("/gift-cards/availability", s.handleGiftCardsAvailability)
	r.Post("/gift-cards/checkout", s.handleGiftCardsCheckout)
	r.Post("/gift-cards/recover", s.handleGiftCardsRecover)
	r.Get("/gift-cards/orders/{sessionId}", s.handleGiftCardsOrderStatus)
	r.Get("/gift-cards/t/{token}", s.handleGiftCardsPurchase)
	r.Get("/gift-cards/qr/{qrToken}", s.handleGiftCardsQR)
	r.Get("/gift-cards/{slug}", s.handleGiftCardsProduct)
}

// giftPublicTenant resolves the tenant and enforces the Stripe gate (404).
func (s *Server) giftPublicTenant(w http.ResponseWriter, r *http.Request) (int, bool) {
	rid, ok := restaurantIDFromContext(r.Context())
	if !ok || !s.giftStripeReady(r.Context(), rid) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "No disponible"})
		return 0, false
	}
	return rid, true
}

func (s *Server) handleGiftCardsList(w http.ResponseWriter, r *http.Request) {
	rid, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Unknown restaurant"})
		return
	}
	ready := s.giftStripeReady(r.Context(), rid)
	products := []*giftcards.Product{}
	if ready {
		var err error
		if products, err = s.giftCards().ListProducts(r.Context(), rid, giftcards.ProductFilter{OnlyActive: true}); err != nil {
			giftWriteErr(w, err)
			return
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "products": products, "stripeReady": ready})
}

func (s *Server) handleGiftCardsProduct(w http.ResponseWriter, r *http.Request) {
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	all, err := s.giftCards().ListProducts(r.Context(), rid, giftcards.ProductFilter{OnlyActive: true})
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	slug := chi.URLParam(r, "slug")
	var product *giftcards.Product
	related := []*giftcards.Product{}
	for _, p := range all {
		if p.Slug == slug {
			product = p
		} else if len(related) < 3 {
			related = append(related, p)
		}
	}
	if product == nil {
		giftWriteErr(w, giftcards.ErrNotFound)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "product": product, "related": related})
}

// giftProductsByIDs resolves productIds=1,2 (empty = all active).
func (s *Server) giftProductsByIDs(ctx context.Context, rid int, raw string) ([]*giftcards.Product, error) {
	all, err := s.giftCards().ListProducts(ctx, rid, giftcards.ProductFilter{OnlyActive: true})
	if err != nil || strings.TrimSpace(raw) == "" {
		return all, err
	}
	want := map[string]bool{}
	for _, id := range strings.Split(raw, ",") {
		want[strings.TrimSpace(id)] = true
	}
	out := []*giftcards.Product{}
	for _, p := range all {
		if want[strconv.FormatInt(p.ID, 10)] {
			out = append(out, p)
		}
	}
	return out, nil
}

func (s *Server) handleGiftCardsAvailability(w http.ResponseWriter, r *http.Request) {
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	people, _ := strconv.Atoi(q.Get("people"))
	products, err := s.giftProductsByIDs(r.Context(), rid, q.Get("productIds"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	days, slots, err := s.giftCards().MonthAvailability(r.Context(), rid, giftCapacity{s}, q.Get("month"), people, products)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "days": days, "slots": slots})
}

func (s *Server) handleGiftCardsCheckout(w http.ResponseWriter, r *http.Request) {
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	if !s.checkScopedRateLimit("gift_checkout", httpx.ClientIP(r), rid, 10) {
		httpx.WriteJSON(w, http.StatusTooManyRequests, map[string]any{"success": false, "message": "Demasiadas solicitudes"})
		return
	}
	var req giftcards.CheckoutRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&req); err != nil {
		giftWriteErr(w, giftcards.ErrInvalid)
		return
	}
	svc := s.giftCards()
	o, products, err := svc.PrepareOrder(r.Context(), rid, giftCapacity{s}, req)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	accountID, demo, _ := s.giftConnect(r.Context(), rid)
	base := s.giftReturnBaseURL(r, rid)
	successURL := base + "/tarjetas-regalo/pedido/{CHECKOUT_SESSION_ID}"
	cancelURL := base + "/tarjetas-regalo/pedido/{CHECKOUT_SESSION_ID}?cancelled=1"
	if demo {
		sessionID := "demo_" + o.PurchaseToken
		if err := svc.AttachSession(r.Context(), o.ID, sessionID); err != nil {
			giftWriteErr(w, err)
			return
		}
		if err := s.giftFulfill(r.Context(), rid, o.ID, "demo"); err != nil {
			giftWriteErr(w, err)
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "checkoutUrl": strings.Replace(successURL, "{CHECKOUT_SESSION_ID}", sessionID, 1), "sessionId": sessionID})
		return
	}
	cli, err := s.platformStripe()
	if err != nil {
		httpx.WriteJSON(w, http.StatusFailedDependency, map[string]any{"success": false, "message": "El pago online no está disponible"})
		return
	}
	names := make([]string, 0, len(products))
	for _, it := range o.Items {
		names = append(names, fmt.Sprintf("%dx %s", it.Quantity, it.ProductName))
	}
	sess, err := cli.CreateConnectCheckout(r.Context(), integrations.ConnectCheckout{
		Account: accountID, AmountCents: int64(o.TotalCents), FeeCents: s.connectFeeFor(r.Context(), rid).applicationFeeCents(int64(o.TotalCents)),
		Currency: strings.ToLower(o.Currency), Description: "Tarjetas regalo · " + strings.Join(names, ", "),
		SuccessURL: successURL, CancelURL: cancelURL, CustomerEmail: o.BuyerEmail,
		ExpiresAtUnix: time.Now().Add(31 * time.Minute).Unix(), IdempotencyKey: "gift_" + o.PurchaseToken,
		Metadata: map[string]string{"gift_order_id": strconv.FormatInt(o.ID, 10), "restaurant_id": strconv.Itoa(rid), "coordination_id": giftcards.CoordID},
	})
	if err != nil || sess.URL == "" {
		log.Printf("[gift_cards_v1] checkout_failed restaurant=%d order=%d err=%v", rid, o.ID, err)
		_ = svc.SetOrderStatus(r.Context(), o.ID, "failed", "stripe")
		httpx.WriteJSON(w, http.StatusFailedDependency, map[string]any{"success": false, "message": "No se pudo abrir el pago con tarjeta"})
		return
	}
	if err := svc.AttachSession(r.Context(), o.ID, sess.ID); err != nil {
		giftWriteErr(w, err)
		return
	}
	log.Printf("[gift_cards_v1] checkout_created restaurant=%d order=%d session=%s", rid, o.ID, sess.ID)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "checkoutUrl": sess.URL, "sessionId": sess.ID})
}

// giftVerifySession re-reads a Checkout Session on the connected account and
// fulfills when paid. Shared by webhook and the polling status endpoint.
func (s *Server) giftVerifySession(ctx context.Context, rid int, o *giftcards.Order) error {
	if (o.Status != "pending" && o.Status != "failed") || o.StripeSessionID == "" || strings.HasPrefix(o.StripeSessionID, "demo_") {
		return nil
	}
	accountID, _, ok := s.giftConnect(ctx, rid)
	if !ok {
		return fmt.Errorf("stripe no listo")
	}
	cli, err := s.platformStripe()
	if err != nil {
		return err
	}
	sess, err := cli.RetrieveConnectCheckout(ctx, accountID, o.StripeSessionID)
	if err != nil {
		return err
	}
	if sess.PaymentStatus != "paid" || sess.AmountTotal != int64(o.TotalCents) || sess.Metadata["gift_order_id"] != strconv.FormatInt(o.ID, 10) {
		return nil
	}
	return s.giftFulfill(ctx, rid, o.ID, sess.PaymentIntent.ID)
}

func (s *Server) handleGiftCardsOrderStatus(w http.ResponseWriter, r *http.Request) {
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	svc := s.giftCards()
	o, err := svc.OrderBy(r.Context(), rid, "stripe_session_id", chi.URLParam(r, "sessionId"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	if o.Status == "pending" || o.Status == "failed" {
		if err := s.giftVerifySession(r.Context(), rid, o); err != nil {
			log.Printf("[gift_cards_v1] verify order=%d: %v", o.ID, err)
		}
		if o2, err := svc.OrderBy(r.Context(), rid, "id", o.ID); err == nil {
			o = o2
		}
	}
	out := map[string]any{"success": true, "status": o.Status}
	if o.Status == "paid" {
		out["purchaseToken"] = o.PurchaseToken
		dels, _, _ := svc.OrderDetail(r.Context(), rid, o.ID)
		list := make([]map[string]string, 0, len(dels))
		for _, d := range dels {
			list = append(list, map[string]string{"channel": d.Channel, "status": d.Status})
		}
		out["deliveries"] = list
	}
	httpx.WriteJSON(w, http.StatusOK, out)
}

func (s *Server) handleGiftCardsPurchase(w http.ResponseWriter, r *http.Request) {
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	svc := s.giftCards()
	o, err := svc.OrderBy(r.Context(), rid, "purchase_token", chi.URLParam(r, "token"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	cards, err := svc.OrderCards(r.Context(), rid, s.giftBaseURL(r.Context(), rid), o.ID)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	conditions := ""
	if len(o.Items) > 0 {
		if p, err := svc.GetProduct(r.Context(), rid, giftcards.ProductFilter{ID: o.Items[0].ProductID}); err == nil {
			conditions = p.ConditionsMD
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true,
		"order": map[string]any{"number": o.Number, "createdAt": o.CreatedAt, "buyerName": o.BuyerName, "peopleTotal": o.PeopleTotal, "totalCents": o.TotalCents, "currency": o.Currency,
			"receiptPdfUrl": o.ReceiptPDFURL, "cardsImageUrl": o.CardsImageURL},
		"cards": cards, "conditionsMd": conditions})
}

// handleGiftCardsQR is the public landing of a scanned QR: card data only
// (recipient/sender/dedication), never buyer PII nor the purchase token.
func (s *Server) handleGiftCardsQR(w http.ResponseWriter, r *http.Request) {
	if tok, isPNG := strings.CutSuffix(chi.URLParam(r, "qrToken"), ".png"); isPNG {
		s.giftServeQRPNG(w, r, tok)
		return
	}
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	c, err := s.giftCards().CardByQR(r.Context(), rid, s.giftBaseURL(r.Context(), rid), chi.URLParam(r, "qrToken"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	c.RedeemedByName = ""
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "card": c, "purchaseToken": nil})
}

// handleGiftCardsRecover re-sends paid orders by email; never leaks existence.
func (s *Server) handleGiftCardsRecover(w http.ResponseWriter, r *http.Request) {
	rid, ok := s.giftPublicTenant(w, r)
	if !ok {
		return
	}
	var req struct {
		Email string `json:"email"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&req)
	if email := strings.TrimSpace(req.Email); email != "" && s.checkScopedRateLimit("gift_recover", httpx.ClientIP(r), rid, 3) {
		svc := s.giftCards()
		if orders, _, err := svc.ListOrders(r.Context(), rid, giftcards.OrderQuery{Email: email, Status: "paid"}); err == nil {
			for i, o := range orders {
				if i >= 5 {
					break
				}
				_ = svc.QueueDelivery(r.Context(), rid, o.ID, "email", "recover")
			}
		}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

// giftHandleStripeEvent reports whether the Connect event belongs to gifts.
// A failed payment confirmation must keep the webhook eligible for retry.
func (s *Server) giftHandleStripeEvent(ctx context.Context, ev *integrations.Event) (bool, error) {
	var obj struct {
		ID            string            `json:"id"`
		Metadata      map[string]string `json:"metadata"`
		PaymentIntent string            `json:"payment_intent"`
		Refunded      bool              `json:"refunded"`
	}
	_ = json.Unmarshal(ev.Data.Object, &obj)
	svc := s.giftCards()
	switch ev.Type {
	case "checkout.session.completed":
		if obj.Metadata["gift_order_id"] == "" {
			return false, nil
		}
		o, err := svc.OrderBy(ctx, 0, "stripe_session_id", obj.ID)
		if err == nil {
			err = s.giftVerifySession(ctx, o.RestaurantID, o)
		}
		if err != nil {
			log.Printf("[gift_cards_v1] webhook_complete session=%s: %v", obj.ID, err)
		}
		return true, err
	case "payment_intent.payment_failed":
		if obj.Metadata["gift_order_id"] == "" {
			return false, nil
		}
		var id int64
		fmt.Sscan(obj.Metadata["gift_order_id"], &id)
		if o, err := svc.OrderBy(ctx, 0, "id", id); err == nil && o.Status == "pending" {
			_ = svc.SetOrderStatus(ctx, o.ID, "failed", "stripe")
		}
		return true, nil
	case "charge.refunded":
		if obj.PaymentIntent == "" {
			return false, nil
		}
		o, err := svc.OrderBy(ctx, 0, "stripe_payment_intent_id", obj.PaymentIntent)
		if err != nil {
			return false, nil
		}
		status := "partially_refunded"
		if obj.Refunded {
			status = "refunded"
		}
		_ = svc.SetOrderStatus(ctx, o.ID, status, "stripe")
		return true, nil
	}
	return false, nil
}

// giftServeQRPNG renders a card QR on the fly: fallback for qr_image_url when
// the tenant has no BunnyCDN (local/dev). Only the QR of an existing card.
func (s *Server) giftServeQRPNG(w http.ResponseWriter, r *http.Request, token string) {
	rid, ok := restaurantIDFromContext(r.Context())
	if !ok {
		http.NotFound(w, r)
		return
	}
	c, err := s.giftCards().CardByQR(r.Context(), rid, s.giftBaseURL(r.Context(), rid), token)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	b, err := giftcards.QRPNG(c.QRURL, 512)
	if err != nil {
		http.Error(w, "qr", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	w.Header().Set("Cache-Control", "public, max-age=86400")
	_, _ = w.Write(b)
}
