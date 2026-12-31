package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/sqldb"
)

func (s *Server) handleBOBookingsExport(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	date := strings.TrimSpace(r.URL.Query().Get("date"))
	if date == "" || !isValidISODate(date) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Invalid date format. Use YYYY-MM-DD",
		})
		return
	}

	bookings, err := s.boFetchBookingsForExport(r.Context(), a.ActiveRestaurantID, date)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando bookings")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"bookings": bookings,
	})
}

func (s *Server) handleBOBookingGet(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	idStr := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Invalid booking id",
		})
		return
	}

	b, err := s.boFetchBookingByID(r.Context(), a.ActiveRestaurantID, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"success": false,
				"message": "Booking not found",
			})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando booking")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"booking": b,
	})
}

type boBookingUpsertReq struct {
	ReservationDate string `json:"reservation_date"`
	ReservationTime string `json:"reservation_time"`
	PartySize       int    `json:"party_size"`
	CustomerName    string `json:"customer_name"`
	ContactPhone    string `json:"contact_phone"`
	ContactPhoneCC  string `json:"contact_phone_country_code"`

	ContactEmail         *string `json:"contact_email,omitempty"`
	TableNumber          *string `json:"table_number,omitempty"`
	PreferredFloorNumber *int    `json:"preferred_floor_number,omitempty"`
	Commentary           *string `json:"commentary,omitempty"`
	Children             *int    `json:"children,omitempty"`
	BabyStrollers        *int    `json:"babyStrollers,omitempty"`
	HighChairs           *int    `json:"highChairs,omitempty"`

	// Coordination id: mobility_issues_v1 ("problemas de movilidad" answer).
	HasMobilityIssues *bool `json:"has_mobility_issues,omitempty"`
	MobilityPeople    *int  `json:"mobility_people,omitempty"`

	// Coordination id: booking_is_event_v1 - event/negotiation booking flag.
	IsEvent *bool `json:"is_event,omitempty"`

	// Coordination id: booking_documents_v1 - "Enviar copia al cliente": attach
	// the booking's documents to the confirmation email and WhatsApp message.
	SendDocumentsToClient *bool `json:"send_documents_to_client,omitempty"`
	// Draft document ids uploaded before the booking existed (anadir). They are
	// claimed by the new booking; unknown or foreign ids are ignored.
	DocumentIDs []int64 `json:"document_ids,omitempty"`

	// Multi-arroz (non group menu).
	ArrozTypes    []string `json:"arroz_types,omitempty"`
	ArrozServings []int    `json:"arroz_servings,omitempty"`

	// Menú de grupo.
	SpecialMenu    bool            `json:"special_menu"`
	MenuDeGrupoID  *int            `json:"menu_de_grupo_id,omitempty"`
	PrincipalesRaw json.RawMessage `json:"principales_json,omitempty"`

	// Coordination id: booking_extras_v1 (selected extras, both modes).
	Extras []int64 `json:"extras,omitempty"`

	// Coordination id: special_booking_v1 (per-date special booking block).
	// When present (and non-null), the server validates against the date's
	// active special_dates settings and snapshots into special_json + sets
	// is_special_booking + is_prereserva. Pointer so we can distinguish
	// "not provided" from "explicit null" (clears).
	Special *specialBookingReq `json:"special,omitempty"`
}

func (s *Server) handleBOBookingCreate(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req boBookingUpsertReq
	if err := readJSONBody(r, &req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid JSON",
		})
		return
	}

	booking, err := s.boNormalizeAndValidateBookingInput(r.Context(), a.ActiveRestaurantID, boNormalizeInput{
		ReservationDate:         req.ReservationDate,
		ReservationTime:         req.ReservationTime,
		PartySize:               req.PartySize,
		CustomerName:            req.CustomerName,
		ContactPhone:            req.ContactPhone,
		ContactPhoneCountryCode: req.ContactPhoneCC,
		ContactEmail:            req.ContactEmail,
		TableNumber:             req.TableNumber,
		PreferredFloorNumber:    req.PreferredFloorNumber,
		Commentary:              req.Commentary,
		Children:                req.Children,
		BabyStrollers:           req.BabyStrollers,
		HighChairs:              req.HighChairs,
		ArrozTypes:              req.ArrozTypes,
		ArrozServings:           req.ArrozServings,
		ArrozTypesTouched:       len(req.ArrozTypes) > 0 || len(req.ArrozServings) > 0,
		ArrozServingsTouched:    len(req.ArrozTypes) > 0 || len(req.ArrozServings) > 0,
		SpecialMenu:             req.SpecialMenu,
		MenuDeGrupoID:           req.MenuDeGrupoID,
		PrincipalesRaw:          req.PrincipalesRaw,
		HasMobilityIssues:       req.HasMobilityIssues,
		MobilityPeople:          req.MobilityPeople,
		Extras:                  req.Extras,
		ExtrasTouched:           req.Extras != nil,
		Special:                 req.Special,
		SpecialTouched:          req.Special != nil,
	})
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	id, duplicate, err := s.boInsertBooking(r.Context(), a.ActiveRestaurantID, booking)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error creando booking")
		return
	}
	s.boSetBookingIsEvent(r.Context(), a.ActiveRestaurantID, int64(id), req.IsEvent)
	// Coordination id: booking_documents_v1 - bind the draft uploads to the new
	// booking and store the send-to-client toggle BEFORE the notifications, so
	// the confirmation can already carry the documents.
	s.boSetBookingSendDocumentsToClient(r.Context(), a.ActiveRestaurantID, int64(id), req.SendDocumentsToClient)
	if claimed := s.bindDraftDocumentsToBooking(r.Context(), a.ActiveRestaurantID, a.User.ID, int64(id), req.DocumentIDs); len(req.DocumentIDs) > 0 && claimed < len(req.DocumentIDs) {
		// Best-effort binding must never fail the reservation, but a silently
		// dropped attachment is impossible to diagnose later, so say how many
		// of the ids the staff sent actually landed on this booking.
		log.Printf("[booking_documents_v1] restaurant=%d booking=%d partial_bind=%d/%d", a.ActiveRestaurantID, id, claimed, len(req.DocumentIDs))
	}

	out, err := s.boFetchBookingByID(r.Context(), a.ActiveRestaurantID, id)
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success":   true,
			"id":        id,
			"duplicate": duplicate,
		})
		return
	}
	// Coordination id: bo_booking_idempotent_create_v1 - a double submit /
	// retry of the identical booking inside the dedup window returns the
	// booking that already exists: no second row, no second WhatsApp/email,
	// no second webhook.
	if duplicate {
		log.Printf("[bo_booking_idempotent_create_v1] restaurant=%d booking=%d duplicate_create_suppressed=true", a.ActiveRestaurantID, id)
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success":            true,
			"id":                 id,
			"booking":            out,
			"duplicate":          true,
			"message":            "Esta reserva ya estaba creada; no se ha duplicado.",
			"notifications_sent": false,
			"whatsapp_sent":      false,
			"email_sent":         false,
		})
		return
	}

	// Send notifications (WhatsApp + Email). Booking is already committed.
	// For backoffice, notification failure is reported as a warning in the response.
	notifData := boBookingToNotificationData(booking, id)
	// Coordination id: special_booking_qr_v1 - special-date bookings created
	// from the backoffice carry the same summary + QR as the public flow.
	if toBool(out["is_special_booking"]) {
		notifData["is_special_booking"] = true
		notifData["is_prereserva"] = out["is_prereserva"]
		notifData["special"] = out["special"]
		if qr := s.ensureBookingQR(r.Context(), a.ActiveRestaurantID, int64(id), anyToString(out["reservation_date"])); qr != nil {
			notifData[bookingQRKey] = qr
		}
	}
	s.broadcastBookingChanged(a.ActiveRestaurantID, int64(id), "booking_created")
	var whatsappSent, emailSent bool
	var notificationWarning string

	// Coordination id: booking_documents_v1 - with "Enviar copia al cliente" on,
	// the documents travel with the confirmation email and WhatsApp message.
	if toBool(out["send_documents_to_client"]) {
		if files := s.bookingDocumentPayloadsForSend(r.Context(), a.ActiveRestaurantID, int64(id)); len(files) > 0 {
			notifData[bookingDocumentsKey] = files
		}
	}

	if waErr := sendBookingWhatsAppToCustomer(r.Context(), s, a.ActiveRestaurantID, notifData, int64(id)); waErr != nil {
		log.Printf("WhatsApp notification failed for backoffice booking #%d: %v", id, waErr)
		notificationWarning = "WhatsApp: " + waErr.Error()
	} else {
		whatsappSent = true
	}

	if custSent, restSent, emErr := sendBookingConfirmationEmails(r.Context(), s, a.ActiveRestaurantID, notifData, int64(id)); emErr != nil {
		log.Printf("Email notification failed for backoffice booking #%d: %v", id, emErr)
		if notificationWarning != "" {
			notificationWarning += "; "
		}
		notificationWarning += "Email: " + emErr.Error()
	} else {
		emailSent = custSent || restSent
	}

	resp := map[string]any{
		"success":            true,
		"booking":            out,
		"notifications_sent": whatsappSent && emailSent,
		"whatsapp_sent":      whatsappSent,
		"email_sent":         emailSent,
	}
	if notificationWarning != "" {
		resp["notification_warning"] = notificationWarning
	}

	httpx.WriteJSON(w, http.StatusOK, resp)

	s.emitN8nWebhookAsync(a.ActiveRestaurantID, "booking.created", map[string]any{
		"source":               "backoffice",
		"bookingId":            id,
		"reservationDate":      booking.ReservationDate,
		"reservationTime":      booking.ReservationTime,
		"partySize":            booking.PartySize,
		"customerName":         booking.CustomerName,
		"contactPhone":         booking.ContactPhone,
		"contactEmail":         booking.ContactEmail,
		"specialMenu":          booking.SpecialMenu,
		"menuDeGrupoId":        booking.MenuDeGrupoID,
		"preferredFloorNumber": nullableInt64OrNil(booking.PreferredFloorNumber),
	})
}

