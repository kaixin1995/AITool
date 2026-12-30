package web

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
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
		SerialNumber: big.NewInt(time.Now().UnixNano()),
		Subject:      pkix.Name{CommonName: cn},
		DNSNames:     []string{cn, "localhost"},
		IPAddresses:  []net.IP{net.ParseIP("127.0.0.1")},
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

func TestServerStrictDomainAndProtocolGuard(t *testing.T) {
	k := kernel.New(kernel.Options{})
	defer k.Shutdown(t.Context())

	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedCertPair(t, dir, "ai.example.com")
	mgr, err := tlsconfig.NewManager(filepath.Join(dir, "server-tls.json"), nil)
	if err != nil {
		t.Fatalf("new tls manager: %v", err)
	}
	if _, err := mgr.Update(tlsconfig.Settings{
		Mode:         tlsconfig.ModeHTTPS,
		Domains:      "ai.example.com",
		StrictDomain: true,
		CertFile:     certPath,
		KeyFile:      keyPath,
	}); err != nil {
		t.Fatalf("update tls settings: %v", err)
	}

	srv := &Server{Kernel: k, TLS: mgr, listenAddr: ":5029", listenPort: 5029}
	h := srv.Handler()

	// 1. Direct IP access blocked with 421 Misdirected Request
	req := httptest.NewRequest(http.MethodGet, "http://1.2.3.4:5029/login", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMisdirectedRequest {
		t.Fatalf("expected 421 for unbound IP host, got %d", rec.Code)
	}

	// 2. Localhost /health probe is exempted from strict domain
	req = httptest.NewRequest(http.MethodGet, "http://127.0.0.1:5029/health", nil)
	req.RemoteAddr = "127.0.0.1:43210"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for loopback /health, got %d", rec.Code)
	}

	// 3. Stale HTTP keep-alive request after switching to HTTPS -> 301 redirect to https on same fixed port + Connection: close
	req = httptest.NewRequest(http.MethodGet, "http://ai.example.com:5029/dashboard?a=1", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusMovedPermanently {
		t.Fatalf("expected 301 redirect on GET, got %d", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "https://ai.example.com:5029/dashboard?a=1" {
		t.Fatalf("unexpected redirect location: %q", loc)
	}
	if rec.Header().Get("Connection") != "close" {
		t.Fatalf("expected Connection: close on protocol mismatch")
	}

	// 4. Stale HTTP POST -> 308 Permanent Redirect
	req = httptest.NewRequest(http.MethodPost, "http://ai.example.com:5029/v1/chat/completions", nil)
	req.RemoteAddr = "203.0.113.10:55555"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusPermanentRedirect {
		t.Fatalf("expected 308 redirect on POST, got %d", rec.Code)
	}

	// 5. HTTPS request gets HSTS and passes through
	req = httptest.NewRequest(http.MethodGet, "https://ai.example.com:5029/health", nil)
	req.TLS = &tls.ConnectionState{}
	req.RemoteAddr = "203.0.113.10:55556"
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200 for HTTPS request, got %d", rec.Code)
	}
	if hsts := rec.Header().Get("Strict-Transport-Security"); !strings.Contains(hsts, "max-age=") {
		t.Fatalf("expected HSTS header on HTTPS response, got %q", hsts)
	}
}

// TestServerSinglePortLiveProtocolSwitchAndCertReload 端到端实测同一固定端口 HTTP ↔ HTTPS 二选一切换与证书热重载。
func TestServerSinglePortLiveProtocolSwitchAndCertReload(t *testing.T) {
	k := kernel.New(kernel.Options{})
	defer k.Shutdown(t.Context())

	dir := t.TempDir()
	certPath, keyPath := writeSelfSignedCertPair(t, dir, "v1.local")
	mgr, err := tlsconfig.NewManager(filepath.Join(dir, "server-tls.json"), nil)
	if err != nil {
		t.Fatalf("new tls manager: %v", err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port

	ctx, cancel := context.WithCancel(context.Background())
	srv := &Server{Kernel: k, TLS: mgr}
	done := make(chan error, 1)
	go func() {
		done <- srv.ServeListener(ctx, ln)
	}()
	defer func() {
		cancel()
		<-done
	}()

	httpClient := &http.Client{
		Transport: &http.Transport{DisableKeepAlives: true},
		Timeout:   5 * time.Second,
	}
	httpsClient := &http.Client{
		Transport: &http.Transport{
			DisableKeepAlives: true,
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
		},
		Timeout: 5 * time.Second,
	}

	// 1. 初始纯 HTTP 模式：同一端口 HTTP 正常 200
	resp, err := httpClient.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatalf("initial HTTP /health failed: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 || !strings.Contains(string(body), `"ok"`) {
		t.Fatalf("unexpected HTTP /health: %d %s", resp.StatusCode, string(body))
	}

	// 2. 切换同一端口为 HTTPS 模式（不重启、不换端口、不并存 HTTP）
	st, err := mgr.Update(tlsconfig.Settings{
		Mode:     tlsconfig.ModeHTTPS,
		CertFile: certPath,
		KeyFile:  keyPath,
	})
	if err != nil {
		t.Fatalf("switch to HTTPS failed: %v", err)
	}
	if !st.HTTPSListening || st.ActiveScheme != tlsconfig.ModeHTTPS || st.ListenPort != port {
		t.Fatalf("unexpected status after HTTPS switch: %+v", st)
	}

	// 2a. 原 HTTP 在同一端口不再提供业务服务（返回 400 TLS mismatch）
	plainResp, err := httpClient.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err == nil {
		plainResp.Body.Close()
		if plainResp.StatusCode == 200 {
			t.Fatalf("expected HTTP to be disabled when HTTPS is active on the same port, got 200")
		}
	}

	// 2b. 同一端口 HTTPS 正常返回 200 + HSTS + v1 证书
	tlsResp, err := httpsClient.Get(fmt.Sprintf("https://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatalf("HTTPS /health on same port failed: %v", err)
	}
	tlsResp.Body.Close()
	if tlsResp.StatusCode != 200 || !strings.Contains(tlsResp.Header.Get("Strict-Transport-Security"), "max-age=") {
		t.Fatalf("unexpected HTTPS response: status=%d hsts=%q", tlsResp.StatusCode, tlsResp.Header.Get("Strict-Transport-Security"))
	}
	if tlsResp.TLS == nil || len(tlsResp.TLS.PeerCertificates) == 0 || tlsResp.TLS.PeerCertificates[0].Subject.CommonName != "v1.local" {
		t.Fatalf("expected v1.local cert, got %+v", tlsResp.TLS)
	}

	// 3. 证书续期热重载：替换磁盘文件并重载，同一端口下次握手立即拿到 v2.local 证书
	writeSelfSignedCertPair(t, dir, "v2.local")
	if _, err := mgr.ReloadCertificate(); err != nil {
		t.Fatalf("ReloadCertificate failed: %v", err)
	}
	tlsResp2, err := httpsClient.Get(fmt.Sprintf("https://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatalf("HTTPS /health after cert reload failed: %v", err)
	}
	tlsResp2.Body.Close()
	if tlsResp2.TLS == nil || len(tlsResp2.TLS.PeerCertificates) == 0 || tlsResp2.TLS.PeerCertificates[0].Subject.CommonName != "v2.local" {
		t.Fatalf("expected v2.local cert after hot reload, got %+v", tlsResp2.TLS)
	}

	// 4. 切回 HTTP 模式：同一端口立即恢复纯 HTTP
	if _, err := mgr.Update(tlsconfig.Settings{Mode: tlsconfig.ModeHTTP}); err != nil {
		t.Fatalf("switch back to HTTP failed: %v", err)
	}
	respBack, err := httpClient.Get(fmt.Sprintf("http://127.0.0.1:%d/health", port))
	if err != nil {
		t.Fatalf("HTTP /health after switching back failed: %v", err)
	}
	respBack.Body.Close()
	if respBack.StatusCode != 200 {
		t.Fatalf("expected 200 after switching back to HTTP, got %d", respBack.StatusCode)
	}
}

func TestServerGzipStaticAssetsAndBypassProxyPaths(t *testing.T) {
	k := kernel.New(kernel.Options{})
	defer k.Shutdown(t.Context())

	www := t.TempDir()
	_ = os.MkdirAll(filepath.Join(www, "assets"), 0o755)
	jsPayload := strings.Repeat("export const hello = 'aitool-static-gzip-check';\n", 100)
	cssPayload := strings.Repeat(".card { color: #3366ff; margin: 12px; }\n", 100)
	htmlPayload := "<!doctype html><html><body><div id='app'>AI Tool</div></body></html>"
	pngPayload := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00, 0x0d}
	_ = os.WriteFile(filepath.Join(www, "index.html"), []byte(htmlPayload), 0o644)
	_ = os.WriteFile(filepath.Join(www, "assets", "chunk.js"), []byte(jsPayload), 0o644)
	_ = os.WriteFile(filepath.Join(www, "assets", "style.css"), []byte(cssPayload), 0o644)
	_ = os.WriteFile(filepath.Join(www, "assets", "logo.png"), pngPayload, 0o644)

	srv := &Server{Kernel: k, WWWRoot: www}
	h := srv.Handler()

	// 1. JS / CSS / SPA index.html 带 Accept-Encoding: gzip 时应返回有效 gzip 压缩内容
	for _, tc := range []struct {
		path string
		want string
	}{
		{"/assets/chunk.js", jsPayload},
		{"/assets/style.css", cssPayload},
		{"/", htmlPayload},
	} {
		req := httptest.NewRequest(http.MethodGet, tc.path, nil)
		req.Header.Set("Accept-Encoding", "gzip, br")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("%s status=%d", tc.path, rec.Code)
		}
		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s expected Content-Encoding=gzip, got %q", tc.path, rec.Header().Get("Content-Encoding"))
		}
		if !strings.Contains(rec.Header().Get("Vary"), "Accept-Encoding") {
			t.Fatalf("%s expected Vary: Accept-Encoding, got %q", tc.path, rec.Header().Get("Vary"))
		}
		gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
		if err != nil {
			t.Fatalf("%s gzip reader: %v", tc.path, err)
		}
		plain, err := io.ReadAll(gr)
		_ = gr.Close()
		if err != nil || string(plain) != tc.want {
			t.Fatalf("%s decompressed mismatch: err=%v len=%d want=%d", tc.path, err, len(plain), len(tc.want))
		}
		if tc.path != "/" && rec.Body.Len() >= len(tc.want) {
			t.Fatalf("%s gzip did not shrink payload: gz=%d raw=%d", tc.path, rec.Body.Len(), len(tc.want))
		}
	}

	// 2. 二进制图片资源不应启用 gzip
	reqImg := httptest.NewRequest(http.MethodGet, "/assets/logo.png", nil)
	reqImg.Header.Set("Accept-Encoding", "gzip")
	recImg := httptest.NewRecorder()
	h.ServeHTTP(recImg, reqImg)
	if recImg.Code != http.StatusOK || recImg.Header().Get("Content-Encoding") != "" {
		t.Fatalf("png should not be gzipped: code=%d ce=%q", recImg.Code, recImg.Header().Get("Content-Encoding"))
	}

	// 3. HEAD 请求不应写入 gzip 响应体
	reqHead := httptest.NewRequest(http.MethodHead, "/assets/chunk.js", nil)
	reqHead.Header.Set("Accept-Encoding", "gzip")
	recHead := httptest.NewRecorder()
	h.ServeHTTP(recHead, reqHead)
	if recHead.Code != http.StatusOK || recHead.Body.Len() != 0 || recHead.Header().Get("Content-Encoding") != "" {
		t.Fatalf("HEAD should have empty body and no gzip: code=%d len=%d ce=%q", recHead.Code, recHead.Body.Len(), recHead.Header().Get("Content-Encoding"))
	}

	// 4. /v1/* 代理路径绝不触碰 gzip
	reqV1 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	reqV1.Header.Set("Accept-Encoding", "gzip")
	recV1 := httptest.NewRecorder()
	h.ServeHTTP(recV1, reqV1)
	if recV1.Header().Get("Content-Encoding") != "" {
		t.Fatalf("/v1/* must bypass gzip, got ce=%q", recV1.Header().Get("Content-Encoding"))
	}
}
