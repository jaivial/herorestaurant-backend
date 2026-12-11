package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"preactvillacarmen/internal/sqldb"
	"strconv"
	"strings"
	"time"
)

// botToolExecutorFor returns the executor closure bound to a tenant and the
// current WhatsApp sender. Every tool is scoped by restaurantID.
func (s *Server) botToolExecutorFor(restaurantID int, msg botWebhookMessage, tenant botTenantConfig) botToolExecutor {
	return s.botToolExecutorForTurn(restaurantID, msg, tenant, nil)
}

// botToolExecutorForTurn binds the executor to a per-turn state so server-side
// replies (like the same-day notice) can suppress the generic fallback and so
// repeated send_contact calls collapse into a single vCard delivery.
func (s *Server) botToolExecutorForTurn(restaurantID int, msg botWebhookMessage, tenant botTenantConfig, state *botTurnState) botToolExecutor {
	return func(ctx context.Context, name string, input json.RawMessage) (string, error) {
		// Hard horizon / event-menu policy at the tool boundary
		// (wa_bot_policy_tool_boundary_v1): checked before any other tool logic.
		if blocked, out := s.botPolicyToolBoundary(ctx, restaurantID, msg, tenant, state, name, input); blocked {
			return out, nil
		}
		// Same-day policy is enforced before any mutation tool runs.
		if blocked, out := s.botSameDayOperation(ctx, restaurantID, msg, tenant, name, input); blocked {
			if state != nil {
				state.noticeDelivered = true
			}
			return out, nil
		}
		// Special-date pre-reserva / special-date and event bookings policy
		// (wa_bot_special_date_policy_v1), server-side like the same-day one.
		if blocked, out := s.botSpecialPolicyOperation(ctx, restaurantID, msg, tenant, name, input); blocked {
			if state != nil {
				state.noticeDelivered = true
			}
			return out, nil
		}
		// Deduplicate the contact card per turn: the model sometimes emits
		// send_contact repeatedly (including several tool_use blocks in one
		// iteration). Deliver once, then answer idempotently with the same
		// phone so the loop can finish without spamming the customer.
		if name == "send_contact" && state != nil && state.contactSent {
			return botJSON(map[string]any{"sent": true, "phone": state.contactPhone, "deduped": true}), nil
		}
		out, err := s.botExecuteTool(ctx, restaurantID, msg, tenant, name, input)
		if err != nil {
			return "", err
		}
		if state != nil {
			state.observe(name, input, out)
		}
		if name == "send_contact" && state != nil && !state.contactSent {
			if phone := botContactPhoneFromResult(out); phone != "" {
				state.contactSent = true
				state.contactPhone = phone
				// The agent decided this topic needs a human: keep redirecting
				// while the customer stays on it (wa_bot_sticky_handoff_v1).
				// Only when the group message actually went out: opening the
				// handoff after a failed send (or a duplicate suppression)
				// would silence later requests the team never received
				// (wa_bot_management_group_v1).
				if botContactForwardedFromResult(out) && !msg.DuplicateRequest {
					s.botOpenHandoff(ctx, restaurantID, msg.Sender, truncate(msg.Text, 160), "agent_contact", false)
				}
			}
		}
		return out, nil
	}
}

// botContactPhoneFromResult extracts the delivered phone from a send_contact
// tool result ({"sent":true,"phone":"..."}). Empty when the tool failed, so a
// failure does not poison the per-turn dedup and a retry may still deliver.
func botContactPhoneFromResult(raw string) string {
	if raw == "" {
		return ""
	}
	var decoded struct {
		Sent  bool   `json:"sent"`
		Phone string `json:"phone"`
	}
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return ""
	}
	if !decoded.Sent {
		return ""
	}
	return decoded.Phone
}

// botContactForwardedFromResult reports whether a send_contact result
// actually reached the management group (forwarded_to_management).
func botContactForwardedFromResult(raw string) bool {
	var decoded struct {
		Forwarded bool `json:"forwarded_to_management"`
	}
	return json.Unmarshal([]byte(raw), &decoded) == nil && decoded.Forwarded
}

func botJSON(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return `{"error":"internal serialization error"}`
	}
	return string(raw)
}