type boBookingPatchReq struct {
	ReservationDate      *string `json:"reservation_date,omitempty"`
	ReservationTime      *string `json:"reservation_time,omitempty"`
	PartySize            *int    `json:"party_size,omitempty"`
	CustomerName         *string `json:"customer_name,omitempty"`
	ContactPhone         *string `json:"contact_phone,omitempty"`
	ContactPhoneCC       *string `json:"contact_phone_country_code,omitempty"`
	ContactEmail         *string `json:"contact_email,omitempty"`
	TableNumber          *string `json:"table_number,omitempty"`
	PreferredFloorNumber *int    `json:"preferred_floor_number,omitempty"`
	Commentary           *string `json:"commentary,omitempty"`
	Children             *int    `json:"children,omitempty"`
	BabyStrollers        *int    `json:"babyStrollers,omitempty"`
	HighChairs           *int    `json:"highChairs,omitempty"`

	// Coordination id: mobility_issues_v1 ("problemas de movilidad" answer).
	HasMobilityIssues *bool `json:"has_mobility_issues,omitempty"`
	MobilityPeople    *int  `json:"mobility_people,omitempty"`

	// Coordination id: booking_is_event_v1 - event/negotiation booking flag.
	IsEvent *bool `json:"is_event,omitempty"`

	// Coordination id: booking_documents_v1
	SendDocumentsToClient *bool     `json:"send_documents_to_client,omitempty"`
	DocumentIDs           []int64   `json:"document_ids,omitempty"`
	ArrozTypes            *[]string `json:"arroz_types,omitempty"`
	ArrozServings         *[]int    `json:"arroz_servings,omitempty"`

	SpecialMenu    *bool            `json:"special_menu,omitempty"`
	MenuDeGrupoID  *int             `json:"menu_de_grupo_id,omitempty"`
	PrincipalesRaw *json.RawMessage `json:"principales_json,omitempty"`

	// Coordination id: booking_extras_v1
	Extras *[]int64 `json:"extras,omitempty"`

	// Coordination id: special_booking_v1 (special booking block on PATCH).
	// SpecialPatch is the raw JSON for the `special` key: lets us
	// distinguish "absent" (no key, leave stored untouched) from
	// "explicit null" (clear special fields) from "object" (replace).
	SpecialPatch json.RawMessage `json:"special,omitempty"`
}

func (s *Server) handleBOBookingPatch(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	idStr := strings.TrimSpace(chi.URLParam(r, "id"))
	id, err := strconv.Atoi(idStr)
	if err != nil || id <= 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": "Invalid booking id",
		})
		return
	}

	current, err := s.boFetchBookingByID(r.Context(), a.ActiveRestaurantID, id)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{
				"success": false,
				"message": "Booking not found",
			})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando booking")
		return
	}

	var req boBookingPatchReq
	if err := readJSONBody(r, &req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid JSON",
		})
		return
	}

	// Apply patch to current (typed as map[string]any) into normalize input.
	input := boNormalizeInput{
		ReservationDate:         current["reservation_date"].(string),
		ReservationTime:         current["reservation_time"].(string),
		PartySize:               int(current["party_size"].(int64)),
		CustomerName:            current["customer_name"].(string),
		ContactPhone:            anyToString(current["contact_phone"]),
		ContactPhoneCountryCode: anyToString(current["contact_phone_country_code"]),
	}

	if v := strings.TrimSpace(anyToString(current["contact_email"])); v != "" {
		input.ContactEmail = &v
	}
	if v := strings.TrimSpace(anyToString(current["table_number"])); v != "" {
		input.TableNumber = &v
	}
	if v, ok := current["preferred_floor_number"].(int64); ok {
		n := int(v)
		input.PreferredFloorNumber = &n
	}
	if v := strings.TrimSpace(anyToString(current["commentary"])); v != "" {
		input.Commentary = &v
	}
	if v, ok := current["babyStrollers"].(int64); ok {
		n := int(v)
		input.BabyStrollers = &n
	}
	if v, ok := current["highChairs"].(int64); ok {
		n := int(v)
		input.HighChairs = &n
	}
	if v, ok := current["children"].(int64); ok {
		n := int(v)
		input.Children = &n
	}
	// Coordination id: mobility_issues_v1
	if v, ok := current["has_mobility_issues"].(bool); ok {
		has := v
		input.HasMobilityIssues = &has
	}
	if v, ok := current["mobility_people"].(int64); ok {
		n := int(v)
		input.MobilityPeople = &n
	}
	if v, ok := current["special_menu"].(bool); ok {
		input.SpecialMenu = v
	}
	if v, ok := current["menu_de_grupo_id"].(int64); ok && v > 0 {
		n := int(v)
		input.MenuDeGrupoID = &n
	}
	if v := strings.TrimSpace(anyToString(current["principales_json"])); v != "" {
		input.PrincipalesRaw = json.RawMessage(v)
	}

	// Apply patch fields.
	if req.ReservationDate != nil {
		input.ReservationDate = *req.ReservationDate
	}
	if req.ReservationTime != nil {
		input.ReservationTime = *req.ReservationTime
	}
	if req.PartySize != nil {
		input.PartySize = *req.PartySize
	}
	if req.CustomerName != nil {
		input.CustomerName = *req.CustomerName
	}
	if req.ContactPhone != nil {
		input.ContactPhone = *req.ContactPhone
	}
	if req.ContactPhoneCC != nil {
		input.ContactPhoneCountryCode = *req.ContactPhoneCC
	}
	if req.ContactEmail != nil {
		input.ContactEmail = req.ContactEmail
	}
	if req.TableNumber != nil {
		input.TableNumber = req.TableNumber
	}
	if req.PreferredFloorNumber != nil {
		input.PreferredFloorNumber = req.PreferredFloorNumber
	}
	if req.Commentary != nil {
		input.Commentary = req.Commentary
	}
	if req.BabyStrollers != nil {
		input.BabyStrollers = req.BabyStrollers
	}
	if req.HighChairs != nil {
		input.HighChairs = req.HighChairs
	}
	if req.Children != nil {
		input.Children = req.Children
	}
	if req.HasMobilityIssues != nil {
		input.HasMobilityIssues = req.HasMobilityIssues
	}
	if req.MobilityPeople != nil {
		input.MobilityPeople = req.MobilityPeople
	}
	if req.SpecialMenu != nil {
		input.SpecialMenu = *req.SpecialMenu
	}
	if req.MenuDeGrupoID != nil {
		input.MenuDeGrupoID = req.MenuDeGrupoID
	}
	if req.PrincipalesRaw != nil {
		input.PrincipalesRaw = json.RawMessage(*req.PrincipalesRaw)
	}

	if req.ArrozTypes != nil {
		input.ArrozTypes = *req.ArrozTypes
		input.ArrozTypesTouched = true
	}
	if req.ArrozServings != nil {
		input.ArrozServings = *req.ArrozServings
		input.ArrozServingsTouched = true
	}
	if req.Extras != nil {
		input.Extras = *req.Extras
		input.ExtrasTouched = true
	}

	// Coordination id: special_booking_v1 - PATCH semantics for `special`:
	// - key absent in body: leave stored special untouched (SpecialTouched=false).
	// - key present as null: clear (SpecialTouched=true, Special=nil).
	// - key present as object: validate + replace atomically.
	if len(req.SpecialPatch) > 0 {
		trimmed := strings.TrimSpace(string(req.SpecialPatch))
		if trimmed == "" || trimmed == "null" {
			input.Special = nil
			input.SpecialTouched = true
		} else {
			var sp specialBookingReq
			if err := json.Unmarshal(req.SpecialPatch, &sp); err != nil {
				httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
					"success": false,
					"message": "JSON inválido en 'special'",
				})
				return
			}
			input.Special = &sp
			input.SpecialTouched = true
		}
	}

	next, err := s.boNormalizeAndValidateBookingInput(bookingEditContext(r.Context(), current, input), a.ActiveRestaurantID, input)
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": false,
			"message": err.Error(),
		})
		return
	}

	// Preserve arroz if the patch didn't touch it and the booking wasn't a group menu (both before and after).
	arrozTouched := input.ArrozTypesTouched || input.ArrozServingsTouched
	currentIsSpecial, _ := current["special_menu"].(bool)
	if !next.SpecialMenu && !arrozTouched && !currentIsSpecial {
		next.ArrozTypeJSON = current["arroz_type"]
		next.ArrozServingsJSON = current["arroz_servings"]
	}

	// Coordination id: booking_extras_v1 - keep the stored extras when the patch
	// does not send the extras field (both modes show the section).
	if !input.ExtrasTouched {
		if names := bookingExtraNames(anyToString(current["extras_json"])); len(names) > 0 {
			next.ExtrasJSON = anyToString(current["extras_json"])
			next.ExtrasNames = names
			// Coordination id: booking_groupmenu_live_commentary_v1 - a
			// group-menu patch that preserves extras must keep them in the
			// stored commentary as well.
			if next.SpecialMenu {
				current := ""
				if next.Commentary.Valid {
					current = next.Commentary.String
				}
				if merged := mergeExtrasIntoCommentary(current, names); strings.TrimSpace(merged) != "" {
					next.Commentary = sql.NullString{String: merged, Valid: true}
				}
			}
		}
	}

	// Coordination id: special_booking_v1 - a patch without `special` keeps the
	// stored is_special_booking/is_prereserva/special_json; they are only
	// dropped when the reservation_date moves to a non-special date.
	if !input.SpecialTouched {
		keep := true
		if next.ReservationDate != current["reservation_date"] {
			settings, _, err := s.loadSpecialDateSettings(r.Context(), a.ActiveRestaurantID, next.ReservationDate)
			keep = err != nil || settings != nil
		}
		if keep {
			next.IsSpecialBooking, _ = current["is_special_booking"].(bool)
			next.IsPrereserva, _ = current["is_prereserva"].(bool)
			next.SpecialJSON = current["special_json"]
		}
	}

	if err := s.boUpdateBooking(r.Context(), a.ActiveRestaurantID, id, next); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando booking")
		return
	}

	// Reconcile the occupancy ledger when date / party_size / floor changed.
	if err := s.reconcileBookingOccupancyAfterPatch(r.Context(), a.ActiveRestaurantID, id, current, next); err != nil {
		log.Printf("occupancy reconcile failed (booking %d restaurant %d): %v", id, a.ActiveRestaurantID, err)
	}

	// Record tracked field modifications for Modificadas tab.
	s.recordBookingModificationsAfterPatch(r.Context(), a.ActiveRestaurantID, id, current, next, a)

	s.broadcastBookingChanged(a.ActiveRestaurantID, int64(id), "booking_updated")
	s.boSetBookingIsEvent(r.Context(), a.ActiveRestaurantID, int64(id), req.IsEvent)
	// Coordination id: booking_documents_v1 - the toggle and any draft uploaded
	// after the booking already existed.
	s.boSetBookingSendDocumentsToClient(r.Context(), a.ActiveRestaurantID, int64(id), req.SendDocumentsToClient)
	if claimed := s.bindDraftDocumentsToBooking(r.Context(), a.ActiveRestaurantID, a.User.ID, int64(id), req.DocumentIDs); len(req.DocumentIDs) > 0 && claimed < len(req.DocumentIDs) {
		log.Printf("[booking_documents_v1] restaurant=%d booking=%d partial_bind=%d/%d", a.ActiveRestaurantID, id, claimed, len(req.DocumentIDs))
	}
	out, err := s.boFetchBookingByID(r.Context(), a.ActiveRestaurantID, id)
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"booking": out,
	})
}

