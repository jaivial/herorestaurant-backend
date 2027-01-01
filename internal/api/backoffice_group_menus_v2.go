package api

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"path"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/lib/specialmenuimage"
	"preactvillacarmen/internal/sqldb"
)

type boV2Section struct {
	ID           int64  `json:"id"`
	Title        string `json:"title"`
	DisplayTitle string `json:"display_title"`
	Subtitle     string `json:"subtitle"`
	TabLabel     string `json:"tab_label"`
	Kind         string `json:"kind"`
	// Coordination id: dessert_section_source_v1 ("general" mirrors the general
	// desserts carta and is read-only; "custom" owns its own dish list).
	DessertSource    string   `json:"dessert_source"`
	Position         int      `json:"position"`
	Annotations      []string `json:"annotations"`
	PublicPageActive bool     `json:"public_page_active"`
	WebPlacement     string   `json:"web_placement"`
	// Coordination id: menu_section_cta_v1
	Cta    *menuSectionCta `json:"cta"`
	Dishes []boV2Dish      `json:"dishes"`
}

type boV2Dish struct {
	ID                 int64    `json:"id"`
	SectionID          int64    `json:"section_id"`
	CatalogDishID      *int64   `json:"catalog_dish_id,omitempty"`
	Title              string   `json:"title"`
	Description        string   `json:"description"`
	DescriptionEnabled bool     `json:"description_enabled"`
	Allergens          []string `json:"allergens"`
	SupplementEnabled  bool     `json:"supplement_enabled"`
	SupplementPrice    *float64 `json:"supplement_price"`
	Price              *float64 `json:"price"`
	Active             bool     `json:"active"`
	Position           int      `json:"position"`
	FotoURL            *string  `json:"foto_url,omitempty"`
	ImageURL           *string  `json:"image_url,omitempty"`
	AIRequestedImg     bool     `json:"ai_requested_img"`
	AIGeneratingImg    bool     `json:"ai_generating_img"`
	AIGeneratedImg     *string  `json:"ai_generated_img,omitempty"`
	// Coordination id: dessert_section_source_v1 - true when the dish is owned by
	// the general desserts carta, so the editor must not let the operator edit it.
	ReadOnly bool `json:"read_only,omitempty"`
}

func normalizeV2SectionKind(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	switch s {
	case "entrantes", "starter", "starters":
		return "entrantes"
	case "principales", "main", "mains":
		return "principales"
	case "postre", "postres", "dessert", "desserts":
		return "postres"
	case "arroces", "rice":
		return "arroces"
	case "bebidas", "beverages", "drinks":
		return "bebidas"
	default:
		return "custom"
	}
}

// normalizeV2SectionWebPlacement constrains where a publicly visible section is
// surfaced on the public site navigation.
// Coordination id: menu_section_public_placement_v1
// (backoffice -> DB group_menu_sections_v2.web_placement -> public REST -> preact nav)
func normalizeV2SectionWebPlacement(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "independent_section", "independent", "seccion_independiente":
		return "independent_section"
	default:
		return "inside_menus"
	}
}

func clampIntBound(v, min, max, def int) int {
	if v < min || v > max {
		return def
	}
	return v
}

func parseChiPositiveInt64(r *http.Request, key string) (int64, error) {
	raw := strings.TrimSpace(chi.URLParam(r, key))
	if raw == "" {
		return 0, errors.New("missing")
	}
	id, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("invalid")
	}
	return id, nil
}

func placeholderList(n int) string {
	if n <= 0 {
		return ""
	}
	parts := make([]string, n)
	for i := range parts {
		parts[i] = "?"
	}
	return strings.Join(parts, ",")
}

func anySliceToStringList(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, it := range x {
			s := strings.TrimSpace(anyToString(it))
			if s == "" {
				continue
			}
			out = append(out, s)
		}
		return out
	case nil:
		return []string{}
	default:
		return []string{}
	}
}

func normalizeV2SectionAnnotations(rows []string) []string {
	if len(rows) == 0 {
		return []string{}
	}
	out := make([]string, 0, len(rows))
	for _, row := range rows {
		line := strings.TrimSpace(row)
		if line == "" {
			continue
		}
		if len(line) > 280 {
			line = line[:280]
		}
		out = append(out, line)
		if len(out) >= 20 {
			break
		}
	}
	if len(out) == 0 {
		return []string{}
	}
	return out
}

func (s *Server) ensureBOMenuV2Belongs(restaurantID int, menuID int64) (bool, error) {
	var tmp int64
	err := s.db.QueryRow(portableSQL("SELECT id FROM menus WHERE id = ? AND restaurant_id = ? LIMIT 1"), menuID, restaurantID).Scan(&tmp)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, err
}

func (s *Server) handleBOGroupMenusV2List(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	includeDrafts := strings.TrimSpace(r.URL.Query().Get("includeDrafts")) == "1"

	where := "WHERE restaurant_id = ?"
	args := []any{a.ActiveRestaurantID}
	if !includeDrafts {
		where += " AND is_draft = 0"
	}

	// Composed: fixed text + fixed is_draft filter; portable, rebound once.
	rows, err := s.db.QueryContext(r.Context(), portableSQL(`
		SELECT id, menu_title, price, active, is_draft, menu_type, created_at, modified_at
		FROM menus
	`+where+`
		ORDER BY active DESC, modified_at DESC, id DESC
	`), args...)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando menus")
		return
	}
	defer rows.Close()

	out := make([]map[string]any, 0, 16)
	for rows.Next() {
		var (
			id         int64
			title      string
			price      string
			activeInt  int
			draftInt   int
			menuType   sql.NullInt64
			createdAt  sql.NullString
			modifiedAt sql.NullString
		)
		if err := rows.Scan(&id, &title, &price, &activeInt, &draftInt, &menuType, &createdAt, &modifiedAt); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo menus")
			return
		}
		out = append(out, map[string]any{
			"id":         id,
			"menu_title": title,
			"price":      price,
			"active":     activeInt != 0,
			"is_draft":   draftInt != 0,
			// Coordination id: menu_type_numeric_v1 - the API answers the
			// canonical numeric code; the legacy name is kept alongside so a
			// frontend not yet migrated keeps working.
			"menu_type":      MenuTypeFromAny(menuType),
			"menu_type_name": MenuTypeName(MenuTypeFromAny(menuType)),
			"created_at":     createdAt.String,
			"modified_at":    modifiedAt.String,
		})
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"count":   len(out),
		"menus":   out,
	})
}

func (s *Server) handleBOGroupMenusV2CreateDraft(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req struct {
		MenuType any `json:"menu_type"`
	}
	_ = json.NewDecoder(r.Body).Decode(&req)
	menuType := menuTypeWriteCode(req.MenuType)

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error creando borrador")
		return
	}
	defer tx.Rollback()

	menuSubtitle := mustJSON([]string{}, []any{})
	entrantes := mustJSON([]string{}, []any{})
	principales := mustJSON(map[string]any{"titulo_principales": "Principal a elegir", "items": []string{}}, map[string]any{})
	postre := mustJSON([]string{}, []any{})
	beverage := mustJSON(map[string]any{"type": "no_incluida", "price_per_person": nil, "has_supplement": false, "supplement_price": nil}, map[string]any{})
	comments := mustJSON([]string{}, []any{})
	importantInfo := mustJSON([]string{}, []any{})

	// Special menus should not be drafts by default
	isDraft := 1
	if menuType == MenuTypeSpecial {
		isDraft = 0
	}

	menuID, err := sqldb.InsertID(r.Context(), sqlDialect, tx, portableSQL(`
		INSERT INTO menus
			(restaurant_id, menu_title, price, included_coffee, active, menu_type, is_draft, editor_version,
			 menu_subtitle, entrantes, principales, postre, beverage, comments, important_info,
			 min_party_size, main_dishes_limit, main_dishes_limit_number)
		VALUES (?, ?, ?, ?, ?, ?, ?, 2, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`), "id",
		a.ActiveRestaurantID,
		"Nuevo menu",
		0,
		0,
		0,
		menuType,
		isDraft,
		menuSubtitle,
		entrantes,
		principales,
		postre,
		beverage,
		comments,
		importantInfo,
		8,
		0,
		1,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error creando menu borrador")
		return
	}

	defaultSections := []struct {
		Title string
		Kind  string
	}{
		{Title: "Entrantes", Kind: "entrantes"},
		{Title: "Principales", Kind: "principales"},
		{Title: "Postres", Kind: "postres"},
	}

	for i, sec := range defaultSections {
		if _, err := tx.ExecContext(r.Context(), portableSQL(`
			INSERT INTO group_menu_sections_v2 (restaurant_id, menu_id, title, section_kind, position)
			VALUES (?, ?, ?, ?, ?)
		`), a.ActiveRestaurantID, menuID, sec.Title, sec.Kind, i); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error creando secciones por defecto")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error creando borrador")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"menu_id": menuID,
	})
}

func (s *Server) ensureBOMenuV2SectionsFromSnapshot(ctx *http.Request, restaurantID int, menuID int64) error {
	var count int
	if err := s.db.QueryRowContext(ctx.Context(), portableSQL(`
		SELECT COUNT(*) FROM group_menu_sections_v2 WHERE restaurant_id = ? AND menu_id = ?
	`), restaurantID, menuID).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	var (
		entrantesRaw  sql.NullString
		principRaw    sql.NullString
		postreRaw     sql.NullString
		menuType      sql.NullInt64
		editorVersion int
	)
	if err := s.db.QueryRowContext(ctx.Context(), portableSQL(`
		SELECT entrantes, principales, postre, menu_type, editor_version
		FROM menus
		WHERE id = ? AND restaurant_id = ?
		LIMIT 1
	`), menuID, restaurantID).Scan(&entrantesRaw, &principRaw, &postreRaw, &menuType, &editorVersion); err != nil {
		return err
	}
	code := MenuTypeFromAny(menuType)
	if editorVersion >= 2 && (code == MenuTypeClosedGroup || code == MenuTypeALaCarteGroup) {
		return nil
	}

	entrantesList := anySliceToStringList(decodeJSONOrFallback(entrantesRaw.String, []any{}))
	postresList := anySliceToStringList(decodeJSONOrFallback(postreRaw.String, []any{}))

	principTitle := "Principal a elegir"
	principItems := []string{}
	if p, ok := decodeJSONOrFallback(principRaw.String, map[string]any{}).(map[string]any); ok {
		if t := strings.TrimSpace(anyToString(p["titulo_principales"])); t != "" {
			principTitle = t
		}
		principItems = anySliceToStringList(p["items"])
	}

	tx, err := s.db.BeginTx(ctx.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	insertSection := func(title string, kind string, pos int) (int64, error) {
		// Snapshot the legacy `title` into `display_title` so freshly created
		// sections from the legacy snapshot are immediately usable by preact.
		return sqldb.InsertID(ctx.Context(), sqlDialect, tx, portableSQL(`
			INSERT INTO group_menu_sections_v2 (restaurant_id, menu_id, title, display_title, section_kind, position)
			VALUES (?, ?, ?, ?, ?, ?)
		`), "id", restaurantID, menuID, title, title, kind, pos)
	}

	insertDish := func(sectionID int64, menuID int64, title string, pos int) error {
		title = strings.TrimSpace(title)
		if title == "" {
			return nil
		}
		_, err := tx.ExecContext(ctx.Context(), nativeSQL(`
			INSERT INTO group_menu_section_dishes_v2
				(restaurant_id, menu_id, section_id, title_snapshot, description_snapshot, allergens_json,
				 supplement_enabled, supplement_price, active, position)
			VALUES (?, ?, ?, ?, '', ?, 0, NULL, 1, ?)
		`, `
			INSERT INTO group_menu_section_dishes_v2
				(restaurant_id, menu_id, section_id, title_snapshot, description_snapshot, allergens_json,
				 supplement_enabled, supplement_price, active, position)
			VALUES (?, ?, ?, ?, '', CAST(? AS jsonb), 0, NULL, 1, ?)
		`), restaurantID, menuID, sectionID, title, mustJSON([]string{}, []any{}), pos)
		return err
	}

	sec1, err := insertSection("Entrantes", "entrantes", 0)
	if err != nil {
		return err
	}
	sec2, err := insertSection(principTitle, "principales", 1)
	if err != nil {
		return err
	}
	sec3, err := insertSection("Postres", "postres", 2)
	if err != nil {
		return err
	}

	for i, item := range entrantesList {
		if err := insertDish(sec1, menuID, item, i); err != nil {
			return err
		}
	}
	for i, item := range principItems {
		if err := insertDish(sec2, menuID, item, i); err != nil {
			return err
		}
	}
	for i, item := range postresList {
		if err := insertDish(sec3, menuID, item, i); err != nil {
			return err
		}
	}

	return tx.Commit()
}

func (s *Server) loadBOMenuV2SectionsWithDishes(r *http.Request, restaurantID int, menuID int64) ([]boV2Section, error) {
	rows, err := s.db.QueryContext(r.Context(), nativeSQL(`
		SELECT id, title, COALESCE(display_title, ''), COALESCE(subtitle, ''), COALESCE(tab_label, ''),
		       section_kind, COALESCE(dessert_source, 'custom'), position, COALESCE(annotations_json, ''),
		       COALESCE(public_page_active, 0), COALESCE(web_placement, 'inside_menus'), cta_json
		FROM group_menu_sections_v2
		WHERE restaurant_id = ? AND menu_id = ?
		ORDER BY position ASC, id ASC
	`, `
		SELECT id, title, COALESCE(display_title, ''), COALESCE(subtitle, ''), COALESCE(tab_label, ''),
		       section_kind, COALESCE(dessert_source, 'custom'), position, COALESCE(annotations_json, ''),
		       COALESCE(public_page_active, 0), COALESCE(web_placement, 'inside_menus'), CAST(cta_json AS text)
		FROM group_menu_sections_v2
		WHERE restaurant_id = ? AND menu_id = ?
		ORDER BY position ASC, id ASC
	`), restaurantID, menuID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sections := make([]boV2Section, 0, 8)
	sectionByID := map[int64]int{}
	for rows.Next() {
		var sec boV2Section
		var annotationsRaw sql.NullString
		var publicActive int
		var ctaRaw sql.NullString
		if err := rows.Scan(&sec.ID, &sec.Title, &sec.DisplayTitle, &sec.Subtitle, &sec.TabLabel, &sec.Kind, &sec.DessertSource, &sec.Position, &annotationsRaw, &publicActive, &sec.WebPlacement, &ctaRaw); err != nil {
			return nil, err
		}
		sec.Cta = decodeMenuSectionCta(ctaRaw)
		sec.Kind = normalizeV2SectionKind(sec.Kind)
		// Coordination id: dessert_section_source_v1
		sec.DessertSource = normalizeV2SectionDessertSource(sec.Kind, sec.DessertSource)
		sec.PublicPageActive = publicActive == 1
		sec.WebPlacement = normalizeV2SectionWebPlacement(sec.WebPlacement)
		sec.Annotations = normalizeV2SectionAnnotations(anySliceToStringList(decodeJSONOrFallback(annotationsRaw.String, []any{})))
		// Coordination id: comida_autosave_v1 — return explicit clears unchanged.
		sec.DisplayTitle = strings.TrimSpace(sec.DisplayTitle)
		sec.Subtitle = strings.TrimSpace(sec.Subtitle)
		sec.TabLabel = strings.TrimSpace(sec.TabLabel)
		sec.Dishes = []boV2Dish{}
		sectionByID[sec.ID] = len(sections)
		sections = append(sections, sec)
	}
	if len(sections) == 0 {
		return sections, nil
	}

	dRows, err := s.db.QueryContext(r.Context(), nativeSQL(`
		SELECT d.id, d.section_id, d.catalog_dish_id, d.title_snapshot,
		       -- '' tail keeps the scan non-NULL: legacy rows (e.g. the migrated
		       -- desserts) carry NULL in both the snapshot and the catalog.
		       COALESCE(NULLIF(TRIM(d.description_snapshot), ''), c.description, '') AS description_snapshot,
		       COALESCE(d.description_enabled, 1), d.allergens_json,
		       d.supplement_enabled, d.supplement_price, d.price, d.active, d.position, COALESCE(d.foto_path, ''),
		       COALESCE(d.ai_requested_img, 0), COALESCE(d.ai_generating_img, 0), d.ai_generated_img
		FROM group_menu_section_dishes_v2 d
		LEFT JOIN menu_dishes_catalog c ON c.id = d.catalog_dish_id
		WHERE d.restaurant_id = ? AND d.menu_id = ?
		ORDER BY d.section_id ASC, d.position ASC, d.id ASC
	`, `
		SELECT d.id, d.section_id, d.catalog_dish_id, d.title_snapshot,
		       -- '' tail keeps the scan non-NULL: legacy rows (e.g. the migrated
		       -- desserts) carry NULL in both the snapshot and the catalog.
		       COALESCE(NULLIF(TRIM(d.description_snapshot), ''), c.description, '') AS description_snapshot,
		       COALESCE(d.description_enabled, 1), CAST(d.allergens_json AS text),
		       d.supplement_enabled, d.supplement_price, d.price, d.active, d.position, COALESCE(d.foto_path, ''),
		       COALESCE(d.ai_requested_img, 0), COALESCE(d.ai_generating_img, 0), d.ai_generated_img
		FROM group_menu_section_dishes_v2 d
		LEFT JOIN menu_dishes_catalog c ON c.id = d.catalog_dish_id
		WHERE d.restaurant_id = ? AND d.menu_id = ?
		ORDER BY d.section_id ASC, d.position ASC, d.id ASC
	`), restaurantID, menuID)
	if err != nil {
		return nil, err
	}
	defer dRows.Close()

	for dRows.Next() {
		var (
			d               boV2Dish
			catalogID       sql.NullInt64
			allergensRaw    sql.NullString
			descEnabledInt  int
			suppPriceRaw    sql.NullFloat64
			priceRaw        sql.NullFloat64
			suppEnabledInt  int
			activeInt       int
			fotoPath        string
			aiRequestedInt  int
			aiGeneratingInt int
			aiGeneratedRaw  sql.NullString
		)
		if err := dRows.Scan(
			&d.ID,
			&d.SectionID,
			&catalogID,
			&d.Title,
			&d.Description,
			&descEnabledInt,
			&allergensRaw,
			&suppEnabledInt,
			&suppPriceRaw,
			&priceRaw,
			&activeInt,
			&d.Position,
			&fotoPath,
			&aiRequestedInt,
			&aiGeneratingInt,
			&aiGeneratedRaw,
		); err != nil {
			return nil, err
		}
		if catalogID.Valid {
			v := catalogID.Int64
			d.CatalogDishID = &v
		}
		d.Allergens = anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{}))
		d.DescriptionEnabled = descEnabledInt != 0
		d.SupplementEnabled = suppEnabledInt != 0
		if suppPriceRaw.Valid {
			p := suppPriceRaw.Float64
			d.SupplementPrice = &p
		}
		if priceRaw.Valid {
			p := priceRaw.Float64
			d.Price = &p
		}
		d.Active = activeInt != 0
		d.AIRequestedImg = aiRequestedInt != 0
		d.AIGeneratingImg = aiGeneratingInt != 0
		if aiGeneratedRaw.Valid {
			if v := strings.TrimSpace(aiGeneratedRaw.String); v != "" {
				d.AIGeneratedImg = &v
			}
		}
		if p := strings.TrimSpace(fotoPath); p != "" {
			url := s.bunnyPullURL(r.Context(), restaurantID, p)
			d.FotoURL = &url
			d.ImageURL = &url
		}

		idx, ok := sectionByID[d.SectionID]
		if !ok {
			continue
		}
		sections[idx].Dishes = append(sections[idx].Dishes, d)
	}

	// Coordination id: dessert_section_source_v1 - sections that read from the
	// general desserts carta show the carta's dishes instead of their own rows.
	if err := s.applyGeneralDessertMirrors(r, restaurantID, sections); err != nil {
		return nil, err
	}

	return sections, nil
}

