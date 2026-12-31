package api

// Coordination id: special_menu_schedule_v1 - public side of the scheduled
// special menus. The site is prerendered, so the result of the day is decided
// here on every request, like the gift card pages and the live sitemap: no
// deploy, no cron. The page is the prerendered shell (header, footer, head
// template) filled with the live menu; the rest of the site gets the live menu
// lists, and closed pages lose their links, sitemap entry and Markdown.
//
// Without scheduled menus every request falls through untouched.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	specialMenusPath  = "/menusdegrupos"
	specialShellToken = "/menu/__SM_SLUG__"
	jsonLDOpen        = `<script type="application/ld+json"`
)

// specialLegacyRoutes are the old PHP pages: they always follow the scheduled
// menu of their celebration.
var specialLegacyRoutes = []struct{ path, word, not string }{
	{"/menuNochevieja", "nochevieja", ""},
	{"/menuNavidad", "navidad", "grupo"},
	{"/menusanvalentin", "valentin", ""},
}

// specialPagesSnapshot is what the public site needs to render the day.
type specialPagesSnapshot struct {
	restaurantID  int
	day           string
	expires       time.Time
	pages         map[int64]specialMenuPage
	sidebar, home json.RawMessage
}

type specialPagesCache struct {
	mu       sync.Mutex
	snapshot *specialPagesSnapshot
}

func (c *specialPagesCache) invalidate() {
	c.mu.Lock()
	c.snapshot = nil
	c.mu.Unlock()
}

// specialPagesFor returns the snapshot of today, or nil when there is nothing
// scheduled. It is reused for a minute and never across midnight in Madrid.
func (s *Server) specialPagesFor(r *http.Request) *specialPagesSnapshot {
	restaurantID, ok := s.resolveRestaurantID(r)
	if !ok || s.db == nil {
		return nil
	}
	c := &s.specialPages
	c.mu.Lock()
	defer c.mu.Unlock()
	day := specialMenuToday()
	if c.snapshot == nil || c.snapshot.restaurantID != restaurantID || c.snapshot.day != day || specialMenuNow().After(c.snapshot.expires) {
		pages, err := s.loadSpecialMenuPages(r.Context(), restaurantID)
		if err != nil {
			log.Printf("[special_menu_schedule_v1] snapshot failed, serving the baked pages: %v", err)
			return nil
		}
		next := &specialPagesSnapshot{restaurantID: restaurantID, day: day, expires: specialMenuNow().Add(seoLiveIndexTTL), pages: pages}
		if len(pages) > 0 {
			next.sidebar = capturePublicMenus(r, restaurantID, s.handlePublicMenusSidebar)
			next.home = capturePublicMenus(r, restaurantID, s.handlePublicMenusHome)
			// A visitor who hangs up leaves the lists empty: never cache them.
			if r.Context().Err() != nil || next.sidebar == nil || next.home == nil {
				return next
			}
		}
		c.snapshot = next
	}
	if len(c.snapshot.pages) == 0 {
		return nil
	}
	return c.snapshot
}

// capturePublicMenus runs a public listing in process and keeps its menus.
func capturePublicMenus(r *http.Request, restaurantID int, handler http.HandlerFunc) json.RawMessage {
	capture := &publicMenuCapture{header: http.Header{}, status: http.StatusOK}
	handler(capture, r.Clone(withRestaurantID(r.Context(), restaurantID)))
	var payload struct {
		Menus json.RawMessage `json:"menus"`
	}
	if capture.status != http.StatusOK || json.Unmarshal(capture.body.Bytes(), &payload) != nil {
		return nil
	}
	return payload.Menus
}

func (snap *specialPagesSnapshot) sorted() []specialMenuPage {
	pages := make([]specialMenuPage, 0, len(snap.pages))
	for _, page := range snap.pages {
		pages = append(pages, page)
	}
	sort.Slice(pages, func(i, j int) bool { return pages[i].ID < pages[j].ID })
	return pages
}

