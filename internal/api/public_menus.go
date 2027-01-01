package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/httpx"
)

var publicMenuSlugPattern = regexp.MustCompile(`[^a-z0-9]+`)

var publicMenuSlugReplacer = strings.NewReplacer(
	"á", "a",
	"à", "a",
	"ä", "a",
	"â", "a",
	"é", "e",
	"è", "e",
	"ë", "e",
	"ê", "e",
	"í", "i",
	"ì", "i",
	"ï", "i",
	"î", "i",
	"ó", "o",
	"ò", "o",
	"ö", "o",
	"ô", "o",
	"ú", "u",
	"ù", "u",
	"ü", "u",
	"û", "u",
	"ñ", "n",
	"ç", "c",
)

type publicMenuDish struct {
	ID                 int64    `json:"id"`
	Title              string   `json:"title"`
	Description        string   `json:"description"`
	DescriptionEnabled bool     `json:"description_enabled"`
	FotoURL            string   `json:"foto_url"`
	Allergens          []string `json:"allergens"`
	SupplementEnabled  bool     `json:"supplement_enabled"`
	SupplementPrice    *float64 `json:"supplement_price"`
	Price              *float64 `json:"price"`
	Position           int      `json:"position"`
	TitleEnglish       string   `json:"title_english,omitempty"`
	DescriptionEnglish string   `json:"description_english,omitempty"`
}

// publicMenuDescription returns the dish description only when the per-dish
// description_enabled flag is on; disabled dishes carry an empty description so
// no consumer can leak text the backoffice asked to hide.
func publicMenuDescription(description string, enabled bool) string {
	if !enabled {
		return ""
	}
	return strings.TrimSpace(description)
}

type publicMenuSection struct {
	ID           int64    `json:"id"`
	Title        string   `json:"title"`
	DisplayTitle string   `json:"display_title"`
	Subtitle     string   `json:"subtitle"`
	TabLabel     string   `json:"tab_label"`
	Kind         string   `json:"kind"`
	Position     int      `json:"position"`
	Annotations  []string `json:"annotations"`
	// Coordination id: menu_section_cta_v1 - only enabled buttons are exposed.
	Cta                 *menuSectionCta  `json:"cta,omitempty"`
	Dishes              []publicMenuDish `json:"dishes"`
	TitleEnglish        string           `json:"title_english,omitempty"`
	DisplayTitleEnglish string           `json:"display_title_english,omitempty"`
	SubtitleEnglish     string           `json:"subtitle_english,omitempty"`
	TabLabelEnglish     string           `json:"tab_label_english,omitempty"`
	AnnotationsEnglish  []string         `json:"annotations_english,omitempty"`
}

// publicMenuSpecialSection is the public read-only shape of a special-menu
// image section. Order is determined by position, the title is optional, and
// the image URL is the already-public BunnyCDN URL.
// Coordination id: special_menu_sections_v1
type publicMenuSpecialSection struct {
	ID       int64  `json:"id"`
	Title    string `json:"title"`
	ImageURL string `json:"image_url"`
	Position int    `json:"position"`
	// Coordination id: special_menu_price_date_v1 - nil when not priced.
	Price *float64 `json:"price"`
	// Coordination id: special_menu_principales_v1 - empty when the menu toggle
	// is off or no dish was added (both mean "no principales").
	Principales []specialMenuPrincipal `json:"principales"`
}

// publicMenuSpecialDate is the special day a special menu belongs to.
// Coordination id: special_menu_price_date_v1 (reservas button query +
// prereserva notice in html preview, preactvillacarmen and the WhatsApp bot).
type publicMenuSpecialDate struct {
	ID                int64  `json:"id"`
	Date              string `json:"date"`
	Title             string `json:"title"`
	IsActive          bool   `json:"is_active"`
	PrereservaEnabled bool   `json:"prereserva_enabled"`
}

type publicMenuPrincipales struct {
	TituloPrincipales string   `json:"titulo_principales"`
	Items             []string `json:"items"`
}

type publicMenuSettings struct {
	IncludedCoffee       bool             `json:"included_coffee"`
	Beverage             map[string]any   `json:"beverage"`
	Comments             []string         `json:"comments"`
	ImportantInfo        []string         `json:"important_info"`
	MinPartySize         int              `json:"min_party_size"`
	MainDishesLimit      bool             `json:"main_dishes_limit"`
	MainDishesLimitCount int              `json:"main_dishes_limit_number"`
	BeverageOptions      []map[string]any `json:"beverage_options"`
	CommentsEnglish      []string         `json:"comments_english,omitempty"`
	ImportantInfoEnglish []string         `json:"important_info_english,omitempty"`
}

type publicMenuItem struct {
	publicMenuSEO
	ID        int64  `json:"id"`
	Slug      string `json:"slug"`
	MenuTitle string `json:"menu_title"`
	// Coordination id: menu_type_numeric_v1 - menu_type is the canonical numeric
	// code; menu_type_name keeps the legacy string for the frontends that have
	// not migrated yet (rolling deploy).
	MenuType             int                   `json:"menu_type"`
	MenuTypeName         string                `json:"menu_type_name,omitempty"`
	Price                string                `json:"price"`
	Active               bool                  `json:"active"`
	MenuSubtitle         []string              `json:"menu_subtitle"`
	ShowDishImages       bool                  `json:"show_dish_images"`
	ShowSectionTabs      bool                  `json:"show_section_tabs"`
	Entrantes            []string              `json:"entrantes"`
	Principales          publicMenuPrincipales `json:"principales"`
	Postre               []string              `json:"postre"`
	Settings             publicMenuSettings    `json:"settings"`
	Sections             []publicMenuSection   `json:"sections"`
	ShowMenuPreviewImage bool                  `json:"show_menu_preview_image"`
	MenuPreviewImageURL  string                `json:"menu_preview_image_url"`
	SpecialMenuImageURL  string                `json:"special_menu_image_url"`
	// Coordination id: special_menu_sections_v1
	// Ordered list of image sections rendered below the hero on a special
	// menu. Each section has an optional title and an image URL.
	SpecialMenuSections []publicMenuSpecialSection `json:"special_menu_sections"`
	// Coordination id: special_menu_price_date_v1
	SpecialDate *publicMenuSpecialDate `json:"special_date,omitempty"`
	// Coordination id: special_menu_cta_v1
	SpecialCta *specialMenuCta `json:"special_cta,omitempty"`
	// Coordination id: special_menu_visibility_v1
	WebPlacement        string   `json:"web_placement"`
	MenuPublicActive    bool     `json:"menu_public_active"`
	LegacySourceTable   string   `json:"legacy_source_table,omitempty"`
	CreatedAt           string   `json:"created_at"`
	ModifiedAt          string   `json:"modified_at"`
	MenuTitleEnglish    string   `json:"menu_title_english,omitempty"`
	MenuSubtitleEnglish []string `json:"menu_subtitle_english,omitempty"`
	SliderMode          string   `json:"slider_mode"`
	SliderImages        []string `json:"slider_images"`
	// Coordination id: special_menu_completo_v1 - red "COMPLETO" ribbon.
	Completo bool `json:"completo"`
	// Coordination id: menu_weekday_availability_v1
	// (menu_weekday_availability -> public API -> client SDK).
	Weekdays          map[string]bool `json:"weekdays,omitempty"`
	WeekdaysAvailable []string        `json:"weekdays_available,omitempty"`
}

// publicMenuItemHome is a lightweight version for the home page
type publicMenuItemHome struct {
	publicMenuSEO
	ID                   int64    `json:"id"`
	Slug                 string   `json:"slug"`
	MenuTitle            string   `json:"menu_title"`
	MenuTitleEnglish     string   `json:"menu_title_english,omitempty"`
	MenuType             int      `json:"menu_type"`
	MenuTypeName         string   `json:"menu_type_name,omitempty"`
	Active               bool     `json:"active"`
	MenuSubtitle         []string `json:"menu_subtitle"`
	MenuSubtitleEnglish  []string `json:"menu_subtitle_english,omitempty"`
	ShowDishImages       bool     `json:"show_dish_images"`
	ShowSectionTabs      bool     `json:"show_section_tabs"`
	ShowMenuPreviewImage bool     `json:"show_menu_preview_image"`
	MenuPreviewImageURL  string   `json:"menu_preview_image_url"`
	SpecialMenuImageURL  string   `json:"special_menu_image_url"`
	// Coordination id: special_menu_completo_v1 - red "COMPLETO" ribbon on the
	// homepage card.
	Completo bool `json:"completo"`
	// Coordination id: menu_weekday_availability_v1
	Weekdays          map[string]bool `json:"weekdays,omitempty"`
	WeekdaysAvailable []string        `json:"weekdays_available,omitempty"`
}

// publicMenuItemSpecial is a minimal response for special menus
type publicMenuItemSpecial struct {
	publicMenuSEO
	ID                  int64    `json:"id"`
	Slug                string   `json:"slug,omitempty"` // scheduled menus only
	MenuTitle           string   `json:"menu_title"`
	MenuSubtitle        []string `json:"menu_subtitle"`
	Comments            []string `json:"comments"`
	SpecialMenuImageURL string   `json:"special_menu_image_url"`
	// Coordination id: special_menu_sections_v1
	SpecialMenuSections []publicMenuSpecialSection `json:"special_menu_sections"`
	// Coordination id: special_menu_price_date_v1
	SpecialDate *publicMenuSpecialDate `json:"special_date"`
	// Coordination id: special_menu_cta_v1
	SpecialCta *specialMenuCta `json:"special_cta"`
	// Coordination id: special_menu_visibility_v1
	WebPlacement     string `json:"web_placement"`
	MenuPublicActive bool   `json:"menu_public_active"`
	// Coordination id: special_menu_lastmod_v1 - el sitemap necesita saber
	// cuando se toco el menu especial para fechar su <lastmod>.
	CreatedAt  string `json:"created_at"`
	ModifiedAt string `json:"modified_at"`
	// Coordination id: special_menu_completo_v1 - red "COMPLETO" ribbon over
	// every section of the special menu page.
	Completo bool `json:"completo"`
	// Coordination id: special_menu_schedule_v1 - only on scheduled menus:
	// open | full | alternative. The last one carries its own text.
	PageState              string `json:"page_state,omitempty"`
	AlternativeText        string `json:"alternative_text,omitempty"`
	AlternativeTextEnglish string `json:"alternative_text_english,omitempty"`
}

