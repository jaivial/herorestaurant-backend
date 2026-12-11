package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Coordination id: wa_bot_management_group_v1
//
// Every case that used to send the manager's contact card (same day, extras,
// allergens, events, special-date bookings, anger, cannot-handle, repeated
// topic, send_contact tool) now:
//   1. forwards ONE message per customer issue to the restaurant's WhatsApp
//      group ("Bot Alquería"): customer phone, name, request, booking details
//      and request date/time;
//   2. tells the customer, in their language, that the request was sent to
//      the management team, who will contact them soon, and asks if there is
//      anything else the bot can do.
// Duplicate detection: the pipeline asks Jev whether the new message is the
// same issue as one already forwarded (management_requests); a repeat is not
// forwarded again and the customer gets a friendly "the team already has your
// request" reply instead. If the group cannot be reached, the old contact card
// is sent so the customer is never left without a human path.

const botDefaultManagementGroup = "Bot Alquería"

// botManagementDedupWindow bounds how long a forwarded issue counts as open.
const botManagementDedupWindow = 7 * 24 * time.Hour

var botGroupJIDCache = struct {
	sync.Mutex
	byRID map[int]botGroupJIDEntry
}{byRID: map[int]botGroupJIDEntry{}}

type botGroupJIDEntry struct {
	jid string
	at  time.Time
}

// botManagementGroupJID resolves the management group id for a restaurant:
// tenant config JID > cached lookup by name on the Evolution instance.
func (s *Server) botManagementGroupJID(ctx context.Context, restaurantID int, tenant botTenantConfig) string {
	if j := strings.TrimSpace(tenant.ManagementGroupJID); strings.HasSuffix(j, "@g.us") {
		return j
	}
	name := strings.TrimSpace(tenant.ManagementGroupName)
	if name == "" {
		name = botDefaultManagementGroup
	}
	botGroupJIDCache.Lock()
	if e, ok := botGroupJIDCache.byRID[restaurantID]; ok && time.Since(e.at) < 30*time.Minute {
		botGroupJIDCache.Unlock()
		return e.jid
	}
	botGroupJIDCache.Unlock()
	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return ""
	}
	evo, ok := gw.(*evolutionGateway)
	if !ok {
		return ""
	}
	reqCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	// Evolution returns a JSON array; uazapiJSONRequest wraps non-object bodies.
	_, code, raw, err := s.uazapiJSONRequest(reqCtx, strings.TrimRight(evo.baseURL, "/")+"/group/fetchAllGroups/"+evo.instanceName+"?getParticipants=false", http.MethodGet, map[string]string{"apikey": evo.apiKey}, nil)
	if err != nil || code < 200 || code >= 300 {
		botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d group_lookup_failed code=%d err=%v", restaurantID, code, err)
		return ""
	}
	jid := botFindGroupJID(raw, name)
	if jid != "" {
		botGroupJIDCache.Lock()
		botGroupJIDCache.byRID[restaurantID] = botGroupJIDEntry{jid: jid, at: time.Now()}
		botGroupJIDCache.Unlock()
	} else {
		botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d group_not_found name=%q", restaurantID, name)
	}
	return jid
}

// botFindGroupJID picks the group whose subject matches name (accent- and
// case-insensitive) from the Evolution fetchAllGroups JSON array.
func botFindGroupJID(raw, name string) string {
	var groups []struct {
		ID      string `json:"id"`
		Subject string `json:"subject"`
	}
	if err := json.Unmarshal([]byte(raw), &groups); err != nil {
		return ""
	}
	want := normalizeBotIntentText(name)
	for _, g := range groups {
		if normalizeBotIntentText(g.Subject) == want && strings.HasSuffix(g.ID, "@g.us") {
			return g.ID
		}
	}
	return ""
}

// botManagementReasonLabel is the human title of the request shown to the
// management team (icon + text, no internal codes).
var botManagementReasonLabel = map[string]string{
	"same_day":             "📅 Gestión de una reserva para HOY",
	"extras":               "🍾 Cambio de extras de la reserva",
	"allergens":            "⚠️ Consulta de alérgenos o ingredientes",
	"event_booking":        "🎉 Reserva de evento",
	"special_date_booking": "🎄 Cambio en una reserva de fecha especial",
	"human_anger":          "😠 Cliente molesto o que pide hablar con alguien",
	"human_cannot":         "❓ Consulta que el asistente no puede resolver",
	"human_repeat":         "🔁 El cliente insiste en un tema ya derivado",
	"agent_contact":        "🙋 El cliente necesita que le atienda una persona",
	"provider_failure":     "⚠️ Fallo técnico del asistente: petición pendiente",
}

