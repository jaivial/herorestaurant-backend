package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/go-chi/chi/v5"

	"preactvillacarmen/internal/httpx"
	"preactvillacarmen/internal/sqldb"
)

// Coordination id: seo_item_routes_v1
//
// Una ruta publica por plato de carta y por vino: /platos/<slug> y
// /vinos/<slug>. El registro (seo_item_routes) guarda el slug ya generado,
// de modo que:
//   - el slug se detecta por ID de entidad: si ese plato ya tiene ruta, se
//     reutiliza la suya aunque se renombre el plato;
//   - dos platos con el mismo nombre comparten la misma pagina en lugar de
//     duplicarla con sufijos;
//   - cuando un plato se desactiva o sale de su menu, su ruta se desactiva y
//     desaparece del sitemap.
const (
	seoItemTypeDish = "dish"
	seoItemTypeWine = "wine"
)

// Coordination id: seo_item_persistent_pages_v1 - a dish or wine page never
// disappears: once a route exists it answers 200 forever. While the dish is
// switched off, out of its menu or even deleted, the page shows its last
// published content (snapshot_json) as "not in the carta right now", and a
// dish re-added to a menu (new row, same name) gets its old URL back.

// seoPlaceholderSlugs are the names the backoffice gives a dish or wine before
// it is typed ("Nuevo plato"), plus "plato", which is what slugifySeoItem
// returns for an empty name. They never get a page of their own, and a route
// created with one is renamed (301 alias) once the dish has its real name.
// Coordination id: seo_item_persistent_pages_v1
var seoPlaceholderSlugs = map[string]bool{"nuevo-plato": true, "new-dish": true, "plato": true, "nuevo-vino": true, "new-wine": true}

func seoPlaceholderName(name string) bool { return seoPlaceholderSlugs[slugifySeoItem(name)] }

// seoItemSlugLimit is the maximum length of a generated slug. It is cut at a
// word boundary, never in the middle of a word.
const seoItemSlugLimit = 72

// seoItemSlugReplacer transliterates the Spanish letters so a slug never
// splits a word in the middle.
var seoItemSlugReplacer = strings.NewReplacer(
	"á", "a",
	"à", "a",
	"ä", "a",
	"â", "a",
	"å", "a",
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
	"ø", "o",
	"ú", "u",
	"ù", "u",
	"ü", "u",
	"û", "u",
	"ñ", "n",
	"ç", "c",
	"ý", "y",
	"ÿ", "y",
)

// seoItemSource is the live data of a dish or a wine, before routing.
type seoItemSource struct {
	entityType      string
	entityID        int64
	legacyNum       int64
	name            string
	nameEN          string
	description     string
	descriptionEN   string
	price           *float64
	allergens       []string
	photo           string
	section         string
	menuTitle       string
	menuPath        string
	tipo            string
	bodega          string
	denominacion    string
	graduacion      *float64
	anyo            string
	supplementPrice *float64
	updatedAt       string
}

// seoItemRoute is the public shape of one routed item.
type seoItemRoute struct {
	ID                 int64    `json:"id"`
	EntityType         string   `json:"entity_type"`
	EntityID           int64    `json:"entity_id"`
	LegacyNum          int64    `json:"legacy_num"`
	Slug               string   `json:"slug"`
	Path               string   `json:"path"`
	Name               string   `json:"name"`
	NameEN             string   `json:"name_en"`
	Description        string   `json:"description"`
	DescriptionEN      string   `json:"description_en"`
	Price              *float64 `json:"price"`
	Allergens          []string `json:"allergens"`
	Photo              string   `json:"photo"`
	Section            string   `json:"section"`
	MenuTitle          string   `json:"menu_title"`
	MenuPath           string   `json:"menu_path"`
	Tipo               string   `json:"tipo"`
	Bodega             string   `json:"bodega"`
	DenominacionOrigen string   `json:"denominacion_origen"`
	Graduacion         *float64 `json:"graduacion"`
	Anyo               string   `json:"anyo"`
	SEOTitle           string   `json:"seo_title"`
	SEODescription     string   `json:"seo_description"`
	Active             bool     `json:"active"`
	HasContent         bool     `json:"has_content"`
	UpdatedAt          string   `json:"updated_at"`
	RouteUpdatedAt     string   `json:"route_updated_at"`
}

// seoRouteRow is a row of the seo_item_routes registry.
type seoRouteRow struct {
	id             int64
	entityType     string
	entityID       int64
	slug           string
	slugLocked     bool
	seoTitle       string
	seoDescription string
	active         bool
	updatedAt      string
	// Coordination id: seo_item_slug_repair_v1 - slug before a repair; the
	// old URL is kept as an alias that 301-redirects to the new one.
	previousSlug string
	// aliases are the old slugs of the route.
	aliases []string
	// age is the time since the route was created, by the database clock.
	age time.Duration
	// Coordination id: seo_item_persistent_pages_v1 - last published content
	// and name key used to relink a re-added dish.
	snapshot string
	nameKey  string
}

// slugifySeoItem turns a dish or wine name into a URL slug: lowercase, no
// accents, no punctuation and no broken words. Only the first line of a name
// with variants is used, and the result is cut at a word boundary.
func slugifySeoItem(name string) string {
	slug := cutSeoSlugAtWord(seoItemWords(name), seoItemSlugLimit)
	if slug == "" {
		slug = "plato"
	}
	return slug
}

// seoItemWords is the whole first line of a name in slug form, without limit.
func seoItemWords(name string) string {
	first := name
	if index := strings.IndexAny(first, "\r\n"); index >= 0 {
		first = first[:index]
	}
	value := seoItemSlugReplacer.Replace(strings.ToLower(strings.TrimSpace(first)))
	var b strings.Builder
	prevDash := false
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
			continue
		}
		if unicode.IsSpace(r) || strings.ContainsRune("-_/.,;:'\"()[]&+", r) {
			if !prevDash {
				b.WriteByte('-')
				prevDash = true
			}
		}
	}
	return strings.Trim(b.String(), "-")
}

// cutSeoSlugAtWord shortens a slug to the limit without ever cutting a word.
func cutSeoSlugAtWord(slug string, limit int) string {
	if len(slug) <= limit {
		return slug
	}
	cut := strings.Trim(slug[:limit], "-")
	if index := strings.LastIndex(cut, "-"); index > 0 {
		cut = cut[:index]
	}
	return strings.Trim(cut, "-")
}

// slugifySeoItemLegacy is the first version of the algorithm. It is kept only
// to recognise the slugs that were generated with it, so they can be repaired
// once without touching the routes that are already correct.
func slugifySeoItemLegacy(name string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(name)) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	slug := strings.Trim(b.String(), "-")
	for strings.Contains(slug, "--") {
		slug = strings.ReplaceAll(slug, "--", "-")
	}
	if len(slug) > 90 {
		slug = strings.Trim(slug[:90], "-")
	}
	if slug == "" {
		slug = "plato"
	}
	return slug
}

