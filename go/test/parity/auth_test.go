package parity

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/plugins/auth"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// authHarness 真实认证栈：临时 SQLite + JWT + localauth + auth 插件 + 真实 JWT 守卫。
type authHarness struct {
	Kernel    *kernel.Kernel
	Server    *httptest.Server
	LocalAuth *crypto.LocalAuthSettings
	JWT       *crypto.JWTService
}

func newAuthHarness(t *testing.T) *authHarness {
	t.Helper()
	dir := t.TempDir()
	backend, err := sqlite.Open(filepath.Join(dir, "auth.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	localAuth := crypto.NewLocalAuthSettings(filepath.Join(dir, ".aitool-auth.json"))
	signingKey, err := localAuth.ResolveSigningKey("")
	if err != nil {
		t.Fatal(err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{
		Issuer: "AITool", Audience: "AITool", SigningKey: signingKey,
		AccessTokenMinutes: 15, RefreshTokenDays: 7,
	}, backend.Writer())
	if err != nil {
		t.Fatal(err)
	}
	ap := &auth.Plugin{Auth: localAuth, JWT: jwtSvc, Limiter: crypto.NewLoginRateLimitService(), Reader: backend.Reader()}
	k := kernel.New(kernel.Options{Logger: logging.Discard(), Guard: auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())})
	t.Cleanup(func() { k.Shutdown(context.Background()); _ = backend.Close() })
	if err := k.Register(ap); err != nil {
		t.Fatal(err)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		t.Fatal(err)
	}
	if err := k.ActivateAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewServer((&web.Server{Kernel: k, WWWRoot: t.TempDir()}).Handler())
	t.Cleanup(ts.Close)
	return &authHarness{Kernel: k, Server: ts, LocalAuth: localAuth, JWT: jwtSvc}
}

// G1.5 DoD：setup → login → refresh → logout 全链路 + 守卫与 status 语义。
func TestAuthLifecycle(t *testing.T) {
	h := newAuthHarness(t)
	c := h.Server.Client()

	// 1) 未设密码时 status：hasPassword=false / isAuthenticated=false
	code, body := DoJSON(t, c, "GET", h.Server.URL+"/api/auth/status", nil, nil)
	if code != 200 || !strings.Contains(string(body), `"hasPassword":false`) {
		t.Fatalf("初始 status 异常: %d %s", code, body)
	}

	// 2) setup：bootstrap 错误 → 403 local_setup_required
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/setup",
		[]byte(`{"password":"secret-6","confirmPassword":"secret-6","bootstrapToken":"wrong"}`), nil)
	if code != http.StatusForbidden || !strings.Contains(string(body), "local_setup_required") {
		t.Fatalf("错误 bootstrap 应 403: %d %s", code, body)
	}
	// 密码不一致 → 400
	bootstrap := mustReadBootstrap(t, h.LocalAuth)
	code, _ = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/setup",
		[]byte(`{"password":"secret-6","confirmPassword":"other-6!","bootstrapToken":"`+bootstrap+`"}`), nil)
	if code != http.StatusBadRequest {
		t.Fatalf("密码不一致应 400: %d", code)
	}
	// 正确 setup → tokens
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/setup",
		[]byte(`{"password":"secret-6","confirmPassword":"secret-6","bootstrapToken":"`+bootstrap+`"}`), nil)
	if code != 200 || !strings.Contains(string(body), `"accessToken"`) {
		t.Fatalf("setup 应 200+tokens: %d %s", code, body)
	}
	var setupTok struct {
		Data struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"data"`
	}
	unmarshalMust(t, body, &setupTok)
	// 再次 setup → 400 already_setup
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/setup",
		[]byte(`{"password":"another-7","confirmPassword":"another-7","bootstrapToken":"`+bootstrap+`"}`), nil)
	if code != http.StatusBadRequest || !strings.Contains(string(body), "already_setup") {
		t.Fatalf("二次 setup 应 400: %d %s", code, body)
	}

	// 3) status：hasPassword=true；携带 setup 返回的 Bearer → authenticated
	code, body = DoJSON(t, c, "GET", h.Server.URL+"/api/auth/status", nil,
		map[string]string{"Authorization": "Bearer " + setupTok.Data.AccessToken})
	if code != 200 || !strings.Contains(string(body), `"hasPassword":true`) || !strings.Contains(string(body), `"isAuthenticated":true`) {
		t.Fatalf("认证后 status 异常: %d %s", code, body)
	}

	// 4) login：错误密码 → 200 invalid_credentials（对齐 .NET Ok(Fail)）
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/login", []byte(`{"password":"nope"}`), nil)
	if code != 200 || !strings.Contains(string(body), "invalid_credentials") {
		t.Fatalf("错误密码应 200+invalid: %d %s", code, body)
	}
	// 正确登录
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/login", []byte(`{"password":"secret-6"}`), nil)
	if code != 200 || !strings.Contains(string(body), `"accessToken"`) {
		t.Fatalf("登录失败: %d %s", code, body)
	}
	unmarshalMust(t, body, &setupTok)

	// 5) 真实守卫：无 token /api/admin/plugins → 401；带 token → 200
	code, _ = DoJSON(t, c, "GET", h.Server.URL+"/api/admin/plugins", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("无 token 控制面应 401, got %d", code)
	}
	code, body = DoJSON(t, c, "GET", h.Server.URL+"/api/admin/plugins", nil,
		map[string]string{"Authorization": "Bearer " + setupTok.Data.AccessToken})
	if code != 200 || !strings.Contains(string(body), `"success":true`) {
		t.Fatalf("带 token 控制面应 200: %d %s", code, body)
	}
	// 篡改 token → 401
	code, _ = DoJSON(t, c, "GET", h.Server.URL+"/api/admin/plugins", nil,
		map[string]string{"Authorization": "Bearer " + setupTok.Data.AccessToken + "x"})
	if code != http.StatusUnauthorized {
		t.Fatalf("篡改 token 应 401, got %d", code)
	}

	// 6) refresh 轮换 + 旧 token 复用拒绝
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/refresh",
		[]byte(`{"refreshToken":"`+setupTok.Data.RefreshToken+`"}`), nil)
	if code != 200 || !strings.Contains(string(body), `"accessToken"`) {
		t.Fatalf("refresh 失败: %d %s", code, body)
	}
	var refreshed struct {
		Data struct {
			RefreshToken string `json:"refreshToken"`
		} `json:"data"`
	}
	unmarshalMust(t, body, &refreshed)
	if refreshed.Data.RefreshToken == setupTok.Data.RefreshToken {
		t.Fatal("轮换应产生新 refresh")
	}
	code, body = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/refresh",
		[]byte(`{"refreshToken":"`+setupTok.Data.RefreshToken+`"}`), nil)
	if code != 200 || !strings.Contains(string(body), "invalid_refresh_token") {
		t.Fatalf("旧 refresh 复用应拒绝: %d %s", code, body)
	}

	// 7) logout 吊销
	code, _ = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/logout",
		[]byte(`{"refreshToken":"`+refreshed.Data.RefreshToken+`"}`), nil)
	if code != 200 {
		t.Fatalf("logout: %d", code)
	}
	code, _ = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/refresh",
		[]byte(`{"refreshToken":"`+refreshed.Data.RefreshToken+`"}`), nil)
	if code != 200 || !strings.Contains(string(body), "invalid_refresh_token") {
		t.Fatal("吊销后 refresh 应拒绝")
	}
}

// 旧 MD5 密码登录透明升级（G1.5 迁移语义）。
func TestAuthMD5TransparentUpgrade(t *testing.T) {
	h := newAuthHarness(t)
	c := h.Server.Client()
	// 直接注入旧 MD5 哈希
	if err := h.LocalAuth.SavePasswordHash("a69d4ab8c9a2c32d3732eba8c96a8d30"); err != nil { // "old-pass" 的 MD5
		t.Fatal(err)
	}
	code, body := DoJSON(t, c, "POST", h.Server.URL+"/api/auth/login", []byte(`{"password":"old-pass"}`), nil)
	if code != 200 || !strings.Contains(string(body), `"accessToken"`) {
		t.Fatalf("MD5 旧密码登录失败: %d %s", code, body)
	}
	// 升级后哈希为 pbkdf2 格式
	hash, err := h.LocalAuth.GetPasswordHash()
	if err != nil || !strings.HasPrefix(hash, "pbkdf2$") {
		t.Fatalf("未升级为 PBKDF2: %v %s", err, hash)
	}
}

// 登录防爆破：5 次失败锁定 → rate_limited（200 信封）。
func TestAuthRateLimitLockout(t *testing.T) {
	h := newAuthHarness(t)
	c := h.Server.Client()
	if err := h.LocalAuth.SavePasswordHash(crypto.HashPassword("real-pass-1")); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		code, body := DoJSON(t, c, "POST", h.Server.URL+"/api/auth/login", []byte(`{"password":"bad"}`), nil)
		if code != 200 || !strings.Contains(string(body), "invalid_credentials") {
			t.Fatalf("第 %d 次应 invalid_credentials: %d %s", i+1, code, body)
		}
	}
	// 第 6 次请求：锁定生效（RecordFailure 在第 5 次响应后落锁）
	lastCode, lastBody := DoJSON(t, c, "POST", h.Server.URL+"/api/auth/login", []byte(`{"password":"bad"}`), nil)
	if lastCode != 200 || !strings.Contains(string(lastBody), "rate_limited") {
		t.Fatalf("第 6 次应 rate_limited: %d %s", lastCode, lastBody)
	}
	// 锁定后正确密码也被拒
	lastCode, lastBody = DoJSON(t, c, "POST", h.Server.URL+"/api/auth/login", []byte(`{"password":"real-pass-1"}`), nil)
	if lastCode != 200 || !strings.Contains(string(lastBody), "rate_limited") {
		t.Fatalf("锁定期间正确密码应被拒: %d %s", lastCode, lastBody)
	}
}

func mustReadBootstrap(t *testing.T, l *crypto.LocalAuthSettings) string {
	t.Helper()
	tok, err := l.GetBootstrapToken()
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func unmarshalMust(t *testing.T, data []byte, dest any) {
	t.Helper()
	if err := jsonUnmarshal(data, dest); err != nil {
		t.Fatalf("解析 %s: %v", data, err)
	}
}

func jsonUnmarshal(data []byte, dest any) error { return json.Unmarshal(data, dest) }