// botOperationLabel turns the internal operation / intent code into plain
// Spanish for the group message; unknown codes are dropped (never shown raw).
func botOperationLabel(op string) string {
	switch strings.TrimSpace(op) {
	case "create_booking":
		return "Quiere hacer una reserva nueva"
	case "modify_booking":
		return "Quiere modificar su reserva"
	case "cancel_booking":
		return "Quiere cancelar su reserva"
	case "special_needs_request":
		return "Pide una necesidad especial para la reserva"
	case "extras":
		return "Pide cambiar los extras de la reserva"
	case "rice":
		return "Consulta sobre el arroz de la reserva"
	case "booking_status":
		return "Pregunta por su reserva"
	case "invoice_payment":
		return "Factura, pago o devolución"
	case "lost_item":
		return "Ha perdido u olvidado un objeto"
	case "gift_voucher":
		return "Pregunta por tarjetas o vales regalo"
	case "job_application":
		return "Busca trabajo"
	case "supplier":
		return "Proveedor o comercial"
	case "event_inquiry", "group_booking":
		return "Quiere organizar un evento o grupo"
	case "complaint":
		return "Queja"
	case "human":
		return "Quiere hablar con una persona"
	}
	return ""
}

// botGroupDivider separates the blocks of the group message.
const botGroupDivider = "━━━━━━━━━━━━━━━"

// botManagementGroupText renders a readable, WhatsApp-formatted group
// message: title, customer, request, bookings and time, in separate blocks.
func (s *Server) botManagementGroupText(ctx context.Context, restaurantID int, msg botWebhookMessage, reason, detail string) string {
	var b strings.Builder
	label := botManagementReasonLabel[reason]
	if label == "" {
		label = "🙋 Solicitud de cliente"
	}
	b.WriteString("🔔 *NUEVA SOLICITUD DE CLIENTE*\n")
	b.WriteString(label + "\n")
	b.WriteString(botGroupDivider + "\n\n")

	b.WriteString("👤 *Cliente*\n")
	name := strings.TrimSpace(msg.PushName)
	if name == "" || name == "Cliente" {
		name = "Sin nombre en WhatsApp"
	}
	fmt.Fprintf(&b, "%s\n", name)
	fmt.Fprintf(&b, "📞 %s\n\n", botFormatPhoneDisplay(msg.Sender))

	b.WriteString("💬 *Lo que pide*\n")
	req := strings.TrimSpace(msg.Text)
	if msg.Transcribed {
		b.WriteString("_(nota de voz transcrita)_\n")
	}
	// Full texts: the group is for staff and WhatsApp allows 65k chars; the
	// old 300-byte cut ended the AI summary with "..." mid-sentence (and could
	// split a UTF-8 letter). Only a very generous rune-safe cap remains.
	fmt.Fprintf(&b, "“%s”\n", botClipRunes(req, 2000))
	if d := strings.TrimSpace(detail); d != "" {
		fmt.Fprintf(&b, "\n📝 %s\n", botClipRunes(d, 2000))
	}
	b.WriteString("\n")

	bookings, _ := s.botFindBookings(ctx, restaurantID, msg.Sender)
	if len(bookings) == 0 {
		b.WriteString("📋 *Reservas*\nNo tiene reservas próximas con este teléfono.\n\n")
	} else {
		if len(bookings) == 1 {
			b.WriteString("📋 *Su reserva:*\n")
		} else {
			fmt.Fprintf(&b, "📋 *Sus reservas (%d):*\n", len(bookings))
		}
		for i, bk := range bookings {
			if len(bookings) > 1 {
				fmt.Fprintf(&b, "\n*Reserva %d*\n", i+1)
			}
			botWriteBookingField(&b, "Fecha", botCapitalize(botFormatISODateES(bk.Date)))
			botWriteBookingField(&b, "Hora", bk.Time)
			people := fmt.Sprintf("%d personas", bk.People)
			if bk.People == 1 {
				people = "1 persona"
			}
			botWriteBookingField(&b, "Comensales", people)
			botWriteBookingField(&b, "A nombre de", strings.TrimSpace(bk.Name))
			if bk.SpecialDateTitle != "" {
				botWriteBookingField(&b, "Fecha especial", bk.SpecialDateTitle)
			}
			if bk.IsEvent {
				botWriteBookingField(&b, "Tipo", "Reserva de evento")
			}
			comment := strings.TrimSpace(bk.Commentary)
			if comment == "" {
				comment = "Sin comentarios"
			}
			botWriteBookingField(&b, "Comentarios", botClipRunes(comment, 1000))
		}
		b.WriteString("\n")
	}

	if reason == "same_day" {
		// Coordination id: wa_bot_same_day_card_v1
		b.WriteString("📞 *Aviso:* como la gestión es para HOY, al cliente se le ha enviado la tarjeta de contacto del restaurante para que llame hoy mismo.\n\n")
	}
	b.WriteString(botGroupDivider + "\n")
	fmt.Fprintf(&b, "🕐 %s\n", botCapitalize(time.Now().In(boMadridTZ).Format("02/01/2006 · 15:04")))
	b.WriteString("_Os dejo su tarjeta de contacto a continuación 👇_")
	return b.String()
}

