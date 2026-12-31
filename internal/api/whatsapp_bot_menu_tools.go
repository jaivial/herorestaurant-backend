package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// botMenuCategoryLabel maps a menu_type (numeric code or legacy string) to its
// Spanish label.
// Coordination id: menu_type_numeric_v1
func botMenuCategoryLabel(menuType any) string {
	switch MenuTypeFromAny(menuType) {
	case MenuTypeClosedConventional:
		return "Menú cerrado convencional"
	case MenuTypeClosedGroup:
		return "Menú cerrado de grupo"
	case MenuTypeALaCarte:
		return "A la carta convencional"
	case MenuTypeALaCarteGroup:
		return "A la carta de grupo"
	case MenuTypeALaCarteTime:
		return "A la carta por tiempo"
	case MenuTypeSpecial:
		return "Menú especial"
	default:
		return "Menú"
	}
}

// botBeverageLabel gives a human Spanish label for a beverage type.
func botBeverageLabel(bevType string) string {
	switch strings.ToLower(strings.TrimSpace(bevType)) {
	case "ilimitada":
		return "Bebida ilimitada"
	case "incluida":
		return "Bebida incluida"
	case "opcion", "opción":
		return "Bebida opcional"
	case "no_incluida", "":
		return "Bebida no incluida"
	default:
		return "Bebida: " + bevType
	}
}

// botMenuBeverageSettings interprets the beverage JSON blob stored per menu.
func botMenuBeverageSettings(raw string) map[string]any {
	out := map[string]any{
		"beverage_type":          "no_incluida",
		"beverage_label":         botBeverageLabel(""),
		"unlimited_drinks":       false,
		"drink_price_per_person": nil,
		"has_supplement":         false,
		"supplement_price":       nil,
	}
	decoded, ok := decodeJSONOrFallback(raw, map[string]any{}).(map[string]any)
	if !ok {
		return out
	}
	bevType := strings.ToLower(strings.TrimSpace(anyToString(decoded["type"])))
	if bevType == "" {
		bevType = "no_incluida"
	}
	out["beverage_type"] = bevType
	out["beverage_label"] = botBeverageLabel(bevType)
	out["unlimited_drinks"] = bevType == "ilimitada"
	if v, ok := decoded["price_per_person"]; ok && v != nil {
		out["drink_price_per_person"] = v
	}
	if v, ok := decoded["has_supplement"].(bool); ok {
		out["has_supplement"] = v
	}
	if v, ok := decoded["supplement_price"]; ok && v != nil {
		out["supplement_price"] = v
	}
	return out
}

