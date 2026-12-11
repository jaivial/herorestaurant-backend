package api

// Coordination id: gift_cards_seo_routes_v1 - rutas publicas de tarjetas
// regalo servidas por el backend: cabecera SEO en servidor para el catalogo y
// cada producto activo, 404 real para slugs desconocidos, noindex en las rutas
// privadas, entradas dinamicas en sitemap.xml y /regala -> /tarjetas-regalo.

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"preactvillacarmen/internal/giftcards"
)

const (
	giftSEOHeadMarker    = "<!--gift-cards-head-->"
	giftSEODefaultOrigin = "https://www.alqueriavillacarmen.com"
	giftSEOCatalogTitle  = "Tarjetas regalo | Alquería Villa Carmen"
	giftSEOCatalogDesc   = "Regala una comida en Alquería Villa Carmen, Catarroja: tarjetas regalo de menús con QR, compra online segura y envío inmediato por email."
)

type giftSEOState struct {
	ready    bool
	products []*giftcards.Product
	updated  map[int64]string
	origin   string
}

func (s *Server) giftSEOLoad(ctx context.Context, r *http.Request) giftSEOState {
	st := giftSEOState{origin: giftSEODefaultOrigin, updated: map[int64]string{}}
	rid, ok := s.resolveRestaurantID(r)
	if !ok || s.db == nil {
		return st
	}
	if base := s.giftBaseURL(ctx, rid); base != "" {
		st.origin = base
	}
	if st.ready = s.giftStripeReady(ctx, rid); !st.ready {
		return st
	}
	products, err := s.giftCards().ListProducts(ctx, rid, giftcards.ProductFilter{OnlyActive: true})
	if err != nil {
		log.Printf("[gift_cards_seo_routes_v1] products restaurant=%d: %v", rid, err)
		return st
	}
	st.products = products
	rows, err := s.db.QueryContext(ctx, portableSQL("SELECT id, updated_at FROM gift_card_products WHERE restaurant_id = ? AND is_active = 1 AND archived_at IS NULL"), rid)
	if err == nil {
		defer rows.Close()
		for rows.Next() {
			var id int64
			var at sql.NullString
			if rows.Scan(&id, &at) == nil && len(at.String) >= 10 {
				st.updated[id] = at.String[:10]
			}
		}
	}
	return st
}

func (st giftSEOState) product(slug string) *giftcards.Product {
	for _, p := range st.products {
		if p.Slug == slug {
			return p
		}
	}
	return nil
}