// pageVisibility holds every per-restaurant public page toggle.
// Coordination id: foodtype_page_visibility_v1
type pageVisibility struct {
	CafeActive          bool   `json:"cafe_page_active"`
	BebidasActive       bool   `json:"bebidas_page_active"`
	PostresActive       bool   `json:"postres_page_active"`
	VinosActive         bool   `json:"vinos_page_active"`
	PostresWebPlacement string `json:"postres_web_placement"`
	CafesWebPlacement   string `json:"cafes_web_placement"`
	VinosWebPlacement   string `json:"vinos_web_placement"`
	BebidasWebPlacement string `json:"bebidas_web_placement"`
	// Coordination id: foodtype_show_prices_v1
	CafesShowPrices   bool `json:"cafes_show_prices"`
	BebidasShowPrices bool `json:"bebidas_show_prices"`
	PostresShowPrices bool `json:"postres_show_prices"`
	VinosShowPrices   bool `json:"vinos_show_prices"`
}

// foodTypeVisibilityColumn binds one public food-type page to the columns that
// store its toggle and its placement, so every food type is handled by the same
// read, write and response code instead of one branch per type.
// Coordination id: foodtype_page_visibility_v1
type foodTypeVisibilityColumn struct {
	activeColumn    string
	placementColumn string
	activeKey       string
	placementKey    string
	active          func(*pageVisibility) *bool
	placement       func(*pageVisibility) *string
	// Coordination id: foodtype_show_prices_v1 - column and JSON key share the name.
	pricesColumn string
	showPrices   func(*pageVisibility) *bool
}

var foodTypeVisibilityColumns = []foodTypeVisibilityColumn{
	{
		activeColumn: "cafe_page_active", placementColumn: "cafes_web_placement",
		activeKey: "cafe_page_active", placementKey: "cafes_web_placement",
		active:       func(v *pageVisibility) *bool { return &v.CafeActive },
		pricesColumn: "cafes_show_prices",
		showPrices:   func(v *pageVisibility) *bool { return &v.CafesShowPrices },
		placement:    func(v *pageVisibility) *string { return &v.CafesWebPlacement },
	},
	{
		activeColumn: "bebidas_page_active", placementColumn: "bebidas_web_placement",
		activeKey: "bebidas_page_active", placementKey: "bebidas_web_placement",
		active:       func(v *pageVisibility) *bool { return &v.BebidasActive },
		pricesColumn: "bebidas_show_prices",
		showPrices:   func(v *pageVisibility) *bool { return &v.BebidasShowPrices },
		placement:    func(v *pageVisibility) *string { return &v.BebidasWebPlacement },
	},
	{
		activeColumn: "postres_page_active", placementColumn: "postres_web_placement",
		activeKey: "postres_page_active", placementKey: "postres_web_placement",
		active:       func(v *pageVisibility) *bool { return &v.PostresActive },
		pricesColumn: "postres_show_prices",
		showPrices:   func(v *pageVisibility) *bool { return &v.PostresShowPrices },
		placement:    func(v *pageVisibility) *string { return &v.PostresWebPlacement },
	},
	{
		activeColumn: "vinos_page_active", placementColumn: "vinos_web_placement",
		activeKey: "vinos_page_active", placementKey: "vinos_web_placement",
		active:       func(v *pageVisibility) *bool { return &v.VinosActive },
		pricesColumn: "vinos_show_prices",
		showPrices:   func(v *pageVisibility) *bool { return &v.VinosShowPrices },
		placement:    func(v *pageVisibility) *string { return &v.VinosWebPlacement },
	},
}

// normalizedWebPlacement keeps the stored placement inside the known set so the
// public frontend never has to defend against unexpected values.
func normalizedWebPlacement(value string) string {
	if strings.TrimSpace(value) == "independent_section" {
		return "independent_section"
	}
	return "inside_menus"
}

// defaultPageVisibility is what a restaurant with no stored row looks like:
// every page on, every placement inside the menus accordion.
func defaultPageVisibility() pageVisibility {
	vis := pageVisibility{}
	for _, col := range foodTypeVisibilityColumns {
		*col.active(&vis) = true
		*col.placement(&vis) = "inside_menus"
		*col.showPrices(&vis) = true
	}
	return vis
}

// payload renders the visibility as the JSON body every endpoint returns, so
// the read, patch and sidebar responses can never drift apart.
func (v pageVisibility) payload() map[string]any {
	out := map[string]any{"success": true}
	for _, col := range foodTypeVisibilityColumns {
		out[col.activeKey] = *col.active(&v)
		out[col.placementKey] = *col.placement(&v)
		out[col.pricesColumn] = *col.showPrices(&v)
	}
	return out
}

func (s *Server) getPageVisibility(ctx context.Context, restaurantID int) pageVisibility {
	vis := defaultPageVisibility()
	columns := make([]string, 0, len(foodTypeVisibilityColumns)*3)
	actives := make([]int, len(foodTypeVisibilityColumns))
	placements := make([]string, len(foodTypeVisibilityColumns))
	prices := make([]int, len(foodTypeVisibilityColumns))
	targets := make([]any, 0, len(foodTypeVisibilityColumns)*3)
	for i, col := range foodTypeVisibilityColumns {
		columns = append(columns, col.activeColumn, col.placementColumn, col.pricesColumn)
		targets = append(targets, &actives[i], &placements[i], &prices[i])
	}

	err := s.db.QueryRowContext(ctx,
		portableSQL("SELECT "+strings.Join(columns, ", ")+" FROM restaurant_page_visibility WHERE restaurant_id = ?"),
		restaurantID,
	).Scan(targets...)
	if err != nil {
		return vis
	}

	for i, col := range foodTypeVisibilityColumns {
		*col.active(&vis) = actives[i] != 0
		*col.placement(&vis) = normalizedWebPlacement(placements[i])
		*col.showPrices(&vis) = prices[i] != 0
	}
	return vis
}

// pageVisibilityPatch is the partial update payload: every field is optional and
// a nil field leaves the stored value untouched.
// Coordination id: foodtype_page_visibility_v1
type pageVisibilityPatch struct {
	CafeActive          *bool   `json:"cafe_page_active,omitempty"`
	BebidasActive       *bool   `json:"bebidas_page_active,omitempty"`
	PostresActive       *bool   `json:"postres_page_active,omitempty"`
	VinosActive         *bool   `json:"vinos_page_active,omitempty"`
	PostresWebPlacement *string `json:"postres_web_placement,omitempty"`
	CafesWebPlacement   *string `json:"cafes_web_placement,omitempty"`
	VinosWebPlacement   *string `json:"vinos_web_placement,omitempty"`
	BebidasWebPlacement *string `json:"bebidas_web_placement,omitempty"`
	CafesShowPrices     *bool   `json:"cafes_show_prices,omitempty"`
	BebidasShowPrices   *bool   `json:"bebidas_show_prices,omitempty"`
	PostresShowPrices   *bool   `json:"postres_show_prices,omitempty"`
	VinosShowPrices     *bool   `json:"vinos_show_prices,omitempty"`
}

// fields pairs every patch value with the column it writes, in the same order as
// foodTypeVisibilityColumns, so the update statement stays generated rather than
// hand maintained.
func (p pageVisibilityPatch) fields() []any {
	placement := func(value *string) *string {
		if value == nil {
			return nil
		}
		normalized := normalizedWebPlacement(*value)
		return &normalized
	}
	return []any{
		p.CafeActive, placement(p.CafesWebPlacement), p.CafesShowPrices,
		p.BebidasActive, placement(p.BebidasWebPlacement), p.BebidasShowPrices,
		p.PostresActive, placement(p.PostresWebPlacement), p.PostresShowPrices,
		p.VinosActive, placement(p.VinosWebPlacement), p.VinosShowPrices,
	}
}

func (p pageVisibilityPatch) isEmpty() bool {
	for _, value := range p.fields() {
		switch typed := value.(type) {
		case *bool:
			if typed != nil {
				return false
			}
		case *string:
			if typed != nil {
				return false
			}
		}
	}
	return true
}

func (s *Server) updatePageVisibility(ctx context.Context, restaurantID int, patch pageVisibilityPatch) error {
	if patch.isEmpty() {
		return nil
	}

	values := patch.fields()
	columns := make([]string, 0, len(values))
	inserts := make([]string, 0, len(values))
	updates := make([]string, 0, len(values))
	for _, col := range foodTypeVisibilityColumns {
		columns = append(columns, col.activeColumn, col.placementColumn, col.pricesColumn)
		inserts = append(inserts, "COALESCE(?, 1)", "COALESCE(?, 'inside_menus')", "COALESCE(?, 1)")
		// PG: the existing-row value must be table-qualified inside DO UPDATE.
		cur := sqlFragment("", "restaurant_page_visibility.")
		updates = append(updates,
			col.activeColumn+" = COALESCE(?, "+cur+col.activeColumn+")",
			col.placementColumn+" = COALESCE(?, "+cur+col.placementColumn+")",
			col.pricesColumn+" = COALESCE(?, "+cur+col.pricesColumn+")",
		)
	}

	args := make([]any, 0, len(values)*2+1)
	args = append(args, restaurantID)
	args = append(args, values...)
	args = append(args, values...)

	// Composed from the fixed foodTypeVisibilityColumns list; ON CONFLICT on
	// uniq_rest_page_vis_restaurant (restaurant_id); rebound once.
	_, err := s.db.ExecContext(ctx,
		portableSQL("INSERT INTO restaurant_page_visibility (restaurant_id, "+strings.Join(columns, ", ")+") "+
			"VALUES (?, "+strings.Join(inserts, ", ")+") "+
			sqlFragment("ON DUPLICATE KEY UPDATE ", "ON CONFLICT (restaurant_id) DO UPDATE SET ")+strings.Join(updates, ", ")),
		args...,
	)
	return err
}

func (s *Server) handleGetPageVisibility(w http.ResponseWriter, r *http.Request) {
	var restaurantID int
	if a, ok := boAuthFromContext(r.Context()); ok && a.ActiveRestaurantID > 0 {
		restaurantID = a.ActiveRestaurantID
	} else {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}

	vis := s.getPageVisibility(r.Context(), restaurantID)
	logCheckpoint(r, "page_visibility_read",
		"cafes_web_placement", vis.CafesWebPlacement,
		"vinos_web_placement", vis.VinosWebPlacement,
		"bebidas_web_placement", vis.BebidasWebPlacement,
		"postres_web_placement", vis.PostresWebPlacement)
	httpx.WriteJSON(w, http.StatusOK, vis.payload())
}