// legacyPage resolves an old PHP route, preferring a page that is visible.
func (snap *specialPagesSnapshot) legacyPage(bare string) (specialMenuPage, bool) {
	var found specialMenuPage
	for _, route := range specialLegacyRoutes {
		if strings.TrimSuffix(bare, ".php") != route.path {
			continue
		}
		for _, page := range snap.sorted() {
			text := editorialFold(page.Title + " " + page.SEOSlug)
			if !strings.Contains(text, route.word) || (route.not != "" && strings.Contains(text, route.not)) {
				continue
			}
			if found.ID == 0 || (page.visible() && !found.visible()) {
				found = page
			}
		}
	}
	return found, found.ID != 0
}

// pageFor resolves the canonical route and both numeric forms of a menu.
func (snap *specialPagesSnapshot) pageFor(bare string) (specialMenuPage, bool) {
	for _, page := range snap.pages {
		numeric := "/menu/" + strconv.FormatInt(page.ID, 10)
		if bare == page.path() || bare == numeric || strings.HasPrefix(bare, numeric+"/") {
			return page, true
		}
	}
	return specialMenuPage{}, false
}

func specialMenuRedirectToMenus(w http.ResponseWriter, r *http.Request, prefix string) {
	target := prefix + specialMenusPath
	if r.URL.RawQuery != "" {
		target += "?" + r.URL.RawQuery
	}
	w.Header().Set("Cache-Control", "no-cache")
	http.Redirect(w, r, target, http.StatusFound)
}

func (s *Server) specialMenuPagesHandler(staticDir string, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method != http.MethodGet && r.Method != http.MethodHead) || strings.HasPrefix(r.URL.Path, "/assets/") {
			next.ServeHTTP(w, r)
			return
		}
		snap := s.specialPagesFor(r)
		if snap == nil {
			next.ServeHTTP(w, r)
			return
		}
		prefix, bare, lang := "", r.URL.Path, "es"
		if strings.HasPrefix(bare, "/en/") {
			prefix, bare, lang = "/en", strings.TrimPrefix(bare, "/en"), "en"
		}
		if page, ok := snap.legacyPage(bare); ok {
			if page.visible() {
				seoRedirect(w, r, prefix+page.path())
			} else {
				specialMenuRedirectToMenus(w, r, prefix)
			}
			return
		}
		route := strings.TrimSuffix(bare, "/index.md")
		if page, ok := snap.pageFor(route); ok {
			s.serveSpecialMenuPage(staticDir, w, r, next, snap, page, prefix, lang, route != bare)
			return
		}
		isSitemap := bare == "/sitemap.xml"
		if r.Method == http.MethodHead || (!isSitemap && path.Ext(bare) != "") {
			next.ServeHTTP(w, r)
			return
		}
		// The baked document changes with the day: no conditional answers.
		request := r.Clone(r.Context())
		for _, name := range []string{"Range", "If-Modified-Since", "If-None-Match"} {
			request.Header.Del(name)
		}
		capture := &publicMenuCapture{header: w.Header(), status: http.StatusOK}
		next.ServeHTTP(capture, request)
		body := capture.body.Bytes()
		if capture.status == http.StatusOK && (isSitemap || strings.HasPrefix(w.Header().Get("Content-Type"), "text/html")) {
			if isSitemap {
				body = snap.sitemap(body)
			} else {
				body = []byte(snap.document(string(body), nil))
			}
			for _, name := range []string{"Last-Modified", "ETag", "Accept-Ranges"} {
				w.Header().Del(name)
			}
			w.Header().Set("Content-Length", strconv.Itoa(len(body)))
			if w.Header().Get("Cache-Control") == "" {
				w.Header().Set("Cache-Control", "no-cache")
			}
		}
		w.WriteHeader(capture.status)
		_, _ = w.Write(body)
	})
}

