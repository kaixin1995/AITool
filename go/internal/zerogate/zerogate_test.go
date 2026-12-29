package zerogate

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

type fakeZeroGate struct {
	mu           sync.Mutex
	key1         *rsa.PrivateKey
	key2         *rsa.PrivateKey
	activeKID    string
	exposeBoth   bool
	clientID     string
	clientSecret string
	approveNext  string // "approved" | "rejected" | "cancelled"
	server       *httptest.Server
}

func newFakeZeroGate(t *testing.T) *fakeZeroGate {
	t.Helper()
	k1, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key1: %v", err)
	}
	k2, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("generate rsa key2: %v", err)
	}
	fg := &fakeZeroGate{
		key1:         k1,
		key2:         k2,
		activeKID:    "kid-1",
		clientID:     "zg_client_aitool",
		clientSecret: "zg_secret_super_strong",
		approveNext:  "approved",
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer":                 fg.server.URL,
			"authorization_endpoint": fg.server.URL + "/oauth2/authorize",
			"token_endpoint":         fg.server.URL + "/oauth2/token",
			"introspection_endpoint": fg.server.URL + "/oauth2/introspect",
			"jwks_uri":               fg.server.URL + "/.well-known/jwks.json",
			"scopes_supported":       []string{"openid", "profile", "email", "groups"},
		})
	})
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, r *http.Request) {
		fg.mu.Lock()
		defer fg.mu.Unlock()
		keys := []map[string]any{rsaToJWK("kid-1", &fg.key1.PublicKey)}
		if fg.exposeBoth || fg.activeKID == "kid-2" {
			keys = append(keys, rsaToJWK("kid-2", &fg.key2.PublicKey))
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	})
	mux.HandleFunc("/oauth2/introspect", func(w http.ResponseWriter, r *http.Request) {
		cid, sec, ok := r.BasicAuth()
		if !ok || cid != fg.clientID || sec != fg.clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"active": false})
	})
	mux.HandleFunc("/oauth2/token", func(w http.ResponseWriter, r *http.Request) {
		cid, sec, ok := r.BasicAuth()
		if !ok || cid != fg.clientID || sec != fg.clientSecret {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
			return
		}
		_ = r.ParseForm()
		code := r.FormValue("code")
		if !strings.HasPrefix(code, "good-code:") {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		nonce := strings.TrimPrefix(code, "good-code:")
		idTok := fg.signJWT(t, map[string]any{
			"iss":                fg.server.URL,
			"sub":                "u-001",
			"aud":                fg.clientID,
			"exp":                time.Now().Add(5 * time.Minute).Unix(),
			"iat":                time.Now().Unix(),
			"nonce":              nonce,
			"preferred_username": "alice",
			"name":               "Alice Admin",
			"email":              "alice@example.com",
			"groups":             []string{"admin", "ops"},
			"amr":                []string{"pwd", "webauthn"},
		})
		_ = json.NewEncoder(w).Encode(map[string]any{
			"access_token": "zg_at_123",
			"token_type":   "Bearer",
			"expires_in":   3600,
			"id_token":     idTok,
		})
	})
	mux.HandleFunc("/api/v1/approvals", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ZeroGate-Client-Id") != fg.clientID || r.Header.Get("Authorization") != "Bearer "+fg.clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			_ = json.NewEncoder(w).Encode(map[string]string{"error": "unauthorized"})
			return
		}
		_ = json.NewEncoder(w).Encode(ApprovalCreateResponse{
			TicketID:         "tk-1001",
			Status:           "pending",
			ChannelsSent:     []string{"pwa", "feishu"},
			ApprovePageURL:   fg.server.URL + "/approve/tk-1001?t=abc",
			ChallengeCode:    "42",
			RequireBiometric: true,
			ExpiresIn:        180,
		})
	})
	mux.HandleFunc("/api/v1/approvals/tk-1001/wait", func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-ZeroGate-Client-Id") != fg.clientID || r.Header.Get("Authorization") != "Bearer "+fg.clientSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		fg.mu.Lock()
		st := fg.approveNext
		fg.mu.Unlock()
		resp := ApprovalStatusResponse{
			TicketID:         "tk-1001",
			Status:           st,
			ChallengeCode:    "42",
			RemainingSeconds: 120,
		}
		if st == "approved" {
			resp.DecidedBy = "alice"
			resp.DecidedVia = "Passkey"
			resp.ApprovalJWT = fg.signJWT(t, map[string]any{
				"iss":         fg.server.URL,
				"sub":         "alice",
				"aud":         fg.clientID,
				"typ":         "zerogate.approval",
				"ticket_id":   "tk-1001",
				"app_name":    "AI-Tool",
				"action":      "AI-Tool · 删除站点（含批量删除）",
				"decision":    "approved",
				"decided_via": "Passkey",
				"iat":         time.Now().Unix(),
				"exp":         time.Now().Add(5 * time.Minute).Unix(),
			})
		}
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/api/v1/approvals/tk-1001/cancel", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})

	fg.server = httptest.NewServer(mux)
	t.Cleanup(fg.server.Close)
	return fg
}