func (s *Server) handlePageVisibilityPatch(w http.ResponseWriter, r *http.Request) {
	var restaurantID int
	if a, ok := boAuthFromContext(r.Context()); ok && a.ActiveRestaurantID > 0 {
		restaurantID = a.ActiveRestaurantID
	} else {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}

	var input pageVisibilityPatch
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		httpx.WriteError(w, http.StatusBadRequest, "Invalid request body")
		return
	}

	if err := s.updatePageVisibility(r.Context(), restaurantID, input); err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Error updating page visibility",
		})
		return
	}

	vis := s.getPageVisibility(r.Context(), restaurantID)
	logCheckpoint(r, "page_visibility_updated",
		"cafes_show_prices", strconv.FormatBool(vis.CafesShowPrices),
		"cafes_web_placement", vis.CafesWebPlacement,
		"vinos_web_placement", vis.VinosWebPlacement,
		"bebidas_web_placement", vis.BebidasWebPlacement,
		"postres_web_placement", vis.PostresWebPlacement)
	httpx.WriteJSON(w, http.StatusOK, vis.payload())
}

func buildPublicMenuSlug(title string, menuID int64) string {
	base := strings.ToLower(strings.TrimSpace(title))
	base = publicMenuSlugReplacer.Replace(base)
	base = publicMenuSlugPattern.ReplaceAllString(base, "-")
	base = strings.Trim(base, "-")
	if base == "" {
		base = "menu"
	}
	return fmt.Sprintf("%s-%d", base, menuID)
}

func (s *Server) publicMenuMediaURL(ctx context.Context, restaurantID int, raw string) string {
	value := strings.TrimSpace(raw)
	if value == "" {
		return ""
	}
	lower := strings.ToLower(value)
	if strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://") {
		return value
	}
	return s.bunnyPullURL(ctx, restaurantID, value)
}

// loadPublicSpecialMenuSections returns the image sections for a special menu
// in display order. The title is optional, so empty strings are kept as-is
// (the public template decides whether to render them).
// Coordination id: special_menu_sections_v1
func (s *Server) loadPublicSpecialMenuSections(ctx context.Context, restaurantID int, menuID int64) []publicMenuSpecialSection {
	rows, err := s.db.QueryContext(ctx, portableSQL(`
		SELECT id, title, COALESCE(image_path, ''), position, price
		FROM special_menu_sections
		WHERE restaurant_id = ? AND menu_id = ?
		ORDER BY position ASC, id ASC
	`), restaurantID, menuID)
	if err != nil {
		return []publicMenuSpecialSection{}
	}
	defer rows.Close()

	out := make([]publicMenuSpecialSection, 0, 4)
	for rows.Next() {
		var sec publicMenuSpecialSection
		if err := rows.Scan(&sec.ID, &sec.Title, &sec.ImageURL, &sec.Position, &sec.Price); err != nil {
			continue
		}
		sec.ImageURL = s.publicMenuMediaURL(ctx, restaurantID, sec.ImageURL)
		out = append(out, sec)
	}
	rows.Close()
	principales := s.loadPublicSpecialMenuPrincipales(ctx, restaurantID, menuID)
	for i := range out {
		out[i].Principales = principales[out[i].ID]
		if out[i].Principales == nil {
			out[i].Principales = []specialMenuPrincipal{}
		}
	}
	return out
}

