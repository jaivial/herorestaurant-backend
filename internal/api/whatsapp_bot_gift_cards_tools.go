package api

// Coordination id: wa_bot_gift_cards_v1
//
// Gift cards (/app/tarjetas-regalo) from the privileged WhatsApp chats. Before
// this tool the bot searched admin_catalog ("gift", "tarjeta"...) and got
// total=0: the gift_cards_* assistant tools are Forky-only. ONE parameterised
// tool over the same internal/giftcards service the panel uses. Reads answer
// at once; writes go through the propose+OK flow (botProposalPersist), like
// every other destructive action of the bot. Registered in
// botToolDefsPrivilegedControl, so non-privileged chats never see it and the
// executor refuses it server-side for them.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"preactvillacarmen/internal/giftcards"
)

const botGiftCardsOp = "gift_cards"

type giftCardsBotArgs struct {
	Action    string                  `json:"action"`
	All       bool                    `json:"all,omitempty"`
	ProductID int64                   `json:"product_id,omitempty"`
	Product   *giftcards.ProductInput `json:"product,omitempty"`
	Active    *bool                   `json:"active,omitempty"`
	Q         string                  `json:"q,omitempty"`
	Email     string                  `json:"email,omitempty"`
	Phone     string                  `json:"phone,omitempty"`
	Code      string                  `json:"code,omitempty"`
	Status    string                  `json:"status,omitempty"`
	OrderID   int64                   `json:"order_id,omitempty"`
	Channel   string                  `json:"channel,omitempty"`
	Reason    string                  `json:"reason,omitempty"`
	Date      string                  `json:"date,omitempty"`
	From      string                  `json:"from,omitempty"`
	To        string                  `json:"to,omitempty"`
	Page      int                     `json:"page,omitempty"`
}

var botGiftCardsWriteActions = map[string]bool{
	"save_product": true, "set_product_active": true, "redeem": true, "unredeem": true,
	"void_card": true, "void_order": true, "resend": true, "archive_product": true,
}

var botGiftCardsReadActions = map[string]bool{
	"list_products": true, "get_product": true, "search_orders": true, "get_order": true,
	"card_status": true, "stats": true, "redemptions": true, "holidays": true,
}

// botGiftCardsActionAliases maps the verbs models invent to the real action
// (QA prod 2026-12-01: "borra la qa bot" → action=delete, 25 iterations).
var botGiftCardsActionAliases = map[string]string{
	"delete": "archive_product", "delete_product": "archive_product", "remove_product": "archive_product",
	"archive": "archive_product", "borrar": "archive_product", "eliminar": "archive_product",
	"update_product": "save_product", "create_product": "save_product", "edit_product": "save_product",
	"activate": "set_product_active", "deactivate": "set_product_active",
}