func (s *Server) botExecuteTool(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig, name string, input json.RawMessage) (string, error) {
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	// Coordination id: wa_bot_tool_grants_v1 - a configured grant restricts
	// which custom tools this chat may call; the filtered catalog is UX, THIS
	// is the guard.
	if reason := botToolDeniedForChat(name, tenant, msg.ChatJID); reason != "" {
		botCheckpoint("wa_bot_tool_grants_v1", "restaurant_id=%d tool=%s", restaurantID, name)
		// wa_bot_terminal_tool_v1: the grant will not appear mid-turn.
		return botJSON(map[string]any{"error": reason, "terminal": true}), nil
	}
	// Coordination id: wa_bot_privileged_control_v1 - this version of the bot
	// only exists for the allowed (privileged) contacts and groups: the
	// control-plane tools are refused server-side in every other chat.
	if botPrivilegedControlToolNames[name] && !msg.PrivilegedGroup {
		botCheckpoint("wa_bot_privileged_control_v1", "restaurant_id=%d tool=%s denied", restaurantID, name)
		return botJSON(map[string]any{"error": "esta herramienta solo está disponible en las conversaciones autorizadas.", "terminal": true}), nil
	}
	// Coordination id: wa_bot_special_bookings_staff_only_v1 - the festive
	// bookings list carries OTHER customers' names: staff chats only.
	if name == "get_special_date_bookings" && !msg.IsGroup && !msg.PrivilegedGroup {
		botCheckpoint("wa_bot_special_bookings_staff_only_v1", "restaurant_id=%d tool=%s denied", restaurantID, name)
		return botJSON(map[string]any{"error": "esta consulta solo está disponible para el equipo del restaurante.", "terminal": true}), nil
	}
	// Coordination id: wa_bot_tool_input_coercion_v1 - every custom tool gets
	// its model-built input normalized against its own declared schema before
	// the typed decoders run (quoted numbers/booleans/arrays). One shared
	// coercion, no per-tool lenient decoders.
	if schema, known := botToolInputSchemas()[name]; known {
		coerced, changed, cerr := botCoerceToolInput(schema, input)
		if cerr != nil {
			botCheckpoint("wa_bot_tool_input_coercion_v1", "restaurant_id=%d tool=%s error=%q", restaurantID, name, cerr.Error())
			return botJSON(map[string]any{"error": cerr.Error()}), nil
		}
		if changed {
			botCheckpoint("wa_bot_tool_input_coercion_v1", "restaurant_id=%d tool=%s coerced=true", restaurantID, name)
			input = coerced
		}
	}
	switch name {
	case "send_message":
		return s.botToolSendMessage(ctx, restaurantID, msg, input)
	case "get_restaurant_info":
		return s.botToolRestaurantInfo(ctx, restaurantID)
	case "get_rice_menu":
		return s.botToolRiceMenu(ctx, restaurantID, input)
	case "list_menus":
		return s.botToolListMenus(ctx, restaurantID)
	case "get_menu_details":
		return s.botToolMenuDetails(ctx, restaurantID, input)
	case "get_booking_menu":
		return s.botToolBookingMenu(ctx, restaurantID, msg.Sender, input)
	case "get_coffee_menu":
		return s.botToolCoffeeMenu(ctx, restaurantID)
	case "get_drinks_menu":
		return s.botToolDrinksMenu(ctx, restaurantID)
	case "get_wines_menu":
		return s.botToolWinesMenu(ctx, restaurantID)
	case "list_booking_extras":
		return s.botToolListBookingExtras(ctx, restaurantID)
	case "get_default_schedule":
		return s.botToolDefaultSchedule(ctx, restaurantID)
	case "get_day_schedule":
		return s.botToolDaySchedule(ctx, restaurantID, input)
	case "check_day_capacity":
		return s.botToolDayCapacity(ctx, restaurantID, input)
	case "get_date_overview":
		return s.botToolDateOverview(ctx, restaurantID, input)
	case "get_booking_details":
		return s.botToolBookingDetails(ctx, restaurantID, msg.Sender, input)
	case "add_booking_note":
		return s.botToolAddBookingNote(ctx, restaurantID, msg, tenant, input)
	case "get_special_date_info":
		return s.botToolGetSpecialDateInfo(ctx, restaurantID, input)
	case "get_special_date_bookings":
		return s.botToolGetSpecialDateBookings(ctx, restaurantID, input)
	// Coordination ids: wa_bot_privileged_control_v1 / wa_bot_dish_allergens_v1
	// - the control plane and the data reads of this bot version (allowed
	// contacts and groups only, checked above).
	case "manage_bot_access":
		return s.botToolManageAccess(ctx, restaurantID, msg, input)
	case "get_dish_allergens":
		return s.botToolDishAllergens(ctx, restaurantID, input)
	// Coordination ids: wa_bot_staff_reads_v2 / wa_bot_panel_write_v1 - the
	// dedicated staff reads and the approved panel writes of this version.
	case "staff_domain_read":
		return s.botToolStaffDomainRead(ctx, restaurantID, msg, input)
	case "panel_change":
		return s.botToolPanelChange(ctx, restaurantID, msg, input)
	// Coordination id: render_document_v1 - privileged chats only (control tool gate above).
	case "render_document":
		return s.botToolRenderDocument(ctx, restaurantID, msg, input)
	// Coordination id: campaign_tools_v1 - the campaign editor of /app/campanas.
	case "manage_campaign":
		return s.botToolManageCampaign(ctx, restaurantID, msg, input)
	// Coordination id: ads_html_editor_v1 - the web ads editor of /app/anuncios.
	case "manage_ad":
		return s.botToolManageAd(ctx, restaurantID, msg, input)
	// Coordination id: special_date_whatsapp_only_v1 - «Reservas solo por WhatsApp».
	case "manage_special_date_whatsapp_only":
		return s.botToolManageSpecialDateWhatsAppOnly(ctx, restaurantID, msg, input)
	// Coordination id: wa_bot_invoice_v1 - invoices of /app/facturas.
	// Coordination id: wa_bot_gift_cards_v1 - gift cards of /app/tarjetas-regalo.
	case "manage_gift_cards":
		return s.botToolManageGiftCards(ctx, restaurantID, msg, input)
	case "manage_invoice":
		return s.botToolManageInvoice(ctx, restaurantID, msg, input)
	// Coordination id: wa_bot_admin_reads_v1 - read-only staff group tools;
	// each handler re-authorizes through botSpecialAdminAuthorize (fail closed).
	case "list_cancelled_bookings":
		return s.botToolListCancelledBookings(ctx, restaurantID, msg, input)
	case "list_tables":
		return s.botToolListTables(ctx, restaurantID, msg, input)
	case "list_special_dates":
		return s.botToolListSpecialDates(ctx, restaurantID, msg, input)
	case "get_booking_config":
		return s.botToolGetBookingConfig(ctx, restaurantID, msg, input)
	case "bookings_summary":
		return s.botToolBookingsSummary(ctx, restaurantID, msg, input)
	case "list_campaigns":
		return s.botToolListCampaigns(ctx, restaurantID, msg, input)
	case "get_bot_status":
		return s.botToolGetBotStatus(ctx, restaurantID, msg, input)
	case "list_menu_visibility":
		return s.botToolListMenuVisibility(ctx, restaurantID, msg, input)
	// wa_bot_staff_bookings_overview_v1: one call for a day's full bookings.
	case "staff_bookings_overview":
		return s.botToolStaffBookingsOverview(ctx, restaurantID, msg, input)
	// Coordination id: wa_bot_special_crud_v1 - full special-menu CRUD. Each
	// one re-validates through the same server core the backoffice uses.
	case "special_booking_get":
		return s.botToolSpecialBookingGet(ctx, restaurantID, msg, input)
	case "special_booking_propose_adelanto":
		return s.botToolSpecialPropose(ctx, restaurantID, msg, "adelanto", input)
	case "special_booking_propose_menus":
		return s.botToolSpecialPropose(ctx, restaurantID, msg, "menus", input)
	case "special_booking_propose_reschedule":
		return s.botToolSpecialPropose(ctx, restaurantID, msg, "reschedule", input)
	case "booking_propose_reschedule":
		return s.botToolSpecialPropose(ctx, restaurantID, msg, "reschedule_normal", input)
	case "booking_propose_cancel":
		return s.botToolSpecialPropose(ctx, restaurantID, msg, "cancel", input)
	case "booking_propose_restore":
		return s.botToolSpecialPropose(ctx, restaurantID, msg, "restore", input)
	case "booking_propose_create":
		return s.botToolCreatePropose(ctx, restaurantID, msg, input)
	case "special_booking_propose_create":
		return s.botToolSpecialCreatePropose(ctx, restaurantID, msg, input)
	// Coordination id: booking_confirmation_resend_v1 - re-send the customer
	// confirmation of an existing booking (propose + OK).
	case "booking_propose_resend_confirmation":
		return s.botToolBookingResendPropose(ctx, restaurantID, msg, input)
	case "config_propose_day":
		return s.botToolConfigDayPropose(ctx, restaurantID, msg, input)
	case "config_propose_daily_limit":
		return s.botToolConfigDailyLimitPropose(ctx, restaurantID, msg, input)
	case "config_propose_mesas":
		return s.botToolConfigMesasPropose(ctx, restaurantID, msg, input)
	case "config_propose_salon_condesa":
		return s.botToolConfigSalonCondesaPropose(ctx, restaurantID, msg, input)
	case "booking_propose_edit":
		return s.botToolEditPropose(ctx, restaurantID, msg, input)
	case "booking_propose_set_rice":
		return s.botToolRicePropose(ctx, restaurantID, msg, input)
	case "booking_propose_set_group_menu":
		return s.botToolGMenuPropose(ctx, restaurantID, msg, input)
	case "booking_propose_set_extras":
		return s.botToolExtrasPropose(ctx, restaurantID, msg, input)
	case "booking_propose_set_mobility":
		return s.botToolMobilityPropose(ctx, restaurantID, msg, input)
	case "booking_propose_remove_group_menu":
		return s.botToolGMenuRemovePropose(ctx, restaurantID, msg, input)
	case "booking_propose_set_floor":
		return s.botToolFloorPropose(ctx, restaurantID, msg, input)
	case "booking_propose_set_flags":
		return s.botToolFlagsPropose(ctx, restaurantID, msg, input)
	case "booking_propose_catalog_extra_create":
		return s.botToolCatalogExtraCreatePropose(ctx, restaurantID, msg, input)
	case "booking_propose_catalog_extra_delete":
		return s.botToolCatalogExtraDeletePropose(ctx, restaurantID, msg, input)
	case "booking_propose_notif_settings":
		return s.botToolNotifSettingsPropose(ctx, restaurantID, msg, input)
	case "create_special_booking":
		return s.botToolCreateSpecialBooking(ctx, restaurantID, msg, tenant, input)
	case "modify_special_booking":
		return s.botToolModifySpecialBooking(ctx, restaurantID, msg, tenant, input)
	case "cancel_special_booking":
		return s.botToolCancelSpecialBooking(ctx, restaurantID, msg, tenant, input)
	case "get_special_date_menu":
		return s.botToolGetSpecialDateMenu(ctx, restaurantID, input)
	case "check_availability_for_party":
		return s.botToolAvailabilityForParty(ctx, restaurantID, input)
	case "get_bookings":
		return s.botToolGetBookings(ctx, restaurantID, msg.Sender)
	case "create_booking":
		return s.botToolCreateBooking(ctx, restaurantID, msg, input)
	case "cancel_booking":
		return s.botToolCancelBooking(ctx, restaurantID, msg.Sender, input)
	case "modify_booking":
		return s.botToolModifyBooking(ctx, restaurantID, msg.Sender, input)
	case "get_member_schedule":
		return s.botToolMemberSchedule(ctx, restaurantID, msg.Sender, input)
	case "get_member_attendance":
		return s.botToolMemberAttendance(ctx, restaurantID, msg.Sender, input)
	case "get_member_access":
		return s.botToolMemberAccess(ctx, restaurantID, msg.Sender)
	case "unsubscribe_marketing":
		return s.botToolUnsubscribeMarketing(ctx, restaurantID, msg, input)
	case "send_menu_buttons":
		return s.botToolSendButtons(ctx, restaurantID, msg, input)
	// Coordination id: wa_bot_poll_v1 - polls as the way to ASK for a choice.
	case "send_poll":
		return s.botToolSendPoll(ctx, restaurantID, msg, input)
	case "send_image", "send_document":
		if tenant.DisableAttachments {
			return botJSON(map[string]any{"error": "los adjuntos están desactivados para este restaurante"}), nil
		}
		return s.botToolSendMedia(ctx, restaurantID, msg, name, input)
	case "send_location":
		if tenant.DisableAttachments {
			return botJSON(map[string]any{"error": "los adjuntos están desactivados para este restaurante"}), nil
		}
		return s.botToolSendLocation(ctx, restaurantID, msg)
	case "send_contact":
		if tenant.DisableAttachments {
			return botJSON(map[string]any{"error": "los adjuntos están desactivados para este restaurante"}), nil
		}
		return s.botToolSendContact(ctx, restaurantID, msg, tenant, input)
	default:
		return botJSON(map[string]any{"error": "herramienta desconocida: " + name}), nil
	}
}

// --- messaging tools -------------------------------------------------------

func (s *Server) botToolSendMessage(ctx context.Context, restaurantID int, msg botWebhookMessage, input json.RawMessage) (string, error) {
	var in struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.Message) == "" {
		return botJSON(map[string]any{"error": "message requerido"}), nil
	}
	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return botJSON(map[string]any{"error": "whatsapp no configurado"}), nil
	}
	parts := botOutboundText(in.Message)
	if len(parts) == 0 {
		return botJSON(map[string]any{"error": "el mensaje quedó vacío"}), nil
	}
	for _, part := range parts {
		if err := s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, part, "agent"); err != nil {
			return botJSON(map[string]any{"error": err.Error()}), nil
		}
	}
	out := map[string]any{"sent": true, "parts": len(parts)}
	// wa_bot_outbound_split_v2: the split is sentence-aware, but the ideal is
	// that the model itself writes several short send_message calls (one per
	// idea); when the gate had to split, say so in the result so the next
	// answer adapts.
	if len(parts) > 1 {
		out["hint"] = "el mensaje era largo y se envió dividido en " + strconv.Itoa(len(parts)) + " mensajes: para leerse mejor escribe mensajes más cortos (uno por idea, frases completas) y envíalos como send_message separados"
	}
	return botJSON(out), nil
}

func (s *Server) botToolSendButtons(ctx context.Context, restaurantID int, msg botWebhookMessage, input json.RawMessage) (string, error) {
	var in struct {
		Text    string   `json:"text"`
		Choices []string `json:"choices"`
	}
	if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.Text) == "" || len(in.Choices) == 0 {
		return botJSON(map[string]any{"error": "text y choices requeridos"}), nil
	}
	if len(in.Choices) > 3 {
		in.Choices = in.Choices[:3]
	}
	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return botJSON(map[string]any{"error": "whatsapp no configurado"}), nil
	}
	if err := s.sendWhatsAppMenuTracked(ctx, restaurantID, gw, msg.Sender, in.Text, in.Choices, "agent"); err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	return botJSON(map[string]any{"sent": true}), nil
}