// botToolListMenus returns the active bookable menus grouped by category type.
func (s *Server) botToolListMenus(ctx context.Context, restaurantID int) (string, error) {
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT id, menu_title, COALESCE(menu_type, 1),
		       COALESCE(price, ''), COALESCE(menu_subtitle, '')
		FROM menus
		WHERE restaurant_id = ? AND active = 1 AND is_draft = 0
		  AND COALESCE(menu_type, 1) IN (1,2,3,4,6)
		ORDER BY
		  CASE COALESCE(menu_type, 1)
		    WHEN 1 THEN 1
		    WHEN 3 THEN 2
		    WHEN 2 THEN 3
		    WHEN 4 THEN 4
		    WHEN 6 THEN 5 ELSE 9 END ASC,
		  modified_at DESC, id DESC
	`, `
		SELECT id, menu_title, COALESCE(menu_type, 1),
		       COALESCE(CAST(price AS text), ''), COALESCE(menu_subtitle, '')
		FROM menus
		WHERE restaurant_id = ? AND active = 1 AND is_draft = 0
		  AND COALESCE(menu_type, 1) IN (1,2,3,4,6)
		ORDER BY
		  CASE COALESCE(menu_type, 1)
		    WHEN 1 THEN 1
		    WHEN 3 THEN 2
		    WHEN 2 THEN 3
		    WHEN 4 THEN 4
		    WHEN 6 THEN 5 ELSE 9 END ASC,
		  modified_at DESC NULLS LAST, id DESC
	`), restaurantID)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando los menús"}), nil
	}
	defer rows.Close()
	closed, err := s.closedSpecialMenus(ctx, restaurantID)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando los menús"}), nil
	}

	menus := []map[string]any{}
	for rows.Next() {
		var (
			id          int64
			title       string
			menuType    int
			price       string
			subtitleRaw string
		)
		if err := rows.Scan(&id, &title, &menuType, &price, &subtitleRaw); err != nil {
			return botJSON(map[string]any{"error": "error leyendo los menús"}), nil
		}
		// Coordination id: special_menu_schedule_v1 - only bookable menus.
		if closed[id] {
			continue
		}
		price = strings.TrimSpace(price)
		if price == "" {
			price = "0"
		}
		menus = append(menus, map[string]any{
			"menu_id": id,
			"title":   strings.TrimSpace(title),
			// Coordination id: menu_type_numeric_v1 - the code is canonical;
			// the name keeps the payload readable for the bot.
			"category":       menuType,
			"category_name":  MenuTypeName(menuType),
			"category_label": botMenuCategoryLabel(menuType),
			"price":          price,
			"subtitle":       anySliceToStringList(decodeJSONOrFallback(subtitleRaw, []any{})),
		})
	}
	return botJSON(map[string]any{"count": len(menus), "menus": menus}), nil
}

// botToolMenuDetails returns full information for a single menu: settings,
// sections and their dishes.
func (s *Server) botToolMenuDetails(ctx context.Context, restaurantID int, input json.RawMessage) (string, error) {
	var in struct {
		MenuID int64 `json:"menu_id"`
	}
	if err := json.Unmarshal(input, &in); err != nil || in.MenuID <= 0 {
		return botJSON(map[string]any{"error": "menu_id inválido"}), nil
	}
	closed, err := s.closedSpecialMenus(ctx, restaurantID)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando el menú"}), nil
	}
	if closed[in.MenuID] {
		return botJSON(map[string]any{"error": "menú no encontrado"}), nil
	}
	payload, err := s.botMenuDetailsPayload(ctx, restaurantID, in.MenuID)
	if errors.Is(err, errBotMenuNotFound) {
		return botJSON(map[string]any{"error": "menú no encontrado"}), nil
	}
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando el menú"}), nil
	}
	return botJSON(payload), nil
}

// errBotMenuNotFound lets callers translate a missing menu into a bot-facing
// message without leaking database errors.
var errBotMenuNotFound = errors.New("bot menu not found")

// botMenuDetailsPayload builds the full menu payload shared by
// `get_menu_details` and `get_booking_menu`.
// Coordination id: menu_weekday_availability_v1 — the payload carries the
// weekday calendar so the LLM knows on which days the menu is served.
func (s *Server) botMenuDetailsPayload(ctx context.Context, restaurantID int, menuID int64) (map[string]any, error) {
	var (
		title, price, subtitleRaw               string
		menuType                                int
		entrantesRaw, principalesRaw, postreRaw string
		beverageRaw, commentsRaw                string
		minPartySize, mainLimitNum              int
		mainLimit, includedCoffee               int
	)
	err := s.db.QueryRowContext(ctx, nativeSQL(`
		SELECT menu_title, COALESCE(menu_type, 1),
		       COALESCE(price, ''), COALESCE(menu_subtitle, ''),
		       COALESCE(entrantes, ''), COALESCE(principales, ''), COALESCE(postre, ''),
		       COALESCE(beverage, ''), COALESCE(comments, ''),
		       COALESCE(min_party_size, 0), COALESCE(main_dishes_limit, 0),
		       COALESCE(main_dishes_limit_number, 0), COALESCE(included_coffee, 0)
		FROM menus
		WHERE restaurant_id = ? AND id = ? AND active = 1 AND is_draft = 0
		LIMIT 1
	`, `
		SELECT menu_title, COALESCE(menu_type, 1),
		       COALESCE(CAST(price AS text), ''), COALESCE(menu_subtitle, ''),
		       COALESCE(entrantes, ''), COALESCE(principales, ''), COALESCE(postre, ''),
		       COALESCE(beverage, ''), COALESCE(comments, ''),
		       COALESCE(min_party_size, 0), COALESCE(main_dishes_limit, 0),
		       COALESCE(main_dishes_limit_number, 0), COALESCE(included_coffee, 0)
		FROM menus
		WHERE restaurant_id = ? AND id = ? AND active = 1 AND is_draft = 0
		LIMIT 1
	`), restaurantID, menuID).Scan(
		&title, &menuType, &price, &subtitleRaw,
		&entrantesRaw, &principalesRaw, &postreRaw,
		&beverageRaw, &commentsRaw,
		&minPartySize, &mainLimit, &mainLimitNum, &includedCoffee,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errBotMenuNotFound
	}
	if err != nil {
		return nil, err
	}

	price = strings.TrimSpace(price)
	if price == "" {
		price = "0"
	}
	if minPartySize <= 0 {
		minPartySize = 1
	}

	settings := botMenuBeverageSettings(beverageRaw)
	settings["coffee_included"] = includedCoffee != 0
	settings["min_party_size"] = minPartySize
	settings["has_max_main_dishes_per_table"] = mainLimit != 0
	if mainLimit != 0 && mainLimitNum > 0 {
		settings["max_main_dishes_per_table"] = mainLimitNum
	} else {
		settings["max_main_dishes_per_table"] = nil
	}
	settings["comments"] = anySliceToStringList(decodeJSONOrFallback(commentsRaw, []any{}))

	// Principales legacy block (title + items).
	principalesTitle := ""
	principalesItems := []string{}
	if decoded, ok := decodeJSONOrFallback(principalesRaw, map[string]any{}).(map[string]any); ok {
		principalesTitle = strings.TrimSpace(anyToString(decoded["titulo_principales"]))
		principalesItems = anySliceToStringList(decoded["items"])
	}

	sections := s.botLoadMenuSections(ctx, restaurantID, menuID)

	weekdays := emptyBOMenuWeekdays()
	if loaded, werr := s.loadBOMenuWeekdays(ctx, restaurantID, menuID); werr == nil {
		weekdays = loaded
	}

	payload := map[string]any{
		"menu_id": menuID,
		"title":   strings.TrimSpace(title),
		// Coordination id: menu_type_numeric_v1
		"category":           menuType,
		"category_name":      MenuTypeName(menuType),
		"category_label":     botMenuCategoryLabel(menuType),
		"price":              price,
		"subtitle":           anySliceToStringList(decodeJSONOrFallback(subtitleRaw, []any{})),
		"settings":           settings,
		"sections":           sections,
		"weekdays":           weekdays,
		"weekdays_available": botWeekdaysAvailable(weekdays),
		"entrantes":          anySliceToStringList(decodeJSONOrFallback(entrantesRaw, []any{})),
		"principales": map[string]any{
			"title": principalesTitle,
			"items": principalesItems,
		},
		"postre": anySliceToStringList(decodeJSONOrFallback(postreRaw, []any{})),
	}
	// Coordination id: special_menu_price_date_v1 - special menus expose the
	// priced sections plus the special day (and whether it needs prereserva),
	// so the bot quotes prices and routes guests to the right date.
	if menuType == MenuTypeSpecial {
		payload["special_sections"] = s.loadPublicSpecialMenuSections(ctx, restaurantID, menuID)
		if day := s.loadMenuSpecialDate(ctx, restaurantID, menuID); day != nil {
			payload["special_date"] = day
			payload["requires_prereserva"] = day.PrereservaEnabled
		}
	}
	return payload, nil
}

// botWeekdaysAvailable lists the canonical weekday keys flagged as available.
func botWeekdaysAvailable(weekdays map[string]bool) []string {
	out := make([]string, 0, len(boMenuWeekdayKeys))
	for _, key := range boMenuWeekdayKeys {
		if weekdays[key] {
			out = append(out, key)
		}
	}
	return out
}

// botLoadMenuSections loads the v2 sections and their active dishes for a menu.
func (s *Server) botLoadMenuSections(ctx context.Context, restaurantID int, menuID int64) []map[string]any {
	sectionRows, err := s.db.QueryContext(ctx, portableSQL(`
		SELECT id, title, section_kind, position
		FROM group_menu_sections_v2
		WHERE restaurant_id = ? AND menu_id = ?
		ORDER BY position ASC, id ASC
	`), restaurantID, menuID)
	if err != nil {
		return []map[string]any{}
	}
	type sectionAcc struct {
		payload map[string]any
		dishes  []map[string]any
	}
	order := []int64{}
	byID := map[int64]*sectionAcc{}
	for sectionRows.Next() {
		var (
			id       int64
			title    string
			kind     string
			position int
		)
		if err := sectionRows.Scan(&id, &title, &kind, &position); err != nil {
			sectionRows.Close()
			return []map[string]any{}
		}
		acc := &sectionAcc{
			payload: map[string]any{
				"title": strings.TrimSpace(title),
				"kind":  normalizeV2SectionKind(kind),
			},
			dishes: []map[string]any{},
		}
		byID[id] = acc
		order = append(order, id)
	}
	sectionRows.Close()

	if len(order) == 0 {
		return []map[string]any{}
	}

	dishRows, err := s.db.QueryContext(ctx, portableSQL(`
		SELECT section_id, title_snapshot, COALESCE(description_snapshot, ''),
		       price, supplement_enabled, supplement_price
		FROM group_menu_section_dishes_v2
		WHERE restaurant_id = ? AND menu_id = ? AND active = 1
		ORDER BY section_id ASC, position ASC, id ASC
	`), restaurantID, menuID)
	if err == nil {
		for dishRows.Next() {
			var (
				sectionID       int64
				title           string
				description     string
				price           sql.NullFloat64
				supplementInt   int
				supplementPrice sql.NullFloat64
			)
			if err := dishRows.Scan(&sectionID, &title, &description, &price, &supplementInt, &supplementPrice); err != nil {
				break
			}
			acc := byID[sectionID]
			if acc == nil {
				continue
			}
			dish := map[string]any{
				"title":              strings.TrimSpace(title),
				"description":        strings.TrimSpace(description),
				"supplement_enabled": supplementInt != 0,
			}
			if price.Valid {
				dish["price"] = price.Float64
			}
			if supplementPrice.Valid {
				dish["supplement_price"] = supplementPrice.Float64
			}
			acc.dishes = append(acc.dishes, dish)
		}
		dishRows.Close()
	}

	out := make([]map[string]any, 0, len(order))
	for _, id := range order {
		acc := byID[id]
		acc.payload["dishes"] = acc.dishes
		out = append(out, acc.payload)
	}
	return out
}

// botToolCoffeeMenu returns the active coffee items (CAFES).
func (s *Server) botToolCoffeeMenu(ctx context.Context, restaurantID int) (string, error) {
	return s.botLoadSimpleMenu(ctx, restaurantID, "cafes", "cafés")
}

// botToolDrinksMenu returns the active drink items (BEBIDAS).
func (s *Server) botToolDrinksMenu(ctx context.Context, restaurantID int) (string, error) {
	return s.botLoadSimpleMenu(ctx, restaurantID, "bebidas", "bebidas")
}

func (s *Server) botLoadSimpleMenu(ctx context.Context, restaurantID int, sourceType string, human string) (string, error) {
	// wa_bot_catalog_read_v1: the backoffice CRUD writes comida_items. Reading
	// the empty legacy CAFES/BEBIDAS tables made new items invisible to the bot.
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT nombre, precio, IF(COALESCE(description_enabled, 1) = 1, COALESCE(descripcion, ''), ''), COALESCE(titulo, ''), COALESCE(suplemento, 0)
		FROM comida_items
		WHERE restaurant_id = ? AND source_type = ? AND active = 1
		ORDER BY COALESCE(titulo, ''), nombre
	`, `
		SELECT nombre, precio, CASE WHEN COALESCE(description_enabled, 1) = 1 THEN COALESCE(descripcion, '') ELSE '' END, COALESCE(titulo, ''), COALESCE(suplemento, 0)
		FROM comida_items
		WHERE restaurant_id = ? AND source_type = ? AND active = 1
		ORDER BY COALESCE(titulo COLLATE "es-x-icu", ''), nombre COLLATE "es-x-icu"
	`), restaurantID, sourceType)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando " + human}), nil
	}
	defer rows.Close()

	items := []map[string]any{}
	for rows.Next() {
		var (
			nombre      string
			precio      float64
			descripcion string
			titulo      string
			suplemento  float64
		)
		if err := rows.Scan(&nombre, &precio, &descripcion, &titulo, &suplemento); err != nil {
			return botJSON(map[string]any{"error": "error leyendo " + human}), nil
		}
		item := map[string]any{
			"name":  strings.TrimSpace(nombre),
			"price": precio,
		}
		if d := strings.TrimSpace(descripcion); d != "" {
			item["description"] = d
		}
		if g := strings.TrimSpace(titulo); g != "" {
			item["group"] = g
		}
		if suplemento > 0 {
			item["supplement"] = suplemento
		}
		items = append(items, item)
	}
	return botJSON(map[string]any{"count": len(items), "items": items}), nil
}