func (s *Server) serveSpecialMenuPage(staticDir string, w http.ResponseWriter, r *http.Request, next http.Handler, snap *specialPagesSnapshot, page specialMenuPage, prefix, lang string, markdown bool) {
	if !page.visible() {
		switch {
		case markdown:
			http.NotFound(w, r)
		case page.State == specialMenuGone:
			serveSPAStatus(w, r, os.DirFS(staticDir), "gone.html", http.StatusGone)
		default:
			specialMenuRedirectToMenus(w, r, prefix)
		}
		return
	}
	bare := strings.TrimPrefix(strings.TrimSuffix(r.URL.Path, "/index.md"), prefix)
	if bare != page.path() {
		target := prefix + page.path()
		if markdown {
			target += "/index.md"
		}
		seoRedirect(w, r, target)
		return
	}
	menu, err := s.specialMenuPayload(r.Context(), snap.restaurantID, page)
	if err != nil {
		log.Printf("[special_menu_schedule_v1] page menu=%d err=%v", page.ID, err)
		next.ServeHTTP(w, r)
		return
	}
	content := specialMenuHTML(menu, lang)
	contentType := "text/html; charset=utf-8"
	var body []byte
	if markdown {
		contentType = "text/markdown; charset=utf-8"
		w.Header().Set("X-Robots-Tag", "noindex, follow")
		body = specialMenuMarkdown(page, menu, content, lang)
	} else {
		shell, err := os.ReadFile(filepath.Join(staticDir, "special-menu-shell."+lang+".html"))
		if err != nil {
			// A public build older than this feature has no shell.
			log.Printf("[special_menu_schedule_v1] shell missing: %v", err)
			next.ServeHTTP(w, r)
			return
		}
		document := fillSpecialShell(string(shell), menu, page.path(), lang)
		document = strings.Replace(document, "</main>", `<div `+giftSSRAttribute+` data-testid="seo-special-menu-ssr-body" data-coordination-id="special_menu_schedule_v1">`+content+`</div></main>`, 1)
		body = []byte(snap.document(document, menu))
	}
	log.Printf("[special_menu_schedule_v1] page menu=%d state=%s path=%s", page.ID, page.State, r.URL.Path)
	w.Header().Set("Content-Type", contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = w.Write(body)
	}
}

// document puts the live menu lists in the bootstrap data of a page and drops
// the baked links to the pages that are closed today.
func (snap *specialPagesSnapshot) document(body string, live any) string {
	states := map[string]string{}
	for id, page := range snap.pages {
		states[strconv.FormatInt(id, 10)] = page.State
		for _, prefix := range []string{"", "/en"} {
			link := `href="` + prefix + page.path() + `"`
			if !page.offered() {
				body = dropElementWithLink(body, link, `<div class="vc-menuCard special">`, "</a></div>")
			}
			if !page.visible() {
				body = dropElementWithLink(body, link, "<li", "</li>")
			} else if page.State != specialMenuOpen {
				body = dropOtherProposal(body, link)
			}
		}
	}
	data, err := json.Marshal(map[string]any{"states": states, "sidebar": snap.sidebar, "home": snap.home, "menu": live})
	if err != nil {
		return body
	}
	script := `<script data-coordination-id="special_menu_schedule_v1">(function(d,l){if(!d)return;` +
		`if(d.sidebar&&l.sidebar)d.sidebar.menus=l.sidebar;if(d.homeMenus&&l.home)d.homeMenus=l.home;` +
		`for(var id in l.states){var m=d.menus&&d.menus[id],s=l.states[id];if(!m)continue;if(s==="full"){m.completo=true;m.special_date=m.special_cta=null}else if(s!=="open")delete d.menus[id]}` +
		`if(l.menu)d.liveMenu=l.menu})(window.__VILLACARMEN_DATA__,` + string(data) + `)</script>` + "\n    "
	return strings.Replace(body, `<script type="module"`, script+`<script type="module"`, 1)
}

// dropOtherProposal removes the link from "Otras propuestas" of the other
// special menus, which only offer what can be booked; the nav keeps it.
func dropOtherProposal(body, link string) string {
	start := strings.Index(body, `data-testid="public-special-menu-practical-others"`)
	if start < 0 {
		return body
	}
	size := strings.Index(body[start:], "</ul>")
	if size < 0 {
		return body
	}
	return body[:start] + dropElementWithLink(body[start:start+size], link, "<li", "</li>") + body[start+size:]
}

// dropElementWithLink removes every element that contains the link. Neither
// element nests another one of its kind in the prerendered markup.
func dropElementWithLink(body, link, open, end string) string {
	offset := 0
	for {
		at := strings.Index(body[offset:], link)
		if at < 0 {
			return body
		}
		at += offset
		offset = at + len(link)
		start := strings.LastIndex(body[:at], open)
		stop := strings.Index(body[at:], end)
		if start < 0 || stop < 0 || strings.Contains(body[start:at], end) {
			continue
		}
		body = body[:start] + body[at+stop+len(end):]
		offset = start
	}
}

