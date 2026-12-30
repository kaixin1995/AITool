package google

// 服务层与管理端点测试：1:1 搬运 GoogleAccountLastQuotaCheckedAtBindingTests（4）、GoogleQuotaMatchingTests 的
// SelectDisablePercent；管理端点绑定语义对照真实 .NET 实例（1.0.1.57）2026-12-01 实测；供给 / 额度 / 导入主路径。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type gCache struct{ routeTargets, modelMetadata, google atomic.Int32 }

func (c *gCache) InvalidateRouteTargets()   { c.routeTargets.Add(1) }
func (c *gCache) InvalidateModelMetadata()  { c.modelMetadata.Add(1) }
func (c *gCache) InvalidateGoogleAccounts() { c.google.Add(1) }

// tokenStub token 端点桩（按 grant_type 分派，可编程）。
type tokenStub struct {
	mu       sync.Mutex
	refresh  func() (int, string)
	exchange func() (int, string)
	calls    []string
}

func (s *tokenStub) handler(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	s.mu.Lock()
	grant := r.PostForm.Get("grant_type")
	s.calls = append(s.calls, grant)
	var status int
	var body string
	if grant == "refresh_token" && s.refresh != nil {
		status, body = s.refresh()
	} else if grant == "authorization_code" {
		status, body = s.exchange()
	} else {
		status, body = s.refresh()
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

// quotaStub 额度端点桩。
type quotaStub struct {
	mu       sync.Mutex
	models   func() (int, string)
	summary  func() (int, string)
	metadata func() (int, string)
	hits     []string
}

func (s *quotaStub) handler(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	var status int
	var body string
	switch {
	case strings.Contains(r.URL.Path, "fetchAvailableModels"):
		s.hits = append(s.hits, "models")
		status, body = s.models()
	case strings.Contains(r.URL.Path, "retrieveUserQuotaSummary"):
		s.hits = append(s.hits, "summary")
		status, body = s.summary()
	case strings.Contains(r.URL.Path, "userinfo"):
		s.hits = append(s.hits, "userinfo")
		status, body = 200, `{"email":"user@example.com","name":"x"}`
	default:
		s.hits = append(s.hits, "metadata")
		status, body = s.metadata()
	}
	s.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write([]byte(body))
}

func okJSON(body string) func() (int, string) { return func() (int, string) { return 200, body } }

type gFixture struct {
	t         *testing.T
	backend   *sqlite.Backend
	writer    *sql.DB
	reader    *sql.DB
	tokens    *tokenStub
	quota     *quotaStub
	cache     *gCache
	oauth     *OAuthClient
	prov      *Provisioner
	refresher *CredentialRefresher
	svc       *QuotaService
	admin     *AdminAPI
	router    chi.Router
	feature   *atomic.Bool
	clock     time.Time
}

func newGFixture(t *testing.T) *gFixture {
	t.Helper()
	backend, err := sqlite.Open(t.TempDir()+"/google.db", logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	writer, reader := backend.Writer(), backend.Reader()
	if _, err := writer.ExecContext(context.Background(), "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	tokens := &tokenStub{exchange: okJSON(`{"access_token":"exchanged","refresh_token":"exchanged-rt","expires_in":3600}`)}
	tokens.refresh = okJSON(`{"access_token":"refreshed","expires_in":3600}`)
	quota := &quotaStub{}
	quota.models = okJSON(`{"models":{"gemini-3-pro":{"quotaInfo":{"remainingFraction":0.5}}}}`)
	quota.summary = okJSON(`{}`)
	quota.metadata = okJSON(`{"currentTier":{"id":"g1-pro-tier"},"cloudaicompanionProject":"proj-1"}`)
	tokenSrv := httptest.NewServer(http.HandlerFunc(tokens.handler))
	quotaSrv := httptest.NewServer(http.HandlerFunc(quota.handler))
	t.Cleanup(tokenSrv.Close)
	t.Cleanup(quotaSrv.Close)
	oldBase, oldToken, oldUser, oldProjects := baseURL, tokenURL, userInfoURL, projectsURL
	baseURL, tokenURL = quotaSrv.URL, tokenSrv.URL+"/token"
	userInfoURL, projectsURL = quotaSrv.URL+"/userinfo", quotaSrv.URL+"/projects"
	t.Cleanup(func() { baseURL, tokenURL, userInfoURL, projectsURL = oldBase, oldToken, oldUser, oldProjects })
	quota.metadata = func() (int, string) {
		return 200, `{"currentTier":{"id":"g1-pro-tier"},"cloudaicompanionProject":"proj-1"}`
	}

	f := &gFixture{t: t, backend: backend, writer: writer, reader: reader, tokens: tokens, quota: quota, cache: &gCache{},
		clock: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
	oauth := NewOAuthClient(tokenSrv.Client(), nil)
	oauth.Sleep = func(time.Duration) error { return nil }
	oauth.Now = func() time.Time { return f.clock }
	// userinfo 由额度桩之外的独立服务承载（同一台桩服务器按路径分派）。
	invalidator := &oauthcore.InvalidationService{Writer: writer}
	state := oauthcore.NewStateWriter(writer, reader)
	refresher := &CredentialRefresher{Writer: writer, Reader: reader, OAuth: oauth, Cache: f.cache, Logger: logging.Discard(), Now: func() time.Time { return f.clock }}
	prov := NewProvisioner(writer, reader, f.cache, fakePolicies{}, logging.Discard())
	prov.Now = func() time.Time { return f.clock }
	svc := NewQuotaService(writer, reader, refresher, invalidator, state, logging.Discard())
	svc.HTTP = quotaSrv.Client()
	svc.Endpoint = quotaSrv.URL
	svc.Now = func() time.Time { return f.clock }
	svc.Invalidate = func() {}
	f.oauth, f.refresher, f.prov, f.svc = oauth, refresher, prov, svc
	feature := atomic.Bool{}
	feature.Store(true)
	f.feature = &feature
	f.admin = NewAdminAPI(AdminDeps{Writer: writer, Reader: reader, OAuth: oauth, ModelFetcher: &ModelFetcher{HTTP: quotaSrv.Client(), Endpoint: quotaSrv.URL + "/v1internal:fetchAvailableModels"},
		Provisioner: prov, Quota: svc, Refresher: refresher, Invalidator: invalidator, Operations: fakePolicies{}, Now: func() time.Time { return f.clock },
		Logger:         logging.Discard(),
		FeatureEnabled: func(context.Context) (bool, error) { return feature.Load(), nil }})
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	r.Route(AdminRoutePrefix, f.admin.Mount)
	f.router = r
	return f
}

func (f *gFixture) call(method, path, contentType, body string) (int, string) {
	f.t.Helper()
	var rdr *strings.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	} else {
		rdr = strings.NewReader("")
	}
	req := httptest.NewRequest(method, path, rdr)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func decode(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("响应不是 JSON 对象: %v\n%s", err, body)
	}
	return out
}

func count(t *testing.T, db *sql.DB, table, where string, args ...any) int {
	t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM " + table
	if where != "" {
		q += " WHERE " + where
	}
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func (f *gFixture) account(id string) *domain.GoogleAccount {
	f.t.Helper()
	a, err := loadAccount(context.Background(), f.reader, id)
	if err != nil || a == nil {
		f.t.Fatalf("account %s: %v", id, err)
	}
	return a
}

func strp(s string) *string { return &s }

// checkedAtPattern CheckedAt = UtcNow（STJ DateTimeOffset 形态，UTC 为 +00:00）。
var checkedAtPattern = regexp.MustCompile(`"checkedAt":"[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?[+-][0-9]{2}:[0-9]{2}"`)

// ---- LastQuotaCheckedAt 绑定（GoogleAccountLastQuotaCheckedAtBindingTests） ----

func newBindAccount(id string) *domain.GoogleAccount {
	return &domain.GoogleAccount{Id: id, DisplayName: "bind-test", Email: strp("bind@example.com"), AccountKind: KindAntigravity,
		AccessToken: strp("tok"), RefreshToken: strp("rtok")}
}

func insertBindAccount(t *testing.T, db *sql.DB, a *domain.GoogleAccount) {
	t.Helper()
	if _, err := db.ExecContext(context.Background(), `INSERT INTO GoogleAccounts (Id, DisplayName, Email, AccountKind, AccessToken, RefreshToken, CreatedAt, LinkedSiteId,
		IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, DisabledByUpstream, IsQuotaCooling)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 1, 0, 0, 0, 0, 0)`, a.Id, a.DisplayName, deref(a.Email), a.AccountKind, deref(a.AccessToken), deref(a.RefreshToken),
		domain.FormatDbTime(time.Now()), newGUIDD()); err != nil {
		t.Fatal(err)
	}
}

func listOrdered(t *testing.T, db *sql.DB) ([]*domain.GoogleAccount, error) {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), accountColumnsSQL+` ORDER BY LastQuotaCheckedAt`)
	if err != nil {
		return nil, err
	}
	return collectAccounts(rows)
}

func TestBindingNullLastQuotaCheckedAtBindsFine(t *testing.T) {
	f := newGFixture(t)
	insertBindAccount(t, f.writer, newBindAccount(newGUIDD()))
	if _, err := listOrdered(t, f.writer); err != nil {
		t.Fatalf("NULL 应正常绑定: %v", err)
	}
}

func TestBindingNormalWrittenValueRoundTrips(t *testing.T) {
	f := newGFixture(t)
	a := newBindAccount(newGUIDD())
	checked := domain.NewDbTime(time.Now())
	a.LastQuotaCheckedAt = &checked
	insertBindAccount(t, f.writer, a)
	if _, err := f.writer.ExecContext(context.Background(), `UPDATE GoogleAccounts SET LastQuotaCheckedAt=? WHERE Id=?`, domain.FormatDbTime(checked.Time), a.Id); err != nil {
		t.Fatal(err)
	}
	list, err := listOrdered(t, f.writer)
	if err != nil || len(list) != 1 || list[0].LastQuotaCheckedAt == nil {
		t.Fatalf("应回读: %v %+v", err, list)
	}
}

func TestBindingGarbageTextValueReproducesBindError(t *testing.T) {
	for _, bad := range []string{"not-a-date", "2026-13-45 99:99:99"} {
		f := newGFixture(t)
		a := newBindAccount(newGUIDD())
		insertBindAccount(t, f.writer, a)
		// 直接写脏值（模拟历史数据 / 手工编辑），绕过实体类型系统。
		if _, err := f.writer.ExecContext(context.Background(), `UPDATE GoogleAccounts SET LastQuotaCheckedAt=? WHERE Id=?`, bad, a.Id); err != nil {
			t.Fatal(err)
		}
		if _, err := listOrdered(t, f.writer); err == nil || !strings.Contains(err.Error(), "LastQuotaCheckedAt") {
			t.Fatalf("%q: 应报 LastQuotaCheckedAt 绑定错误: %v", bad, err)
		}
	}
}

func TestBindingSanitizeClearsGarbageAndRestoresQuery(t *testing.T) {
	f := newGFixture(t)
	good, bad := newBindAccount(newGUIDD()), newBindAccount(newGUIDD())
	insertBindAccount(t, f.writer, good)
	insertBindAccount(t, f.writer, bad)
	now := domain.FormatDbTime(time.Now())
	if _, err := f.writer.ExecContext(context.Background(), `UPDATE GoogleAccounts SET LastQuotaCheckedAt=? WHERE Id=?`, now, good.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(context.Background(), `UPDATE GoogleAccounts SET LastQuotaCheckedAt='corrupt' WHERE Id=?`, bad.Id); err != nil {
		t.Fatal(err)
	}
	// 修复前：整表查询被脏值拖垮。
	if _, err := listOrdered(t, f.writer); err == nil {
		t.Fatal("脏值应使整表查询失败")
	}
	// 启动清理（InitializeDatabase 末尾自动执行；此处重新初始化验证）。
	if err := f.backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	list, err := listOrdered(t, f.writer)
	if err != nil || len(list) != 2 {
		t.Fatalf("清理后应恢复: %v %d", err, len(list))
	}
	for _, a := range list {
		if a.Id == good.Id && a.LastQuotaCheckedAt == nil {
			t.Fatal("正常行的时间应保留")
		}
		if a.Id == bad.Id && a.LastQuotaCheckedAt != nil {
			t.Fatal("脏行应被置 NULL")
		}
	}
}

// ---- SelectDisablePercent（GoogleQuotaMatchingTests） ----

func TestSelectDisablePercentOnlyReadsGeminiBucket(t *testing.T) {
	windows := func(ws ...QuotaWindow) []QuotaWindow { return ws }
	w := func(id string, used float64) QuotaWindow { return QuotaWindow{ID: id, UsedPercent: used} }
	if got := SelectDisablePercent(windows(w("claude-gpt-oss", 100), w("gemini", 30))); got == nil || *got != 30 {
		t.Fatalf("Claude 桶耗尽不禁用: %v", got)
	}
	if got := SelectDisablePercent(windows(w("claude-gpt-oss", 10), w("gemini", 98))); got == nil || *got != 98 {
		t.Fatalf("Gemini 桶达阈值即禁用: %v", got)
	}
	if got := SelectDisablePercent(windows(w("claude-gpt-oss", 100))); got != nil {
		t.Fatalf("无 Gemini 桶数据不做禁用判定: %v", *got)
	}
	if got := SelectDisablePercent(windows(w("claude-gpt-oss", 100), w("gemini-5h", 96), w("gemini-weekly", 20))); got == nil || *got != 96 {
		t.Fatalf("5H 达到阈值应保护账号: %v", *got)
	}
	if got := SelectDisablePercent(windows(w("claude-gpt-oss", 100), w("gemini-5h", 5), w("gemini-weekly", 97))); got == nil || *got != 97 {
		t.Fatalf("周配额达到阈值应保护账号: %v", *got)
	}
}

// ---- 供给 ----

func TestProvisionCreatesHiddenSiteAndAccount(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	input := ProvisionInput{AccountKind: "antigravity", DisplayName: strp("GeminiPro"), Email: strp("u@example.com"), ProjectID: strp("proj-1"),
		SubscriptionTier: strp("pro"), AccessToken: "at-1", RefreshToken: strp("rt-1"), TokenExpiresAt: f.clock.Add(time.Hour)}
	acct, err := f.prov.ProvisionFromTokens(ctx, input, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if acct.AccountKind != KindAntigravity || acct.IsEnabled != true || count(t, f.writer, "GoogleAccounts", "") != 1 {
		t.Fatalf("account: %+v", acct)
	}
	site, _ := loadSite(ctx, f.reader, acct.LinkedSiteId)
	var protocol, managed string
	var supports [3]int
	_ = f.reader.QueryRow(`SELECT ProtocolType, ManagedSource, SupportsOpenAi, SupportsAnthropic, SupportsResponses FROM Sites WHERE Id=?`, site.Id).
		Scan(&protocol, &managed, &supports[0], &supports[1], &supports[2])
	if site == nil || site.Name != "GeminiPro" || site.BaseUrl != BaseURL() || site.ApiKey != "at-1" || !site.IsEnabled ||
		protocol != "Gemini" || managed != ManagedSource || supports != [3]int{0, 0, 0} {
		t.Fatalf("hidden site: %+v %s %s %v", site, protocol, managed, supports)
	}
	// 同邮箱二次供给 → 原地更新（不建第二个站点）。
	input.AccessToken, input.RefreshToken = "at-2", strp("rt-2")
	again, err := f.prov.ProvisionFromTokens(ctx, input, ProvisionOptions{})
	if err != nil || again.Id != acct.Id || count(t, f.writer, "Sites", "") != 1 {
		t.Fatalf("二次供给应原地更新: %v %+v", err, again)
	}
	if a := f.account(acct.Id); deref(a.AccessToken) != "at-2" || deref(a.RefreshToken) != "rt-2" {
		t.Fatalf("凭证应更新: %+v", a)
	}
	// 登录期间凭证被改动 → 保留库内凭证。
	input.AccessToken, input.RefreshToken = "at-3", strp("rt-3")
	before := map[string]CredentialVersion{strings.ToLower(acct.Id): {AccessToken: strp("at-old"), RefreshToken: strp("rt-old"), LastRefreshAt: nil}}
	kept, err := f.prov.ProvisionFromTokens(ctx, input, ProvisionOptions{CredentialsBeforeExchange: before})
	if err != nil || deref(f.account(acct.Id).AccessToken) != "at-2" {
		t.Fatalf("导入期间凭证改动应保留库内凭证: %v", err)
	}
	_ = kept
	// 导入未知凭证：refresh_token 已被别的账号持有 → 拒绝。
	other := ProvisionInput{AccountKind: KindAntigravity, Email: strp("other@example.com"), AccessToken: "o-at", RefreshToken: strp("o-rt"), TokenExpiresAt: f.clock}
	if _, err := f.prov.ProvisionFromTokens(ctx, other, ProvisionOptions{}); err != nil {
		t.Fatal(err)
	}
	unknown := ProvisionInput{AccountKind: KindAntigravity, Email: strp("third@example.com"), AccessToken: "x-at", RefreshToken: strp("o-rt"), TokenExpiresAt: f.clock}
	_, err = f.prov.ProvisionFromTokens(ctx, unknown, ProvisionOptions{UnknownImportRefreshToken: strp("o-rt")})
	var pe *netpolicy.PolicyError
	if !errors.As(err, &pe) || pe.Code != "account_identity_required" {
		t.Fatalf("冲突应拒绝: %v", err)
	}
	// 级联删除。
	if err := f.prov.Deprovision(ctx, acct.Id); err != nil {
		t.Fatal(err)
	}
	if count(t, f.writer, "GoogleAccounts", "") != 1 || count(t, f.writer, "Sites", "") != 1 {
		t.Fatal("删除应级联站点")
	}
}

// ---- 管理端点：绑定语义（实测 5029） ----

func TestAdminBindingSemantics(t *testing.T) {
	f := newGFixture(t)
	zero := "00000000-0000-0000-0000-000000000000"
	// 非空 [FromBody]：无 / 非 JSON Content-Type → 415 空体。
	for _, ct := range []string{"", "text/plain"} {
		if status, body := f.call("POST", "/api/admin/google-accounts/complete-oauth", ct, "{}"); status != http.StatusUnsupportedMediaType || body != "" {
			t.Fatalf("ct %q: %d %q", ct, status, body)
		}
	}
	// 畸形 JSON → 动作照常执行、模型为 null。
	status, body := f.call("POST", "/api/admin/google-accounts/complete-oauth", "application/json", "{bad")
	if status != 400 || body != `{"message":"回调 URL 不能为空"}` {
		t.Fatalf("malformed: %d %s", status, body)
	}
	// 可空 [FromBody]（toggle）：空体 / 无 CT 照常执行；Guid 解析失败 → Guid.Empty → 账号不存在。
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/abc/toggle", "", "")
	if status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("non-guid toggle: %d %s", status, body)
	}
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+zero+"/toggle", "", "")
	if status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("empty-guid toggle: %d %s", status, body)
	}
	// batch-apply：模型为 null / 源账号为空 → 400 缺少源账号。
	for _, b := range []string{``, `{"sourceAccountId":"` + zero + `"}`, `{"sourceAccountId":"zzz"}`} {
		status, body = f.call("POST", "/api/admin/google-accounts/accounts/batch-apply-models", "application/json", b)
		if status != 400 || body != `{"message":"缺少源账号"}` {
			t.Fatalf("batch %q: %d %s", b, status, body)
		}
	}
	// 非空 [FromBody] 空体 + 账号不存在：账号查找在模型解引用之前。
	status, body = f.call("PUT", "/api/admin/google-accounts/accounts/"+zero, "application/json", "")
	if status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("update empty: %d %s", status, body)
	}
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+zero+"/import-selected-models", "application/json", "{}")
	if status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("import-selected: %d %s", status, body)
	}
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+zero+"/refresh-quota", "", "")
	if status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("refresh-quota: %d %s", status, body)
	}
	status, body = f.call("GET", "/api/admin/google-accounts/accounts/abc/fetch-models", "", "")
	if status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("fetch-models non-guid: %d %s", status, body)
	}
	// 删除不存在 → 未处理异常 500。
	status, body = f.call("DELETE", "/api/admin/google-accounts/accounts/"+zero, "", "")
	if status != 500 || body != `{"message":"服务器内部异常"}` {
		t.Fatalf("delete: %d %s", status, body)
	}
	// 功能开关关闭 → 404。
	f.feature.Store(false)
	status, body = f.call("GET", "/api/admin/google-accounts/accounts", "", "")
	if status != 404 || body != `{"message":"OAuth 账号功能未启用"}` {
		t.Fatalf("feature off: %d %s", status, body)
	}
}