func (s *Server) loadBOMenuV2SectionDishes(r *http.Request, restaurantID int, menuID int64, sectionID int64) ([]boV2Dish, error) {
	dRows, err := s.db.QueryContext(r.Context(), nativeSQL(`
		SELECT d.id, d.section_id, d.catalog_dish_id, d.title_snapshot,
		       -- '' tail keeps the scan non-NULL: legacy rows (e.g. the migrated
		       -- desserts) carry NULL in both the snapshot and the catalog.
		       COALESCE(NULLIF(TRIM(d.description_snapshot), ''), c.description, '') AS description_snapshot,
		       COALESCE(d.description_enabled, 1), d.allergens_json,
		       d.supplement_enabled, d.supplement_price, d.price, d.active, d.position, COALESCE(d.foto_path, ''),
		       COALESCE(d.ai_requested_img, 0), COALESCE(d.ai_generating_img, 0), d.ai_generated_img
		FROM group_menu_section_dishes_v2 d
		LEFT JOIN menu_dishes_catalog c ON c.id = d.catalog_dish_id
		WHERE d.restaurant_id = ? AND d.menu_id = ? AND d.section_id = ?
		ORDER BY d.position ASC, d.id ASC
	`, `
		SELECT d.id, d.section_id, d.catalog_dish_id, d.title_snapshot,
		       -- '' tail keeps the scan non-NULL: legacy rows (e.g. the migrated
		       -- desserts) carry NULL in both the snapshot and the catalog.
		       COALESCE(NULLIF(TRIM(d.description_snapshot), ''), c.description, '') AS description_snapshot,
		       COALESCE(d.description_enabled, 1), CAST(d.allergens_json AS text),
		       d.supplement_enabled, d.supplement_price, d.price, d.active, d.position, COALESCE(d.foto_path, ''),
		       COALESCE(d.ai_requested_img, 0), COALESCE(d.ai_generating_img, 0), d.ai_generated_img
		FROM group_menu_section_dishes_v2 d
		LEFT JOIN menu_dishes_catalog c ON c.id = d.catalog_dish_id
		WHERE d.restaurant_id = ? AND d.menu_id = ? AND d.section_id = ?
		ORDER BY d.position ASC, d.id ASC
	`), restaurantID, menuID, sectionID)
	if err != nil {
		return nil, err
	}
	defer dRows.Close()

	out := make([]boV2Dish, 0, 16)
	for dRows.Next() {
		var (
			d               boV2Dish
			catalogID       sql.NullInt64
			allergensRaw    sql.NullString
			descEnabledInt  int
			suppPriceRaw    sql.NullFloat64
			priceRaw        sql.NullFloat64
			suppEnabledInt  int
			activeInt       int
			fotoPath        string
			aiRequestedInt  int
			aiGeneratingInt int
			aiGeneratedRaw  sql.NullString
		)
		if err := dRows.Scan(
			&d.ID,
			&d.SectionID,
			&catalogID,
			&d.Title,
			&d.Description,
			&descEnabledInt,
			&allergensRaw,
			&suppEnabledInt,
			&suppPriceRaw,
			&priceRaw,
			&activeInt,
			&d.Position,
			&fotoPath,
			&aiRequestedInt,
			&aiGeneratingInt,
			&aiGeneratedRaw,
		); err != nil {
			return nil, err
		}
		if catalogID.Valid {
			v := catalogID.Int64
			d.CatalogDishID = &v
		}
		d.Allergens = anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{}))
		d.DescriptionEnabled = descEnabledInt != 0
		d.SupplementEnabled = suppEnabledInt != 0
		if suppPriceRaw.Valid {
			p := suppPriceRaw.Float64
			d.SupplementPrice = &p
		}
		if priceRaw.Valid {
			p := priceRaw.Float64
			d.Price = &p
		}
		d.Active = activeInt != 0
		d.AIRequestedImg = aiRequestedInt != 0
		d.AIGeneratingImg = aiGeneratingInt != 0
		if aiGeneratedRaw.Valid {
			if v := strings.TrimSpace(aiGeneratedRaw.String); v != "" {
				d.AIGeneratedImg = &v
			}
		}
		if p := strings.TrimSpace(fotoPath); p != "" {
			url := s.bunnyPullURL(r.Context(), restaurantID, p)
			d.FotoURL = &url
			d.ImageURL = &url
		}
		out = append(out, d)
	}
	return out, nil
}

// buildBOMenuV2AIImageTracker derives the AI image tracker from dishes already
// loaded as part of the sections (each boV2Dish carries ai_requested_img,
// ai_generating_img and ai_generated_img). It mirrors the shape returned by
// loadBOMenuV2AIImageTracker so callers can skip a second scan of the dishes
// table on menu loads. Items are sorted by DishID to keep the JSON contract
// byte-identical to the previous dedicated query (which ordered by id ASC).
func buildBOMenuV2AIImageTracker(sections []boV2Section) boV2AIImagesTracker {
	tracker := boV2AIImagesTracker{Items: make([]boV2AIImagesDishItem, 0, 16)}
	seen := make(map[int64]struct{}, 16)
	for _, sec := range sections {
		for _, d := range sec.Dishes {
			if _, ok := seen[d.ID]; ok {
				continue
			}
			seen[d.ID] = struct{}{}
			item := boV2AIImagesDishItem{
				DishID:         d.ID,
				AIRequested:    d.AIRequestedImg,
				AIGenerating:   d.AIGeneratingImg,
				AIGeneratedImg: d.AIGeneratedImg,
			}
			if item.AIRequested {
				tracker.TotalRequested++
			}
			if item.AIGenerating {
				tracker.TotalGenerating++
			}
			tracker.Items = append(tracker.Items, item)
		}
	}
	sort.Slice(tracker.Items, func(i, j int) bool {
		return tracker.Items[i].DishID < tracker.Items[j].DishID
	})
	return tracker
}

func (s *Server) loadBOMenuV2DishByID(r *http.Request, restaurantID int, menuID int64, sectionID int64, dishID int64) (boV2Dish, error) {
	var (
		d               boV2Dish
		catalogID       sql.NullInt64
		allergensRaw    sql.NullString
		descEnabledInt  int
		suppPriceRaw    sql.NullFloat64
		priceRaw        sql.NullFloat64
		suppEnabledInt  int
		activeInt       int
		fotoPath        string
		aiRequestedInt  int
		aiGeneratingInt int
		aiGeneratedRaw  sql.NullString
	)
	err := s.db.QueryRowContext(r.Context(), nativeSQL(`
		SELECT d.id, d.section_id, d.catalog_dish_id, d.title_snapshot,
		       -- '' tail keeps the scan non-NULL: legacy rows (e.g. the migrated
		       -- desserts) carry NULL in both the snapshot and the catalog.
		       COALESCE(NULLIF(TRIM(d.description_snapshot), ''), c.description, '') AS description_snapshot,
		       COALESCE(d.description_enabled, 1), d.allergens_json,
		       d.supplement_enabled, d.supplement_price, d.price, d.active, d.position, COALESCE(d.foto_path, ''),
		       COALESCE(d.ai_requested_img, 0), COALESCE(d.ai_generating_img, 0), d.ai_generated_img
		FROM group_menu_section_dishes_v2 d
		LEFT JOIN menu_dishes_catalog c ON c.id = d.catalog_dish_id
		WHERE d.id = ? AND d.section_id = ? AND d.menu_id = ? AND d.restaurant_id = ?
		LIMIT 1
	`, `
		SELECT d.id, d.section_id, d.catalog_dish_id, d.title_snapshot,
		       -- '' tail keeps the scan non-NULL: legacy rows (e.g. the migrated
		       -- desserts) carry NULL in both the snapshot and the catalog.
		       COALESCE(NULLIF(TRIM(d.description_snapshot), ''), c.description, '') AS description_snapshot,
		       COALESCE(d.description_enabled, 1), CAST(d.allergens_json AS text),
		       d.supplement_enabled, d.supplement_price, d.price, d.active, d.position, COALESCE(d.foto_path, ''),
		       COALESCE(d.ai_requested_img, 0), COALESCE(d.ai_generating_img, 0), d.ai_generated_img
		FROM group_menu_section_dishes_v2 d
		LEFT JOIN menu_dishes_catalog c ON c.id = d.catalog_dish_id
		WHERE d.id = ? AND d.section_id = ? AND d.menu_id = ? AND d.restaurant_id = ?
		LIMIT 1
	`), dishID, sectionID, menuID, restaurantID).Scan(
		&d.ID,
		&d.SectionID,
		&catalogID,
		&d.Title,
		&d.Description,
		&descEnabledInt,
		&allergensRaw,
		&suppEnabledInt,
		&suppPriceRaw,
		&priceRaw,
		&activeInt,
		&d.Position,
		&fotoPath,
		&aiRequestedInt,
		&aiGeneratingInt,
		&aiGeneratedRaw,
	)
	if err != nil {
		return boV2Dish{}, err
	}
	if catalogID.Valid {
		v := catalogID.Int64
		d.CatalogDishID = &v
	}
	d.Allergens = anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{}))
	d.DescriptionEnabled = descEnabledInt != 0
	d.SupplementEnabled = suppEnabledInt != 0
	if suppPriceRaw.Valid {
		v := suppPriceRaw.Float64
		d.SupplementPrice = &v
	}
	if priceRaw.Valid {
		v := priceRaw.Float64
		d.Price = &v
	}
	d.Active = activeInt != 0
	d.AIRequestedImg = aiRequestedInt != 0
	d.AIGeneratingImg = aiGeneratingInt != 0
	if aiGeneratedRaw.Valid {
		if v := strings.TrimSpace(aiGeneratedRaw.String); v != "" {
			d.AIGeneratedImg = &v
		}
	}
	if p := strings.TrimSpace(fotoPath); p != "" {
		url := s.bunnyPullURL(r.Context(), restaurantID, p)
		d.FotoURL = &url
		d.ImageURL = &url
	}
	return d, nil
}