func (s *Server) botToolSendMedia(ctx context.Context, restaurantID int, msg botWebhookMessage, kind string, input json.RawMessage) (string, error) {
	var in struct {
		URL      string `json:"url"`
		Caption  string `json:"caption"`
		Filename string `json:"filename"`
	}
	if err := json.Unmarshal(input, &in); err != nil || strings.TrimSpace(in.URL) == "" {
		return botJSON(map[string]any{"error": "url requerida"}), nil
	}
	if !strings.HasPrefix(in.URL, "https://") {
		return botJSON(map[string]any{"error": "la url debe ser https"}), nil
	}

	mediaType := "image"
	if kind == "send_document" {
		mediaType = "document"
	}
	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return botJSON(map[string]any{"error": "whatsapp no configurado"}), nil
	}
	if err := gw.SendMedia(ctx, msg.Sender, waMedia{
		Kind: mediaType, URL: in.URL, Caption: in.Caption, Filename: in.Filename,
	}); err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	visible := strings.TrimSpace(in.Caption)
	if visible == "" {
		visible = "[" + mediaType + " enviado: " + in.URL + "]"
	}
	s.botRecordConversationMessage(ctx, restaurantID, msg.Sender, "assistant", visible, kind, "agent")
	return botJSON(map[string]any{"sent": true}), nil
}

func (s *Server) botToolSendLocation(ctx context.Context, restaurantID int, msg botWebhookMessage) (string, error) {
	var direccion sql.NullString
	_ = s.db.QueryRowContext(ctx, portableSQL(`SELECT direccion FROM restaurant_info WHERE restaurant_id = ? LIMIT 1`), restaurantID).Scan(&direccion)
	address := strings.TrimSpace(direccion.String)
	if address == "" {
		return botJSON(map[string]any{"error": "el restaurante no tiene dirección configurada"}), nil
	}

	gw, ok := s.botGatewayFor(ctx, restaurantID)
	if !ok {
		return botJSON(map[string]any{"error": "whatsapp no configurado"}), nil
	}
	if err := gw.SendLocation(ctx, msg.Sender, waLocation{Address: address, Name: s.botBrandName(ctx, restaurantID)}); err != nil {
		// Fallback: send as text.
		if terr := s.sendWhatsAppTextTracked(ctx, restaurantID, gw, msg.Sender, "📍 "+address, "agent_location"); terr != nil {
			return botJSON(map[string]any{"error": terr.Error()}), nil
		}
	} else {
		s.botRecordConversationMessage(ctx, restaurantID, msg.Sender, "assistant", "📍 "+address, "send_location", "agent")
	}
	return botJSON(map[string]any{"sent": true, "address": address}), nil
}

func (s *Server) botToolSendContact(ctx context.Context, restaurantID int, msg botWebhookMessage, tenant botTenantConfig, input json.RawMessage) (string, error) {
	var in struct {
		Message        string `json:"message"`
		RequestSummary string `json:"request_summary"`
	}
	_ = json.Unmarshal(input, &in)
	// Coordination id: wa_bot_management_group_v1 - the agent's escalation
	// forwards to the management group instead of sending the contact card.
	sent := s.botForwardToManagement(ctx, restaurantID, msg, tenant, "agent_contact", strings.TrimSpace(in.RequestSummary), strings.TrimSpace(in.Message), msg.Language, s.botIsDuplicateRequest(msg))
	instruction := "El cliente ya ha recibido la confirmación de que el equipo de gestión le contactará. No envíes otro mensaje salvo que pregunte algo distinto."
	if !sent {
		// The group message did not go out: the customer got the contact
		// card fallback and the request stays recorded as pending
		// (group_sent=false), so a later message re-forwards it. Never
		// claim the team was notified.
		instruction = "El aviso al equipo de gestión NO ha podido enviarse; al cliente se le ha dejado la tarjeta de contacto del restaurante. No afirmes que gestión ha sido avisada ni envíes otro mensaje salvo que pregunte algo distinto."
	}
	return botJSON(map[string]any{"sent": true, "forwarded_to_management": sent, "phone": "management_group",
		"instruction": instruction}), nil
}

// botContactIntroText is the default explanation sent before a contact card.
func botContactIntroText(phone string) string {
	msg := "Soy un asistente de reservas con Inteligencia Artificial.\nPara que le atienda una persona, contacte directamente con el restaurante"
	if p := strings.TrimSpace(phone); p != "" {
		msg += ": 📞 " + botFormatPhoneDisplay(p)
	}
	return msg + "\nLe dejo la tarjeta de contacto 👇"
}

func (s *Server) botBrandName(ctx context.Context, restaurantID int) string {
	if branding, err := s.loadRestaurantBranding(ctx, restaurantID); err == nil && strings.TrimSpace(branding.BrandName) != "" {
		return strings.TrimSpace(branding.BrandName)
	}
	var name sql.NullString
	_ = s.db.QueryRowContext(ctx, portableSQL(`SELECT name FROM restaurants WHERE id = ? LIMIT 1`), restaurantID).Scan(&name)
	if strings.TrimSpace(name.String) != "" {
		return strings.TrimSpace(name.String)
	}
	return "Restaurante"
}

// --- info tools ------------------------------------------------------------

func (s *Server) botToolRestaurantInfo(ctx context.Context, restaurantID int) (string, error) {
	var direccion, telefono, email, website, menuURL sql.NullString
	err := s.db.QueryRowContext(ctx, portableSQL(`
		SELECT direccion, telefono, email, website, menu_url
		FROM restaurant_info WHERE restaurant_id = ? LIMIT 1
	`), restaurantID).Scan(&direccion, &telefono, &email, &website, &menuURL)
	if err != nil && !errors.Is(err, sql.ErrNoRows) && !isSQLSchemaError(err) {
		return botJSON(map[string]any{"error": "error consultando información"}), nil
	}
	return botJSON(map[string]any{
		"name":     s.botBrandName(ctx, restaurantID),
		"address":  strings.TrimSpace(direccion.String),
		"phone":    strings.TrimSpace(telefono.String),
		"email":    strings.TrimSpace(email.String),
		"website":  strings.TrimSpace(website.String),
		"menu_url": strings.TrimSpace(menuURL.String),
	}), nil
}

// --- availability tools ----------------------------------------------------

func (s *Server) botDayCapacity(ctx context.Context, restaurantID int, dateISO string) (limit int, total int, err error) {
	return s.botDayCapacityOn(ctx, s.db, restaurantID, dateISO)
}

// botDayCapacityOn reads the day limit and booked total on ex (the locked tx
// for the authoritative recheck). The restaurant default limit is config read
// through loadReservationDefaults (s.db), as in the source.
func (s *Server) botDayCapacityOn(ctx context.Context, ex execQueryer, restaurantID int, dateISO string) (limit int, total int, err error) {
	var limitRaw sql.NullInt64
	if err = ex.QueryRowContext(ctx,
		nativeSQL("SELECT dailyLimit FROM reservation_manager WHERE restaurant_id = ? AND reservationDate = ? ORDER BY id DESC LIMIT 1",
			`SELECT "dailyLimit" FROM reservation_manager WHERE restaurant_id = ? AND "reservationDate" = ? ORDER BY id DESC LIMIT 1`),
		restaurantID, dateISO).Scan(&limitRaw); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return 0, 0, err
	}
	if limitRaw.Valid {
		limit = int(limitRaw.Int64)
	} else {
		// No per-day override: the tenant default, read on ex (inside the
		// locked tx for the recheck) with loadReservationDefaults' exact rule:
		// a valid 0..500 value, else defaultDailyLimit; no row -> default.
		limit = defaultDailyLimit
		var d sql.NullInt64
		derr := ex.QueryRowContext(ctx, portableSQL(`SELECT daily_limit FROM restaurant_reservation_defaults WHERE restaurant_id = ? LIMIT 1`), restaurantID).Scan(&d)
		if derr != nil && !errors.Is(derr, sql.ErrNoRows) {
			return 0, 0, derr
		}
		if derr == nil && d.Valid && d.Int64 >= 0 && d.Int64 <= 500 {
			limit = int(d.Int64)
		}
	}
	if err = ex.QueryRowContext(ctx,
		portableSQL("SELECT COALESCE(SUM(party_size),0) FROM bookings WHERE restaurant_id = ? AND reservation_date = ?"),
		restaurantID, dateISO).Scan(&total); err != nil {
		return 0, 0, err
	}
	return limit, total, nil
}

// botWeekdayKeys maps time.Weekday() (Sunday=0) to the weekday_open JSON keys.
var botWeekdayKeys = []string{"sunday", "monday", "tuesday", "wednesday", "thursday", "friday", "saturday"}

type botDaySchedule struct {
	Date         string
	Weekday      string
	WeekdayKey   string
	WeekdayOpen  bool
	HasOverride  bool
	OpeningMode  string
	MorningHours []string
	NightHours   []string
	Open         bool
}