func (s *Server) handleBOArrozTypes(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	rows, err := s.db.QueryContext(r.Context(), nativeSQL(`
		SELECT CONCAT(TRIM(d.title_snapshot),
			    IF(d.supplement_price > 0, CONCAT(' (+', FORMAT(d.supplement_price, 0), '€)'), ''))
		FROM group_menu_section_dishes_v2 d
		JOIN group_menu_sections_v2 s ON s.id = d.section_id
		WHERE d.restaurant_id = ? AND d.active = 1
		  AND s.section_kind = 'arroces'
		  AND d.menu_id = 42
		ORDER BY d.title_snapshot ASC
	`, `
		SELECT TRIM(d.title_snapshot) ||
			    CASE WHEN d.supplement_price > 0 THEN ' (+' || to_char(ROUND(d.supplement_price, 0), 'FM999,999,990') || '€)' ELSE '' END
		FROM group_menu_section_dishes_v2 d
		JOIN group_menu_sections_v2 s ON s.id = d.section_id
		WHERE d.restaurant_id = ? AND d.active = 1
		  AND s.section_kind = 'arroces'
		  AND d.menu_id = 42
		ORDER BY d.title_snapshot ASC
	`), a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando FINDE")
		return
	}
	defer rows.Close()

	var out []string
	for rows.Next() {
		var desc sql.NullString
		if err := rows.Scan(&desc); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo FINDE")
			return
		}
		if !desc.Valid {
			continue
		}
		s := strings.TrimSpace(desc.String)
		if s == "" {
			continue
		}
		out = append(out, s)
	}

	// Return a bare JSON array (legacy compatible).
	httpx.WriteJSON(w, http.StatusOK, out)
}

// --- Data helpers ---

type boNormalizedBooking struct {
	ReservationDate         string
	ReservationTime         string
	PartySize               int
	Children                int
	CustomerName            string
	ContactPhone            string
	ContactPhoneCountryCode string
	ContactEmail            string
	TableNumber             sql.NullString
	PreferredFloorNumber    sql.NullInt64
	Commentary              sql.NullString
	BabyStrollers           int
	HighChairs              int

	ArrozTypeJSON     any
	ArrozServingsJSON any

	SpecialMenu bool
	// Coordination id: booking_menu_de_grupo_assigned_v1 (menu de grupo -> booking flag -> bot)
	MenuDeGrupoAssigned bool
	MenuDeGrupoID       any
	PrincipalesJSON     any

	// Coordination id: booking_extras_v1 (booking add-ons, both modes).
	ExtrasJSON  any
	ExtrasNames []string

	// Coordination id: special_booking_v1 (special booking snapshot).
	IsSpecialBooking bool
	IsPrereserva     bool
	SpecialJSON      any

	// Coordination id: mobility_issues_v1 ("problemas de movilidad" answer).
	HasMobilityIssues bool
	MobilityPeople    int
}

type boNormalizeInput struct {
	ReservationDate         string
	ReservationTime         string
	PartySize               int
	CustomerName            string
	ContactPhone            string
	ContactPhoneCountryCode string

	ContactEmail         *string
	TableNumber          *string
	PreferredFloorNumber *int
	Commentary           *string
	Children             *int
	BabyStrollers        *int
	HighChairs           *int

	ArrozTypes           []string
	ArrozServings        []int
	ArrozTypesTouched    bool
	ArrozServingsTouched bool

	SpecialMenu    bool
	MenuDeGrupoID  *int
	PrincipalesRaw json.RawMessage

	// Coordination id: booking_extras_v1
	Extras        []int64
	ExtrasTouched bool

	// Coordination id: special_booking_v1. When SpecialTouched is true the
	// Special pointer carries the payload to validate (nil = explicit clear).
	Special        *specialBookingReq
	SpecialTouched bool

	// Coordination id: mobility_issues_v1 ("problemas de movilidad" answer).
	HasMobilityIssues *bool
	MobilityPeople    *int
}

// normalizeMobilityValues mirrors parseMobilityFromForm (booking_insert.go) for
// JSON payloads: mobility_people only counts with has_mobility_issues and is
// clamped to 1..partySize (0 when absent or non-positive); when
// has_mobility_issues is false it stores 0.
//
// Coordination id: mobility_issues_v1
func normalizeMobilityValues(has *bool, people *int, partySize int) (bool, int) {
	if has == nil || !*has {
		return false, 0
	}
	if people == nil || *people <= 0 {
		return true, 0
	}
	n := *people
	if n > partySize {
		n = partySize
	}
	return true, n
}