func (snap *specialPagesSnapshot) sitemap(body []byte) []byte {
	scheduled := map[string]bool{}
	var entries strings.Builder
	index := &seoLiveIndex{}
	for _, page := range snap.sorted() {
		es, en := page.path(), "/en"+page.path()
		scheduled[es], scheduled[en] = true, true
		if page.visible() {
			index.sitemapEntry(&entries, es, es, page.lastmod(), true)
			index.sitemapEntry(&entries, en, es, page.lastmod(), true)
		}
	}
	body = dropSitemapURLsWhere(body, func(path string) bool { return scheduled[path] })
	return appendSitemapURLs(body, entries.String())
}

// --- page content ------------------------------------------------------------

func specialMenuTitle(menu publicMenuItemSpecial, lang string) string {
	if lang == "en" {
		return firstNonEmpty(menu.SEOTitleEnglish, menu.MenuTitle+" | Alqueria Villa Carmen")
	}
	return firstNonEmpty(menu.SEOTitle, menu.MenuTitle+" | Alquería Villa Carmen")
}

func specialMenuDescription(menu publicMenuItemSpecial, lang string) string {
	if lang == "en" {
		return firstNonEmpty(menu.SEODescriptionEnglish, menu.MenuTitle+" at Alqueria Villa Carmen in Catarroja.")
	}
	return firstNonEmpty(menu.SEODescription, menu.MenuTitle+" en Alquería Villa Carmen, Catarroja.")
}

func specialMenuParagraphs(text string) []string {
	var out []string
	for _, block := range strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n\n") {
		if block = strings.TrimSpace(block); block != "" {
			out = append(out, block)
		}
	}
	return out
}

// specialMenuFAQ reads the format of menu_seo_content_v1: blocks separated by
// a blank line, the question first and the answer below.
func specialMenuFAQ(menu publicMenuItemSpecial, lang string) [][2]string {
	var out [][2]string
	for _, block := range specialMenuParagraphs(editorialSameLanguage(menu.SEOFAQ, menu.SEOFAQEnglish, lang)) {
		question, answer, ok := strings.Cut(block, "\n")
		if answer = strings.Join(strings.Fields(answer), " "); ok && answer != "" {
			out = append(out, [2]string{strings.TrimSpace(question), answer})
		}
	}
	return out
}

// editorialSameLanguage never falls back to the other language.
func editorialSameLanguage(es, en, lang string) string {
	if lang == "en" {
		return en
	}
	return es
}