func (s *Server) syncBOMenuV2LegacySnapshot(r *http.Request, restaurantID int, menuID int64) error {
	sections, err := s.loadBOMenuV2SectionsWithDishes(r, restaurantID, menuID)
	if err != nil {
		return err
	}

	entrantes := make([]string, 0, 16)
	postres := make([]string, 0, 16)
	principalesTitle := "Principal a elegir"
	principalesItems := make([]string, 0, 16)

	for _, sec := range sections {
		if strings.TrimSpace(sec.Title) != "" && sec.Kind == "principales" && principalesTitle == "Principal a elegir" {
			principalesTitle = strings.TrimSpace(sec.Title)
		}
		for _, d := range sec.Dishes {
			if !d.Active {
				continue
			}
			title := strings.TrimSpace(d.Title)
			if title == "" {
				continue
			}
			// Coordination id: menu_legacy_snapshot_skip_nonconventional_v1
			// The legacy men\u00fas row only models three conventional blocks
			// (entrantes / principales / postres). Any other section kind -- most
			// visibly "arroces", plus bebidas and custom sections -- used to fall
			// into `default` and got appended to `entrantes` as bare text, so every
			// save re-persisted the rice inside the starters array: duplicated text
			// that never gained allergens, supplement or dish id. Only the kind the
			// legacy column actually models may write into it; the rest stay owned by
			// their own group_menu_section_dishes_v2 rows and reach the public site
			// through the section list instead.
			switch sec.Kind {
			case "postres", "postre":
				postres = append(postres, title)
			case "principales":
				principalesItems = append(principalesItems, title)
			case "entrantes", "entrant", "starter", "starters":
				entrantes = append(entrantes, title)
			}
		}
	}

	principales := map[string]any{
		"titulo_principales": principalesTitle,
		"items":              principalesItems,
	}

	_, err = s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus
		SET entrantes = ?, principales = ?, postre = ?
		WHERE id = ? AND restaurant_id = ?
	`), mustJSON(entrantes, []any{}), mustJSON(principales, map[string]any{}), mustJSON(postres, []any{}), menuID, restaurantID)
	if err == nil {
		s.translateMenuConventionalArrays(r.Context(), restaurantID, menuID, entrantes, principalesTitle, principalesItems, postres)
	}
	return err
}

func (s *Server) handleBOGroupMenusV2Get(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	if err := s.ensureBOMenuV2SectionsFromSnapshot(r, a.ActiveRestaurantID, menuID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error inicializando secciones")
		return
	}

	var (
		title                      string
		price                      string
		activeInt                  int
		draftInt                   int
		menuType                   sql.NullInt64
		menuSubtitleRaw            sql.NullString
		showDishImagesInt          int
		showSectionTabsInt         int
		showMenuPreviewInt         int
		beverageRaw                sql.NullString
		commentsRaw                sql.NullString
		importantInfoRaw           sql.NullString
		minPartySize               int
		mainLimitInt               int
		mainLimitNumber            int
		includedCoffeeInt          int
		specialImageRaw            sql.NullString
		menuPreviewPathRaw         sql.NullString
		menuPreviewAIRequestedInt  int
		menuPreviewAIGeneratingInt int
		// Coordination id: special_menu_visibility_v1 - per-menu public visibility.
		webPlacementRaw     sql.NullString
		menuPublicActiveInt int
	)

	err = s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT menu_title, price, active, is_draft, menu_type, menu_subtitle, show_dish_images, show_section_tabs, show_menu_preview_image, beverage, comments, important_info,
		       min_party_size, main_dishes_limit, main_dishes_limit_number, included_coffee, special_menu_image_url,
		       menu_preview_image_path, menu_preview_ai_requested, menu_preview_ai_generating,
		       COALESCE(web_placement, 'inside_menus'), COALESCE(menu_public_active, 1)
		FROM menus
		WHERE id = ? AND restaurant_id = ?
		LIMIT 1
	`), menuID, a.ActiveRestaurantID).Scan(
		&title,
		&price,
		&activeInt,
		&draftInt,
		&menuType,
		&menuSubtitleRaw,
		&showDishImagesInt,
		&showSectionTabsInt,
		&showMenuPreviewInt,
		&beverageRaw,
		&commentsRaw,
		&importantInfoRaw,
		&minPartySize,
		&mainLimitInt,
		&mainLimitNumber,
		&includedCoffeeInt,
		&specialImageRaw,
		&menuPreviewPathRaw,
		&menuPreviewAIRequestedInt,
		&menuPreviewAIGeneratingInt,
		&webPlacementRaw,
		&menuPublicActiveInt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error cargando menu")
		return
	}

	sections, err := s.loadBOMenuV2SectionsWithDishes(r, a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error cargando secciones")
		return
	}
	// The AI tracker fields are already loaded as part of each dish above
	// (ai_requested_img / ai_generating_img / ai_generated_img). Derive the
	// tracker from those rows instead of re-scanning the dishes table, which
	// otherwise doubles the dishes read on every menu load.
	aiImages := buildBOMenuV2AIImageTracker(sections)
	menuPreviewURL := s.publicMenuMediaURL(r.Context(), a.ActiveRestaurantID, menuPreviewPathRaw.String)
	menuPreviewAIRequested := menuPreviewAIRequestedInt != 0
	menuPreviewAIGenerating := menuPreviewAIGeneratingInt != 0
	showMenuPreviewImage := showMenuPreviewInt != 0
	var menuPreviewAIGenerated any
	if strings.TrimSpace(menuPreviewURL) != "" {
		menuPreviewAIGenerated = menuPreviewURL
	}

	// Special menu image sections (title + image + position). Only meaningful
	// for a special-type menu but the endpoint stays generic.
	// Coordination id: special_menu_sections_v1
	specialSections, err := s.loadSpecialMenuSections(r.Context(), a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error cargando secciones del menu especial")
		return
	}

	// Coordination id: special_menu_group_booking_v1 - both toggles that make a
	// special menu bookable as a group menu.
	groupBookingFlags := s.loadSpecialMenuGroupBookingFlags(r.Context(), a.ActiveRestaurantID, menuID)

	// Coordination id: menu_editor_preview_open_v1 - the editor/preview split is
	// a per-(user, restaurant, menu) preference written over the socket, so this
	// hydration REST returns it for the requested menu id (any menu type).
	editorPreviewOpen := true
	if v, ok, err := s.getMenuUserPreference(r.Context(), a.User.ID, a.ActiveRestaurantID, menuID, boMenuEditorPreviewPrefKey); err == nil && ok {
		editorPreviewOpen = v != "0"
	}

	menuSEO := s.loadPublicMenuSEO(r.Context(), a.ActiveRestaurantID, menuID)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"menu": map[string]any{
			"id":                      menuID,
			"seo_slug":                menuSEO.SEOSlug,
			"seo_title":               menuSEO.SEOTitle,
			"seo_title_english":       menuSEO.SEOTitleEnglish,
			"seo_description":         menuSEO.SEODescription,
			"seo_description_english": menuSEO.SEODescriptionEnglish,
			"seo_h1":                  menuSEO.SEOH1,
			"seo_h1_english":          menuSEO.SEOH1English,
			"seo_intro":               menuSEO.SEOIntro,
			"seo_intro_english":       menuSEO.SEOIntroEnglish,
			"seo_faq":                 menuSEO.SEOFAQ,
			"seo_faq_english":         menuSEO.SEOFAQEnglish,
			// Coordination id: menu_local_intent_content_v1
			"local_intent_title":              menuSEO.LocalIntentTitle,
			"local_intent_title_english":      menuSEO.LocalIntentTitleEnglish,
			"local_intent_text":               menuSEO.LocalIntentText,
			"local_intent_text_english":       menuSEO.LocalIntentTextEnglish,
			"local_intent_conditions":         menuSEO.LocalIntentConditions,
			"local_intent_conditions_english": menuSEO.LocalIntentConditionsEnglish,
			"editor_preview_open":             editorPreviewOpen,
			// Coordination id: menu_reorder_settings_v1
			"reorder_settings": s.loadMenuReorderSettings(r.Context(), a.ActiveRestaurantID, menuID),
			"menu_title":       title,
			"price":            price,
			"active":           activeInt != 0,
			"is_draft":         draftInt != 0,
			// Coordination id: menu_type_numeric_v1
			"menu_type":               MenuTypeFromAny(menuType),
			"menu_type_name":          MenuTypeName(MenuTypeFromAny(menuType)),
			"menu_subtitle":           anySliceToStringList(decodeJSONOrFallback(menuSubtitleRaw.String, []any{})),
			"show_dish_images":        showDishImagesInt != 0,
			"show_section_tabs":       showSectionTabsInt != 0,
			"show_menu_preview_image": showMenuPreviewImage,
			// Coordination id: special_menu_visibility_v1
			"web_placement":      normalizedWebPlacement(webPlacementRaw.String),
			"menu_public_active": menuPublicActiveInt != 0,
			"settings": map[string]any{
				"included_coffee":          includedCoffeeInt != 0,
				"beverage":                 decodeJSONOrFallback(beverageRaw.String, map[string]any{"type": "no_incluida", "price_per_person": nil, "has_supplement": false, "supplement_price": nil}),
				"beverage_options":         s.menuBeverageOptionsPayload(r.Context(), a.ActiveRestaurantID, menuID),
				"comments":                 anySliceToStringList(decodeJSONOrFallback(commentsRaw.String, []any{})),
				"important_info":           anySliceToStringList(decodeJSONOrFallback(importantInfoRaw.String, []any{})),
				"min_party_size":           minPartySize,
				"main_dishes_limit":        mainLimitInt != 0,
				"main_dishes_limit_number": mainLimitNumber,
			},
			"sections":                   sections,
			"ai_images":                  aiImages,
			"special_menu_image_url":     s.publicMenuMediaURL(r.Context(), a.ActiveRestaurantID, specialImageRaw.String),
			"special_menu_sections":      specialSections,
			"special_date":               s.loadMenuSpecialDate(r.Context(), a.ActiveRestaurantID, menuID),
			"special_cta":                s.loadSpecialMenuCta(r.Context(), a.ActiveRestaurantID, menuID),
			"special_schedule":           s.loadSpecialMenuSchedulePayload(r.Context(), a.ActiveRestaurantID, menuID),
			"menu_preview_image_url":     menuPreviewURL,
			"menu_preview_ai_requested":  menuPreviewAIRequested,
			"menu_preview_ai_generating": menuPreviewAIGenerating,
			"ai_requested_img":           menuPreviewAIRequested,
			"ai_generating_img":          menuPreviewAIGenerating,
			"ai_generated_img":           menuPreviewAIGenerated,
			"menu_preview": map[string]any{
				"show_menu_preview_image":    showMenuPreviewImage,
				"menu_preview_image_url":     menuPreviewURL,
				"menu_preview_ai_requested":  menuPreviewAIRequested,
				"menu_preview_ai_generating": menuPreviewAIGenerating,
				"ai_requested_img":           menuPreviewAIRequested,
				"ai_generating_img":          menuPreviewAIGenerating,
				"ai_generated_img":           menuPreviewAIGenerated,
			},
			// Coordination id: special_menu_principales_v1
			"special_principales_enabled": groupBookingFlags.PrincipalesEnabled,
			// Coordination id: special_menu_group_booking_v1
			"special_group_menu_enabled":   groupBookingFlags.GroupMenuEnabled,
			"special_principales_required": groupBookingFlags.PrincipalesRequired,
		},
	})
}

