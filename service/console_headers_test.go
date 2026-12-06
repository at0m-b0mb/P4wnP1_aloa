package service

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The console's static files must not be frameable, must carry a CSP that
// forbids inline script, and http.FileServer must not list a directory.
func TestConsoleStaticHardening(t *testing.T) {
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, "app", "js"), 0o755); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "app", "index.html"), []byte("<!doctype html>"), 0o644)
	os.WriteFile(filepath.Join(root, "app", "js", "app.js"), []byte("1"), 0o644)

	fs := http.FileServer(noListingFS{http.Dir(root)})
	serve := func(path string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		setConsoleSecurityHeaders(w.Header())
		fs.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		return w
	}

	w := serve("/app/")
	if w.Code != 200 {
		t.Fatalf("/app/ = %d; a directory WITH index.html must still serve", w.Code)
	}
	csp := w.Header().Get("Content-Security-Policy")
	for _, want := range []string{"frame-ancestors 'none'", "script-src 'self'", "object-src 'none'"} {
		if !strings.Contains(csp, want) {
			t.Errorf("CSP %q lacks %q", csp, want)
		}
	}
	if strings.Contains(csp, "script-src 'self' 'unsafe-inline'") {
		t.Error("CSP allows inline script")
	}
	if w.Header().Get("X-Frame-Options") != "DENY" || w.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("missing frame/nosniff headers: %v", w.Header())
	}

	if w := serve("/app/js/"); w.Code != 404 {
		t.Errorf("/app/js/ = %d (%q); a directory without index.html must not be listed", w.Code, w.Body.String())
	}
	if w := serve("/app/js/app.js"); w.Code != 200 {
		t.Errorf("/app/js/app.js = %d; files must still serve", w.Code)
	}
}