// botToolWinesMenu returns the active wines (VINOS) grouped by type.
func (s *Server) botToolWinesMenu(ctx context.Context, restaurantID int) (string, error) {
	rows, err := s.db.QueryContext(ctx, portableSQL(`
		SELECT v.nombre, COALESCE(v.precio, 0), COALESCE(v.descripcion, ''), COALESCE(v.tipo, ''),
		       COALESCE(v.bodega, ''), COALESCE(v.denominacion_origen, ''), COALESCE(v.anyo, ''),
		       v.graduacion
		FROM group_menu_wines_v2 v
		WHERE v.restaurant_id = ? AND v.active = 1
		ORDER BY COALESCE(v.tipo, ''), v.nombre
	`), restaurantID)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando los vinos"}), nil
	}
	defer rows.Close()

	wines := []map[string]any{}
	for rows.Next() {
		var (
			nombre       string
			precio       float64
			descripcion  string
			tipo         string
			bodega       string
			denominacion string
			anyo         string
			graduacion   sql.NullFloat64
		)
		if err := rows.Scan(&nombre, &precio, &descripcion, &tipo, &bodega, &denominacion, &anyo, &graduacion); err != nil {
			return botJSON(map[string]any{"error": "error leyendo los vinos"}), nil
		}
		wine := map[string]any{
			"name":  strings.TrimSpace(nombre),
			"price": precio,
			"type":  strings.TrimSpace(tipo),
		}
		if d := strings.TrimSpace(descripcion); d != "" {
			wine["description"] = d
		}
		if b := strings.TrimSpace(bodega); b != "" {
			wine["winery"] = b
		}
		if o := strings.TrimSpace(denominacion); o != "" {
			wine["denomination"] = o
		}
		if y := strings.TrimSpace(anyo); y != "" {
			wine["year"] = y
		}
		if graduacion.Valid && graduacion.Float64 > 0 {
			wine["abv"] = graduacion.Float64
		}
		wines = append(wines, wine)
	}
	return botJSON(map[string]any{"count": len(wines), "wines": wines}), nil
}