func (s *Server) handleBOGroupMenusV2GetSectionDishes(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}

	// Verify section belongs to this menu and restaurant
	var sectionCount int
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*) FROM group_menu_sections_v2
		WHERE id = ? AND menu_id = ? AND restaurant_id = ?
	`), sectionID, menuID, a.ActiveRestaurantID).Scan(&sectionCount); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error verifying section")
		return
	}
	if sectionCount == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Section not found"})
		return
	}

	// Coordination id: dessert_section_source_v1 - a section that reads from the
	// general desserts carta serves the carta's dishes, flagged read-only.
	kind, source, _, err := s.loadSectionDessertSource(r.Context(), a.ActiveRestaurantID, menuID, sectionID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error verifying section")
		return
	}

	var dishes []boV2Dish
	if isGeneralDessertSection(kind, source) {
		dishes, err = s.boV2GeneralDessertDishes(r, a.ActiveRestaurantID, sectionID)
	} else {
		dishes, err = s.loadBOMenuV2SectionDishes(r, a.ActiveRestaurantID, menuID, sectionID)
	}
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error loading dishes")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"dishes":  dishes,
	})
}

func (s *Server) handleBOGroupMenusV2PatchBasics(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	var input map[string]any
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	var (
		currentTitle              string
		currentPrice              string
		currentActiveInt          int
		currentDraftInt           int
		currentType               sql.NullString
		currentMenuSubtitle       sql.NullString
		currentShowDishImagesInt  int
		currentShowSectionTabsInt int
		currentShowMenuPreviewInt int
		currentBeverage           sql.NullString
		currentComments           sql.NullString
		currentImportantInfo      sql.NullString
		currentMinParty           int
		currentMainLimitInt       int
		currentMainLimitNumber    int
		currentIncludedCoffeeInt  int
	)

	err = s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT menu_title, price, active, is_draft, menu_type, menu_subtitle, show_dish_images, show_section_tabs, show_menu_preview_image, beverage, comments, important_info,
		       min_party_size, main_dishes_limit, main_dishes_limit_number, included_coffee
		FROM menus
		WHERE id = ? AND restaurant_id = ?
		LIMIT 1
	`), menuID, a.ActiveRestaurantID).Scan(
		&currentTitle,
		&currentPrice,
		&currentActiveInt,
		&currentDraftInt,
		&currentType,
		&currentMenuSubtitle,
		&currentShowDishImagesInt,
		&currentShowSectionTabsInt,
		&currentShowMenuPreviewInt,
		&currentBeverage,
		&currentComments,
		&currentImportantInfo,
		&currentMinParty,
		&currentMainLimitInt,
		&currentMainLimitNumber,
		&currentIncludedCoffeeInt,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando menu")
		return
	}

	title := strings.TrimSpace(currentTitle)
	if v, ok := input["menu_title"]; ok {
		title = strings.TrimSpace(anyToString(v))
	}

	priceFloat, err := anyToFloat64(currentPrice)
	if err != nil {
		priceFloat = 0
	}
	if v, ok := input["price"]; ok {
		if parsed, err := anyToFloat64(v); err == nil {
			priceFloat = parsed
		}
	}
	if priceFloat < 0 {
		priceFloat = 0
	}

	active := currentActiveInt != 0
	if v, ok := input["active"]; ok {
		active = parseLooseBoolOrDefault(v, active)
	}

	isDraft := currentDraftInt != 0
	if v, ok := input["is_draft"]; ok {
		isDraft = parseLooseBoolOrDefault(v, isDraft)
	}

	// Coordination id: menu_type_numeric_v1 - the patch keeps the stored code
	// unless a usable menu_type arrives, accepting the numeric code or the
	// legacy string.
	menuType := menuTypeWriteCodeOr(currentType, MenuTypeClosedConventional)
	if v, ok := input["menu_type"]; ok {
		menuType = menuTypeWriteCode(v)
	}

	menuSubtitleJSON := currentMenuSubtitle.String
	if v, ok := input["menu_subtitle"]; ok {
		menuSubtitleJSON = mustJSON(anySliceToStringList(v), []any{})
	}

	showDishImages := currentShowDishImagesInt != 0
	if v, ok := input["show_dish_images"]; ok {
		showDishImages = parseLooseBoolOrDefault(v, showDishImages)
	}
	// Coordination id: menu_section_tabs_flag (backoffice -> DB -> public API)
	showSectionTabs := currentShowSectionTabsInt != 0
	if v, ok := input["show_section_tabs"]; ok {
		showSectionTabs = parseLooseBoolOrDefault(v, showSectionTabs)
	}
	showMenuPreviewImage := currentShowMenuPreviewInt != 0
	if v, ok := input["show_menu_preview_image"]; ok {
		showMenuPreviewImage = parseLooseBoolOrDefault(v, showMenuPreviewImage)
	}

	beverageJSON := currentBeverage.String
	if v, ok := input["beverage"]; ok {
		beverageJSON = mustJSON(v, map[string]any{"type": "no_incluida", "price_per_person": nil, "has_supplement": false, "supplement_price": nil})
	}

	commentsJSON := currentComments.String
	if v, ok := input["comments"]; ok {
		commentsJSON = mustJSON(anySliceToStringList(v), []any{})
	}

	importantInfoJSON := currentImportantInfo.String
	if v, ok := input["important_info"]; ok {
		importantInfoJSON = mustJSON(anySliceToStringList(v), []any{})
	}

	minParty := currentMinParty
	if v, ok := input["min_party_size"]; ok {
		if parsed, err := anyToInt(v); err == nil {
			minParty = parsed
		}
	}
	if minParty <= 0 {
		minParty = 1
	}

	mainLimit := currentMainLimitInt != 0
	if v, ok := input["main_dishes_limit"]; ok {
		mainLimit = parseLooseBoolOrDefault(v, mainLimit)
	}

	mainLimitNumber := currentMainLimitNumber
	if v, ok := input["main_dishes_limit_number"]; ok {
		if parsed, err := anyToInt(v); err == nil {
			mainLimitNumber = parsed
		}
	}
	if mainLimitNumber <= 0 {
		mainLimitNumber = 1
	}

	includedCoffee := currentIncludedCoffeeInt != 0
	if v, ok := input["included_coffee"]; ok {
		includedCoffee = parseLooseBoolOrDefault(v, includedCoffee)
	}

	_, err = s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus
			SET menu_title = ?,
			    price = ?,
			    active = ?,
			    is_draft = ?,
			    menu_type = ?,
			    menu_subtitle = ?,
			    show_dish_images = ?,
			    show_section_tabs = ?,
			    show_menu_preview_image = ?,
			    beverage = ?,
			    comments = ?,
			    important_info = ?,
			    min_party_size = ?,
			    main_dishes_limit = ?,
		    main_dishes_limit_number = ?,
		    included_coffee = ?,
		    editor_version = 2
		WHERE id = ? AND restaurant_id = ?
	`),
		title,
		priceFloat,
		boolToTinyint(active),
		boolToTinyint(isDraft),
		menuType,
		menuSubtitleJSON,
		boolToTinyint(showDishImages),
		boolToTinyint(showSectionTabs),
		boolToTinyint(showMenuPreviewImage),
		beverageJSON,
		commentsJSON,
		importantInfoJSON,
		minParty,
		boolToTinyint(mainLimit),
		mainLimitNumber,
		boolToTinyint(includedCoffee),
		menuID,
		a.ActiveRestaurantID,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando menu")
		return
	}

	subtitleArr := anySliceToStringList(decodeJSONOrFallback(menuSubtitleJSON, []any{}))
	commentsArr := anySliceToStringList(decodeJSONOrFallback(commentsJSON, []any{}))
	importantInfoArr := anySliceToStringList(decodeJSONOrFallback(importantInfoJSON, []any{}))
	s.translateMenuBasics(r.Context(), a.ActiveRestaurantID, menuID, title, subtitleArr, commentsArr, importantInfoArr)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBOGroupMenusV2PatchMenuType(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	// Coordination id: menu_type_numeric_v1 - accepts the numeric code or the
	// legacy string so a rolling deploy keeps working from either side.
	var req struct {
		MenuType any `json:"menu_type"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	menuTypeCode := MenuTypeFromAny(req.MenuType)
	if menuTypeCode == MenuTypeUnknown {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu type is required"})
		return
	}

	var existingID int64
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT id
		FROM menus
		WHERE id = ? AND restaurant_id = ?
		LIMIT 1
	`), menuID, a.ActiveRestaurantID).Scan(&existingID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando menu")
		return
	}

	if _, err := s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus
		SET menu_type = ?,
		    editor_version = 2
		WHERE id = ? AND restaurant_id = ?
	`), menuTypeCode, menuID, a.ActiveRestaurantID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando menu")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":        true,
		"menu_id":        menuID,
		"menu_type":      menuTypeCode,
		"menu_type_name": MenuTypeName(menuTypeCode),
	})
}

func (s *Server) handleBOGroupMenusV2PutSections(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	var req struct {
		Sections []struct {
			ID           int64  `json:"id"`
			Title        string `json:"title"`
			DisplayTitle string `json:"display_title"`
			Subtitle     string `json:"subtitle"`
			TabLabel     string `json:"tab_label"`
			Kind         string `json:"kind"`
			// Coordination id: dessert_section_source_v1 - pointer so an omitted
			// field means "keep the stored value" and never silently unlinks a mirror.
			DessertSource *string `json:"dessert_source"`
			Position      int     `json:"position"`
			Annotations   any     `json:"annotations"`
		} `json:"sections"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}
	if len(req.Sections) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "At least one section is required"})
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando secciones")
		return
	}
	defer tx.Rollback()

	var owns int
	if err := tx.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*) FROM menus WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID).Scan(&owns); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando secciones")
		return
	}
	if owns == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	existing := map[int64]bool{}
	// Coordination id: dessert_section_source_v1 - remember the stored source so a
	// payload that omits it keeps the section linked to the general carta.
	existingDessertSource := map[int64]string{}
	rows, err := tx.QueryContext(r.Context(), portableSQL(`
		SELECT id, COALESCE(dessert_source, 'custom') FROM group_menu_sections_v2 WHERE restaurant_id = ? AND menu_id = ?
	`), a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo secciones")
		return
	}
	for rows.Next() {
		var id int64
		var storedSource string
		if err := rows.Scan(&id, &storedSource); err != nil {
			rows.Close()
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo secciones")
			return
		}
		existing[id] = true
		existingDessertSource[id] = storedSource
	}
	rows.Close()

	type secTransl struct {
		ID          int64
		Title       string
		Annotations []string
	}
	translSecs := make([]secTransl, 0, len(req.Sections))

	keep := make([]int64, 0, len(req.Sections))
	for idx, sec := range req.Sections {
		// Coordination id: comida_autosave_v1 — explicit empty text remains empty.
		title := strings.TrimSpace(sec.Title)
		displayTitle := strings.TrimSpace(sec.DisplayTitle)
		if len(displayTitle) > 255 {
			displayTitle = displayTitle[:255]
		}
		subtitle := strings.TrimSpace(sec.Subtitle)
		if len(subtitle) > 500 {
			subtitle = subtitle[:500]
		}
		tabLabel := strings.TrimSpace(sec.TabLabel)
		if len(tabLabel) > 255 {
			tabLabel = tabLabel[:255]
		}
		kind := normalizeV2SectionKind(sec.Kind)
		// Coordination id: dessert_section_source_v1 - non-dessert kinds are pinned
		// back to "custom" by the normalizer, so only postres can mirror the carta.
		// An omitted field keeps whatever the row already stores.
		rawDessertSource := existingDessertSource[sec.ID]
		if sec.DessertSource != nil {
			rawDessertSource = *sec.DessertSource
		}
		dessertSource := normalizeV2SectionDessertSource(kind, rawDessertSource)
		position := idx
		annotations := normalizeV2SectionAnnotations(anySliceToStringList(sec.Annotations))
		annotationsProvided := sec.Annotations != nil
		annotationsJSON := mustJSON(annotations, []any{})

		if sec.ID > 0 && existing[sec.ID] {
			if annotationsProvided {
				if _, err := tx.ExecContext(r.Context(), portableSQL(`
					UPDATE group_menu_sections_v2
					SET title = ?, display_title = ?, subtitle = ?, tab_label = ?, section_kind = ?, dessert_source = ?, position = ?, annotations_json = ?
					WHERE id = ? AND restaurant_id = ? AND menu_id = ?
				`), title, displayTitle, subtitle, tabLabel, kind, dessertSource, position, annotationsJSON, sec.ID, a.ActiveRestaurantID, menuID); err != nil {
					httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando seccion")
					return
				}
			} else if _, err := tx.ExecContext(r.Context(), portableSQL(`
				UPDATE group_menu_sections_v2
				SET title = ?, display_title = ?, subtitle = ?, tab_label = ?, section_kind = ?, dessert_source = ?, position = ?
				WHERE id = ? AND restaurant_id = ? AND menu_id = ?
			`), title, displayTitle, subtitle, tabLabel, kind, dessertSource, position, sec.ID, a.ActiveRestaurantID, menuID); err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando seccion")
				return
			}
			keep = append(keep, sec.ID)
			translSecs = append(translSecs, secTransl{ID: sec.ID, Title: title, Annotations: annotations})
			continue
		}

		newID, err := sqldb.InsertID(r.Context(), sqlDialect, tx, portableSQL(`
			INSERT INTO group_menu_sections_v2 (restaurant_id, menu_id, title, display_title, subtitle, tab_label, section_kind, dessert_source, position, annotations_json)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`), "id", a.ActiveRestaurantID, menuID, title, displayTitle, subtitle, tabLabel, kind, dessertSource, position, annotationsJSON)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error creando seccion")
			return
		}
		keep = append(keep, newID)
		translSecs = append(translSecs, secTransl{ID: newID, Title: title, Annotations: annotations})
	}

	if len(keep) > 0 {
		args := make([]any, 0, 2+len(keep))
		args = append(args, a.ActiveRestaurantID, menuID)
		for _, id := range keep {
			args = append(args, id)
		}
		q := fmt.Sprintf(`
			DELETE FROM group_menu_sections_v2
			WHERE restaurant_id = ? AND menu_id = ? AND id NOT IN (%s)
		`, placeholderList(len(keep)))
		// Composed: fixed DELETE + one "?" per kept id; portable, rebound once.
		if _, err := tx.ExecContext(r.Context(), portableSQL(q), args...); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error limpiando secciones")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando secciones")
		return
	}

	if err := s.syncBOMenuV2LegacySnapshot(r, a.ActiveRestaurantID, menuID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error sincronizando snapshot")
		return
	}

	for _, sec := range translSecs {
		s.translateSection(r.Context(), a.ActiveRestaurantID, sec.ID, sec.Title, sec.Annotations)
	}

	sections, err := s.loadBOMenuV2SectionsWithDishes(r, a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error recargando secciones")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "sections": sections})
}

// handleBOGroupMenusV2PatchSectionVisibility updates the public-page toggle and
// the web placement of a single section.
// Coordination id: menu_section_public_placement_v1
func (s *Server) handleBOGroupMenusV2PatchSectionVisibility(w http.ResponseWriter, r *http.Request) {
	echoCorrelationID(w, r)

	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}

	var req struct {
		PublicPageActive *bool   `json:"public_page_active"`
		WebPlacement     *string `json:"web_placement"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid JSON"})
		return
	}

	logCheckpoint(r, "menu_section_visibility_request_received",
		"menu_id", strconv.FormatInt(menuID, 10),
		"section_id", strconv.FormatInt(sectionID, 10))

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error checking menu")
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	sets := make([]string, 0, 2)
	args := make([]any, 0, 5)
	if req.PublicPageActive != nil {
		sets = append(sets, "public_page_active = ?")
		args = append(args, boolToTinyint(*req.PublicPageActive))
	}
	placement := ""
	if req.WebPlacement != nil {
		placement = normalizeV2SectionWebPlacement(*req.WebPlacement)
		sets = append(sets, "web_placement = ?")
		args = append(args, placement)
	}
	if len(sets) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Nothing to update"})
		return
	}
	setArgs := append([]any{}, args...)
	args = append(args, sectionID, menuID, a.ActiveRestaurantID)
	// MySQL RowsAffected counts CHANGED rows (unchanged values -> 0 -> "Section
	// not found", source behaviour). PG counts matched rows, so its variant adds
	// an explicit IS DISTINCT FROM over the same SET columns (same order).
	changed := ""
	if sqlDialect == sqldb.Postgres {
		cols, vals := make([]string, 0, 2), make([]string, 0, 2)
		if req.PublicPageActive != nil {
			cols, vals = append(cols, "public_page_active"), append(vals, "CAST(? AS smallint)")
		}
		if req.WebPlacement != nil {
			cols, vals = append(cols, `web_placement COLLATE "C"`), append(vals, "CAST(? AS text)")
		}
		changed = " AND ROW(" + strings.Join(cols, ", ") + ") IS DISTINCT FROM ROW(" + strings.Join(vals, ", ") + ")"
		args = append(args, setArgs...)
	}

	res, err := s.db.ExecContext(r.Context(), portableSQL(fmt.Sprintf(`
		UPDATE group_menu_sections_v2 SET %s
		WHERE id = ? AND menu_id = ? AND restaurant_id = ?%s
	`, strings.Join(sets, ", "), changed)), args...)
	if err != nil {
		logCheckpoint(r, "menu_section_visibility_db_failed", "section_id", strconv.FormatInt(sectionID, 10))
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando visibilidad")
		return
	}
	if affected, _ := res.RowsAffected(); affected == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Section not found"})
		return
	}

	logCheckpoint(r, "menu_section_visibility_persisted",
		"section_id", strconv.FormatInt(sectionID, 10),
		"web_placement", placement)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

// handleBOGroupMenusV2DeleteSection removes a single section from a menu.
// Child dishes cascade via fk_group_menu_section_dishes_v2_section.
// Coordination id: menu_section_delete_v1 (backoffice modal -> DELETE -> DB -> public snapshot)
func (s *Server) handleBOGroupMenusV2DeleteSection(w http.ResponseWriter, r *http.Request) {
	echoCorrelationID(w, r)

	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}

	logCheckpoint(r, "menu_section_delete_request_received",
		"menu_id", strconv.FormatInt(menuID, 10),
		"section_id", strconv.FormatInt(sectionID, 10),
		"restaurant_id", strconv.Itoa(a.ActiveRestaurantID))

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error checking menu")
		return
	}
	if !owns {
		logCheckpoint(r, "menu_section_delete_menu_not_found", "menu_id", strconv.FormatInt(menuID, 10))
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	logCheckpoint(r, "menu_section_delete_db_started", "section_id", strconv.FormatInt(sectionID, 10))

	ctx := r.Context()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error eliminando seccion")
		return
	}
	defer tx.Rollback()
	// Mark the structured data authoritative before deleting it. This also
	// serializes concurrent section deletes on the same group menu.
	if _, err := tx.ExecContext(ctx, portableSQL(`
		UPDATE menus SET editor_version = 2 WHERE id = ? AND restaurant_id = ? AND menu_type IN (?, ?)
	`), menuID, a.ActiveRestaurantID, MenuTypeClosedGroup, MenuTypeALaCarteGroup); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error eliminando seccion")
		return
	}
	res, err := tx.ExecContext(ctx, portableSQL(`
		DELETE FROM group_menu_sections_v2 WHERE id = ? AND menu_id = ? AND restaurant_id = ?
	`), sectionID, menuID, a.ActiveRestaurantID)
	if err != nil {
		logCheckpoint(r, "menu_section_delete_db_failed", "section_id", strconv.FormatInt(sectionID, 10))
		httpx.WriteError(w, http.StatusInternalServerError, "Error eliminando seccion")
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		logCheckpoint(r, "menu_section_delete_not_found", "section_id", strconv.FormatInt(sectionID, 10))
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Section not found"})
		return
	}

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error eliminando seccion")
		return
	}

	if err := s.syncBOMenuV2LegacySnapshot(r, a.ActiveRestaurantID, menuID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error sincronizando snapshot")
		return
	}

	logCheckpoint(r, "menu_section_delete_persisted",
		"menu_id", strconv.FormatInt(menuID, 10),
		"section_id", strconv.FormatInt(sectionID, 10))

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "section_id": sectionID})
}

