package api

// Coordination id: gift_cards_v1.admin - /api/admin/gift-cards/* (bo_session),
// /api/admin/stripe/connect/* and /api/admin/holidays.

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/giftcards"
	"preactvillacarmen/internal/httpx"
)

func (s *Server) mountGiftCardsAdmin(r chi.Router) {
	// Coordination id: bo_gift_cards_acl_v1 - same policy as the pages: the
	// tarjetas_regalo section (root/admin/metre by default, open on 0.4) for the
	// panel, tarjetas_regalo or lector_qr for scan/redeem, and admin (>= 90) for
	// catalog, holiday and Stripe writes. refund/void keep their handler check.
	giftGate := s.requireBOSection(boSectionTarjetasRegalo)
	scanGate := s.requireBOAnySection(boSectionTarjetasRegalo, boSectionLectorQR)
	adminGate := s.requireBORoleImportanceAtLeast(90)
	r.Route("/gift-cards", func(r chi.Router) {
		r.Use(s.requireBOSession)
		r.With(scanGate).Get("/cards/{code}", s.handleBOGiftCard)
		r.With(scanGate).Get("/scan/{qrToken}", s.handleBOGiftScan)
		r.With(scanGate).Post("/cards/{id}/redeem", s.handleBOGiftCardAction("redeem"))
		r.With(scanGate).Post("/cards/{id}/unredeem", s.handleBOGiftCardAction("unredeem"))
		r.With(scanGate).Post("/cards/{id}/void", s.handleBOGiftCardAction("void"))
		r.Group(func(r chi.Router) {
			r.Use(giftGate)
			r.Get("/products", s.handleBOGiftProducts)
			r.Get("/products/{id}", s.handleBOGiftProduct)
			r.With(adminGate).Post("/products", s.handleBOGiftProductSave)
			r.With(adminGate).Put("/products/{id}", s.handleBOGiftProductSave)
			r.With(adminGate).Delete("/products/{id}", s.handleBOGiftProductDelete)
			r.With(adminGate).Patch("/products/{id}/active", s.handleBOGiftProductActive)
			r.Get("/orders", s.handleBOGiftOrders)
			r.Get("/orders/{id}", s.handleBOGiftOrder)
			r.Post("/orders/{id}/resend", s.handleBOGiftOrderResend)
			r.Post("/orders/{id}/refund", s.handleBOGiftOrderRefund)
			r.Get("/stats", s.handleBOGiftStats)
			r.With(adminGate).Post("/uploads", s.handleBOGiftUpload)
			r.Get("/redemptions", s.handleBOGiftRedemptions)
		})
	})
	r.With(s.requireBOSession, giftGate).Get("/stripe/connect/status", s.handleBOStripeConnectStatus)
	r.With(s.requireBOSession, giftGate, adminGate).Post("/stripe/connect/onboarding", s.handleBOGiftConnectOnboarding)
	r.With(s.requireBOSession, giftGate).Get("/holidays", s.handleBOGiftHolidays)
	r.With(s.requireBOSession, giftGate, adminGate).Post("/holidays", s.handleBOGiftHolidayAdd)
	r.With(s.requireBOSession, giftGate, adminGate).Delete("/holidays/{id}", s.handleBOGiftHolidayDelete)
	r.With(s.requireBOSession, giftGate, adminGate).Delete("/holidays", s.handleBOGiftHolidayDelete)
}

func giftAdminCtx(r *http.Request) (rid int, actor string, isAdmin bool, member *int64) {
	a, _ := boAuthFromContext(r.Context())
	actor = "bo:" + strconv.Itoa(a.User.ID)
	isAdmin = a.Role == "admin" || a.Role == "root" || a.User.isSuperadmin
	return a.ActiveRestaurantID, actor, isAdmin, a.MemberID
}

func idParam(r *http.Request, key string) int64 {
	v, _ := strconv.ParseInt(chi.URLParam(r, key), 10, 64)
	return v
}

func (s *Server) handleBOGiftProducts(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	list, err := s.giftCards().ListProducts(r.Context(), rid, giftcards.ProductFilter{})
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "products": list})
}

func (s *Server) handleBOGiftProduct(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	p, err := s.giftCards().GetProduct(r.Context(), rid, giftcards.ProductFilter{ID: idParam(r, "id")})
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "product": p})
}

func (s *Server) handleBOGiftProductSave(w http.ResponseWriter, r *http.Request) {
	rid, actor, _, _ := giftAdminCtx(r)
	var in giftcards.ProductInput
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10)).Decode(&in); err != nil {
		giftWriteErr(w, giftcards.ErrInvalid)
		return
	}
	p, err := s.giftCards().SaveProduct(r.Context(), rid, idParam(r, "id"), in, actor)
	if err != nil {
		if strings.Contains(err.Error(), "Duplicate") {
			httpx.WriteJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "Ya existe un producto con ese slug"})
			return
		}
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "product": p})
}

