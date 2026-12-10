package web

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/kernel"
)

func TestServerStaticSPARoutingAndSecurityGuards(t *testing.T) {
	k := kernel.New(kernel.Options{})
	defer k.Shutdown(t.Context())

	www := t.TempDir()
	_ = os.MkdirAll(filepath.Join(www, "assets"), 0o755)
	_ = os.WriteFile(filepath.Join(www, "index.html"), []byte("<html>SPA-OK</html>"), 0o644)
	_ = os.WriteFile(filepath.Join(www, "assets", "app.js"), []byte("console.log('ok');"), 0o644)

	srv := &Server{Kernel: k, WWWRoot: www}
	h := srv.Handler()

	// /health -> 200
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("/health failed: %d %s", rec.Code, rec.Body.String())
	}

	// Unauthenticated /api/admin/unknown -> 401 (never SPA fallback)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/nonexistent", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unknown /api/admin, got %d %s", rec.Code, rec.Body.String())
	}

	// SPA history fallback -> index.html
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sites/dashboard", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "SPA-OK") {
		t.Fatalf("SPA fallback failed: %d %s", rec.Code, rec.Body.String())
	}

	// Immutable asset cache header + explicit JS content type
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset serve failed: %d cc=%s", rec.Code, rec.Header().Get("Cache-Control"))
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("expected javascript Content-Type, got %q", ct)
	}

	// Missing asset -> 404 (never SPA fallback)
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/missing-404.js", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404 on missing asset, got %d", rec.Code)
	}
}

func TestStaticContentTypeOverrides(t *testing.T) {
	cases := map[string]string{
		".js":    "text/javascript",
		".mjs":   "text/javascript",
		".css":   "text/css",
		".html":  "text/html",
		".svg":   "image/svg+xml",
		".woff2": "font/woff2",
		".wasm":  "application/wasm",
	}
	for ext, want := range cases {
		if got := staticContentType(ext); !strings.Contains(got, want) {
			t.Errorf("staticContentType(%q) = %q, want contains %q", ext, got, want)
		}
	}
}