func (s *Server) handleBOGroupMenusV2PatchSectionAnnotations(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}

	var req struct {
		Annotations []string `json:"annotations"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	annotations := normalizeV2SectionAnnotations(req.Annotations)
	annotationsText := mustJSON(annotations, []any{})
	// changed-rows contract (RowsAffected==0 -> "Section not found"): PG adds
	// a byte-wise IS DISTINCT FROM (annotations_json is longtext).
	res, err := s.db.ExecContext(r.Context(), nativeSQL(`
		UPDATE group_menu_sections_v2
		SET annotations_json = ?
		WHERE id = ? AND menu_id = ? AND restaurant_id = ?
	`, `
		UPDATE group_menu_sections_v2
		SET annotations_json = $1
		WHERE id = $2 AND menu_id = $3 AND restaurant_id = $4
		  AND annotations_json COLLATE "C" IS DISTINCT FROM CAST($1 AS text)
	`), annotationsText, sectionID, menuID, a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando anotaciones")
		return
	}

	rows, _ := res.RowsAffected()
	if rows == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Section not found"})
		return
	}

	s.translateEntityFields(r.Context(), a.ActiveRestaurantID, entitySections, sectionID, flattenArrayFields("annotations", annotations))

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":     true,
		"section_id":  sectionID,
		"annotations": annotations,
		"menu_id":     menuID,
	})
}

// propagateSectionDishToCatalog applies the menu-edited dish fields to the shared
// catalog entry, so the general dish list (and other menus adding it later) pick
// up the change. Only runs when the operator chose "apply to the general ficha";
// the menu-scoped snapshot stays the default write target.
// Coordination id: menu_dish_apply_to_catalog_v1
func propagateSectionDishToCatalog(ctx context.Context, tx *sql.Tx, restaurantID int, catalogDishID *int64, title, description string, allergens []string, supplementEnabled bool, supplementPrice *float64) error {
	if catalogDishID == nil || *catalogDishID <= 0 {
		return nil
	}
	_, err := tx.ExecContext(ctx, nativeSQL(`
		UPDATE menu_dishes_catalog
		SET title = ?, description = ?, allergens_json = ?,
		    default_supplement_enabled = ?, default_supplement_price = ?
		WHERE id = ? AND restaurant_id = ?
	`, `
		UPDATE menu_dishes_catalog
		SET title = ?, description = ?, allergens_json = CAST(? AS jsonb),
		    default_supplement_enabled = ?, default_supplement_price = ?
		WHERE id = ? AND restaurant_id = ?
	`), title, description, mustJSON(allergens, []any{}), boolToTinyint(supplementEnabled), supplementPrice, *catalogDishID, restaurantID)
	return err
}

func (s *Server) handleBOGroupMenusV2PutSectionDishes(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}

	// Coordination id: dessert_section_source_v1 - a section mirroring the general
	// desserts carta is read-only; edits must go through /app/comida/postres.
	if s.guardGeneralDessertSection(w, r, a.ActiveRestaurantID, menuID, sectionID) {
		return
	}

	var req struct {
		Dishes []struct {
			ID                 int64    `json:"id"`
			CatalogDishID      *int64   `json:"catalog_dish_id"`
			Title              string   `json:"title"`
			Description        string   `json:"description"`
			DescriptionEnabled *bool    `json:"description_enabled"`
			Allergens          []string `json:"allergens"`
			SupplementEnabled  bool     `json:"supplement_enabled"`
			SupplementPrice    *float64 `json:"supplement_price"`
			Price              *float64 `json:"price"`
			Active             *bool    `json:"active"`
			ApplyToCatalog     bool     `json:"apply_to_catalog"`
		} `json:"dishes"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando platos")
		return
	}
	defer tx.Rollback()

	var sectionExists int
	if err := tx.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*)
		FROM group_menu_sections_v2
		WHERE id = ? AND menu_id = ? AND restaurant_id = ?
	`), sectionID, menuID, a.ActiveRestaurantID).Scan(&sectionExists); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error verificando seccion")
		return
	}
	if sectionExists == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Section not found"})
		return
	}

	type existingDishState struct {
		Title              string
		Active             bool
		Position           int
		DescriptionEnabled bool
	}
	existing := map[int64]existingDishState{}
	rows, err := tx.QueryContext(r.Context(), portableSQL(`
		SELECT id, title_snapshot, active, position, COALESCE(description_enabled, 1)
		FROM group_menu_section_dishes_v2
		WHERE section_id = ? AND menu_id = ? AND restaurant_id = ?
	`), sectionID, menuID, a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo platos")
		return
	}
	for rows.Next() {
		var (
			id       int64
			title    string
			active   int
			position int
			descEn   int
		)
		if err := rows.Scan(&id, &title, &active, &position, &descEn); err != nil {
			rows.Close()
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo platos")
			return
		}
		existing[id] = existingDishState{
			Title:              strings.TrimSpace(title),
			Active:             active != 0,
			Position:           position,
			DescriptionEnabled: descEn != 0,
		}
	}
	rows.Close()

	type dishTransl struct {
		ID          int64
		Title       string
		Description string
	}
	translDishes := make([]dishTransl, 0, len(req.Dishes))

	keep := make([]int64, 0, len(req.Dishes))
	keepSet := make(map[int64]struct{}, len(req.Dishes))
	needsLegacySync := false
	for idx, dish := range req.Dishes {
		// Coordination id: comida_autosave_v1 — clearing a title must not delete its row.
		title := strings.TrimSpace(dish.Title)
		description := strings.TrimSpace(dish.Description)
		descEnabled := dish.DescriptionEnabled == nil || *dish.DescriptionEnabled
		allergens := make([]string, 0, len(dish.Allergens))
		for _, aName := range dish.Allergens {
			aName = strings.TrimSpace(aName)
			if aName == "" {
				continue
			}
			allergens = append(allergens, aName)
		}
		active := true
		if dish.Active != nil {
			active = *dish.Active
		}
		position := idx

		if dish.ID > 0 {
			prev, ok := existing[dish.ID]
			if !ok {
				// Invalid/foreign id for this section: treat as new dish to avoid touching unrelated rows.
				dish.ID = 0
			} else {
				// Omitted description_enabled on update must not reset a persisted 0.
				if dish.DescriptionEnabled == nil {
					descEnabled = prev.DescriptionEnabled
				}
				if prev.Title != title || prev.Active != active || (active && prev.Position != position) {
					needsLegacySync = true
				}
			}
		}

		if dish.ID > 0 {
			_, err := tx.ExecContext(r.Context(), nativeSQL(`
				UPDATE group_menu_section_dishes_v2
				SET catalog_dish_id = ?,
				    title_snapshot = ?,
				    description_snapshot = ?,
				    description_enabled = ?,
				    allergens_json = ?,
				    supplement_enabled = ?,
				    supplement_price = ?,
				    price = ?,
				    active = ?,
				    position = ?
				WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
			`, `
				UPDATE group_menu_section_dishes_v2
				SET catalog_dish_id = ?,
				    title_snapshot = ?,
				    description_snapshot = ?,
				    description_enabled = ?,
				    allergens_json = CAST(? AS jsonb),
				    supplement_enabled = ?,
				    supplement_price = ?,
				    price = ?,
				    active = ?,
				    position = ?
				WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
			`),
				dish.CatalogDishID,
				title,
				description,
				boolToTinyint(descEnabled),
				mustJSON(allergens, []any{}),
				boolToTinyint(dish.SupplementEnabled),
				dish.SupplementPrice,
				dish.Price,
				boolToTinyint(active),
				position,
				dish.ID,
				sectionID,
				menuID,
				a.ActiveRestaurantID,
			)
			if err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando plato")
				return
			}
			keep = append(keep, dish.ID)
			keepSet[dish.ID] = struct{}{}
			translDishes = append(translDishes, dishTransl{ID: dish.ID, Title: title, Description: description})
			if dish.ApplyToCatalog {
				if err := propagateSectionDishToCatalog(r.Context(), tx, a.ActiveRestaurantID, dish.CatalogDishID, title, description, allergens, dish.SupplementEnabled, dish.SupplementPrice); err != nil {
					httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando la ficha general del plato")
					return
				}
			}
			continue
		}

		if active {
			needsLegacySync = true
		}
		newID, err := sqldb.InsertID(r.Context(), sqlDialect, tx, nativeSQL(`
			INSERT INTO group_menu_section_dishes_v2
				(restaurant_id, menu_id, section_id, catalog_dish_id, title_snapshot, description_snapshot,
				 description_enabled, allergens_json, supplement_enabled, supplement_price, price, active, position)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`, `
			INSERT INTO group_menu_section_dishes_v2
				(restaurant_id, menu_id, section_id, catalog_dish_id, title_snapshot, description_snapshot,
				 description_enabled, allergens_json, supplement_enabled, supplement_price, price, active, position)
			VALUES (?, ?, ?, ?, ?, ?, ?, CAST(? AS jsonb), ?, ?, ?, ?, ?)
		`), "id",
			a.ActiveRestaurantID,
			menuID,
			sectionID,
			dish.CatalogDishID,
			title,
			description,
			boolToTinyint(descEnabled),
			mustJSON(allergens, []any{}),
			boolToTinyint(dish.SupplementEnabled),
			dish.SupplementPrice,
			dish.Price,
			boolToTinyint(active),
			position,
		)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error creando plato")
			return
		}
		keep = append(keep, newID)
		keepSet[newID] = struct{}{}
		translDishes = append(translDishes, dishTransl{ID: newID, Title: title, Description: description})
		if dish.ApplyToCatalog {
			if err := propagateSectionDishToCatalog(r.Context(), tx, a.ActiveRestaurantID, dish.CatalogDishID, title, description, allergens, dish.SupplementEnabled, dish.SupplementPrice); err != nil {
				httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando la ficha general del plato")
				return
			}
		}
	}

	if len(keep) == 0 {
		for _, prev := range existing {
			if prev.Active {
				needsLegacySync = true
				break
			}
		}
		if _, err := tx.ExecContext(r.Context(), portableSQL(`
			DELETE FROM group_menu_section_dishes_v2
			WHERE section_id = ? AND menu_id = ? AND restaurant_id = ?
		`), sectionID, menuID, a.ActiveRestaurantID); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error limpiando platos")
			return
		}
	} else {
		for id, prev := range existing {
			if _, ok := keepSet[id]; ok {
				continue
			}
			if prev.Active {
				needsLegacySync = true
				break
			}
		}
		args := make([]any, 0, 3+len(keep))
		args = append(args, sectionID, menuID, a.ActiveRestaurantID)
		for _, id := range keep {
			args = append(args, id)
		}
		q := fmt.Sprintf(`
			DELETE FROM group_menu_section_dishes_v2
			WHERE section_id = ? AND menu_id = ? AND restaurant_id = ? AND id NOT IN (%s)
		`, placeholderList(len(keep)))
		// Composed: fixed DELETE + one "?" per kept dish id; portable, rebound once.
		if _, err := tx.ExecContext(r.Context(), portableSQL(q), args...); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error limpiando platos")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando platos")
		return
	}

	// Legacy snapshot only depends on active dish titles/order. Skip expensive sync for
	// description/supplement/catalog-only edits where legacy payload remains unchanged.
	if needsLegacySync {
		if err := s.syncBOMenuV2LegacySnapshot(r, a.ActiveRestaurantID, menuID); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error sincronizando snapshot")
			return
		}
	}

	for _, d := range translDishes {
		s.translateSectionDish(r.Context(), a.ActiveRestaurantID, d.ID, d.Title, d.Description)
	}

	dishes, err := s.loadBOMenuV2SectionDishes(r, a.ActiveRestaurantID, menuID, sectionID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error recargando platos")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "dishes": dishes})
}

func (s *Server) handleBOGroupMenusV2PatchSectionDish(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}
	dishID, err := parseChiPositiveInt64(r, "dishId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid dish id"})
		return
	}

	// Coordination id: dessert_section_source_v1 - a section mirroring the general
	// desserts carta is read-only; edits must go through /app/comida/postres.
	if s.guardGeneralDessertSection(w, r, a.ActiveRestaurantID, menuID, sectionID) {
		return
	}

	var input map[string]any
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando plato")
		return
	}
	defer tx.Rollback()

	var sectionExists int
	if err := tx.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*)
		FROM group_menu_sections_v2
		WHERE id = ? AND menu_id = ? AND restaurant_id = ?
	`), sectionID, menuID, a.ActiveRestaurantID).Scan(&sectionExists); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error verificando seccion")
		return
	}
	if sectionExists == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Section not found"})
		return
	}

	var (
		currentCatalogID   sql.NullInt64
		currentTitle       string
		currentDesc        string
		currentAllergens   sql.NullString
		currentSuppInt     int
		currentSuppPrice   sql.NullFloat64
		currentPrice       sql.NullFloat64
		currentActiveInt   int
		currentPosition    int
		currentDescEnabled int
	)
	err = tx.QueryRowContext(r.Context(), nativeSQL(`
		SELECT catalog_dish_id, title_snapshot, COALESCE(description_snapshot, ''), allergens_json,
		       supplement_enabled, supplement_price, price, active, position,
		       COALESCE(description_enabled, 1)
		FROM group_menu_section_dishes_v2
		WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
		LIMIT 1
	`, `
		SELECT catalog_dish_id, title_snapshot, COALESCE(description_snapshot, ''), CAST(allergens_json AS text),
		       supplement_enabled, supplement_price, price, active, position,
		       COALESCE(description_enabled, 1)
		FROM group_menu_section_dishes_v2
		WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
		LIMIT 1
	`), dishID, sectionID, menuID, a.ActiveRestaurantID).Scan(
		&currentCatalogID,
		&currentTitle,
		&currentDesc,
		&currentAllergens,
		&currentSuppInt,
		&currentSuppPrice,
		&currentPrice,
		&currentActiveInt,
		&currentPosition,
		&currentDescEnabled,
	)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Dish not found"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo plato")
		return
	}

	var catalogDishID *int64
	if currentCatalogID.Valid {
		v := currentCatalogID.Int64
		catalogDishID = &v
	}
	title := strings.TrimSpace(currentTitle)
	description := strings.TrimSpace(currentDesc)
	allergens := anySliceToStringList(decodeJSONOrFallback(currentAllergens.String, []any{}))
	supplementEnabled := currentSuppInt != 0
	var supplementPrice *float64
	if currentSuppPrice.Valid {
		v := currentSuppPrice.Float64
		supplementPrice = &v
	}
	var price *float64
	if currentPrice.Valid {
		v := currentPrice.Float64
		price = &v
	}
	active := currentActiveInt != 0

	if raw, ok := input["catalog_dish_id"]; ok {
		if raw == nil {
			catalogDishID = nil
		} else if parsed, err := anyToInt(raw); err == nil && parsed > 0 {
			v := int64(parsed)
			catalogDishID = &v
		}
	}
	if raw, ok := input["title"]; ok {
		title = strings.TrimSpace(anyToString(raw))
	}
	if raw, ok := input["description"]; ok {
		description = strings.TrimSpace(anyToString(raw))
	}
	if raw, ok := input["allergens"]; ok {
		allergens = anySliceToStringList(raw)
	}
	if raw, ok := input["supplement_enabled"]; ok {
		supplementEnabled = parseLooseBoolOrDefault(raw, supplementEnabled)
	}
	if raw, ok := input["supplement_price"]; ok {
		if raw == nil {
			supplementPrice = nil
		} else if parsed, err := anyToFloat64(raw); err == nil {
			v := parsed
			supplementPrice = &v
		}
	}
	if raw, ok := input["price"]; ok {
		if raw == nil {
			price = nil
		} else if parsed, err := anyToFloat64(raw); err == nil {
			v := parsed
			price = &v
		}
	}
	if raw, ok := input["active"]; ok {
		active = parseLooseBoolOrDefault(raw, active)
	}
	descriptionEnabled := currentDescEnabled != 0
	if raw, ok := input["description_enabled"]; ok {
		descriptionEnabled = parseLooseBoolOrDefault(raw, descriptionEnabled)
	}
	applyToCatalog := false
	if raw, ok := input["apply_to_catalog"]; ok {
		applyToCatalog = parseLooseBoolOrDefault(raw, false)
	}

	_, err = tx.ExecContext(r.Context(), nativeSQL(`
		UPDATE group_menu_section_dishes_v2
		SET catalog_dish_id = ?,
		    title_snapshot = ?,
		    description_snapshot = ?,
		    description_enabled = ?,
		    allergens_json = ?,
		    supplement_enabled = ?,
		    supplement_price = ?,
		    price = ?,
		    active = ?,
		    position = ?
		WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
	`, `
		UPDATE group_menu_section_dishes_v2
		SET catalog_dish_id = ?,
		    title_snapshot = ?,
		    description_snapshot = ?,
		    description_enabled = ?,
		    allergens_json = CAST(? AS jsonb),
		    supplement_enabled = ?,
		    supplement_price = ?,
		    price = ?,
		    active = ?,
		    position = ?
		WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
	`),
		catalogDishID,
		title,
		description,
		boolToTinyint(descriptionEnabled),
		mustJSON(allergens, []any{}),
		boolToTinyint(supplementEnabled),
		supplementPrice,
		price,
		boolToTinyint(active),
		currentPosition,
		dishID,
		sectionID,
		menuID,
		a.ActiveRestaurantID,
	)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando plato")
		return
	}

	if applyToCatalog {
		if err := propagateSectionDishToCatalog(r.Context(), tx, a.ActiveRestaurantID, catalogDishID, title, description, allergens, supplementEnabled, supplementPrice); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando la ficha general del plato")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando plato")
		return
	}

	needsLegacySync := (currentActiveInt != boolToTinyint(active)) || (currentActiveInt != 0 && active && strings.TrimSpace(currentTitle) != title)
	if needsLegacySync {
		if err := s.syncBOMenuV2LegacySnapshot(r, a.ActiveRestaurantID, menuID); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error sincronizando snapshot")
			return
		}
	}

	s.translateSectionDish(r.Context(), a.ActiveRestaurantID, dishID, title, description)

	// Coordination id: seo_item_routes_v1 - el plato sigue su ruta SEO sin
	// esperar al siguiente build del frontend.
	s.syncSeoItemRoutes(r.Context(), a.ActiveRestaurantID)

	d, err := s.loadBOMenuV2DishByID(r, a.ActiveRestaurantID, menuID, sectionID, dishID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Dish not found after update"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error recargando plato")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "dish": d})
}

