package api

// Coordination id: gift_cards_v1.forky - assistant tools over the same
// giftcards service used by the panel and the internal endpoints.

import (
	"context"
	"encoding/json"
	"errors"

	"preactvillacarmen/internal/giftcards"
)

type giftToolFn func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error)

func giftReadTool(name, desc, schema string, fn giftToolFn) assistantTool {
	return assistantTool{Name: name, Description: desc, Section: "reservas", BackofficeOnly: true, Schema: json.RawMessage(schema),
		Handler: func(s *Server, ctx context.Context, rid int, input json.RawMessage) (string, error) {
			var in giftToolInput
			_ = json.Unmarshal(input, &in)
			v, err := fn(s, ctx, rid, in)
			if err != nil {
				return "", err
			}
			return botJSON(v), nil
		}}
}

// giftWriteTool adds the one-shot confirmation token flow.
func giftWriteTool(name, desc, schema string, fn giftToolFn) assistantTool {
	t := giftReadTool(name, desc+" Primero confirmed=false (vista previa) y luego confirmed=true con confirmation_token.", schema, fn)
	t.Write, t.Confirm = true, true
	t.Handler = func(s *Server, ctx context.Context, rid int, input json.RawMessage) (string, error) {
		var in giftToolInput
		if err := json.Unmarshal(input, &in); err != nil {
			return "", errors.New("entrada inválida")
		}
		if !in.Confirmed {
			return s.assistantRequireConfirmation(rid, name, input)
		}
		if err := s.assistantConsumeConfirmation(in.ConfirmationToken, rid, name, input); err != nil {
			return "", err
		}
		v, err := fn(s, ctx, rid, in)
		if err != nil {
			return "", err
		}
		return botJSON(v), nil
	}
	return t
}

const (
	giftCodeSchema  = `{"type":"object","properties":{"code":{"type":"string","description":"Código VC-XXXX-XXXX"},"reason":{"type":"string"},"confirmed":{"type":"boolean"},"confirmation_token":{"type":"string"}},"required":["code"]}`
	giftOrderSchema = `{"type":"object","properties":{"order_id":{"type":"integer"},"channel":{"type":"string","enum":["email","whatsapp"]},"reason":{"type":"string"},"confirmed":{"type":"boolean"},"confirmation_token":{"type":"string"}},"required":["order_id"]}`
)

func init() {
	assistantToolRegistry = append(assistantToolRegistry,
		giftReadTool("gift_cards_products", "Lista los productos de tarjetas regalo (precio, personas, validez, activo).", `{"type":"object","properties":{}}`,
			func(s *Server, ctx context.Context, rid int, _ giftToolInput) (any, error) {
				return s.giftCards().ListProducts(ctx, rid, giftcards.ProductFilter{})
			}),
		giftReadTool("gift_cards_search_orders", "Busca pedidos de tarjetas regalo por email, teléfono, código de tarjeta o texto libre.",
			`{"type":"object","properties":{"q":{"type":"string"},"email":{"type":"string"},"phone":{"type":"string"},"code":{"type":"string"},"status":{"type":"string"}}}`,
			func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error) {
				list, total, err := s.giftCards().ListOrders(ctx, rid, giftcards.OrderQuery{Q: in.Q, Email: in.Email, Phone: in.Phone, Code: in.Code, Status: in.Status})
				return map[string]any{"orders": list, "total": total}, err
			}),
		giftReadTool("gift_cards_card", "Ficha de una tarjeta regalo por código: estado (available/used/expired/voided), personas, caducidad.", giftCodeSchema,
			func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error) {
				return s.giftCards().CardByCode(ctx, rid, s.giftBaseURL(ctx, rid), in.Code)
			}),
		giftReadTool("gift_cards_stats", "Estadísticas de tarjetas regalo: vendidas 30 días, ingresos, pendientes de canje, canjeadas hoy.", `{"type":"object","properties":{}}`,
			func(s *Server, ctx context.Context, rid int, _ giftToolInput) (any, error) {
				return s.giftCards().Stats(ctx, rid)
			}),
		giftReadTool("gift_cards_holidays", "Lista festivos (ES, CV, locales) y fechas importantes entre from y to (YYYY-MM-DD).",
			`{"type":"object","properties":{"from":{"type":"string"},"to":{"type":"string"}}}`,
			func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error) {
				return s.giftCards().ListHolidays(ctx, rid, in.From, in.To)
			}),
		giftWriteTool("gift_cards_redeem", "Canjea (marca como usada) una tarjeta regalo por código. Idempotente.", giftCodeSchema,
			func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error) {
				c, err := s.giftCards().CardByCode(ctx, rid, s.giftBaseURL(ctx, rid), in.Code)
				if err != nil {
					return nil, err
				}
				already, err := s.giftCards().Redeem(ctx, rid, c.ID, giftcards.RedeemInput{Actor: "forky", Reason: in.Reason})
				return map[string]any{"code": c.Code, "redeemed": err == nil, "alreadyRedeemed": already}, err
			}),
		giftWriteTool("gift_cards_resend", "Reenvía las tarjetas de un pedido por email o WhatsApp.", giftOrderSchema,
			func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error) {
				ch := in.Channel
				if ch == "" {
					ch = "email"
				}
				return map[string]any{"queued": true}, s.giftCards().QueueDelivery(ctx, rid, in.OrderID, ch, "forky")
			}),
		giftWriteTool("gift_cards_void_order", "Anula todas las tarjetas no canjeadas de un pedido (no reembolsa).", giftOrderSchema,
			func(s *Server, ctx context.Context, rid int, in giftToolInput) (any, error) {
				n, err := s.giftCards().VoidOrder(ctx, rid, in.OrderID, giftcards.RedeemInput{Actor: "forky", Reason: in.Reason})
				return map[string]any{"voided": n}, err
			}),
	)
}

type giftToolInput struct {
	Q                 string `json:"q"`
	Email             string `json:"email"`
	Phone             string `json:"phone"`
	Code              string `json:"code"`
	Status            string `json:"status"`
	From              string `json:"from"`
	To                string `json:"to"`
	Reason            string `json:"reason"`
	Channel           string `json:"channel"`
	OrderID           int64  `json:"order_id"`
	Confirmed         bool   `json:"confirmed"`
	ConfirmationToken string `json:"confirmation_token"`
}
