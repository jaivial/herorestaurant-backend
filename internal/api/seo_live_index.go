package api

// Coordination id: seo_live_index_v1 - the public index is computed at request
// time from the route registry instead of being frozen into the image.
//
// Why. The dish and wine routes are synced at runtime (every write in the
// backoffice schedules a sync, and /api/seo/item-routes syncs on read), but
// sitemap.xml was baked at build time. So a slug repaired, a dish renamed or a
// dish added after the build left the baked sitemap publishing URLs that answer
// 301 and missing the new ones. Search Console reported exactly that:
// "Nuevos motivos que impiden que se indexen páginas de un sitemap" with
// "Página con redirección", plus "Descubierta: actualmente sin indexar" for
// pages that were live but absent from the sitemap. The menu <lastmod> was
// stale for the same reason: giftSEOHandler answered /sitemap.xml before the
// Markdown handler, so the menu date refresh never ran in production (the
// weekend menu was modified on 2026-12-09 and the sitemap kept 2026-12-02).
//
// What. This handler owns /sitemap.xml and the /platos/ and /vinos/ URLs:
//   - the sitemap drops the baked item and gift card blocks, injects the live
//     ones and refreshes the menu dates;
//   - a route that redirects (a duplicate of an older page with the same name,
//     a repaired slug, a placeholder) answers 301 and one whose dish is gone
//     with no snapshot answers 410, without waiting for a rebuild.
//
// The snapshot is cached and invalidated by scheduleSeoItemSync, so a write in
// the backoffice is reflected on the next request. When the registry cannot be
// read the handler falls through to the baked behaviour instead of failing.

import (
	"bytes"
	"context"
	"fmt"
	"html"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	// seoLiveIndexTTL bounds how long a snapshot is reused. The backoffice
	// invalidates it explicitly; the TTL only covers changes made by other
	// paths (a direct SQL fix, a migration).
	seoLiveIndexTTL = 60 * time.Second
	// seoLiveIndexOrigin is the canonical origin of the public site. It is the
	// same constant the prerender uses (SITE_ORIGIN in routes.ts).
	seoLiveIndexOrigin = "https://www.alqueriavillacarmen.com"
)

// seoLiveSnapshot is everything the public index needs about the item routes.
type seoLiveSnapshot struct {
	items       []seoItemRoute
	unavailable []seoItemRoute
	redirects   map[string]string
	gone        map[string]bool
}

// seoLiveIndex serves the live sitemap and the live item route status codes.
type seoLiveIndex struct {
	staticDir string
	next      http.Handler
	load      func(*http.Request) (*seoLiveSnapshot, error)
	loadMenus editorialRiceLoader
	loadGift  func(context.Context, *http.Request) giftSEOState

	mu       sync.Mutex
	snapshot *seoLiveSnapshot
	expires  time.Time
	now      func() time.Time
}

// newSeoLiveIndex wires the handler. loadGift may be nil (no gift card entries
// are injected then) and loadMenus may be nil (menu dates are not refreshed).
func newSeoLiveIndex(staticDir string, next http.Handler, load func(*http.Request) (*seoLiveSnapshot, error), loadMenus editorialRiceLoader, loadGift func(context.Context, *http.Request) giftSEOState) *seoLiveIndex {
	return &seoLiveIndex{
		staticDir: staticDir, next: next, load: load, loadMenus: loadMenus, loadGift: loadGift,
		now: time.Now,
	}
}

// invalidate drops the cached snapshot. scheduleSeoItemSync calls it after a
// write in the backoffice so the next crawl already sees the new routes.
func (h *seoLiveIndex) invalidate() {
	h.mu.Lock()
	h.snapshot, h.expires = nil, time.Time{}
	h.mu.Unlock()
}

func (h *seoLiveIndex) current(r *http.Request) (*seoLiveSnapshot, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.snapshot != nil && h.now().Before(h.expires) {
		return h.snapshot, nil
	}
	snapshot, err := h.load(r)
	if err != nil {
		return nil, err
	}
	h.snapshot, h.expires = snapshot, h.now().Add(seoLiveIndexTTL)
	return snapshot, nil
}