// botResolveDaySchedule computes the effective schedule for a date: the default
// weekday configuration plus any per-day override stored in openinghours.
func (s *Server) botResolveDaySchedule(ctx context.Context, restaurantID int, dateISO string) (botDaySchedule, error) {
	defaults, err := s.loadReservationDefaults(ctx, restaurantID)
	if err != nil {
		return botDaySchedule{}, err
	}
	t, err := time.Parse("2006-01-02", dateISO)
	if err != nil {
		return botDaySchedule{}, err
	}
	wdKey := botWeekdayKeys[int(t.Weekday())]
	out := botDaySchedule{
		Date:         dateISO,
		Weekday:      botSpanishDays[int(t.Weekday())],
		WeekdayKey:   wdKey,
		WeekdayOpen:  defaults.WeekdayOpen[wdKey],
		OpeningMode:  defaults.OpeningMode,
		MorningHours: cloneStrings(defaults.MorningHours),
		NightHours:   cloneStrings(defaults.NightHours),
	}

	var hoursRaw, modeRaw sql.NullString
	err = s.db.QueryRowContext(ctx, portableSQL(`
		SELECT hoursarray, opening_mode FROM openinghours
		WHERE restaurant_id = ? AND dateselected = ? LIMIT 1
	`), restaurantID, dateISO).Scan(&hoursRaw, &modeRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return botDaySchedule{}, err
	}
	if err == nil {
		if list, ok := parseHoursJSON(hoursRaw); ok {
			out.HasOverride = true
			out.MorningHours, out.NightHours = splitHoursByShift(list)
			if modeRaw.Valid && modeRaw.String != "" {
				out.OpeningMode = normalizeOpeningMode(modeRaw.String)
			} else {
				out.OpeningMode = modeFromHours(out.MorningHours, out.NightHours)
			}
		}
	}

	hasHours := len(out.MorningHours) > 0 || len(out.NightHours) > 0
	if out.HasOverride {
		// An explicit per-day override defines the day regardless of weekday flag.
		out.Open = hasHours
	} else {
		out.Open = out.WeekdayOpen && hasHours
	}
	return out, nil
}

func (s *Server) botToolDefaultSchedule(ctx context.Context, restaurantID int) (string, error) {
	defaults, err := s.loadReservationDefaults(ctx, restaurantID)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando el horario por defecto"}), nil
	}
	openDays := []string{}
	for i, key := range botWeekdayKeys {
		if defaults.WeekdayOpen[key] {
			openDays = append(openDays, botSpanishDays[i])
		}
	}
	return botJSON(map[string]any{
		"opening_mode":  defaults.OpeningMode,
		"morning_hours": defaults.MorningHours,
		"night_hours":   defaults.NightHours,
		"daily_limit":   defaults.DailyLimit,
		"weekday_open":  defaults.WeekdayOpen,
		"open_days":     openDays,
	}), nil
}

func (s *Server) botToolDaySchedule(ctx context.Context, restaurantID int, input json.RawMessage) (string, error) {
	var in struct {
		Date string `json:"date"`
	}
	_ = json.Unmarshal(input, &in)
	dateISO, err := parseBotDate(in.Date)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	sched, err := s.botResolveDaySchedule(ctx, restaurantID, dateISO)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando el horario del día"}), nil
	}
	return botJSON(map[string]any{
		"date":          sched.Date,
		"weekday":       sched.Weekday,
		"weekday_open":  sched.WeekdayOpen,
		"has_override":  sched.HasOverride,
		"opening_mode":  sched.OpeningMode,
		"morning_hours": sched.MorningHours,
		"night_hours":   sched.NightHours,
		"open":          sched.Open,
	}), nil
}

func (s *Server) botToolDayCapacity(ctx context.Context, restaurantID int, input json.RawMessage) (string, error) {
	var in struct {
		Date string `json:"date"`
	}
	_ = json.Unmarshal(input, &in)
	dateISO, err := parseBotDate(in.Date)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	limit, total, err := s.botDayCapacity(ctx, restaurantID, dateISO)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando capacidad"}), nil
	}
	free := limit - total
	if free < 0 {
		free = 0
	}
	status := "open"
	if limit <= 0 {
		status = "closed"
	} else if free == 0 {
		status = "full"
	}
	return botJSON(map[string]any{
		"date":         dateISO,
		"daily_limit":  limit,
		"total_people": total,
		"free_seats":   free,
		"status":       status,
	}), nil
}

func (s *Server) botToolAvailabilityForParty(ctx context.Context, restaurantID int, input json.RawMessage) (string, error) {
	var in struct {
		Date      string `json:"date"`
		PartySize int    `json:"party_size"`
	}
	_ = json.Unmarshal(input, &in)
	dateISO, err := parseBotDate(in.Date)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	if in.PartySize <= 0 {
		return botJSON(map[string]any{"error": "party_size debe ser mayor que 0"}), nil
	}
	limit, total, err := s.botDayCapacity(ctx, restaurantID, dateISO)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando capacidad"}), nil
	}
	free := limit - total
	if free < 0 {
		free = 0
	}
	return botJSON(map[string]any{
		"date":       dateISO,
		"party_size": in.PartySize,
		"fits":       in.PartySize <= free,
		"free_seats": free,
	}), nil
}

// --- booking tools ---------------------------------------------------------

type botBookingRow struct {
	ID     int64  `json:"booking_id"`
	Date   string `json:"date"`
	Time   string `json:"time"`
	People int    `json:"people"`
	Name   string `json:"name"`
	// ContactPhone and Status are staff-only fields: the customer-facing path
	// (botFindBookings) leaves them empty; the staff read
	// (wa_bot_staff_bookings_overview_v1) fills them for the group.
	ContactPhone  string `json:"contact_phone,omitempty"`
	Status        string `json:"status,omitempty"`
	RiceType      string `json:"rice_type,omitempty"`
	RiceServings  string `json:"rice_servings,omitempty"`
	HighChairs    int    `json:"high_chairs,omitempty"`
	BabyStrollers int    `json:"baby_strollers,omitempty"`
	// Coordination id: booking_menu_de_grupo_assigned_v1 — lets the bot know
	// whether a menu de grupo was assigned when the booking was taken.
	MenuDeGrupoAssigned bool   `json:"menu_de_grupo_assigned"`
	MenuDeGrupoID       *int64 `json:"menu_de_grupo_id,omitempty"`
	Weekday             string `json:"weekday,omitempty"`
	// Coordination id: booking_extras_v1 - extras selected for the booking.
	Extras []string `json:"extras,omitempty"`
	// Coordination id: wa_bot_booking_context_v2 - staff notes, event flag and
	// special-date status drive the pipeline (handoff / friendlier tone).
	Commentary        string `json:"commentary,omitempty"`
	IsEvent           bool   `json:"is_event"`
	IsSpecialBooking  bool   `json:"is_special_booking"`
	IsPrereserva      bool   `json:"is_prereserva"`
	SpecialDateTitle  string `json:"special_date_title,omitempty"`
	Children          int    `json:"children,omitempty"`
	HasMobilityIssues bool   `json:"has_mobility_issues,omitempty"`
}