// ---- 登录 / 列表 / 启停 / 编辑 ----

func TestAdminLoginListToggleUpdateDelete(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	status, body := f.call("POST", "/api/admin/google-accounts/start-oauth", "", "")
	if status != 200 || !strings.Contains(body, `"kind":"Antigravity"`) || !strings.Contains(body, `"url":"https://accounts.google.com/o/oauth2/auth?`) {
		t.Fatalf("start-oauth: %d %s", status, body)
	}
	state := decode(t, body)["state"].(string)
	// userinfo 邮箱 → 展示名缺省用邮箱。
	f.quota.metadata = okJSON(`{"currentTier":{"id":"g1-pro-tier"},"cloudaicompanionProject":"proj-1"}`)
	status, body = f.call("POST", "/api/admin/google-accounts/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:17891/?code=c&state=`+state+`"}`)
	if status != 200 {
		t.Fatalf("complete-oauth: %d %s", status, body)
	}
	summary := decode(t, body)
	if summary["accountKind"] != "Antigravity" || summary["selectedModels"] == nil || summary["windows"] != nil || summary["message"] != nil {
		t.Fatalf("summary: %s", body)
	}
	acctID := summary["id"].(string)
	if a := f.account(acctID); a.Email == nil || *a.Email != "user@example.com" || *a.ProjectId != "proj-1" || *a.SubscriptionTier != "pro" {
		t.Fatalf("账号元信息应来自 loadCodeAssist / userinfo: %+v", a)
	}
	// 列表：按 CreatedAt 倒序，selectedModels 排序去重。
	if _, err := f.writer.ExecContext(ctx, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES ('11111111-1111-1111-1111-111111111111', 'gemini-b', 'Gemini B', 'chat', '', 'None', 1, ?), ('22222222-2222-2222-2222-222222222222', 'gemini-a', 'Gemini A', 'chat', '', 'None', 1, ?)`,
		domain.FormatDbTime(f.clock), domain.FormatDbTime(f.clock)); err != nil {
		t.Fatal(err)
	}
	siteID := f.account(acctID).LinkedSiteId
	for _, m := range []struct{ id, lib, remote string }{{"m1", "11111111-1111-1111-1111-111111111111", "gemini-b"}, {"m2", "22222222-2222-2222-2222-222222222222", "gemini-a"}, {"m3", "22222222-2222-2222-2222-222222222222", "GEMINI-A"}, {"m4", "22222222-2222-2222-2222-222222222222", "disabled-one"}} {
		enabled := 1
		if m.id == "m4" {
			enabled = 0
		}
		if _, err := f.writer.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
			VALUES (?, ?, ?, ?, 'imported', 0, ?, 'AntigravityDesktop')`, m.id, siteID, m.lib, m.remote, enabled); err != nil {
			t.Fatal(err)
		}
	}
	status, body = f.call("GET", "/api/admin/google-accounts/accounts", "", "")
	if status != 200 || !strings.HasPrefix(body, `[{"id":"`) || !strings.Contains(body, `"selectedModels":["gemini-a","gemini-b"]`) {
		t.Fatalf("list: %d %s", status, body)
	}
	// toggle：显式 enabled=false → 手动禁用并同步站点。
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+acctID+"/toggle", "application/json", `{"enabled":false}`)
	if status != 200 || decode(t, body)["isEnabled"] != false || f.account(acctID).IsEnabled || !f.account(acctID).ManuallyDisabled {
		t.Fatalf("toggle off: %d %s", status, body)
	}
	if site, _ := loadSite(ctx, f.reader, siteID); site.IsEnabled {
		t.Fatal("站点应同步停用")
	}
	// toggle：空体 → 取反。
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+acctID+"/toggle", "", "")
	if status != 200 || decode(t, body)["isEnabled"] != true {
		t.Fatalf("toggle on: %d %s", status, body)
	}
	// update：仅改名 → 同步站点名。
	status, body = f.call("PUT", "/api/admin/google-accounts/accounts/"+acctID, "application/json", `{"displayName":"Renamed"}`)
	if status != 200 || decode(t, body)["displayName"] != "Renamed" || f.account(acctID).DisplayName != "Renamed" {
		t.Fatalf("update: %d %s", status, body)
	}
	if site, _ := loadSite(ctx, f.reader, siteID); site.Name != "Renamed" {
		t.Fatal("站点名应同步")
	}
	// update：空体（模型 null）→ 账号存在时解引用 null → 500。
	status, body = f.call("PUT", "/api/admin/google-accounts/accounts/"+acctID, "application/json", "")
	if status != 500 || body != `{"message":"服务器内部异常"}` {
		t.Fatalf("update empty body: %d %s", status, body)
	}
	// update：替换 refresh_token → 刷新 + 轮换落盘 + 「凭证已更新」。
	f.tokens.refresh = okJSON(`{"access_token":"manual-new","refresh_token":"manual-rotated","expires_in":3600}`)
	status, body = f.call("PUT", "/api/admin/google-accounts/accounts/"+acctID, "application/json", `{"refreshToken":"manual-rt"}`)
	if status != 200 || decode(t, body)["message"] != "凭证已更新" || deref(f.account(acctID).AccessToken) != "manual-new" ||
		deref(f.account(acctID).RefreshToken) != "manual-rotated" {
		t.Fatalf("update refresh: %d %s", status, body)
	}
	if !strings.Contains(strings.Join(f.tokens.calls, ","), "refresh_token") {
		t.Fatal("应调用刷新端点")
	}
	// delete。
	status, body = f.call("DELETE", "/api/admin/google-accounts/accounts/"+acctID, "", "")
	if status != 200 || body != `{"message":"已删除"}` || count(t, f.writer, "GoogleAccounts", "") != 0 || count(t, f.writer, "Sites", "Id=?", siteID) != 0 {
		t.Fatalf("delete: %d %s", status, body)
	}
}