// loadMenuSpecialDate resolves the special day linked to a menu, or nil.
// Coordination id: special_menu_price_date_v1
func (s *Server) loadMenuSpecialDate(ctx context.Context, restaurantID int, menuID int64) *publicMenuSpecialDate {
	var d publicMenuSpecialDate
	var active, prereserva int
	err := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT sd.id, DATE_FORMAT(sd.date, '%Y-%m-%d'), COALESCE(sd.title, ''), sd.is_active, sd.prereserva_enabled
		FROM menus m
		JOIN special_dates sd ON sd.id = m.special_date_id AND sd.restaurant_id = m.restaurant_id
		WHERE m.id = ? AND m.restaurant_id = ?
	`, `
		SELECT sd.id, to_char(sd.date, 'YYYY-MM-DD'), COALESCE(sd.title, ''), sd.is_active, sd.prereserva_enabled
		FROM menus m
		JOIN special_dates sd ON sd.id = m.special_date_id AND sd.restaurant_id = m.restaurant_id
		WHERE m.id = ? AND m.restaurant_id = ?
	`), menuID, restaurantID).Scan(&d.ID, &d.Date, &d.Title, &active, &prereserva)
	if err != nil {
		if err != sql.ErrNoRows {
			log.Printf("[special_menu_price_date_v1] load special date menu=%d err=%v", menuID, err)
		}
		return nil
	}
	d.IsActive, d.PrereservaEnabled = active != 0, prereserva != 0
	return &d
}

func buildFallbackPublicSectionDishes(items []string) []publicMenuDish {
	out := make([]publicMenuDish, 0, len(items))
	for idx, item := range items {
		title := strings.TrimSpace(item)
		if title == "" {
			continue
		}
		out = append(out, publicMenuDish{
			ID:                0,
			Title:             title,
			Description:       "",
			Allergens:         []string{},
			SupplementEnabled: false,
			SupplementPrice:   nil,
			Price:             nil,
			Position:          idx,
		})
	}
	return out
}

func buildFallbackPublicSections(menu publicMenuItem) []publicMenuSection {
	out := make([]publicMenuSection, 0, 3)

	entrantes := buildFallbackPublicSectionDishes(menu.Entrantes)
	if len(entrantes) > 0 {
		out = append(out, publicMenuSection{
			ID:          0,
			Title:       "Entrantes",
			Kind:        "entrantes",
			Position:    len(out),
			Annotations: []string{},
			Dishes:      entrantes,
		})
	}

	principales := buildFallbackPublicSectionDishes(menu.Principales.Items)
	if len(principales) > 0 {
		sectionTitle := strings.TrimSpace(menu.Principales.TituloPrincipales)
		if sectionTitle == "" {
			sectionTitle = "Principales"
		}
		out = append(out, publicMenuSection{
			ID:          0,
			Title:       sectionTitle,
			Kind:        "principales",
			Position:    len(out),
			Annotations: []string{},
			Dishes:      principales,
		})
	}

	postres := buildFallbackPublicSectionDishes(menu.Postre)
	if len(postres) > 0 {
		out = append(out, publicMenuSection{
			ID:          0,
			Title:       "Postres",
			Kind:        "postres",
			Position:    len(out),
			Annotations: []string{},
			Dishes:      postres,
		})
	}

	return out
}

// loadPublicMenuWeekdays batch-loads the weekly availability calendar for a
// set of menus so the public payload / client SDK can resolve which menu is
// served on a given weekday.
// Coordination id: menu_weekday_availability_v1 (DB -> public API -> client SDK).
func (s *Server) loadPublicMenuWeekdays(ctx context.Context, restaurantID int, menuIDs []int64) map[int64]map[string]bool {
	out, _ := queryPublicMenuWeekdays(ctx, s.db, restaurantID, menuIDs)
	return out
}

func queryPublicMenuWeekdays(ctx context.Context, q publicMenuReader, restaurantID int, menuIDs []int64) (map[int64]map[string]bool, error) {
	out := make(map[int64]map[string]bool, len(menuIDs))
	if len(menuIDs) == 0 {
		return out, nil
	}
	args := make([]any, 0, 1+len(menuIDs))
	args = append(args, restaurantID)
	for _, id := range menuIDs {
		args = append(args, id)
	}
	query := fmt.Sprintf(`
		SELECT menu_id, weekday, available
		FROM menu_weekday_availability
		WHERE restaurant_id = ? AND menu_id IN (%s)
	`, placeholderList(len(menuIDs)))
	rows, err := q.QueryContext(ctx, portableSQL(query), args...)
	if err != nil {
		return nil, fmt.Errorf("fetch menu weekdays: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var (
			menuID      int64
			weekday     string
			availableIn int
		)
		if err := rows.Scan(&menuID, &weekday, &availableIn); err != nil {
			return nil, fmt.Errorf("read menu weekdays: %w", err)
		}
		key := normalizeBOMenuWeekday(weekday)
		if key == "" {
			continue
		}
		// Only menus with an explicit calendar are published. Menus without any
		// row keep the client SDK "always available" semantics (weekdays omitted).
		m := out[menuID]
		if m == nil {
			m = emptyBOMenuWeekdays()
			out[menuID] = m
		}
		m[key] = availableIn != 0
	}
	return out, rows.Err()
}

func (s *Server) handlePublicMenus(w http.ResponseWriter, r *http.Request) {
	menuIDParam := r.URL.Query().Get("id")
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}
	if menuIDParam != "" {
		s.handlePublicMenuByID(w, r, restaurantID, menuIDParam)
		return
	}

	isHomePage := r.URL.Query().Get("home_page") == "true"
	scheduled := s.publicSpecialMenuPages(r.Context(), restaurantID)

	selectFields := "id, menu_title, menu_type, active, menu_subtitle, show_dish_images, show_section_tabs, show_menu_preview_image, menu_preview_image_path, special_menu_image_url, COALESCE(completo, 0)"
	if !isHomePage {
		selectFields = `id, menu_title, price, active, menu_type, menu_subtitle,
		       show_dish_images, show_section_tabs, show_menu_preview_image, menu_preview_image_path, entrantes, principales, postre, beverage, comments, important_info,
		       min_party_size, main_dishes_limit, main_dishes_limit_number, included_coffee,
		       special_menu_image_url, legacy_source_table, created_at, modified_at, COALESCE(completo, 0)`
	}

	rows, err := s.db.QueryContext(r.Context(), portableSQL(`
		SELECT `+selectFields+`
		FROM menus
		WHERE restaurant_id = ?
		  AND active = 1
		  AND is_draft = 0
		  AND COALESCE(menu_type, 1) IN (1,2,3,4,6)
		  AND (COALESCE(menu_type, 1) NOT IN (2,4) OR COALESCE(menu_public_active, 1) = 1)
		ORDER BY
		  CASE COALESCE(menu_type, 1)
		    WHEN 1 THEN 1
		    WHEN 3 THEN 2
		    WHEN 2 THEN 3
		    WHEN 4 THEN 4
		    WHEN 6 THEN 5
		    ELSE 9
		  END ASC,
		  modified_at DESC,
		  id DESC
	`), restaurantID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Error consultando menusDeGrupos",
		})
		return
	}
	defer rows.Close()

	// Handle home page case (lightweight response)
	if isHomePage {
		seoByMenuID := s.loadPublicMenuSEOMap(r.Context(), restaurantID)
		menus := make([]publicMenuItemHome, 0, 24)
		homeMenuIDs := make([]int64, 0, 24)
		for rows.Next() {
			var (
				menuID                  int64
				menuTitle               string
				menuTypeRaw             sql.NullInt64
				activeInt               int
				menuSubtitleRaw         sql.NullString
				showDishImagesInt       int
				showSectionTabsInt      int
				showMenuPreviewImageInt int
				menuPreviewPathRaw      sql.NullString
				specialImageURLRaw      sql.NullString
				completoInt             int
			)
			if err := rows.Scan(
				&menuID,
				&menuTitle,
				&menuTypeRaw,
				&activeInt,
				&menuSubtitleRaw,
				&showDishImagesInt,
				&showSectionTabsInt,
				&showMenuPreviewImageInt,
				&menuPreviewPathRaw,
				&specialImageURLRaw,
				&completoInt,
			); err != nil {
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
					"success": false,
					"message": "Error leyendo menusDeGrupos",
				})
				return
			}

			menuType := MenuTypeFromAny(menuTypeRaw)
			if !IsPublicMenuTypeCode(menuType) {
				continue
			}
			page, isScheduled := scheduled[menuID]
			if isScheduled && !page.offered() {
				continue
			}

			menus = append(menus, publicMenuItemHome{
				publicMenuSEO:        seoByMenuID[menuID],
				ID:                   menuID,
				Slug:                 buildPublicMenuSlug(menuTitle, menuID),
				MenuTitle:            menuTitle,
				MenuType:             menuType,
				MenuTypeName:         MenuTypeName(menuType),
				Active:               activeInt != 0,
				MenuSubtitle:         anySliceToStringList(decodeJSONOrFallback(menuSubtitleRaw.String, []any{})),
				ShowDishImages:       showDishImagesInt != 0,
				ShowSectionTabs:      showSectionTabsInt != 0,
				ShowMenuPreviewImage: showMenuPreviewImageInt != 0,
				MenuPreviewImageURL:  s.publicMenuMediaURL(r.Context(), restaurantID, menuPreviewPathRaw.String),
				SpecialMenuImageURL:  s.publicMenuMediaURL(r.Context(), restaurantID, specialImageURLRaw.String),
				Completo:             completoInt != 0 || page.State == specialMenuFull,
			})
			homeMenuIDs = append(homeMenuIDs, menuID)
		}

		s.enrichPublicHomeMenus(r.Context(), restaurantID, menus)
		weekdays := s.loadPublicMenuWeekdays(r.Context(), restaurantID, homeMenuIDs)
		for i := range menus {
			if m, ok := weekdays[menus[i].ID]; ok {
				menus[i].Weekdays = m
				menus[i].WeekdaysAvailable = botWeekdaysAvailable(m)
			}
		}

		httpx.WriteJSON(w, http.StatusOK, map[string]any{
			"success": true,
			"count":   len(menus),
			"menus":   menus,
		})
		return
	}

	// Full response (non-home page)
	seoByMenuID := s.loadPublicMenuSEOMap(r.Context(), restaurantID)
	menus := make([]publicMenuItem, 0, 24)
	menuIndexByID := make(map[int64]int, 24)
	menuIDs := make([]int64, 0, 24)

	for rows.Next() {
		var (
			menuID                  int64
			menuTitle               string
			priceRaw                sql.NullString
			activeInt               int
			menuTypeRaw             sql.NullInt64
			menuSubtitleRaw         sql.NullString
			showDishImagesInt       int
			showSectionTabsInt      int
			showMenuPreviewImageInt int
			menuPreviewPathRaw      sql.NullString
			entrantesRaw            sql.NullString
			principalesRaw          sql.NullString
			postreRaw               sql.NullString
			beverageRaw             sql.NullString
			commentsRaw             sql.NullString
			importantInfoRaw        sql.NullString
			minPartySize            int
			mainDishesLimitInt      int
			mainDishesLimitNum      int
			includedCoffeeInt       int
			specialImageURLRaw      sql.NullString
			legacySourceTable       sql.NullString
			createdAtRaw            sql.NullString
			modifiedAtRaw           sql.NullString
			completoInt             int
		)

		if err := rows.Scan(
			&menuID,
			&menuTitle,
			&priceRaw,
			&activeInt,
			&menuTypeRaw,
			&menuSubtitleRaw,
			&showDishImagesInt,
			&showSectionTabsInt,
			&showMenuPreviewImageInt,
			&menuPreviewPathRaw,
			&entrantesRaw,
			&principalesRaw,
			&postreRaw,
			&beverageRaw,
			&commentsRaw,
			&importantInfoRaw,
			&minPartySize,
			&mainDishesLimitInt,
			&mainDishesLimitNum,
			&includedCoffeeInt,
			&specialImageURLRaw,
			&legacySourceTable,
			&createdAtRaw,
			&modifiedAtRaw,
			&completoInt,
		); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error leyendo menusDeGrupos",
			})
			return
		}

		menuType := MenuTypeFromAny(menuTypeRaw)
		if !IsPublicMenuTypeCode(menuType) {
			continue
		}
		page, isScheduled := scheduled[menuID]
		if isScheduled && !page.offered() {
			continue
		}

		beverage := map[string]any{
			"type":             "no_incluida",
			"price_per_person": nil,
			"has_supplement":   false,
			"supplement_price": nil,
		}
		if decoded, ok := decodeJSONOrFallback(beverageRaw.String, beverage).(map[string]any); ok {
			beverage = decoded
		}

		price := strings.TrimSpace(priceRaw.String)
		if price == "" {
			price = "0"
		}

		principalesTitle := "Principal a elegir"
		principalesItems := []string{}
		if decoded, ok := decodeJSONOrFallback(principalesRaw.String, map[string]any{}).(map[string]any); ok {
			if title := strings.TrimSpace(anyToString(decoded["titulo_principales"])); title != "" {
				principalesTitle = title
			}
			principalesItems = anySliceToStringList(decoded["items"])
		}

		if minPartySize <= 0 {
			minPartySize = 1
		}
		if mainDishesLimitNum <= 0 {
			mainDishesLimitNum = 1
		}

		item := publicMenuItem{
			publicMenuSEO: seoByMenuID[menuID],
			ID:            menuID,
			Slug:          buildPublicMenuSlug(menuTitle, menuID),
			MenuTitle:     menuTitle,
			MenuType:      menuType,
			MenuTypeName:  MenuTypeName(menuType),
			Price:         price,
			Active:        activeInt != 0,
			MenuSubtitle: anySliceToStringList(
				decodeJSONOrFallback(menuSubtitleRaw.String, []any{}),
			),
			ShowDishImages:  showDishImagesInt != 0,
			ShowSectionTabs: showSectionTabsInt != 0,
			Entrantes:       anySliceToStringList(decodeJSONOrFallback(entrantesRaw.String, []any{})),
			Principales: publicMenuPrincipales{
				TituloPrincipales: principalesTitle,
				Items:             principalesItems,
			},
			Postre: anySliceToStringList(decodeJSONOrFallback(postreRaw.String, []any{})),
			Settings: publicMenuSettings{
				IncludedCoffee:       includedCoffeeInt != 0,
				Beverage:             beverage,
				BeverageOptions:      s.menuBeverageOptionsPayload(r.Context(), restaurantID, menuID),
				Comments:             anySliceToStringList(decodeJSONOrFallback(commentsRaw.String, []any{})),
				ImportantInfo:        anySliceToStringList(decodeJSONOrFallback(importantInfoRaw.String, []any{})),
				MinPartySize:         minPartySize,
				MainDishesLimit:      mainDishesLimitInt != 0,
				MainDishesLimitCount: mainDishesLimitNum,
			},
			Sections:             []publicMenuSection{},
			ShowMenuPreviewImage: showMenuPreviewImageInt != 0,
			MenuPreviewImageURL:  s.publicMenuMediaURL(r.Context(), restaurantID, menuPreviewPathRaw.String),
			SpecialMenuImageURL:  s.publicMenuMediaURL(r.Context(), restaurantID, specialImageURLRaw.String),
			LegacySourceTable:    strings.ToUpper(strings.TrimSpace(legacySourceTable.String)),
			CreatedAt:            createdAtRaw.String,
			ModifiedAt:           modifiedAtRaw.String,
			Completo:             completoInt != 0 || page.State == specialMenuFull,
		}

		menuIndexByID[menuID] = len(menus)
		menus = append(menus, item)
		menuIDs = append(menuIDs, menuID)
	}

	if len(menuIDs) > 0 {
		sectionByID := make(map[int64]*publicMenuSection, 64)
		sectionsByMenu := make(map[int64][]*publicMenuSection, 24)

		sectionArgs := make([]any, 0, 1+len(menuIDs))
		sectionArgs = append(sectionArgs, restaurantID)
		for _, menuID := range menuIDs {
			sectionArgs = append(sectionArgs, menuID)
		}

		sectionsQuery := fmt.Sprintf(`
			SELECT id, menu_id, title, COALESCE(display_title, ''), COALESCE(subtitle, ''), COALESCE(tab_label, ''), section_kind, position, COALESCE(annotations_json, ''), `+sqlFragment("cta_json", "CAST(cta_json AS text)")+`
			FROM group_menu_sections_v2
			WHERE restaurant_id = ?
			  AND menu_id IN (%s)
			ORDER BY menu_id ASC, position ASC, id ASC
		`, placeholderList(len(menuIDs)))

		sectionRows, err := s.db.QueryContext(r.Context(), portableSQL(sectionsQuery), sectionArgs...)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error consultando secciones de menu",
			})
			return
		}
		for sectionRows.Next() {
			var (
				sectionID      int64
				menuID         int64
				title          string
				displayTitle   string
				subtitle       string
				tabLabel       string
				sectionKind    string
				position       int
				annotationsRaw sql.NullString
				ctaRaw         sql.NullString
			)
			if err := sectionRows.Scan(&sectionID, &menuID, &title, &displayTitle, &subtitle, &tabLabel, &sectionKind, &position, &annotationsRaw, &ctaRaw); err != nil {
				sectionRows.Close()
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
					"success": false,
					"message": "Error leyendo secciones de menu",
				})
				return
			}
			// Fall back to the legacy title when display_title has not been
			// populated yet so older menus still render.
			if strings.TrimSpace(displayTitle) == "" {
				displayTitle = title
			}
			section := &publicMenuSection{
				ID:           sectionID,
				Title:        title,
				DisplayTitle: displayTitle,
				Subtitle:     subtitle,
				TabLabel:     tabLabel,
				Kind:         normalizeV2SectionKind(sectionKind),
				Position:     position,
				Cta:          publicMenuSectionCta(ctaRaw),
				Annotations:  normalizeV2SectionAnnotations(anySliceToStringList(decodeJSONOrFallback(annotationsRaw.String, []any{}))),
				Dishes:       []publicMenuDish{},
			}
			sectionsByMenu[menuID] = append(sectionsByMenu[menuID], section)
			sectionByID[sectionID] = section
		}
		if err := sectionRows.Err(); err != nil {
			sectionRows.Close()
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error leyendo secciones de menu",
			})
			return
		}
		sectionRows.Close()

		dishArgs := make([]any, 0, 1+len(menuIDs))
		dishArgs = append(dishArgs, restaurantID)
		for _, menuID := range menuIDs {
			dishArgs = append(dishArgs, menuID)
		}

		dishesQuery := fmt.Sprintf(`
			SELECT id, menu_id, section_id, title_snapshot, COALESCE(description_snapshot, ''), COALESCE(description_enabled, 1), `+sqlFragment("allergens_json", "CAST(allergens_json AS text)")+`, foto_path,
			       supplement_enabled, supplement_price, price, position
			FROM group_menu_section_dishes_v2
			WHERE restaurant_id = ?
			  AND menu_id IN (%s)
			  AND active = 1
			ORDER BY menu_id ASC, section_id ASC, position ASC, id ASC
		`, placeholderList(len(menuIDs)))

		dishRows, err := s.db.QueryContext(r.Context(), portableSQL(dishesQuery), dishArgs...)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error consultando platos de menu",
			})
			return
		}
		for dishRows.Next() {
			var (
				dishID             int64
				menuID             int64
				sectionID          int64
				title              string
				description        string
				descriptionEnabled int
				allergensRaw       sql.NullString
				fotoPath           sql.NullString
				supplementInt      int
				supplementPrice    sql.NullFloat64
				priceRaw           sql.NullFloat64
				position           int
			)
			if err := dishRows.Scan(
				&dishID,
				&menuID,
				&sectionID,
				&title,
				&description,
				&descriptionEnabled,
				&allergensRaw,
				&fotoPath,
				&supplementInt,
				&supplementPrice,
				&priceRaw,
				&position,
			); err != nil {
				dishRows.Close()
				httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
					"success": false,
					"message": "Error leyendo platos de menu",
				})
				return
			}

			if _, found := menuIndexByID[menuID]; !found {
				continue
			}
			section := sectionByID[sectionID]
			if section == nil {
				continue
			}

			dish := publicMenuDish{
				ID:                 dishID,
				Title:              strings.TrimSpace(title),
				Description:        publicMenuDescription(description, descriptionEnabled != 0),
				DescriptionEnabled: descriptionEnabled != 0,
				FotoURL:            s.publicMenuMediaURL(r.Context(), restaurantID, fotoPath.String),
				Allergens:          anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{})),
				SupplementEnabled:  supplementInt != 0,
				SupplementPrice:    nil,
				Price:              nil,
				Position:           position,
			}
			if supplementPrice.Valid {
				value := supplementPrice.Float64
				dish.SupplementPrice = &value
			}
			if priceRaw.Valid {
				value := priceRaw.Float64
				dish.Price = &value
			}

			section.Dishes = append(section.Dishes, dish)
		}
		if err := dishRows.Err(); err != nil {
			dishRows.Close()
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error leyendo platos de menu",
			})
			return
		}
		dishRows.Close()

		// Coordination id: dessert_section_source_v1 - sections that mirror the
		// general desserts carta serve the carta's dishes, never their own rows.
		if err := s.applyPublicGeneralDessertMirrors(r.Context(), restaurantID, menuIDs, sectionByID); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error sincronizando la carta general de postres",
			})
			return
		}

		for menuID, idx := range menuIndexByID {
			sectionPointers := sectionsByMenu[menuID]
			if len(sectionPointers) == 0 {
				menus[idx].Sections = buildFallbackPublicSections(menus[idx])
				continue
			}

			sections := make([]publicMenuSection, 0, len(sectionPointers))
			hasAnyDish := false
			for _, section := range sectionPointers {
				if len(section.Dishes) > 0 {
					hasAnyDish = true
				}
				sections = append(sections, *section)
			}

			if !hasAnyDish {
				menus[idx].Sections = buildFallbackPublicSections(menus[idx])
				continue
			}
			menus[idx].Sections = sections
		}
	}

	s.enrichPublicMenus(r.Context(), restaurantID, menus)

	weekdaysByMenu := s.loadPublicMenuWeekdays(r.Context(), restaurantID, menuIDs)
	for _, menuID := range menuIDs {
		if m, ok := weekdaysByMenu[menuID]; ok {
			idx := menuIndexByID[menuID]
			menus[idx].Weekdays = m
			menus[idx].WeekdaysAvailable = botWeekdaysAvailable(m)
		}
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"count":   len(menus),
		"menus":   menus,
	})
}

func (s *Server) handlePublicMenuByID(w http.ResponseWriter, r *http.Request, restaurantID int, menuIDParam string) {
	echoCorrelationID(w, r)
	logCheckpoint(r, "public_menu_by_id_request_received", "menu_id", menuIDParam)

	menuID, err := strconv.ParseInt(menuIDParam, 10, 64)
	if err != nil || menuID <= 0 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{
			"success": false,
			"message": "Invalid menu id",
		})
		return
	}

	// Coordination id: special_menu_schedule_v1 - a scheduled menu answers with
	// the result of the day, or 404 while its page is closed.
	if page, ok := s.publicSpecialMenuPages(r.Context(), restaurantID)[menuID]; ok {
		if !page.visible() {
			httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Menu not found"})
			return
		}
		menu, err := s.specialMenuPayload(r.Context(), restaurantID, page)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error fetching special menu"})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "menu": menu})
		return
	}

	// First, get the menu type to determine response format
	var menuType sql.NullInt64
	logCheckpoint(r, "public_menu_by_id_db_query_started", "menu_id", menuIDParam)
	err = s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT COALESCE(menu_type, 1)
		FROM menus
		WHERE id = ? AND restaurant_id = ? AND active = 1 AND is_draft = 0
	`), menuID, restaurantID).Scan(&menuType)
	if err != nil {
		if err == sql.ErrNoRows {
			httpx.WriteJSON(w, http.StatusNotFound, map[string]any{
				"success": false,
				"message": "Menu not found",
			})
			return
		}
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Error fetching menu",
		})
		return
	}
	logCheckpoint(r, "public_menu_by_id_db_query_completed", "menu_type", strconv.Itoa(MenuTypeFromAny(menuType)))

	// A special-type menu answers with the minimal response.
	if MenuTypeFromAny(menuType) == MenuTypeSpecial {
		menu, err := s.loadPublicSpecialMenu(r.Context(), restaurantID, menuID)
		if err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error fetching special menu",
			})
			return
		}
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "menu": menu})
		return
	}

	// For non-special menus, return full menu data (reuse existing logic)
	// This would be the same as the full response in handlePublicMenus
	logCheckpoint(r, "public_menu_by_id_response_sent", "menu_id", menuIDParam, "menu_type", strconv.Itoa(MenuTypeFromAny(menuType)))
	code := MenuTypeFromAny(menuType)
	s.handleFullPublicMenuByID(w, r, restaurantID, menuID, code == MenuTypeClosedGroup || code == MenuTypeALaCarteGroup)
}