func (s *Server) botFindBookings(ctx context.Context, restaurantID int, phone string) ([]botBookingRow, error) {
	national, digits := botPhoneVariants(phone)
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT id,
			DATE_FORMAT(reservation_date, '%Y-%m-%d'),
			TIME_FORMAT(reservation_time, '%H:%i'),
			party_size, customer_name,
			COALESCE(arroz_type, ''), COALESCE(arroz_servings, ''),
			COALESCE(highChairs, 0), COALESCE(babyStrollers, 0),
			COALESCE(menu_de_grupo_assigned, 0), menu_de_grupo_id,
			COALESCE(extras_json, ''),
			COALESCE(commentary, ''), COALESCE(is_event, 0),
			COALESCE(is_special_booking, 0), COALESCE(is_prereserva, 0),
			COALESCE((SELECT sd.title FROM special_dates sd WHERE sd.restaurant_id = bookings.restaurant_id AND sd.date = bookings.reservation_date AND sd.is_active = 1 LIMIT 1), ''),
			COALESCE(children, 0), COALESCE(has_mobility_issues, 0)
		FROM bookings
		WHERE restaurant_id = ?
			AND reservation_date >= CURDATE()
			AND (contact_phone = ? OR contact_phone = ? OR CONCAT(COALESCE(contact_phone_country_code,''), contact_phone) = ?)
		ORDER BY reservation_date ASC, reservation_time ASC
		LIMIT 10
	`, `
		SELECT id,
			to_char(reservation_date, 'YYYY-MM-DD'),
			to_char(reservation_time, 'HH24:MI'),
			party_size, customer_name,
			COALESCE(arroz_type, ''), COALESCE(arroz_servings, ''),
			COALESCE("highChairs", 0), COALESCE("babyStrollers", 0),
			COALESCE(menu_de_grupo_assigned, 0), menu_de_grupo_id,
			COALESCE(extras_json, ''),
			COALESCE(commentary, ''), COALESCE(is_event, 0),
			COALESCE(is_special_booking, 0), COALESCE(is_prereserva, 0),
			COALESCE((SELECT sd.title FROM special_dates sd WHERE sd.restaurant_id = bookings.restaurant_id AND sd.date = bookings.reservation_date AND sd.is_active = 1 LIMIT 1), ''),
			COALESCE(children, 0), COALESCE(has_mobility_issues, 0)
		FROM bookings
		WHERE restaurant_id = ?
			AND reservation_date >= CAST(statement_timestamp() AT TIME ZONE 'UTC' AS date)
			AND (contact_phone = ? OR contact_phone = ? OR (COALESCE(contact_phone_country_code,'') || contact_phone) = ?)
		ORDER BY reservation_date ASC, reservation_time ASC
		LIMIT 10
	`), restaurantID, national, digits, digits)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []botBookingRow{}
	for rows.Next() {
		var (
			b                                   botBookingRow
			menuAssignedInt                     int
			menuDeGrupoID                       sql.NullInt64
			extrasRaw                           sql.NullString
			isEvent, isSpecial, isPre, mobility int
		)
		if err := rows.Scan(&b.ID, &b.Date, &b.Time, &b.People, &b.Name, &b.RiceType, &b.RiceServings, &b.HighChairs, &b.BabyStrollers, &menuAssignedInt, &menuDeGrupoID, &extrasRaw,
			&b.Commentary, &isEvent, &isSpecial, &isPre, &b.SpecialDateTitle, &b.Children, &mobility); err != nil {
			return nil, err
		}
		b.Commentary = strings.TrimSpace(b.Commentary)
		b.IsEvent, b.IsSpecialBooking, b.IsPrereserva, b.HasMobilityIssues = isEvent != 0, isSpecial != 0, isPre != 0, mobility != 0
		b.Extras = bookingExtraNames(extrasRaw.String)
		b.MenuDeGrupoAssigned = menuAssignedInt != 0 || (menuDeGrupoID.Valid && menuDeGrupoID.Int64 > 0)
		if menuDeGrupoID.Valid && menuDeGrupoID.Int64 > 0 {
			id := menuDeGrupoID.Int64
			b.MenuDeGrupoID = &id
		}
		if t, terr := time.Parse("2006-01-02", b.Date); terr == nil {
			b.Weekday = boMenuWeekdayKeyForDate(t)
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// Coordination id: wa_bot_foreign_phone_policy_v1 - bookings are bound to the
// WhatsApp number that created them. Every "nothing found for this phone"
// tool result carries this note so the model answers with the security policy
// (clear and assertive) instead of a vague "booking not found", and tells the
// customer that whoever made the booking must manage it from their own phone.
const botForeignPhonePolicyNote = "Por seguridad, solo se pueden ver y gestionar las reservas creadas desde el número de WhatsApp que escribe el cliente: no puedes buscar reservas de otros teléfonos ni de otros nombres. Si el cliente se refiere a una reserva existente hecha por otra persona o con otro teléfono, dilo con claridad y sin dudas y recomiéndale que la persona que hizo la reserva escriba desde su propio teléfono para poder verla o gestionarla. No respondas solo que 'no aparece ninguna' sin explicar esto, y no ofrezcas crear una reserva nueva si el cliente ya tiene una hecha."

// botGetBookingsResult serializes get_bookings output, attaching the phone
// security policy note when the customer's phone has no bookings.
func botGetBookingsResult(bookings []botBookingRow) string {
	out := map[string]any{"bookings": bookings, "count": len(bookings)}
	if len(bookings) == 0 {
		out["policy_note"] = botForeignPhonePolicyNote
	}
	return botJSON(out)
}

// botBookingNotFoundForPhone is the shared error for a booking_id that does
// not belong to the sender's phone: it states the security policy so the
// customer gets a clear answer instead of "not found".
func botBookingNotFoundForPhone() string {
	return botJSON(map[string]any{"error": "reserva no encontrada para este teléfono", "policy_note": botForeignPhonePolicyNote})
}

func (s *Server) botToolGetBookings(ctx context.Context, restaurantID int, phone string) (string, error) {
	bookings, err := s.botFindBookings(ctx, restaurantID, phone)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando reservas"}), nil
	}
	return botGetBookingsResult(bookings), nil
}

func (s *Server) botToolCreateBooking(ctx context.Context, restaurantID int, msg botWebhookMessage, input json.RawMessage) (string, error) {
	var in struct {
		Date          string `json:"date"`
		Time          string `json:"time"`
		People        int    `json:"people"`
		Name          string `json:"name"`
		RiceType      string `json:"rice_type"`
		RiceServings  int    `json:"rice_servings"`
		HighChairs    int    `json:"high_chairs"`
		BabyStrollers int    `json:"baby_strollers"`
		Commentary    string `json:"commentary"`
		Confirmed     bool   `json:"confirmed"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return botJSON(map[string]any{"error": "parámetros inválidos"}), nil
	}
	if !in.Confirmed {
		return botJSON(map[string]any{"error": "requiere confirmed=true tras confirmar con el cliente"}), nil
	}
	dateISO, err := parseBotDate(in.Date)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	today := botTodayISO() // Madrid, not container UTC (wa_bot_madrid_time_v1)
	if dateISO <= today {
		return botJSON(map[string]any{"error": "no se aceptan reservas para hoy ni fechas pasadas; el cliente debe llamar por teléfono"}), nil
	}
	if in.People < 1 || in.People > 100 {
		return botJSON(map[string]any{"error": "número de personas inválido"}), nil
	}
	resTime, err := ensureHHMMSS(strings.TrimSpace(in.Time))
	if err != nil {
		return botJSON(map[string]any{"error": "hora inválida, usa HH:MM"}), nil
	}
	if in.RiceType != "" && in.RiceServings > 0 && in.RiceServings < 2 {
		return botJSON(map[string]any{"error": "mínimo 2 raciones de arroz"}), nil
	}

	// Day must be open (server-side, not just via LLM instruction).
	if sched, serr := s.botResolveDaySchedule(ctx, restaurantID, dateISO); serr == nil && !sched.Open {
		return botJSON(map[string]any{"error": "el restaurante no abre ese día; propón otra fecha"}), nil
	}

	// Capacity check.
	limit, total, err := s.botDayCapacity(ctx, restaurantID, dateISO)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando capacidad"}), nil
	}
	if over, free := botOverCapacity(limit, total, 0, in.People); over {
		return botJSON(map[string]any{"error": "no hay disponibilidad suficiente para esa fecha", "free_seats": free}), nil
	}

	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = msg.PushName
	}
	if name == "" {
		name = "Cliente WhatsApp"
	}

	// Phone: the actor is E.164 digits (e.g. 34612345678); store the
	// national part.
	//
	// In a group, msg.Sender is the GROUP id, not the member: using it
	// would store the booking against the group's jid. The member who
	// asked for it is the actor, so the booking belongs to that phone.
	actor := msg.Sender
	if msg.IsGroup {
		actor = botSpecialCRUDActorPhone(msg)
		if actor == "" {
			return botJSON(map[string]any{"error": "no se puede identificar al miembro que pide la reserva"}), nil
		}
	}
	digits := digitsOnly(actor)
	cc := "34"
	national := digits
	if strings.HasPrefix(digits, "34") && len(digits) == 11 {
		national = digits[2:]
	} else if len(digits) > 9 {
		cc = digits[:len(digits)-9]
		national = digits[len(digits)-9:]
	}

	var arrozTypeJSON, arrozServingsJSON any
	if in.RiceType != "" {
		servings := in.RiceServings
		if servings < 2 {
			servings = max(2, in.People)
		}
		bt, _ := json.Marshal([]string{in.RiceType})
		bs, _ := json.Marshal([]int{servings})
		arrozTypeJSON = string(bt)
		arrozServingsJSON = string(bs)
	}

	contactEmail := s.restaurantFallbackEmail(ctx, restaurantID)

	// booking_day_lock_v1: the capacity check above is advisory; the
	// authoritative recheck + insert run in ONE tx under the day lock.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return botJSON(map[string]any{"error": "error creando la reserva"}), nil
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockBookingDays(ctx, tx, restaurantID, dateISO); err != nil {
		return botJSON(map[string]any{"error": "error creando la reserva"}), nil
	}
	if limit, total, err = s.botDayCapacityOn(ctx, tx, restaurantID, dateISO); err != nil {
		return botJSON(map[string]any{"error": "error consultando capacidad"}), nil
	}
	if over, free := botOverCapacity(limit, total, 0, in.People); over {
		return botJSON(map[string]any{"error": "no hay disponibilidad suficiente para esa fecha", "free_seats": free}), nil
	}
	// go-sql-driver v1.9.3 LastInsertId never errors: InsertID keeps MySQL identical.
	bookingID, err := sqldb.InsertID(ctx, sqlDialect, tx, nativeSQL(`
		INSERT INTO bookings (
			restaurant_id, reservation_date, party_size, children, reservation_time,
			customer_name, contact_phone, contact_phone_country_code, commentary,
			arroz_type, arroz_servings, babyStrollers, highChairs, contact_email
		) VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, `
		INSERT INTO bookings (
			restaurant_id, reservation_date, party_size, children, reservation_time,
			customer_name, contact_phone, contact_phone_country_code, commentary,
			arroz_type, arroz_servings, "babyStrollers", "highChairs", contact_email
		) VALUES (?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`), "id", restaurantID, dateISO, in.People, resTime, name, national, cc,
		strings.TrimSpace(in.Commentary), arrozTypeJSON, arrozServingsJSON,
		clampBotInt(in.BabyStrollers, 0, 3), clampBotInt(in.HighChairs, 0, 3), contactEmail)
	if err != nil {
		return botJSON(map[string]any{"error": "error creando la reserva"}), nil
	}
	if err := tx.Commit(); err != nil {
		return botJSON(map[string]any{"error": "error creando la reserva"}), nil
	}

	return botJSON(map[string]any{
		"created":    true,
		"booking_id": bookingID,
		"date":       dateISO,
		"time":       resTime[:5],
		"people":     in.People,
		"name":       name,
	}), nil
}

func (s *Server) botToolCancelBooking(ctx context.Context, restaurantID int, phone string, input json.RawMessage) (string, error) {
	var in struct {
		BookingID int64 `json:"booking_id"`
		Confirmed bool  `json:"confirmed"`
	}
	if err := json.Unmarshal(input, &in); err != nil || in.BookingID <= 0 {
		return botJSON(map[string]any{"error": "booking_id inválido"}), nil
	}
	if !in.Confirmed {
		return botJSON(map[string]any{"error": "requiere confirmed=true tras confirmar con el cliente"}), nil
	}
	owned, err := s.botBookingBelongsToPhone(ctx, restaurantID, in.BookingID, phone)
	if err != nil {
		return botJSON(map[string]any{"error": "error verificando la reserva"}), nil
	}
	if !owned {
		return botBookingNotFoundForPhone(), nil
	}

	err = withTx(ctx, s.db, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, nativeSQL(`
			INSERT INTO cancelled_bookings
				(restaurant_id, booking_id, reservation_date, party_size, reservation_time, customer_name,
				 contact_phone, contact_email, commentary, arroz_type, arroz_servings,
				 babyStrollers, highChairs, cancellation_date, cancelled_by)
			SELECT restaurant_id, id, reservation_date, party_size, reservation_time, customer_name,
				 contact_phone, contact_email, commentary, arroz_type, arroz_servings,
				 COALESCE(babyStrollers,0), COALESCE(highChairs,0), NOW(), 'whatsapp'
			FROM bookings WHERE id = ? AND restaurant_id = ?
		`, `
			INSERT INTO cancelled_bookings
				(restaurant_id, booking_id, reservation_date, party_size, reservation_time, customer_name,
				 contact_phone, contact_email, commentary, arroz_type, arroz_servings,
				 "babyStrollers", "highChairs", cancellation_date, cancelled_by)
			SELECT restaurant_id, id, reservation_date, party_size, CAST(reservation_time AS text), customer_name,
				 contact_phone, contact_email, commentary, arroz_type, arroz_servings,
				 COALESCE("babyStrollers",0), COALESCE("highChairs",0), date_trunc('second', statement_timestamp() AT TIME ZONE 'UTC'), 'whatsapp'
			FROM bookings WHERE id = ? AND restaurant_id = ?
		`), in.BookingID, restaurantID)
		if err != nil {
			return err
		}
		// Release the reserved floor/salon headcount before deleting.
		var wDate sql.NullString
		var wParty sql.NullInt64
		var wFloor, wSalon sql.NullInt64
		// The source ignores a failed read and continues the transaction: on
		// PG it runs inside a savepoint scope so the tx is not aborted.
		var qErr error
		_ = sqldb.TxStatementScope(ctx, sqlDialect, tx, func() error {
			qErr = tx.QueryRowContext(ctx, nativeSQL(`
			SELECT DATE_FORMAT(reservation_date, '%Y-%m-%d'), party_size, preferred_floor_number, preferred_salon_id
			FROM bookings WHERE id = ? AND restaurant_id = ?
		`, `
			SELECT to_char(reservation_date, 'YYYY-MM-DD'), party_size, preferred_floor_number, preferred_salon_id
			FROM bookings WHERE id = ? AND restaurant_id = ?
		`), in.BookingID, restaurantID).Scan(&wDate, &wParty, &wFloor, &wSalon)
			if errors.Is(qErr, sql.ErrNoRows) {
				return nil // not a statement error: nothing to roll back
			}
			return qErr
		})
		if qErr == nil && wDate.Valid && wParty.Valid {
			if occErr := s.applyBookingLocationOccupancy(ctx, tx, restaurantID, wDate.String, wFloor, wSalon, int(wParty.Int64), -1); occErr != nil {
				return occErr
			}
		}
		res, err := tx.ExecContext(ctx, portableSQL(`DELETE FROM bookings WHERE id = ? AND restaurant_id = ?`), in.BookingID, restaurantID)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
		return nil
	})
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return botJSON(map[string]any{"error": "reserva no encontrada"}), nil
		}
		return botJSON(map[string]any{"error": "error cancelando la reserva"}), nil
	}
	// Coordination id: booking_documents_v1 - the booking row is gone, release
	// its documents (booking_documents has no FK to bookings).
	s.purgeBookingDocuments(ctx, restaurantID, in.BookingID)

	return botJSON(map[string]any{"cancelled": true, "booking_id": in.BookingID}), nil
}

func (s *Server) botToolModifyBooking(ctx context.Context, restaurantID int, phone string, input json.RawMessage) (string, error) {
	var in struct {
		BookingID     int64  `json:"booking_id"`
		Date          string `json:"date"`
		Time          string `json:"time"`
		People        int    `json:"people"`
		RiceType      string `json:"rice_type"`
		RiceServings  int    `json:"rice_servings"`
		ClearRice     bool   `json:"clear_rice"`
		HighChairs    *int   `json:"high_chairs"`
		BabyStrollers *int   `json:"baby_strollers"`
		Confirmed     bool   `json:"confirmed"`
	}
	if err := json.Unmarshal(input, &in); err != nil || in.BookingID <= 0 {
		return botJSON(map[string]any{"error": "booking_id inválido"}), nil
	}
	if !in.Confirmed {
		return botJSON(map[string]any{"error": "requiere confirmed=true tras confirmar con el cliente"}), nil
	}
	owned, err := s.botBookingBelongsToPhone(ctx, restaurantID, in.BookingID, phone)
	if err != nil {
		return botJSON(map[string]any{"error": "error verificando la reserva"}), nil
	}
	if !owned {
		return botBookingNotFoundForPhone(), nil
	}

	sets := []string{}
	args := []any{}
	newDateISO := ""     // set when the date is being changed
	newPeople := 0       // set (>0) when party size is being changed
	resTimeStored := ""  // set when the time is being changed
	riceTypeStored := "" // set when rice is being changed
	riceServingsStored := ""
	if in.Date != "" {
		dateISO, err := parseBotDate(in.Date)
		if err != nil {
			return botJSON(map[string]any{"error": err.Error()}), nil
		}
		if dateISO <= botTodayISO() {
			return botJSON(map[string]any{"error": "la nueva fecha debe ser futura"}), nil
		}
		newDateISO = dateISO
		sets = append(sets, "reservation_date = ?")
		args = append(args, dateISO)
	}
	if in.Time != "" {
		resTime, err := ensureHHMMSS(strings.TrimSpace(in.Time))
		if err != nil {
			return botJSON(map[string]any{"error": "hora inválida"}), nil
		}
		sets = append(sets, "reservation_time = ?")
		args = append(args, resTime)
		resTimeStored = resTime
	}
	if in.People > 0 {
		if in.People > 100 {
			return botJSON(map[string]any{"error": "número de personas inválido"}), nil
		}
		newPeople = in.People
		sets = append(sets, "party_size = ?")
		args = append(args, in.People)
	}
	if in.ClearRice {
		sets = append(sets, "arroz_type = NULL", "arroz_servings = NULL")
	} else if in.RiceType != "" {
		servings := in.RiceServings
		if servings < 2 {
			servings = 2
		}
		bt, _ := json.Marshal([]string{in.RiceType})
		bs, _ := json.Marshal([]int{servings})
		sets = append(sets, "arroz_type = ?", "arroz_servings = ?")
		args = append(args, string(bt), string(bs))
		riceTypeStored = string(bt)
		riceServingsStored = string(bs)
	}
	if in.HighChairs != nil {
		sets = append(sets, sqlFragment("highChairs = ?", `"highChairs" = ?`))
		args = append(args, clampBotInt(*in.HighChairs, 0, 3))
	}
	if in.BabyStrollers != nil {
		sets = append(sets, sqlFragment("babyStrollers = ?", `"babyStrollers" = ?`))
		args = append(args, clampBotInt(*in.BabyStrollers, 0, 3))
	}
	if len(sets) == 0 {
		return botJSON(map[string]any{"error": "no se ha indicado ningún cambio"}), nil
	}

	// Moving the date or growing the party must re-validate day-open + capacity,
	// exactly like create_booking, so a modification can't overbook or land on a
	// closed day.
	if newDateISO != "" || newPeople > 0 {
		var curDate string
		var curParty int
		if err := s.db.QueryRowContext(ctx,
			// SOURCE BEHAVIOUR kept: parseTime renders DATE as RFC3339 text;
			// pgx date -> time.Time yields the same string.
			portableSQL("SELECT reservation_date, party_size FROM bookings WHERE id = ? AND restaurant_id = ?"),
			in.BookingID, restaurantID).Scan(&curDate, &curParty); err != nil {
			return botJSON(map[string]any{"error": "error verificando la reserva"}), nil
		}
		effDate := curDate
		if newDateISO != "" {
			effDate = newDateISO
		}
		effPeople := curParty
		if newPeople > 0 {
			effPeople = newPeople
		}
		if sched, serr := s.botResolveDaySchedule(ctx, restaurantID, effDate); serr == nil && !sched.Open {
			return botJSON(map[string]any{"error": "el restaurante no abre ese día; propón otra fecha"}), nil
		}
		limit, total, err := s.botDayCapacity(ctx, restaurantID, effDate)
		if err != nil {
			return botJSON(map[string]any{"error": "error consultando capacidad"}), nil
		}
		// This booking's own seats are already counted in `total` when it stays on
		// the same date; exclude them so we measure the *net* change.
		existing := 0
		if curDate == effDate {
			existing = curParty
		}
		if over, free := botOverCapacity(limit, total, existing, effPeople); over {
			return botJSON(map[string]any{"error": "no hay disponibilidad suficiente para esa fecha", "free_seats": free}), nil
		}
	}

	args = append(args, in.BookingID, restaurantID)

	// Snapshot the pre-update values so every applied change is recorded for
	// the "Modificadas" tab. Coordination id: booking-modification-recorded.
	var snap struct {
		date, time, customerName, contactPhone, riceType, riceServings string
		party, strollers, highChairs                                   int
	}
	var riceType, riceServings sql.NullString
	snapErr := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT DATE_FORMAT(reservation_date, '%Y-%m-%d'),
		       TIME_FORMAT(reservation_time, '%H:%i:%s'),
		       party_size, customer_name, contact_phone,
		       arroz_type, arroz_servings, babyStrollers, highChairs
		FROM bookings WHERE id = ? AND restaurant_id = ?
	`, `
		SELECT to_char(reservation_date, 'YYYY-MM-DD'),
		       to_char(reservation_time, 'HH24:MI:SS'),
		       party_size, customer_name, contact_phone,
		       arroz_type, arroz_servings, "babyStrollers", "highChairs"
		FROM bookings WHERE id = ? AND restaurant_id = ?
	`), in.BookingID, restaurantID).Scan(
		&snap.date, &snap.time, &snap.party, &snap.customerName, &snap.contactPhone,
		&riceType, &riceServings, &snap.strollers, &snap.highChairs)
	if snapErr != nil {
		return botJSON(map[string]any{"error": "error verificando la reserva"}), nil
	}
	snap.riceType = riceType.String
	snap.riceServings = riceServings.String

	query := fmt.Sprintf("UPDATE bookings SET %s WHERE id = ? AND restaurant_id = ?", strings.Join(sets, ", "))
	// booking_day_lock_v1: when date or party changes, the authoritative
	// capacity recheck and the UPDATE run in ONE tx under the lock of both
	// days (old and new, ascending). The booking's day is re-read under the
	// lock; if it moved meanwhile the change is refused (no wrong-day lock).
	mtx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return botJSON(map[string]any{"error": "error modificando la reserva"}), nil
	}
	defer func() { _ = mtx.Rollback() }()
	if newDateISO != "" || newPeople > 0 {
		effDate := snap.date
		if newDateISO != "" {
			effDate = newDateISO
		}
		effPeople := snap.party
		if newPeople > 0 {
			effPeople = newPeople
		}
		if err := lockBookingDays(ctx, mtx, restaurantID, snap.date, effDate); err != nil {
			return botJSON(map[string]any{"error": "error modificando la reserva"}), nil
		}
		var lockedDate string
		var lockedParty int
		if err := mtx.QueryRowContext(ctx, nativeSQL(`SELECT DATE_FORMAT(reservation_date, '%Y-%m-%d'), party_size FROM bookings WHERE id = ? AND restaurant_id = ?`, `SELECT to_char(reservation_date, 'YYYY-MM-DD'), party_size FROM bookings WHERE id = ? AND restaurant_id = ?`), in.BookingID, restaurantID).Scan(&lockedDate, &lockedParty); err != nil {
			return botJSON(map[string]any{"error": "error verificando la reserva"}), nil
		}
		if lockedDate != snap.date || lockedParty != snap.party {
			return botJSON(map[string]any{"error": "la reserva cambió mientras se modificaba; vuelve a consultarla"}), nil
		}
		limit, total, err := s.botDayCapacityOn(ctx, mtx, restaurantID, effDate)
		if err != nil {
			return botJSON(map[string]any{"error": "error consultando capacidad"}), nil
		}
		existing := 0
		if lockedDate == effDate {
			existing = lockedParty
		}
		if over, free := botOverCapacity(limit, total, existing, effPeople); over {
			return botJSON(map[string]any{"error": "no hay disponibilidad suficiente para esa fecha", "free_seats": free}), nil
		}
	}
	// Fixed set items (camelCase quoted per dialect), rebound once.
	if _, err := mtx.ExecContext(ctx, portableSQL(query), args...); err != nil {
		return botJSON(map[string]any{"error": "error modificando la reserva"}), nil
	}
	if err := mtx.Commit(); err != nil {
		return botJSON(map[string]any{"error": "error modificando la reserva"}), nil
	}

	// Record tracked changes with the WhatsApp attribution for the tab.
	const botActor = "whatsapp"
	const botActorName = "Asistente WhatsApp"
	record := func(field, oldVal, newVal string) {
		s.insertBookingModification(ctx, restaurantID, int(in.BookingID), snap.date, field,
			oldVal, newVal, botActor, nil, botActorName, snap.customerName, snap.contactPhone)
	}
	if newDateISO != "" {
		record("date", snap.date, newDateISO)
	}
	if in.Time != "" {
		record("time", snap.time, resTimeStored)
	}
	if newPeople > 0 {
		record("party_size", fmt.Sprintf("%d", snap.party), fmt.Sprintf("%d", in.People))
	}
	if in.ClearRice || in.RiceType != "" {
		newType, newServ := "", ""
		if !in.ClearRice {
			newType, newServ = riceTypeStored, riceServingsStored
		}
		record("rice", fmt.Sprintf("%v|%v", snap.riceType, snap.riceServings), newType+"|"+newServ)
	}
	if in.BabyStrollers != nil {
		record("strollers", fmt.Sprintf("%d", snap.strollers), fmt.Sprintf("%d", clampBotInt(*in.BabyStrollers, 0, 3)))
	}
	if in.HighChairs != nil {
		record("high_chairs", fmt.Sprintf("%d", snap.highChairs), fmt.Sprintf("%d", clampBotInt(*in.HighChairs, 0, 3)))
	}
	return botJSON(map[string]any{"modified": true, "booking_id": in.BookingID}), nil
}

