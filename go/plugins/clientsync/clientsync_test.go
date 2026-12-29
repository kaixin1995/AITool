package clientsync

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type testFixture struct {
	t      *testing.T
	db     *sqlite.Backend
	plugin *Plugin
	admin  chi.Router
	sync   chi.Router
	now    time.Time
	sites  map[string]time.Time
	invCnt int
}

func newTestFixture(t *testing.T) *testFixture {
	t.Helper()
	dir := t.TempDir()
	vault, err := crypto.OpenVault(filepath.Join(dir, ".aitool-master.key"))
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	storage.SetSecretCodec(vault)
	t.Cleanup(func() { storage.SetSecretCodec(nil) })

	db, err := sqlite.OpenWithVault(filepath.Join(dir, "test.db"), vault, nil)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("init db: %v", err)
	}

	f := &testFixture{
		t:     t,
		db:    db,
		now:   time.Date(2026, 12, 29, 12, 0, 0, 0, time.UTC),
		sites: map[string]time.Time{},
	}
	f.plugin = NewPlugin(Deps{
		Writer: db.Writer(),
		Reader: db.Reader(),
		SiteUsageHook: func(siteID string, at time.Time) {
			f.sites[strings.ToLower(siteID)] = at
		},
		AnalyticsInvalidator: func() { f.invCnt++ },
		Now:                  func() time.Time { return f.now },
	})
	f.admin = chi.NewRouter()
	f.plugin.mountAdminRoutes(f.admin)
	f.sync = chi.NewRouter()
	f.plugin.mountSyncRoutes(f.sync)
	return f
}

func (f *testFixture) seedCodexAccount(id, siteID, email, workspaceID, access, refresh, idToken string) {
	f.t.Helper()
	now := domain.FormatDbTime(f.now)
	exp := domain.FormatDbTime(f.now.Add(7 * 24 * time.Hour))
	_, err := f.db.Writer().Exec(`INSERT INTO Sites
		(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ManagedSource, ClientEmulation)
		VALUES (?, ?, 'https://chatgpt.com/backend-api/codex', 'standard-root', ?, 'Responses', 0, 0, 1, 1, ?, 'Codex', 'CodexCli')`,
		siteID, email+" (plus)", storage.SealText(access), now)
	if err != nil {
		f.t.Fatalf("seed site: %v", err)
	}
	_, err = f.db.Writer().Exec(`INSERT INTO CodexAccounts
		(Id, DisplayName, IsDisplayNameCustom, Email, AccountId, PlanType, AccessToken, RefreshToken, IdToken, TokenExpiresAt, LastRefreshAt,
		 LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt)
		VALUES (?, ?, 0, ?, ?, 'plus', ?, ?, ?, ?, ?, ?, 1, 0, 0, 0, 0, ?)`,
		id, email+" (plus)", email, workspaceID, storage.SealText(access), storage.SealText(refresh), storage.SealText(idToken), exp, now, siteID, now)
	if err != nil {
		f.t.Fatalf("seed codex account: %v", err)
	}
}

func (f *testFixture) signedReq(method, path string, body []byte, token, clientID, remoteIP, nonce string, ts time.Time) *http.Request {
	f.t.Helper()
	req := httptest.NewRequest(method, path, bytes.NewReader(body))
	req.RemoteAddr = remoteIP + ":54321"
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
		tsStr := strconv.FormatInt(ts.Unix(), 10)
		sig, err := ComputeRequestSignature(DeriveSigningKeyBase64(token), method, path, tsStr, nonce, body)
		if err != nil {
			f.t.Fatalf("compute sig: %v", err)
		}
		if clientID != "" {
			req.Header.Set(HeaderClientID, clientID)
		}
		req.Header.Set(HeaderTimestamp, tsStr)
		req.Header.Set(HeaderNonce, nonce)
		req.Header.Set(HeaderSignature, sig)
	}
	return req
}