// botWriteBookingField writes one "- Label:\nvalue" list item.
func botWriteBookingField(b *strings.Builder, label, value string) {
	fmt.Fprintf(b, "- %s:\n%s\n", label, strings.TrimSpace(value))
}

// botClipRunes caps a text at max characters without splitting a letter,
// ending with "…" only when something was actually removed.
func botClipRunes(t string, max int) string {
	r := []rune(t)
	if len(r) <= max {
		return t
	}
	return strings.TrimSpace(string(r[:max])) + "…"
}

func botCapitalize(s string) string {
	if s == "" {
		return s
	}
	r := []rune(s)
	return strings.ToUpper(string(r[0])) + string(r[1:])
}

// Contextual first sentence per reason, before the acknowledgement.
var botManagementPrefix = map[string][2]string{
	"same_day":             {"Soy un asistente de reservas con Inteligencia Artificial y no puedo crear, modificar ni cancelar reservas para el día de hoy.", "I'm an AI booking assistant and I can't create, change or cancel bookings for today."},
	"extras":               {"Soy un asistente de reservas con Inteligencia Artificial y no puedo añadir ni modificar los extras de la reserva: esa gestión la hace el restaurante.", "I'm an AI booking assistant and I can't add or change booking extras: the restaurant handles that."},
	"allergens":            {"Soy un asistente de reservas con Inteligencia Artificial y no dispongo de información fiable sobre ingredientes ni alérgenos; por seguridad alimentaria debe confirmarlo el restaurante.", "I'm an AI booking assistant and I don't have reliable ingredient or allergen information; for food safety the restaurant must confirm it."},
	"event_booking":        {"Como se trata de una reserva especial, los detalles se acuerdan directamente con la gestión del restaurante.", "As this is a special booking, the details are agreed directly with the restaurant management."},
	"special_date_booking": {"Tu reserva es para una fecha especial y, como asistente con Inteligencia Artificial, no puedo modificarla ni cancelarla.", "Your booking is for a special date and, as an AI assistant, I can't change or cancel it."},
	// Coordination id: special_date_whatsapp_only_v1
	"special_date_whatsapp_only": {"Las reservas de esta fecha especial las gestiona directamente el equipo del restaurante por WhatsApp.", "Bookings for this special date are handled directly by the restaurant team over WhatsApp."},
	"human_anger":                {"Siento mucho que no te haya podido ayudar como esperabas 🙏.", "I'm really sorry I couldn't help you as you expected 🙏."},
	"human_cannot":               {"Esta consulta no la puedo resolver con seguridad y prefiero no darte una respuesta equivocada.", "I can't answer this safely and I'd rather not give you a wrong answer."},
	// wa_bot_hard_policy_v1
	botReasonHorizon: {"Solo puedo gestionar reservas con un máximo de 35 días de antelación; para fechas posteriores tienes que hablar directamente con la gestión del restaurante.", "I can only handle bookings up to 35 days ahead; for later dates please contact the restaurant management directly."},
	botReasonEvent:   {"Los eventos y celebraciones (comuniones, bodas, bautizos, cumpleaños…), sus menús y presupuestos se gestionan directamente con la gestión del restaurante.", "Events and celebrations (communions, weddings, baptisms, birthdays…), their menus and quotes are handled directly by the restaurant management."},
}

// botPolicyReasons are the hard policies of wa_bot_hard_policy_v1: their card
// is ONLY the configured management phone (branding.ManagementPhone); with no
// management phone the customer gets the referral text and no card, never the
// card of another contact.
var botPolicyReasons = map[string]bool{botReasonHorizon: true, botReasonEvent: true}