// ---- 额度 ----

func TestAdminRefreshQuotaAndAutoDisable(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("q@example.com"), ProjectID: strp("proj-1"),
		AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.quota.models = okJSON(`{"models":{"gemini-3-pro":{"quotaInfo":{"remainingFraction":0.5}},"claude-x":{"quotaInfo":{"remainingFraction":0.1}}}}`)
	f.quota.summary = okJSON(`{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.05,"resetTime":"2099-01-01T04:00:00Z"}]}]}`)
	status, body := f.call("POST", "/api/admin/google-accounts/accounts/"+acct.Id+"/refresh-quota", "", "")
	if status != 200 || !strings.HasPrefix(body, `{"success":true,"error":null,"upstreamUnauthorized":false,"planType":null,"rawJson":"{\"models\":`) ||
		!checkedAtPattern.MatchString(body) || !strings.Contains(body, `"id":"gemini-5h","label":"Gemini 5H","usedPercent":95`) ||
		!strings.Contains(body, `"limitWindowSeconds":18000`) {
		t.Fatalf("refresh-quota: %d %s", status, body)
	}
	if a := f.account(acct.Id); a.LastQuotaCheckedAt == nil || a.LastQuotaRawJson == nil || !strings.Contains(*a.LastQuotaRawJson, `"quotaSummary":`) {
		t.Fatalf("两列应持久化: %+v", a)
	}
	if !strings.Contains(strings.Join(f.quota.hits, ","), "summary") {
		t.Fatal("有 ProjectId 时应并行查询摘要端点")
	}
	// Gemini 5H 95% ≥ 阈值 95 → 自动禁用。
	if f.account(acct.Id).IsEnabled {
		t.Fatal("Gemini 窗口达阈值应自动禁用")
	}
	if site, _ := loadSite(ctx, f.reader, acct.LinkedSiteId); site.IsEnabled {
		t.Fatal("站点应同步停用")
	}
}