func TestSecurityGuards_HMAC_Replay_Scope_IP_RateLimit(t *testing.T) {
	f := newTestFixture(t)
	rec, plainToken, err := f.plugin.store.CreateClient(
		context.Background(),
		"Desktop-Win11",
		[]string{ScopeCodexRead, ScopeCodexUsage},
		[]string{"10.0.0.0/8", "203.0.113.5"},
		nil,
	)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// 1. Valid signed ping from allowed IP -> 200
	w := httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, plainToken, rec.ID, "203.0.113.5", "nonce-000000000001", f.now))
	if w.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}

	// 2. Replay same nonce -> 401
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, plainToken, rec.ID, "203.0.113.5", "nonce-000000000001", f.now))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "replay_detected") {
		t.Fatalf("expected 401 replay_detected, got %d: %s", w.Code, w.Body.String())
	}

	// 3. Disallowed IP -> 403
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, plainToken, rec.ID, "198.51.100.9", "nonce-000000000002", f.now))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "ip_forbidden") {
		t.Fatalf("expected 403 ip_forbidden, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Timestamp out of window (>5min) -> 401
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, plainToken, rec.ID, "203.0.113.5", "nonce-000000000003", f.now.Add(-10*time.Minute)))
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "timestamp_expired") {
		t.Fatalf("expected 401 timestamp_expired, got %d: %s", w.Code, w.Body.String())
	}

	// 5. Tampered body after signing -> 401 invalid_signature
	req := f.signedReq(http.MethodPost, "/codex/usage-logs", []byte(`{"entries":[]}`), plainToken, rec.ID, "203.0.113.5", "nonce-000000000004", f.now)
	req.Body = httptest.NewRequest(http.MethodPost, "/codex/usage-logs", bytes.NewReader([]byte(`{"entries":[{"eventKey":"tampered"}]}`))).Body
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || !strings.Contains(w.Body.String(), "invalid_signature") {
		t.Fatalf("expected 401 invalid_signature on body tamper, got %d: %s", w.Code, w.Body.String())
	}

	// 6. Missing scope (codex:lease not granted) -> 403 insufficient_scope
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/11111111-1111-1111-1111-111111111111/lease", []byte(`{}`), plainToken, rec.ID, "203.0.113.5", "nonce-000000000005", f.now))
	if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "insufficient_scope") {
		t.Fatalf("expected 403 insufficient_scope, got %d: %s", w.Code, w.Body.String())
	}

	// 7. Rotate token -> old token immediately rejected, new token works
	_, newToken, err := f.plugin.store.RotateClientToken(context.Background(), rec.ID)
	if err != nil {
		t.Fatalf("rotate: %v", err)
	}
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, plainToken, rec.ID, "10.1.2.3", "nonce-000000000006", f.now))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("expected old token 401, got %d", w.Code)
	}
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, newToken, rec.ID, "10.1.2.3", "nonce-000000000007", f.now))
	if w.Code != http.StatusOK {
		t.Fatalf("expected new token 200, got %d: %s", w.Code, w.Body.String())
	}

	// 8. Brute-force lock after 5 bad attempts from an attacker IP
	for i := 0; i < 5; i++ {
		w = httptest.NewRecorder()
		f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, "atsync_deadbeef0000.wrongsecret", "", "192.0.2.88", "nonce-brute-"+strconv.Itoa(i), f.now))
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i, w.Code)
		}
	}
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/ping", nil, newToken, rec.ID, "192.0.2.88", "nonce-brute-locked", f.now))
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 rate_limited, got %d: %s", w.Code, w.Body.String())
	}
}