// loadPublicSpecialMenu builds the minimal public payload of a special menu.
func (s *Server) loadPublicSpecialMenu(ctx context.Context, restaurantID int, menuID int64) (publicMenuItemSpecial, error) {
	var (
		menuTitle          string
		menuSubtitleRaw    sql.NullString
		commentsRaw        sql.NullString
		specialImageURL    sql.NullString
		webPlacementRaw    sql.NullString
		menuPublicActiveIn int
		completoInt        int
		createdAtRaw       sql.NullString
		modifiedAtRaw      sql.NullString
	)
	err := s.db.QueryRowContext(ctx, portableSQL(`
		SELECT menu_title, menu_subtitle, comments, special_menu_image_url,
		       COALESCE(web_placement, 'inside_menus'), COALESCE(menu_public_active, 1),
		       COALESCE(completo, 0), created_at, modified_at
		FROM menus
		WHERE id = ? AND restaurant_id = ?
	`), menuID, restaurantID).Scan(&menuTitle, &menuSubtitleRaw, &commentsRaw, &specialImageURL, &webPlacementRaw, &menuPublicActiveIn, &completoInt, &createdAtRaw, &modifiedAtRaw)
	if err != nil {
		return publicMenuItemSpecial{}, err
	}
	return publicMenuItemSpecial{
		publicMenuSEO:       s.loadPublicMenuSEO(ctx, restaurantID, menuID),
		ID:                  menuID,
		MenuTitle:           menuTitle,
		MenuSubtitle:        anySliceToStringList(decodeJSONOrFallback(menuSubtitleRaw.String, []any{})),
		Comments:            anySliceToStringList(decodeJSONOrFallback(commentsRaw.String, []any{})),
		SpecialMenuImageURL: s.publicMenuMediaURL(ctx, restaurantID, specialImageURL.String),
		// Coordination id: special_menu_sections_v1
		SpecialMenuSections: s.loadPublicSpecialMenuSections(ctx, restaurantID, menuID),
		SpecialDate:         s.loadMenuSpecialDate(ctx, restaurantID, menuID),
		SpecialCta:          s.loadPublicSpecialMenuCta(ctx, restaurantID, menuID),
		// Coordination id: special_menu_visibility_v1
		WebPlacement:     normalizedWebPlacement(webPlacementRaw.String),
		MenuPublicActive: menuPublicActiveIn != 0,
		// Coordination id: special_menu_lastmod_v1
		CreatedAt:  createdAtRaw.String,
		ModifiedAt: modifiedAtRaw.String,
		// Coordination id: special_menu_completo_v1 - red "COMPLETO" ribbon over
		// every section of the special menu page.
		Completo: completoInt != 0,
	}, nil
}