// specialMenuHTML is the crawlable body of the page. It mirrors
// SpecialMenuSimpleTemplate and SpecialMenuAlternative, which take over on
// hydration.
func specialMenuHTML(menu publicMenuItemSpecial, lang string) string {
	var b strings.Builder
	text := func(open, value, close string) {
		if value != "" {
			b.WriteString(open + html.EscapeString(value) + close)
		}
	}
	image := func(wrap, class, src, alt string) {
		b.WriteString(`<div class="` + wrap + `">`)
		if menu.Completo {
			b.WriteString(`<span class="vc-ribbon-completo vc-ribbon-completo--image">COMPLETO</span>`)
		}
		fmt.Fprintf(&b, `<img class="%s" src="%s" alt="%s" decoding="async"/></div>`, class, html.EscapeString(src), html.EscapeString(alt))
	}
	h1 := firstNonEmpty(editorialSameLanguage(menu.SEOH1, menu.SEOH1English, lang), menu.MenuTitle)
	b.WriteString(`<div class="page menuPage menuPage--special"><section class="page-hero"><div class="container">`)
	text(`<h1 class="page-title">`, h1, `</h1>`)
	if menu.PageState == specialMenuAlternative {
		b.WriteString(`<div class="specialMenuAlternativeText">`)
		for _, paragraph := range specialMenuParagraphs(editorialLocalized(menu.AlternativeText, menu.AlternativeTextEnglish, lang)) {
			text(`<p>`, paragraph, `</p>`)
		}
		b.WriteString(`</div></div></section><section class="menuBody"><div class="container">`)
		if menu.SpecialMenuImageURL != "" {
			image("specialMenuImageContainer", "specialMenuImage", menu.SpecialMenuImageURL, h1)
		}
		fmt.Fprintf(&b, `<p><a class="btn primary" href="%s">%s</a></p></div></section></div>`, editorialSameLanguage(specialMenusPath, "/en"+specialMenusPath, lang), editorialSameLanguage("Ver los menús disponibles", "See the available menus", lang))
		return b.String()
	}
	if len(menu.MenuSubtitle) > 0 {
		text(`<p class="page-subtitle">`, menu.MenuSubtitle[0], `</p>`)
	}
	if menu.Completo {
		text(`<p>`, editorialSameLanguage("Esta fecha está completa.", "This date is fully booked.", lang), `</p>`)
	} else if menu.SpecialDate != nil {
		fmt.Fprintf(&b, `<div class="specialMenuDay"><a class="btn btn--primary specialMenuDayBook" href="%s/reservas?date=%s">%s</a></div>`, editorialSameLanguage("", "/en", lang), html.EscapeString(menu.SpecialDate.Date), editorialSameLanguage("Reservar para esta fecha", "Book this date", lang))
	}
	b.WriteString(`</div></section><section class="menuBody"><div class="container">`)
	if menu.SpecialMenuImageURL != "" {
		image("specialMenuImageContainer", "specialMenuImage", menu.SpecialMenuImageURL, menu.MenuTitle)
	}
	b.WriteString(`<div class="specialMenuSections">`)
	for _, section := range menu.SpecialMenuSections {
		b.WriteString(`<article class="specialMenuSection">`)
		text(`<h2 class="specialMenuSectionTitle">`, section.Title, `</h2>`)
		if section.Price != nil {
			text(`<p class="specialMenuSectionPrice">`, editorialEuro(*section.Price)+"€ / pax", `</p>`)
		}
		if section.ImageURL != "" {
			image("specialMenuSectionImageWrap", "specialMenuSectionImage", section.ImageURL, firstNonEmpty(section.Title, menu.MenuTitle))
		}
		for _, dish := range section.Principales {
			text(`<p>`, dish.Title, `</p>`)
		}
		b.WriteString(`</article>`)
	}
	b.WriteString(`</div></div></section>`)
	specialMenuPracticalHTML(&b, menu, lang)
	b.WriteString(`</div><section class="container menu-seo-content editorial-faq">`)
	for _, paragraph := range specialMenuParagraphs(editorialSameLanguage(menu.SEOIntro, menu.SEOIntroEnglish, lang)) {
		text(`<p>`, paragraph, `</p>`)
	}
	for _, item := range specialMenuFAQ(menu, lang) {
		text(`<h3>`, item[0], `</h3>`)
		text(`<p>`, item[1], `</p>`)
	}
	b.WriteString(`</section>`)
	return b.String()
}

// specialMenuPracticalHTML mirrors the facts of SpecialMenuPractical.
func specialMenuPracticalHTML(b *strings.Builder, menu publicMenuItemSpecial, lang string) {
	say := func(es, en string) string { return editorialSameLanguage(es, en, lang) }
	fact := func(label, value string) {
		b.WriteString(`<li><strong>` + label + `: </strong>` + html.EscapeString(value) + `</li>`)
	}
	fmt.Fprintf(b, `<section class="section container specialMenuPractical"><h2>%s</h2><ul class="specialMenuPracticalList">`, say("Información práctica", "Practical information"))
	if menu.SpecialDate != nil {
		if day, err := time.Parse("2006-01-02", menu.SpecialDate.Date); err == nil {
			value := say(botFormatSpanishDate(day), day.Format("Monday 2 January 2006"))
			if menu.SpecialDate.Title != "" {
				value += " · " + menu.SpecialDate.Title
			}
			fact(say("Fecha", "Date"), value)
		}
	}
	var prices []string
	for _, section := range menu.SpecialMenuSections {
		if section.Price != nil {
			prices = append(prices, firstNonEmpty(section.Title, menu.MenuTitle)+": "+editorialEuro(*section.Price)+" € "+say("por persona", "per person"))
		}
	}
	if len(prices) > 0 {
		fact(say("Precios", "Prices"), strings.Join(prices, " · "))
	}
	if menu.SpecialDate != nil && menu.SpecialDate.PrereservaEnabled && !menu.Completo {
		fact(say("Reserva", "Booking"), say("para esta fecha es necesaria una prerreserva.", "a pre-booking is required for this date."))
	}
	fact(say("Alergias e intolerancias", "Allergies and intolerances"), say("indícalas al reservar o escríbenos por WhatsApp y te confirmamos las opciones disponibles.", "tell us when booking or message us on WhatsApp and we will confirm the available options."))
	fact(say("Dónde", "Where"), say("Alquería Villa Carmen, C/ Sequia de Rascanya, 2, 46470 Catarroja (Valencia), con aparcamiento junto al restaurante.", "Alquería Villa Carmen, C/ Sequia de Rascanya, 2, 46470 Catarroja (Valencia), with parking next to the restaurant."))
	b.WriteString(`</ul></section>`)
}