func TestCodexLease_ReportRotation_And_IdempotentUsageIngest(t *testing.T) {
	f := newTestFixture(t)
	acctID := "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	siteID := "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	f.seedCodexAccount(acctID, siteID, "alice@example.com", "ws-001", "at-v1", "rt-v1", "")

	rec, token, err := f.plugin.store.CreateClient(context.Background(), "MyPC", DefaultScopes, nil, nil)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// 1. List Codex accounts
	w := httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodGet, "/codex/accounts", nil, token, rec.ID, "127.0.0.1", "nonce-list-0000001", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "alice@example.com") {
		t.Fatalf("list codex accounts failed: %d %s", w.Code, w.Body.String())
	}

	// 2. Lease credential
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acctID+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-lease-000001", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accessToken":"at-v1"`) || !strings.Contains(w.Body.String(), `"refreshToken":"rt-v1"`) {
		t.Fatalf("lease failed: %d %s", w.Code, w.Body.String())
	}

	// 3. Report rotated credential from local Codex client -> updates DB + hidden site
	reportBody, _ := json.Marshal(map[string]any{
		"previousRefreshToken": "rt-v1",
		"accessToken":          "at-v2",
		"refreshToken":         "rt-v2",
	})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acctID+"/report-credential", reportBody, token, rec.ID, "127.0.0.1", "nonce-report-00001", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"updated":true`) {
		t.Fatalf("report rotation failed: %d %s", w.Code, w.Body.String())
	}
	// Stale previousRefreshToken (rt-v1) now conflicts with 409
	staleBody, _ := json.Marshal(map[string]any{
		"previousRefreshToken": "rt-v1",
		"accessToken":          "at-v3",
		"refreshToken":         "rt-v3",
	})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acctID+"/report-credential", staleBody, token, rec.ID, "127.0.0.1", "nonce-report-00002", f.now))
	if w.Code != http.StatusConflict {
		t.Fatalf("expected 409 on stale rotation, got %d: %s", w.Code, w.Body.String())
	}

	// 4. Ingest local usage logs twice -> idempotent deduplication, Source="codex", TargetSiteId=siteID
	ingestPayload, _ := json.Marshal(map[string]any{
		"entries": []map[string]any{
			{
				"eventKey":            "resp_01",
				"accountId":           acctID,
				"sessionId":           "sess_01",
				"model":               "gpt-5.4",
				"status":              "success",
				"inputTokens":         8297,
				"cachedTokens":        19328,
				"outputTokens":        160,
				"totalTokens":         27785,
				"isStreaming":         true,
				"firstTokenLatencyMs": 1200,
				"totalDurationMs":     5400,
				"reasoningEffort":     "high",
				"requestedAt":         "2026-12-29T11:30:00Z",
			},
		},
	})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/usage-logs", ingestPayload, token, rec.ID, "127.0.0.1", "nonce-usage-000001", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"inserted":1`) {
		t.Fatalf("first ingest failed: %d %s", w.Code, w.Body.String())
	}
	if _, seen := f.sites[siteID]; !seen {
		t.Fatalf("expected SiteUsageHook to be called for site %s", siteID)
	}
	if f.invCnt != 1 {
		t.Fatalf("expected AnalyticsInvalidator called once, got %d", f.invCnt)
	}

	// Second ingest with same eventKey -> duplicates=1, inserted=0
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/usage-logs", ingestPayload, token, rec.ID, "127.0.0.1", "nonce-usage-000002", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"inserted":0`) || !strings.Contains(w.Body.String(), `"duplicates":1`) {
		t.Fatalf("second ingest expected dedupe, got: %d %s", w.Code, w.Body.String())
	}

	// Verify DB row values
	var source, mode, targetSite string
	var inTok, cachedTok, outTok, totalTok int
	err = f.db.Reader().QueryRow(`SELECT Source, ForwardingMode, TargetSiteId, InputTokens, CachedTokens, OutputTokens, TotalTokens FROM ProxyUsageLogs`).
		Scan(&source, &mode, &targetSite, &inTok, &cachedTok, &outTok, &totalTok)
	if err != nil {
		t.Fatalf("query usage log: %v", err)
	}
	if source != "codex" || mode != "local-direct" || targetSite != siteID || inTok != 8297 || cachedTok != 19328 || outTok != 160 || totalTok != 27785 {
		t.Fatalf("unexpected stored row: source=%s mode=%s site=%s tokens=%d/%d/%d/%d", source, mode, targetSite, inTok, cachedTok, outTok, totalTok)
	}

	// Verify audit trail recorded lease, report, and ingest
	audits, err := f.plugin.store.ListAudits(context.Background(), 20)
	if err != nil || len(audits) < 4 {
		t.Fatalf("expected >=4 audits, got %d (err=%v)", len(audits), err)
	}
}

func TestGoldenSignatureVector_CrossLanguageParity(t *testing.T) {
	const token = "atsync_010203040506.testsecretvalue"
	sig, err := ComputeRequestSignature(
		DeriveSigningKeyBase64(token),
		"POST",
		"/sync/v1/codex/usage-logs",
		"1798500000",
		"nonce-1234567890",
		[]byte(`{"entries":[]}`),
	)
	if err != nil {
		t.Fatalf("compute: %v", err)
	}
	const want = "2ec302e1fad76165c14c1355954bac2590ff04950b54c5ea6a6ea58411697a28"
	if sig != want {
		t.Fatalf("golden signature mismatch: got %s want %s", sig, want)
	}
}

