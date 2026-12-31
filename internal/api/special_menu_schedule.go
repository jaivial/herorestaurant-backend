package api

// Coordination id: special_menu_schedule_v1 - active dates of a special menu
// and of its page (Nochevieja, San Valentín...). The route never changes, so
// the same page is reused every year.
//
// Every date has exactly one result. Dates are Europe/Madrid days and both
// ends are inclusive:
//
//	page closed (outside page_from..page_until, or the menu is switched off)
//	    -> page_off: redirect (default) | alternative | gone
//	page visible, menu outside menu_from..menu_until
//	    -> menu_off: full | alternative | redirect | gone. "full" only applies
//	       once the menu is over: a menu that has not started is not sold out,
//	       so it shows the alternative content, or redirects without one
//	page visible, menu inside its dates
//	    -> open: shown and bookable as always
//
// The page dates must cover the menu dates, so a bookable menu always has a
// page. A menu without dates has no schedule and nothing here applies to it.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"preactvillacarmen/internal/httpx"
)

const (
	specialMenuOpen        = "open"
	specialMenuFull        = "full"
	specialMenuAlternative = "alternative"
	specialMenuRedirect    = "redirect"
	specialMenuGone        = "gone"
)

// specialMenuNow is the clock every schedule decision reads.
var specialMenuNow = time.Now

func specialMenuToday() string { return specialMenuNow().In(boMadridTZ).Format("2006-01-02") }

// specialMenuSchedule is the persisted, editor-facing shape. Empty dates are
// open ends.
type specialMenuSchedule struct {
	MenuFrom        string `json:"menu_from"`
	MenuUntil       string `json:"menu_until"`
	PageFrom        string `json:"page_from"`
	PageUntil       string `json:"page_until"`
	MenuOff         string `json:"menu_off"`
	PageOff         string `json:"page_off"`
	AltTitle        string `json:"alt_title"`
	AltTitleEnglish string `json:"alt_title_english"`
	AltText         string `json:"alt_text"`
	AltTextEnglish  string `json:"alt_text_english"`
	AltImageURL     string `json:"alt_image_url"`
}

func (c specialMenuSchedule) hasDates() bool {
	return c.MenuFrom+c.MenuUntil+c.PageFrom+c.PageUntil != ""
}

// normalized trims, fills the defaults and rejects anything that would leave a
// date without a single, renderable result.
func (c specialMenuSchedule) normalized() (specialMenuSchedule, error) {
	for _, field := range []*string{&c.MenuFrom, &c.MenuUntil, &c.PageFrom, &c.PageUntil, &c.MenuOff, &c.PageOff,
		&c.AltTitle, &c.AltTitleEnglish, &c.AltText, &c.AltTextEnglish, &c.AltImageURL} {
		*field = strings.TrimSpace(*field)
	}
	c.MenuOff = firstNonEmpty(c.MenuOff, specialMenuFull)
	c.PageOff = firstNonEmpty(c.PageOff, specialMenuRedirect)
	for _, date := range []string{c.MenuFrom, c.MenuUntil, c.PageFrom, c.PageUntil} {
		if date != "" && !isISODate(date) {
			return c, errors.New("Hay una fecha con formato inválido")
		}
	}
	switch c.MenuOff {
	case specialMenuFull, specialMenuAlternative, specialMenuRedirect, specialMenuGone:
	default:
		return c, errors.New("Opción inválida para cuando el menú no está activo")
	}
	switch c.PageOff {
	case specialMenuAlternative, specialMenuRedirect, specialMenuGone:
	default:
		return c, errors.New("Opción inválida para cuando la página no está activa")
	}
	if c.MenuFrom != "" && c.MenuUntil != "" && c.MenuFrom > c.MenuUntil {
		return c, errors.New("El inicio del menú no puede ser posterior a su fin")
	}
	if c.PageFrom != "" && c.PageUntil != "" && c.PageFrom > c.PageUntil {
		return c, errors.New("El inicio de la página no puede ser posterior a su fin")
	}
	if (c.PageFrom != "" && (c.MenuFrom == "" || c.MenuFrom < c.PageFrom)) ||
		(c.PageUntil != "" && (c.MenuUntil == "" || c.MenuUntil > c.PageUntil)) {
		return c, errors.New("La página tiene que estar activa durante todas las fechas del menú")
	}
	for _, limit := range []struct {
		value string
		max   int
	}{{c.AltTitle, 180}, {c.AltTitleEnglish, 180}, {c.AltText, 4000}, {c.AltTextEnglish, 4000}, {c.AltImageURL, 500}} {
		if len([]rune(limit.value)) > limit.max {
			return c, errors.New("El contenido alternativo supera la longitud máxima permitida")
		}
	}
	if c.AltImageURL != "" && !strings.HasPrefix(c.AltImageURL, "https://") {
		return c, errors.New("La imagen alternativa debe ser una URL https")
	}
	if c.hasDates() && (c.MenuOff == specialMenuAlternative || c.PageOff == specialMenuAlternative) && (c.AltTitle == "" || c.AltText == "") {
		return c, errors.New("El contenido alternativo necesita título y texto")
	}
	return c, nil
}