func TestQuotaUnauthorizedRefreshesOnceAndRetries(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("u@example.com"),
		AccessToken: "stale", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	f.quota.models = func() (int, string) {
		if calls.Add(1) == 1 {
			return 401, ``
		}
		return 200, `{"models":{"gemini-x":{"quotaInfo":{"remainingFraction":0.2}}}}`
	}
	info, err := f.svc.Query(ctx, acct, true)
	if err != nil || !info.Success || len(info.Windows) != 1 || info.Windows[0].UsedPercent != 80 {
		t.Fatalf("401 后应刷新并重试: %+v %v", info, err)
	}
	if deref(f.account(acct.Id).AccessToken) != "refreshed" {
		t.Fatal("刷新后的令牌应落盘")
	}
	// 刷新被拒 → 标记需重新授权，不缓存。
	calls.Store(0)
	f.tokens.refresh = func() (int, string) { return 400, `{"error":"invalid_grant"}` }
	f.quota.models = func() (int, string) { return 401, `` }
	info, err = f.svc.Query(ctx, acct, true)
	// 令牌已在第一段轮换：复用新令牌重试仍 401（allowTokenRefresh=false）→ 条件失效写命中 →「上游返回 401」。
	if err != nil || info.Success || !info.UpstreamUnauthorized || deref(info.Error) != "上游返回 401" {
		t.Fatalf("刷新被拒: %+v %v", info, err)
	}
	if !f.account(acct.Id).RequiresReauth || f.account(acct.Id).IsEnabled {
		t.Fatal("条件失效写应标记需重新授权并停用账号")
	}
}