// TestFullWebServerKernelPipeline_EndToEnd 验证真实部署拓扑：
// web.Server -> kernel.Router -> /sync/v1/*（确保前缀路由挂载下 r.URL.RequestURI() 与客户端签名路径完全一致，
// 代理侧手动禁用的账号仍允许下发给桌面端专用，仅 requires_reauth 拒绝 lease，ZeroGate 审批覆盖 POST/PUT/rotate）。
func TestFullWebServerKernelPipeline_EndToEnd(t *testing.T) {
	f := newTestFixture(t)
	enabledAcct := "cccccccc-cccc-cccc-cccc-cccccccccccc"
	disabledAcct := "dddddddd-dddd-dddd-dddd-dddddddddddd"
	reauthAcct := "eeeeeeee-eeee-eeee-eeee-eeeeeeeeeeee"
	site1 := "11111111-2222-3333-4444-555555555555"
	site2 := "66666666-7777-8888-9999-aaaaaaaaaaaa"
	site3 := "77777777-8888-9999-aaaa-bbbbbbbbbbbb"
	f.seedCodexAccount(enabledAcct, site1, "ok@example.com", "ws-ok", "at-ok", "rt-ok", "")
	f.seedCodexAccount(disabledAcct, site2, "desktop-only@example.com", "ws-desk", "at-desk", "rt-desk", "")
	f.seedCodexAccount(reauthAcct, site3, "reauth@example.com", "ws-reauth", "at-reauth", "rt-reauth", "")
	if _, err := f.db.Writer().Exec(`UPDATE CodexAccounts SET IsEnabled=0 WHERE Id=?`, disabledAcct); err != nil {
		t.Fatalf("disable account: %v", err)
	}
	if _, err := f.db.Writer().Exec(`UPDATE CodexAccounts SET RequiresReauth=1 WHERE Id=?`, reauthAcct); err != nil {
		t.Fatalf("mark reauth account: %v", err)
	}

	k := kernel.New(kernel.Options{Guard: kernel.PassthroughGuard()})
	defer k.Shutdown(context.Background())
	if err := k.Register(f.plugin); err != nil {
		t.Fatalf("register plugin: %v", err)
	}
	if err := k.ActivateAll(context.Background()); err != nil {
		t.Fatalf("activate plugin: %v", err)
	}
	srv := &web.Server{Kernel: k}
	handler := srv.Handler()

	rec, token, err := f.plugin.store.CreateClient(context.Background(), "FullStackPC", DefaultScopes, nil, nil)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// 1. /sync/v1/ping 走完整 web.Server + kernel 前缀挂载，带 Cache-Control: no-store
	w := httptest.NewRecorder()
	handler.ServeHTTP(w, f.signedReq(http.MethodGet, "/sync/v1/ping", nil, token, rec.ID, "127.0.0.1", "nonce-e2e-000001", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"FullStackPC"`) {
		t.Fatalf("e2e /sync/v1/ping failed: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatalf("expected Cache-Control: no-store on /sync/v1/*, got %q", w.Header().Get("Cache-Control"))
	}

	// 2. 启用账号租约成功
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, f.signedReq(http.MethodPost, "/sync/v1/codex/accounts/"+enabledAcct+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-e2e-000002", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accessToken":"at-ok"`) {
		t.Fatalf("e2e enabled lease failed: %d %s", w.Code, w.Body.String())
	}

	// 3. 代理侧手动禁用（预留给桌面端专用）的账号允许下发租约 (200 OK)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, f.signedReq(http.MethodPost, "/sync/v1/codex/accounts/"+disabledAcct+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-e2e-000003", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accessToken":"at-desk"`) {
		t.Fatalf("expected 200 OK for proxy-disabled desktop-reserved account, got %d %s", w.Code, w.Body.String())
	}

	// 4. RequiresReauth 账号拒绝下发租约 (409 requires_reauth)
	w = httptest.NewRecorder()
	handler.ServeHTTP(w, f.signedReq(http.MethodPost, "/sync/v1/codex/accounts/"+reauthAcct+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-e2e-000004", f.now))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), `"requires_reauth"`) {
		t.Fatalf("expected 409 requires_reauth, got %d %s", w.Code, w.Body.String())
	}

	// 5. ZeroGate 高危审批规则必须覆盖 POST / PUT / rotate 三个客户端令牌写操作
	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/api/admin/client-sync/clients"},
		{http.MethodPut, "/api/admin/client-sync/clients/" + rec.ID},
		{http.MethodPost, "/api/admin/client-sync/clients/" + rec.ID + "/rotate"},
	} {
		act, _, matched := zerogate.MatchSensitiveRequest(tc.method, tc.path)
		if !matched || act.Key != "client_sync.manage" {
			t.Fatalf("expected ZeroGate approval match client_sync.manage for %s %s, got matched=%v key=%q", tc.method, tc.path, matched, act.Key)
		}
	}
}

