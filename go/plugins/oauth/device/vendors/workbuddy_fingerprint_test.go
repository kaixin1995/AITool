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

	// 1. chatUserAgent 必须严格对齐 magpie-plugins / 官方 5.9.3 CLI 2.165.0（站点头不再硬编码 UA/X-IDE-Version，交由模板动态提供）
	if got := cn.chatUserAgent(); got != "WorkBuddy/5.9.3 WorkBuddy/5.9.3 CLI/2.165.0" {
		t.Fatalf("CN User-Agent mismatch: %q", got)
	}
	if got := gl.chatUserAgent(); got != "WorkBuddy/5.9.3 workbuddy-ai/5.9.3 CLI/2.165.0" {
		t.Fatalf("Global User-Agent mismatch: %q", got)
	}
	if _, hasUA := cnCfg.ExtraHeaders["User-Agent"]; hasUA {
		t.Fatalf("CN site ExtraHeaders should delegate User-Agent to WorkBuddy header profile")
	}
	if _, hasUA := glCfg.ExtraHeaders["User-Agent"]; hasUA {
		t.Fatalf("Global site ExtraHeaders should delegate User-Agent to WorkBuddyGlobal header profile")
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

func TestWorkBuddyFetchModelsV3ConfigPriorityCustomAndDisambiguation(t *testing.T) {
	var seenIntent, seenPurpose, seenIDE string
	var consoleCalled bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			seenIntent = r.Header.Get("X-Agent-Intent")
			seenPurpose = r.Header.Get("X-Agent-Purpose")
			seenIDE = r.Header.Get("X-IDE-Type")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"agents": []any{
						map[string]any{
							"name":   "cli",
							"models": []any{"deepseek-v4.1-flash-sg", "deepseek-v4.1-flash", "glm-5.3"},
						},
					},
					"models": []any{
						map[string]any{"id": "deepseek-v4.1", "name": "Legacy Non-CLI"},
						map[string]any{"id": "deepseek-v4.1-flash-sg", "name": "Deepseek-V4.1-Flash"},
						map[string]any{"id": "deepseek-v4.1-flash", "name": "Deepseek-V4.1-Flash"},
						map[string]any{"id": "glm-5.3", "name": "GLM-5.3"},
						map[string]any{"id": "custom:corp|corp", "name": "Corp Model"},
					},
				},
			})
		case "/console/enterprises/personal/models":
			consoleCalled = true
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cn := NewWorkBuddyVendor(srv.Client(), false, time.Now)
	cn.site.chatBase = srv.URL

	models, err := cn.FetchModels(context.Background(), TokenSet{AccessToken: "at-1"}, nil)
	if err != nil {
		t.Fatalf("FetchModels failed: %v", err)
	}
	if seenIntent != "craft" || seenPurpose != "conversation" || seenIDE != "WorkBuddy" {
		t.Fatalf("unexpected accountAPIHeaders: intent=%q purpose=%q ide=%q", seenIntent, seenPurpose, seenIDE)
	}
	if consoleCalled {
		t.Fatalf("expected /v3/config success to avoid fallback to /console/enterprises/personal/models")
	}
	if len(models) != 4 {
		t.Fatalf("expected 4 models (3 cli + 1 custom, excluding legacy deepseek-v4.1), got %+v", models)
	}
	if models[0].Slug != "deepseek-v4.1-flash-sg" || models[0].DisplayName != "Deepseek-V4.1-Flash (SG)" {
		t.Fatalf("expected -sg variant disambiguated to (SG), got %+v", models[0])
	}
	if models[1].Slug != "deepseek-v4.1-flash" || models[1].DisplayName != "Deepseek-V4.1-Flash" {
		t.Fatalf("expected plain base model to keep bare name, got %+v", models[1])
	}
	if models[3].Slug != "custom:corp|corp" || models[3].DisplayName != "Corp Model" {
		t.Fatalf("expected enterprise custom: model appended, got %+v", models[3])
	}
}

func TestWorkBuddyFetchModelsFallbackConfigInfoList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v3/config":
			w.WriteHeader(http.StatusNotFound)
		case "/console/enterprises/personal/models":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 0,
				"data": map[string]any{
					"config_info_list": []any{
						map[string]any{
							"config_name":    "deepseek-v4.1-flash",
							"usage":          "chat_completion",
							"display_config": map[string]any{"display_name": "DeepSeek V4.1 Flash"},
						},
						map[string]any{
							"config_name": "nes-fast-complete",
							"usage":       "completion",
						},
					},
				},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cn := NewWorkBuddyVendor(srv.Client(), false, time.Now)
	cn.site.chatBase = srv.URL

	models, err := cn.FetchModels(context.Background(), TokenSet{AccessToken: "at-2"}, nil)
	if err != nil {
		t.Fatalf("FetchModels fallback failed: %v", err)
	}
	if len(models) != 1 || models[0].Slug != "deepseek-v4.1-flash" || models[0].DisplayName != "DeepSeek V4.1 Flash" {
		t.Fatalf("unexpected fallback models: %+v", models)
	}
}