func specialDayInRange(day, from, until string) bool {
	return (from == "" || day >= from) && (until == "" || day <= until)
}

// stateOn is the single result of a day for a menu that is switched on.
func (c specialMenuSchedule) stateOn(day string) string {
	switch {
	case !specialDayInRange(day, c.PageFrom, c.PageUntil):
		return c.PageOff
	case day < c.MenuFrom && c.MenuOff == specialMenuFull:
		if c.AltTitle != "" && c.AltText != "" {
			return specialMenuAlternative
		}
		return specialMenuRedirect
	case !specialDayInRange(day, c.MenuFrom, c.MenuUntil):
		return c.MenuOff
	}
	return specialMenuOpen
}

// specialMenuPhase is one stretch of days with the same result. From is empty
// for the first one.
type specialMenuPhase struct {
	From  string `json:"from"`
	State string `json:"state"`
}

func (c specialMenuSchedule) timeline() []specialMenuPhase {
	days := []string{}
	for _, from := range []string{c.MenuFrom, c.PageFrom} {
		if from != "" {
			days = append(days, from)
		}
	}
	for _, until := range []string{c.MenuUntil, c.PageUntil} {
		if last, err := time.Parse("2006-01-02", until); err == nil {
			days = append(days, last.AddDate(0, 0, 1).Format("2006-01-02"))
		}
	}
	sort.Strings(days)
	phases := []specialMenuPhase{{State: c.stateOn("0000-00-00")}}
	for _, day := range days {
		if state := c.stateOn(day); state != phases[len(phases)-1].State {
			phases = append(phases, specialMenuPhase{From: day, State: state})
		}
	}
	return phases
}

// specialMenuPage is a scheduled menu resolved for today.
type specialMenuPage struct {
	specialMenuSchedule
	ID         int64
	Title      string
	SEOSlug    string
	ModifiedAt string
	State      string
}

// visible reports whether the page answers 200 today.
func (p specialMenuPage) visible() bool {
	return p.State == specialMenuOpen || p.State == specialMenuFull || p.State == specialMenuAlternative
}

// offered reports whether the menu itself (not the alternative content) is
// shown today.
func (p specialMenuPage) offered() bool {
	return p.State == specialMenuOpen || p.State == specialMenuFull
}

func (p specialMenuPage) path() string {
	return editorialMenuPath(publicMenuItem{publicMenuSEO: publicMenuSEO{SEOSlug: p.SEOSlug}, ID: p.ID, Slug: buildPublicMenuSlug(p.Title, p.ID)})
}

// lastmod is the newest of the last edit and the last change of state.
func (p specialMenuPage) lastmod() string {
	latest, today := "", specialMenuToday()
	if len(p.ModifiedAt) >= 10 {
		latest = p.ModifiedAt[:10]
	}
	for _, phase := range p.timeline() {
		if phase.From <= today && phase.From > latest {
			latest = phase.From
		}
	}
	return latest
}

