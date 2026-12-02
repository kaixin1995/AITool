package crypto

import (
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"
)

var reTextChar = regexp.MustCompile(`<text[^>]*>([^<]+)</text>`)

func TestCaptchaGenerateVerifyAndOneTimeUse(t *testing.T) {
	now := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	svc := NewCaptchaService()
	svc.Now = func() time.Time { return now }

	ch, err := svc.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if ch.ID == "" || !strings.HasPrefix(ch.ImageDataURL, "data:image/svg+xml;base64,") || ch.ExpiresInSeconds != 300 {
		t.Fatalf("unexpected captcha challenge: %+v", ch)
	}

	b64 := strings.TrimPrefix(ch.ImageDataURL, "data:image/svg+xml;base64,")
	svgBytes, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatal(err)
	}
	matches := reTextChar.FindAllStringSubmatch(string(svgBytes), -1)
	if len(matches) != captchaCodeLen {
		t.Fatalf("expected %d text chars in SVG, got %d: %s", captchaCodeLen, len(matches), string(svgBytes))
	}
	var code strings.Builder
	for _, m := range matches {
		code.WriteString(m[1])
	}

	// Wrong attempt must consume and invalidate challenge immediately (no replay).
	ch2, err := svc.Generate()
	if err != nil {
		t.Fatal(err)
	}
	if svc.Verify(ch2.ID, "ZZZZ") {
		t.Fatalf("expected wrong captcha to fail")
	}
	// Even re-using wrong challenge ID cannot succeed twice.
	b64_2 := strings.TrimPrefix(ch2.ImageDataURL, "data:image/svg+xml;base64,")
	svg2, _ := base64.StdEncoding.DecodeString(b64_2)
	var code2 strings.Builder
	for _, m := range reTextChar.FindAllStringSubmatch(string(svg2), -1) {
		code2.WriteString(m[1])
	}
	if svc.Verify(ch2.ID, code2.String()) {
		t.Fatalf("captcha should be one-time-use after first failed attempt")
	}

	// Valid case-insensitive verification works once, then replay is rejected.
	if !svc.Verify(ch.ID, strings.ToLower(code.String())) {
		t.Fatalf("expected valid case-insensitive captcha %q to verify", code.String())
	}
	if svc.Verify(ch.ID, code.String()) {
		t.Fatalf("replay of consumed captcha must be rejected")
	}

	// Expired captcha is rejected.
	ch3, err := svc.Generate()
	if err != nil {
		t.Fatal(err)
	}
	now = now.Add(captchaTTL + time.Second)
	b64_3 := strings.TrimPrefix(ch3.ImageDataURL, "data:image/svg+xml;base64,")
	svg3, _ := base64.StdEncoding.DecodeString(b64_3)
	var code3 strings.Builder
	for _, m := range reTextChar.FindAllStringSubmatch(string(svg3), -1) {
		code3.WriteString(m[1])
	}
	if svc.Verify(ch3.ID, code3.String()) {
		t.Fatalf("expired captcha must fail")
	}
}

func TestExtractClientIPLoopbackTrustAndSpoofDefense(t *testing.T) {
	// Loopback reverse proxy -> trusts X-Forwarded-For / X-Real-IP
	r1 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r1.RemoteAddr = "127.0.0.1:45678"
	r1.Header.Set("X-Forwarded-For", "203.0.113.10, 10.0.0.1")
	if got := ExtractClientIP(r1); got != "203.0.113.10" {
		t.Fatalf("loopback XFF got %q, want 203.0.113.10", got)
	}

	// Non-loopback peer -> ignores X-Forwarded-For spoofing!
	r2 := httptest.NewRequest(http.MethodPost, "/api/auth/login", nil)
	r2.RemoteAddr = "198.51.100.22:55555"
	r2.Header.Set("X-Forwarded-For", "1.2.3.4")
	if got := ExtractClientIP(r2); got != "198.51.100.22" {
		t.Fatalf("non-loopback spoofed XFF got %q, want 198.51.100.22", got)
	}
}
