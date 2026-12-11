package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The baked sitemap entries for /platos/, /vinos/, /en/platos/ and /en/vinos/
// are replaced by the live ones, so the live entries must list the English
// URLs as their own <url> blocks: before, they only appeared as hreflang
// alternates of the Spanish entries and Search Console never saw them in the
// sitemap even though they answer 200.
func TestSeoLiveIndexSitemapListsEnglishItemURLs(t *testing.T) {
	dir := t.TempDir()
	baked := `<?xml version="1.0" encoding="UTF-8"?>` +
		`<urlset xmlns="http://www.sitemaps.org/schemas/sitemap/0.9" xmlns:xhtml="http://www.w3.org/1999/xhtml">` +
		`<url><loc>https://www.alqueriavillacarmen.com/contacto</loc></url>` +
		`<url><loc>https://www.alqueriavillacarmen.com/platos/viejo</loc></url>` +
		`<url><loc>https://www.alqueriavillacarmen.com/en/platos/viejo</loc></url>` +
		`<url><loc>https://www.alqueriavillacarmen.com/vinos/viejo</loc></url>` +
		`<url><loc>https://www.alqueriavillacarmen.com/en/vinos/viejo</loc></url>` +
		`</urlset>`
	if err := os.WriteFile(filepath.Join(dir, "sitemap.xml"), []byte(baked), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, page := range []string{
		"platos/arroz", "en/platos/arroz",
		"vinos/tinto", "en/vinos/tinto",
		"platos/solo-es",
	} {
		if err := os.MkdirAll(filepath.Join(dir, page), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, page, "index.html"), []byte("<html></html>"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	snapshot := &seoLiveSnapshot{items: []seoItemRoute{
		{Path: "/platos/arroz", UpdatedAt: "2026-12-09T10:00:00Z"},
		{Path: "/vinos/tinto", UpdatedAt: "2026-12-08T10:00:00Z"},
		{Path: "/platos/solo-es", UpdatedAt: "2026-12-07T10:00:00Z"},
	}}
	handler := newSeoLiveIndex(dir,
		http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) }),
		func(r *http.Request) (*seoLiveSnapshot, error) { return snapshot, nil },
		nil, nil)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sitemap.xml", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body %q", rec.Code, rec.Body.String())
	}
	body := rec.Body.String()

	entryFor := func(loc string) string {
		t.Helper()
		for _, block := range strings.Split(body, "<url>") {
			if strings.Contains(block, "<loc>"+loc+"</loc>") {
				return block
			}
		}
		t.Fatalf("no <url> entry for %s in %s", loc, body)
		return ""
	}

	for _, pair := range []struct{ es, en, lastmod string }{
		{seoLiveIndexOrigin + "/platos/arroz", seoLiveIndexOrigin + "/en/platos/arroz", "2026-12-09"},
		{seoLiveIndexOrigin + "/vinos/tinto", seoLiveIndexOrigin + "/en/vinos/tinto", "2026-12-08"},
	} {
		for _, loc := range []string{pair.es, pair.en} {
			if got := strings.Count(body, "<loc>"+loc+"</loc>"); got != 1 {
				t.Errorf("<loc>%s</loc> appears %d times, want 1", loc, got)
			}
			entry := entryFor(loc)
			for _, want := range []string{
				"<lastmod>" + pair.lastmod + "</lastmod>",
				`<xhtml:link rel="alternate" hreflang="es" href="` + pair.es + `"/>`,
				`<xhtml:link rel="alternate" hreflang="en" href="` + pair.en + `"/>`,
				`<xhtml:link rel="alternate" hreflang="x-default" href="` + pair.es + `"/>`,
			} {
				if !strings.Contains(entry, want) {
					t.Errorf("entry for %s missing %q: %s", loc, want, entry)
				}
			}
		}
	}

	if strings.Contains(body, "viejo") {
		t.Errorf("baked item URLs survived in %s", body)
	}
	if !strings.Contains(body, "<loc>"+seoLiveIndexOrigin+"/contacto</loc>") {
		t.Errorf("unrelated baked entry dropped in %s", body)
	}
	// A page without an English version keeps a single Spanish entry and
	// declares no English alternate.
	solo := entryFor(seoLiveIndexOrigin + "/platos/solo-es")
	if strings.Contains(solo, `hreflang="en"`) || strings.Contains(body, "/en/platos/solo-es") {
		t.Errorf("Spanish-only page gained an English entry/alternate: %s", body)
	}
}