// loadSpecialMenuPages returns the scheduled special menus by menu id. Before
// the migration there is no column and therefore no scheduled menu.
func (s *Server) loadSpecialMenuPages(ctx context.Context, restaurantID int) (map[int64]specialMenuPage, error) {
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT id, menu_title, COALESCE(seo_slug, ''), modified_at,
		       active, is_draft, COALESCE(menu_public_active, 1), special_schedule
		FROM menus
		WHERE restaurant_id = ? AND COALESCE(menu_type, 1) = 6 AND special_schedule IS NOT NULL
	`, `
		SELECT id, menu_title, COALESCE(seo_slug, ''), modified_at,
		       active, is_draft, COALESCE(menu_public_active, 1), CAST(special_schedule AS text)
		FROM menus
		WHERE restaurant_id = ? AND COALESCE(menu_type, 1) = 6 AND special_schedule IS NOT NULL
	`), restaurantID)
	if err != nil {
		if isSQLSchemaError(err) {
			return nil, nil
		}
		return nil, err
	}
	defer rows.Close()
	today := specialMenuToday()
	out := map[int64]specialMenuPage{}
	for rows.Next() {
		var page specialMenuPage
		var modifiedAt sql.NullString
		var active, draft, public int
		var raw string
		if err := rows.Scan(&page.ID, &page.Title, &page.SEOSlug, &modifiedAt, &active, &draft, &public, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(raw), &page.specialMenuSchedule); err != nil {
			return nil, err
		}
		if !page.hasDates() {
			continue
		}
		page.ModifiedAt = modifiedAt.String
		page.State = page.stateOn(today)
		if active == 0 || draft != 0 || public == 0 {
			page.State = page.PageOff
		}
		out[page.ID] = page
	}
	return out, rows.Err()
}

// publicSpecialMenuPages is loadSpecialMenuPages for the public listings,
// which keep working as before when the schedules cannot be read.
func (s *Server) publicSpecialMenuPages(ctx context.Context, restaurantID int) map[int64]specialMenuPage {
	pages, err := s.loadSpecialMenuPages(ctx, restaurantID)
	if err != nil {
		log.Printf("[special_menu_schedule_v1] load restaurant=%d err=%v", restaurantID, err)
	}
	return pages
}

// specialMenuPayload is the public payload of a visible page: the menu itself,
// or the alternative content in the same shape, so the head, the breadcrumbs
// and the template need no second contract.
func (s *Server) specialMenuPayload(ctx context.Context, restaurantID int, page specialMenuPage) (publicMenuItemSpecial, error) {
	if page.State != specialMenuAlternative {
		menu, err := s.loadPublicSpecialMenu(ctx, restaurantID, page.ID)
		menu.Slug, menu.PageState = buildPublicMenuSlug(page.Title, page.ID), page.State
		if page.State == specialMenuFull {
			// The linked special date may already be next year's, while the
			// texts and prices are still those of the menu that is over.
			menu.Completo, menu.SpecialCta, menu.SpecialDate = true, nil, nil
		}
		return menu, err
	}
	title := firstNonEmpty(page.AltTitleEnglish, page.AltTitle)
	return publicMenuItemSpecial{
		publicMenuSEO: publicMenuSEO{
			SEOSlug:               page.SEOSlug,
			SEOTitle:              page.AltTitle + " | Alquería Villa Carmen",
			SEOTitleEnglish:       title + " | Alqueria Villa Carmen",
			SEODescription:        specialMenuSummary(page.AltText),
			SEODescriptionEnglish: specialMenuSummary(firstNonEmpty(page.AltTextEnglish, page.AltText)),
			SEOH1:                 page.AltTitle,
			SEOH1English:          title,
		},
		ID:                     page.ID,
		Slug:                   buildPublicMenuSlug(page.Title, page.ID),
		MenuTitle:              page.AltTitle,
		MenuSubtitle:           []string{},
		Comments:               []string{},
		SpecialMenuImageURL:    page.AltImageURL,
		SpecialMenuSections:    []publicMenuSpecialSection{},
		WebPlacement:           "inside_menus",
		MenuPublicActive:       true,
		ModifiedAt:             page.ModifiedAt,
		PageState:              page.State,
		AlternativeText:        page.AltText,
		AlternativeTextEnglish: page.AltTextEnglish,
	}, nil
}

// specialMenuSummary turns the alternative text into a meta description.
func specialMenuSummary(text string) string {
	runes := []rune(strings.Join(strings.Fields(text), " "))
	if len(runes) > 158 {
		return strings.TrimSpace(string(runes[:157])) + "…"
	}
	return string(runes)
}

// --- bookings ----------------------------------------------------------------

const specialMenuClosedMessage = "Este menú especial está completo o fuera de sus fechas y no admite reservas"

type specialMenuScheduleCtxKey struct{}

// withoutSpecialMenuSchedule marks a write on a booking that already had its
// menu: editing it, or completing a checkout already paid, is not a new sale.
func withoutSpecialMenuSchedule(ctx context.Context) context.Context {
	return context.WithValue(ctx, specialMenuScheduleCtxKey{}, true)
}

// bookingEditContext lets the staff keep editing a booking that already has the
// special menu after its dates; adding the menu to another booking is refused.
func bookingEditContext(ctx context.Context, current map[string]any, in boNormalizeInput) context.Context {
	stored, _ := current["menu_de_grupo_id"].(int64)
	sameGroupMenu := in.SpecialMenu && in.MenuDeGrupoID != nil && int64(*in.MenuDeGrupoID) == stored
	hadSpecial := in.Special != nil && strings.TrimSpace(anyToString(current["special_json"])) != ""
	if sameGroupMenu || hadSpecial {
		return withoutSpecialMenuSchedule(ctx)
	}
	return ctx
}

// closedSpecialMenus lists the special menus that cannot be booked today:
// outside their dates, or marked COMPLETO by hand (special_menu_completo_v1).
func (s *Server) closedSpecialMenus(ctx context.Context, restaurantID int) (map[int64]bool, error) {
	if ctx.Value(specialMenuScheduleCtxKey{}) != nil {
		return nil, nil
	}
	pages, err := s.loadSpecialMenuPages(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	closed := map[int64]bool{}
	for id, page := range pages {
		if page.State != specialMenuOpen {
			closed[id] = true
		}
	}
	rows, err := s.db.QueryContext(ctx, portableSQL(`
		SELECT id FROM menus
		WHERE restaurant_id = ? AND COALESCE(menu_type, 1) = 6 AND completo <> 0
	`), restaurantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		closed[id] = true
	}
	return closed, rows.Err()
}

// requireBookableSpecialMenu refuses a menu that is COMPLETO or outside its dates.
func (s *Server) requireBookableSpecialMenu(ctx context.Context, restaurantID int, menuID int64) error {
	closed, err := s.closedSpecialMenus(ctx, restaurantID)
	if err != nil {
		return err
	}
	if closed[menuID] {
		log.Printf("[special_menu_schedule_v1] booking_refused restaurant=%d menu=%d", restaurantID, menuID)
		return errors.New(specialMenuClosedMessage)
	}
	return nil
}

// specialDateMenusClosed reports a special day whose menus are all closed
// (closedSpecialMenus): it cannot be booked as an ordinary day either.
func specialDateMenusClosed(menus []specialDateMenuRecord) bool {
	for _, menu := range menus {
		if !menu.Closed {
			return false
		}
	}
	return len(menus) > 0
}

// closedSpecialDates is specialDateMenusClosed for the public calendar, by date.
func (s *Server) closedSpecialDates(ctx context.Context, restaurantID int) map[string]bool {
	out := map[string]bool{}
	closedMenus, err := s.closedSpecialMenus(ctx, restaurantID)
	if err != nil {
		log.Printf("[special_menu_schedule_v1] calendar restaurant=%d err=%v", restaurantID, err)
	}
	if len(closedMenus) == 0 {
		return out
	}
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT DATE_FORMAT(sd.date, '%Y-%m-%d'), COALESCE(sdm.menu_id, 0)
		FROM special_date_menus sdm
		JOIN special_dates sd ON sd.id = sdm.special_date_id AND sd.restaurant_id = sdm.restaurant_id
		WHERE sdm.restaurant_id = ?
	`, `
		SELECT to_char(sd.date, 'YYYY-MM-DD'), COALESCE(sdm.menu_id, 0)
		FROM special_date_menus sdm
		JOIN special_dates sd ON sd.id = sdm.special_date_id AND sd.restaurant_id = sdm.restaurant_id
		WHERE sdm.restaurant_id = ?
	`), restaurantID)
	if err != nil {
		log.Printf("[special_menu_schedule_v1] calendar restaurant=%d err=%v", restaurantID, err)
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var date string
		var menuID int64
		if rows.Scan(&date, &menuID) != nil {
			continue
		}
		previous, seen := out[date]
		out[date] = closedMenus[menuID] && (previous || !seen)
	}
	return out
}

