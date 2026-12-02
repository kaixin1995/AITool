package vendors

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestWorkBuddyGlobalAndCNFingerprintsAligned(t *testing.T) {
	cn := NewWorkBuddyVendor(http.DefaultClient, false, time.Now)
	gl := NewWorkBuddyVendor(http.DefaultClient, true, time.Now)

	cnCfg := cn.ChatSiteConfig()
	glCfg := gl.ChatSiteConfig()

	// 1. User-Agent 必须严格对齐 magpie-plugins / 官方 5.9.3 CLI 2.165.0
	if got := cnCfg.ExtraHeaders["User-Agent"]; got != "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0" {
		t.Fatalf("CN User-Agent mismatch: %q", got)
	}
	if got := glCfg.ExtraHeaders["User-Agent"]; got != "WorkBuddy/5.9.3 workbuddy-ai/5.9.3 CLI/2.165.0" {
		t.Fatalf("Global User-Agent mismatch: %q", got)
	}

	// 2. X-IDE-Type / X-IDE-Name 在 CN 和国际版都必须为 "WorkBuddy"（绝不能为 "WorkBuddy AI"）
	for name, cfg := range map[string]*ChatSiteConfig{"CN": cnCfg, "Global": glCfg} {
		if cfg.ExtraHeaders["X-IDE-Type"] != "WorkBuddy" || cfg.ExtraHeaders["X-IDE-Name"] != "WorkBuddy" {
			t.Fatalf("%s X-IDE-Type/Name mismatch: type=%q name=%q", name, cfg.ExtraHeaders["X-IDE-Type"], cfg.ExtraHeaders["X-IDE-Name"])
		}
		if cfg.ExtraHeaders["Accept"] != "application/json" {
			t.Fatalf("%s missing Accept: application/json", name)
		}
		if cfg.ExtraHeaders["X-Stainless-Timeout"] != "1200" {
			t.Fatalf("%s missing X-Stainless-Timeout: 1200", name)
		}
		if _, hasOrigin := cfg.ExtraHeaders["Origin"]; hasOrigin {
			t.Fatalf("%s should not send browser Origin header on CLI chat requests", name)
		}
		if _, hasReferer := cfg.ExtraHeaders["Referer"]; hasReferer {
			t.Fatalf("%s should not send browser Referer header on CLI chat requests", name)
		}
	}

	// 3. 默认 X-Domain 与渠道改写标记区分 CN 与国际版
	if cnCfg.ExtraHeaders["X-Domain"] != "copilot.tencent.com" || cnCfg.ExtraHeaders["X-AITool-Rewrite-Channel"] != "workbuddy" {
		t.Fatalf("CN domain/channel mismatch: %+v", cnCfg.ExtraHeaders)
	}
	if glCfg.ExtraHeaders["X-Domain"] != "www.workbuddy.ai" || glCfg.ExtraHeaders["X-AITool-Rewrite-Channel"] != "workbuddy-ai" {
		t.Fatalf("Global domain/channel mismatch: %+v", glCfg.ExtraHeaders)
	}
}

func TestWorkBuddyStartSignInAndRefreshHeaders(t *testing.T) {
	var stateQuery string
	var stateNoAuth, stateUA string
	var refreshDomain, refreshIDE, refreshTenant, refreshEnterprise string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/plugin/auth/state":
			stateQuery = r.URL.RawQuery
			stateNoAuth = r.Header.Get("X-No-Authorization")
			stateUA = r.Header.Get("User-Agent")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"state":   "st-123",
					"authUrl": "https://www.workbuddy.ai/login?state=st-123",
				},
			})
		case "/v2/plugin/auth/token/refresh":
			refreshDomain = r.Header.Get("X-Domain")
			refreshIDE = r.Header.Get("X-IDE-Type")
			refreshEnterprise = r.Header.Get("X-Enterprise-Id")
			refreshTenant = r.Header.Get("X-Tenant-Id")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"accessToken":  "new-at",
					"refreshToken": "new-rt",
					"expiresIn":    7200,
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	gl := NewWorkBuddyVendor(srv.Client(), true, time.Now)
	gl.site.chatBase = srv.URL

	startRes, err := gl.StartSignIn(context.Background())
	if err != nil {
		t.Fatalf("StartSignIn failed: %v", err)
	}
	if stateQuery != "platform=workbuddy-ai" {
		t.Fatalf("expected platform=workbuddy-ai, got %q", stateQuery)
	}
	if stateNoAuth != "true" || stateUA != "WorkBuddy/5.9.3" {
		t.Fatalf("unexpected state headers: noAuth=%q ua=%q", stateNoAuth, stateUA)
	}
	u, err := url.Parse(startRes.AuthorizeURL)
	if err != nil {
		t.Fatalf("invalid authorize url: %v", err)
	}
	if u.Query().Get("version") != "5.9.3" || len(u.Query().Get("loginSessionId")) != 32 {
		t.Fatalf("expected version=5.9.3 & 32-hex loginSessionId in authUrl, got %s", startRes.AuthorizeURL)
	}

	extra := `{"uid":"u-9","enterpriseId":"ent-77"}`
	rt := "old-rt"
	next, err := gl.RefreshToken(context.Background(), TokenSet{AccessToken: "old-at", RefreshToken: &rt}, &extra)
	if err != nil {
		t.Fatalf("RefreshToken failed: %v", err)
	}
	if next.AccessToken != "new-at" {
		t.Fatalf("expected new-at, got %q", next.AccessToken)
	}
	if refreshDomain != "www.workbuddy.ai" || refreshIDE != "WorkBuddy" || refreshEnterprise != "ent-77" || refreshTenant != "ent-77" {
		t.Fatalf("refresh headers mismatch: domain=%q ide=%q ent=%q tenant=%q", refreshDomain, refreshIDE, refreshEnterprise, refreshTenant)
	}
	if !strings.Contains(gl.chatUserAgent(), "workbuddy-ai/5.9.3") {
		t.Fatalf("unexpected chatUserAgent: %s", gl.chatUserAgent())
	}
}