func (h *seoLiveIndex) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.next.ServeHTTP(w, r)
		return
	}
	switch {
	case r.URL.Path == "/sitemap.xml":
		h.serveSitemap(w, r)
	case seoLiveItemPath(r.URL.Path) != "":
		h.serveItemPath(w, r)
	default:
		h.next.ServeHTTP(w, r)
	}
}

// seoLiveItemPath returns the registry path (/platos/x, /vinos/x) of an item
// URL, or "" when the URL is not an item page. The /en prefix is kept out: the
// status code is decided on the bare path and the redirect target keeps the
// language prefix.
func seoLiveItemPath(requestPath string) string {
	path := strings.TrimSuffix(requestPath, "/")
	prefix := ""
	if path == "/en" || strings.HasPrefix(path, "/en/") {
		prefix = "/en"
		path = strings.TrimPrefix(path, "/en")
	}
	if !strings.HasPrefix(path, "/platos/") && !strings.HasPrefix(path, "/vinos/") {
		return ""
	}
	if strings.Count(strings.Trim(path, "/"), "/") != 1 {
		return ""
	}
	return prefix + path
}

func (h *seoLiveIndex) serveItemPath(w http.ResponseWriter, r *http.Request) {
	snapshot, err := h.current(r)
	if err != nil {
		log.Printf("[seo_live_index_v1] item snapshot failed: %v", err)
		h.next.ServeHTTP(w, r)
		return
	}
	path := seoLiveItemPath(r.URL.Path)
	bare := strings.TrimPrefix(path, "/en")
	if snapshot.gone[bare] {
		log.Printf("[seo_live_index_v1] 410 %s", path)
		serveSPAStatus(w, r, os.DirFS(h.staticDir), "gone.html", http.StatusGone)
		return
	}
	if target, ok := snapshot.redirects[bare]; ok {
		prefix := strings.TrimSuffix(path, bare)
		// Coordination id: seo_item_slug_repair_v1 - the pages are prerendered,
		// so a slug changed after the build has no HTML yet. Until the next
		// build the image decides: it still has the old page, or its own 301
		// to it for an older alias. A 301 to a 404 is never sent.
		if seoLiveItemPath(target) != "" && !h.hasPage(prefix+target) {
			log.Printf("[seo_live_index_v1] 301 on hold until the next build %s -> %s", path, prefix+target)
			h.next.ServeHTTP(w, r)
			return
		}
		log.Printf("[seo_live_index_v1] 301 %s -> %s", path, prefix+target)
		seoRedirect(w, r, prefix+target)
		return
	}
	h.next.ServeHTTP(w, r)
}