func (s *Server) handleBODishesCatalogSearch(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	q := strings.TrimSpace(r.URL.Query().Get("q"))
	if q == "" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "items": []any{}})
		return
	}
	limit := 12
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil {
			limit = clampIntBound(v, 1, 40, 12)
		}
	}

	// PG: LOWER + byte LIKE (case-insensitive; utf8mb4_unicode_ci accent folding NOT replicated - CI search gap).
	qLike := "%" + q + "%"
	if sqlDialect == sqldb.Postgres {
		qLike = strings.ToLower(qLike)
	}
	gmArgs := []any{a.ActiveRestaurantID, qLike, qLike, limit}
	rows, err := s.db.QueryContext(r.Context(), nativeSQL(`
		SELECT ci.id, ci.nombre, ci.descripcion, ci.alergenos_json,
		       COALESCE(ci.suplemento, 0), COALESCE(ci.foto_url, ''),
		       COALESCE(ci.foto_path, ''), ci.updated_at
		FROM comida_items ci
		WHERE ci.restaurant_id = ?
		  AND ci.source_type = 'platos'
		  AND ci.active = 1
		  AND (ci.nombre LIKE ? OR COALESCE(ci.titulo, '') LIKE ?)
		ORDER BY ci.updated_at DESC, ci.id DESC
		LIMIT ?
	`, `
		SELECT ci.id, ci.nombre, ci.descripcion, CAST(ci.alergenos_json AS text),
		       COALESCE(ci.suplemento, 0), COALESCE(ci.foto_url, ''),
		       COALESCE(ci.foto_path, ''), ci.updated_at
		FROM comida_items ci
		WHERE ci.restaurant_id = ?
		  AND ci.source_type = 'platos'
		  AND ci.active = 1
		  AND (LOWER(ci.nombre) COLLATE "C" LIKE ? OR LOWER(COALESCE(ci.titulo, '')) COLLATE "C" LIKE ?)
		ORDER BY ci.updated_at DESC NULLS LAST, ci.id DESC
		LIMIT ?
	`), gmArgs...)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error buscando platos")
		return
	}
	defer rows.Close()

	items := make([]map[string]any, 0, limit)
	for rows.Next() {
		var (
			id           int64
			title        string
			description  sql.NullString
			allergensRaw sql.NullString
			supplement   float64
			fotoURL      string
			fotoPath     string
			updatedAt    sql.NullString
		)
		if err := rows.Scan(&id, &title, &description, &allergensRaw, &supplement, &fotoURL, &fotoPath, &updatedAt); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error leyendo platos")
			return
		}
		row := map[string]any{
			"id":                         id,
			"title":                      title,
			"description":                description.String,
			"allergens":                  anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{})),
			"default_supplement_enabled": supplement > 0,
			"default_supplement_price":   nil,
			"updated_at":                 updatedAt.String,
		}
		if supplement > 0 {
			row["default_supplement_price"] = supplement
		}
		if fotoURL != "" {
			row["foto_url"] = fotoURL
		} else if fotoPath != "" && s.bunnyConfigured(r.Context(), a.ActiveRestaurantID) {
			row["foto_url"] = s.bunnyPullURL(r.Context(), a.ActiveRestaurantID, fotoPath)
		}
		items = append(items, row)
	}
	rows.Close()

	// Coordination id: menu_dish_library_v1 - "Añadir desde biblioteca" searches
	// the whole restaurant: the comida platos above plus every dish already used
	// in any menu section, deduplicated by title. Menu rows get negative ids so
	// they never collide with comida_items ids.
	if strings.TrimSpace(r.URL.Query().Get("scope")) == "library" && len(items) < limit {
		seen := map[string]bool{}
		for _, it := range items {
			seen[strings.ToLower(strings.TrimSpace(fmt.Sprint(it["title"])))] = true
		}
		libRows, lerr := s.db.QueryContext(r.Context(), nativeSQL(`
			SELECT d.id, d.title_snapshot, COALESCE(d.description_snapshot, ''), d.allergens_json,
			       d.supplement_enabled, d.supplement_price, COALESCE(d.foto_path, '')
			FROM group_menu_section_dishes_v2 d
			WHERE d.restaurant_id = ? AND d.title_snapshot LIKE ?
			ORDER BY d.updated_at DESC, d.id DESC
			LIMIT 200
		`, `
			SELECT d.id, d.title_snapshot, COALESCE(d.description_snapshot, ''), CAST(d.allergens_json AS text),
			       d.supplement_enabled, d.supplement_price, COALESCE(d.foto_path, '')
			FROM group_menu_section_dishes_v2 d
			WHERE d.restaurant_id = ? AND LOWER(d.title_snapshot) COLLATE "C" LIKE ?
			ORDER BY d.updated_at DESC NULLS LAST, d.id DESC
			LIMIT 200
		`), a.ActiveRestaurantID, qLike)
		if lerr == nil {
			defer libRows.Close()
			for libRows.Next() && len(items) < limit {
				var (
					id           int64
					title        string
					description  string
					allergensRaw sql.NullString
					suppEnabled  int
					suppPrice    sql.NullFloat64
					fotoPath     string
				)
				if err := libRows.Scan(&id, &title, &description, &allergensRaw, &suppEnabled, &suppPrice, &fotoPath); err != nil {
					break
				}
				key := strings.ToLower(strings.TrimSpace(title))
				if key == "" || seen[key] {
					continue
				}
				seen[key] = true
				row := map[string]any{
					"id":                         -id,
					"source":                     "menu",
					"title":                      title,
					"description":                description,
					"allergens":                  anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{})),
					"default_supplement_enabled": suppEnabled != 0,
					"default_supplement_price":   nil,
				}
				if suppPrice.Valid {
					row["default_supplement_price"] = suppPrice.Float64
				}
				if fotoPath != "" && s.bunnyConfigured(r.Context(), a.ActiveRestaurantID) {
					row["foto_url"] = s.bunnyPullURL(r.Context(), a.ActiveRestaurantID, fotoPath)
				}
				items = append(items, row)
			}
		} else {
			log.Printf("menu_dish_library_search_failed restaurant=%d err=%v", a.ActiveRestaurantID, lerr)
		}
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "items": items})
}

func (s *Server) handleBODishesCatalogUpsert(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	var req struct {
		ID                       int64    `json:"id"`
		Title                    string   `json:"title"`
		Description              string   `json:"description"`
		Allergens                []string `json:"allergens"`
		DefaultSupplementEnabled bool     `json:"default_supplement_enabled"`
		DefaultSupplementPrice   *float64 `json:"default_supplement_price"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	req.Title = strings.TrimSpace(req.Title)
	if req.Title == "" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Dish title is required"})
		return
	}

	req.Description = strings.TrimSpace(req.Description)
	allergens := make([]string, 0, len(req.Allergens))
	for _, aName := range req.Allergens {
		aName = strings.TrimSpace(aName)
		if aName == "" {
			continue
		}
		allergens = append(allergens, aName)
	}

	var dishID int64
	if req.ID > 0 {
		res, err := s.db.ExecContext(r.Context(), nativeSQL(`
			UPDATE menu_dishes_catalog
			SET title = ?, description = ?, allergens_json = ?,
			    default_supplement_enabled = ?, default_supplement_price = ?
			WHERE id = ? AND restaurant_id = ?
		`, `
			UPDATE menu_dishes_catalog
			SET title = $1, description = $2, allergens_json = CAST($3 AS jsonb),
			    default_supplement_enabled = $4, default_supplement_price = $5
			WHERE id = $6 AND restaurant_id = $7
			  AND (title COLLATE "C", description COLLATE "C", allergens_json, default_supplement_enabled, default_supplement_price)
			      IS DISTINCT FROM (CAST($1 AS text), CAST($2 AS text), CAST($3 AS jsonb), CAST($4 AS smallint), CAST($5 AS numeric(10,2)))
		`), req.Title, req.Description, mustJSON(allergens, []any{}), boolToTinyint(req.DefaultSupplementEnabled), req.DefaultSupplementPrice, req.ID, a.ActiveRestaurantID)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando plato")
			return
		}
		affected, _ := res.RowsAffected()
		if affected == 0 {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Dish not found"})
			return
		}
		dishID = req.ID
	} else {
		newDishID, err := sqldb.InsertID(r.Context(), sqlDialect, s.db, nativeSQL(`
			INSERT INTO menu_dishes_catalog
				(restaurant_id, title, description, allergens_json, default_supplement_enabled, default_supplement_price)
			VALUES (?, ?, ?, ?, ?, ?)
		`, `
			INSERT INTO menu_dishes_catalog
				(restaurant_id, title, description, allergens_json, default_supplement_enabled, default_supplement_price)
			VALUES (?, ?, ?, CAST(? AS jsonb), ?, ?)
		`), "id", a.ActiveRestaurantID, req.Title, req.Description, mustJSON(allergens, []any{}), boolToTinyint(req.DefaultSupplementEnabled), req.DefaultSupplementPrice)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error creando plato")
			return
		}
		dishID = newDishID
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"dish": map[string]any{
			"id":                         dishID,
			"title":                      req.Title,
			"description":                req.Description,
			"allergens":                  allergens,
			"default_supplement_enabled": req.DefaultSupplementEnabled,
			"default_supplement_price":   req.DefaultSupplementPrice,
		},
	})
}

func (s *Server) handleBOGroupMenusV2Publish(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	// Get menu type to check if it's a special menu (which doesn't require sections/dishes)
	var menuType sql.NullInt64
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT menu_type FROM menus WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID).Scan(&menuType); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando menu")
		return
	}

	isSpecial := MenuTypeFromAny(menuType) == MenuTypeSpecial

	var (
		sections int
		dishes   int
	)
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*) FROM group_menu_sections_v2 WHERE restaurant_id = ? AND menu_id = ?
	`), a.ActiveRestaurantID, menuID).Scan(&sections); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error validando menu")
		return
	}
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*) FROM group_menu_section_dishes_v2 WHERE restaurant_id = ? AND menu_id = ? AND active = 1
	`), a.ActiveRestaurantID, menuID).Scan(&dishes); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error validando menu")
		return
	}

	// Special menus don't require sections or dishes (they only have an image)
	if !isSpecial {
		if sections == 0 {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Debe haber al menos una seccion"})
			return
		}
		if dishes == 0 {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Debes anadir al menos un plato"})
			return
		}
	}

	if _, err := s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus
		SET is_draft = 0, editor_version = 2
		WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error publicando menu")
		return
	}

	if err := s.syncBOMenuV2LegacySnapshot(r, a.ActiveRestaurantID, menuID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error sincronizando snapshot")
		return
	}

	// Coordination id: seo_item_routes_v1
	s.syncSeoItemRoutes(r.Context(), a.ActiveRestaurantID)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBOGroupMenusV2ToggleActive(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	var current int
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT active FROM menus WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID).Scan(&current); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
			return
		}
		httpx.WriteError(w, http.StatusInternalServerError, "Error consultando menu")
		return
	}

	next := 1
	if current != 0 {
		next = 0
	}

	if _, err := s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus SET active = ? WHERE id = ? AND restaurant_id = ?
	`), next, menuID, a.ActiveRestaurantID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error actualizando menu")
		return
	}

	// Coordination id: seo_item_routes_v1 - activar o desactivar un menu
	// cambia las rutas de sus platos.
	s.syncSeoItemRoutes(r.Context(), a.ActiveRestaurantID)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"active":  next != 0,
	})
}