func botToolDefsGiftCards() []botToolDef {
	return []botToolDef{{
		Name: "manage_gift_cards",
		Description: "TARJETAS REGALO / gift card / vales / bonos regalo (las de /app/tarjetas-regalo: productos, compras, códigos VC-XXXX-XXXX con QR, canjes). " +
			"NUNCA respondas de memoria sobre tarjetas regalo: condiciones, precios, cifras, pedidos y estados se leen SIEMPRE con una acción en este mismo turno (las cifras cambian). " +
			"Lecturas (respuesta inmediata): list_products (all=true incluye inactivos), get_product (product_id: detalle, condiciones, menús, SEO), " +
			"search_orders (q, email, phone, code, status), get_order (order_id: tarjetas y envíos), card_status (code), stats (vendidas e ingresos 30 días, pendientes de canje, canjeadas hoy y este mes), " +
			"redemptions (date YYYY-MM-DD opcional), holidays (from, to). " +
			"Escrituras (propuesta con código 'OK <código>' salvo escritura directa): save_product (product; sin product_id crea; con product_id edita y basta mandar SOLO los campos que cambian, p. ej. {\"conditionsMd\": \"…\"}: el resto, slug incluido, se conserva), " +
			"set_product_active (product_id, active), archive_product (product_id: «borrar/eliminar» un producto = archivarlo: deja de venderse y sale del listado; las tarjetas ya emitidas siguen válidas), " +
			"redeem / unredeem / void_card (code, reason), void_order (order_id: anula las no canjeadas), resend (order_id, channel email|whatsapp). " +
			"FESTIVOS: allowHolidays=false → no vale en NINGÚN festivo salvo las fechas de holidayExceptions (holidayExceptions = festivos en los que SÍ vale). allowHolidays=true → vale en todos los festivos y holidayExceptions no se usa. " +
			"Para «no vale en Navidad» con allowHolidays=false no hay que hacer nada (o quitar esas fechas de holidayExceptions); para «que valga el 31» añade esa fecha a holidayExceptions SIN poner allowHolidays=true. " +
			"conditionsMd es texto informativo para el cliente: NO restringe días ni horarios (dilo si piden «solo findes»). No cambies campos que no te han pedido: solo toca conditionsMd si el usuario pide cambiar las condiciones; ese cambio se envía como propuesta con el diff y código OK (no se aplica al momento).",
		InputSchema: botSchema(`{"type":"object","properties":{
			"action":{"type":"string","enum":["list_products","get_product","search_orders","get_order","card_status","stats","redemptions","holidays","save_product","set_product_active","archive_product","redeem","unredeem","void_card","void_order","resend"]},
			"all":{"type":"boolean","description":"list_products: incluir inactivos"},
			"product_id":{"type":"integer"},
			"product":{"type":"object","description":"save_product: name, description, priceCents (céntimos), peoplePerCard, validityMonths, maxPerOrder, stock, allowDateSelection, requireDateSelection, allowHolidays, holidayExceptions [YYYY-MM-DD] (festivos en los que SÍ vale), menuIds [id], conditionsMd, imageUrl, seo {title, description, h1, canonicalUrl, ogImageUrl, noindex, jsonldEnabled}, isActive, sortOrder"},
			"active":{"type":"boolean"},
			"q":{"type":"string"},"email":{"type":"string"},"phone":{"type":"string"},
			"code":{"type":"string","description":"Código de la tarjeta VC-XXXX-XXXX"},
			"status":{"type":"string"},
			"order_id":{"type":"integer"},
			"channel":{"type":"string","enum":["email","whatsapp"]},
			"reason":{"type":"string"},
			"date":{"type":"string"},"from":{"type":"string"},"to":{"type":"string"},
			"page":{"type":"integer"}
		},"required":["action"]}`),
	}}
}