func (s *Server) handleFullPublicMenuByID(w http.ResponseWriter, r *http.Request, restaurantID int, menuID int64, group bool) {
	ctx := r.Context()
	var menus []publicMenuItem
	var err error
	if group {
		menus, err = s.loadPublicGroupMenus(ctx, restaurantID, menuID)
	} else {
		menus, err = s.loadPublicMenuDetails(ctx, s.db, restaurantID, menuID, false)
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(menus) == 0) {
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Menu not found"})
		return
	}
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error fetching menu"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "menu": menus[0]})
}

type publicMenuReader interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

func scanPublicMenu(scanner interface{ Scan(...any) error }) (publicMenuItem, int, error) {
	var (
		menuID                  int64
		menuTitle               string
		priceRaw                sql.NullString
		activeInt               int
		menuTypeRaw             sql.NullInt64
		menuSubtitleRaw         sql.NullString
		showDishImagesInt       int
		showSectionTabsInt      int
		showMenuPreviewImageInt int
		menuPreviewPathRaw      sql.NullString
		entrantesRaw            sql.NullString
		principalesRaw          sql.NullString
		postreRaw               sql.NullString
		beverageRaw             sql.NullString
		commentsRaw             sql.NullString
		importantInfoRaw        sql.NullString
		minPartySize            int
		mainDishesLimitInt      int
		mainDishesLimitNum      int
		includedCoffeeInt       int
		specialImageURLRaw      sql.NullString
		legacySourceTable       sql.NullString
		createdAtRaw            sql.NullString
		modifiedAtRaw           sql.NullString
		webPlacementRaw         sql.NullString
		menuPublicActiveInt     int
		completoInt             int
		editorVersion           int
		sliderMode              string
		seo                     publicMenuSEO
	)
	err := scanner.Scan(menuSEOScanTargets(&seo,
		&menuID,
		&menuTitle,
		&priceRaw,
		&activeInt,
		&menuTypeRaw,
		&menuSubtitleRaw,
		&showDishImagesInt,
		&showSectionTabsInt,
		&showMenuPreviewImageInt,
		&menuPreviewPathRaw,
		&entrantesRaw,
		&principalesRaw,
		&postreRaw,
		&beverageRaw,
		&commentsRaw,
		&importantInfoRaw,
		&minPartySize,
		&mainDishesLimitInt,
		&mainDishesLimitNum,
		&includedCoffeeInt,
		&specialImageURLRaw,
		&legacySourceTable,
		&createdAtRaw,
		&modifiedAtRaw,
		&webPlacementRaw,
		&menuPublicActiveInt,
		&completoInt,
		&editorVersion,
		&sliderMode,
	)...)
	if err != nil {
		return publicMenuItem{}, 0, err
	}

	menuType := MenuTypeFromAny(menuTypeRaw)
	beverage := map[string]any{
		"type":             "no_incluida",
		"price_per_person": nil,
		"has_supplement":   false,
		"supplement_price": nil,
	}
	if decoded, ok := decodeJSONOrFallback(beverageRaw.String, beverage).(map[string]any); ok {
		beverage = decoded
	}

	price := strings.TrimSpace(priceRaw.String)
	if price == "" {
		price = "0"
	}

	principalesTitle := "Principal a elegir"
	principalesItems := []string{}
	if decoded, ok := decodeJSONOrFallback(principalesRaw.String, map[string]any{}).(map[string]any); ok {
		if title := strings.TrimSpace(anyToString(decoded["titulo_principales"])); title != "" {
			principalesTitle = title
		}
		principalesItems = anySliceToStringList(decoded["items"])
	}

	if minPartySize <= 0 {
		minPartySize = 1
	}
	if mainDishesLimitNum <= 0 {
		mainDishesLimitNum = 1
	}

	item := publicMenuItem{
		publicMenuSEO: seo,
		ID:            menuID,
		Slug:          buildPublicMenuSlug(menuTitle, menuID),
		MenuTitle:     menuTitle,
		MenuType:      menuType,
		MenuTypeName:  MenuTypeName(menuType),
		Price:         price,
		Active:        activeInt != 0,
		MenuSubtitle: anySliceToStringList(
			decodeJSONOrFallback(menuSubtitleRaw.String, []any{}),
		),
		ShowDishImages:  showDishImagesInt != 0,
		ShowSectionTabs: showSectionTabsInt != 0,
		Entrantes:       anySliceToStringList(decodeJSONOrFallback(entrantesRaw.String, []any{})),
		Principales: publicMenuPrincipales{
			TituloPrincipales: principalesTitle,
			Items:             principalesItems,
		},
		Postre: anySliceToStringList(decodeJSONOrFallback(postreRaw.String, []any{})),
		Settings: publicMenuSettings{
			IncludedCoffee:       includedCoffeeInt != 0,
			Beverage:             beverage,
			BeverageOptions:      []map[string]any{},
			Comments:             anySliceToStringList(decodeJSONOrFallback(commentsRaw.String, []any{})),
			ImportantInfo:        anySliceToStringList(decodeJSONOrFallback(importantInfoRaw.String, []any{})),
			MinPartySize:         minPartySize,
			MainDishesLimit:      mainDishesLimitInt != 0,
			MainDishesLimitCount: mainDishesLimitNum,
		},
		Sections:             []publicMenuSection{},
		ShowMenuPreviewImage: showMenuPreviewImageInt != 0,
		MenuPreviewImageURL:  menuPreviewPathRaw.String,
		SpecialMenuImageURL:  specialImageURLRaw.String,
		SpecialMenuSections:  []publicMenuSpecialSection{},
		WebPlacement:         normalizedWebPlacement(webPlacementRaw.String),
		MenuPublicActive:     menuPublicActiveInt != 0,
		Completo:             completoInt != 0,
		LegacySourceTable:    strings.ToUpper(strings.TrimSpace(legacySourceTable.String)),
		CreatedAt:            createdAtRaw.String,
		ModifiedAt:           modifiedAtRaw.String,
		SliderMode:           sliderMode,
		SliderImages:         []string{},
	}
	return item, editorVersion, nil
}