// legacySeoSlug reports whether the first algorithm split the words of the name
// in a stored slug (c-ctel-de-pulpo), including the numeric suffix that
// resolved a collision between two different names.
func legacySeoSlug(stored, name string) bool {
	legacy := slugifySeoItemLegacy(name)
	return !strings.HasPrefix(seoItemWords(name), legacy) && numberedSeoSlug(stored, legacy)
}

func seoItemPath(entityType, slug string) string {
	if entityType == seoItemTypeWine {
		return "/vinos/" + slug
	}
	return "/platos/" + slug
}

// seoMenuPath mirrors the frontend menuPath(): the SEO slug wins, otherwise
// the id and the computed slug of the menu.
func seoMenuPath(menuID int64, menuTitle, seoSlug string) string {
	if seoSlug != "" {
		return "/menu/" + url.PathEscape(seoSlug)
	}
	return "/menu/" + strconv.FormatInt(menuID, 10) + "/" + url.PathEscape(buildPublicMenuSlug(menuTitle, menuID))
}

// seoDishSources loads the dishes of the public carta menus whose active flag
// matches: 1 for the published routes, 0 for the unavailable ones.
// Coordination id: seo_item_persistent_pages_v1 - active < 0 loads every dish
// of the restaurant, in any menu and any state, to keep the content of the
// pages whose dish is no longer published.
func (s *Server) seoDishSources(ctx context.Context, restaurantID int, active int) ([]seoItemSource, error) {
	filter := `
		  AND d.active = ?
		  AND m.active = 1
		  AND m.is_draft = 0
		  AND COALESCE(m.menu_public_active, 1) = 1
		  AND m.menu_type IN (1, 2)`
	args := []any{restaurantID, active}
	if active < 0 {
		filter, args = "", []any{restaurantID}
	}
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT d.id,
		       d.title_snapshot,
		       COALESCE(d.description_snapshot, ''),
		       COALESCE(d.description_enabled, 1),
		       d.allergens_json,
		       d.foto_path,
		       d.price,
		       d.supplement_enabled,
		       d.supplement_price,
		       COALESCE(s.title, ''),
		       COALESCE(s.display_title, ''),
		       m.id,
		       COALESCE(m.menu_title, ''),
		       COALESCE(m.seo_slug, ''),
		       CASE WHEN m.active = 1 AND m.is_draft = 0 AND COALESCE(m.menu_public_active, 1) = 1 THEN 1 ELSE 0 END,
		       COALESCE(d.updated_at, '')
		FROM group_menu_section_dishes_v2 d
		JOIN menus m ON m.id = d.menu_id AND m.restaurant_id = d.restaurant_id
		LEFT JOIN group_menu_sections_v2 s ON s.id = d.section_id AND s.restaurant_id = d.restaurant_id
		WHERE d.restaurant_id = ?`+filter+`
		ORDER BY m.menu_type ASC, m.id ASC, d.position ASC, d.id ASC
	`, `
		SELECT d.id,
		       d.title_snapshot,
		       COALESCE(d.description_snapshot, ''),
		       COALESCE(d.description_enabled, 1),
		       CAST(d.allergens_json AS text),
		       d.foto_path,
		       d.price,
		       d.supplement_enabled,
		       d.supplement_price,
		       COALESCE(s.title, ''),
		       COALESCE(s.display_title, ''),
		       m.id,
		       COALESCE(m.menu_title, ''),
		       COALESCE(m.seo_slug, ''),
		       CASE WHEN m.active = 1 AND m.is_draft = 0 AND COALESCE(m.menu_public_active, 1) = 1 THEN 1 ELSE 0 END,
		       COALESCE(to_char(d.updated_at AT TIME ZONE 'UTC', 'YYYY-MM-DD HH24:MI:SS'), '')
		FROM group_menu_section_dishes_v2 d
		JOIN menus m ON m.id = d.menu_id AND m.restaurant_id = d.restaurant_id
		LEFT JOIN group_menu_sections_v2 s ON s.id = d.section_id AND s.restaurant_id = d.restaurant_id
		WHERE d.restaurant_id = ?`+filter+`
		ORDER BY m.menu_type ASC, m.id ASC, d.position ASC, d.id ASC
	`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sources := make([]seoItemSource, 0, 128)
	ids := make([]int64, 0, 128)
	for rows.Next() {
		var (
			source             seoItemSource
			descriptionEnabled int
			allergensRaw       sql.NullString
			fotoPath           sql.NullString
			priceRaw           sql.NullFloat64
			supplementInt      int
			supplementRaw      sql.NullFloat64
			sectionTitle       string
			displayTitle       string
			menuID             int64
			menuSEO            string
			menuPublic         int
			dishUpdated        string
		)
		if err := rows.Scan(
			&source.entityID,
			&source.name,
			&source.description,
			&descriptionEnabled,
			&allergensRaw,
			&fotoPath,
			&priceRaw,
			&supplementInt,
			&supplementRaw,
			&sectionTitle,
			&displayTitle,
			&menuID,
			&source.menuTitle,
			&menuSEO,
			&menuPublic,
			&dishUpdated,
		); err != nil {
			return nil, err
		}
		if descriptionEnabled == 0 {
			source.description = ""
		}
		source.entityType = seoItemTypeDish
		source.updatedAt = dishUpdated
		source.allergens = anySliceToStringList(decodeJSONOrFallback(allergensRaw.String, []any{}))
		if priceRaw.Valid {
			value := priceRaw.Float64
			source.price = &value
		}
		if supplementInt != 0 && supplementRaw.Valid {
			value := supplementRaw.Float64
			source.supplementPrice = &value
		}
		if fotoPath.Valid && strings.TrimSpace(fotoPath.String) != "" {
			source.photo = s.bunnyPullURL(ctx, restaurantID, fotoPath.String)
		}
		source.section = strings.TrimSpace(displayTitle)
		if source.section == "" {
			source.section = strings.TrimSpace(sectionTitle)
		}
		source.menuPath = seoMenuPath(menuID, source.menuTitle, menuSEO)
		if menuPublic == 0 {
			// The menu is not public: the page must not link to it.
			source.menuPath = ""
		}
		sources = append(sources, source)
		ids = append(ids, source.entityID)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	translations, _ := s.loadTranslations(ctx, restaurantID, entitySectionDishes, ids, translationLang)
	for i := range sources {
		if tr, ok := translations[sources[i].entityID]; ok {
			sources[i].nameEN = translationOr(tr, "title")
			sources[i].descriptionEN = translationOr(tr, "description")
		}
	}
	return sources, nil
}

// seoWineSources loads the wines of the (global) wine list whose active flag matches.
func (s *Server) seoWineSources(ctx context.Context, restaurantID int, active int) ([]seoItemSource, error) {
	// Coordination id: seo_item_persistent_pages_v1 - active < 0: every wine.
	filter, args := ` AND w.active = ?`, []any{restaurantID, active}
	if active < 0 {
		filter, args = "", []any{restaurantID}
	}
	rows, err := s.db.QueryContext(ctx, nativeSQL(`
		SELECT w.id,
		       w.nombre,
		       COALESCE(w.descripcion, ''),
		       w.precio,
		       w.foto_path,
		       COALESCE(w.tipo, ''),
		       COALESCE(w.bodega, ''),
		       COALESCE(w.denominacion_origen, ''),
		       w.graduacion,
		       COALESCE(w.anyo, ''),
		       COALESCE(l.legacy_num, 0),
		       COALESCE(w.updated_at, '')
		FROM group_menu_wines_v2 w
		LEFT JOIN legacy_wine_map l ON l.restaurant_id = w.restaurant_id AND l.v2_wine_id = w.id
		WHERE w.restaurant_id = ?`+filter+`
		ORDER BY w.tipo ASC, w.position ASC, w.id ASC
	`, `
		SELECT w.id,
		       w.nombre,
		       COALESCE(w.descripcion, ''),
		       w.precio,
		       w.foto_path,
		       COALESCE(w.tipo, ''),
		       COALESCE(w.bodega, ''),
		       COALESCE(w.denominacion_origen, ''),
		       w.graduacion,
		       COALESCE(w.anyo, ''),
		       COALESCE(l.legacy_num, 0),
		       to_char(w.updated_at, 'YYYY-MM-DD HH24:MI:SS')
		FROM group_menu_wines_v2 w
		LEFT JOIN legacy_wine_map l ON l.restaurant_id = w.restaurant_id AND l.v2_wine_id = w.id
		WHERE w.restaurant_id = ?`+filter+`
		ORDER BY w.tipo COLLATE "es-x-icu" ASC, w.position ASC, w.id ASC
	`), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	sources := make([]seoItemSource, 0, 64)
	legacyIDs := make([]int64, 0, 64)
	legacyByEntity := make(map[int64]int64, 64)
	for rows.Next() {
		var (
			source     seoItemSource
			priceRaw   sql.NullFloat64
			fotoPath   sql.NullString
			graduation sql.NullFloat64
			legacyNum  int64
			updatedAt  string
		)
		if err := rows.Scan(
			&source.entityID,
			&source.name,
			&source.description,
			&priceRaw,
			&fotoPath,
			&source.tipo,
			&source.bodega,
			&source.denominacion,
			&graduation,
			&source.anyo,
			&legacyNum,
			&updatedAt,
		); err != nil {
			return nil, err
		}
		source.entityType = seoItemTypeWine
		source.updatedAt = updatedAt
		source.allergens = []string{}
		source.legacyNum = legacyNum
		if priceRaw.Valid {
			value := priceRaw.Float64
			source.price = &value
		}
		if graduation.Valid {
			value := graduation.Float64
			source.graduacion = &value
		}
		if fotoPath.Valid && strings.TrimSpace(fotoPath.String) != "" {
			source.photo = s.bunnyPullURL(ctx, restaurantID, fotoPath.String)
		}
		sources = append(sources, source)
		if legacyNum > 0 {
			legacyIDs = append(legacyIDs, legacyNum)
			legacyByEntity[source.entityID] = legacyNum
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	translations, _ := s.loadTranslations(ctx, restaurantID, entityVinos, legacyIDs, translationLang)
	for i := range sources {
		legacyNum, ok := legacyByEntity[sources[i].entityID]
		if !ok {
			continue
		}
		tr, ok := translations[legacyNum]
		if !ok {
			continue
		}
		if name := translationOr(tr, "nombre"); name != "" {
			sources[i].nameEN = name
		}
		if description := translationOr(tr, "descripcion"); description != "" {
			sources[i].descriptionEN = description
		}
		if bodega := translationOr(tr, "bodega"); bodega != "" {
			sources[i].bodega = bodega
		}
		if denominacion := translationOr(tr, "denominacion_origen"); denominacion != "" {
			sources[i].denominacion = denominacion
		}
	}
	return sources, nil
}

// loadSeoRouteRows reads the registry of routes for a restaurant.
func (s *Server) loadSeoRouteRows(ctx context.Context, restaurantID int) ([]seoRouteRow, error) {
	return loadSeoRouteRowsFrom(ctx, s.db, restaurantID)
}

type seoRouteQuerier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

func loadSeoRouteRowsFrom(ctx context.Context, q seoRouteQuerier, restaurantID int) ([]seoRouteRow, error) {
	aliases, err := loadSeoItemRouteAliases(ctx, q, restaurantID)
	if err != nil {
		return nil, err
	}
	aliasesByRoute := make(map[int64][]string, len(aliases))
	for _, alias := range aliases {
		aliasesByRoute[alias.routeID] = append(aliasesByRoute[alias.routeID], alias.slug)
	}
	// PG: updated_at is a naive DATETIME (COALESCE(datetime,'') renders the
	// MySQL text form). Coordination id: seo_item_persistent_pages_v1 - the
	// snapshot and the name key. The age is computed by the database, which
	// wrote created_at with the same clock and zone (the session in MySQL, UTC
	// in PG).
	rows, err := q.QueryContext(ctx, portableSQL(sqlFragment(`
		SELECT r.id, r.entity_type, r.entity_id, r.slug, r.slug_locked, COALESCE(r.seo_title, ''), COALESCE(r.seo_description, ''), r.active, COALESCE(r.updated_at, ''),
		       COALESCE(r.snapshot_json, ''), COALESCE(r.name_key, ''), TIMESTAMPDIFF(SECOND, r.created_at, NOW())
		FROM seo_item_routes r
		WHERE r.restaurant_id = ?
		ORDER BY r.id ASC
	`, `
		SELECT r.id, r.entity_type, r.entity_id, r.slug, r.slug_locked, COALESCE(r.seo_title, ''), COALESCE(r.seo_description, ''), r.active, to_char(r.updated_at, 'YYYY-MM-DD HH24:MI:SS'),
		       COALESCE(r.snapshot_json, ''), COALESCE(r.name_key, ''), CAST(FLOOR(EXTRACT(EPOCH FROM (statement_timestamp() AT TIME ZONE 'UTC') - r.created_at)) AS bigint)
		FROM seo_item_routes r
		WHERE r.restaurant_id = ?
		ORDER BY r.id ASC
	`)), restaurantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]seoRouteRow, 0, 256)
	for rows.Next() {
		var row seoRouteRow
		var active int
		var slugLocked int
		var ageSeconds sql.NullInt64
		if err := rows.Scan(&row.id, &row.entityType, &row.entityID, &row.slug, &slugLocked, &row.seoTitle, &row.seoDescription, &active, &row.updatedAt, &row.snapshot, &row.nameKey, &ageSeconds); err != nil {
			return nil, err
		}
		row.active = active != 0
		row.slugLocked = slugLocked != 0
		row.aliases = aliasesByRoute[row.id]
		// Without a creation date the route counts as an old one.
		row.age = seoItemTypingWindow
		if ageSeconds.Valid {
			row.age = time.Duration(ageSeconds.Int64) * time.Second
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// seoItemRoutes computes the routes of every active dish and wine, keeping the
// slug of the ones that already have a route and creating the missing ones.
// It returns the routes, the rows that must be inserted, the rows whose slug
// must be repaired and the entity keys of the routes that stay published.
func seoItemRoutes(existing []seoRouteRow, sources []seoItemSource) (routes []seoItemRoute, inserts []seoRouteRow, updates []seoRouteRow, usedKeys []string) {
	byID := make(map[string]seoRouteRow, len(existing))
	bySlug := make(map[string]seoRouteRow, len(existing))
	byName := make(map[string]seoRouteRow, len(existing))
	owners := newSeoSlugOwners(existing)
	// changed holds the routes moved in this pass: a second dish of the same
	// page must see the new slug, not repair it again.
	changed := map[int64]seoRouteRow{}
	live := make(map[string]bool, len(sources))
	for _, source := range sources {
		live[seoRouteKey(source.entityType, source.entityID)] = true
	}
	for _, row := range existing {
		byID[seoRouteKey(row.entityType, row.entityID)] = row
		bySlug[seoSlugKey(row.entityType, row.slug)] = row
		// The oldest route of a name wins (rows come ordered by id).
		if key := seoSlugKey(row.entityType, seoRowNameKey(row)); !seoPlaceholderSlugs[seoRowNameKey(row)] {
			if _, taken := byName[key]; !taken {
				byName[key] = row
			}
		}
	}

	for _, source := range sources {
		if seoPlaceholderName(source.name) {
			continue
		}
		key := seoRouteKey(source.entityType, source.entityID)
		row, found := byID[key]
		if !found {
			slug := slugifySeoItem(source.name)
			existingRow, clash := byName[seoSlugKey(source.entityType, slug)]
			if !clash {
				existingRow, clash = bySlug[seoSlugKey(source.entityType, slug)]
			}
			if clash {
				// Same name, another entity (the same dish in two menus, or a
				// dish removed and added again): one page, the old URL.
				row = existingRow
				if current, ok := changed[row.id]; ok {
					row = current
				}
				// Coordination id: seo_item_persistent_pages_v1 - the route
				// follows the live dish when its own entity is gone, so the
				// next sync finds it by id.
				if row.id > 0 && !live[seoRouteKey(row.entityType, row.entityID)] {
					delete(byID, seoRouteKey(row.entityType, row.entityID))
					row.entityID = source.entityID
					byID[key] = row
					byName[seoSlugKey(row.entityType, slug)] = row
					bySlug[seoSlugKey(row.entityType, row.slug)] = row
					changed[row.id] = row
					updates = append(updates, row)
				}
			} else {
				row = seoRouteRow{
					entityType: source.entityType,
					entityID:   source.entityID,
					slug:       owners.claim(source.entityType, source.name, seoNewRouteOwner),
					active:     true,
				}
				bySlug[seoSlugKey(source.entityType, row.slug)] = row
				// Two dishes with the same name in one pass share the page,
				// also when its slug is not the name key.
				byName[seoSlugKey(source.entityType, slug)] = row
				inserts = append(inserts, row)
			}
		}
		// A slug written by hand in the backoffice is never touched. A slug
		// that the first algorithm split at the accents is repaired once.
		// Coordination id: seo_item_slug_repair_v1 - a slug frozen while the
		// name was still being typed in the backoffice (zambur, plato...) is
		// repaired too; the old URL becomes a 301 alias. See the rules in
		// seo_item_slug_repair.go.
		if row.id > 0 && !row.slugLocked && !settledSeoSlug(row.slug, source.name) &&
			((len(row.aliases) == 0 && legacySeoSlug(row.slug, source.name)) ||
				(row.entityID == source.entityID && owners.incomplete(row, source.name))) {
			row = owners.repair(row, source.name)
			byID[seoRouteKey(row.entityType, row.entityID)] = row
			bySlug[seoSlugKey(row.entityType, row.slug)] = row
			changed[row.id] = row
			updates = append(updates, row)
		}
		usedKeys = append(usedKeys, seoRouteKey(row.entityType, row.entityID))
		routes = append(routes, buildSeoItemRoute(row, source, true))
	}
	return routes, inserts, updates, usedKeys
}

// seoDescriptionKey identifies a description long enough to be specific to one
// dish (two pages with it are the same dish). Coordination id:
// seo_item_persistent_pages_v1
func seoDescriptionKey(entityType, description string) string {
	value := strings.Join(strings.Fields(strings.ToLower(description)), " ")
	if len(value) < 40 {
		return ""
	}
	return entityType + "/" + value
}

// seoRowNameKey is the name key of a route: the stored one, or the one of its
// snapshot name, or its slug for the routes created before the snapshots.
// Coordination id: seo_item_persistent_pages_v1
func seoRowNameKey(row seoRouteRow) string {
	if row.nameKey != "" {
		return row.nameKey
	}
	if snap, ok := decodeSeoItemSnapshot(row.snapshot); ok && snap.Name != "" {
		return slugifySeoItem(snap.Name)
	}
	return row.slug
}

// seoItemSnapshot is the content a route last published. It is what the page
// shows once the dish or the wine is no longer in the carta.
// Coordination id: seo_item_persistent_pages_v1
type seoItemSnapshot struct {
	Name            string   `json:"name"`
	NameEN          string   `json:"name_en,omitempty"`
	Description     string   `json:"description,omitempty"`
	DescriptionEN   string   `json:"description_en,omitempty"`
	Price           *float64 `json:"price,omitempty"`
	Allergens       []string `json:"allergens,omitempty"`
	Photo           string   `json:"photo,omitempty"`
	Section         string   `json:"section,omitempty"`
	MenuTitle       string   `json:"menu_title,omitempty"`
	MenuPath        string   `json:"menu_path,omitempty"`
	Tipo            string   `json:"tipo,omitempty"`
	Bodega          string   `json:"bodega,omitempty"`
	Denominacion    string   `json:"denominacion,omitempty"`
	Graduacion      *float64 `json:"graduacion,omitempty"`
	Anyo            string   `json:"anyo,omitempty"`
	SupplementPrice *float64 `json:"supplement_price,omitempty"`
	LegacyNum       int64    `json:"legacy_num,omitempty"`
	UpdatedAt       string   `json:"updated_at,omitempty"`
}

func encodeSeoItemSnapshot(source seoItemSource) string {
	data, err := json.Marshal(seoItemSnapshot{
		Name: source.name, NameEN: source.nameEN, Description: source.description, DescriptionEN: source.descriptionEN,
		Price: source.price, Allergens: source.allergens, Photo: source.photo, Section: source.section,
		MenuTitle: source.menuTitle, MenuPath: source.menuPath, Tipo: source.tipo, Bodega: source.bodega,
		Denominacion: source.denominacion, Graduacion: source.graduacion, Anyo: source.anyo,
		SupplementPrice: source.supplementPrice, LegacyNum: source.legacyNum, UpdatedAt: source.updatedAt,
	})
	if err != nil {
		return ""
	}
	return string(data)
}

func decodeSeoItemSnapshot(raw string) (seoItemSnapshot, bool) {
	var snap seoItemSnapshot
	if strings.TrimSpace(raw) == "" || json.Unmarshal([]byte(raw), &snap) != nil {
		return snap, false
	}
	return snap, true
}

// seoSourceFromRow rebuilds the content of a route whose dish or wine is no
// longer loaded: from its snapshot or, for the routes created before the
// snapshots existed, from its slug (the page still answers 200).
func seoSourceFromRow(row seoRouteRow) seoItemSource {
	source := seoItemSource{entityType: row.entityType, entityID: row.entityID, allergens: []string{}}
	if snap, ok := decodeSeoItemSnapshot(row.snapshot); ok {
		source.name, source.nameEN, source.description, source.descriptionEN = snap.Name, snap.NameEN, snap.Description, snap.DescriptionEN
		source.price, source.photo, source.section = snap.Price, snap.Photo, snap.Section
		source.menuTitle, source.menuPath, source.tipo, source.bodega = snap.MenuTitle, snap.MenuPath, snap.Tipo, snap.Bodega
		source.denominacion, source.graduacion, source.anyo = snap.Denominacion, snap.Graduacion, snap.Anyo
		source.supplementPrice, source.legacyNum, source.updatedAt = snap.SupplementPrice, snap.LegacyNum, snap.UpdatedAt
		if snap.Allergens != nil {
			source.allergens = snap.Allergens
		}
	}
	if strings.TrimSpace(source.name) == "" {
		name := strings.ReplaceAll(row.slug, "-", " ")
		if name != "" {
			name = strings.ToUpper(name[:1]) + name[1:]
		}
		source.name = name
	}
	return source
}

// seoItemSnapshotUpdates returns the routes whose stored snapshot or name key
// differ from the live content of the entity that owns them. Only the owner
// writes, so two dishes sharing a page never overwrite each other on every
// request. Coordination id: seo_item_persistent_pages_v1
func seoItemSnapshotUpdates(existing []seoRouteRow, sources []seoItemSource) []seoRouteRow {
	byID := make(map[string]seoRouteRow, len(existing))
	for _, row := range existing {
		byID[seoRouteKey(row.entityType, row.entityID)] = row
	}
	out := []seoRouteRow{}
	seen := map[int64]bool{}
	for _, source := range sources {
		row, ok := byID[seoRouteKey(source.entityType, source.entityID)]
		// A name that is being retyped keeps the last published content.
		if !ok || seen[row.id] || seoPlaceholderName(source.name) {
			continue
		}
		seen[row.id] = true
		snapshot, nameKey := encodeSeoItemSnapshot(source), slugifySeoItem(source.name)
		if snapshot == "" || (snapshot == row.snapshot && nameKey == row.nameKey) {
			continue
		}
		row.snapshot, row.nameKey = snapshot, nameKey
		out = append(out, row)
	}
	return out
}

// saveSeoItemSnapshots stores the snapshots computed by seoItemSnapshotUpdates.
func (s *Server) saveSeoItemSnapshots(ctx context.Context, restaurantID int, rows []seoRouteRow) {
	for _, row := range rows {
		if _, err := s.db.ExecContext(ctx, portableSQL(`
			UPDATE seo_item_routes SET snapshot_json = ?, name_key = ? WHERE restaurant_id = ? AND id = ?
		`), row.snapshot, row.nameKey, restaurantID, row.id); err != nil {
			log.Printf("[seo_item_persistent_pages_v1] snapshot restaurant=%d route=%d: %v", restaurantID, row.id, err)
		}
	}
	if len(rows) > 0 {
		log.Printf("[seo_item_persistent_pages_v1] restaurant=%d snapshots=%d", restaurantID, len(rows))
	}
}

func buildSeoItemRoute(row seoRouteRow, source seoItemSource, active bool) seoItemRoute {
	return seoItemRoute{
		ID:                 row.id,
		EntityType:         source.entityType,
		EntityID:           source.entityID,
		LegacyNum:          source.legacyNum,
		Slug:               row.slug,
		Path:               seoItemPath(source.entityType, row.slug),
		Name:               source.name,
		NameEN:             source.nameEN,
		Description:        source.description,
		DescriptionEN:      source.descriptionEN,
		Price:              source.price,
		Allergens:          source.allergens,
		Photo:              source.photo,
		Section:            source.section,
		MenuTitle:          source.menuTitle,
		MenuPath:           source.menuPath,
		Tipo:               source.tipo,
		Bodega:             source.bodega,
		DenominacionOrigen: source.denominacion,
		Graduacion:         source.graduacion,
		Anyo:               source.anyo,
		SEOTitle:           row.seoTitle,
		SEODescription:     row.seoDescription,
		Active:             active,
		HasContent:         strings.TrimSpace(source.description) != "" || strings.TrimSpace(source.photo) != "",
		UpdatedAt:          source.updatedAt,
		RouteUpdatedAt:     row.updatedAt,
	}
}

func seoRouteKey(entityType string, entityID int64) string {
	return entityType + "/" + strconv.FormatInt(entityID, 10)
}

func seoSlugKey(entityType, slug string) string {
	return entityType + "/" + slug
}

// persistSeoItemRoutes writes the new routes, publishes the ones that are still in the carta and unpublishes the ones
// that are gone.
func (s *Server) persistSeoItemRoutes(ctx context.Context, restaurantID int, inserts []seoRouteRow, usedKeys []string) error {
	for _, row := range inserts {
		if err := retrySeoWrite(ctx, sqldb.IsDeadlock, func() error { return s.insertSeoItemRoute(ctx, restaurantID, row) }); err != nil {
			return err
		}
	}
	if len(usedKeys) == 0 {
		// Nothing published (empty carta): keep every route as it is.
		return nil
	}
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(usedKeys)), ",")
	args := make([]any, 0, len(usedKeys)+1)
	args = append(args, restaurantID)
	for _, key := range usedKeys {
		args = append(args, key)
	}
	update := func(query string) error {
		return retrySeoWrite(ctx, sqldb.IsDeadlock, func() error {
			_, err := s.db.ExecContext(ctx, query, args...)
			return err
		})
	}
	// CONCAT over NOT NULL columns: identical on both engines (PG CONCAT of a
	// bigint renders its decimal text). Empty usedKeys -> "IN ()" is a syntax
	// error on both, as in the source.
	if err := update(portableSQL(`
		UPDATE seo_item_routes SET active = 1, inactive_since = NULL
		WHERE restaurant_id = ? AND (active <> 1 OR inactive_since IS NOT NULL) AND CONCAT(entity_type, '/', entity_id) IN (` + placeholders + `)
	`)); err != nil {
		return err
	}
	if err := update(portableSQL(sqlFragment(`
		UPDATE seo_item_routes SET active = 0, inactive_since = NOW()
		WHERE restaurant_id = ? AND active = 1 AND CONCAT(entity_type, '/', entity_id) NOT IN (`+placeholders+`)
	`, `
		UPDATE seo_item_routes SET active = 0, inactive_since = (date_trunc('second', statement_timestamp()) AT TIME ZONE 'UTC')
		WHERE restaurant_id = ? AND active = 1 AND CONCAT(entity_type, '/', entity_id) NOT IN (`+placeholders+`)
	`))); err != nil {
		return err
	}
	return nil
}

// insertSeoItemRoute is the source "INSERT ... ON DUPLICATE KEY UPDATE
// active = 1". MySQL fires the update for a collision on ANY unique key of
// seo_item_routes: uniq_seo_item_route (restaurant_id, entity_type,
// entity_id) or uniq_seo_item_slug (restaurant_id, entity_type, slug),
// updating the first conflicting row (route key checked before slug key).
// PG ON CONFLICT takes one target, so the PG branch inserts with a
// target-less DO NOTHING (any unique key) and, when nothing was inserted,
// sets active = 1 on the conflicting row, preferring the route-key row. Two
// statements; superseded by seo_route_upsert_tx_v1 below (one tx).
func (s *Server) insertSeoItemRoute(ctx context.Context, restaurantID int, row seoRouteRow) error {
	if sqlDialect != sqldb.Postgres {
		_, err := s.db.ExecContext(ctx, mysqlOnlySQL(`
			INSERT INTO seo_item_routes (restaurant_id, entity_type, entity_id, slug, active)
			VALUES (?, ?, ?, ?, 1)
			ON DUPLICATE KEY UPDATE active = 1
		`), restaurantID, row.entityType, row.entityID, row.slug)
		return err
	}
	// seo_route_upsert_tx_v1: MySQL InnoDB checks unique keys in index order
	// (PRIMARY, uniq_seo_item_route, uniq_seo_item_slug - migration 201) and
	// ODKU updates the first conflicting row. PG, in one tx:
	//  1. INSERT .. ON CONFLICT (route key) DO UPDATE SET active = 1 - a route
	//     conflict is resolved atomically on the locked route row (slug is not
	//     changed, so the slug key is not re-checked), exactly MySQL's first key;
	//  2. a slug-key 23505 (no route row) rolls back to the savepoint and sets
	//     active = 1 on the slug row. If that row vanished concurrently (0 rows),
	//     retry once from 1 (MySQL would then insert). Both keys include
	//     restaurant_id: no cross-tenant row is reachable.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for attempt := 0; attempt < 2; attempt++ {
		err = sqldb.TxStatementScope(ctx, sqlDialect, tx, func() error {
			_, e := tx.ExecContext(ctx, pgOnlySQL(`
				INSERT INTO seo_item_routes (restaurant_id, entity_type, entity_id, slug, active)
				VALUES (?, ?, ?, ?, 1)
				ON CONFLICT (restaurant_id, app.norm(entity_type), entity_id) DO UPDATE SET active = 1
			`), restaurantID, row.entityType, row.entityID, row.slug)
			return e
		})
		if err == nil {
			return tx.Commit()
		}
		if !sqldb.IsUniqueViolationOn(err, "uniq_seo_item_slug", "ix__seo_item_routes__uniq_seo_item_slug") {
			return err
		}
		res, uerr := tx.ExecContext(ctx, pgOnlySQL(`
			UPDATE seo_item_routes SET active = 1
			WHERE restaurant_id = ? AND app.norm(entity_type) = app.norm(?) AND app.norm_ascii(slug) = app.norm_ascii(?)
		`), restaurantID, row.entityType, row.slug)
		if uerr != nil {
			return uerr
		}
		if n, _ := res.RowsAffected(); n > 0 {
			return tx.Commit()
		}
	}
	return fmt.Errorf("seo route upsert: conflicting slug row changed concurrently")
}

// seoItemRoutesPayload syncs the registry and returns the public routes.
func (s *Server) seoItemRoutesPayload(ctx context.Context, restaurantID int) ([]seoItemRoute, error) {
	sources, err := s.seoDishSources(ctx, restaurantID, 1)
	if err != nil {
		return nil, err
	}
	wines, err := s.seoWineSources(ctx, restaurantID, 1)
	if err != nil {
		return nil, err
	}
	sources = append(sources, wines...)

	existing, err := s.loadSeoRouteRows(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	routes, inserts, updates, usedKeys := seoItemRoutes(existing, sources)
	if len(updates) > 0 {
		if err := s.changeSeoItemSlugs(ctx, restaurantID, func(rows []seoRouteRow) ([]seoRouteRow, error) {
			_, _, updates, _ := seoItemRoutes(rows, sources)
			return updates, nil
		}, nil); err != nil {
			return nil, err
		}
	}
	if err := s.persistSeoItemRoutes(ctx, restaurantID, inserts, usedKeys); err != nil {
		return nil, err
	}
	// Reload the registry so the published routes carry the identifiers that
	// the database assigned to the rows created in this very call.
	existing, err = s.loadSeoRouteRows(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	routes, _, _, _ = seoItemRoutes(existing, sources)
	// The published path is always the stored one, even if the names changed
	// in another request since this one read them.
	storedSlugs := make(map[int64]string, len(existing))
	for _, row := range existing {
		storedSlugs[row.id] = row.slug
	}
	for i := range routes {
		if slug := storedSlugs[routes[i].ID]; slug != "" {
			routes[i].Slug, routes[i].Path = slug, seoItemPath(routes[i].EntityType, slug)
		}
	}
	// Coordination id: seo_item_persistent_pages_v1 - keep the last published
	// content of every route, so its page survives the dish.
	s.saveSeoItemSnapshots(ctx, restaurantID, seoItemSnapshotUpdates(existing, sources))
	return routes, nil
}

// seoInactiveItemRoutes resolves the unpublished routes. Every one keeps a
// live page (200, "not in the carta right now") with the current content of
// its dish or wine, or the last one it published. A route created before the
// snapshots whose entity no longer exists redirects (301) to the live page of
// the same name when there is one; there is no 410 for a dish page.
// Coordination id: seo_item_persistent_pages_v1 (replaces seo_item_unavailable_v1)
func (s *Server) seoInactiveItemRoutes(ctx context.Context, restaurantID int) (unavailable []seoItemRoute, redirects map[string]string, gone []string, err error) {
	rows, err := s.loadSeoRouteRows(ctx, restaurantID)
	if err != nil {
		return nil, nil, nil, err
	}
	dishes, err := s.seoDishSources(ctx, restaurantID, -1)
	if err != nil {
		return nil, nil, nil, err
	}
	wines, err := s.seoWineSources(ctx, restaurantID, -1)
	if err != nil {
		return nil, nil, nil, err
	}
	sources := make(map[string]seoItemSource, len(dishes)+len(wines))
	for _, source := range append(dishes, wines...) {
		key := seoRouteKey(source.entityType, source.entityID)
		if _, seen := sources[key]; !seen {
			sources[key] = source
		}
	}
	// Coordination id: seo_item_slug_repair_v1 - the pages out of the carta are
	// repaired too.
	repairs := func(rows []seoRouteRow) ([]seoRouteRow, error) { return seoInactiveSlugRepairs(rows, sources), nil }
	if pending, _ := repairs(rows); len(pending) > 0 {
		if err := s.changeSeoItemSlugs(ctx, restaurantID, repairs, nil); err != nil {
			return nil, nil, nil, err
		}
		if rows, err = s.loadSeoRouteRows(ctx, restaurantID); err != nil {
			return nil, nil, nil, err
		}
	}
	liveByName := map[string]string{}
	liveByDescription := map[string]string{}
	for _, row := range rows {
		key := seoSlugKey(row.entityType, seoRowNameKey(row))
		if _, taken := liveByName[key]; row.active && !taken {
			liveByName[key] = seoItemPath(row.entityType, row.slug)
		}
		if snap, ok := decodeSeoItemSnapshot(row.snapshot); ok && row.active {
			if d := seoDescriptionKey(row.entityType, snap.Description); d != "" && liveByDescription[d] == "" {
				liveByDescription[d] = seoItemPath(row.entityType, row.slug)
			}
		}
	}
	unavailable = []seoItemRoute{}
	redirects = map[string]string{}
	gone = []string{}
	firstSnapshots := []seoItemSource{}
	// Coordination id: seo_item_one_page_per_name_v1 - two published routes
	// with the same name key are the same dish or wine in two menus: one page,
	// the oldest URL, and the newer one 301s to it. Without this both pages
	// stay indexable with the same <h1>, the same description and a
	// self-referencing canonical, and Search Console reports "Duplicada: Google
	// ha elegido una versión canónica diferente a la del usuario" on the
	// newer one. Rows come ordered by id, so the first published route of a
	// name wins. A slug written by hand in the backoffice (slug_locked) keeps
	// its URL against a rename, not against being a duplicate of another page.
	slugByID := make(map[int64]string, len(rows))
	primaryByName := make(map[string]int64, len(rows))
	for _, row := range rows {
		slugByID[row.id] = row.slug
		if !row.active || seoPlaceholderSlugs[row.slug] {
			continue
		}
		nameKey := seoRowNameKey(row)
		if seoPlaceholderSlugs[nameKey] {
			continue
		}
		key := seoSlugKey(row.entityType, nameKey)
		if first, taken := primaryByName[key]; taken {
			redirects[seoItemPath(row.entityType, row.slug)] = seoItemPath(row.entityType, slugByID[first])
			continue
		}
		primaryByName[key] = row.id
	}
	for _, row := range rows {
		if row.active {
			continue
		}
		path := seoItemPath(row.entityType, row.slug)
		source, ok := sources[seoRouteKey(row.entityType, row.entityID)]
		if seoPlaceholderSlugs[row.slug] {
			// A placeholder ("Nuevo plato") is not a dish: its URL goes to
			// the menu it was in. Coordination id: seo_item_persistent_pages_v1
			target := source.menuPath
			if !ok {
				target = seoSourceFromRow(row).menuPath
			}
			if target == "" && row.entityType == seoItemTypeWine {
				target = "/vinos"
			}
			if target != "" {
				redirects[path] = target
			} else {
				gone = append(gone, path)
			}
			continue
		}
		switch {
		case ok && !seoPlaceholderName(source.name):
			// The entity still exists (switched off or in a hidden menu). When
			// its name is empty or provisional the last published one is used.
			if row.snapshot == "" {
				firstSnapshots = append(firstSnapshots, source)
			} else if snap, has := decodeSeoItemSnapshot(row.snapshot); has && source.menuPath == "" {
				// Keep the link to the menu it was last published in.
				source.menuPath, source.menuTitle = snap.MenuPath, snap.MenuTitle
			}
		case row.snapshot != "":
			source = seoSourceFromRow(row)
		default:
			if target := liveByName[seoSlugKey(row.entityType, seoRowNameKey(row))]; target != "" && target != path {
				redirects[path] = target
				continue
			}
			// Coordination id: seo_item_pages_never_gone_v1 (replaces
			// seo_item_no_snapshot_gone_v1) - once a dish or wine page exists
			// it is never removed, not even when the entity was deleted before
			// the snapshots existed: the page stays live as "not available"
			// with the name rebuilt from its slug, and that content is stored
			// as its snapshot so it never depends on the deleted row again.
			source = seoSourceFromRow(row)
			firstSnapshots = append(firstSnapshots, source)
		}
		if row.entityType == seoItemTypeWine && source.menuPath == "" {
			source.menuPath = "/vinos"
		}
		// The same dish published again under another page (same name): one
		// page, the live one. Coordination id: seo_item_pages_never_gone_v1 -
		// a shared description is not enough: two different dishes with the
		// same text sent one dish page to another dish (hummus -> croqueton).
		if target := liveByName[seoSlugKey(row.entityType, slugifySeoItem(source.name))]; target != "" && target != path {
			redirects[path] = target
			continue
		}
		unavailable = append(unavailable, buildSeoItemRoute(row, source, false))
	}
	// A route switched off before the snapshots existed stores its content
	// the first time it is seen here.
	s.saveSeoItemSnapshots(ctx, restaurantID, seoItemSnapshotUpdates(rows, firstSnapshots))
	// Coordination id: seo_item_slug_repair_v1 - old slugs: 301.
	if aliases, aliasErr := loadSeoItemRouteAliases(ctx, s.db, restaurantID); aliasErr != nil {
		log.Printf("[seo_item_slug_repair_v1] aliases restaurant=%d: %v", restaurantID, aliasErr)
	} else {
		gone = resolveSeoItemAliases(aliases, rows, redirects, gone)
	}
	return unavailable, redirects, gone, nil
}

// seoPublishedItemRoutes drops the routes that are not pages any more: the
// ones that 301 (a duplicate of an older page with the same name, a repaired
// slug, a placeholder) and the ones that answer 410. Coordination id:
// seo_item_one_page_per_name_v1 - the prerender builds the sitemap out of this
// list, and a URL cannot be in the sitemap and redirect at the same time.
func seoPublishedItemRoutes(routes []seoItemRoute, redirects map[string]string, gone []string) []seoItemRoute {
	isGone := make(map[string]bool, len(gone))
	for _, path := range gone {
		isGone[path] = true
	}
	out := make([]seoItemRoute, 0, len(routes))
	for _, route := range routes {
		if isGone[route.Path] {
			continue
		}
		if _, redirected := redirects[route.Path]; redirected {
			continue
		}
		out = append(out, route)
	}
	return out
}

// handlePublicSeoItemRoutes serves the routes the frontend prerenders.
func (s *Server) handlePublicSeoItemRoutes(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Missing restaurant"})
		return
	}
	routes, err := s.seoItemRoutesPayload(r.Context(), restaurantID)
	if err != nil {
		log.Printf("[seo_item_routes] payload failed for restaurant %d: %v", restaurantID, err)
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error reading item routes"})
		return
	}
	unavailable, redirects, gone, err := s.seoInactiveItemRoutes(r.Context(), restaurantID)
	if err != nil {
		log.Printf("[seo_item_persistent_pages_v1] inactive routes failed for restaurant %d: %v", restaurantID, err)
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error reading item routes"})
		return
	}
	// Coordination id: seo_item_one_page_per_name_v1 / seo_item_no_snapshot_gone_v1
	// - a route that redirects or is gone is not a page. It must not reach the
	// prerender, or the next build would bake it into sitemap.xml as a URL
	// that answers 301 or 410 and generate an HTML file for it.
	items := seoPublishedItemRoutes(routes, redirects, gone)
	itemsUnavailable := seoPublishedItemRoutes(unavailable, redirects, gone)
	log.Printf("[seo_item_persistent_pages_v1] restaurant=%d active=%d unavailable=%d redirects=%d gone=%d", restaurantID, len(items), len(itemsUnavailable), len(redirects), len(gone))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "items": items, "unavailable": itemsUnavailable, "redirects": redirects, "gone": gone})
}

// handleBOSeoItemRoutesList lists every route, including the inactive ones.
func (s *Server) handleBOSeoItemRoutesList(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Missing restaurant"})
		return
	}
	routes, err := s.seoItemRoutesPayload(r.Context(), restaurantID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error reading item routes"})
		return
	}
	rows, err := s.loadSeoRouteRows(r.Context(), restaurantID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error reading item routes"})
		return
	}
	inactive := make([]map[string]any, 0)
	activeIDs := make(map[int64]bool, len(routes))
	for _, route := range routes {
		activeIDs[route.ID] = true
	}
	for _, row := range rows {
		if activeIDs[row.id] {
			continue
		}
		inactive = append(inactive, map[string]any{
			"id":          row.id,
			"entity_type": row.entityType,
			"entity_id":   row.entityID,
			"slug":        row.slug,
			"path":        seoItemPath(row.entityType, row.slug),
			"active":      false,
		})
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "items": routes, "inactive": inactive})
}

// handleBOSeoItemRoutesPatch edits the SEO fields of one route.
func (s *Server) handleBOSeoItemRoutesPatch(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Missing restaurant"})
		return
	}
	routeID, err := strconv.ParseInt(chi.URLParam(r, "id"), 10, 64)
	if err != nil || routeID <= 0 {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid route id"})
		return
	}
	var body struct {
		SEOTitle       *string `json:"seo_title"`
		SEODescription *string `json:"seo_description"`
		Active         *bool   `json:"active"`
		Slug           *string `json:"slug"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid body"})
		return
	}
	sets := []string{}
	args := []any{}
	if body.SEOTitle != nil {
		sets = append(sets, "seo_title = ?")
		args = append(args, strings.TrimSpace(*body.SEOTitle))
	}
	if body.SEODescription != nil {
		sets = append(sets, "seo_description = ?")
		args = append(args, strings.TrimSpace(*body.SEODescription))
	}
	if body.Active != nil {
		active := 0
		if *body.Active {
			active = 1
		}
		sets = append(sets, "active = ?")
		args = append(args, active)
	}
	if len(sets) == 0 && body.Slug == nil {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Nothing to update"})
		return
	}
	saveFields := func(q interface {
		ExecContext(context.Context, string, ...any) (sql.Result, error)
	}) error {
		if len(sets) == 0 {
			return nil
		}
		_, err := q.ExecContext(r.Context(), portableSQL(`
			UPDATE seo_item_routes SET `+strings.Join(sets, ", ")+` WHERE restaurant_id = ? AND id = ?
		`), append(args, restaurantID, routeID)...)
		return err
	}
	if body.Slug == nil {
		err = saveFields(s.db)
	} else {
		// A slug written here is locked: the route keeps this URL even if the
		// dish or the wine is renamed later. The old URL stays as a 301 alias,
		// and a slug that already redirects to another page is not free.
		if seoPlaceholderName(*body.Slug) {
			httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Invalid slug"})
			return
		}
		err = s.changeSeoItemSlugs(r.Context(), restaurantID, func(rows []seoRouteRow) ([]seoRouteRow, error) {
			return seoManualSlugChange(rows, routeID, *body.Slug)
		}, func(tx *sql.Tx) error { return saveFields(tx) })
	}
	switch {
	case errors.Is(err, errSeoRouteNotFound):
		httpx.WriteJSON(w, http.StatusNotFound, map[string]any{"success": false, "message": "Route not found"})
	case errors.Is(err, errSeoSlugInUse):
		httpx.WriteJSON(w, http.StatusConflict, map[string]any{"success": false, "message": "Slug already in use"})
	case err != nil:
		log.Printf("[seo_item_slug_repair_v1] route edit restaurant=%d route=%d: %v", restaurantID, routeID, err)
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error updating route"})
	default:
		httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true})
	}
}

// handleBOSeoItemRoutesSync forces a rebuild of the registry.
func (s *Server) handleBOSeoItemRoutesSync(w http.ResponseWriter, r *http.Request) {
	restaurantID, ok := restaurantIDFromContext(r.Context())
	if !ok {
		httpx.WriteJSON(w, http.StatusBadRequest, map[string]any{"success": false, "message": "Missing restaurant"})
		return
	}
	routes, err := s.seoItemRoutesPayload(r.Context(), restaurantID)
	if err != nil {
		httpx.WriteJSON(w, http.StatusInternalServerError, map[string]any{"success": false, "message": "Error syncing item routes"})
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"success": true, "items": len(routes)})
}

// syncSeoItemRoutes is the hook called by the backoffice after a dish or a
// wine changes, so the route follows the carta without waiting for a build.
func (s *Server) syncSeoItemRoutes(ctx context.Context, restaurantID int) {
	if restaurantID <= 0 {
		return
	}
	if _, err := s.seoItemRoutesPayload(ctx, restaurantID); err != nil {
		log.Printf("[seo_item_routes] sync failed for restaurant %d: %v", restaurantID, err)
	}
}