// botSendReasonCard sends the contact card a reason requires (same-day chain
// for same_day, management phone only for the hard policies). Reports
// whether a card was sent.
func (s *Server) botSendReasonCard(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig, reason string) bool {
	switch {
	case reason == "same_day":
		s.botSendSameDayManagementCard(ctx, restaurantID, msg, tenant)
		return true
	case botPolicyReasons[reason]:
		phone := s.botManagementPhone(ctx, restaurantID)
		if phone == "" {
			botCheckpoint("wa_bot_hard_policy_v1", "restaurant_id=%d sender=%s reason=%s card=none no_management_phone", restaurantID, msg.Sender, reason)
			return false
		}
		_, err := s.botSendContactCardWith(ctx, restaurantID, msg, "Gestión "+s.botBrandName(ctx, restaurantID), phone)
		botCheckpoint("wa_bot_hard_policy_v1", "restaurant_id=%d sender=%s reason=%s card=management_phone sent=%t", restaurantID, msg.Sender, reason, err == nil)
		return err == nil
	}
	return false
}

func botManagementPrefixFor(reason, lang string) string {
	p, ok := botManagementPrefix[reason]
	if !ok {
		return ""
	}
	if lang == "en" || lang == "other" {
		return p[1]
	}
	return p[0]
}

// Customer-facing replies: see whatsapp_bot_handoff_reply.go
// (wa_bot_varied_handoff_reply_v1).

// botForwardToManagement is the single replacement of the contact card.
// prefix is an optional contextual sentence (e.g. the same-day or allergen
// explanation) shown before the acknowledgement. duplicate=true means Jev
// judged the issue as already forwarded: no group message is sent.
// Returns whether the group message (or the fallback card) was delivered.
func (s *Server) botForwardToManagement(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig, reason, detail, prefix, lang string, duplicate bool) bool {
	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return false
	}
	if duplicate {
		text := s.botHandoffReplyText(ctx, restaurantID, msg, reason, detail, "", lang, true)
		_ = s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, text, "management_already_forwarded")
		s.botSendReasonCard(ctx, restaurantID, msg, tenant, reason)
		botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s duplicate=true", restaurantID, msg.Sender, reason)
		return true
	}
	groupSent := false
	// Retry the group lookup + send once: a transient Evolution failure must
	// not lose the only notice the management team gets about this customer.
	for attempt := 1; attempt <= 2 && !groupSent; attempt++ {
		jid := s.botManagementGroupJID(ctx, restaurantID, tenant)
		if jid == "" {
			botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s group_unavailable attempt=%d", restaurantID, msg.Sender, reason, attempt)
		} else if err := gw.SendText(ctx, jid, s.botManagementGroupText(ctx, restaurantID, msg, reason, detail)); err != nil {
			botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s group_send_failed attempt=%d err=%v", restaurantID, msg.Sender, reason, attempt, err)
		} else {
			groupSent = true
			// The customer's own contact card, so the team can call or save
			// the number with one tap.
			cardName := strings.TrimSpace(msg.PushName)
			if cardName == "" || cardName == "Cliente" {
				cardName = "Cliente " + botFormatPhoneDisplay(msg.Sender)
			}
			if err := gw.SendContact(ctx, jid, waContact{FullName: cardName, Phone: digitsOnly(msg.Sender), Organization: "Cliente · WhatsApp bot"}); err != nil {
				botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d customer_card_failed err=%v", restaurantID, err)
			}
		}
		if !groupSent && attempt == 1 {
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
	}
	if !groupSent {
		// Recorded below with group_sent=false: it does not dedup later
		// messages, so the customer's next message re-forwards the request
		// instead of being suppressed as a duplicate of a notice that
		// never arrived.
		botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s group_send_failed pending=true", restaurantID, msg.Sender, reason)
	}
	summary := strings.TrimSpace(msg.Text)
	if d := strings.TrimSpace(detail); d != "" {
		summary = d + ": " + summary
	}
	if err := s.botConversation.AddManagementRequest(ctx, restaurantID, msg.Sender, reason, summary, groupSent); err != nil {
		botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s record_failed group_sent=%t err=%v", restaurantID, msg.Sender, reason, groupSent, err)
	}
	text := ""
	if !groupSent && botPolicyReasons[reason] {
		// Policy referral without the group: the reason text and, only if
		// configured, the management card (wa_bot_hard_policy_v1).
		_ = s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, prefix, "management_handoff_notice")
		s.botSendReasonCard(ctx, restaurantID, msg, tenant, reason)
		return false
	}
	if !groupSent {
		// Never leave the customer without a human path.
		_ = s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, botContactIntroText(""), "management_handoff_notice")
		name, phone := s.botSameDayContactDetails(ctx, restaurantID, tenant)
		_, _ = s.botSendContactCardWith(ctx, restaurantID, msg, name, phone)
		botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s group_unavailable card_fallback=true", restaurantID, msg.Sender, reason)
		return false
	}
	text = s.botHandoffReplyText(ctx, restaurantID, msg, reason, detail, prefix, lang, false)
	_ = s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, text, "management_forwarded")
	s.botSendReasonCard(ctx, restaurantID, msg, tenant, reason)
	botCheckpoint("wa_bot_management_group_v1", "restaurant_id=%d sender=%s reason=%s forwarded=true", restaurantID, msg.Sender, reason)
	return true
}