func (s *Server) boNormalizeAndValidateBookingInput(ctx context.Context, restaurantID int, in boNormalizeInput) (boNormalizedBooking, error) {
	out := boNormalizedBooking{}

	date := strings.TrimSpace(in.ReservationDate)
	if date == "" || !isValidISODate(date) {
		return out, errors.New("Fecha inválida (YYYY-MM-DD)")
	}

	partySize := in.PartySize
	if partySize <= 0 {
		return out, errors.New("Número de personas inválido")
	}

	resTime, err := ensureHHMMSS(in.ReservationTime)
	if err != nil || resTime == "" {
		return out, errors.New("Hora inválida")
	}

	name := strings.TrimSpace(in.CustomerName)
	if name == "" {
		return out, errors.New("Nombre inválido")
	}

	cc, nationalPhone, _, ok := normalizePhoneParts(in.ContactPhoneCountryCode, in.ContactPhone)
	if !ok {
		return out, errors.New("Teléfono inválido")
	}

	email := ""
	if in.ContactEmail != nil {
		email = strings.TrimSpace(*in.ContactEmail)
	}
	if email == "" {
		email = s.restaurantFallbackEmail(ctx, restaurantID)
	}

	out.ReservationDate = date
	out.ReservationTime = resTime
	out.PartySize = partySize
	out.CustomerName = name
	out.ContactPhone = nationalPhone
	out.ContactPhoneCountryCode = cc
	out.ContactEmail = email
	out.Children = 0
	if in.Children != nil && *in.Children >= 0 {
		out.Children = *in.Children
		if out.Children > partySize {
			out.Children = partySize
		}
	}

	if in.TableNumber != nil {
		v := strings.TrimSpace(*in.TableNumber)
		if v != "" {
			out.TableNumber = sql.NullString{String: v, Valid: true}
		}
	}
	if in.PreferredFloorNumber != nil {
		floors, err := s.loadDateFloors(ctx, restaurantID, date)
		if err != nil {
			return out, errors.New("No se pudo validar el salón seleccionado")
		}
		okFloor := false
		for _, floor := range floors {
			if !floor.Active {
				continue
			}
			if floor.FloorNumber == *in.PreferredFloorNumber {
				okFloor = true
				break
			}
		}
		if !okFloor {
			return out, errors.New("Salón inválido para la fecha seleccionada")
		}
		out.PreferredFloorNumber = sql.NullInt64{Int64: int64(*in.PreferredFloorNumber), Valid: true}
	}

	if in.Commentary != nil {
		v := strings.TrimSpace(*in.Commentary)
		if v != "" {
			out.Commentary = sql.NullString{String: v, Valid: true}
		}
	}

	if in.BabyStrollers != nil && *in.BabyStrollers >= 0 {
		out.BabyStrollers = *in.BabyStrollers
	}
	if in.HighChairs != nil && *in.HighChairs >= 0 {
		out.HighChairs = *in.HighChairs
	}

	// Coordination id: mobility_issues_v1 - JSON twin of parseMobilityFromForm.
	out.HasMobilityIssues, out.MobilityPeople = normalizeMobilityValues(in.HasMobilityIssues, in.MobilityPeople, partySize)

	out.SpecialMenu = in.SpecialMenu

	if in.SpecialMenu {
		menuID := 0
		if in.MenuDeGrupoID != nil {
			menuID = *in.MenuDeGrupoID
		}
		if menuID <= 0 {
			return out, errors.New("Debe seleccionar un menú de grupo")
		}

		menuTitle, menuPrincipalesRaw, err := s.boFetchActiveGroupMenuTitleAndPrincipales(ctx, restaurantID, menuID)
		if err != nil || strings.TrimSpace(menuTitle) == "" {
			return out, errors.New("Menú de grupo no válido o inactivo")
		}

		bt, _ := json.Marshal([]string{menuTitle})
		bs, _ := json.Marshal([]int{partySize})
		out.ArrozTypeJSON = string(bt)
		out.ArrozServingsJSON = string(bs)

		out.MenuDeGrupoID = menuID
		out.MenuDeGrupoAssigned = true

		rowsRaw := strings.TrimSpace(string(in.PrincipalesRaw))
		if rowsRaw == "" {
			rowsRaw = "[]"
		}
		summary, storedJSON, err := buildPrincipalesSummaryAndJSON(menuPrincipalesRaw, rowsRaw, partySize)
		if err != nil {
			return out, err
		}
		// Coordination id: booking_extras_v1 - extras also apply with a group
		// menu (the editor shows the section in both modes).
		var extrasNames []string
		if in.ExtrasTouched {
			extras, err := s.resolveBookingExtras(restaurantID, in.Extras)
			if err != nil {
				return out, errors.New("No se pudieron validar los extras")
			}
			out.ExtrasJSON = bookingExtrasSnapshotJSON(extras)
			extrasNames = make([]string, 0, len(extras))
			for _, extra := range extras {
				extrasNames = append(extrasNames, extra.Name)
			}
			out.ExtrasNames = extrasNames
		}
		// Coordination id: booking_groupmenu_live_commentary_v1 - the stored
		// commentary mirrors the live preview: auto summary + extras + note.
		var userNote string
		if in.Commentary != nil {
			userNote = strings.TrimSpace(*in.Commentary)
		}
		if commentary := buildGroupMenuCommentary(summary, extrasNames, userNote); strings.TrimSpace(commentary) != "" {
			out.Commentary = sql.NullString{String: commentary, Valid: true}
		} else {
			out.Commentary = sql.NullString{}
		}
		if strings.TrimSpace(storedJSON) != "" {
			out.PrincipalesJSON = storedJSON
		} else {
			out.PrincipalesJSON = nil
		}

		return out, nil
	}

	// Extras apply with and without a group menu. A group-menu booking no
	// longer drops them (the editor shows the section in both modes).
	if in.ExtrasTouched {
		extras, err := s.resolveBookingExtras(restaurantID, in.Extras)
		if err != nil {
			return out, errors.New("No se pudieron validar los extras")
		}
		out.ExtrasJSON = bookingExtrasSnapshotJSON(extras)
		out.ExtrasNames = make([]string, 0, len(extras))
		for _, extra := range extras {
			out.ExtrasNames = append(out.ExtrasNames, extra.Name)
		}
	}

	// Non group-menu: arroz (only if explicitly provided by the caller).
	if in.ArrozTypesTouched || in.ArrozServingsTouched {
		types := in.ArrozTypes
		servs := in.ArrozServings
		arrozTypeJSON, arrozServJSON, err := parseArrozFromArrays(types, servs, partySize)
		if err != nil {
			return out, err
		}
		out.ArrozTypeJSON = arrozTypeJSON
		out.ArrozServingsJSON = arrozServJSON
	}

	// Coordination id: special_booking_v1 - when the patch sends `special`,
	// we re-validate against the date's settings and snapshot atomically.
	// When the caller clears it (`SpecialTouched && Special == nil`) we drop
	// the special fields. Absent in PATCH means leave stored values intact;
	// that branch is handled by the caller (it doesn't call this validator
	// for the stored snapshot).
	if in.SpecialTouched {
		if in.Special == nil {
			out.IsSpecialBooking = false
			out.IsPrereserva = false
			out.SpecialJSON = nil
		} else {
			snap, prereserva, err := s.resolveSpecialBookingInput(ctx, restaurantID, date, partySize, in.Special, false)
			if err != nil {
				return out, err
			}
			snapBytes, err := json.Marshal(snap)
			if err != nil {
				return out, errors.New("No se pudo serializar el menú especial")
			}
			out.IsSpecialBooking = true
			if prereserva != nil {
				out.IsPrereserva = *prereserva
			}
			out.SpecialJSON = string(snapBytes)
		}
	}

	return out, nil
}

// Coordination id: booking_groupmenu_live_commentary_v1 - mirrors the editor
// live preview: auto principales summary + extras + free-text note.
func buildGroupMenuCommentary(summary string, extrasNames []string, userNote string) string {
	parts := []string{}
	if s := strings.TrimSpace(summary); s != "" {
		parts = append(parts, s)
	}
	names := []string{}
	for _, name := range extrasNames {
		if s := strings.TrimSpace(name); s != "" {
			names = append(names, s)
		}
	}
	if len(names) > 0 {
		parts = append(parts, "Extras: "+strings.Join(names, ", "))
	}
	if s := strings.TrimSpace(userNote); s != "" {
		parts = append(parts, s)
	}
	return strings.Join(parts, " · ")
}