func (s *Server) handleBOGroupMenusV2UploadSectionDishImage(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if !s.bunnyConfigured(r.Context(), a.ActiveRestaurantID) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image storage not configured"})
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	sectionID, err := parseChiPositiveInt64(r, "sectionId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid section id"})
		return
	}
	dishID, err := parseChiPositiveInt64(r, "dishId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid dish id"})
		return
	}

	var exists int
	if err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT COUNT(*)
		FROM group_menu_section_dishes_v2
		WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
	`), dishID, sectionID, menuID, a.ActiveRestaurantID).Scan(&exists); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error verificando plato")
		return
	}
	if exists == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Dish not found"})
		return
	}

	// Coordination id: dessert_section_source_v1 - never let an image land on a
	// dish that is really owned by the general desserts carta.
	if s.guardGeneralDessertSection(w, r, a.ActiveRestaurantID, menuID, sectionID) {
		return
	}

	const maxImageSize = 8 << 20
	if err := r.ParseMultipartForm(maxImageSize); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error parsing form"})
		return
	}

	file, _, err := r.FormFile("image")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "No image file provided"})
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxImageSize+1))
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error reading file"})
		return
	}
	if len(raw) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Empty file"})
		return
	}
	if len(raw) > maxImageSize {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image too large (max 8MB)"})
		return
	}

	contentType := http.DetectContentType(raw)
	allowedTypes := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/webp": true,
		"image/gif":  true,
	}
	if !allowedTypes[contentType] {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "File type not allowed"})
		return
	}

	ext := fileExtForContentType(contentType)
	pictureID := fmt.Sprintf("dish-%d-%d", dishID, time.Now().UnixMilli())
	objectPath := path.Join(
		strconv.Itoa(a.ActiveRestaurantID),
		"pictures",
		strconv.FormatInt(menuID, 10),
		pictureID+ext,
	)

	if err := s.bunnyPut(r.Context(), a.ActiveRestaurantID, objectPath, raw, contentType); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error uploading image: " + err.Error()})
		return
	}

	if _, err := s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE group_menu_section_dishes_v2
		SET foto_path = ?
		WHERE id = ? AND section_id = ? AND menu_id = ? AND restaurant_id = ?
	`), objectPath, dishID, sectionID, menuID, a.ActiveRestaurantID); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error guardando imagen")
		return
	}

	dish, err := s.loadBOMenuV2DishByID(r, a.ActiveRestaurantID, menuID, sectionID, dishID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error recargando plato")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"dish":    dish,
	})
}

func (s *Server) handleBOGroupMenusV2UploadMenuPreviewImage(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if !s.bunnyConfigured(r.Context(), a.ActiveRestaurantID) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image storage not configured"})
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error checking menu")
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	const maxImageSize = 8 << 20
	if err := r.ParseMultipartForm(maxImageSize); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error parsing form"})
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "No image file provided"})
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxImageSize+1))
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error reading file"})
		return
	}
	if len(raw) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Empty file"})
		return
	}
	if len(raw) > maxImageSize {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image too large (max 8MB)"})
		return
	}

	contentType := strings.ToLower(strings.TrimSpace(http.DetectContentType(raw)))
	allowedTypes := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/webp": true,
		"image/gif":  true,
	}
	if !allowedTypes[contentType] {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "File type not allowed"})
		return
	}

	normalizedWebP, err := specialmenuimage.NormalizeToWebP(
		r.Context(),
		raw,
		header.Filename,
		header.Header.Get("Content-Type"),
	)
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error processing image: " + err.Error()})
		return
	}

	imageID := fmt.Sprintf("preview-%d", time.Now().UnixMilli())
	objectPath := path.Join(
		strconv.Itoa(a.ActiveRestaurantID),
		"pictures",
		"menupreviewpictures",
		strconv.FormatInt(menuID, 10),
		imageID+".webp",
	)

	if err := s.bunnyPut(r.Context(), a.ActiveRestaurantID, objectPath, normalizedWebP, "image/webp"); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error uploading image: " + err.Error()})
		return
	}

	_, err = s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus
		SET show_menu_preview_image = 1,
		    menu_preview_image_path = ?,
		    menu_preview_ai_requested = 0,
		    menu_preview_ai_generating = 0
		WHERE id = ? AND restaurant_id = ?
	`), objectPath, menuID, a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error saving preview image")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":  true,
		"imageUrl": s.publicMenuMediaURL(r.Context(), a.ActiveRestaurantID, objectPath),
	})
}

func (s *Server) handleBOGroupMenusV2Delete(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	res, err := s.db.ExecContext(r.Context(), portableSQL(`
		DELETE FROM menus WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error eliminando menu")
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBOSpecialMenuImageUpload(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	// Parse multipart form
	if err := r.ParseMultipartForm(10 << 20); err != nil { // 10MB max
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error parsing form"})
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "No image file provided"})
		return
	}
	defer file.Close()

	// Read file content
	imgData, err := io.ReadAll(file)
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error reading file"})
		return
	}

	imageURL, err := s.saveSpecialMenuImage(r.Context(), a.ActiveRestaurantID, menuID, imgData, header.Filename, header.Header.Get("Content-Type"))
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": err.Error()})
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "imageUrl": imageURL, "filename": header.Filename})
}

// saveSpecialMenuImage stores the main image of a special-type menu and points
// the menu at it. Shared by the upload route and the media ops of the bot and
// Forky (forky_bot_special_full_v1).
func (s *Server) saveSpecialMenuImage(ctx context.Context, rid int, menuID int64, imgData []byte, filename, contentType string) (string, error) {
	// Check menu exists, belongs to restaurant and is a special menu.
	var menuType sql.NullInt64
	if err := s.db.QueryRowContext(ctx, portableSQL(`SELECT menu_type FROM menus WHERE id = ? AND restaurant_id = ?`), menuID, rid).Scan(&menuType); err != nil {
		return "", errors.New("Menu not found")
	}
	if MenuTypeFromAny(menuType) != MenuTypeSpecial {
		return "", errors.New("Menu is not a special menu")
	}

	normalizedWebP, err := specialmenuimage.NormalizeToWebP(ctx, imgData, filename, contentType)
	if err != nil {
		return "", errors.New("Error processing file: " + err.Error())
	}

	// Generate object path: {restaurant_id}/pictures/menus_especiales/{menu_id}-{millis}.webp
	// The timestamped object name keeps every upload at a fresh URL: rewriting a
	// fixed path would keep serving the previously cached image (the same image
	// URL reused by another data override).
	objectPath := path.Join(
		strconv.Itoa(rid),
		"pictures",
		"menus_especiales",
		fmt.Sprintf("%d-%d.webp", menuID, time.Now().UnixMilli()),
	)

	// Upload normalized WEBP to BunnyCDN.
	if err := s.bunnyPut(ctx, rid, objectPath, normalizedWebP, "image/webp"); err != nil {
		return "", errors.New("Error uploading file: " + err.Error())
	}

	// Update menu record with image URL
	imageURL := s.bunnyPullURL(ctx, rid, objectPath)
	if _, err := s.db.ExecContext(ctx, portableSQL(`UPDATE menus SET special_menu_image_url = ? WHERE id = ? AND restaurant_id = ?`), imageURL, menuID, rid); err != nil {
		return "", errors.New("Error saving image URL")
	}
	return imageURL, nil
}

type boV2MenuSliderImage struct {
	ID        int64  `json:"id"`
	ImageURL  string `json:"image_url"`
	Position  int    `json:"position"`
	IsDefault bool   `json:"is_default"`
	CreatedAt string `json:"created_at"`
}

type boV2MenuSlider struct {
	ShowSlider   bool                  `json:"show_slider"`
	Mode         string                `json:"mode"`
	AIEnabled    bool                  `json:"ai_enabled"`
	AIGenerating int                   `json:"ai_generating"`
	Images       []boV2MenuSliderImage `json:"images"`
}

// boAIImageFeatureKey gates the AI image advisor behind a recurring subscription
// feature (mirrors boPremiumWhatsAppFeatureKey). Checked via hasActiveRecurringFeature.
const boAIImageFeatureKey = "ai_image_pack"

var boValidSliderModes = map[string]bool{
	"default": true, "custom": true, "both": true, "hidden": true,
}

// sliderImageURL prefixes bunny paths but leaves already-absolute (default) URLs.
func (s *Server) sliderImageURL(ctx context.Context, restaurantID int, path string) string {
	if strings.HasPrefix(path, "http://") || strings.HasPrefix(path, "https://") {
		return path
	}
	return s.bunnyPullURL(ctx, restaurantID, path)
}

const boGroupMenuV2SliderAIPrompt = "Create an elegant wide-angle restaurant ambiance or table setting photoshoot. Focus on the warm, inviting atmosphere, table arrangement, lighting, and overall dining experience. The dish or food should be visible but as part of the broader scene rather than the main subject. Frame in 16:9 aspect ratio with generous horizontal space to convey the venue's charm and character. Use high-end natural lighting, rich warm tones, sharp focus, and make the setting look sophisticated and welcoming for a restaurant menu."

func (s *Server) handleBOGroupMenusV2GetSlider(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error checking menu")
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	var showSliderInt int
	var sliderMode string
	var sliderAIGenerating int
	err = s.db.QueryRowContext(r.Context(), nativeSQL(`
		SELECT COALESCE(show_menu_slider, 0), COALESCE(slider_mode, 'default'), COALESCE(slider_ai_generating, 0) FROM menus WHERE id = ? AND restaurant_id = ? LIMIT 1
	`, `
		SELECT COALESCE(show_menu_slider, 0), COALESCE(CAST(slider_mode AS text), 'default'), COALESCE(slider_ai_generating, 0) FROM menus WHERE id = ? AND restaurant_id = ? LIMIT 1
	`), menuID, a.ActiveRestaurantID).Scan(&showSliderInt, &sliderMode, &sliderAIGenerating)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error loading slider state")
		return
	}

	rows, err := s.db.QueryContext(r.Context(), portableSQL(`
		SELECT id, image_path, position, COALESCE(is_default, 0), created_at
		FROM menu_slider_images
		WHERE restaurant_id = ? AND menu_id = ?
		ORDER BY position ASC, id ASC
	`), a.ActiveRestaurantID, menuID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error loading slider images")
		return
	}
	defer rows.Close()

	images := make([]boV2MenuSliderImage, 0, 8)
	for rows.Next() {
		var img boV2MenuSliderImage
		var isDefaultInt int
		var createdAt sql.NullTime
		if err := rows.Scan(&img.ID, &img.ImageURL, &img.Position, &isDefaultInt, &createdAt); err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error reading slider image")
			return
		}
		img.ImageURL = s.sliderImageURL(r.Context(), a.ActiveRestaurantID, img.ImageURL)
		img.IsDefault = isDefaultInt != 0
		if createdAt.Valid {
			img.CreatedAt = createdAt.Time.Format(time.RFC3339)
		}
		images = append(images, img)
	}

	featureEnabled, _ := s.hasActiveRecurringFeature(r.Context(), a.ActiveRestaurantID, boAIImageFeatureKey)
	aiEnabled := featureEnabled && s.aiImageConfigValid(r.Context(), a.ActiveRestaurantID)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"slider": boV2MenuSlider{
			ShowSlider:   showSliderInt != 0,
			Mode:         sliderMode,
			AIEnabled:    aiEnabled,
			AIGenerating: sliderAIGenerating,
			Images:       images,
		},
	})
}

func (s *Server) handleBOGroupMenusV2PatchSlider(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		http.Error(w, "Error checking menu", http.StatusInternalServerError)
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	var input map[string]any
	if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}

	// mode is the source of truth (default/custom/both/hidden). show_menu_slider
	// mirrors it (0 when hidden) so legacy reads stay consistent.
	mode := ""
	if v, ok := input["mode"].(string); ok {
		mode = strings.TrimSpace(v)
	}
	if !boValidSliderModes[mode] {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid slider mode"})
		return
	}
	showSlider := mode != "hidden"

	_, err = s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus SET slider_mode = ?, show_menu_slider = ? WHERE id = ? AND restaurant_id = ?
	`), mode, boolToTinyint(showSlider), menuID, a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error updating slider state")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":     true,
		"mode":        mode,
		"show_slider": showSlider,
	})
}

func (s *Server) handleBOGroupMenusV2UploadSliderImage(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	if !s.bunnyConfigured(r.Context(), a.ActiveRestaurantID) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image storage not configured"})
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		http.Error(w, "Error checking menu", http.StatusInternalServerError)
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	const maxImageSize = 8 << 20
	if err := r.ParseMultipartForm(maxImageSize); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error parsing form"})
		return
	}

	file, header, err := r.FormFile("image")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "No image file provided"})
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, maxImageSize+1))
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error reading file"})
		return
	}
	if len(raw) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Empty file"})
		return
	}
	if len(raw) > maxImageSize {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image too large (max 8MB)"})
		return
	}

	contentType := strings.ToLower(strings.TrimSpace(http.DetectContentType(raw)))
	allowedTypes := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/webp": true,
		"image/gif":  true,
	}
	if !allowedTypes[contentType] {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "File type not allowed"})
		return
	}

	normalizedWebP, err := specialmenuimage.NormalizeToWebP(
		r.Context(),
		raw,
		header.Filename,
		header.Header.Get("Content-Type"),
	)
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error processing image: " + err.Error()})
		return
	}

	var maxPosition int
	s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT COALESCE(MAX(position), -1) FROM menu_slider_images WHERE restaurant_id = ? AND menu_id = ?
	`), a.ActiveRestaurantID, menuID).Scan(&maxPosition)

	imageID := fmt.Sprintf("slider-%d", time.Now().UnixMilli())
	objectPath := path.Join(
		strconv.Itoa(a.ActiveRestaurantID),
		"pictures",
		"menusliderpictures",
		strconv.FormatInt(menuID, 10),
		imageID+".webp",
	)

	if err := s.bunnyPut(r.Context(), a.ActiveRestaurantID, objectPath, normalizedWebP, "image/webp"); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error uploading image: " + err.Error()})
		return
	}

	imageIDDB, err := sqldb.InsertID(r.Context(), sqlDialect, s.db, portableSQL(`
		INSERT INTO menu_slider_images (restaurant_id, menu_id, image_path, position)
		VALUES (?, ?, ?, ?)
	`), "id", a.ActiveRestaurantID, menuID, objectPath, maxPosition+1)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error saving slider image")
		return
	}

	s.db.ExecContext(r.Context(), nativeSQL(`
		UPDATE menus SET show_menu_slider = 1,
			slider_mode = IF(slider_mode IN ('default','hidden'), 'both', slider_mode)
		WHERE id = ? AND restaurant_id = ?
	`, `
		UPDATE menus SET show_menu_slider = 1,
			slider_mode = CASE WHEN slider_mode IN ('default','hidden') THEN 'both' ELSE slider_mode END
		WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID)

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success": true,
		"image": boV2MenuSliderImage{
			ID:        imageIDDB,
			ImageURL:  s.bunnyPullURL(r.Context(), a.ActiveRestaurantID, objectPath),
			Position:  maxPosition + 1,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		},
	})
}

func (s *Server) handleBOGroupMenusV2DeleteSliderImage(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}
	imageID, err := parseChiPositiveInt64(r, "imageId")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid image id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		http.Error(w, "Error checking menu", http.StatusInternalServerError)
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	res, err := s.db.ExecContext(r.Context(), portableSQL(`
		DELETE FROM menu_slider_images WHERE id = ? AND menu_id = ? AND restaurant_id = ?
	`), imageID, menuID, a.ActiveRestaurantID)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error deleting slider image")
		return
	}
	affected, _ := res.RowsAffected()
	if affected == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image not found"})
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBOGroupMenusV2ReorderSliderImages(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		http.Error(w, "Error checking menu", http.StatusInternalServerError)
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	var req struct {
		ImageIDs []int64 `json:"image_ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid JSON body"})
		return
	}
	if len(req.ImageIDs) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image IDs required"})
		return
	}

	tx, err := s.db.BeginTx(r.Context(), nil)
	if err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error reordering images")
		return
	}
	defer tx.Rollback()

	for pos, imgID := range req.ImageIDs {
		_, err := tx.ExecContext(r.Context(), portableSQL(`
			UPDATE menu_slider_images SET position = ? WHERE id = ? AND menu_id = ? AND restaurant_id = ?
		`), pos, imgID, menuID, a.ActiveRestaurantID)
		if err != nil {
			httpx.WriteError(w, http.StatusInternalServerError, "Error reordering images")
			return
		}
	}

	if err := tx.Commit(); err != nil {
		httpx.WriteError(w, http.StatusInternalServerError, "Error saving order")
		return
	}

	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
}