func rsaToJWK(kid string, pub *rsa.PublicKey) map[string]any {
	return map[string]any{
		"kty": "RSA",
		"use": "sig",
		"alg": "RS256",
		"kid": kid,
		"n":   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		"e":   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func (fg *fakeZeroGate) signJWT(t *testing.T, claims map[string]any) string {
	t.Helper()
	fg.mu.Lock()
	kid := fg.activeKID
	key := fg.key1
	if kid == "kid-2" {
		key = fg.key2
	}
	fg.mu.Unlock()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims(claims))
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(key)
	if err != nil {
		t.Fatalf("sign jwt: %v", err)
	}
	return signed
}

func openTestVault(t *testing.T) *crypto.Vault {
	t.Helper()
	v, err := crypto.OpenVault(filepath.Join(t.TempDir(), ".aitool-master.key"))
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	return v
}

func TestConfigEncryptedPersistenceAndReload(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, FileName)
	vault := openTestVault(t)

	mgr, err := NewManager(cfgPath, vault, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	if mgr.IsOIDCActive() || mgr.IsApprovalActive() || !mgr.EffectiveAllowLocalLogin() {
		t.Fatalf("unexpected default status")
	}

	sec := "super-secret-value-999"
	pub, err := mgr.Update(UpdateRequest{
		IssuerURL:          "https://auth.example.com/",
		ClientID:           "cid-1",
		ClientSecret:       &sec,
		OIDCEnabled:        true,
		AllowLocalLogin:    false,
		ApprovalEnabled:    true,
		ApprovalChannel:    "feishu",
		ApprovalTTLSeconds: 240,
		AllowedGroups:      []string{"admin, ops", "Admin"},
		ApprovalActions:    map[string]bool{"sites.delete": true, "oauth.export": false},
	})
	if err != nil {
		t.Fatalf("Update: %v", err)
	}
	if !pub.HasClientSecret || pub.IssuerURL != "https://auth.example.com" {
		t.Fatalf("unexpected pub settings: %+v", pub)
	}
	if mgr.EffectiveAllowLocalLogin() {
		t.Fatalf("expected local login disabled when OIDC active and allowLocalLogin=false")
	}

	// 确认磁盘不包含明文 secret
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config file: %v", err)
	}
	if strings.Contains(string(raw), sec) {
		t.Fatalf("zerogate.json must not store plaintext clientSecret")
	}
	if !strings.Contains(string(raw), secretPrefix) {
		t.Fatalf("zerogate.json must contain encrypted secret prefix")
	}

	// 重新加载后可正确解密
	mgr2, err := NewManager(cfgPath, vault, nil)
	if err != nil {
		t.Fatalf("reload manager: %v", err)
	}
	snap := mgr2.Snapshot()
	if snap.ClientSecret != sec || !snap.IsOIDCActive() || !snap.IsApprovalActive() {
		t.Fatalf("reloaded snapshot mismatch: oidc=%v approval=%v", snap.IsOIDCActive(), snap.IsApprovalActive())
	}
	if snap.ApprovalActions["oauth.export"] != false || snap.ApprovalActions["sites.delete"] != true {
		t.Fatalf("reloaded approval actions mismatch: %+v", snap.ApprovalActions)
	}
}