type trackingReader struct {
	r    io.Reader
	read bool
}

func (tr *trackingReader) Read(p []byte) (int, error) {
	tr.read = true
	return tr.r.Read(p)
}

func makeUnsignedJWT(payload map[string]any) string {
	hdr := base64.RawURLEncoding.EncodeToString([]byte(`{"alg":"none","typ":"JWT"}`))
	b, _ := json.Marshal(payload)
	return hdr + "." + base64.RawURLEncoding.EncodeToString(b) + ".sig"
}

func (f *testFixture) seedGoogleAccount(id, siteID, email, access, refresh string, exp time.Time, enabled, reauth, disabledByUpstream int) {
	f.t.Helper()
	now := domain.FormatDbTime(f.now)
	_, err := f.db.Writer().Exec(`INSERT INTO GoogleAccounts
		(Id, DisplayName, Email, AccountKind, ProjectId, SubscriptionTier,
		 AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt, LinkedSiteId,
		 IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, DisabledByUpstream, IsQuotaCooling, CreatedAt)
		VALUES (?, ?, ?, 'antigravity', 'proj-1', 'pro', ?, ?, ?, ?, ?, ?, ?, 0, 0, ?, 0, ?)`,
		id, email, email, storage.SealText(access), storage.SealText(refresh), domain.FormatDbTime(exp), now, siteID,
		enabled, reauth, disabledByUpstream, now)
	if err != nil {
		f.t.Fatalf("seed google account: %v", err)
	}
}

