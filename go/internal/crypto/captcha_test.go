package crypto

import (
	"bytes"
	"encoding/base64"
	"image/png"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestCaptchaGenerateVerifyAndOneTimeUse(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	svc := NewCaptchaService()
	svc.Now = func() time.Time { return now }

	ch, err := svc.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if ch.ID == "" || !strings.HasPrefix(ch.ImageDataURL, "data:image/png;base64,") || ch.ExpiresInSeconds != 300 {
		t.Fatalf("unexpected captcha challenge: %+v", ch)
	}

	b64 := strings.TrimPrefix(ch.ImageDataURL, "data:image/png;base64,")
	pngBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(pngBytes))
	if err != nil {
		t.Fatalf("invalid PNG captcha payload: %v", err)
	}
	if img.Bounds().Dx() != 132 || img.Bounds().Dy() != 44 {
		t.Fatalf("unexpected captcha image size: %v", img.Bounds())
	}
	code := svc.PeekCodeForTest(ch.ID)
	if len(code) != captchaCodeLen {
		t.Fatalf("expected %d-char code, got %q", captchaCodeLen, code)
	}
	// 光栅 PNG 绝不得包含明文 <text> 或答案明文字符串
	if bytes.Contains(pngBytes, []byte("<text")) || bytes.Contains(pngBytes, []byte(code)) {
		t.Fatalf("captcha image payload must not leak plaintext answer")
	}

	// Wrong attempt must consume and invalidate challenge immediately (no replay).
	ch2, err := svc.Generate()
	if err != nil {
		t.Fatal(err)
	}
	code2 := svc.PeekCodeForTest(ch2.ID)
	if svc.Verify(ch2.ID, "ZZZZ") {
		t.Fatalf("expected wrong captcha to fail")
	}
	if svc.Verify(ch2.ID, code2) {
		t.Fatalf("captcha should be one-time-use after first failed attempt")
	}

	// Valid case-insensitive verification works once, then replay is rejected.
	if !svc.Verify(ch.ID, strings.ToLower(code)) {
		t.Fatalf("expected valid case-insensitive captcha %q to verify", code)
	}
	if svc.Verify(ch.ID, code) {
		t.Fatalf("replay of consumed captcha must be rejected")
	}

	// Expired captcha is rejected.
	ch3, err := svc.Generate()
	if err != nil {
		t.Fatal(err)
	}
	code3 := svc.PeekCodeForTest(ch3.ID)
	now = now.Add(captchaTTL + time.Second)
	if svc.Verify(ch3.ID, code3) {
		t.Fatalf("expired captcha must fail")
	}
}

func TestExtractClientIPLoopbackTrustAndSpoofDefense(t *testing.T) {
	// 1. Loopback reverse proxy with X-Real-IP -> prefers X-Real-IP over client-spoofed XFF
	r1 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r1.RemoteAddr = "127.0.0.1:45678"
	r1.Header.Set("X-Real-IP", "203.0.113.99")
	r1.Header.Set("X-Forwarded-For", "1.1.1.1, 203.0.113.99")
	if got := ExtractClientIP(r1); got != "203.0.113.99" {
		t.Fatalf("loopback X-Real-IP got %q, want 203.0.113.99", got)
	}

	// 2. Loopback reverse proxy with multi-hop XFF (no X-Real-IP) -> takes RIGHTMOST IP (appended by proxy), ignoring spoofed leftmost IP
	r1b := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r1b.RemoteAddr = "127.0.0.1:45678"
	r1b.Header.Set("X-Forwarded-For", "1.2.3.4, 203.0.113.10")
	if got := ExtractClientIP(r1b); got != "203.0.113.10" {
		t.Fatalf("loopback rightmost XFF got %q, want 203.0.113.10", got)
	}

	// 3. Non-loopback peer -> ignores both X-Real-IP and X-Forwarded-For spoofing!
	r2 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r2.RemoteAddr = "198.51.100.22:55555"
	r2.Header.Set("X-Real-IP", "1.2.3.4")
	r2.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := ExtractClientIP(r2); got != "198.51.100.22" {
		t.Fatalf("non-loopback spoofed headers got %q, want 198.51.100.22", got)
	}
}