func (s *Server) botToolManageGiftCards(ctx context.Context, rid int, msg botWebhookMessage, input json.RawMessage) (string, error) {
	var a giftCardsBotArgs
	productRaw, err := decodeGiftCardsBotArgsRaw(input, &a)
	if err != nil {
		botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d decode_error=%q", rid, err.Error())
		return botJSON(map[string]any{"error": "argumentos ilegibles: " + err.Error() + ". Revisa los tipos (números sin comillas, booleanos true/false, menuIds [id]) y vuelve a llamar."}), nil
	}
	a.Action = strings.ToLower(strings.TrimSpace(a.Action))
	if alias, ok := botGiftCardsActionAliases[a.Action]; ok {
		if a.Action == "activate" || a.Action == "deactivate" {
			v := a.Action == "activate"
			a.Active = &v
		}
		a.Action = alias
	}
	a.Code = strings.ToUpper(strings.TrimSpace(a.Code))
	if !botGiftCardsReadActions[a.Action] && !botGiftCardsWriteActions[a.Action] {
		// Before the actor check: an invented action must not read as "no autorizado".
		return botJSON(map[string]any{"error": "acción no válida «" + a.Action + "»: usa list_products, get_product, search_orders, get_order, card_status, stats, redemptions, holidays, save_product, set_product_active, archive_product, redeem, unredeem, void_card, void_order o resend", "terminal": true}), nil
	}
	actor, origin, ok := s.botPrivilegedControlAuthorize(ctx, rid, msg)
	if !ok {
		botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d denied=actor action=%s", rid, a.Action)
		return botJSON(map[string]any{"error": "no autorizado para gestionar tarjetas regalo desde este chat", "terminal": true}), nil
	}
	botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d action=%s", rid, a.Action)
	if botGiftCardsWriteActions[a.Action] && strings.TrimSpace(msg.Text) != "" && !botTextHasWriteIntent(msg.Text) {
		botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d write_blocked_no_intent action=%s", rid, a.Action)
		return botJSON(map[string]any{"error": "el mensaje del usuario es una consulta, no pide ningún cambio: NO modifiques nada. Responde con la lectura y, si crees que quería un cambio, pregúntale antes.", "terminal": true}), nil
	}
	conditionsNote, conditionsDiff := "", ""
	if a.Action == "save_product" && a.ProductID > 0 && a.Product != nil {
		cur, err := s.giftCards().GetProduct(ctx, rid, giftcards.ProductFilter{ID: a.ProductID})
		if err != nil || cur == nil {
			return botJSON(map[string]any{"error": "producto no encontrado"}), nil
		}
		merged, err := mergeGiftCardsBotProduct(*cur, productRaw)
		if err != nil {
			return botJSON(map[string]any{"error": "argumentos ilegibles: " + err.Error()}), nil
		}
		a.Product = merged
		botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d merged_edit product_id=%d slug=%s", rid, a.ProductID, merged.Slug)
		// wa_bot_gift_cards_conditions_guard_v1: the conditions text only
		// changes when the user's message asks for it, and then never as a
		// direct write: the diff goes out as a proposal with an OK code.
		if merged.ConditionsMD != cur.ConditionsMD {
			if !botTextAsksConditions(msg.Text) {
				merged.ConditionsMD = cur.ConditionsMD
				conditionsNote = "conditionsMd NO se ha cambiado: el usuario no pidió tocar las condiciones. No lo menciones como cambio."
				botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d conditions_dropped product_id=%d", rid, a.ProductID)
			} else {
				conditionsDiff = botConditionsDiff(cur.ConditionsMD, merged.ConditionsMD)
				ctx = botWithForceProposal(ctx)
				botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d conditions_proposal product_id=%d", rid, a.ProductID)
			}
		}
	}
	if !botGiftCardsWriteActions[a.Action] {
		v, err := s.botGiftCardsRead(ctx, rid, a)
		if err != nil {
			return botJSON(map[string]any{"error": err.Error()}), nil
		}
		return botJSON(map[string]any{"tool": "manage_gift_cards", "action": a.Action, "result": v}), nil
	}
	preview, err := s.botGiftCardsPreview(ctx, rid, a)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	code, err := botSpecialNewCode()
	if err != nil {
		return botJSON(map[string]any{"error": "no se pudo generar el código de confirmación"}), nil
	}
	dedup := fmt.Sprintf("%s:%s:%d:%d:%s", botGiftCardsOp, a.Action, a.ProductID, a.OrderID, a.Code)
	if conditionsDiff != "" {
		preview += ".\nCambios en las condiciones:\n" + conditionsDiff
	}
	out, perr := s.botProposalPersist(ctx, rid, msg, botGiftCardsOp, 0, a, dedup, actor, origin, "", "", "Propuesta: "+preview+"\nNada está aplicado todavía.", code)
	if conditionsNote != "" && perr == nil {
		var m map[string]any
		if json.Unmarshal([]byte(out), &m) == nil {
			m["aviso"] = conditionsNote
			out = botJSON(m)
		}
	}
	return out, perr
}