func TestQuotaForbiddenDisablesAccount(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("f@example.com"),
		AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.quota.models = func() (int, string) { return 403, `forbidden` }
	info, err := f.svc.Query(ctx, acct, true)
	if err != nil || info.Success || deref(info.Error) != "上游返回 403" || info.RawJson != "forbidden" {
		t.Fatalf("403: %+v %v", info, err)
	}
	if a := f.account(acct.Id); a.IsEnabled || !a.DisabledByUpstream {
		t.Fatal("403 应自动禁用账号")
	}
	if site, _ := loadSite(ctx, f.reader, acct.LinkedSiteId); site.IsEnabled {
		t.Fatal("站点应停用")
	}
}

// ---- 模型 ----

func TestAdminFetchModelsAndSync(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("m@example.com"),
		AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.quota.models = okJSON(`{"models":{"gemini-3-pro":{"displayName":"x"},"claude-sonnet-4-6":{}}}`)
	status, body := f.call("GET", "/api/admin/google-accounts/accounts/"+acct.Id+"/fetch-models", "", "")
	if status != 200 || !strings.HasPrefix(body, `[{"remoteModelName":"gemini-3-pro","displayName":"gemini-3-pro","existingMappingId":null,"existingDisplayName":null,"isEnabled":false}`) {
		t.Fatalf("fetch-models: %d %s", status, body)
	}
	if !strings.Contains(body, `"remoteModelName":"claude-sonnet-4-6-thinking"`) {
		t.Fatalf("别名补齐: %s", body)
	}
	// 导入清单同步：选中的建映射（Antigravity CLI 仿真），未选中的既有映射禁用。
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+acct.Id+"/import-selected-models", "application/json",
		`{"models":[{"remoteModelName":" gemini-3-pro ","displayName":" Gemini 3 Pro ","selected":true},{"remoteModelName":"claude-sonnet-4-6","selected":false}]}`)
	if status != 200 || body != `{"imported":1,"disabled":1}` {
		t.Fatalf("import-selected: %d %s", status, body)
	}
	var emulation, status2 string
	var enabled int
	if err := f.reader.QueryRow(`SELECT ClientEmulation, LastStatus, IsEnabled FROM SiteModelMappings WHERE SiteId=?`, acct.LinkedSiteId).Scan(&emulation, &status2, &enabled); err != nil || emulation != "Antigravity" || status2 != "imported" || enabled != 1 {
		t.Fatalf("映射: %s %s %d %v", emulation, status2, enabled, err)
	}
	var display string
	_ = f.reader.QueryRow(`SELECT DisplayName FROM ModelLibraryItems WHERE ModelName='gemini-3-pro'`).Scan(&display)
	if display != "Gemini 3 Pro" {
		t.Fatalf("展示名: %q", display)
	}
	// 再次同步：取消选中 → 既有映射禁用。
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+acct.Id+"/import-selected-models", "application/json",
		`{"models":[{"remoteModelName":"gemini-3-pro","selected":false}]}`)
	if status != 200 || body != `{"imported":0,"disabled":1}` {
		t.Fatalf("sync off: %d %s", status, body)
	}
	if err := f.reader.QueryRow(`SELECT IsEnabled FROM SiteModelMappings WHERE SiteId=?`, acct.LinkedSiteId).Scan(&enabled); err != nil || enabled != 0 {
		t.Fatalf("应禁用: %d %v", enabled, err)
	}
	// 空清单 → 400；空体（模型 null）→ 500。
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+acct.Id+"/import-selected-models", "application/json", `{"models":[]}`)
	if status != 400 || body != `{"message":"未收到模型清单"}` {
		t.Fatalf("empty: %d %s", status, body)
	}
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/"+acct.Id+"/import-selected-models", "application/json", "")
	if status != 500 || body != `{"message":"服务器内部异常"}` {
		t.Fatalf("null model: %d %s", status, body)
	}
	// batch-apply：同套餐同类型账号同步成功，不同套餐账号不受影响。
	if _, err := f.writer.Exec(`UPDATE GoogleAccounts SET SubscriptionTier='pro' WHERE Id=?`, acct.Id); err != nil {
		t.Fatal(err)
	}
	sameTier, _ := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("same-pro@example.com"),
		SubscriptionTier: strp("PRO"), AccessToken: "at2", RefreshToken: strp("rt2"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	otherTier, _ := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("other-free@example.com"),
		SubscriptionTier: strp("free"), AccessToken: "at3", RefreshToken: strp("rt3"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	status, body = f.call("POST", "/api/admin/google-accounts/accounts/batch-apply-models", "application/json",
		`{"sourceAccountId":"`+acct.Id+`","models":[{"remoteModelName":"gemini-3-pro","displayName":"Gemini 3 Pro","selected":true}]}`)
	if status != 200 || !strings.Contains(body, `"succeeded":2,"failed":0`) ||
		!strings.Contains(body, `"accountId":"`+sameTier.Id+`","displayName":"same-pro@example.com","ok":true`) ||
		strings.Contains(body, otherTier.Id) {
		t.Fatalf("batch-apply: %d %s", status, body)
	}
	if n := count(t, f.reader, "SiteModelMappings", "SiteId=? AND RemoteModelName='gemini-3-pro' AND IsEnabled=1", sameTier.LinkedSiteId); n != 1 {
		t.Fatalf("同套餐账号应同步启用映射: %d", n)
	}
	if n := count(t, f.reader, "SiteModelMappings", "SiteId=?", otherTier.LinkedSiteId); n != 0 {
		t.Fatalf("不同套餐账号不应被批量同步改动: %d", n)
	}
	_ = ctx
}

func TestAdminFetchModelsForbiddenAndUnauthorized(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("x@example.com"),
		AccessToken: "at", RefreshToken: strp("rt"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.quota.models = func() (int, string) { return 403, `denied` }
	status, body := f.call("GET", "/api/admin/google-accounts/accounts/"+acct.Id+"/fetch-models", "", "")
	if status != 403 || !strings.Contains(body, "已自动禁用该账号") || f.account(acct.Id).IsEnabled {
		t.Fatalf("403: %d %s", status, body)
	}
	// 401 且刷新被拒 → 标记需重登 + 401。
	other, _ := f.prov.ProvisionFromTokens(ctx, ProvisionInput{AccountKind: KindAntigravity, Email: strp("y@example.com"),
		AccessToken: "at2", RefreshToken: strp("rt2"), TokenExpiresAt: f.clock.Add(time.Hour)}, ProvisionOptions{})
	f.tokens.refresh = func() (int, string) { return 400, `{"error":"invalid_grant"}` }
	f.quota.models = func() (int, string) { return 401, `` }
	status, body = f.call("GET", "/api/admin/google-accounts/accounts/"+other.Id+"/fetch-models", "", "")
	if status != 401 || f.account(other.Id).RequiresReauth == false {
		t.Fatalf("401: %d %s", status, body)
	}
}

// ---- 导入 ----

func TestAdminImportCredential(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	// 缺少 refresh_token。
	status, body := f.call("POST", "/api/admin/google-accounts/import-credential", "application/json", `{"access_token":"x"}`)
	if status != 207 || !strings.Contains(body, `"error":"凭证缺少 refresh_token 字段"`) || !strings.Contains(body, `"fileName":"credential.json"`) {
		t.Fatalf("missing refresh_token: %d %s", status, body)
	}
	// 未知凭证且未显式选择网络 → network_selection_required 文案。
	status, body = f.call("POST", "/api/admin/google-accounts/import-credential", "application/json", `{"refresh_token":"unknown-rt"}`)
	if status != 207 || !strings.Contains(body, "An explicit network selection is required for an unknown credential.") || !strings.Contains(body, `"code":"network_selection_required"`) {
		t.Fatalf("unknown without selection: %d %s", status, body)
	}
	// 未知凭证 + 显式网络选择 → 刷新自证身份后供给。
	f.tokens.refresh = okJSON(`{"access_token":"imported-at","expires_in":3600}`)
	status, body = f.call("POST", "/api/admin/google-accounts/import-credential?networkMode=1", "application/json", `{"refresh_token":"unknown-rt","project_id":"file-proj"}`)
	if status != 200 || !strings.HasPrefix(body, `{"successes":[{`) || count(t, f.writer, "GoogleAccounts", "") != 1 {
		t.Fatalf("unknown with selection: %d %s", status, body)
	}
	acct := f.account(f.admin.summaryListIDs()[0])
	if deref(acct.RefreshToken) != "unknown-rt" || deref(acct.AccessToken) != "imported-at" || deref(acct.ProjectId) != "file-proj" {
		t.Fatalf("导入凭证: %+v", acct)
	}
	// 已知凭证（refresh_token 命中既有账号）→ 锁内刷新、轮换落盘、原地更新。
	f.tokens.refresh = okJSON(`{"access_token":"reimported-at","refresh_token":"reimported-rt","expires_in":3600}`)
	status, body = f.call("POST", "/api/admin/google-accounts/import-credential?name=alias", "application/json", `{"refresh_token":"unknown-rt"}`)
	if status != 200 || !strings.Contains(body, `"id":"`+acct.Id+`"`) || count(t, f.writer, "GoogleAccounts", "") != 1 {
		t.Fatalf("known credential: %d %s", status, body)
	}
	if a := f.account(acct.Id); deref(a.AccessToken) != "reimported-at" || deref(a.RefreshToken) != "reimported-rt" {
		t.Fatalf("轮换应落盘: %+v", a)
	}
	_ = ctx
}

// summaryListIDs 测试辅助：全部账号 Id。
func (a *AdminAPI) summaryListIDs() []string {
	rows, _ := a.d.Reader.Query(`SELECT Id FROM GoogleAccounts`)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var id string
		_ = rows.Scan(&id)
		out = append(out, id)
	}
	return out
}

// fakePolicies 策略服务桩：操作级上下文构造 + 事务内写入空实现。
type fakePolicies struct{}

func (fakePolicies) BeginOperation(_ context.Context, selection *netpolicy.AccountNetworkSelection) (netpolicy.NetworkOperationContext, error) {
	selection2 := netpolicy.AccountNetworkSelection{Mode: netpolicy.ModeLegacy}
	if selection != nil {
		selection2 = *selection
	}
	return netpolicy.NetworkOperationContext{IsolationKey: newGUIDD(), Selection: selection2}, nil
}

func (fakePolicies) SetInTx(_ context.Context, _ *sql.Tx, _ netpolicy.AccountIdentity, _ netpolicy.AccountNetworkSelection,
	_ *string, _ *int64) (netpolicy.AccountNetworkPolicyState, error) {
	return netpolicy.AccountNetworkPolicyState{}, nil
}

func (fakePolicies) DeleteInTx(context.Context, *sql.Tx, netpolicy.AccountIdentity, *string) error {
	return nil
}

type spyBoundFactory struct {
	rt         http.RoundTripper
	accountOps []string
	opPurposes []string
}

func (s *spyBoundFactory) NewRoundTripper(acct netpolicy.AccountIdentity, purpose string) http.RoundTripper {
	s.accountOps = append(s.accountOps, acct.ProviderKey+":"+acct.AccountID+":"+purpose)
	return s.rt
}

func (s *spyBoundFactory) NewOperationRoundTripper(_ netpolicy.NetworkOperationContext, purpose string) http.RoundTripper {
	s.opPurposes = append(s.opPurposes, purpose)
	return s.rt
}

func TestGoogleNetworkBindingPropagation(t *testing.T) {
	f := newGFixture(t)
	ctx := context.Background()
	spy := &spyBoundFactory{rt: http.DefaultTransport}

	now := f.clock
	p := NewPlugin(PluginDeps{
		Writer:   f.writer,
		Reader:   f.reader,
		HTTP:     http.DefaultClient,
		Network:  spy,
		Now:      func() time.Time { return now },
	})
	acct, err := p.Provisioner().ProvisionFromTokens(ctx, ProvisionInput{
		AccountKind:    KindAntigravity,
		Email:          strp("net@example.com"),
		AccessToken:    "old-at",
		RefreshToken:   strp("rt-net"),
		TokenExpiresAt: now.Add(-time.Minute),
	}, ProvisionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	f.tokens.refresh = okJSON(`{"access_token":"new-at","expires_in":3600}`)
	f.quota.models = func() (int, string) {
		return 200, `{"models":{"gemini-x":{"quotaInfo":{"remainingFraction":0.5}}}}`
	}

	if _, err := p.Quota().Query(ctx, acct, true); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Refresher().RefreshForAccount(ctx, acct.Id, "old-at"); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if out, err := p.TokenRefresher().RefreshDueAccounts(ctx); err != nil || out.Refreshed != 1 {
		t.Fatalf("expected renewal to run on due account: %+v %v", out, err)
	}
	// 手动停用（含桌面端独占）的账号绝不应被后台续期从服务端 IP 静默刷新，防止双端撞车
	if _, err := f.writer.ExecContext(ctx, `UPDATE GoogleAccounts SET IsEnabled=0, ManuallyDisabled=1 WHERE Id=?`, acct.Id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Hour)
	if out, err := p.TokenRefresher().RefreshDueAccounts(ctx); err != nil || out.Considered != 0 || out.Refreshed != 0 {
		t.Fatalf("expected renewal to skip ManuallyDisabled desktop-exclusive account: %+v %v", out, err)
	}
	// Trigger fetchModels over HTTP router wired from Plugin
	r := chi.NewRouter()
	r.Route("/api/admin/google-accounts", p.Admin().Mount)
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/api/admin/google-accounts/accounts/"+acct.Id+"/fetch-models", nil))
	if rec.Code != 200 {
		t.Fatalf("fetch-models failed: %d %s", rec.Code, rec.Body.String())
	}
	joined := strings.Join(spy.accountOps, ",")
	for _, want := range []string{acct.Id + ":quota", acct.Id + ":token-refresh", acct.Id + ":models"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("expected %q in google spy network calls, got %v", want, spy.accountOps)
		}
	}
}
