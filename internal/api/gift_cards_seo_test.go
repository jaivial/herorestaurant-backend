package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"preactvillacarmen/internal/giftcards"
)

func giftSEOTestHandler(t *testing.T) http.Handler {
	dir := t.TempDir()
	files := map[string]string{
		"gift-shell.html": "<html><head>" + giftSEOHeadMarker + "</head><body></body></html>",
		"404.html":        "not found",
		"index.html":      "<html><head></head></html>",
		"sitemap.xml":     "<urlset></urlset>",
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{}
	next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusTeapot) })
	return s.giftSEOHandler(dir, next)
}

func TestGiftSEOPrivateRoutesAreNoindex(t *testing.T) {
	h := giftSEOTestHandler(t)
	for _, p := range []string{"/tarjetas-regalo/checkout", "/tarjetas-regalo/recuperar", "/tarjetas-regalo/pedido/cs_1", "/tarjetas-regalo/t/abc", "/gc/v/xyz"} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, p, nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("X-Robots-Tag"), "noindex") || !strings.Contains(rec.Body.String(), "noindex") {
			t.Fatalf("%s: code=%d robots=%q", p, rec.Code, rec.Header().Get("X-Robots-Tag"))
		}
	}
}

func TestGiftSEOUnknownSlugIs404AndRegalaFallsThrough(t *testing.T) {
	h := giftSEOTestHandler(t)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tarjetas-regalo/no-existe", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("slug code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/regala", nil))
	if rec.Code != http.StatusTeapot {
		t.Fatalf("regala not ready code=%d", rec.Code)
	}
}

func TestGiftProductHeadRendersSEO(t *testing.T) {
	p := &giftcards.Product{ID: 1, Slug: "menu-x", Name: "Menu <X>", Description: "Desc", PriceCents: 4000, Currency: "EUR"}
	head := giftProductHead(giftSEOState{origin: "https://example.com"}, p)
	for _, want := range []string{"<title>", "meta name=\"description\"", "rel=\"canonical\" href=\"https://example.com/tarjetas-regalo/menu-x\"", "og:title", "\"@type\":\"Product\"", "\"@type\":\"Offer\"", "\"price\":\"40.00\"", "BreadcrumbList"} {
		if !strings.Contains(head, want) {
			t.Fatalf("missing %q in %s", want, head)
		}
	}
	if strings.Contains(head, "<X>") {
		t.Fatal("name not escaped")
	}
}
