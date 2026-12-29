package auth

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestOIDCLoginCallbackExchangeAndLocalDisable(t *testing.T) {
	rsaKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	const (
		clientID     = "zg_test_client"
		clientSecret = "zg_test_secret"
	)

	var seenChallenge, seenNonce string
	var ts *httptest.Server
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"keys": []map[string]any{{
				"kty": "RSA",
				"use": "sig",
				"alg": "RS256",
				"kid": "k1",
				"n":   base64.RawURLEncoding.EncodeToString(rsaKey.PublicKey.N.Bytes()),
				"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaKey.PublicKey.E)).Bytes()),
			}},
		})
	})
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		cid, sec, ok := r.BasicAuth()
		if !ok || cid != clientID || sec != clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		_ = r.ParseForm()
		verifier := r.FormValue("code_verifier")
		sum := sha256.Sum256([]byte(verifier))
		if base64.RawURLEncoding.EncodeToString(sum[:]) != seenChallenge {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "pkce_mismatch"})
			return
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
			"iss":                ts.URL,
			"sub":                "u-42",
			"aud":                clientID,
			"exp":                time.Now().Add(5 * time.Minute).Unix(),
			"iat":                time.Now().Unix(),
			"nonce":              seenNonce,
			"preferred_username": "alice",
			"groups":             []string{"admin"},
		})
		tok.Header["kid"] = "k1"
		signed, _ := tok.SignedString(rsaKey)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "at-1",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     signed,
		})
	})
	ts = httptest.NewServer(mux)
	defer ts.Close()

	dir := t.TempDir()
	vault, err := crypto.OpenVault(filepath.Join(dir, ".key"))
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	zgMgr, err := zerogate.NewManager(filepath.Join(dir, zerogate.FileName), vault, nil)
	if err != nil {
		t.Fatalf("new zerogate manager: %v", err)
	}
	zgMgr.SetHTTPClient(ts.Client())
	sec := clientSecret
	if _, err := zgMgr.Update(zerogate.UpdateRequest{
		IssuerURL:       ts.URL,
		ClientID:        clientID,
		ClientSecret:    &sec,
		OIDCEnabled:     true,
		AllowLocalLogin: false,
	}); err != nil {
		t.Fatalf("update zerogate: %v", err)
	}

	backend, err := sqlite.Open(filepath.Join(dir, "test.db"), nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	defer func() { _ = backend.Close() }()
	if err := backend.InitializeDatabase(t.Context()); err != nil {
		t.Fatalf("init db: %v", err)
	}

	localAuth := crypto.NewLocalAuthSettings(filepath.Join(dir, ".aitool-auth.json"))
	_, _ = localAuth.TrySetInitialPassword("Secret123!")
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{
		Issuer:             "AITool",
		Audience:           "AITool",
		SigningKey:         "0123456789abcdef0123456789abcdef",
		AccessTokenMinutes: 30,
		RefreshTokenDays:   7,
	}, backend.Writer())
	if err != nil {
		t.Fatalf("jwt service: %v", err)
	}

	p := &Plugin{
		Auth:     localAuth,
		JWT:      jwtSvc,
		ZeroGate: zgMgr,
	}
	r := chi.NewRouter()
	r.Route("/api/auth", p.mountRoutes)

	// 1. status 暴露 oidcEnabled=true, allowLocalLogin=false
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"oidcEnabled":true`) || !strings.Contains(rec.Body.String(), `"allowLocalLogin":false`) {
		t.Fatalf("unexpected status body: %d %s", rec.Code, rec.Body.String())
	}

	// 2. 本地登录已被禁用 → 403 local_login_disabled
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/auth/login", strings.NewReader(`{"password":"Secret123!"}`)))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "local_login_disabled") {
		t.Fatalf("expected local_login_disabled, got %d %s", rec.Code, rec.Body.String())
	}

	// 3. 发起 /api/auth/oidc/login → 302 跳转授权页并种下 HttpOnly state cookie
	loginReq := httptest.NewRequest(http.MethodGet, "https://panel.example.com/api/auth/oidc/login?returnUrl=%2Fsites", nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, loginReq)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 redirect, got %d", rec.Code)
	}
	loc, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatalf("parse authorize location: %v", err)
	}
	q := loc.Query()
	seenChallenge = q.Get("code_challenge")
	seenNonce = q.Get("nonce")
	state := q.Get("state")
	if q.Get("code_challenge_method") != "S256" || state == "" || seenChallenge == "" || seenNonce == "" {
		t.Fatalf("missing PKCE/state/nonce params: %v", q)
	}
	cookies := rec.Result().Cookies()
	if len(cookies) == 0 {
		t.Fatalf("expected oidc state cookie")
	}

	// 4. 回调缺少 Cookie → 拒绝并跳回 /login?oidcError=...
	badCb := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?code=c1&state="+url.QueryEscape(state), nil)
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, badCb)
	if rec.Code != http.StatusFound || !strings.Contains(rec.Header().Get("Location"), "oidcError=") {
		t.Fatalf("expected cookie mismatch error redirect, got %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// 5. 携带正确 state Cookie 回调 → 跳回 /login?oidcCode=...&returnUrl=%2Fsites
	goodCb := httptest.NewRequest(http.MethodGet, "/api/auth/oidc/callback?code=c1&state="+url.QueryEscape(state), nil)
	for _, ck := range cookies {
		goodCb.AddCookie(ck)
	}
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, goodCb)
	if rec.Code != http.StatusFound {
		t.Fatalf("expected 302 after callback, got %d", rec.Code)
	}
	cbLoc, _ := url.Parse(rec.Header().Get("Location"))
	oidcCode := cbLoc.Query().Get("oidcCode")
	if oidcCode == "" || cbLoc.Query().Get("returnUrl") != "/sites" {
		t.Fatalf("unexpected callback redirect: %s", rec.Header().Get("Location"))
	}

	// 6. 一次性交换码换取 AI-Tool JWT（成功一次，第二次重放失败）
	exReq := httptest.NewRequest(http.MethodPost, "/api/auth/oidc/exchange", strings.NewReader(`{"code":"`+oidcCode+`"}`))
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, exReq)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"accessToken"`) {
		t.Fatalf("expected JWT exchange success, got %d %s", rec.Code, rec.Body.String())
	}

	replayReq := httptest.NewRequest(http.MethodPost, "/api/auth/oidc/exchange", strings.NewReader(`{"code":"`+oidcCode+`"}`))
	rec = httptest.NewRecorder()
	r.ServeHTTP(rec, replayReq)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 on exchange code replay, got %d %s", rec.Code, rec.Body.String())
	}
}