// mergeExtrasIntoCommentary appends the "Extras: ..." suffix once, used when a
// group-menu patch preserves stored extras without resending them.
func mergeExtrasIntoCommentary(commentary string, extrasNames []string) string {
	if strings.Contains(commentary, "Extras:") {
		return commentary
	}
	names := []string{}
	for _, name := range extrasNames {
		if s := strings.TrimSpace(name); s != "" {
			names = append(names, s)
		}
	}
	if len(names) == 0 {
		return commentary
	}
	suffix := "Extras: " + strings.Join(names, ", ")
	if strings.TrimSpace(commentary) == "" {
		return suffix
	}
	return strings.TrimSpace(commentary) + " · " + suffix
}

func parseArrozFromArrays(types []string, servs []int, partySize int) (arrozTypeJSON any, arrozServingsJSON any, err error) {
	if len(types) == 0 && len(servs) == 0 {
		return nil, nil, nil
	}
	if len(types) != len(servs) {
		return nil, nil, errors.New("Selección de arroz inválida")
	}
	if len(types) == 0 {
		return nil, nil, nil
	}

	seen := map[string]bool{}
	cleanTypes := make([]string, 0, len(types))
	cleanServs := make([]int, 0, len(types))
	sum := 0
	for i := 0; i < len(types); i++ {
		t := strings.TrimSpace(types[i])
		sv := 0
		if i < len(servs) {
			sv = servs[i]
		}
		if t == "" || sv <= 0 {
			continue
		}
		if seen[t] {
			continue
		}
		seen[t] = true
		sum += sv
		cleanTypes = append(cleanTypes, t)
		cleanServs = append(cleanServs, sv)
	}

	if sum > partySize {
		return nil, nil, errors.New("Las raciones de arroz superan el número de comensales")
	}
	if len(cleanTypes) == 0 {
		return nil, nil, nil
	}
	bt, _ := json.Marshal(cleanTypes)
	bs, _ := json.Marshal(cleanServs)
	return string(bt), string(bs), nil
}

func (s *Server) boFetchActiveGroupMenuTitleAndPrincipales(ctx context.Context, restaurantID int, menuID int) (title string, principalesRaw string, err error) {
	var t string
	var principales sql.NullString
	err = s.db.QueryRowContext(ctx, portableSQL(`
		SELECT menu_title, principales
		FROM menus
		WHERE restaurant_id = ? AND id = ? AND active = 1
		LIMIT 1
	`), restaurantID, menuID).Scan(&t, &principales)
	if err != nil {
		return "", "", err
	}
	if err := s.requireBookableSpecialMenu(ctx, restaurantID, int64(menuID)); err != nil {
		return "", "", err
	}
	return t, principales.String, nil
}

// boBookingDuplicateWindow bounds the idempotent-create guard
// (bo_booking_idempotent_create_v1): re-submitting the IDENTICAL booking
// (double click, retry after a slow response) inside this window returns
// the booking that already exists instead of inserting a second row and
// notifying the customer twice. A booking that differs in any stored field
// is a different booking and is always created.
const boBookingDuplicateWindow = 2 * time.Minute

// boBookingColumn is one stored bookings column of a backoffice create:
// the MySQL/SQLite name, the PostgreSQL name/type and the bound value.
type boBookingColumn struct {
	name   string
	pgName string
	pgType string
	value  any
}

func boBookingColumns(restaurantID int, b boNormalizedBooking) []boBookingColumn {
	return []boBookingColumn{
		{"restaurant_id", "restaurant_id", "integer", restaurantID},
		{"reservation_date", "reservation_date", "date", b.ReservationDate},
		{"party_size", "party_size", "integer", b.PartySize},
		{"children", "children", "integer", b.Children},
		{"reservation_time", "reservation_time", "time", b.ReservationTime},
		{"customer_name", "customer_name", "text", b.CustomerName},
		{"contact_phone", "contact_phone", "text", b.ContactPhone},
		{"contact_phone_country_code", "contact_phone_country_code", "text", b.ContactPhoneCountryCode},
		{"commentary", "commentary", "text", nullableStringOrNil(b.Commentary)},
		{"arroz_type", "arroz_type", "text", b.ArrozTypeJSON},
		{"arroz_servings", "arroz_servings", "text", b.ArrozServingsJSON},
		{"babyStrollers", `"babyStrollers"`, "integer", b.BabyStrollers},
		{"highChairs", `"highChairs"`, "integer", b.HighChairs},
		{"contact_email", "contact_email", "text", b.ContactEmail},
		{"special_menu", "special_menu", "smallint", boolToTinyint(b.SpecialMenu)},
		{"menu_de_grupo_id", "menu_de_grupo_id", "integer", b.MenuDeGrupoID},
		{"menu_de_grupo_assigned", "menu_de_grupo_assigned", "smallint", boolToTinyint(b.MenuDeGrupoAssigned)},
		{"principales_json", "principales_json", "text", b.PrincipalesJSON},
		{"extras_json", "extras_json", "text", b.ExtrasJSON},
		{"table_number", "table_number", "text", nullableStringOrNil(b.TableNumber)},
		{"preferred_floor_number", "preferred_floor_number", "integer", nullableInt64OrNil(b.PreferredFloorNumber)},
		{"is_special_booking", "is_special_booking", "smallint", boolToTinyint(b.IsSpecialBooking)},
		{"is_prereserva", "is_prereserva", "smallint", boolToTinyint(b.IsPrereserva)},
		{"special_json", "special_json", "text", nullableStringOrNilFromAny(b.SpecialJSON)},
		// Coordination id: mobility_issues_v1
		{"has_mobility_issues", "has_mobility_issues", "smallint", boolToTinyint(b.HasMobilityIssues)},
		{"mobility_people", "mobility_people", "integer", b.MobilityPeople},
	}
}

// boFindRecentIdenticalBooking returns the id of an identical booking
// created inside the dedup window, or 0. It runs inside the create
// transaction after lockBookingDays, so two concurrent identical submits
// for the same restaurant/day are serialised and the second one sees the
// first one's row.
// boRecentIdenticalBookingQuery builds the null-safe identical-booking
// lookup for the active dialect.
func boRecentIdenticalBookingQuery(cols []boBookingColumn) (string, []any) {
	seconds := int(boBookingDuplicateWindow / time.Second)
	var mysqlConds, pgConds []string
	args := make([]any, 0, len(cols))
	for _, c := range cols {
		mysqlConds = append(mysqlConds, c.name+" <=> ?")
		pgConds = append(pgConds, c.pgName+" IS NOT DISTINCT FROM CAST(? AS "+c.pgType+")")
		args = append(args, c.value)
	}
	return nativeSQL(
		"SELECT id FROM bookings WHERE "+strings.Join(mysqlConds, " AND ")+
			fmt.Sprintf(" AND added_date >= NOW() - INTERVAL %d SECOND ORDER BY id DESC LIMIT 1", seconds),
		"SELECT id FROM bookings WHERE "+strings.Join(pgConds, " AND ")+
			fmt.Sprintf(" AND added_date >= now() - make_interval(secs => %d) ORDER BY id DESC LIMIT 1", seconds),
	), args
}

