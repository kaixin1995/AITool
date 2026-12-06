package web

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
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

	// /health -> 200 + security headers
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/health", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"ok"`) {
		t.Fatalf("/health failed: %d %s", rec.Code, rec.Body.String())
	}
	if rec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing X-Content-Type-Options: %q", rec.Header().Get("X-Content-Type-Options"))
	}
	if rec.Header().Get("X-Frame-Options") != "DENY" {
		t.Fatalf("missing X-Frame-Options: %q", rec.Header().Get("X-Frame-Options"))
	}
	if rec.Header().Get("Referrer-Policy") != "no-referrer" {
		t.Fatalf("missing Referrer-Policy: %q", rec.Header().Get("Referrer-Policy"))
	}

	// Unauthenticated /api/admin/unknown -> 401 (never SPA fallback) + Cache-Control: no-store
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/nonexistent", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on unknown /api/admin, got %d %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("expected Cache-Control: no-store on /api/*, got %q", rec.Header().Get("Cache-Control"))
	}

	// SPA history fallback -> index.html
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/sites/dashboard", nil))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "SPA-OK") {
		t.Fatalf("SPA fallback failed: %d %s", rec.Code, rec.Body.String())
	}

	// Immutable asset cache header
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/assets/app.js", nil))
	if rec.Code != 200 || !strings.Contains(rec.Header().Get("Cache-Control"), "immutable") {
		t.Fatalf("asset serve failed: %d cc=%s", rec.Code, rec.Header().Get("Cache-Control"))
	}
}

func writeSelfSignedCertPair(t *testing.T, dir, cn string) (string, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn},
		NotBefore:    time.Now().Add(-time.Hour),
		NotAfter:     time.Now().Add(24 * time.Hour),
		KeyUsage:     x509.KeyUsageDigitalSignature,
		ExtKeyUsage:  []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &priv.PublicKey, priv)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, err := x509.MarshalECPrivateKey(priv)
	if err != nil {
		t.Fatalf("marshal key: %v", err)
	}
	certPath := filepath.Join(dir, "fullchain.pem")
	keyPath := filepath.Join(dir, "privkey.pem")
	_ = os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600)
	_ = os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600)
	return certPath, keyPath
}

func TestServerStrictDomainAndForceHTTPS(t *testing.T) {
	k := kernel.New(kernel.Options{})
	defer k.Shutdown(t.Context())

	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedCertPair(t, dir, "ai.example.com")
	mgr, err := tlsconfig.NewManager(filepath.Join(dir, "server-tls.json"), nil)
	if err != nil {
		t.Fatalf("new tls manager: %v", err)
	}
	if _, err := mgr.Update(tlsconfig.Settings{
		Mode:         tlsconfig.ModeForceHTTPS,
		Domains:      "ai.example.com",
		StrictDomain: true,
		HTTPSPort:    8443,
		CertFile:     certPath,
		KeyFile:      keyPath,
	}); err != nil {
		t.Fatalf("update tls settings: %v", err)
	}

	srv := &Server{Kernel: k, TLS: mgr}
	h := srv.Handler()

	// 1. Direct IP access blocked with 421 Misdirected Request
	req := httptest.NewRequest(http.MethodGet, "http://1.2.3.4:5029/login", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("expected 421 for unbound IP host, got %d", rec.Code)
	}

	// 2. Localhost /health probe is exempted from strict domain & force HTTPS
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:5029/health", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback /health, got %d", rec.Code)
	}

	// 3. Bound domain over HTTP GET -> 301 redirect to https://ai.example.com:8443/dashboard?a=1
	req = httptest.NewRequest(http.MethodGet, "http://ai.example.com:5029/dashboard?a=1", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301 redirect on GET, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://ai.example.com:8443/dashboard?a=1" {
		t.Fatalf("unexpected redirect location: %q", loc)
	}

	// 4. Bound domain over HTTP POST -> 308 Permanent Redirect (preserves method/body)
	req = httptest.NewRequest(http.MethodPost, "http://ai.example.com/v1/chat/completions", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("expected 308 redirect on POST, got %d", rec.Code)
	}

	// 5. HTTPS request (via loopback reverse proxy X-Forwarded-Proto: https) gets HSTS and passes through
	req = httptest.NewRequest(http.MethodGet, "http://ai.example.com/health", nil)
	req.RemoteAddr = "127.0.0.1:43211"
	req.Header.Set("X-Forwarded-Proto", "https")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for proxied HTTPS request, got %d", rec.Code)
	}
	if hsts := rec.Header().Get("Strict-Transport-Security"); !strings.Contains(hsts, "max-age=") {
		t.Fatalf("expected HSTS header on force_https HTTPS response, got %q", hsts)
	}
}
