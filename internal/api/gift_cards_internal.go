package api

// Coordination id: gift_cards_v1.internal - /api/internal/gift-cards/* for
// Forky and the WhatsApp bot. Auth: X-Api-Token + restaurant_id explicit +
// the caller's WhatsApp jid must be in the bot's privileged allowlist.

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/giftcards"
	"preactvillacarmen/internal/httpx"
)

type giftInternalCtxKey struct{}

type giftInternalCaller struct {
	rid int
	jid string
}

func (s *Server) requireGiftInternal(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !validateInternalAPIToken(r) {
			httpx.WriteJSON(w, http.StatusUnauthorized, map[string]any{"success": false, "message": "Unauthorized"})
			return
		}
		raw := r.URL.Query().Get("restaurant_id")
		if raw == "" {
			raw = r.Header.Get("X-Restaurant-Id")
		}
		rid, _ := strconv.Atoi(strings.TrimSpace(raw))
		jid := strings.TrimSpace(r.Header.Get("X-Bot-Jid"))
		if jid == "" {
			jid = strings.TrimSpace(r.URL.Query().Get("jid"))
		}
		if rid <= 0 || jid == "" {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "restaurant_id y jid obligatorios"})
			return
		}
		if !botConversationIsPrivileged(s, s.botStoredTenantConfig(r.Context(), rid), jid, "") {
			log.Printf("[gift_cards_v1.internal] denied restaurant=%d jid=%s", rid, jid)
			httpx.WriteJSON(w, http.StatusForbidden, map[string]any{"success": false, "message": "Contacto no autorizado"})
			return
		}
		ctx := context.WithValue(withRestaurantID(r.Context(), rid), giftInternalCtxKey{}, giftInternalCaller{rid: rid, jid: jid})
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func giftInternal(r *http.Request) (int, string) {
	c, _ := r.Context().Value(giftInternalCtxKey{}).(giftInternalCaller)
	return c.rid, "wa:" + c.jid
}

func (s *Server) mountGiftCardsInternal(r chi.Router) {
	r.Route("/internal/gift-cards", func(r chi.Router) {
		r.Use(s.requireGiftInternal)
		r.Get("/products", func(w http.ResponseWriter, r *http.Request) {
			rid, _ := giftInternal(r)
			list, err := s.giftCards().ListProducts(r.Context(), rid, giftcards.ProductFilter{})
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "products": list})
		})
		r.Get("/orders", func(w http.ResponseWriter, r *http.Request) {
			rid, _ := giftInternal(r)
			q := r.URL.Query()
			page, _ := strconv.Atoi(q.Get("page"))
			list, total, err := s.giftCards().ListOrders(r.Context(), rid, giftcards.OrderQuery{Q: q.Get("q"), Status: q.Get("status"), Page: page})
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "orders": list, "total": total})
		})
		r.Get("/orders/search", func(w http.ResponseWriter, r *http.Request) {
			rid, _ := giftInternal(r)
			q := r.URL.Query()
			f := giftcards.OrderQuery{Email: q.Get("email"), Phone: q.Get("phone"), Code: q.Get("code")}
			if f.Email == "" && f.Phone == "" && f.Code == "" {
				giftWriteErr(w, giftcards.ErrInvalid)
				return
			}
			list, total, err := s.giftCards().ListOrders(r.Context(), rid, f)
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "orders": list, "total": total})
		})
		r.Get("/cards/{code}", func(w http.ResponseWriter, r *http.Request) {
			rid, _ := giftInternal(r)
			c, err := s.giftCards().CardByCode(r.Context(), rid, s.giftBaseURL(r.Context(), rid), chi.URLParam(r, "code"))
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "card": c})
		})
		r.Post("/cards/{code}/redeem", func(w http.ResponseWriter, r *http.Request) {
			rid, actor := giftInternal(r)
			c, err := s.giftCards().CardByCode(r.Context(), rid, s.giftBaseURL(r.Context(), rid), chi.URLParam(r, "code"))
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			var in giftcards.RedeemInput
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in)
			in.Actor, in.IsAdmin = actor, true // privileged allowlist == admin trust
			s.giftCardAction(w, r, rid, c.ID, "redeem", in)
		})
		r.Post("/orders/{id}/resend", func(w http.ResponseWriter, r *http.Request) {
			rid, actor := giftInternal(r)
			s.giftResend(w, r, rid, actor)
		})
		r.Post("/orders/{id}/void", func(w http.ResponseWriter, r *http.Request) {
			rid, actor := giftInternal(r)
			var in giftcards.RedeemInput
			_ = json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&in)
			in.Actor = actor
			n, err := s.giftCards().VoidOrder(r.Context(), rid, idParam(r, "id"), in)
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "voided": n})
		})
		r.Get("/stats", func(w http.ResponseWriter, r *http.Request) {
			rid, _ := giftInternal(r)
			st, err := s.giftCards().Stats(r.Context(), rid)
			if err != nil {
				giftWriteErr(w, err)
				return
			}
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "stats": st})
		})
		r.Get("/holidays", func(w http.ResponseWriter, r *http.Request) {
			rid, _ := giftInternal(r)
			s.giftHolidaysList(w, r, rid)
		})
	})
}