func TestSecurityHardening_DoS_NonceFailClosed_ReportValidation_GoogleLease_UsageBounds(t *testing.T) {
	f := newTestFixture(t)
	rec, token, err := f.plugin.store.CreateClient(context.Background(), "HardenedPC", DefaultScopes, nil, nil)
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	// 1. 未认证超大请求体（5 MiB）必须在读取 Body 之前被 401 拒绝，绝不分配/消费 Body 内存
	bigBody := &trackingReader{r: bytes.NewReader(bytes.Repeat([]byte("A"), 5<<20))}
	req := httptest.NewRequest(http.MethodPost, "/codex/usage-logs", bigBody)
	req.RemoteAddr = "198.51.100.77:12345"
	w := httptest.NewRecorder()
	f.sync.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized || bigBody.read {
		t.Fatalf("unauthenticated oversized body must be rejected before reading body: code=%d read=%v body=%s", w.Code, bigBody.read, w.Body.String())
	}

	// 2. 匿名失败请求按 IP 节流写入审计（防冲刷合法审计），但仍正常累计 IP 防爆破并在第 5 次后锁定
	for i := 0; i < 4; i++ {
		r2 := httptest.NewRequest(http.MethodGet, "/ping", nil)
		r2.RemoteAddr = "198.51.100.77:12345"
		w2 := httptest.NewRecorder()
		f.sync.ServeHTTP(w2, r2)
		if w2.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d expected 401, got %d", i+2, w2.Code)
		}
	}
	var anonAuditCount int
	if err := f.db.Reader().QueryRow(`SELECT COUNT(*) FROM ClientSyncAuditLogs WHERE RemoteIp='198.51.100.77' AND Action='auth_failed'`).Scan(&anonAuditCount); err != nil {
		t.Fatalf("count anon audits: %v", err)
	}
	if anonAuditCount != 1 {
		t.Fatalf("expected anonymous auth failures from same IP throttled to 1 audit row, got %d", anonAuditCount)
	}
	// 第 6 次触发 429 锁定
	rLocked := httptest.NewRequest(http.MethodGet, "/ping", nil)
	rLocked.RemoteAddr = "198.51.100.77:12345"
	wLocked := httptest.NewRecorder()
	f.sync.ServeHTTP(wLocked, rLocked)
	if wLocked.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 rate_limited on 6th attempt, got %d", wLocked.Code)
	}

	// 3. NonceTracker 满容量时 Fail-Closed，永不随机驱逐未过期 Nonce
	nt := newNonceTracker()
	for i := 0; i < maxNoncesPerClient; i++ {
		if st := nt.Consume("c1", "nonce-fill-"+strconv.Itoa(i), f.now); st != nonceAccepted {
			t.Fatalf("fill %d failed: %v", i, st)
		}
	}
	if st := nt.Consume("c1", "nonce-overflow", f.now); st != nonceCapacityExceeded {
		t.Fatalf("expected nonceCapacityExceeded when per-client cap hit, got %v", st)
	}
	// 既有未过期 Nonce 仍被可靠拦截重放，且另一客户端不受影响
	if st := nt.Consume("c1", "nonce-fill-0", f.now); st != nonceReplayed {
		t.Fatalf("existing unexpired nonce must still be rejected as replayed, got %v", st)
	}
	if st := nt.Consume("c2", "nonce-other-client", f.now); st != nonceAccepted {
		t.Fatalf("other client should not be DoSed by c1 nonce cap, got %v", st)
	}

	// 4. Codex report-credential 严格校验：缺 previousRefreshToken 盲覆盖、畸形 idToken、accessToken 串号、过期 accessToken、RequiresReauth
	acct1 := "11111111-1111-1111-1111-111111111111"
	site1 := "22222222-2222-2222-2222-222222222222"
	acct2 := "33333333-3333-3333-3333-333333333333"
	site2 := "44444444-4444-4444-4444-444444444444"
	f.seedCodexAccount(acct1, site1, "a1@example.com", "ws-a1", "at-1", "rt-1", "")
	f.seedCodexAccount(acct2, site2, "a2@example.com", "ws-a2", "at-2", "rt-2", "")

	// 4a. 省略 previousRefreshToken 试图覆盖已有 refreshToken -> 409 credential_conflict
	blindBody, _ := json.Marshal(map[string]any{"accessToken": "at-new", "refreshToken": "rt-hijack"})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acct1+"/report-credential", blindBody, token, rec.ID, "127.0.0.1", "nonce-sec-000001", f.now))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "credential_conflict") {
		t.Fatalf("expected 409 credential_conflict on blind refresh overwrite, got %d %s", w.Code, w.Body.String())
	}

	// 4b. 畸形 idToken -> 400 invalid_id_token
	badIDBody, _ := json.Marshal(map[string]any{"previousRefreshToken": "rt-1", "accessToken": "at-new", "refreshToken": "rt-new", "idToken": "not-a-jwt"})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acct1+"/report-credential", badIDBody, token, rec.ID, "127.0.0.1", "nonce-sec-000002", f.now))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "invalid_id_token") {
		t.Fatalf("expected 400 invalid_id_token, got %d %s", w.Code, w.Body.String())
	}

	// 4c. accessToken JWT 内嵌了另一个账号的 chatgpt_account_id -> 409 identity_mismatch
	wrongWSJWT := makeUnsignedJWT(map[string]any{
		"exp":                       f.now.Add(time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "ws-OTHER"},
	})
	wrongWSBody, _ := json.Marshal(map[string]any{"previousRefreshToken": "rt-1", "accessToken": wrongWSJWT, "refreshToken": "rt-new"})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acct1+"/report-credential", wrongWSBody, token, rec.ID, "127.0.0.1", "nonce-sec-000003", f.now))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "identity_mismatch") {
		t.Fatalf("expected 409 identity_mismatch on accessToken workspace mismatch, got %d %s", w.Code, w.Body.String())
	}

	// 4d. 已过期的 accessToken JWT -> 400 expired_access_token
	expiredJWT := makeUnsignedJWT(map[string]any{
		"exp":                       f.now.Add(-1 * time.Hour).Unix(),
		"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": "ws-a1"},
	})
	expiredBody, _ := json.Marshal(map[string]any{"previousRefreshToken": "rt-1", "accessToken": expiredJWT, "refreshToken": "rt-new"})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/accounts/"+acct1+"/report-credential", expiredBody, token, rec.ID, "127.0.0.1", "nonce-sec-000004", f.now))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "expired_access_token") {
		t.Fatalf("expected 400 expired_access_token, got %d %s", w.Code, w.Body.String())
	}

	// 5. Google 租约校验：允许手动禁用留给桌面端、拒绝上游封禁/空令牌/过期令牌
	gDesk := "55555555-5555-5555-5555-555555555551"
	gBanned := "55555555-5555-5555-5555-555555555552"
	gEmpty := "55555555-5555-5555-5555-555555555553"
	gExp := "55555555-5555-5555-5555-555555555554"
	f.seedGoogleAccount(gDesk, "66666666-6666-6666-6666-666666666661", "gdesk@example.com", "gat-ok", "grt-ok", f.now.Add(time.Hour), 0, 0, 0)
	f.seedGoogleAccount(gBanned, "66666666-6666-6666-6666-666666666662", "gban@example.com", "gat-ban", "grt-ban", f.now.Add(time.Hour), 1, 0, 1)
	f.seedGoogleAccount(gEmpty, "66666666-6666-6666-6666-666666666663", "gempty@example.com", "", "", f.now.Add(time.Hour), 1, 0, 0)
	f.seedGoogleAccount(gExp, "66666666-6666-6666-6666-666666666664", "gexp@example.com", "gat-old", "", f.now.Add(-time.Minute), 1, 0, 0)

	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/google/accounts/"+gDesk+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-sec-000005", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"accessToken":"gat-ok"`) {
		t.Fatalf("expected proxy-disabled Google account lease 200 OK, got %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/google/accounts/"+gBanned+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-sec-000006", f.now))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "disabled_by_upstream") {
		t.Fatalf("expected 409 disabled_by_upstream, got %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/google/accounts/"+gEmpty+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-sec-000007", f.now))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "missing_access_token") {
		t.Fatalf("expected 409 missing_access_token, got %d %s", w.Code, w.Body.String())
	}
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/google/accounts/"+gExp+"/lease", []byte(`{}`), token, rec.ID, "127.0.0.1", "nonce-sec-000008", f.now))
	if w.Code != http.StatusConflict || !strings.Contains(w.Body.String(), "token_expired") {
		t.Fatalf("expected 409 token_expired, got %d %s", w.Code, w.Body.String())
	}

	// 6. 用量回传：不同账号同名 eventKey 不互吞 + 越界时间戳被跳过 + 异常 Token 数被钳制
	usageBody, _ := json.Marshal(map[string]any{
		"entries": []map[string]any{
			{"eventKey": "same-turn-1", "accountId": acct1, "model": "gpt-5.4", "inputTokens": 100, "outputTokens": 50, "requestedAt": f.now.Format(time.RFC3339)},
			{"eventKey": "same-turn-1", "accountId": acct2, "model": "gpt-5.4", "inputTokens": 999999999, "outputTokens": -20, "requestedAt": f.now.Format(time.RFC3339)},
			{"eventKey": "future-entry", "accountId": acct1, "model": "gpt-5.4", "inputTokens": 10, "requestedAt": f.now.Add(2 * time.Hour).Format(time.RFC3339)},
			{"eventKey": "ancient-entry", "accountId": acct1, "model": "gpt-5.4", "inputTokens": 10, "requestedAt": f.now.Add(-400 * 24 * time.Hour).Format(time.RFC3339)},
		},
	})
	w = httptest.NewRecorder()
	f.sync.ServeHTTP(w, f.signedReq(http.MethodPost, "/codex/usage-logs", usageBody, token, rec.ID, "127.0.0.1", "nonce-sec-000009", f.now))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"inserted":2`) || !strings.Contains(w.Body.String(), `"skipped":2`) {
		t.Fatalf("expected inserted=2 skipped=2, got %d %s", w.Code, w.Body.String())
	}
	var clampedIn, clampedOut int
	if err := f.db.Reader().QueryRow(`SELECT InputTokens, OutputTokens FROM ProxyUsageLogs WHERE TargetSiteId=?`, site2).Scan(&clampedIn, &clampedOut); err != nil {
		t.Fatalf("query clamped row: %v", err)
	}
	if clampedIn != maxUsageTokenValue || clampedOut != 0 {
		t.Fatalf("expected clamped tokens (%d, 0), got (%d, %d)", maxUsageTokenValue, clampedIn, clampedOut)
	}
}