// botToolBookingMenu resolves which menu applies to one of the customer's
// bookings. If the booking carries a menu de grupo it returns that menu's full
// detail; otherwise it returns the "menú cerrado convencional" menus available
// on the booking's weekday (the restaurant default menus).
//
// Coordination id: menu_weekday_availability_v1
// (booking date -> weekday -> menu_weekday_availability -> default menus).
func (s *Server) botToolBookingMenu(ctx context.Context, restaurantID int, phone string, input json.RawMessage) (string, error) {
	var in struct {
		BookingID int64  `json:"booking_id"`
		Date      string `json:"date"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return botJSON(map[string]any{"error": "parámetros inválidos"}), nil
	}

	dateISO := ""
	assigned := false
	var assignedMenuID int64
	var bookingExtras []string
	bookingID := in.BookingID

	if bookingID > 0 {
		national, digits := botPhoneVariants(phone)
		var (
			menuAssignedInt int
			menuDeGrupoID   sql.NullInt64
			extrasRaw       sql.NullString
		)
		err := s.db.QueryRowContext(ctx, nativeSQL(`
			SELECT DATE_FORMAT(reservation_date, '%Y-%m-%d'),
			       COALESCE(menu_de_grupo_assigned, 0), menu_de_grupo_id,
			       COALESCE(extras_json, '')
			FROM bookings
			WHERE restaurant_id = ? AND id = ?
				AND (contact_phone = ? OR contact_phone = ? OR CONCAT(COALESCE(contact_phone_country_code,''), contact_phone) = ?)
			LIMIT 1
		`, `
			SELECT to_char(reservation_date, 'YYYY-MM-DD'),
			       COALESCE(menu_de_grupo_assigned, 0), menu_de_grupo_id,
			       COALESCE(extras_json, '')
			FROM bookings
			WHERE restaurant_id = ? AND id = ?
				AND (contact_phone = ? OR contact_phone = ? OR (COALESCE(contact_phone_country_code,'') || contact_phone) = ?)
			LIMIT 1
		`), restaurantID, bookingID, national, digits, digits).Scan(&dateISO, &menuAssignedInt, &menuDeGrupoID, &extrasRaw)
		bookingExtras = bookingExtraNames(extrasRaw.String)
		if errors.Is(err, sql.ErrNoRows) {
			return botBookingNotFoundForPhone(), nil
		}
		if err != nil {
			return botJSON(map[string]any{"error": "error consultando la reserva"}), nil
		}
		assigned = menuAssignedInt != 0 || (menuDeGrupoID.Valid && menuDeGrupoID.Int64 > 0)
		if menuDeGrupoID.Valid {
			assignedMenuID = menuDeGrupoID.Int64
		}
	} else {
		parsed, err := parseBotDate(in.Date)
		if err != nil {
			return botJSON(map[string]any{"error": "indica booking_id o date"}), nil
		}
		dateISO = parsed
	}

	when, terr := time.Parse("2006-01-02", dateISO)
	if terr != nil {
		return botJSON(map[string]any{"error": "fecha inválida"}), nil
	}
	weekday := boMenuWeekdayKeyForDate(when)

	if assigned && assignedMenuID > 0 {
		payload, err := s.botMenuDetailsPayload(ctx, restaurantID, assignedMenuID)
		if errors.Is(err, errBotMenuNotFound) {
			// Assigned menu was deleted/deactivated: fall back to the default
			// menus available for that weekday instead of failing.
			assigned = false
		} else if err != nil {
			return botJSON(map[string]any{"error": "error consultando el menú asignado"}), nil
		} else {
			return botJSON(map[string]any{
				"source":     "assigned_group_menu",
				"booking_id": bookingID,
				"date":       dateISO,
				"weekday":    weekday,
				"extras":     bookingExtras,
				"menu":       payload,
			}), nil
		}
	}

	menus, configured, err := s.botMenusAvailableOnWeekday(ctx, restaurantID, weekday, MenuTypeClosedConventional)
	if err != nil {
		return botJSON(map[string]any{"error": "error consultando los menús por defecto"}), nil
	}
	return botJSON(map[string]any{
		"source":             "default_closed_conventional",
		"booking_id":         bookingID,
		"date":               dateISO,
		"weekday":            weekday,
		"extras":             bookingExtras,
		"weekday_configured": configured,
		"default_menus":      menus,
		"note":               "No hay menú de grupo asignado a esta reserva: se sirve por defecto el menú cerrado convencional disponible ese día de la semana.",
	}), nil
}