func (s *Server) botGiftCardsRead(ctx context.Context, rid int, a giftCardsBotArgs) (any, error) {
	gc := s.giftCards()
	switch a.Action {
	case "list_products":
		return gc.ListProducts(ctx, rid, giftcards.ProductFilter{OnlyActive: !a.All})
	case "get_product":
		if a.ProductID <= 0 {
			return nil, errors.New("falta product_id (usa list_products)")
		}
		return gc.GetProduct(ctx, rid, giftcards.ProductFilter{ID: a.ProductID})
	case "search_orders":
		list, total, err := gc.ListOrders(ctx, rid, giftcards.OrderQuery{Q: a.Q, Email: a.Email, Phone: a.Phone, Code: a.Code, Status: a.Status, Page: a.Page})
		return map[string]any{"orders": list, "total": total}, err
	case "get_order":
		if a.OrderID <= 0 {
			return nil, errors.New("falta order_id (usa search_orders)")
		}
		cards, err := gc.OrderCards(ctx, rid, s.giftBaseURL(ctx, rid), a.OrderID)
		if err != nil {
			return nil, err
		}
		deliveries, events, err := gc.OrderDetail(ctx, rid, a.OrderID)
		return map[string]any{"cards": cards, "deliveries": deliveries, "events": events}, err
	case "card_status":
		if a.Code == "" {
			return nil, errors.New("falta code")
		}
		return gc.CardByCode(ctx, rid, s.giftBaseURL(ctx, rid), a.Code)
	case "stats":
		st, err := gc.Stats(ctx, rid)
		if err != nil {
			return nil, err
		}
		now := time.Now()
		month := 0
		for d := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()); !d.After(now); d = d.AddDate(0, 0, 1) {
			_, n, err := gc.Redemptions(ctx, rid, d.Format("2006-01-02"), 1)
			if err != nil {
				break
			}
			month += n
		}
		return map[string]any{"stats": st, "redeemedThisMonth": month}, nil
	case "redemptions":
		list, total, err := gc.Redemptions(ctx, rid, a.Date, a.Page)
		return map[string]any{"redemptions": list, "total": total}, err
	case "holidays":
		if a.From == "" {
			a.From = time.Now().Format("2006-01-02")
		}
		if a.To == "" {
			a.To = time.Now().AddDate(1, 0, 0).Format("2006-01-02")
		}
		return gc.ListHolidays(ctx, rid, a.From, a.To)
	}
	return nil, errors.New("acción no válida: list_products, get_product, search_orders, get_order, card_status, stats, redemptions, holidays o una escritura")
}

func (s *Server) botGiftCardsPreview(ctx context.Context, rid int, a giftCardsBotArgs) (string, error) {
	gc := s.giftCards()
	switch a.Action {
	case "save_product":
		if a.Product == nil || strings.TrimSpace(a.Product.Name) == "" {
			return "", errors.New("falta product con al menos name y priceCents")
		}
		p := a.Product
		verb := "crear el producto de tarjeta regalo"
		if a.ProductID > 0 {
			if _, err := gc.GetProduct(ctx, rid, giftcards.ProductFilter{ID: a.ProductID}); err != nil {
				return "", errors.New("producto no encontrado")
			}
			verb = fmt.Sprintf("editar el producto #%d", a.ProductID)
		}
		return fmt.Sprintf("%s «%s»: %s, %d persona(s), activo=%t", verb, p.Name, botEuro(float64(p.PriceCents)/100), max(p.PeoplePerCard, 1), p.IsActive), nil
	case "set_product_active":
		if a.Active == nil {
			return "", errors.New("falta active")
		}
		p, err := gc.GetProduct(ctx, rid, giftcards.ProductFilter{ID: a.ProductID})
		if err != nil {
			return "", errors.New("producto no encontrado")
		}
		return fmt.Sprintf("%s el producto «%s»", map[bool]string{true: "activar", false: "desactivar"}[*a.Active], p.Name), nil
	case "archive_product":
		if a.ProductID <= 0 {
			return "", errors.New("falta product_id (usa list_products con all=true)")
		}
		p, err := gc.GetProduct(ctx, rid, giftcards.ProductFilter{ID: a.ProductID})
		if err != nil || p == nil {
			return "", errors.New("producto no encontrado (usa list_products con all=true)")
		}
		return fmt.Sprintf("archivar el producto «%s» (deja de venderse y sale del listado; las tarjetas emitidas siguen válidas)", p.Name), nil
	case "redeem", "unredeem", "void_card":
		if a.Code == "" {
			return "", errors.New("falta code")
		}
		c, err := gc.CardByCode(ctx, rid, s.giftBaseURL(ctx, rid), a.Code)
		if err != nil {
			return "", errors.New("tarjeta no encontrada")
		}
		verb := map[string]string{"redeem": "canjear", "unredeem": "deshacer el canje de", "void_card": "anular"}[a.Action]
		return fmt.Sprintf("%s la tarjeta %s (%s, %d persona(s), estado %s)", verb, c.Code, c.ProductName, c.PeoplePerCard, c.Status), nil
	case "void_order":
		if a.OrderID <= 0 {
			return "", errors.New("falta order_id")
		}
		return fmt.Sprintf("anular las tarjetas no canjeadas del pedido #%d (no reembolsa)", a.OrderID), nil
	case "resend":
		if a.OrderID <= 0 {
			return "", errors.New("falta order_id")
		}
		return fmt.Sprintf("reenviar las tarjetas del pedido #%d por %s", a.OrderID, botGiftChannel(a.Channel)), nil
	}
	return "", errors.New("acción no válida")
}