// fillSpecialShell replaces the tokens the prerender left in the shell: HTML
// escaping in the document, JSON escaping inside the structured data.
func fillSpecialShell(shell string, menu publicMenuItemSpecial, pagePath, lang string) string {
	title := specialMenuTitle(menu, lang)
	name, _, _ := strings.Cut(title, "|")
	values := []string{"__SM_NAME__ | __SM_BRAND__", title, "__SM_NAME__", strings.TrimSpace(name), "__SM_DESCRIPTION__", specialMenuDescription(menu, lang), specialShellToken, pagePath}
	inHTML, inJSON := make([]string, len(values)), make([]string, len(values))
	for i, value := range values {
		inHTML[i], inJSON[i] = value, value
		if i%2 == 1 {
			quoted, _ := json.Marshal(value)
			inHTML[i], inJSON[i] = html.EscapeString(value), string(quoted[1:len(quoted)-1])
		}
	}
	document, data := strings.NewReplacer(inHTML...), strings.NewReplacer(inJSON...)
	var b strings.Builder
	for {
		before, rest, found := strings.Cut(shell, jsonLDOpen)
		b.WriteString(document.Replace(before))
		if !found {
			return b.String()
		}
		block, after, _ := strings.Cut(rest, "</script>")
		attributes, graph, _ := strings.Cut(block, ">")
		b.WriteString(jsonLDOpen + attributes + ">" + specialMenuGraph(data.Replace(graph), menu, lang) + "</script>")
		shell = after
	}
}

// specialMenuGraph adds the visible FAQ to the structured data. There is never
// an Offer here: a special menu sells no Product.
func specialMenuGraph(raw string, menu publicMenuItemSpecial, lang string) string {
	faq := specialMenuFAQ(menu, lang)
	var data map[string]any
	if len(faq) == 0 || json.Unmarshal([]byte(raw), &data) != nil {
		return raw
	}
	graph, ok := data["@graph"].([]any)
	if !ok {
		return raw
	}
	questions := make([]any, 0, len(faq))
	for _, item := range faq {
		questions = append(questions, map[string]any{"@type": "Question", "name": item[0], "acceptedAnswer": map[string]any{"@type": "Answer", "text": item[1]}})
	}
	data["@graph"] = append(graph, map[string]any{"@type": "FAQPage", "inLanguage": lang, "mainEntity": questions})
	encoded, err := json.Marshal(data)
	if err != nil {
		return raw
	}
	return string(encoded)
}

func specialMenuMarkdown(page specialMenuPage, menu publicMenuItemSpecial, content, lang string) []byte {
	name, _, _ := strings.Cut(specialMenuTitle(menu, lang), "|")
	prefix, alternate, other := "", "/en", "en"
	if lang == "en" {
		prefix, alternate, other = "/en", "", "es"
	}
	title, _ := json.Marshal(strings.TrimSpace(name))
	var b bytes.Buffer
	fmt.Fprintf(&b, "---\ntitle: %s\nlang: %s\ncanonical: %s\nalternate_%s: %s\nlastmod: %s\nrobots: noindex, follow\n---\n\n",
		title, lang, seoLiveIndexOrigin+prefix+page.path(), other, seoLiveIndexOrigin+alternate+page.path(), page.lastmod())
	b.WriteString(publicHTMLToMarkdown(content) + "\n")
	return b.Bytes()
}