func (s *Server) handleBOGroupMenusV2GenerateSliderAIImage(w http.ResponseWriter, r *http.Request) {
	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}
	// AI image advisor requires an active ai_image_pack subscription.
	if enabled, _ := s.hasActiveRecurringFeature(r.Context(), a.ActiveRestaurantID, boAIImageFeatureKey); !enabled {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "code": "NEEDS_SUBSCRIPTION", "message": "AI image improvement requires a subscription"})
		return
	}
	if !s.aiImageConfigValid(r.Context(), a.ActiveRestaurantID) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "WaveSpeed AI configuration incomplete"})
		return
	}
	resolvedAI := s.resolveAIImageProvider(r.Context(), a.ActiveRestaurantID)
	if strings.TrimSpace(resolvedAI.APIKey) == "" {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "WaveSpeed AI not configured"})
		return
	}
	if !s.bunnyConfigured(r.Context(), a.ActiveRestaurantID) {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image storage not configured"})
		return
	}

	menuID, err := parseChiPositiveInt64(r, "id")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Invalid menu id"})
		return
	}

	owns, err := s.ensureBOMenuV2Belongs(a.ActiveRestaurantID, menuID)
	if err != nil {
		http.Error(w, "Error checking menu", http.StatusInternalServerError)
		return
	}
	if !owns {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Menu not found"})
		return
	}

	maxInput := s.openAIInputMaxBytes()
	if err := r.ParseMultipartForm(int64(maxInput)); err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error parsing form"})
		return
	}

	file, _, err := r.FormFile("image")
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "No image file provided"})
		return
	}
	defer file.Close()

	raw, err := io.ReadAll(io.LimitReader(file, int64(maxInput)+1))
	if err != nil {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Error reading file"})
		return
	}
	if len(raw) == 0 {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Empty file"})
		return
	}
	if len(raw) > maxInput {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "Image too large"})
		return
	}

	contentType := strings.ToLower(strings.TrimSpace(http.DetectContentType(raw)))
	allowedTypes := map[string]bool{
		"image/jpeg": true,
		"image/png":  true,
		"image/webp": true,
	}
	if !allowedTypes[contentType] {
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": false, "message": "File type not allowed"})
		return
	}

	generationID := strings.TrimSpace(r.FormValue("generation_id"))
	if generationID == "" {
		generationID = fmt.Sprintf("slider-ai-%d", time.Now().UTC().UnixMilli())
	}
	s.db.ExecContext(r.Context(), portableSQL(`
		UPDATE menus SET slider_ai_generating = slider_ai_generating + 1
		WHERE id = ? AND restaurant_id = ?
	`), menuID, a.ActiveRestaurantID)
	s.broadcastBOGroupMenuV2AIEvent(a.ActiveRestaurantID, menuID, "slider_image_started", map[string]any{
		"generation_id": generationID,
	})
	go s.runBOGroupMenuV2AISliderImageJob(boGroupMenuV2AISliderImageJob{
		RestaurantID: a.ActiveRestaurantID,
		MenuID:       menuID,
		GenerationID: generationID,
		RawImage:     raw,
		ContentType:  contentType,
		APIKey:       resolvedAI.APIKey,
		EditURL:      aiImageEditURLForModel(resolvedAI.BaseURL, resolvedAI.I2IModelSlug),
	})

	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"success":       true,
		"message":       "AI slider image generation started",
		"menu_id":       menuID,
		"generation_id": generationID,
	})
}

func (s *Server) runBOGroupMenuV2AISliderImageJob(job boGroupMenuV2AISliderImageJob) {
	base := context.Background()
	if strings.TrimSpace(job.APIKey) != "" || strings.TrimSpace(job.EditURL) != "" {
		base = withAIProviderOverride(base, aiProviderOverride{APIKey: job.APIKey, EditURL: job.EditURL})
	}
	ctx, cancel := context.WithTimeout(base, s.openAIRequestTimeout())
	defer cancel()

	if err := s.acquireBOGroupMenuV2AIWorker(ctx); err != nil {
		s.failBOGroupMenuV2AISliderImageJob(job, "AI generation queue timeout")
		return
	}
	defer s.releaseBOGroupMenuV2AIWorker()

	output, err := s.callComidaImageEdit(ctx, s.aiRequestEditURL(ctx), s.aiRequestAPIKey(ctx), boGroupMenuV2SliderAIPrompt, job.RawImage, job.ContentType)
	if err != nil {
		s.logBOGroupMenuV2AITrace("slider job ai call error restaurant=%d menu=%d generation=%s err=%v", job.RestaurantID, job.MenuID, job.GenerationID, err)
		s.failBOGroupMenuV2AISliderImageJob(job, aiFailureMessage("AI image generation failed", err))
		return
	}
	if len(output) == 0 || len(output) > s.openAIMaxOutputBytes() {
		s.failBOGroupMenuV2AISliderImageJob(job, "AI image generation returned invalid image")
		return
	}

	outputType := strings.TrimSpace(http.DetectContentType(output))
	normalizedWebP, err := specialmenuimage.NormalizeToWebP(ctx, output, "slider-ai", outputType)
	if err != nil {
		s.failBOGroupMenuV2AISliderImageJob(job, "AI image processing failed")
		return
	}

	var maxPosition int
	s.db.QueryRowContext(ctx, portableSQL(`
		SELECT COALESCE(MAX(position), -1) FROM menu_slider_images WHERE restaurant_id = ? AND menu_id = ?
	`), job.RestaurantID, job.MenuID).Scan(&maxPosition)

	imageID := fmt.Sprintf("slider-ai-%d", time.Now().UTC().UnixMilli())
	objectPath := path.Join(
		strconv.Itoa(job.RestaurantID),
		"pictures",
		"menusliderpictures",
		strconv.FormatInt(job.MenuID, 10),
		imageID+".webp",
	)

	if err := s.bunnyPut(ctx, job.RestaurantID, objectPath, normalizedWebP, "image/webp"); err != nil {
		s.failBOGroupMenuV2AISliderImageJob(job, "Failed saving generated image")
		return
	}

	imageIDDB, err := sqldb.InsertID(ctx, sqlDialect, s.db, portableSQL(`
		INSERT INTO menu_slider_images (restaurant_id, menu_id, image_path, position)
		VALUES (?, ?, ?, ?)
	`), "id", job.RestaurantID, job.MenuID, objectPath, maxPosition+1)
	if err != nil {
		s.failBOGroupMenuV2AISliderImageJob(job, "Failed saving generated image")
		return
	}

	s.db.ExecContext(ctx, nativeSQL(`
		UPDATE menus SET show_menu_slider = 1,
			slider_mode = IF(slider_mode IN ('default','hidden'), 'both', slider_mode)
		WHERE id = ? AND restaurant_id = ?
	`, `
		UPDATE menus SET show_menu_slider = 1,
			slider_mode = CASE WHEN slider_mode IN ('default','hidden') THEN 'both' ELSE slider_mode END
		WHERE id = ? AND restaurant_id = ?
	`), job.MenuID, job.RestaurantID)

	s.db.ExecContext(ctx, portableSQL(`
		UPDATE menus SET slider_ai_generating = GREATEST(slider_ai_generating - 1, 0)
		WHERE id = ? AND restaurant_id = ?
	`), job.MenuID, job.RestaurantID)

	s.broadcastBOGroupMenuV2AIEvent(job.RestaurantID, job.MenuID, "slider_image_completed", map[string]any{
		"generation_id": job.GenerationID,
		"image": boV2MenuSliderImage{
			ID:        imageIDDB,
			ImageURL:  s.bunnyPullURL(ctx, job.RestaurantID, objectPath),
			Position:  maxPosition + 1,
			IsDefault: false,
			CreatedAt: time.Now().UTC().Format(time.RFC3339),
		},
		"mode": "both",
	})
}

func (s *Server) failBOGroupMenuV2AISliderImageJob(job boGroupMenuV2AISliderImageJob, message string) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	s.db.ExecContext(ctx, portableSQL(`
		UPDATE menus SET slider_ai_generating = GREATEST(slider_ai_generating - 1, 0)
		WHERE id = ? AND restaurant_id = ?
	`), job.MenuID, job.RestaurantID)

	s.broadcastBOGroupMenuV2AIEvent(job.RestaurantID, job.MenuID, "slider_image_failed", map[string]any{
		"generation_id": job.GenerationID,
		"message":       message,
	})
}

func (s *Server) callOpenAISliderImageEdit(ctx context.Context, input []byte, inputContentType string) ([]byte, error) {
	if len(input) == 0 {
		return nil, errors.New("empty input image")
	}
	apiKey := strings.TrimSpace(s.aiRequestAPIKey(ctx))
	if apiKey == "" {
		return nil, errors.New("ai key missing")
	}
	contentType := strings.TrimSpace(inputContentType)
	if contentType == "" || !strings.HasPrefix(strings.ToLower(contentType), "image/") {
		contentType = strings.TrimSpace(http.DetectContentType(input))
	}
	if contentType == "" || !strings.HasPrefix(strings.ToLower(contentType), "image/") {
		contentType = "image/webp"
	}

	body := map[string]any{
		"enable_base64_output": false,
		"enable_sync_mode":     false,
		"images": []string{
			"data:" + contentType + ";base64," + base64.StdEncoding.EncodeToString(input),
		},
		"input_fidelity": "high",
		"output_format":  "jpeg",
		"prompt":         boGroupMenuV2SliderAIPrompt,
		"quality":        "high",
		"size":           "1792*1024",
	}
	rawBody, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	payload, statusCode, responseContentType, err := s.doAIProviderRequest(ctx, http.MethodPost, s.aiRequestEditURL(ctx), rawBody, "application/json")
	if err != nil {
		return nil, err
	}
	if statusCode < 200 || statusCode >= 300 {
		return nil, fmt.Errorf("wavespeed request failed (%d): %s", statusCode, strings.TrimSpace(string(payload)))
	}
	lowerResponseType := strings.ToLower(strings.TrimSpace(responseContentType))
	if strings.HasPrefix(lowerResponseType, "image/") {
		return payload, nil
	}
	return s.extractOpenAIImagePayload(ctx, payload)
}

// handleBOGroupMenusV2ResolvePostres returns the id of the restaurant's Postres
// carrier menu, creating it (with its single publicly visible section) when the
// restaurant has none yet. The backoffice Postres page redirects to the shared
// menu editor for that id, so desserts reuse the whole section machinery.
// Coordination id: menu_section_public_placement_v1
func (s *Server) handleBOGroupMenusV2ResolvePostres(w http.ResponseWriter, r *http.Request) {
	echoCorrelationID(w, r)

	a, ok := boAuthFromContext(r.Context())
	if !ok {
		httpx.WriteError(w, http.StatusUnauthorized, "Unauthorized")
		return
	}

	logCheckpoint(r, "menu_postres_resolve_request_received", "restaurant_id", strconv.Itoa(a.ActiveRestaurantID))

	var menuID int64
	err := s.db.QueryRowContext(r.Context(), portableSQL(`
		SELECT id FROM menus
		 WHERE restaurant_id = ? AND UPPER(COALESCE(legacy_source_table, '')) = 'POSTRES'
		 ORDER BY id LIMIT 1
	`), a.ActiveRestaurantID).Scan(&menuID)
	if err != nil && err != sql.ErrNoRows {
		logCheckpoint(r, "menu_postres_resolve_db_failed", "restaurant_id", strconv.Itoa(a.ActiveRestaurantID))
		httpx.WriteError(w, http.StatusInternalServerError, "Error resolviendo postres")
		return
	}

	if err == sql.ErrNoRows {
		insID, insErr := sqldb.InsertID(r.Context(), sqlDialect, s.db, portableSQL(`
			INSERT INTO menus (restaurant_id, menu_title, menu_type, active, is_draft, legacy_source_table)
			VALUES (?, 'Postres', ?, 1, 0, 'POSTRES')
		`), "id", a.ActiveRestaurantID, MenuTypeSpecial)
		if insErr != nil {
			logCheckpoint(r, "menu_postres_resolve_create_failed", "restaurant_id", strconv.Itoa(a.ActiveRestaurantID))
			httpx.WriteError(w, http.StatusInternalServerError, "Error creando postres")
			return
		}
		menuID = insID
		if _, insErr = s.db.ExecContext(r.Context(), portableSQL(`
			INSERT INTO group_menu_sections_v2 (restaurant_id, menu_id, title, section_kind, position, public_page_active, web_placement)
			VALUES (?, ?, 'Postres', 'postres', 0, 0, 'inside_menus')
		`), a.ActiveRestaurantID, menuID); insErr != nil {
			logCheckpoint(r, "menu_postres_resolve_section_failed", "menu_id", strconv.FormatInt(menuID, 10))
			httpx.WriteError(w, http.StatusInternalServerError, "Error creando seccion postres")
			return
		}
	}

	logCheckpoint(r, "menu_postres_resolve_persisted", "menu_id", strconv.FormatInt(menuID, 10))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "menu_id": menuID})
}