func TestOIDCExchangeJWKSKeyRotationAndConnectionTest(t *testing.T) {
	fg := newFakeZeroGate(t)
	vault := openTestVault(t)
	mgr, err := NewManager(filepath.Join(t.TempDir(), FileName), vault, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.SetHTTPClient(fg.server.Client())

	// 测试连接（正确凭证 vs 错误凭证）
	res, err := mgr.TestConnection(context.Background(), fg.server.URL, fg.clientID, fg.clientSecret)
	if err != nil || !res.Reachable || !res.CredentialsChecked || !res.CredentialsValid || res.JWKSKeyCount != 1 {
		t.Fatalf("expected valid test connection, got res=%+v err=%v", res, err)
	}
	badRes, err := mgr.TestConnection(context.Background(), fg.server.URL, fg.clientID, "wrong-secret")
	if err != nil || !badRes.Reachable || !badRes.CredentialsChecked || badRes.CredentialsValid {
		t.Fatalf("expected invalid credentials report, got res=%+v err=%v", badRes, err)
	}

	sec := fg.clientSecret
	if _, err := mgr.Update(UpdateRequest{
		IssuerURL:       fg.server.URL,
		ClientID:        fg.clientID,
		ClientSecret:    &sec,
		OIDCEnabled:     true,
		AllowLocalLogin: true,
		AllowedGroups:   []string{"ops"},
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	// 第一次验签使用 kid-1
	claims, err := mgr.ExchangeCodeAndVerify(context.Background(), "good-code:nonce-1", "https://panel/api/auth/oidc/callback", "verifier-1", "nonce-1")
	if err != nil || claims.PreferredUsername != "alice" {
		t.Fatalf("ExchangeCodeAndVerify kid-1 failed: claims=%+v err=%v", claims, err)
	}

	// nonce 不匹配必须拒绝
	if _, err := mgr.ExchangeCodeAndVerify(context.Background(), "good-code:nonce-1", "https://panel/api/auth/oidc/callback", "verifier-1", "wrong-nonce"); err == nil {
		t.Fatalf("expected nonce mismatch error")
	}

	// 模拟 ZeroGate 平滑轮换到 kid-2（同时清除最小刷新间隔限制以立即验证自动刷新）
	fg.mu.Lock()
	fg.exposeBoth = true
	fg.activeKID = "kid-2"
	fg.mu.Unlock()
	mgr.jwks.mu.Lock()
	mgr.jwks.lastRefresh = time.Now().Add(-10 * time.Second)
	mgr.jwks.mu.Unlock()

	claims2, err := mgr.ExchangeCodeAndVerify(context.Background(), "good-code:nonce-2", "https://panel/api/auth/oidc/callback", "verifier-2", "nonce-2")
	if err != nil || claims2.DisplayIdentity() != "alice" {
		t.Fatalf("ExchangeCodeAndVerify after JWKS rotation failed: claims=%+v err=%v", claims2, err)
	}
}

func TestApprovalGuardEndToEndAndReplayProtection(t *testing.T) {
	fg := newFakeZeroGate(t)
	vault := openTestVault(t)
	mgr, err := NewManager(filepath.Join(t.TempDir(), FileName), vault, nil)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	mgr.SetHTTPClient(fg.server.Client())

	sec := fg.clientSecret
	if _, err := mgr.Update(UpdateRequest{
		IssuerURL:       fg.server.URL,
		ClientID:        fg.clientID,
		ClientSecret:    &sec,
		ApprovalEnabled: true,
		ApprovalActions: map[string]bool{
			"sites.delete": true,
			"sites.export": false,
		},
	}); err != nil {
		t.Fatalf("Update: %v", err)
	}

	executed := 0
	protected := ApprovalGuard(mgr)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		executed++
		w.WriteHeader(http.StatusOK)
	}))

	withUser := func(r *http.Request, sub string) *http.Request {
		return r.WithContext(context.WithValue(r.Context(), pluginsdk.CtxKeyAuthSubject, sub))
	}

	// 1. 未开启审批的动作（sites.export=false）直接放行
	rec := httptest.NewRecorder()
	protected.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodGet, "/api/admin/sites/export", nil), "alice"))
	if rec.Code != http.StatusOK || executed != 1 {
		t.Fatalf("expected unchecked action passthrough, got code=%d executed=%d", rec.Code, executed)
	}

	// 2. 开启审批的动作（sites.delete）无票据 → 428 Precondition Required
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, withUser(httptest.NewRequest(http.MethodDelete, "/api/admin/sites/site-123", nil), "alice"))
	if rec.Code != http.StatusPreconditionRequired || executed != 1 {
		t.Fatalf("expected 428, got code=%d body=%s", rec.Code, rec.Body.String())
	}

	// 3. 发起审批 + 长轮询拿到 RS256 approvalJwt
	startReq := withUser(httptest.NewRequest(http.MethodPost, "/api/admin/system/zerogate/approvals", nil), "alice")
	created, err := mgr.StartApproval(context.Background(), startReq, StartApprovalInput{
		ActionKey: "sites.delete",
		Method:    http.MethodDelete,
		Path:      "/api/admin/sites/site-123",
	})
	if err != nil || created.TicketID != "tk-1001" || created.ChallengeCode != "42" {
		t.Fatalf("StartApproval failed: created=%+v err=%v", created, err)
	}
	waited, err := mgr.WaitApproval(context.Background(), startReq, created.TicketID, 5)
	if err != nil || waited.Status != "approved" || waited.ApprovalJWT == "" {
		t.Fatalf("WaitApproval failed: waited=%+v err=%v", waited, err)
	}

	// 4. 拿该票据去删别的站点（跨路径借用）→ 403 拒绝（且未消耗原票据或被拒绝）
	wrongPathReq := withUser(httptest.NewRequest(http.MethodDelete, "/api/admin/sites/other-site", nil), "alice")
	wrongPathReq.Header.Set(HeaderApprovalToken, waited.ApprovalJWT)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, wrongPathReq)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-target ticket reuse, got %d %s", rec.Code, rec.Body.String())
	}

	// 5. 携带合法票据执行目标删除 → 200 成功
	okReq := withUser(httptest.NewRequest(http.MethodDelete, "/api/admin/sites/site-123", nil), "alice")
	okReq.Header.Set(HeaderApprovalToken, waited.ApprovalJWT)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, okReq)
	if rec.Code != http.StatusOK || executed != 2 {
		t.Fatalf("expected 200 with valid approvalJwt, got %d %s", rec.Code, rec.Body.String())
	}

	// 6. 同一张票据重放 → 403 拒绝
	replayReq := withUser(httptest.NewRequest(http.MethodDelete, "/api/admin/sites/site-123", nil), "alice")
	replayReq.Header.Set(HeaderApprovalToken, waited.ApprovalJWT)
	rec = httptest.NewRecorder()
	protected.ServeHTTP(rec, replayReq)
	if rec.Code != http.StatusForbidden || executed != 2 {
		t.Fatalf("expected 403 on ticket replay, got %d %s", rec.Code, rec.Body.String())
	}
}