// giftSEOHandler intercepts the gift card URLs before the SPA handler.
func (s *Server) giftSEOHandler(staticDir string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			next.ServeHTTP(w, r)
			return
		}
		path := strings.TrimSuffix(r.URL.Path, "/")
		bare := path
		if strings.HasPrefix(bare, "/en/") {
			bare = strings.TrimPrefix(bare, "/en")
		}
		// Coordination id: gift_cards_seo_routes_v1 - the gift card pages exist
		// only in Spanish. /en/tarjetas-regalo used to answer 200 with a
		// canonical pointing at the Spanish URL while the sitemap declared it as
		// the English alternate: an hreflang/canonical conflict that Search
		// Console reports as "Duplicada: Google ha elegido una versión canónica
		// diferente a la del usuario". One 301 to the Spanish page instead, and
		// the sitemap stops declaring the alternate.
		if bare != path && (bare == "/tarjetas-regalo" || strings.HasPrefix(bare, "/tarjetas-regalo/") ||
			strings.HasPrefix(bare, "/gc/") || bare == "/regala" || bare == "/regala.php") {
			seoRedirect(w, r, bare)
			return
		}
		switch {
		case path == "/sitemap.xml":
			s.giftServeSitemap(staticDir, w, r, next)
			return
		case bare == "/regala" || bare == "/regala.php":
			st := s.giftSEOLoad(r.Context(), r)
			if st.ready && len(st.products) > 0 {
				log.Printf("[gift_cards_seo_routes_v1] redirect %s -> /tarjetas-regalo", path)
				// Absolute canonical target: the bare host must not keep a
				// relative redirect (it would serve the catalogue on the
				// apex domain). Coordination id: seo_canonical_host_v1
				seoRedirect(w, r, st.origin+strings.TrimSuffix(path, bare)+"/tarjetas-regalo")
				return
			}
			next.ServeHTTP(w, r)
			return
		case bare == "/tarjetas-regalo":
			st := s.giftSEOLoad(r.Context(), r)
			s.giftServeShell(staticDir, w, r, giftCatalogHead(st, !st.ready || len(st.products) == 0), false, giftCatalogBody(st))
			return
		case strings.HasPrefix(bare, "/gc/v/") || bare == "/tarjetas-regalo/checkout" || bare == "/tarjetas-regalo/recuperar" ||
			strings.HasPrefix(bare, "/tarjetas-regalo/pedido/") || strings.HasPrefix(bare, "/tarjetas-regalo/t/"):
			s.giftServeShell(staticDir, w, r, giftPrivateHead(), true, "")
			return
		case strings.HasPrefix(bare, "/tarjetas-regalo/"):
			slug := strings.TrimPrefix(bare, "/tarjetas-regalo/")
			if slug == "" || strings.Contains(slug, "/") {
				break
			}
			st := s.giftSEOLoad(r.Context(), r)
			p := st.product(slug)
			if !st.ready || p == nil {
				log.Printf("[gift_cards_seo_routes_v1] 404 slug=%q ready=%v", slug, st.ready)
				serveSPAStatus(w, r, os.DirFS(staticDir), "404.html", http.StatusNotFound)
				return
			}
			body := ""
			if !p.SEO.Noindex {
				body = giftProductBody(st, p)
			}
			s.giftServeShell(staticDir, w, r, giftProductHead(st, p), p.SEO.Noindex, body)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// giftShellEmptyMain is the empty <main> of gift-shell.html: the app renders
// the gift card pages on the client, so the served HTML had no body at all and
// Googlebot crawled a page with an empty <main> ("Rastreada: actualmente sin
// indexar"). Coordination id: gift_cards_seo_routes_v1
const (
	giftShellEmptyMain = `<main class="client-main"></main>`
	giftSSRAttribute   = `data-seo-ssr="1"`
)

func (s *Server) giftServeShell(staticDir string, w http.ResponseWriter, r *http.Request, head string, noindex bool, body string) {
	shell, err := os.ReadFile(filepath.Join(staticDir, "gift-shell.html"))
	if err != nil || !bytes.Contains(shell, []byte(giftSEOHeadMarker)) {
		// Older builds without the shell: index.html, head appended.
		shell, err = os.ReadFile(filepath.Join(staticDir, "index.html"))
		if err != nil {
			http.Error(w, "Service temporarily unavailable", http.StatusServiceUnavailable)
			return
		}
		shell = bytes.Replace(shell, []byte("</head>"), []byte(giftSEOHeadMarker+"</head>"), 1)
	}
	shell = bytes.Replace(shell, []byte(giftSEOHeadMarker), []byte(head), 1)
	// The server-rendered body is marked so the client drops it before
	// hydrating (it is not part of the app tree).
	if body != "" {
		shell = bytes.Replace(shell, []byte(giftShellEmptyMain),
			[]byte(`<main class="client-main"><div `+giftSSRAttribute+` data-testid="seo-gift-ssr-body" data-coordination-id="gift_cards_seo_routes_v1">`+body+`</div></main>`), 1)
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	if noindex {
		w.Header().Set("X-Robots-Tag", "noindex, nofollow")
		w.Header().Set("Cache-Control", "no-store")
	} else {
		w.Header().Set("Cache-Control", "public, max-age=60, stale-while-revalidate=300")
	}
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(shell)
	}
}

func giftJSONLD(v any) string {
	b, _ := json.Marshal(v) // escapes <, > and & by default
	return "<script type=\"application/ld+json\">" + string(b) + "</script>"
}

func giftHead(title, desc, canonical, image, ogType string, noindex bool, ld ...any) string {
	e := html.EscapeString
	var b strings.Builder
	fmt.Fprintf(&b, "<title>%s</title>\n", e(title))
	fmt.Fprintf(&b, "<meta name=\"description\" content=\"%s\" />\n", e(desc))
	if noindex {
		b.WriteString("<meta name=\"robots\" content=\"noindex, nofollow\" />\n")
	} else {
		b.WriteString("<meta name=\"robots\" content=\"index, follow\" />\n")
	}
	if canonical != "" {
		fmt.Fprintf(&b, "<link rel=\"canonical\" href=\"%s\" />\n", e(canonical))
		fmt.Fprintf(&b, "<meta property=\"og:url\" content=\"%s\" />\n", e(canonical))
	}
	fmt.Fprintf(&b, "<meta property=\"og:type\" content=\"%s\" />\n<meta property=\"og:site_name\" content=\"Alquería Villa Carmen\" />\n<meta property=\"og:locale\" content=\"es_ES\" />\n", ogType)
	fmt.Fprintf(&b, "<meta property=\"og:title\" content=\"%s\" />\n<meta property=\"og:description\" content=\"%s\" />\n", e(title), e(desc))
	if image != "" {
		fmt.Fprintf(&b, "<meta property=\"og:image\" content=\"%s\" />\n<meta name=\"twitter:card\" content=\"summary_large_image\" />\n", e(image))
	}
	for _, item := range ld {
		b.WriteString(giftJSONLD(item) + "\n")
	}
	return b.String()
}

func giftCrumbs(origin string, extra ...map[string]any) map[string]any {
	items := []map[string]any{
		{"@type": "ListItem", "position": 1, "name": "Inicio", "item": origin + "/"},
		{"@type": "ListItem", "position": 2, "name": "Tarjetas regalo", "item": origin + "/tarjetas-regalo"},
	}
	for i, x := range extra {
		x["@type"], x["position"] = "ListItem", 3+i
		items = append(items, x)
	}
	return map[string]any{"@context": "https://schema.org", "@type": "BreadcrumbList", "itemListElement": items}
}

func giftProductURL(origin string, p *giftcards.Product) string {
	if c := strings.TrimSpace(p.SEO.CanonicalURL); c != "" {
		return c
	}
	return origin + "/tarjetas-regalo/" + p.Slug
}

func giftProductLD(origin string, p *giftcards.Product) map[string]any {
	url := giftProductURL(origin, p)
	avail := "https://schema.org/InStock"
	if p.SoldOut {
		avail = "https://schema.org/SoldOut"
	}
	name := firstNonEmpty(p.SEO.H1, p.Name)
	ld := map[string]any{
		"@context": "https://schema.org", "@type": "Product", "name": name,
		"description": firstNonEmpty(p.SEO.Description, p.Description), "url": url,
		"offers": map[string]any{"@type": "Offer", "price": fmt.Sprintf("%.2f", float64(p.PriceCents)/100),
			"priceCurrency": firstNonEmpty(p.Currency, "EUR"), "availability": avail, "url": url},
	}
	withProductIdentity(ld, "", fmt.Sprintf("%s%d", seoProductCodeGiftCard, p.ID))
	if img := firstNonEmpty(p.SEO.OGImageURL, p.ImageURL); img != "" {
		ld["image"] = img
	}
	return ld
}

func giftCatalogHead(st giftSEOState, noindex bool) string {
	list := []map[string]any{}
	for i, p := range st.products {
		if p.SEO.Noindex {
			continue
		}
		ld := giftProductLD(st.origin, p)
		delete(ld, "@context")
		list = append(list, map[string]any{"@type": "ListItem", "position": i + 1, "item": ld})
	}
	ld := []any{giftCrumbs(st.origin)}
	if len(list) > 0 {
		ld = append(ld, map[string]any{"@context": "https://schema.org", "@type": "ItemList", "name": "Tarjetas regalo", "itemListElement": list})
	}
	return giftHead(giftSEOCatalogTitle, giftSEOCatalogDesc, st.origin+"/tarjetas-regalo", "", "website", noindex, ld...)
}

func giftProductHead(st giftSEOState, p *giftcards.Product) string {
	title := firstNonEmpty(p.SEO.Title, p.Name+" | Tarjeta regalo | Alquería Villa Carmen")
	desc := firstNonEmpty(p.SEO.Description, p.Description)
	if len([]rune(desc)) > 160 {
		desc = strings.TrimSpace(string([]rune(desc)[:157])) + "…"
	}
	url := giftProductURL(st.origin, p)
	var ld []any
	if p.SEO.JSONLDEnabled || !p.SEO.Noindex {
		ld = []any{giftProductLD(st.origin, p), giftCrumbs(st.origin, map[string]any{"name": p.Name, "item": url})}
	}
	return giftHead(title, desc, url, firstNonEmpty(p.SEO.OGImageURL, p.ImageURL), "product", p.SEO.Noindex, ld...)
}

func giftPrivateHead() string {
	return giftHead("Tarjetas regalo | Alquería Villa Carmen", "Gestión privada de tarjetas regalo de Alquería Villa Carmen.", "", "", "website", true)
}

// giftCrumbsHTML renders the breadcrumbs of a gift card page so the served HTML
// carries the same navigation the app draws after hydration.
func giftCrumbsHTML(extra string) string {
	e := html.EscapeString
	var b strings.Builder
	b.WriteString(`<nav data-testid="seo-gift-crumbs" aria-label="Migas de pan"><ol>`)
	b.WriteString(`<li data-testid="seo-gift-crumb-home"><a href="/">Inicio</a></li>`)
	if extra != "" {
		b.WriteString(`<li data-testid="seo-gift-crumb-catalog"><a href="/tarjetas-regalo">Tarjetas regalo</a></li>` +
			`<li data-testid="seo-gift-crumb-current" aria-current="page">` + e(extra) + `</li>`)
	} else {
		b.WriteString(`<li data-testid="seo-gift-crumb-current" aria-current="page">Tarjetas regalo</li>`)
	}
	b.WriteString(`</ol></nav>`)
	return b.String()
}

// giftConditionsHTML turns the conditions Markdown into a list. Only the
// list markers are interpreted; everything else is escaped text.
func giftConditionsHTML(markdown string) string {
	var items []string
	for _, line := range strings.Split(markdown, "\n") {
		line = strings.TrimSpace(line)
		line = strings.TrimPrefix(line, "- ")
		line = strings.TrimSpace(strings.ReplaceAll(line, "**", ""))
		if line == "" {
			continue
		}
		items = append(items, `<li data-testid="seo-gift-condition">`+html.EscapeString(line)+`</li>`)
	}
	if len(items) == 0 {
		return ""
	}
	return `<h2 data-testid="seo-gift-conditions-title">Condiciones</h2>` +
		`<ul data-testid="seo-gift-conditions">` + strings.Join(items, "") + `</ul>`
}

func giftPriceLabel(p *giftcards.Product) string {
	currency := firstNonEmpty(p.Currency, "EUR")
	return fmt.Sprintf("%.2f %s", float64(p.PriceCents)/100, currency)
}

// giftProductBody is the server-rendered body of a gift card landing page.
// Coordination id: gift_cards_seo_routes_v1 - the shell used to serve an empty
// <main> and Googlebot declined to index the page.
func giftProductBody(st giftSEOState, p *giftcards.Product) string {
	e := html.EscapeString
	var b strings.Builder
	b.WriteString(giftCrumbsHTML(p.Name))
	b.WriteString(`<h1 data-testid="seo-gift-title">` + e(firstNonEmpty(p.SEO.H1, p.Name)) + `</h1>`)
	if desc := firstNonEmpty(p.SEO.Description, p.Description); desc != "" {
		b.WriteString(`<p data-testid="seo-gift-description">` + e(desc) + `</p>`)
	}
	b.WriteString(`<p data-testid="seo-gift-price">` + e(giftPriceLabel(p)) + `</p>`)
	if p.PeoplePerCard > 0 {
		b.WriteString(`<p data-testid="seo-gift-people">` + e(fmt.Sprintf("Para %d persona(s).", p.PeoplePerCard)) + `</p>`)
	}
	if p.ValidityMonths > 0 {
		b.WriteString(`<p data-testid="seo-gift-validity">` + e(fmt.Sprintf("Validez: %d meses desde la compra.", p.ValidityMonths)) + `</p>`)
	}
	if p.SoldOut {
		b.WriteString(`<p data-testid="seo-gift-soldout">Agotada temporalmente.</p>`)
	}
	b.WriteString(`<p data-testid="seo-gift-catalog-link"><a href="/tarjetas-regalo">Ver todas las tarjetas regalo</a></p>`)
	b.WriteString(giftConditionsHTML(p.ConditionsMD))
	return b.String()
}

// giftCatalogBody is the server-rendered body of the catalogue.
func giftCatalogBody(st giftSEOState) string {
	e := html.EscapeString
	var b strings.Builder
	b.WriteString(giftCrumbsHTML(""))
	b.WriteString(`<h1 data-testid="seo-gift-catalog-title">Tarjetas regalo</h1>`)
	b.WriteString(`<p data-testid="seo-gift-catalog-description">` + e(giftSEOCatalogDesc) + `</p>`)
	if len(st.products) > 0 {
		b.WriteString(`<ul data-testid="seo-gift-catalog-list">`)
		for _, p := range st.products {
			b.WriteString(`<li data-testid="seo-gift-catalog-item-` + e(p.Slug) + `"><a href="/tarjetas-regalo/` + e(p.Slug) + `">` +
				e(firstNonEmpty(p.SEO.H1, p.Name)) + `</a> — ` + e(giftPriceLabel(p)) + `</li>`)
		}
		b.WriteString(`</ul>`)
	}
	return b.String()
}

// giftServeSitemap appends the catalogue and every active, indexable product
// (only once Stripe is ready) to the prerendered sitemap.xml. It is the
// fallback for when the live index (seo_live_index_v1) cannot read the
// registry; the live index replaces these entries on every normal request.
func (s *Server) giftServeSitemap(staticDir string, w http.ResponseWriter, r *http.Request, next http.Handler) {
	body, err := os.ReadFile(filepath.Join(staticDir, "sitemap.xml"))
	if err != nil {
		next.ServeHTTP(w, r)
		return
	}
	st := s.giftSEOLoad(r.Context(), r)
	if st.ready && len(st.products) > 0 && !bytes.Contains(body, []byte("/tarjetas-regalo<")) {
		var b strings.Builder
		latest := ""
		// The gift card pages are Spanish only: no /en alternate is declared.
		entry := func(path, lastmod string) {
			loc := html.EscapeString(st.origin + path)
			lm := ""
			if lastmod != "" {
				lm = "<lastmod>" + lastmod + "</lastmod>"
			}
			fmt.Fprintf(&b, "  <url><loc>%s</loc>%s<xhtml:link rel=\"alternate\" hreflang=\"es\" href=\"%s\"/><xhtml:link rel=\"alternate\" hreflang=\"x-default\" href=\"%s\"/></url>\n", loc, lm, loc, loc)
		}
		for _, p := range st.products {
			if lm := st.updated[p.ID]; lm > latest {
				latest = lm
			}
		}
		entry("/tarjetas-regalo", latest)
		count := 0
		for _, p := range st.products {
			if p.SEO.Noindex {
				continue
			}
			entry("/tarjetas-regalo/"+p.Slug, st.updated[p.ID])
			count++
		}
		body = bytes.Replace(body, []byte("</urlset>"), []byte(b.String()+"</urlset>"), 1)
		log.Printf("[gift_cards_seo_routes_v1] sitemap +%d products", count)
	}
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=300")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}