func boFindRecentIdenticalBooking(ctx context.Context, tx *sql.Tx, cols []boBookingColumn) (int, error) {
	query, args := boRecentIdenticalBookingQuery(cols)
	var id int
	err := tx.QueryRowContext(ctx, query, args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return id, err
}

// boInsertBooking inserts a backoffice booking, or returns the identical
// booking created moments ago (duplicate=true) without inserting or
// touching occupancy again (bo_booking_idempotent_create_v1).
func (s *Server) boInsertBooking(ctx context.Context, restaurantID int, b boNormalizedBooking) (int, bool, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockBookingDays(ctx, tx, restaurantID, b.ReservationDate); err != nil {
		return 0, false, err
	}
	cols := boBookingColumns(restaurantID, b)
	if existingID, err := boFindRecentIdenticalBooking(ctx, tx, cols); err != nil {
		return 0, false, err
	} else if existingID > 0 {
		if err := tx.Commit(); err != nil {
			return 0, false, err
		}
		return existingID, true, nil
	}
	names := make([]string, len(cols))
	pgNames := make([]string, len(cols))
	placeholders := make([]string, len(cols))
	args := make([]any, len(cols))
	for i, c := range cols {
		names[i], pgNames[i], placeholders[i], args[i] = c.name, c.pgName, "?", c.value
	}
	id64, err := sqldb.InsertID(ctx, sqlDialect, tx, nativeSQL(
		"INSERT INTO bookings ("+strings.Join(names, ", ")+") VALUES ("+strings.Join(placeholders, ", ")+")",
		"INSERT INTO bookings ("+strings.Join(pgNames, ", ")+") VALUES ("+strings.Join(placeholders, ", ")+")",
	), "id", args...)
	if err != nil {
		return 0, false, err
	}
	// Track occupancy for the selected floor on the reservation date.
	if err := s.applyBookingLocationOccupancy(ctx, tx, restaurantID, b.ReservationDate, b.PreferredFloorNumber, nil, b.PartySize, +1); err != nil {
		return 0, false, err
	}
	if err := tx.Commit(); err != nil {
		return 0, false, err
	}
	return int(id64), false, nil
}

func (s *Server) boUpdateBooking(ctx context.Context, restaurantID int, id int, b boNormalizedBooking) error {
	// booking_day_lock_v1: old + new day locked; concurrent move fails closed.
	_, err := s.execBookingUpdateDayLocked(ctx, restaurantID, int64(id), b.ReservationDate, func(ex execQueryer) (sql.Result, error) {
		return ex.ExecContext(ctx, nativeSQL(`
		UPDATE bookings SET
			reservation_date = ?,
			reservation_time = ?,
			party_size = ?,
			children = ?,
			customer_name = ?,
			contact_phone = ?,
			contact_phone_country_code = ?,
			contact_email = ?,
			table_number = ?,
			preferred_floor_number = ?,
			commentary = ?,
			babyStrollers = ?,
			highChairs = ?,
			arroz_type = ?,
			arroz_servings = ?,
			special_menu = ?,
			menu_de_grupo_id = ?,
			menu_de_grupo_assigned = ?,
			principales_json = ?,
			extras_json = ?,
			is_special_booking = ?,
			is_prereserva = ?,
			special_json = ?,
			has_mobility_issues = ?,
			mobility_people = ?
		WHERE restaurant_id = ? AND id = ?
	`, `
		UPDATE bookings SET
			reservation_date = ?,
			reservation_time = ?,
			party_size = ?,
			children = ?,
			customer_name = ?,
			contact_phone = ?,
			contact_phone_country_code = ?,
			contact_email = ?,
			table_number = ?,
			preferred_floor_number = ?,
			commentary = ?,
			"babyStrollers" = ?,
			"highChairs" = ?,
			arroz_type = ?,
			arroz_servings = ?,
			special_menu = ?,
			menu_de_grupo_id = ?,
			menu_de_grupo_assigned = ?,
			principales_json = ?,
			extras_json = ?,
			is_special_booking = ?,
			is_prereserva = ?,
			special_json = ?,
			has_mobility_issues = ?,
			mobility_people = ?
		WHERE restaurant_id = ? AND id = ?
	`),
			b.ReservationDate,
			b.ReservationTime,
			b.PartySize,
			b.Children,
			b.CustomerName,
			b.ContactPhone,
			b.ContactPhoneCountryCode,
			b.ContactEmail,
			nullableStringOrNil(b.TableNumber),
			nullableInt64OrNil(b.PreferredFloorNumber),
			nullableStringOrNil(b.Commentary),
			b.BabyStrollers,
			b.HighChairs,
			b.ArrozTypeJSON,
			b.ArrozServingsJSON,
			boolToTinyint(b.SpecialMenu),
			b.MenuDeGrupoID,
			boolToTinyint(b.MenuDeGrupoAssigned),
			b.PrincipalesJSON,
			b.ExtrasJSON,
			boolToTinyint(b.IsSpecialBooking),
			boolToTinyint(b.IsPrereserva),
			nullableStringOrNilFromAny(b.SpecialJSON),
			// Coordination id: mobility_issues_v1
			boolToTinyint(b.HasMobilityIssues),
			b.MobilityPeople,
			restaurantID,
			id,
		)
	})
	return err
}

func (s *Server) boFetchBookingsForExport(ctx context.Context, restaurantID int, date string) ([]map[string]any, error) {
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT
			id,
			customer_name,
			contact_email,
			DATE_FORMAT(reservation_date, '%Y-%m-%d') AS reservation_date,
			TIME_FORMAT(reservation_time, '%H:%i:%s') AS reservation_time,
			party_size,
			children,
			contact_phone,
			contact_phone_country_code,
			status,
			arroz_type,
			arroz_servings,
			commentary,
			babyStrollers,
			highChairs,
			table_number,
			preferred_floor_number,
			preferred_salon_id,
			DATE_FORMAT(added_date, '%Y-%m-%d %H:%i:%s') AS added_date,
			special_menu,
			menu_de_grupo_id,
			COALESCE(menu_de_grupo_assigned, 0),
			principales_json,
			COALESCE(extras_json, ''),
			COALESCE(is_special_booking, 0),
			COALESCE(is_prereserva, 0),
			COALESCE(special_json, '')
		FROM bookings
		WHERE restaurant_id = ? AND reservation_date = ?
		ORDER BY reservation_time ASC, id ASC
	`, `
		SELECT
			id,
			customer_name,
			contact_email,
			to_char(reservation_date, 'YYYY-MM-DD') AS reservation_date,
			to_char(reservation_time, 'HH24:MI:SS') AS reservation_time,
			party_size,
			children,
			contact_phone,
			contact_phone_country_code,
			status,
			arroz_type,
			arroz_servings,
			commentary,
			"babyStrollers",
			"highChairs",
			table_number,
			preferred_floor_number,
			preferred_salon_id,
			to_char(added_date AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS') AS added_date,
			special_menu,
			menu_de_grupo_id,
			COALESCE(menu_de_grupo_assigned, 0),
			principales_json,
			COALESCE(extras_json, ''),
			COALESCE(is_special_booking, 0),
			COALESCE(is_prereserva, 0),
			COALESCE(special_json, '')
		FROM bookings
		WHERE restaurant_id = ? AND reservation_date = ?
		ORDER BY reservation_time ASC, id ASC
	`), restaurantID, date)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type row struct {
		ID                  int
		CustomerName        string
		ContactEmail        string
		ReservationDate     string
		ReservationTime     string
		PartySize           int
		Children            sql.NullInt64
		ContactPhone        sql.NullString
		ContactPhoneCC      sql.NullString
		Status              sql.NullString
		ArrozType           sql.NullString
		ArrozServings       sql.NullString
		Commentary          sql.NullString
		BabyStrollers       sql.NullInt64
		HighChairs          sql.NullInt64
		TableNumber         sql.NullString
		PreferredFloor      sql.NullInt64
		PreferredSalon      sql.NullInt64
		AddedDate           sql.NullString
		SpecialMenu         sql.NullInt64
		MenuDeGrupoID       sql.NullInt64
		MenuDeGrupoAssigned sql.NullInt64
		PrincipalesJSON     sql.NullString
		ExtrasJSON          sql.NullString
		IsSpecialBooking    sql.NullInt64
		IsPrereserva        sql.NullInt64
		SpecialJSON         sql.NullString
	}

	out := make([]map[string]any, 0)
	for rows.Next() {
		var b row
		if err := rows.Scan(
			&b.ID,
			&b.CustomerName,
			&b.ContactEmail,
			&b.ReservationDate,
			&b.ReservationTime,
			&b.PartySize,
			&b.Children,
			&b.ContactPhone,
			&b.ContactPhoneCC,
			&b.Status,
			&b.ArrozType,
			&b.ArrozServings,
			&b.Commentary,
			&b.BabyStrollers,
			&b.HighChairs,
			&b.TableNumber,
			&b.PreferredFloor,
			&b.PreferredSalon,
			&b.AddedDate,
			&b.SpecialMenu,
			&b.MenuDeGrupoID,
			&b.MenuDeGrupoAssigned,
			&b.PrincipalesJSON,
			&b.ExtrasJSON,
			&b.IsSpecialBooking,
			&b.IsPrereserva,
			&b.SpecialJSON,
		); err != nil {
			return nil, err
		}

		isSpecialMenu := b.SpecialMenu.Valid && b.SpecialMenu.Int64 != 0
		isSpecialBooking := b.IsSpecialBooking.Valid && b.IsSpecialBooking.Int64 != 0
		isPrereserva := b.IsPrereserva.Valid && b.IsPrereserva.Int64 != 0

		out = append(out, map[string]any{
			"id":                         b.ID,
			"customer_name":              b.CustomerName,
			"contact_email":              b.ContactEmail,
			"reservation_date":           b.ReservationDate,
			"reservation_time":           b.ReservationTime,
			"party_size":                 b.PartySize,
			"children":                   nullInt64OrNil(b.Children),
			"contact_phone":              nullStringOrNil(b.ContactPhone),
			"contact_phone_country_code": defaultString(b.ContactPhoneCC, "34"),
			"status":                     defaultString(b.Status, "pending"),
			"arroz_type":                 nullStringOrNil(b.ArrozType),
			"arroz_servings":             nullStringOrNil(b.ArrozServings),
			"commentary":                 nullStringOrNil(b.Commentary),
			"babyStrollers":              nullInt64OrNil(b.BabyStrollers),
			"highChairs":                 nullInt64OrNil(b.HighChairs),
			"table_number":               nullStringOrNil(b.TableNumber),
			"preferred_floor_number":     nullInt64OrNil(b.PreferredFloor),
			"preferred_salon_id":         nullInt64OrNil(b.PreferredSalon),
			"added_date":                 nullStringOrNil(b.AddedDate),
			"special_menu":               isSpecialMenu,
			"menu_de_grupo_id":           nullInt64OrNil(b.MenuDeGrupoID),
			"menu_de_grupo_assigned":     b.MenuDeGrupoAssigned.Valid && b.MenuDeGrupoAssigned.Int64 != 0,
			"principales_json":           nullStringOrNil(b.PrincipalesJSON),
			"extras_json":                nullStringOrNil(b.ExtrasJSON),
			"extras":                     parseBookingExtrasSnapshot(b.ExtrasJSON.String),
			"is_special_booking":         isSpecialBooking,
			"is_prereserva":              isPrereserva,
			"special_json":               nullStringOrNil(b.SpecialJSON),
			"special":                    s.buildSpecialBookingResponse(ctx, restaurantID, isSpecialBooking, isPrereserva, b.SpecialJSON.String),
		})
	}
	return out, nil
}

func (s *Server) boFetchBookingByID(ctx context.Context, restaurantID int, id int) (map[string]any, error) {
	row := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT
			id,
			customer_name,
			contact_email,
			DATE_FORMAT(reservation_date, '%Y-%m-%d') AS reservation_date,
			TIME_FORMAT(reservation_time, '%H:%i:%s') AS reservation_time,
			party_size,
			children,
			contact_phone,
			contact_phone_country_code,
			status,
			arroz_type,
			arroz_servings,
			commentary,
			babyStrollers,
			highChairs,
			table_number,
			preferred_floor_number,
			preferred_salon_id,
			DATE_FORMAT(added_date, '%Y-%m-%d %H:%i:%s') AS added_date,
			special_menu,
			menu_de_grupo_id,
			COALESCE(menu_de_grupo_assigned, 0),
			principales_json,
			COALESCE(extras_json, ''),
			COALESCE(is_special_booking, 0),
			COALESCE(is_prereserva, 0),
			COALESCE(special_json, ''),
			COALESCE(has_mobility_issues, 0),
			COALESCE(mobility_people, 0),
			qr_url,
			receipt_url
		FROM bookings
		WHERE restaurant_id = ? AND id = ?
		LIMIT 1
	`, `
		SELECT
			id,
			customer_name,
			contact_email,
			to_char(reservation_date, 'YYYY-MM-DD') AS reservation_date,
			to_char(reservation_time, 'HH24:MI:SS') AS reservation_time,
			party_size,
			children,
			contact_phone,
			contact_phone_country_code,
			status,
			arroz_type,
			arroz_servings,
			commentary,
			"babyStrollers",
			"highChairs",
			table_number,
			preferred_floor_number,
			preferred_salon_id,
			to_char(added_date AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS') AS added_date,
			special_menu,
			menu_de_grupo_id,
			COALESCE(menu_de_grupo_assigned, 0),
			principales_json,
			COALESCE(extras_json, ''),
			COALESCE(is_special_booking, 0),
			COALESCE(is_prereserva, 0),
			COALESCE(special_json, ''),
			COALESCE(has_mobility_issues, 0),
			COALESCE(mobility_people, 0),
			qr_url,
			receipt_url
		FROM bookings
		WHERE restaurant_id = ? AND id = ?
		LIMIT 1
	`), restaurantID, id)

	var (
		bookingID           int
		customerName        string
		contactEmail        string
		resDate             string
		resTime             string
		partySize           int
		children            sql.NullInt64
		contactPhone        sql.NullString
		contactPhoneCC      sql.NullString
		status              sql.NullString
		arrozType           sql.NullString
		arrozServings       sql.NullString
		commentary          sql.NullString
		babyStrollers       sql.NullInt64
		highChairs          sql.NullInt64
		tableNumber         sql.NullString
		preferredFloor      sql.NullInt64
		preferredSalon      sql.NullInt64
		addedDate           sql.NullString
		specialMenu         sql.NullInt64
		menuDeGrupoID       sql.NullInt64
		menuDeGrupoAssigned sql.NullInt64
		principalesJSON     sql.NullString
		extrasJSON          sql.NullString
		isSpecialBooking    sql.NullInt64
		isPrereserva        sql.NullInt64
		specialJSON         sql.NullString
		hasMobilityIssues   int
		mobilityPeople      int
		qrURL               sql.NullString
		receiptURL          sql.NullString
	)
	if err := row.Scan(
		&bookingID,
		&customerName,
		&contactEmail,
		&resDate,
		&resTime,
		&partySize,
		&children,
		&contactPhone,
		&contactPhoneCC,
		&status,
		&arrozType,
		&arrozServings,
		&commentary,
		&babyStrollers,
		&highChairs,
		&tableNumber,
		&preferredFloor,
		&preferredSalon,
		&addedDate,
		&specialMenu,
		&menuDeGrupoID,
		&menuDeGrupoAssigned,
		&principalesJSON,
		&extrasJSON,
		&isSpecialBooking,
		&isPrereserva,
		&specialJSON,
		&hasMobilityIssues,
		&mobilityPeople,
		&qrURL,
		&receiptURL,
	); err != nil {
		return nil, err
	}

	isSpecialMenu := specialMenu.Valid && specialMenu.Int64 != 0
	isSpecialBookingFlag := isSpecialBooking.Valid && isSpecialBooking.Int64 != 0
	isPrereservaFlag := isPrereserva.Valid && isPrereserva.Int64 != 0

	return map[string]any{
		"id":               bookingID,
		"customer_name":    customerName,
		"contact_email":    contactEmail,
		"reservation_date": resDate,
		"reservation_time": resTime,
		"party_size":       int64(partySize),
		"children":         nullInt64OrNil(children),
		// Coordination id: mobility_issues_v1
		"has_mobility_issues":        hasMobilityIssues != 0,
		"mobility_people":            int64(mobilityPeople),
		"contact_phone":              nullStringOrNil(contactPhone),
		"contact_phone_country_code": defaultString(contactPhoneCC, "34"),
		"status":                     defaultString(status, "pending"),
		"arroz_type":                 nullStringOrNil(arrozType),
		"arroz_servings":             nullStringOrNil(arrozServings),
		"commentary":                 nullStringOrNil(commentary),
		"babyStrollers":              nullInt64OrNil(babyStrollers),
		"highChairs":                 nullInt64OrNil(highChairs),
		"table_number":               nullStringOrNil(tableNumber),
		"preferred_floor_number":     nullInt64OrNil(preferredFloor),
		"preferred_salon_id":         nullInt64OrNil(preferredSalon),
		"added_date":                 nullStringOrNil(addedDate),
		"special_menu":               isSpecialMenu,
		"menu_de_grupo_id":           nullInt64OrNil(menuDeGrupoID),
		"menu_de_grupo_assigned":     menuDeGrupoAssigned.Valid && menuDeGrupoAssigned.Int64 != 0,
		"principales_json":           nullStringOrNil(principalesJSON),
		"extras_json":                nullStringOrNil(extrasJSON),
		"extras":                     parseBookingExtrasSnapshot(extrasJSON.String),
		"is_special_booking":         isSpecialBookingFlag,
		"is_prereserva":              isPrereservaFlag,
		"special_json":               nullStringOrNil(specialJSON),
		"special":                    s.buildSpecialBookingResponse(ctx, restaurantID, isSpecialBookingFlag, isPrereservaFlag, specialJSON.String),
		// Coordination id: special_booking_qr_v1
		"qr_url":      nullStringOrNil(qrURL),
		"receipt_url": nullStringOrNil(receiptURL),
		// Coordination id: booking_is_event_v1
		"is_event": s.boBookingIsEvent(ctx, restaurantID, int64(bookingID)),
		// Coordination id: booking_documents_v1
		"send_documents_to_client": s.boBookingSendDocumentsToClient(ctx, restaurantID, int64(bookingID)),
		"documents":                s.boBookingDocumentsSummary(ctx, restaurantID, int64(bookingID)),
	}, nil
}