// botSendSameDayManagementCard is the only exception to "no manager card":
// a booking operation for TODAY must be solved by phone today, so the
// customer also gets the restaurant's same-day contact card.
// Coordination id: wa_bot_same_day_card_v1
func (s *Server) botSendSameDayManagementCard(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig) {
	name, phone := s.botSameDayContactDetails(ctx, restaurantID, tenant)
	if _, err := s.botSendContactCardWith(ctx, restaurantID, msg, name, phone); err != nil {
		botCheckpoint("wa_bot_same_day_card_v1", "restaurant_id=%d sender=%s card_failed err=%v", restaurantID, msg.Sender, err)
		return
	}
	botCheckpoint("wa_bot_same_day_card_v1", "restaurant_id=%d sender=%s card_sent=true", restaurantID, msg.Sender)
}

// botNotifyManagementProviderFailure tells the management group that a
// customer request is still pending because the LLM provider failed
// transiently and every retry was spent (wa_bot_llm_retry_v1).
//
// It deliberately does NOT reuse botForwardToManagement: that flow also
// messages the customer (who already got the canned apology, written by an
// LLM call against the same failing provider) and records a management
// request, which would suppress the customer's next message as a duplicate
// for days. Here only the group is told, nothing is recorded as a handoff,
// and the customer's next message runs as a new turn after the cooldown.
// One notice per conversation per botProviderNoticeWindow.
func (s *Server) botNotifyManagementProviderFailure(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig) {
	if msg.PrivilegedGroup || msg.IsGroup {
		return // staff turns have no customer request to forward
	}
	key := botBurstKey(restaurantID, msg.Sender)
	if !s.botBursts.claimProviderNotice(key) {
		botCheckpoint("wa_bot_llm_retry_v1", "restaurant_id=%d sender=%s decision=management_notice_deduped", restaurantID, msg.Sender)
		return
	}
	// The turn context may already be spent; the notice gets its own budget.
	noticeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 20*time.Second)
	defer cancel()
	gw, ok := s.botGatewayFor(noticeCtx, restaurantID)
	jid := ""
	if ok {
		jid = s.botManagementGroupJID(noticeCtx, restaurantID, tenant)
	}
	if !ok || jid == "" {
		s.botBursts.releaseProviderNotice(key)
		botCheckpoint("wa_bot_llm_retry_v1", "restaurant_id=%d sender=%s decision=management_notice_unavailable", restaurantID, msg.Sender)
		return
	}
	name := strings.TrimSpace(msg.PushName)
	if name == "" || name == "Cliente" {
		name = "Sin nombre en WhatsApp"
	}
	text := "🔔 *PETICIÓN PENDIENTE POR FALLO TÉCNICO*\n" +
		botManagementReasonLabel["provider_failure"] + "\n" +
		botGroupDivider + "\n\n" +
		"👤 *Cliente*\n" + name + "\n📞 " + botFormatPhoneDisplay(msg.Sender) + "\n\n" +
		"💬 *Lo que pide*\n“" + botClipRunes(strings.TrimSpace(msg.Text), 2000) + "”\n\n" +
		"⚠️ El proveedor de IA ha fallado tras varios reintentos y al cliente se le ha enviado una disculpa automática. Su petición queda pendiente de atender; si vuelve a escribir, el asistente lo reintentará tras una breve espera."
	if err := gw.SendText(noticeCtx, jid, text); err != nil {
		s.botBursts.releaseProviderNotice(key)
		botCheckpoint("wa_bot_llm_retry_v1", "restaurant_id=%d sender=%s decision=management_notice_failed", restaurantID, msg.Sender)
		return
	}
	botCheckpoint("wa_bot_llm_retry_v1", "restaurant_id=%d sender=%s decision=management_notice_sent", restaurantID, msg.Sender)
}