func (s *Server) botBookingBelongsToPhone(ctx context.Context, restaurantID int, bookingID int64, phone string) (bool, error) {
	_, found, err := s.botOwnedBookingDate(ctx, restaurantID, bookingID, phone)
	return found, err
}

func clampBotInt(v, lo, hi int) int {
	if v < lo {
		return lo
	}
	if v > hi {
		return hi
	}
	return v
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// botOverCapacity decides whether adding `want` seats exceeds the day limit,
// given the day's current booked `total` and the seats (`existing`) already
// counted in `total` for the booking being modified (0 for a new booking).
// Returns the exceeded flag and the number of still-free seats.
func botOverCapacity(limit, total, existing, want int) (over bool, free int) {
	free = maxInt(0, limit-(total-existing))
	over = limit <= 0 || (total-existing+want) > limit
	return over, free
}

// botMemberForPhone resolves an active employee by either phone field. The
// comparison is done in Go because existing installations store numbers in
// national and E.164 formats inconsistently.
func (s *Server) botMemberForPhone(ctx context.Context, restaurantID int, phone string) (int64, string, error) {
	want := digitsOnly(phone)
	rows, err := s.db.QueryContext(ctx, portableSQL(`SELECT id, first_name, last_name, COALESCE(phone,''), COALESCE(whatsapp_number,'') FROM restaurant_members WHERE restaurant_id=? AND is_active=1`), restaurantID)
	if err != nil {
		return 0, "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var first, last, p, wp string
		if err := rows.Scan(&id, &first, &last, &p, &wp); err != nil {
			return 0, "", err
		}
		for _, candidate := range []string{p, wp} {
			d := digitsOnly(candidate)
			if d != "" && (d == want || strings.TrimPrefix(d, "34") == strings.TrimPrefix(want, "34")) {
				return id, strings.TrimSpace(first + " " + last), nil
			}
		}
	}
	return 0, "", nil
}

func botMemberDateRange(input json.RawMessage) (string, string, error) {
	var in struct {
		Week     string `json:"week"`
		Date     string `json:"date"`
		DateFrom string `json:"date_from"`
		DateTo   string `json:"date_to"`
		FromDate string `json:"from_date"`
		ToDate   string `json:"to_date"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return "", "", errors.New("parámetros inválidos")
	}
	// A week is always Monday-Sunday in the restaurant's local calendar.
	// Explicit dates remain supported for backwards compatibility and take
	// precedence when supplied alongside week.
	fromRaw := strings.TrimSpace(in.DateFrom)
	if fromRaw == "" {
		fromRaw = strings.TrimSpace(in.FromDate)
	}
	toRaw := strings.TrimSpace(in.DateTo)
	if toRaw == "" {
		toRaw = strings.TrimSpace(in.ToDate)
	}
	if fromRaw == "" {
		fromRaw = strings.TrimSpace(in.Date)
	}
	if fromRaw == "" && toRaw == "" && strings.TrimSpace(in.Week) != "" {
		week := strings.ToLower(strings.TrimSpace(in.Week))
		if week != "current" && week != "next" {
			return "", "", errors.New(`week debe ser "current" o "next"`)
		}
		now := time.Now()
		mondayOffset := (int(now.Weekday()) + 6) % 7
		monday := now.AddDate(0, 0, -mondayOffset)
		if week == "next" {
			monday = monday.AddDate(0, 0, 7)
		}
		return monday.Format("2006-01-02"), monday.AddDate(0, 0, 6).Format("2006-01-02"), nil
	}
	if fromRaw == "" {
		fromRaw = time.Now().Format("2006-01-02")
	}
	if toRaw == "" {
		toRaw = fromRaw
	}
	var err error
	from, err := parseBotDate(fromRaw)
	if err != nil {
		return "", "", err
	}
	to, err := parseBotDate(toRaw)
	if err != nil {
		return "", "", err
	}
	if from > to {
		return "", "", errors.New("date_from no puede ser posterior a date_to")
	}
	return from, to, nil
}

func (s *Server) botToolMemberSchedule(ctx context.Context, restaurantID int, phone string, input json.RawMessage) (string, error) {
	id, name, err := s.botMemberForPhone(ctx, restaurantID, phone)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando empleado"}), nil
	}
	if id == 0 {
		return botJSON(map[string]any{"error": "no hay un empleado activo asociado a este teléfono"}), nil
	}
	from, to, err := botMemberDateRange(input)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	rows, err := s.db.QueryContext(ctx, nativeSQL(`SELECT id, DATE_FORMAT(work_date,'%Y-%m-%d'), TIME_FORMAT(start_time,'%H:%i'), TIME_FORMAT(end_time,'%H:%i'), COALESCE(notes,'') FROM member_work_schedules WHERE restaurant_id=? AND restaurant_member_id=? AND work_date BETWEEN ? AND ? ORDER BY work_date,start_time,id LIMIT 100`, `SELECT id, to_char(work_date,'YYYY-MM-DD'), to_char(start_time,'HH24:MI'), to_char(end_time,'HH24:MI'), COALESCE(notes,'') FROM member_work_schedules WHERE restaurant_id=? AND restaurant_member_id=? AND work_date BETWEEN ? AND ? ORDER BY work_date,start_time,id LIMIT 100`), restaurantID, id, from, to)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando horario"}), nil
	}
	defer rows.Close()
	out := []map[string]any{}
	for rows.Next() {
		var sid int64
		var date, start, end, note string
		if err := rows.Scan(&sid, &date, &start, &end, &note); err != nil {
			return botJSON(map[string]any{"error": "error leyendo horario"}), nil
		}
		out = append(out, map[string]any{"id": sid, "date": date, "start_time": start, "end_time": end, "notes": note})
	}
	return botJSON(map[string]any{"member": name, "date_from": from, "date_to": to, "schedules": out, "count": len(out)}), nil
}

func (s *Server) botToolMemberAttendance(ctx context.Context, restaurantID int, phone string, input json.RawMessage) (string, error) {
	id, name, err := s.botMemberForPhone(ctx, restaurantID, phone)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando empleado"}), nil
	}
	if id == 0 {
		return botJSON(map[string]any{"error": "no hay un empleado activo asociado a este teléfono"}), nil
	}
	from, to, err := botMemberDateRange(input)
	if err != nil {
		return botJSON(map[string]any{"error": err.Error()}), nil
	}
	rows, err := s.db.QueryContext(ctx, nativeSQL(`SELECT id,DATE_FORMAT(work_date,'%Y-%m-%d'),COALESCE(TIME_FORMAT(start_time,'%H:%i'),''),COALESCE(TIME_FORMAT(end_time,'%H:%i'),''),minutes_worked,COALESCE(source,''),COALESCE(notes,'') FROM member_time_entries WHERE restaurant_id=? AND restaurant_member_id=? AND work_date BETWEEN ? AND ? ORDER BY work_date,start_time,id LIMIT 100`, `SELECT id,to_char(work_date,'YYYY-MM-DD'),COALESCE(to_char(start_time,'HH24:MI'),''),COALESCE(to_char(end_time,'HH24:MI'),''),minutes_worked,COALESCE(source,''),COALESCE(notes,'') FROM member_time_entries WHERE restaurant_id=? AND restaurant_member_id=? AND work_date BETWEEN ? AND ? ORDER BY work_date,start_time NULLS FIRST,id LIMIT 100`), restaurantID, id, from, to)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando asistencia"}), nil
	}
	defer rows.Close()
	out := []map[string]any{}
	total := 0
	for rows.Next() {
		var eid int64
		var date, start, end, source, note string
		var mins int
		if err := rows.Scan(&eid, &date, &start, &end, &mins, &source, &note); err != nil {
			return botJSON(map[string]any{"error": "error leyendo asistencia"}), nil
		}
		total += mins
		out = append(out, map[string]any{"id": eid, "date": date, "start_time": start, "end_time": end, "minutes_worked": mins, "source": source, "notes": note})
	}
	return botJSON(map[string]any{"member": name, "date_from": from, "date_to": to, "entries": out, "count": len(out), "total_minutes": total}), nil
}

func (s *Server) botToolMemberAccess(ctx context.Context, restaurantID int, phone string) (string, error) {
	id, name, err := s.botMemberForPhone(ctx, restaurantID, phone)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando empleado"}), nil
	}
	if id == 0 {
		return botJSON(map[string]any{"error": "no hay un empleado activo asociado a este teléfono"}), nil
	}
	var userID sql.NullInt64
	var email sql.NullString
	var must sql.NullBool
	err = s.db.QueryRowContext(ctx, portableSQL(`SELECT m.bo_user_id,COALESCE(u.email,''),COALESCE(u.must_change_password,0) FROM restaurant_members m LEFT JOIN bo_users u ON u.id=m.bo_user_id WHERE m.restaurant_id=? AND m.id=?`), restaurantID, id).Scan(&userID, &email, &must)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return botJSON(map[string]any{"error": "error consultando acceso"}), nil
	}
	return botJSON(map[string]any{"member": name, "has_access": userID.Valid && userID.Int64 > 0, "email": email.String, "must_change_password": must.Bool, "password": nil}), nil
}

// botHandleAttendanceCommand executes the small, deliberately non-LLM clock
// command surface exposed over WhatsApp. Exact commands only are accepted.
// Returning false means the message belongs to the normal conversational bot.
// botAttendanceCommand recognizes the deliberately small, exact command
// surface exposed over WhatsApp. It is kept independent from Server so command
// recognition can be tested without a database or provider connection.
func botAttendanceCommand(text string) (string, bool) {
	command := strings.ToLower(strings.TrimSpace(text))
	command = strings.TrimPrefix(command, "/")
	switch command {
	case "start", "iniciar":
		return "start", true
	case "stop", "detener":
		return "stop", true
	case "status", "estado", "fichaje":
		return "status", true
	default:
		return "", false
	}
}

func (s *Server) botHandleAttendanceCommand(ctx context.Context, restaurantID int, msg botWebhookMessage) bool {
	command, ok := botAttendanceCommand(msg.Text)
	if !ok {
		return false
	}
	id, _, err := s.botMemberForPhone(ctx, restaurantID, msg.Sender)
	if err != nil || id == 0 {
		s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "No hay un empleado activo asociado a este teléfono.")
		return true
	}
	entitled, entitlementErr := s.hasActiveRecurringFeature(ctx, restaurantID, boPremiumWhatsAppFeatureKey)
	if entitlementErr != nil || !entitled {
		s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "El fichaje por WhatsApp no está habilitado para este restaurante.")
		return true
	}
	var verified bool
	if err := s.db.QueryRowContext(ctx, portableSQL(`SELECT whatsapp_verified_at IS NOT NULL FROM restaurant_members WHERE restaurant_id=? AND id=? AND is_active=1`), restaurantID, id).Scan(&verified); err != nil || !verified {
		s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "Debes verificar tu número de WhatsApp antes de fichar.")
		return true
	}
	// Serialize check-then-write operations, as the backoffice handlers do.
	s.fichajeMu.Lock()
	defer s.fichajeMu.Unlock()
	var entryID int64
	var workDate, start string
	err = s.db.QueryRowContext(ctx, nativeSQL(`SELECT id, DATE_FORMAT(work_date,'%Y-%m-%d'), TIME_FORMAT(start_time,'%H:%i')
		FROM member_time_entries WHERE restaurant_id=? AND restaurant_member_id=? AND end_time IS NULL ORDER BY id DESC LIMIT 1`, `SELECT id, to_char(work_date,'YYYY-MM-DD'), to_char(start_time,'HH24:MI')
		FROM member_time_entries WHERE restaurant_id=? AND restaurant_member_id=? AND end_time IS NULL ORDER BY id DESC LIMIT 1`), restaurantID, id).Scan(&entryID, &workDate, &start)
	active := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "No se ha podido consultar el fichaje.")
		return true
	}

	switch command {
	case "start", "iniciar":
		if active {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "Ya tienes un fichaje activo desde "+start+".")
			return true
		}
		now := time.Now().In(boMadridTZ)
		res, e := s.db.ExecContext(ctx, portableSQL(`INSERT INTO member_time_entries (restaurant_member_id,restaurant_id,work_date,start_time,end_time,minutes_worked,source) VALUES (?,?,?,?,NULL,0,'whatsapp')`), id, restaurantID, now.Format("2006-01-02"), now.Format("15:04:05"))
		if e != nil {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "No se ha podido iniciar el fichaje.")
		} else {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "Fichaje iniciado a las "+now.Format("15:04")+".")
			_ = res
		}
	case "stop", "detener":
		if !active {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "No tienes un fichaje activo.")
			return true
		}
		now := time.Now().In(boMadridTZ)
		_, e := s.db.ExecContext(ctx, nativeSQL(`UPDATE member_time_entries SET end_time=?, minutes_worked=GREATEST(0,TIMESTAMPDIFF(MINUTE,CONCAT(work_date,' ',start_time),?)), source='whatsapp' WHERE id=? AND restaurant_id=? AND restaurant_member_id=? AND end_time IS NULL`, `UPDATE member_time_entries SET end_time=?, minutes_worked=(SELECT CASE WHEN d IS NULL THEN NULL ELSE GREATEST(0, d) END FROM (SELECT CAST(trunc(EXTRACT(EPOCH FROM (CAST(? AS timestamp) - (work_date + start_time))) / 60) AS integer) AS d) mins), source='whatsapp' WHERE id=? AND restaurant_id=? AND restaurant_member_id=? AND end_time IS NULL`), now.Format("15:04:05"), now.Format("2006-01-02 15:04:05"), entryID, restaurantID, id)
		if e != nil {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "No se ha podido detener el fichaje.")
		} else {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "Fichaje detenido a las "+now.Format("15:04")+".")
		}
	case "status", "estado", "fichaje":
		if active {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "Tienes un fichaje activo desde "+start+" del "+workDate+".")
		} else {
			s.botSendAttendanceReply(ctx, restaurantID, msg.Sender, "No tienes un fichaje activo.")
		}
	}
	return true
}

func (s *Server) botSendAttendanceReply(ctx context.Context, restaurantID int, sender, text string) {
	if gw, ok := s.botGatewayFor(ctx, restaurantID); ok && s.sendWhatsAppTextTracked(ctx, restaurantID, gw, sender, text, "attendance") == nil {
	}
}