func nullableStringOrNil(ns sql.NullString) any {
	if !ns.Valid {
		return nil
	}
	v := strings.TrimSpace(ns.String)
	if v == "" {
		return nil
	}
	return v
}

// nullableStringOrNilFromAny collapses the special-booking snapshot into a
// nullable string suitable for database/sql: nil / "" go in as NULL; a real
// string is stored verbatim. Anything else is rendered via fmt.Sprint.
func nullableStringOrNilFromAny(v any) any {
	if v == nil {
		return nil
	}
	s, ok := v.(string)
	if !ok {
		s = fmt.Sprint(v)
	}
	s = strings.TrimSpace(s)
	if s == "" {
		return nil
	}
	return s
}

func nullableInt64OrNil(n sql.NullInt64) any {
	if !n.Valid {
		return nil
	}
	return n.Int64
}

// boBookingToNotificationData converts a normalized backoffice booking into a map
// suitable for the notification dispatch functions.
func boBookingToNotificationData(b boNormalizedBooking, id int) map[string]any {
	arrozTypeVal := ""
	if b.ArrozTypeJSON != nil {
		arrozTypeVal, _ = b.ArrozTypeJSON.(string)
	}
	arrozServVal := ""
	if b.ArrozServingsJSON != nil {
		arrozServVal, _ = b.ArrozServingsJSON.(string)
	}
	commentaryVal := ""
	if b.Commentary.Valid {
		commentaryVal = b.Commentary.String
	}
	principalesVal := ""
	if b.PrincipalesJSON != nil {
		principalesVal, _ = b.PrincipalesJSON.(string)
	}
	toggleArroz := "false"
	if arrozTypeVal != "" && !b.SpecialMenu {
		toggleArroz = "true"
	}

	return map[string]any{
		"booking_id":                 int64(id),
		"reservation_date":           b.ReservationDate,
		"reservation_time":           b.ReservationTime,
		"party_size":                 b.PartySize,
		"children":                   b.Children,
		"customer_name":              b.CustomerName,
		"contact_phone":              b.ContactPhone,
		"contact_phone_country_code": b.ContactPhoneCountryCode,
		"contact_email":              b.ContactEmail,
		"commentary":                 commentaryVal,
		"arroz_type":                 arrozTypeVal,
		"arroz_servings":             arrozServVal,
		"baby_strollers":             b.BabyStrollers,
		"high_chairs":                b.HighChairs,
		"toggleArroz":                toggleArroz,
		"special_menu":               b.SpecialMenu,
		"menu_de_grupo_id":           b.MenuDeGrupoID,
		"menu_de_grupo_assigned":     b.MenuDeGrupoAssigned,
		"principales_json":           principalesVal,
		"extras":                     b.ExtrasNames,
		"preferred_floor_number":     nullInt64OrNil(b.PreferredFloorNumber),
		"table_number":               nullStringOrNil(b.TableNumber),
	}
}