// --- backoffice --------------------------------------------------------------

// specialMenuSchedulePayload is the config plus what the editor shows.
func specialMenuSchedulePayload(c specialMenuSchedule) map[string]any {
	timeline := []specialMenuPhase{}
	if c.hasDates() {
		timeline = c.timeline()
	}
	return map[string]any{"config": c, "today": specialMenuToday(), "timeline": timeline}
}

func (s *Server) loadSpecialMenuSchedulePayload(ctx context.Context, restaurantID int, menuID int64) any {
	var raw sql.NullString
	err := s.db.QueryRowContext(ctx, nativeSQL(`SELECT special_schedule FROM menus WHERE id = ? AND restaurant_id = ?`,
		`SELECT CAST(special_schedule AS text) FROM menus WHERE id = ? AND restaurant_id = ?`), menuID, restaurantID).Scan(&raw)
	if err != nil {
		log.Printf("[special_menu_schedule_v1] load menu=%d err=%v", menuID, err)
		return nil
	}
	config := specialMenuSchedule{MenuOff: specialMenuFull, PageOff: specialMenuRedirect}
	if raw.String != "" {
		if err := json.Unmarshal([]byte(raw.String), &config); err != nil {
			log.Printf("[special_menu_schedule_v1] decode menu=%d err=%v", menuID, err)
			return nil
		}
	}
	return specialMenuSchedulePayload(config)
}