func (s *Server) loadPublicMenuDetails(ctx context.Context, q publicMenuReader, restaurantID int, menuID int64, groupOnly bool) ([]publicMenuItem, error) {
	where := activePublicMenuWhere() + ` AND COALESCE(menu_type, 1) NOT IN (2, 4, 6)`
	args := []any{restaurantID}
	if groupOnly {
		where = publicGroupMenuWhere
		args = append(args, MenuTypeClosedGroup, MenuTypeALaCarteGroup)
	}
	if menuID > 0 {
		where += ` AND id = ?`
		args = append(args, menuID)
	}
	rows, err := q.QueryContext(ctx, portableSQL(`
		SELECT id, menu_title, price, active, menu_type, menu_subtitle,
		       show_dish_images, show_section_tabs, show_menu_preview_image, menu_preview_image_path, entrantes, principales, postre, beverage, comments, important_info,
		       min_party_size, main_dishes_limit, main_dishes_limit_number, included_coffee,
		       special_menu_image_url, legacy_source_table, created_at, modified_at,
		       COALESCE(web_placement, 'inside_menus'), COALESCE(menu_public_active, 1), COALESCE(completo, 0),
		       editor_version, COALESCE(`+sqlFragment("slider_mode", "CAST(slider_mode AS text)")+`, 'default'), `+menuSEOSelect+`
		FROM menus WHERE `+where+` ORDER BY `+activePublicMenuOrderBy()), args...)
	if err != nil {
		return nil, fmt.Errorf("fetch public menus: %w", err)
	}

	menus := []publicMenuItem{}
	var ids []int64
	versions := make(map[int64]int)
	for rows.Next() {
		menu, version, err := scanPublicMenu(rows)
		if err != nil {
			rows.Close()
			return nil, fmt.Errorf("read public menus: %w", err)
		}
		menus = append(menus, menu)
		ids = append(ids, menu.ID)
		versions[menu.ID] = version
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read public menus: %w", err)
	}
	if len(menus) == 0 {
		return menus, nil
	}

	args = []any{restaurantID}
	for _, id := range ids {
		args = append(args, id)
	}
	menuFilter := `restaurant_id = ? AND menu_id IN (` + placeholderList(len(ids)) + `)`
	sectionByID := make(map[int64]*publicMenuSection)
	sectionMenuIDs := make(map[int64]int64)
	sectionsByMenu := make(map[int64][]*publicMenuSection)
	mirrors := make(map[int64]bool)
	sectionRows, err := q.QueryContext(ctx, portableSQL(`
		SELECT id, menu_id, title, COALESCE(display_title, ''), COALESCE(subtitle, ''), COALESCE(tab_label, ''),
		       section_kind, position, COALESCE(annotations_json, ''), `+sqlFragment("cta_json", "CAST(cta_json AS text)")+`, COALESCE(dessert_source, 'custom')
		FROM group_menu_sections_v2 WHERE `+menuFilter+`
		ORDER BY menu_id, position, id
	`), args...)
	if err != nil {
		return nil, fmt.Errorf("fetch menu sections: %w", err)
	}
	for sectionRows.Next() {
		var (
			sectionID      int64
			secMenuID      int64
			title          string
			displayTitle   string
			subtitle       string
			tabLabel       string
			sectionKind    string
			position       int
			annotationsRaw sql.NullString
			ctaRaw         sql.NullString
			dessertSource  string
		)
		if err := sectionRows.Scan(&sectionID, &secMenuID, &title, &displayTitle, &subtitle, &tabLabel, &sectionKind, &position, &annotationsRaw, &ctaRaw, &dessertSource); err != nil {
			sectionRows.Close()
			return nil, fmt.Errorf("read menu sections: %w", err)
		}
		if strings.TrimSpace(displayTitle) == "" {
			displayTitle = title
		}
		section := &publicMenuSection{
			ID:           sectionID,
			Title:        title,
			DisplayTitle: displayTitle,
			Subtitle:     subtitle,
			TabLabel:     tabLabel,
			Kind:         normalizeV2SectionKind(sectionKind),
			Position:     position,
			Cta:          publicMenuSectionCta(ctaRaw),
			Annotations:  normalizeV2SectionAnnotations(anySliceToStringList(decodeJSONOrFallback(annotationsRaw.String, []any{}))),
			Dishes:       []publicMenuDish{},
		}
		sectionsByMenu[secMenuID] = append(sectionsByMenu[secMenuID], section)
		sectionByID[sectionID] = section
		sectionMenuIDs[sectionID] = secMenuID
		if isGeneralDessertSection(sectionKind, dessertSource) {
			mirrors[sectionID] = true
		}
	}
	sectionRows.Close()
	if err := sectionRows.Err(); err != nil {
		return nil, fmt.Errorf("read menu sections: %w", err)
	}

	dishRows, err := q.QueryContext(ctx, portableSQL(`
		SELECT id, menu_id, section_id, title_snapshot, COALESCE(description_snapshot, ''), COALESCE(description_enabled, 1), `+sqlFragment("allergens_json", "CAST(allergens_json AS text)")+`, foto_path,
		       supplement_enabled, supplement_price, price, position
		FROM group_menu_section_dishes_v2
		WHERE `+menuFilter+` AND active = 1
		ORDER BY section_id, position, id
	`), args...)
	if err != nil {
		return nil, fmt.Errorf("fetch menu dishes: %w", err)
	}
	for dishRows.Next() {
		var (
			dishID             int64
			dishMenuID         int64
			sectionID          int64
			title              string
			description        string
			descriptionEnabled int
			allergensRaw       sql.NullString
			fotoPath           sql.NullString
			supplementInt      int
			supplementPrice    sql.NullFloat64
			priceRaw           sql.NullFloat64
			position           int
		)
		if err := dishRows.Scan(
			&dishID,
			&dishMenuID,
			&sectionID,
			&title,
			&description,
			&descriptionEnabled,
			&allergensRaw,
			&fotoPath,
			&supplementInt,
			&supplementPrice,
			&priceRaw,
			&position,
		); err != nil {
			dishRows.Close()
			return nil, fmt.Errorf("read menu dishes: %w", err)
		}

		section := sectionByID[sectionID]
		if section == nil || sectionMenuIDs[sectionID] != dishMenuID || mirrors[sectionID] {
			continue
		}

		dish := publicMenuDish{
			ID:                 dishID,
			Title:              strings.TrimSpace(title),
			Description:        publicMenuDescription(description, descriptionEnabled != 0),
			DescriptionEnabled: descriptionEnabled != 0,
			FotoURL:            fotoPath.String,
			Allergens:          anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{})),
			SupplementEnabled:  supplementInt != 0,
			SupplementPrice:    nil,
			Price:              nil,
			Position:           position,
		}
		if supplementPrice.Valid && dish.SupplementEnabled {
			value := supplementPrice.Float64
			dish.SupplementPrice = &value
		}
		if priceRaw.Valid {
			value := priceRaw.Float64
			dish.Price = &value
		}

		section.Dishes = append(section.Dishes, dish)
	}
	dishRows.Close()
	if err := dishRows.Err(); err != nil {
		return nil, fmt.Errorf("read menu dishes: %w", err)
	}

	if len(mirrors) > 0 {
		carta, err := loadPublicGeneralDessertDishes(ctx, q, restaurantID)
		if err != nil {
			return nil, fmt.Errorf("load general desserts: %w", err)
		}
		for id := range mirrors {
			sectionByID[id].Dishes = append(sectionByID[id].Dishes, carta...)
		}
	}
	menuIndex := make(map[int64]int, len(menus))
	for i := range menus {
		item := &menus[i]
		menuIndex[item.ID] = i
		sections := sectionsByMenu[item.ID]
		if groupOnly && (versions[item.ID] >= 2 || len(sections) > 0) {
			// The separately updated legacy arrays may still list removed dishes.
			item.Entrantes = []string{}
			item.Principales = publicMenuPrincipales{TituloPrincipales: "Principal a elegir", Items: []string{}}
			item.Postre = []string{}
			for _, section := range sections {
				item.Sections = append(item.Sections, *section)
				var titles *[]string
				switch section.Kind {
				case "entrantes":
					titles = &item.Entrantes
				case "principales":
					if item.Principales.TituloPrincipales == "Principal a elegir" && strings.TrimSpace(section.Title) != "" {
						item.Principales.TituloPrincipales = section.Title
					}
					titles = &item.Principales.Items
				case "postres":
					titles = &item.Postre
				default:
					continue
				}
				for _, dish := range section.Dishes {
					*titles = append(*titles, dish.Title)
				}
			}
		} else {
			hasAnyDish := false
			for _, section := range sections {
				item.Sections = append(item.Sections, *section)
				hasAnyDish = hasAnyDish || len(section.Dishes) > 0
			}
			if !hasAnyDish {
				item.Sections = buildFallbackPublicSections(*item)
			}
		}
	}

	if err := loadPublicMenuExtras(ctx, q, menus, menuIndex, args, menuFilter); err != nil {
		return nil, err
	}
	if err := enrichPublicMenuDetails(ctx, q, restaurantID, menus, groupOnly); err != nil {
		return nil, err
	}
	weekdays, err := queryPublicMenuWeekdays(ctx, q, restaurantID, ids)
	if err != nil {
		return nil, err
	}
	for i := range menus {
		if m := weekdays[menus[i].ID]; m != nil {
			menus[i].Weekdays = m
			menus[i].WeekdaysAvailable = botWeekdaysAvailable(m)
		}
	}
	if !groupOnly {
		for i := range menus {
			item := &menus[i]
			item.SpecialMenuSections = s.loadPublicSpecialMenuSections(ctx, restaurantID, item.ID)
			item.SpecialDate = s.loadMenuSpecialDate(ctx, restaurantID, item.ID)
			item.SpecialCta = s.loadPublicSpecialMenuCta(ctx, restaurantID, item.ID)
		}
		s.resolvePublicMenuMedia(ctx, restaurantID, menus)
	}
	return menus, ctx.Err()
}

func loadPublicMenuExtras(ctx context.Context, q publicMenuReader, menus []publicMenuItem, menuIndex map[int64]int, args []any, menuFilter string) error {
	rows, err := q.QueryContext(ctx, portableSQL(`
		SELECT m.id, o.name
		FROM (SELECT id, restaurant_id FROM menus WHERE restaurant_id = ? AND id IN (`+placeholderList(len(menus))+`)) m
		JOIN restaurant_beverage_options o ON o.restaurant_id = m.restaurant_id AND o.active = 1
		LEFT JOIN menu_beverage_options b ON b.restaurant_id = m.restaurant_id AND b.menu_id = m.id AND b.beverage_option_id = o.id
		WHERE COALESCE(b.selected, CASE WHEN o.slug IN ('agua', 'refrescos', 'cerveza-de-barril', 'vino') THEN 1 ELSE 0 END) <> 0
		ORDER BY m.id, o.is_custom, o.id
	`), args...)
	if err != nil {
		return fmt.Errorf("fetch menu beverage options: %w", err)
	}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			rows.Close()
			return fmt.Errorf("read menu beverage options: %w", err)
		}
		mi := menuIndex[id]
		menus[mi].Settings.BeverageOptions = append(menus[mi].Settings.BeverageOptions, map[string]any{"name": name})
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return fmt.Errorf("read menu beverage options: %w", err)
	}

	rows, err = q.QueryContext(ctx, portableSQL(`
		SELECT menu_id, image_path, is_default FROM menu_slider_images
		WHERE `+menuFilter+` ORDER BY menu_id, position, id
	`), args...)
	if err != nil {
		return fmt.Errorf("fetch menu slider images: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var path string
		var defaultImage int
		if err := rows.Scan(&id, &path, &defaultImage); err != nil {
			return fmt.Errorf("read menu slider images: %w", err)
		}
		menu := &menus[menuIndex[id]]
		switch menu.SliderMode {
		case "hidden":
			continue
		case "default":
			if defaultImage != 1 {
				continue
			}
		case "custom":
			if defaultImage != 0 {
				continue
			}
		}
		if path = strings.TrimSpace(path); path != "" {
			menu.SliderImages = append(menu.SliderImages, path)
		}
	}
	return rows.Err()
}

func (s *Server) resolvePublicMenuMedia(ctx context.Context, restaurantID int, menus []publicMenuItem) {
	for i := range menus {
		menu := &menus[i]
		menu.MenuPreviewImageURL = s.publicMenuMediaURL(ctx, restaurantID, menu.MenuPreviewImageURL)
		menu.SpecialMenuImageURL = s.publicMenuMediaURL(ctx, restaurantID, menu.SpecialMenuImageURL)
		for j := range menu.SliderImages {
			menu.SliderImages[j] = s.publicMenuMediaURL(ctx, restaurantID, menu.SliderImages[j])
		}
		for j := range menu.Sections {
			for k := range menu.Sections[j].Dishes {
				dish := &menu.Sections[j].Dishes[k]
				dish.FotoURL = s.publicMenuMediaURL(ctx, restaurantID, dish.FotoURL)
			}
		}
	}
}

// publicMenuSidebarItem is a minimal representation for the burger nav sidebar.
type publicMenuSidebarItem struct {
	publicMenuSEO
	ID        int64  `json:"id"`
	Slug      string `json:"slug"`
	MenuTitle string `json:"menu_title"`
	MenuType  int    `json:"menu_type"`
	// Coordination id: menu_type_numeric_v1 - legacy string kept for the
	// frontends that have not migrated yet.
	MenuTypeName string `json:"menu_type_name,omitempty"`
	Active       bool   `json:"active"`
	// Coordination id: special_menu_visibility_v1
	WebPlacement      string `json:"web_placement"`
	LegacySourceTable string `json:"legacy_source_table,omitempty"`
	// Coordination id: special_menu_completo_v1 - red "COMPLETO" ribbon in the
	// burger nav.
	Completo bool `json:"completo"`
}

// activePublicMenuOrderBy returns the same ORDER BY clause used across menu list endpoints.
func activePublicMenuOrderBy() string {
	return `CASE COALESCE(menu_type, 1)
		    WHEN 1 THEN 1
		    WHEN 3 THEN 2
		    WHEN 2 THEN 3
		    WHEN 4 THEN 4
		    WHEN 6 THEN 5
		    ELSE 9
		  END ASC,
		  modified_at DESC,
		  id DESC`
}

// activePublicMenuWhere returns the common WHERE clause for public active non-draft menus.
func activePublicMenuWhere() string {
	return `restaurant_id = ?
		  AND active = 1
		  AND is_draft = 0
		  AND COALESCE(menu_type, 1) IN (1,2,3,4,6)`
}

// activePublicMenuWhereAliased is activePublicMenuWhere for queries that join
// the menus table under an alias. Keeps the public-visibility criteria single-sourced.
func activePublicMenuWhereAliased(alias string) string {
	return alias + `.restaurant_id = ?
		  AND ` + alias + `.active = 1
		  AND ` + alias + `.is_draft = 0
		  AND COALESCE(` + alias + `.menu_type, 1) IN (1,2,3,4,6)`
}