func TestMatchSensitiveRequestRoutes(t *testing.T) {
	cases := []struct {
		method string
		path   string
		want   string
	}{
		{http.MethodPost, "/api/admin/oauth/accounts/export-credentials", "oauth.export"},
		{http.MethodPost, "/api/admin/codex/accounts/export-credentials", "oauth.export"},
		{http.MethodGet, "/api/admin/kimi-accounts/export-credential", "oauth.export"},
		{http.MethodGet, "/api/admin/sites/export", "sites.export"},
		{http.MethodDelete, "/api/admin/sites/abc-1", "sites.delete"},
		{http.MethodPost, "/api/admin/sites/bulk-delete", "sites.delete"},
		{http.MethodDelete, "/api/admin/google-accounts/accounts/g1", "oauth.delete"},
		{http.MethodDelete, "/api/admin/device-oauth/accounts/d1", "oauth.delete"},
		{http.MethodPut, "/api/admin/system/tls", "system.tls_update"},
		{http.MethodPost, "/api/admin/system/clear-usage-logs", "system.clear_logs"},
		{http.MethodPost, "/api/admin/sql-migrations/001.sql/execute", "sql_migrations.execute"},
		{http.MethodGet, "/api/admin/access-keys/k1/plain", "access_keys.plain"},
		{http.MethodPost, "/api/admin/access-keys/delete/k1", "access_keys.delete"},
		{http.MethodPut, "/api/admin/system/zerogate", "zerogate.settings_update"},
		{http.MethodPost, "/api/admin/client-sync/clients", "client_sync.manage"},
		{http.MethodPut, "/api/admin/client-sync/clients/c1", "client_sync.manage"},
		{http.MethodPost, "/api/admin/client-sync/clients/c1/rotate", "client_sync.manage"},
	}
	for _, tc := range cases {
		act, _, ok := MatchSensitiveRequest(tc.method, tc.path)
		if !ok || act.Key != tc.want {
			t.Errorf("MatchSensitiveRequest(%s, %s) = (%q, %v), want %q", tc.method, tc.path, act.Key, ok, tc.want)
		}
	}
	// 非敏感路径不应误拦
	if act, _, ok := MatchSensitiveRequest(http.MethodGet, "/api/admin/sites"); ok {
		t.Errorf("unexpected match for GET /api/admin/sites: %+v", act)
	}
	if act, _, ok := MatchSensitiveRequest(http.MethodDelete, "/api/admin/sites/s1/keys/k1"); ok {
		t.Errorf("unexpected match for site key delete: %+v", act)
	}
	_ = sha256.Size
}
