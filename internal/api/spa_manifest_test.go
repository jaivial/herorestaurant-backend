package api

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestSPAHandlerServesWebManifestMIME(t *testing.T) {
	dir := t.TempDir()
	manifest := []byte(`{"name":"Villa Carmen"}`)
	if err := os.WriteFile(filepath.Join(dir, "site.webmanifest"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	SPAHandler(dir).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/site.webmanifest", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rec.Code)
	}
	if got, want := rec.Header().Get("Content-Type"), "application/manifest+json"; got != want {
		t.Fatalf("expected manifest MIME %q, got %q", want, got)
	}
	if rec.Body.String() != string(manifest) {
		t.Fatal("manifest content changed")
	}
}

// On the canonical host the SPA chain answers these URLs, so the composition
// must reach the final URL in a single 301: /en/index.php used to go to /en/
// and then to /en, and /menu/<id>/ to /menu/<id> and then to the slug.
func TestTrailingSlashAndSPAResolveRedirectChainsInOneHop(t *testing.T) {
	dir := t.TempDir()
	manifest := []byte(`{"redirects":{"/index.php":"/"},"menuPaths":{"3":"/menu/menu-tres","41":"/menu/menu-del-dia","52":"/menu/menu-cincuenta-y-dos","99004":"/menu/menu-grande"}}`)
	if err := os.WriteFile(filepath.Join(dir, "seo-routes.json"), manifest, 0o600); err != nil {
		t.Fatal(err)
	}
	handler := trailingSlashRedirect(readSEORoutesManifest(os.DirFS(dir)), SPAHandler(dir))
	for _, test := range []struct{ path, wantLocation string }{
		{"/en/index.php", "/en"},
		{"/en/index.php?utm_source=seo", "/en?utm_source=seo"},
		{"/index.php", "/"},
		{"/menu/3/", "/menu/menu-tres"},
		{"/menu/41/?utm_source=seo", "/menu/menu-del-dia?utm_source=seo"},
		{"/en/menu/52/", "/en/menu/menu-cincuenta-y-dos"},
		{"/menu/99004/", "/menu/menu-grande"},
		{"/menu/999/", "/menu/999"},
		{"/contacto/", "/contacto"},
		{"/en/", "/en"},
	} {
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, test.path, nil))
		if rec.Code != http.StatusMovedPermanently || rec.Header().Get("Location") != test.wantLocation {
			t.Errorf("%s: status=%d location=%q, want 301 %q", test.path, rec.Code, rec.Header().Get("Location"), test.wantLocation)
		}
	}
}