func (s *Server) handleBOGiftProductDelete(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	if err := s.giftCards().ArchiveProduct(r.Context(), rid, idParam(r, "id")); err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBOGiftProductActive(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	var in struct {
		IsActive bool `json:"isActive"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in)
	if err := s.giftCards().SetProductActive(r.Context(), rid, idParam(r, "id"), in.IsActive); err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "isActive": in.IsActive})
}

func (s *Server) handleBOGiftOrders(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	list, total, err := s.giftCards().ListOrders(r.Context(), rid, giftcards.OrderQuery{Q: q.Get("q"), Status: q.Get("status"), Page: page})
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "orders": list, "total": total, "page": max(page, 1), "pageSize": 25})
}

// giftOrderView is the shared order detail (admin + internal + Forky).
func (s *Server) giftOrderView(r *http.Request, rid int, orderID int64) (map[string]any, error) {
	svc := s.giftCards()
	o, err := svc.OrderBy(r.Context(), rid, "id", orderID)
	if err != nil {
		return nil, err
	}
	cards, err := svc.OrderCards(r.Context(), rid, s.giftBaseURL(r.Context(), rid), o.ID)
	if err != nil {
		return nil, err
	}
	dels, evs, err := svc.OrderDetail(r.Context(), rid, o.ID)
	if err != nil {
		return nil, err
	}
	redeemed := 0
	for _, c := range cards {
		if c.Status == "used" {
			redeemed++
		}
	}
	return map[string]any{"success": true, "order": o, "cards": cards, "deliveries": dels, "events": evs,
		"customerUrl": s.giftBaseURL(r.Context(), rid) + "/tarjetas-regalo/t/" + o.PurchaseToken,
		"cardsCount":  len(cards), "redeemedCount": redeemed}, nil
}

func (s *Server) handleBOGiftOrder(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	v, err := s.giftOrderView(r, rid, idParam(r, "id"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, v)
}

func (s *Server) handleBOGiftOrderResend(w http.ResponseWriter, r *http.Request) {
	rid, actor, _, _ := giftAdminCtx(r)
	s.giftResend(w, r, rid, actor)
}

func (s *Server) giftResend(w http.ResponseWriter, r *http.Request, rid int, actor string) {
	var in struct {
		Channel string `json:"channel"`
	}
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<10)).Decode(&in)
	if in.Channel == "" {
		in.Channel = "email"
	}
	if err := s.giftCards().QueueDelivery(r.Context(), rid, idParam(r, "id"), in.Channel, actor); err != nil {
		giftWriteErr(w, err)
		return
	}
	if !s.giftCardsQueueOnly {
		// The request ctx ends with this response; the send must outlive it.
		go s.giftCards().ProcessDeliveries(context.WithoutCancel(r.Context()), giftDispatcher{s})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "queued": true})
}

// handleBOGiftOrderRefund refunds the full payment on the connected account;
// the charge.refunded webhook (and this call) void the unredeemed cards.
func (s *Server) handleBOGiftOrderRefund(w http.ResponseWriter, r *http.Request) {
	rid, actor, isAdmin, _ := giftAdminCtx(r)
	if !isAdmin {
		httpx.WriteJSON(w, http.StatusForbidden, map[string]any{"success": false, "message": "Solo administradores"})
		return
	}
	svc := s.giftCards()
	o, err := svc.OrderBy(r.Context(), rid, "id", idParam(r, "id"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	if o.Status != "paid" && o.Status != "partially_refunded" {
		giftWriteErr(w, giftcards.ErrInvalid)
		return
	}
	if o.StripePaymentIntentID != "" && o.StripePaymentIntentID != "demo" {
		accountID, _, ok := s.giftConnect(r.Context(), rid)
		cli, err := s.platformStripe()
		if !ok || err != nil {
			httpx.WriteJSON(w, http.StatusFailedDependency, map[string]any{"success": false, "message": "Stripe no disponible"})
			return
		}
		if err := cli.CreateConnectRefund(r.Context(), accountID, o.StripePaymentIntentID, "gift_refund_"+o.PurchaseToken); err != nil {
			httpx.WriteJSON(w, http.StatusFailedDependency, map[string]any{"success": false, "message": "No se pudo reembolsar: " + err.Error()})
			return
		}
	}
	if err := svc.SetOrderStatus(r.Context(), o.ID, "refunded", actor); err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "status": "refunded"})
}

func (s *Server) handleBOGiftCard(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	c, err := s.giftCards().CardByCode(r.Context(), rid, s.giftBaseURL(r.Context(), rid), chi.URLParam(r, "code"))
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	v, err := s.giftOrderView(r, rid, c.OrderID)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	v["card"] = c
	httpx.WriteJSON(w, http.StatusOK, v)
}

func (s *Server) handleBOGiftScan(w http.ResponseWriter, r *http.Request) {
	rid, actor, _, _ := giftAdminCtx(r)
	menuID, _ := strconv.Atoi(r.URL.Query().Get("menuId"))
	res, err := s.giftCards().Scan(r.Context(), rid, s.giftBaseURL(r.Context(), rid), chi.URLParam(r, "qrToken"), menuID)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	if res.Card != nil {
		s.giftCards().LogEvent(r.Context(), s.db, &res.Card.ID, nil, "scanned", actor, `{"result":"`+res.Result+`"}`)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "result": res.Result, "card": res.Card, "order": res.Order, "rules": res.Rules})
}

// giftCardAction runs redeem/unredeem/void and answers with the fresh card.
func (s *Server) giftCardAction(w http.ResponseWriter, r *http.Request, rid int, cardID int64, action string, in giftcards.RedeemInput) {
	svc := s.giftCards()
	var already bool
	var err error
	switch action {
	case "redeem":
		already, err = svc.Redeem(r.Context(), rid, cardID, in)
	case "unredeem":
		err = svc.Unredeem(r.Context(), rid, cardID, in)
	case "void":
		err = svc.Void(r.Context(), rid, cardID, in)
	}
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	c, err := svc.CardByID(r.Context(), rid, s.giftBaseURL(r.Context(), rid), cardID)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "card": c, "alreadyRedeemed": already})
}

func (s *Server) handleBOGiftCardAction(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		rid, actor, isAdmin, member := giftAdminCtx(r)
		var in giftcards.RedeemInput
		_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in)
		in.Actor, in.IsAdmin, in.MemberID = actor, isAdmin, member
		if action == "void" && !isAdmin {
			httpx.WriteJSON(w, http.StatusForbidden, map[string]any{"success": false, "message": "Solo administradores"})
			return
		}
		s.giftCardAction(w, r, rid, idParam(r, "id"), action, in)
	}
}

func (s *Server) handleBOGiftStats(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	st, err := s.giftCards().Stats(r.Context(), rid)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "soldLast30": st.SoldLast30, "revenueLast30Cents": st.RevenueLast30Cents,
		"pendingCards": st.PendingCards, "pendingPeople": st.PendingPeople, "redeemedToday": st.RedeemedToday})
}

// handleBOGiftConnectOnboarding reuses the existing Connect onboarding and
// answers the contract shape {success, url}.
func (s *Server) handleBOGiftConnectOnboarding(w http.ResponseWriter, r *http.Request) {
	if _, _, isAdmin, _ := giftAdminCtx(r); !isAdmin {
		httpx.WriteJSON(w, http.StatusForbidden, map[string]any{"success": false, "message": "Solo administradores"})
		return
	}
	rec := &giftCaptureWriter{header: http.Header{}}
	s.handleBOStripeConnectOnboard(rec, r)
	var body map[string]any
	_ = json.Unmarshal(rec.body, &body)
	if body == nil {
		body = map[string]any{"success": false, "message": "Error"}
	}
	for _, k := range []string{"url", "onboarding_url", "link"} {
		if v, ok := body[k].(string); ok && v != "" {
			body["url"] = v
		}
	}
	code := rec.code
	if code == 0 {
		code = http.StatusOK
	}
	httpx.WriteJSON(w, code, body)
}

type giftCaptureWriter struct {
	header http.Header
	body   []byte
	code   int
}

func (c *giftCaptureWriter) Header() http.Header { return c.header }
func (c *giftCaptureWriter) Write(b []byte) (int, error) {
	c.body = append(c.body, b...)
	return len(b), nil
}
func (c *giftCaptureWriter) WriteHeader(code int) { c.code = code }

func (s *Server) handleBOGiftHolidays(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	s.giftHolidaysList(w, r, rid)
}

func (s *Server) giftHolidaysList(w http.ResponseWriter, r *http.Request, rid int) {
	q := r.URL.Query()
	from, to := q.Get("from"), q.Get("to")
	if y, err := strconv.Atoi(q.Get("year")); err == nil && y > 2000 && y < 2200 {
		from, to = strconv.Itoa(y)+"-01-01", strconv.Itoa(y)+"-12-31"
	}
	list, err := s.giftCards().ListHolidays(r.Context(), rid, from, to)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "holidays": list})
}

func (s *Server) handleBOGiftHolidayAdd(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	var h giftcards.Holiday
	_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&h)
	id, err := s.giftCards().AddHoliday(r.Context(), rid, h)
	if err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "id": id})
}

func (s *Server) handleBOGiftHolidayDelete(w http.ResponseWriter, r *http.Request) {
	rid, _, _, _ := giftAdminCtx(r)
	id := idParam(r, "id")
	if id == 0 {
		id, _ = strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
	}
	if err := s.giftCards().DeleteHoliday(r.Context(), rid, id); err != nil {
		giftWriteErr(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}