func (s *Server) handleBOGroupMenusV2PutSpecialSchedule(w http.ResponseWriter, r *http.Request) {
	echoCorrelationID(w, r)
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	fail := func(message string) {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": message})
	}
	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		fail("Invalid menu id")
		return
	}
	var input specialMenuSchedule
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		fail("Invalid JSON")
		return
	}
	config, err := input.normalized()
	if err != nil {
		fail(err.Error())
		return
	}
	var menuType int
	err = s.db.QueryRowContext(r.Context(), portableSQL(`SELECT COALESCE(menu_type, 1) FROM menus WHERE id = ? AND restaurant_id = ?`), menuID, a.ActiveRestaurantID).Scan(&menuType)
	if err != nil || !IsSpecialMenuType(menuType) {
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			httpx.WriteError(w, http.StatusInternalServerError, "Error checking menu")
			return
		}
		fail("Las fechas solo se aplican a los menús especiales")
		return
	}
	encoded, _ := json.Marshal(config)
	if _, err := s.db.ExecContext(r.Context(), nativeSQL(`UPDATE menus SET special_schedule = ? WHERE id = ? AND restaurant_id = ?`,
		`UPDATE menus SET special_schedule = CAST(? AS jsonb) WHERE id = ? AND restaurant_id = ?`), string(encoded), menuID, a.ActiveRestaurantID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando las fechas del menú")
		return
	}
	s.specialPages.invalidate()
	logCheckpoint(r, "special_menu_schedule_saved", "menu_id", strconv.FormatInt(menuID, 10), "state_today", config.stateOn(specialMenuToday()))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "special_schedule": specialMenuSchedulePayload(config)})
}