// insertBookingModification records one tracked booking-field change for the
// "Modificadas" tab. Shared by every actor path so the tab shows a single
// consistent row shape regardless of origin (staff patch, WhatsApp bot,
// customer rice update).
// Coordination id: booking-modification-recorded (backend → reservas tabs).
func (s *Server) insertBookingModification(ctx context.Context, restaurantID, bookingID int, origDate, field, oldVal, newVal, actor string, actorUserID *int64, actorName, customerName, contactPhone string) {
	if oldVal == newVal {
		return
	}
	if _, err := s.db.ExecContext(ctx, nativeSQL(`
			INSERT INTO booking_modifications
				(restaurant_id, booking_id, original_reservation_date, field_modified,
				 old_value, new_value, modified_by, modified_by_user_id, modified_by_name,
				 customer_name, contact_phone, modification_date)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NOW())`, `
			INSERT INTO booking_modifications
				(restaurant_id, booking_id, original_reservation_date, field_modified,
				 old_value, new_value, modified_by, modified_by_user_id, modified_by_name,
				 customer_name, contact_phone, modification_date)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC'))`),
		restaurantID, bookingID, origDate, field, oldVal, newVal,
		actor, actorUserID, actorName, customerName, contactPhone); err != nil {
		log.Printf("checkpoint booking_modification_record_failed restaurant_id=%d booking_id=%d field=%s actor=%s error=%v",
			restaurantID, bookingID, field, actor, err)
		return
	}
	log.Printf("checkpoint booking_modification_recorded restaurant_id=%d booking_id=%d field=%s actor=%s",
		restaurantID, bookingID, field, actor)
}

// recordBookingModificationsAfterPatch compares old vs new tracked fields and
// inserts a row into booking_modifications for each change.
func (s *Server) recordBookingModificationsAfterPatch(ctx context.Context, restaurantID, bookingID int, old map[string]any, next boNormalizedBooking, a boAuth) {
	customerName, _ := old["customer_name"].(string)
	contactPhone, _ := old["contact_phone"].(string)
	origDate, _ := old["reservation_date"].(string)
	actorID := int64(a.User.ID)

	maybe := func(field, oldStr, newStr string) {
		s.insertBookingModification(ctx, restaurantID, bookingID, origDate, field, oldStr, newStr,
			"staff", &actorID, a.User.Name, customerName, contactPhone)
	}

	maybe("date", origDate, next.ReservationDate)
	maybe("time", old["reservation_time"].(string), next.ReservationTime)

	oldPax := fmt.Sprintf("%d", old["party_size"].(int64))
	newPax := fmt.Sprintf("%d", next.PartySize)
	maybe("party_size", oldPax, newPax)

	// NULL counters (guest_count_flags_v1: the date did not ask) read as 0.
	oldStroll, _ := old["babyStrollers"].(int64)
	newStroll := fmt.Sprintf("%d", next.BabyStrollers)
	maybe("strollers", fmt.Sprintf("%d", oldStroll), newStroll)

	oldHC, _ := old["highChairs"].(int64)
	newHC := fmt.Sprintf("%d", next.HighChairs)
	maybe("high_chairs", fmt.Sprintf("%d", oldHC), newHC)

	oldRice := fmt.Sprintf("%v|%v", old["arroz_type"], old["arroz_servings"])
	newRice := fmt.Sprintf("%v|%v", next.ArrozTypeJSON, next.ArrozServingsJSON)
	if oldRice != newRice {
		maybe("rice", oldRice, newRice)
	}
}

// boSetBookingIsEvent stores the event flag when the request carries it (nil
// keeps the stored value) and mirrors it into the fetched booking payload.
// Coordination id: booking_is_event_v1
func (s *Server) boSetBookingIsEvent(ctx context.Context, restaurantID int, bookingID int64, isEvent *bool) {
	if isEvent == nil || bookingID <= 0 {
		return
	}
	if _, err := s.db.ExecContext(ctx, portableSQL(`UPDATE bookings SET is_event = ? WHERE restaurant_id = ? AND id = ?`), boolToTinyint(*isEvent), restaurantID, bookingID); err != nil {
		log.Printf("[booking_is_event_v1] restaurant=%d booking=%d update_error=%v", restaurantID, bookingID, err)
	}
}

// boSetBookingSendDocumentsToClient stores the "Enviar copia al cliente" flag
// when the request carries it (nil keeps the stored value). Same semantics as
// boSetBookingIsEvent.
// Coordination id: booking_documents_v1
func (s *Server) boSetBookingSendDocumentsToClient(ctx context.Context, restaurantID int, bookingID int64, send *bool) {
	if send == nil || bookingID <= 0 {
		return
	}
	if _, err := s.db.ExecContext(ctx, portableSQL(`UPDATE bookings SET send_documents_to_client = ? WHERE restaurant_id = ? AND id = ?`), boolToTinyint(*send), restaurantID, bookingID); err != nil {
		log.Printf("[booking_documents_v1] restaurant=%d booking=%d toggle_update_error=%v", restaurantID, bookingID, err)
	}
}

// boBookingSendDocumentsToClient reads the flag (false on any error / missing
// column), so a deployment without the migration still answers with the
// documented default instead of failing the whole booking payload.
func (s *Server) boBookingSendDocumentsToClient(ctx context.Context, restaurantID int, bookingID int64) bool {
	var v int
	if err := s.db.QueryRowContext(ctx, portableSQL(`SELECT COALESCE(send_documents_to_client,0) FROM bookings WHERE restaurant_id = ? AND id = ?`), restaurantID, bookingID).Scan(&v); err != nil {
		return false
	}
	return v != 0
}

// boBookingDocumentsSummary is the lightweight document list embedded in the
// booking payload (metadata only, no bytes). A storage/DB failure degrades to
// an empty list rather than breaking the booking page.
// Coordination id: booking_documents_v1
func (s *Server) boBookingDocumentsSummary(ctx context.Context, restaurantID int, bookingID int64) []bookingDocument {
	if bookingID <= 0 {
		return []bookingDocument{}
	}
	docs, err := s.listBookingDocuments(ctx, restaurantID, bookingID)
	if err != nil {
		return []bookingDocument{}
	}
	return docs
}

// boBookingIsEvent reads the event flag (false on any error / missing column).
func (s *Server) boBookingIsEvent(ctx context.Context, restaurantID int, bookingID int64) bool {
	var v int
	if err := s.db.QueryRowContext(ctx, portableSQL(`SELECT COALESCE(is_event,0) FROM bookings WHERE restaurant_id = ? AND id = ?`), restaurantID, bookingID).Scan(&v); err != nil {
		return false
	}
	return v != 0
}