func (h *seoLiveIndex) serveSitemap(w http.ResponseWriter, r *http.Request) {
	body, err := os.ReadFile(filepath.Join(h.staticDir, "sitemap.xml"))
	if err != nil {
		h.next.ServeHTTP(w, r)
		return
	}
	snapshot, err := h.current(r)
	if err != nil {
		log.Printf("[seo_live_index_v1] sitemap snapshot failed, serving the baked index: %v", err)
		h.next.ServeHTTP(w, r)
		return
	}
	// The baked item and gift card blocks are replaced by the live ones: a
	// stale URL that answers 301 in the sitemap is what Search Console reports
	// as "Página con redirección" coming from a sitemap.
	body = dropSitemapURLs(body, []string{"/platos/", "/vinos/", "/tarjetas-regalo", "/en/platos/", "/en/vinos/", "/en/tarjetas-regalo"})
	if h.loadMenus != nil {
		if menus, menuErr := h.loadMenus(r.Context()); menuErr == nil {
			body = refreshSitemapMenuDates(body, menus)
		} else {
			log.Printf("[seo_live_index_v1] sitemap menu lastmod refresh failed: %v", menuErr)
		}
	}
	body = appendSitemapURLs(body, h.liveEntries(r, snapshot))
	w.Header().Set("Content-Type", "application/xml; charset=utf-8")
	w.Header().Set("Cache-Control", "public, max-age=60, stale-while-revalidate=300")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// liveEntries renders the item and gift card URLs that exist right now. A route
// is only listed when its prerendered HTML is in the image: a page created
// after the build answers 404 until the next build, and a sitemap must never
// advertise a URL that does not answer 200.
//
// One URL is listed once. The same dish in three menus is three live sources
// that the registry maps to one row (one page), so the routes list can carry
// the same path more than once with a different date; the newest date wins.
func (h *seoLiveIndex) liveEntries(r *http.Request, snapshot *seoLiveSnapshot) string {
	lastmods := map[string]string{}
	// served marks the URLs that exist because a handler answers them, not
	// because an HTML file is in the image (the gift card pages).
	served := map[string]bool{}
	order := make([]string, 0, len(snapshot.items)+len(snapshot.unavailable)+4)
	add := func(path, lastmod string, handlerServes bool) {
		if _, seen := lastmods[path]; !seen {
			order = append(order, path)
		}
		if lastmod > lastmods[path] {
			lastmods[path] = lastmod
		}
		served[path] = served[path] || handlerServes
	}
	for _, route := range append(append([]seoItemRoute{}, snapshot.items...), snapshot.unavailable...) {
		add(route.Path, seoLiveLastmod(route), false)
	}
	if h.loadGift != nil {
		st := h.loadGift(r.Context(), r)
		if st.ready && len(st.products) > 0 {
			latest := ""
			for _, p := range st.products {
				if lm := st.updated[p.ID]; lm > latest {
					latest = lm
				}
			}
			add("/tarjetas-regalo", latest, true)
			for _, p := range st.products {
				if p.SEO.Noindex {
					continue
				}
				add("/tarjetas-regalo/"+p.Slug, st.updated[p.ID], true)
			}
		}
	}
	var b strings.Builder
	for _, path := range order {
		if !served[path] && !h.hasPage(path) {
			continue
		}
		// The gift card pages exist only in Spanish: no hreflang alternate is
		// declared for them. Coordination id: gift_cards_seo_routes_v1
		spanishOnly := strings.HasPrefix(path, "/tarjetas-regalo")
		english := !spanishOnly && h.hasPage("/en"+path)
		h.sitemapEntry(&b, path, path, lastmods[path], english)
		if english {
			// The English page gets its own <url> too: listing it only as an
			// hreflang alternate of the Spanish entry left /en/platos/ and
			// /en/vinos/ out of the live sitemap even though they answer 200.
			h.sitemapEntry(&b, "/en"+path, path, lastmods[path], true)
		}
	}
	return b.String()
}

// sitemapEntry writes one complete <url> block for locPath. spanishPath is
// the Spanish version of the page: both language entries declare the same
// reciprocal es/en alternates and x-default always points at the Spanish URL,
// so no entry advertises an alternate that does not exist.
func (h *seoLiveIndex) sitemapEntry(b *strings.Builder, locPath, spanishPath, lastmod string, english bool) {
	loc := html.EscapeString(seoLiveIndexOrigin + locPath)
	es := html.EscapeString(seoLiveIndexOrigin + spanishPath)
	lm := ""
	if len(lastmod) == 10 {
		lm = "<lastmod>" + lastmod + "</lastmod>"
	}
	fmt.Fprintf(b, "  <url><loc>%s</loc>%s<xhtml:link rel=\"alternate\" hreflang=\"es\" href=\"%s\"/>", loc, lm, es)
	if english {
		en := html.EscapeString(seoLiveIndexOrigin + "/en" + spanishPath)
		fmt.Fprintf(b, "<xhtml:link rel=\"alternate\" hreflang=\"en\" href=\"%s\"/><xhtml:link rel=\"alternate\" hreflang=\"x-default\" href=\"%s\"/>", en, es)
	} else {
		fmt.Fprintf(b, "<xhtml:link rel=\"alternate\" hreflang=\"x-default\" href=\"%s\"/>", es)
	}
	b.WriteString("</url>\n")
}

// hasPage reports whether the prerendered HTML of a public path is in the
// image, which is what makes the URL answer 200.
func (h *seoLiveIndex) hasPage(path string) bool {
	if path == "" || strings.Contains(path, "..") {
		return false
	}
	info, err := os.Stat(filepath.Join(h.staticDir, filepath.FromSlash(strings.TrimPrefix(path, "/")), "index.html"))
	return err == nil && !info.IsDir()
}

// seoLiveLastmod is the date the page last changed: the dish or wine itself,
// or the route row when the entity no longer exists.
func seoLiveLastmod(route seoItemRoute) string {
	for _, value := range []string{route.UpdatedAt, route.RouteUpdatedAt} {
		if len(value) >= 10 {
			date := value[:10]
			if isISODate(date) {
				return date
			}
		}
	}
	return ""
}

func isISODate(value string) bool {
	if len(value) != 10 || value[4] != '-' || value[7] != '-' {
		return false
	}
	_, err := time.Parse("2006-01-02", value)
	return err == nil
}

// dropSitemapURLs removes every <url> block whose <loc> path starts with one of
// the prefixes. The blocks are rewritten whole so no empty <url> is left.
func dropSitemapURLs(body []byte, prefixes []string) []byte {
	return dropSitemapURLsWhere(body, func(path string) bool {
		for _, prefix := range prefixes {
			if strings.HasPrefix(path, prefix) {
				return true
			}
		}
		return false
	})
}

func dropSitemapURLsWhere(body []byte, drop func(path string) bool) []byte {
	parts := strings.Split(string(body), "<url>")
	out := make([]string, 0, len(parts))
	out = append(out, parts[0])
	for _, part := range parts[1:] {
		end := strings.Index(part, "</url>")
		if end < 0 {
			out = append(out, "<url>"+part)
			continue
		}
		if drop(sitemapBlockPath(part[:end])) {
			out = append(out, part[end+len("</url>"):])
			continue
		}
		out = append(out, "<url>"+part)
	}
	return []byte(strings.Join(out, ""))
}

func sitemapBlockPath(block string) string {
	start := strings.Index(block, "<loc>")
	end := strings.Index(block, "</loc>")
	if start < 0 || end <= start {
		return ""
	}
	loc := block[start+len("<loc>") : end]
	if parsed, err := url.Parse(loc); err == nil && parsed.Path != "" {
		return parsed.Path
	}
	return loc
}

// appendSitemapURLs inserts the entries before </urlset>.
func appendSitemapURLs(body []byte, entries string) []byte {
	if entries == "" {
		return body
	}
	if !bytes.Contains(body, []byte("</urlset>")) {
		return body
	}
	return bytes.Replace(body, []byte("</urlset>"), []byte(entries+"</urlset>"), 1)
}

// seoLiveSnapshotFor builds the snapshot the handler caches. It is a method on
// Server so it can reuse the registry sync and the inactive route resolution.
func (s *Server) seoLiveSnapshotFor(ctx context.Context, restaurantID int) (*seoLiveSnapshot, error) {
	routes, err := s.seoItemRoutesPayload(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	unavailable, redirects, gone, err := s.seoInactiveItemRoutes(ctx, restaurantID)
	if err != nil {
		return nil, err
	}
	isGone := make(map[string]bool, len(gone))
	for _, path := range gone {
		isGone[path] = true
	}
	return &seoLiveSnapshot{
		items:       seoPublishedItemRoutes(routes, redirects, gone),
		unavailable: seoPublishedItemRoutes(unavailable, redirects, gone),
		redirects:   redirects,
		gone:        isGone,
	}, nil
}