func botGiftChannel(ch string) string {
	if ch == "whatsapp" {
		return ch
	}
	return "email"
}

// botGiftCardsExecute applies an approved proposal (op "gift_cards"). The
// claim commits before the write (invoice pattern): resends reach clients.
func (s *Server) botGiftCardsExecute(ctx context.Context, tx *sql.Tx, rid int, p botSpecialProposalRow) (string, error) {
	var a giftCardsBotArgs
	if err := json.Unmarshal([]byte(p.Args), &a); err != nil {
		return "", errors.New("propuesta ilegible")
	}
	if err := tx.Commit(); err != nil {
		return "", errors.New("error interno")
	}
	out, err := s.botGiftCardsApply(ctx, rid, a)
	botCheckpoint("wa_bot_gift_cards_v1", "restaurant_id=%d applied action=%s err=%v", rid, a.Action, err)
	return out, err
}

func (s *Server) botGiftCardsApply(ctx context.Context, rid int, a giftCardsBotArgs) (string, error) {
	gc := s.giftCards()
	ri := giftcards.RedeemInput{Actor: "whatsapp_bot", Reason: a.Reason, IsAdmin: true}
	switch a.Action {
	case "save_product":
		if a.Product == nil {
			return "", errors.New("falta product")
		}
		p, err := gc.SaveProduct(ctx, rid, a.ProductID, *a.Product, "whatsapp_bot")
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Aplicado: producto #%d «%s» guardado. %s", p.ID, p.Name, botGiftCardsHolidaySummary(p)), nil
	case "archive_product":
		if a.ProductID <= 0 {
			return "", errors.New("falta product_id")
		}
		if err := gc.ArchiveProduct(ctx, rid, a.ProductID); err != nil {
			return "", errors.New("no se pudo archivar (¿ya estaba archivado?)")
		}
		return fmt.Sprintf("Aplicado: producto #%d archivado (ya no se vende ni aparece en el listado).", a.ProductID), nil
	case "set_product_active":
		if a.Active == nil {
			return "", errors.New("falta active")
		}
		if err := gc.SetProductActive(ctx, rid, a.ProductID, *a.Active); err != nil {
			return "", err
		}
		return fmt.Sprintf("Aplicado: producto #%d activo=%t.", a.ProductID, *a.Active), nil
	case "redeem", "unredeem", "void_card":
		c, err := gc.CardByCode(ctx, rid, s.giftBaseURL(ctx, rid), a.Code)
		if err != nil {
			return "", errors.New("tarjeta no encontrada")
		}
		switch a.Action {
		case "redeem":
			already, err := gc.Redeem(ctx, rid, c.ID, ri)
			if err != nil {
				return "", err
			}
			if already {
				return "La tarjeta " + c.Code + " ya estaba canjeada.", nil
			}
			return "Aplicado: tarjeta " + c.Code + " canjeada.", nil
		case "unredeem":
			if err := gc.Unredeem(ctx, rid, c.ID, ri); err != nil {
				return "", err
			}
			return "Aplicado: tarjeta " + c.Code + " vuelve a estar disponible.", nil
		default:
			if err := gc.Void(ctx, rid, c.ID, ri); err != nil {
				return "", err
			}
			return "Aplicado: tarjeta " + c.Code + " anulada.", nil
		}
	case "void_order":
		n, err := gc.VoidOrder(ctx, rid, a.OrderID, ri)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("Aplicado: %d tarjeta(s) del pedido #%d anuladas.", n, a.OrderID), nil
	case "resend":
		ch := botGiftChannel(a.Channel)
		if err := gc.QueueDelivery(ctx, rid, a.OrderID, ch, "whatsapp_bot"); err != nil {
			return "", err
		}
		return fmt.Sprintf("Aplicado: reenvío del pedido #%d por %s en cola.", a.OrderID, ch), nil
	}
	return "", errors.New("acción no válida")
}