// handlePublicMenuByRouteID handles GET /menus/{menuID}.
// It extracts the menuID from the chi URL param and delegates to handlePublicMenuByID.
func (s *Server) handlePublicMenuByRouteID(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}
	menuIDParam := chi.URLParam(r, "menuID")
	s.handlePublicMenuByID(w, r, restaurantID, menuIDParam)
}

// handlePublicMenusSidebar handles GET /menus/sidebar.
// Returns a lightweight list of active menus with only id, slug, menu_title, menu_type, active,
// plus page visibility flags for cafe/bebidas public pages.
func (s *Server) handlePublicMenusSidebar(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}

	scheduled := s.publicSpecialMenuPages(r.Context(), restaurantID)
	seoByMenuID := s.loadPublicMenuSEOMap(r.Context(), restaurantID)
	rows, err := s.db.QueryContext(r.Context(), portableSQL(`
		SELECT id, menu_title, COALESCE(menu_type, 1), COALESCE(legacy_source_table, ''),
		       COALESCE(web_placement, 'inside_menus'), COALESCE(menu_public_active, 1),
		       COALESCE(completo, 0)
		FROM menus
		WHERE `+activePublicMenuWhere()+`
		ORDER BY `+activePublicMenuOrderBy()),
		restaurantID,
	)
	if err != nil {
		// Not yet migrated schema (menu_type as legacy text, no web_placement /
		// menu_public_active / completo): read the base columns and let
		// MenuTypeFromAny + IsPublicMenuTypeCode filter in Go.
		log.Printf("menus_sidebar legacy_fallback restaurant=%d err=%v", restaurantID, err)
		rows, err = s.db.QueryContext(r.Context(), `
			SELECT id, menu_title, CAST(menu_type AS CHAR), COALESCE(legacy_source_table, ''), 'inside_menus', 1, 0
			FROM menus WHERE restaurant_id = ? AND active = 1 AND is_draft = 0 ORDER BY id`, restaurantID)
	}
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Error querying menus",
		})
		return
	}
	defer rows.Close()

	menus := make([]publicMenuSidebarItem, 0, 24)
	for rows.Next() {
		var (
			menuID            int64
			menuTitle         string
			menuTypeRaw       sql.NullString
			legacySourceTable string
			webPlacementRaw   string
			menuPublicActive  int
			completoInt       int
		)
		if err := rows.Scan(&menuID, &menuTitle, &menuTypeRaw, &legacySourceTable, &webPlacementRaw, &menuPublicActive, &completoInt); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error reading menus",
			})
			return
		}

		menuType := MenuTypeFromAny(menuTypeRaw)
		if !IsPublicMenuTypeCode(menuType) {
			continue
		}

		// Coordination id: special_menu_visibility_v1
		// Per-menu visibility: active=1 keeps the menu in the sidebar,
		// active=0 drops it. The web_placement decides where in the nav it
		// belongs; both are normalized before reaching the frontend.
		if menuPublicActive == 0 {
			continue
		}
		// Coordination id: special_menu_schedule_v1 - the nav links every page
		// that is visible today, with the title that page shows.
		slug := buildPublicMenuSlug(menuTitle, menuID)
		page, isScheduled := scheduled[menuID]
		if isScheduled && !page.visible() {
			continue
		}
		if page.State == specialMenuAlternative {
			menuTitle, completoInt = page.AltTitle, 0
		}

		menus = append(menus, publicMenuSidebarItem{
			publicMenuSEO:     seoByMenuID[menuID],
			ID:                menuID,
			Slug:              slug,
			MenuTitle:         menuTitle,
			MenuType:          menuType,
			MenuTypeName:      MenuTypeName(menuType),
			Active:            true, // All results are active due to WHERE clause
			WebPlacement:      normalizedWebPlacement(webPlacementRaw),
			LegacySourceTable: strings.ToUpper(strings.TrimSpace(legacySourceTable)),
			Completo:          completoInt != 0 || page.State == specialMenuFull,
		})
	}

	vis := s.getPageVisibility(r.Context(), restaurantID)

	visibleSections, err := s.loadPublicVisibleSections(r, restaurantID)
	if err != nil {
		// Sections are an optional extra of the nav: an unmigrated schema
		// (no group_menu_sections_v2) must not take the whole sidebar down.
		log.Printf("menus_sidebar visible_sections_unavailable restaurant=%d err=%v", restaurantID, err)
		visibleSections = []publicSidebarSection{}
	}

	logCheckpoint(r, "public_sidebar_sections_resolved",
		"visible_sections", strconv.Itoa(len(visibleSections)))

	sidebar := vis.payload()
	sidebar["count"] = len(menus)
	sidebar["menus"] = menus
	sidebar["visible_sections"] = visibleSections
	httpx.WriteJSON(w, http.StatusOK, sidebar)
}

// publicSidebarSection is a menu section the restaurant chose to surface in the
// public navigation, plus where it should appear.
// Coordination id: menu_section_public_placement_v1
type publicSidebarSection struct {
	ID           int64  `json:"id"`
	MenuID       int64  `json:"menu_id"`
	Title        string `json:"title"`
	Kind         string `json:"kind"`
	WebPlacement string `json:"web_placement"`
	Href         string `json:"href"`
}

// loadPublicVisibleSections returns sections flagged public_page_active that
// belong to an active, publicly visible menu.
func (s *Server) loadPublicVisibleSections(r *http.Request, restaurantID int) ([]publicSidebarSection, error) {
	scheduled := s.publicSpecialMenuPages(r.Context(), restaurantID)
	seoByMenuID := s.loadPublicMenuSEOMap(r.Context(), restaurantID)
	rows, err := s.db.QueryContext(r.Context(), portableSQL(`
		SELECT sec.id, sec.menu_id, sec.title, sec.section_kind,
		       COALESCE(sec.web_placement, 'inside_menus'), m.menu_title
		FROM group_menu_sections_v2 sec
		INNER JOIN menus m ON m.id = sec.menu_id AND m.restaurant_id = sec.restaurant_id
		WHERE sec.restaurant_id = ? AND COALESCE(sec.public_page_active, 0) = 1
		  AND `+activePublicMenuWhereAliased("m")+`
		ORDER BY sec.position ASC, sec.id ASC
	`), restaurantID, restaurantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]publicSidebarSection, 0, 8)
	for rows.Next() {
		var sec publicSidebarSection
		var menuTitle string
		if err := rows.Scan(&sec.ID, &sec.MenuID, &sec.Title, &sec.Kind, &sec.WebPlacement, &menuTitle); err != nil {
			return nil, err
		}
		if page, ok := scheduled[sec.MenuID]; ok && !page.offered() {
			continue
		}
		sec.Kind = normalizeV2SectionKind(sec.Kind)
		sec.WebPlacement = normalizeV2SectionWebPlacement(sec.WebPlacement)
		if slug := seoByMenuID[sec.MenuID].SEOSlug; slug != "" {
			sec.Href = fmt.Sprintf("/menu/%s#seccion-%d", slug, sec.ID)
		} else {
			sec.Href = fmt.Sprintf("/menu/%d/%s#seccion-%d", sec.MenuID, buildPublicMenuSlug(menuTitle, sec.MenuID), sec.ID)
		}
		out = append(out, sec)
	}
	return out, rows.Err()
}

// handlePublicMenusHome handles GET /menus/home.
// Returns a lightweight list of active menus for the homepage cards section.
func (s *Server) handlePublicMenusHome(w http.ResponseWriter, r *http.Request) {
	echoCorrelationID(w, r)
	logCheckpoint(r, "home_menus_request_received")
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusInternalServerError, "Restaurant not found")
		return
	}

	logCheckpoint(r, "home_menus_db_query_started", "restaurant_id", strconv.Itoa(restaurantID))
	scheduled := s.publicSpecialMenuPages(r.Context(), restaurantID)
	seoByMenuID := s.loadPublicMenuSEOMap(r.Context(), restaurantID)
	rows, err := s.db.QueryContext(r.Context(), portableSQL(`
		SELECT id, menu_title, menu_type, active, menu_subtitle,
		       show_menu_preview_image, menu_preview_image_path, COALESCE(completo, 0)
		FROM menus
		WHERE `+activePublicMenuWhere()+`
		ORDER BY `+activePublicMenuOrderBy()),
		restaurantID,
	)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
			"success": false,
			"message": "Error querying menus",
		})
		return
	}
	defer rows.Close()

	menus := make([]publicMenuItemHome, 0, 24)
	for rows.Next() {
		var (
			menuID                  int64
			menuTitle               string
			menuTypeRaw             sql.NullInt64
			activeInt               int
			menuSubtitleRaw         sql.NullString
			showMenuPreviewImageInt int
			menuPreviewPathRaw      sql.NullString
			completoInt             int
		)
		if err := rows.Scan(
			&menuID,
			&menuTitle,
			&menuTypeRaw,
			&activeInt,
			&menuSubtitleRaw,
			&showMenuPreviewImageInt,
			&menuPreviewPathRaw,
			&completoInt,
		); err != nil {
			httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{
				"success": false,
				"message": "Error reading menus",
			})
			return
		}

		menuType := MenuTypeFromAny(menuTypeRaw)
		if !IsPublicMenuTypeCode(menuType) {
			continue
		}
		page, isScheduled := scheduled[menuID]
		if isScheduled && !page.offered() {
			continue
		}

		menus = append(menus, publicMenuItemHome{
			publicMenuSEO:        seoByMenuID[menuID],
			ID:                   menuID,
			Slug:                 buildPublicMenuSlug(menuTitle, menuID),
			MenuTitle:            menuTitle,
			MenuType:             menuType,
			MenuTypeName:         MenuTypeName(menuType),
			Active:               activeInt != 0,
			MenuSubtitle:         anySliceToStringList(decodeJSONOrFallback(menuSubtitleRaw.String, []any{})),
			ShowMenuPreviewImage: showMenuPreviewImageInt != 0,
			MenuPreviewImageURL:  s.publicMenuMediaURL(r.Context(), restaurantID, menuPreviewPathRaw.String),
			Completo:             completoInt != 0 || page.State == specialMenuFull,
		})
	}

	s.enrichPublicHomeMenus(r.Context(), restaurantID, menus)
	logCheckpoint(r, "home_menus_db_query_completed", "menu_count", strconv.Itoa(len(menus)))

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"count":   len(menus),
		"menus":   menus,
	})
	logCheckpoint(r, "home_menus_response_sent", "menu_count", strconv.Itoa(len(menus)))
}
