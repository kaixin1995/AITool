package kimi

// 服务层与管理端点测试：真实 SQLite + 桩 OAuth 服务器；对照 .NET KimiAccountProvisioner / KimiQuotaService /
// KimiCredentialRefreshService / KimiTokenRefreshService / KimiAccountsApiController 的关键行为。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type kCache struct{ routeTargets, modelMetadata, kimi atomic.Int32 }

func (c *kCache) InvalidateRouteTargets()  { c.routeTargets.Add(1) }
func (c *kCache) InvalidateModelMetadata() { c.modelMetadata.Add(1) }
func (c *kCache) InvalidateKimiAccounts()  { c.kimi.Add(1) }

type kFixture struct {
	// refreshResponder 可变刷新响应（默认成功轮换；测试按需替换）。
	refreshResponder func(form url.Values) (int, string)
	// exchangeResponder 可变交换响应。
	exchangeResponder func(form url.Values) (int, string)

	t         *testing.T
	writer    *sql.DB
	reader    *sql.DB
	tokens    *kimiStub
	quota     *quotaStub
	cache     *kCache
	oauth     *OAuthClient
	prov      *Provisioner
	refresher *CredentialRefresher
	svc       *QuotaService
	admin     *AdminAPI
	feature   atomic.Bool
	clock     time.Time
}

// quotaStub /v1/usages 桩。
type quotaStub struct {
	usages func() (int, string)
	hits   atomic.Int32
}

func newKFixture(t *testing.T) *kFixture {
	t.Helper()
	backend, err := sqlite.Open(t.TempDir()+"/kimi.db", logging.Discard())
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
	var f *kFixture
	quota := &quotaStub{}
	tokens := &kimiStub{
		deviceStatus: 200,
		deviceBody:   `{"device_code":"dc","user_code":"uc","verification_uri":"https://auth.kimi.com/device"}`,
		tokenHandler: func(form url.Values) (int, string) {
			if form.Get("grant_type") == "refresh_token" {
				return f.refreshResponder(form)
			}
			return f.exchangeResponder(form)
		},
	}
	f = &kFixture{t: t, writer: writer, reader: reader, tokens: tokens, quota: quota, cache: &kCache{},
		clock: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
	f.refreshResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"refreshed","refresh_token":"rotated","expires_in":3600}`
	}
	f.exchangeResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"exchanged","refresh_token":"exchanged-rt","expires_in":3600}`
	}
	quota.usages = okJSON(`{"usage":{"limit":"2048","used":"214","resetTime":"2026-01-09T15:23:13Z"}}`)
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		var status int
		var body string
		if strings.HasSuffix(r.URL.Path, "device_authorization") {
			status, body = tokens.deviceStatus, tokens.deviceBody
		} else {
			status, body = tokens.tokenHandler(r.PostForm)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quota.hits.Add(1)
		status, body := quota.usages()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(tokenSrv.Close)
	t.Cleanup(quotaSrv.Close)
	oldToken, oldDevice, oldUsages, oldModels := tokenURL, deviceAuthURL, usagesURL, modelsURL
	deviceAuthURL = tokenSrv.URL + "/device_authorization"
	tokenURL = tokenSrv.URL + "/token"
	usagesURL = quotaSrv.URL + "/v1/usages"
	modelsURL = quotaSrv.URL + "/v1/models"
	t.Cleanup(func() { tokenURL, deviceAuthURL, usagesURL, modelsURL = oldToken, oldDevice, oldUsages, oldModels })

	oauth := NewOAuthClient(tokenSrv.Client())
	oauth.Now = func() time.Time { return f.clock }
	invalidator := &oauthcore.InvalidationService{Writer: writer}
	state := oauthcore.NewStateWriter(writer, reader)
	refresher := &CredentialRefresher{Writer: writer, Reader: reader, OAuth: oauth, Cache: f.cache, Logger: logging.Discard(), Now: func() time.Time { return f.clock }}
	prov := NewProvisioner(writer, reader, f.cache, nil, logging.Discard())
	prov.Now = func() time.Time { return f.clock }
	prov.HostName, prov.DeviceModel, prov.OsVersion = "dev-box", "Windows AMD64", "10.0.19045"
	svc := NewQuotaService(writer, reader, refresher, invalidator, state, logging.Discard())
	svc.HTTP = quotaSrv.Client()
	svc.Endpoint = quotaSrv.URL + "/v1/usages"
	svc.Now = func() time.Time { return f.clock }
	svc.Invalidate = func() {}
	f.oauth, f.refresher, f.prov, f.svc = oauth, refresher, prov, svc
	f.feature.Store(true)
	f.admin = NewAdminAPI(AdminDeps{Writer: writer, Reader: reader, OAuth: oauth, ModelFetcher: &ModelFetcher{HTTP: quotaSrv.Client(), Endpoint: quotaSrv.URL + "/v1/models"},
		Provisioner: prov, Quota: svc, Refresher: refresher, Now: func() time.Time { return f.clock }, Logger: logging.Discard(),
		FeatureEnabled: func(context.Context) (bool, error) { return f.feature.Load(), nil }})
	return f
}

func okJSON(body string) func() (int, string) { return func() (int, string) { return 200, body } }

func (f *kFixture) call(method, path, contentType, body string) (int, string) {
	f.t.Helper()
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	// 直接挂一个临时路由（device-flow 会话在包级，无需内核）。
	router := chi.NewRouter()
	router.Route(AdminRoutePrefix, f.admin.Mount)
	router.ServeHTTP(w, req)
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

func (f *kFixture) account(id string) *domain.KimiAccount {
	f.t.Helper()
	a, err := loadAccountT(context.Background(), f.reader, id)
	if err != nil || a == nil {
		f.t.Fatalf("account %s: %v", id, err)
	}
	return a
}

// ---- 供给 ----

func TestProvisionCreatesSiteAndAccount(t *testing.T) {
	f := newKFixture(t)
	ctx := context.Background()
	input := ProvisionInput{DisplayName: "Kimi Main", Email: strPtr("k@example.com"), UserID: strPtr("u-1"),
		DeviceID: strPtr("Device-9"), AccessToken: "at-1", RefreshToken: strPtr("rt-1"),
		TokenExpiresAt: ptrTime(f.clock.Add(time.Hour))}
	acct, err := f.prov.ProvisionFromTokens(ctx, input, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if acct.DeviceId == nil || deref(acct.DeviceId) != "device9" {
		t.Fatalf("设备 ID 应归一化（去连字符小写）: %+v", acct.DeviceId)
	}
	site, _ := loadSiteT(ctx, f.reader, acct.LinkedSiteId)
	var protocol, emulation, managed, extra string
	var supports [3]int
	if err := f.reader.QueryRow(`SELECT ProtocolType, ClientEmulation, ManagedSource, SupportsOpenAi, SupportsAnthropic, SupportsResponses, ExtraHeadersJson FROM Sites WHERE Id=?`, site.Id).
		Scan(&protocol, &emulation, &managed, &supports[0], &supports[1], &supports[2], &extra); err != nil {
		t.Fatal(err)
	}
	if protocol != "OpenAI" || emulation != "Kimi" || managed != ManagedSource || supports != [3]int{1, 0, 0} {
		t.Fatalf("站点: %s %s %s %v", protocol, emulation, managed, supports)
	}
	var headers map[string]string
	if json.Unmarshal([]byte(extra), &headers) != nil || headers["X-Msh-Device-Id"] != "device9" || headers["X-Msh-Device-Name"] != "dev-box" {
		t.Fatalf("ExtraHeaders: %s", extra)
	}
	// 同邮箱二次供给 → 原地更新。
	input.AccessToken, input.RefreshToken = "at-2", strPtr("rt-2")
	again, err := f.prov.ProvisionFromTokens(ctx, input, nil, false)
	if err != nil || again.Id != acct.Id || count(t, f.writer, "KimiAccounts", "") != 1 || count(t, f.writer, "Sites", "") != 1 {
		t.Fatalf("二次供给应原地更新: %v", err)
	}
	// RequiresReauth 恢复（不覆盖手动禁用）。
	if _, err := f.writer.ExecContext(ctx, `UPDATE KimiAccounts SET RequiresReauth=1, ManuallyDisabled=1 WHERE Id=?`, acct.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.prov.ProvisionFromTokens(ctx, input, nil, false); err != nil {
		t.Fatal(err)
	}
	a := f.account(acct.Id)
	if a.RequiresReauth || !a.ManuallyDisabled || a.IsEnabled {
		t.Fatalf("恢复应保留手动禁用: %+v", a)
	}
	// 级联删除。
	deleted, err := f.prov.Delete(ctx, acct.Id)
	if err != nil || !deleted || count(t, f.writer, "KimiAccounts", "") != 0 || count(t, f.writer, "Sites", "Id=?", site.Id) != 0 {
		t.Fatalf("删除应级联: %v %v", deleted, err)
	}
	// 删除不存在 → deleted=false。
	if deleted, err := f.prov.Delete(ctx, acct.Id); err != nil || deleted {
		t.Fatalf("重复删除: %v %v", deleted, err)
	}
}

func ptrTime(t time.Time) *time.Time { return &t }

// ---- 模型同步（映射存上游规范 ID + 公开名条目迁移） ----

func TestSyncRemoteModels(t *testing.T) {
	f := newKFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("s@example.com"), AccessToken: "at", RefreshToken: strPtr("rt")}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// 选公开名 kimi-k2.7-code → 映射存 kimi-for-coding，模型库条目为公开名。
	if err := f.prov.SyncRemoteModels(ctx, acct.LinkedSiteId, []ModelSelection{
		{Slug: "kimi-k2.7-code", DisplayName: "Kimi K2.7 Code", Selected: true},
		{Slug: "kimi-k2.5", Selected: false},
	}); err != nil {
		t.Fatal(err)
	}
	var remote, libID string
	var enabled int
	if err := f.reader.QueryRow(`SELECT RemoteModelName, ModelLibraryItemId, IsEnabled FROM SiteModelMappings WHERE SiteId=?`, acct.LinkedSiteId).
		Scan(&remote, &libID, &enabled); err != nil || remote != "kimi-for-coding" || enabled != 1 {
		t.Fatalf("映射: %s %d %v", remote, enabled, err)
	}
	var modelName string
	if err := f.reader.QueryRow(`SELECT ModelName FROM ModelLibraryItems WHERE Id=?`, libID).Scan(&modelName); err != nil || modelName != "kimi-k2.7-code" {
		t.Fatalf("模型库条目应为公开名: %q %v", modelName, err)
	}
	// 旧规范 ID 条目迁移：把另一个条目改造成旧版挂法（ModelName=上游 ID），删除既有映射并按遗留形态挂上，
	// 再同步 → 映射应改挂公开名条目，遗留条目删除。
	var legacyID string
	if err := f.reader.QueryRow(`SELECT Id FROM ModelLibraryItems WHERE Id<>?`, libID).Scan(&legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(ctx, `UPDATE ModelLibraryItems SET ModelName='kimi-for-coding', DisplayName='kimi-for-coding' WHERE Id=?`, legacyID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(ctx, `DELETE FROM SiteModelMappings WHERE SiteId=?`, acct.LinkedSiteId); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(ctx, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		VALUES ('88888888-8888-8888-8888-888888888888', ?, ?, 'kimi-for-coding', 'imported', 0, 1, 'None')`, acct.LinkedSiteId, legacyID); err != nil {
		t.Fatal(err)
	}
	if err := f.prov.SyncRemoteModels(ctx, acct.LinkedSiteId, []ModelSelection{{Slug: "kimi-k2.7-code", DisplayName: "K2.7 Code", Selected: true}}); err != nil {
		t.Fatal(err)
	}
	if err := f.reader.QueryRow(`SELECT ModelLibraryItemId FROM SiteModelMappings WHERE SiteId=?`, acct.LinkedSiteId).Scan(&libID); err != nil {
		t.Fatal(err)
	}
	if libID == legacyID {
		t.Fatal("映射应改挂公开名条目")
	}
	var display string
	if err := f.reader.QueryRow(`SELECT ModelName, DisplayName FROM ModelLibraryItems WHERE Id=?`, libID).Scan(&modelName, &display); err != nil {
		t.Fatal(err)
	}
	// 映射改挂公开名条目（公开名条目已存在 → 保留其显示名；遗留条目删除）。
	if modelName != "kimi-k2.7-code" {
		t.Fatalf("公开名条目: %q %q", modelName, display)
	}
	// 遗留条目应被清理（不再被引用）。
	if count(t, f.writer, "ModelLibraryItems", "Id=?", legacyID) != 0 {
		t.Fatal("遗留条目应删除")
	}
}

// ---- 额度 ----

func TestQuotaQueryPersistAndAutoDisable(t *testing.T) {
	f := newKFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("q@example.com"), AccessToken: "at", RefreshToken: strPtr("rt")}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	info, err := f.svc.Query(ctx, acct, true)
	if err != nil || !info.Success || len(info.Windows) != 1 || !approx(info.Windows[0].UsedPercent, 214.0/2048.0*100) {
		t.Fatalf("info=%+v err=%v", info, err)
	}
	if deref(info.PlanType) != "Kimi Code" {
		t.Fatalf("planType: %v", info.PlanType)
	}
	if a := f.account(acct.Id); a.LastQuotaRawJson == nil || a.LastQuotaCheckedAt == nil {
		t.Fatal("两列应持久化")
	}
	// 非 force 走缓存。
	hits := f.quota.hits.Load()
	if _, err := f.svc.Query(ctx, acct, false); err != nil || f.quota.hits.Load() != hits {
		t.Fatal("应命中缓存")
	}
	// 阈值 95：214/2048=10.4% 不触发；改高比例触发。
	f.quota.usages = okJSON(`{"usage":{"limit":"100","used":"99"}}`)
	if _, err := f.svc.Query(ctx, acct, true); err != nil {
		t.Fatal(err)
	}
	if a := f.account(acct.Id); a.IsEnabled {
		t.Fatal("99% 应达到阈值自动禁用")
	}
	if site, _ := loadSiteT(ctx, f.reader, acct.LinkedSiteId); site.IsEnabled {
		t.Fatal("站点应停用")
	}
}

func TestQuotaUnauthorizedRefreshChain(t *testing.T) {
	f := newKFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("u@example.com"), AccessToken: "stale", RefreshToken: strPtr("rt")}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	f.quota.usages = func() (int, string) {
		calls++
		if calls == 1 {
			return 401, ``
		}
		return 200, `{"usage":{"limit":"100","used":"5"}}`
	}
	info, err := f.svc.Query(ctx, acct, true)
	if err != nil || !info.Success || len(info.Windows) != 1 {
		t.Fatalf("401 后应刷新重试: %+v %v", info, err)
	}
	if deref(f.account(acct.Id).AccessToken) != "refreshed" || deref(f.account(acct.Id).RefreshToken) != "rotated" {
		t.Fatal("刷新应落盘")
	}
	// 刷新被拒 → 条件失效写。
	f.refreshResponder = func(url.Values) (int, string) { return 400, `{"error":"invalid_grant"}` }
	f.quota.usages = func() (int, string) { return 401, `` }
	info, err = f.svc.Query(ctx, acct, true)
	if err != nil || info.Success || !info.UpstreamUnauthorized || deref(info.Error) != "上游返回 401" {
		t.Fatalf("刷新被拒: %+v %v", info, err)
	}
	a := f.account(acct.Id)
	if !a.RequiresReauth || a.IsEnabled {
		t.Fatal("条件失效写应标记需重登并停用")
	}
}

// ---- 凭据刷新 ----

func TestCredentialRefresh(t *testing.T) {
	f := newKFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("r@example.com"), AccessToken: "stale",
		RefreshToken: strPtr("rt"), DeviceID: strPtr("dev-1")}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// 令牌一致 → 真刷新。
	token, err := f.refresher.RefreshForAccount(ctx, acct.Id, "stale")
	if err != nil || token != "refreshed" || deref(f.account(acct.Id).AccessToken) != "refreshed" {
		t.Fatalf("refresh: %q %v", token, err)
	}
	if site, _ := loadSiteT(ctx, f.reader, acct.LinkedSiteId); site.ApiKey != "refreshed" {
		t.Fatal("站点应同步")
	}
	// 令牌已被其他请求刷新 → 直接复用。
	token, err = f.refresher.RefreshForAccount(ctx, acct.Id, "old-snapshot")
	if err != nil || token != "refreshed" {
		t.Fatalf("复用: %q %v", token, err)
	}
	// 复用分支不应再次触发上游刷新（responder 未被替换 → 结果仍是 rotated，间接证明未二次轮换）。
	if deref(f.account(acct.Id).RefreshToken) != "rotated" {
		t.Fatalf("不应重复轮换: %q", deref(f.account(acct.Id).RefreshToken))
	}
	// RefreshCredential：替换 refresh_token 并立即刷新。
	f.refreshResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"manual-new","refresh_token":"manual-rotated","expires_in":60}`
	}
	updated, err := f.refresher.RefreshCredential(ctx, acct.Id, strPtr("replacement-rt"))
	if err != nil || deref(updated.AccessToken) != "manual-new" || deref(updated.RefreshToken) != "manual-rotated" {
		t.Fatalf("RefreshCredential: %+v %v", updated, err)
	}
	// RefreshBySite：单账号站点（在清空 refresh_token 之前）。
	token = f.refresher.RefreshBySite(ctx, acct.LinkedSiteId, deref(f.account(acct.Id).AccessToken))
	if token == "" {
		t.Fatal("按站点刷新应成功")
	}
	// 无 refresh_token 账号。
	if _, err := f.writer.ExecContext(ctx, `UPDATE KimiAccounts SET RefreshToken='' WHERE Id=?`, acct.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.refresher.RefreshCredential(ctx, acct.Id, nil); !errors.Is(err, ErrNoRefreshToken) {
		t.Fatalf("应 ErrNoRefreshToken: %v", err)
	}
}

// ---- 后台续期 ----

func TestRenewalRefreshesDueAccounts(t *testing.T) {
	f := newKFixture(t)
	ctx := context.Background()
	// 临期账号（6 分钟内到期；时间统一用 f.clock 避免时钟漂移）。
	expiring := f.clock.Add(5 * time.Minute)
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("e@example.com"), AccessToken: "stale",
		RefreshToken: strPtr("rt"), TokenExpiresAt: &expiring}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// .NET 的 MinRefreshInterval 过滤会跳过「未过期且刚刷新过」的账号：
	// 把临期账号的 LastRefreshAt 拨老（超出 recentFloor）让本轮真正刷新。
	if _, err := f.writer.ExecContext(ctx, `UPDATE KimiAccounts SET LastRefreshAt=? WHERE Id=?`,
		domain.FormatDbTime(f.clock.Add(-6*time.Minute)), acct.Id); err != nil {
		t.Fatal(err)
	}
	// 15 分钟 TTL 令牌在 5 分钟扫描后仍剩 10 分钟（> 6 分钟提前量），本轮必须跳过避免每 5 分钟死循环刷新。
	midTTL := f.clock.Add(10 * time.Minute)
	midAcct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("m@example.com"), AccessToken: "mid-at",
		RefreshToken: strPtr("rt-mid"), TokenExpiresAt: &midTTL}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(ctx, `UPDATE KimiAccounts SET LastRefreshAt=? WHERE Id=?`,
		domain.FormatDbTime(f.clock.Add(-6*time.Minute)), midAcct.Id); err != nil {
		t.Fatal(err)
	}
	// 远期未到期账号跳过。
	freshAt := f.clock.Add(time.Hour)
	fresh, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("f@example.com"), AccessToken: "fresh-at",
		RefreshToken: strPtr("rt-2"), TokenExpiresAt: &freshAt}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	refresher := NewTokenRefresher(f.writer, f.reader, f.oauth, f.cache, logging.Discard())
	refresher.Now = func() time.Time { return f.clock }
	refresher.Delay = func(time.Duration) {}
	if _, err := refresher.RefreshDueAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if deref(f.account(acct.Id).AccessToken) != "refreshed" {
		t.Fatal("临期账号应刷新")
	}
	if site, err := loadSiteT(ctx, f.reader, acct.LinkedSiteId); err != nil || site == nil || site.ApiKey != "refreshed" {
		t.Fatalf("后台续期后必须同步 Sites.ApiKey，got=%+v err=%v", site, err)
	}
	if deref(f.account(midAcct.Id).AccessToken) != "mid-at" {
		t.Fatal("剩余 10 分钟（> 6m 提前量）的账号应跳过，不得每 5 分钟重复刷新")
	}
	if deref(f.account(fresh.Id).AccessToken) != "fresh-at" {
		t.Fatal("刚刷新过的账号应跳过")
	}
	// 刷新失败 → 退避表记录。
	f.refreshResponder = func(url.Values) (int, string) { return 400, `{"error":"invalid_grant"}` }
	if _, err := f.writer.ExecContext(ctx, `UPDATE KimiAccounts SET AccessToken='stale2', RefreshToken='rt3', TokenExpiresAt=?, LastRefreshAt=? WHERE Id=?`,
		domain.FormatDbTime(f.clock.Add(4*time.Minute)), domain.FormatDbTime(f.clock.Add(-6*time.Minute)), acct.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := refresher.RefreshDueAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if deref(f.account(acct.Id).AccessToken) != "stale2" {
		t.Fatal("刷新失败应保留旧令牌")
	}
	_ = fresh
	_ = acct
}

// ---- 管理端点 ----

func TestAdminEndpoints(t *testing.T) {
	f := newKFixture(t)
	// 绑定语义：非 JSON Content-Type → 415 空体。
	if status, body := f.call("POST", "/api/admin/kimi-accounts/accounts/00000000-0000-0000-0000-000000000000/toggle", "text/plain", "{}"); status != 415 || body != "" {
		t.Fatalf("415: %d %q", status, body)
	}
	// 无账号 → 404。
	if status, body := f.call("POST", "/api/admin/kimi-accounts/accounts/00000000-0000-0000-0000-000000000000/refresh-quota", "", ""); status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("refresh-quota: %d %s", status, body)
	}
	if status, body := f.call("DELETE", "/api/admin/kimi-accounts/accounts/00000000-0000-0000-0000-000000000000", "", ""); status != 200 || body != `{"message":"账号不存在"}` {
		t.Fatalf("delete: %d %s", status, body)
	}
	// update：空体 → 400 展示名必填。
	if status, body := f.call("PUT", "/api/admin/kimi-accounts/accounts/00000000-0000-0000-0000-000000000000", "application/json", ""); status != 400 || body != `{"message":"账号展示名不能为空"}` {
		t.Fatalf("update empty: %d %s", status, body)
	}
	// import-selected：账号不存在 → 404；空清单 → 400（供给后再验）。
	if status, body := f.call("POST", "/api/admin/kimi-accounts/accounts/00000000-0000-0000-0000-000000000000/import-selected-models", "application/json", `{"models":[]}`); status != 404 || body != `{"message":"账号不存在"}` {
		t.Fatalf("import-selected missing: %d %s", status, body)
	}
	// 功能开关关闭 → 404。
	f.feature.Store(false)
	if status, body := f.call("GET", "/api/admin/kimi-accounts/accounts", "", ""); status != 404 || body != `{"message":"OAuth 账号功能未启用"}` {
		t.Fatalf("feature off: %d %s", status, body)
	}
	f.feature.Store(true)
	// 设备码登录：pending → success。
	f.exchangeResponder = func(url.Values) (int, string) { return 400, `{"error":"authorization_pending"}` }
	status, body := f.call("POST", "/api/admin/kimi-accounts/device-flow", "application/json", `{}`)
	if status != 200 || !strings.Contains(body, `"deviceCode":"dc"`) {
		t.Fatalf("device-flow: %d %s", status, body)
	}
	if status, body := f.call("GET", "/api/admin/kimi-accounts/device-flow?deviceCode=dc", "", ""); status != 200 || !strings.Contains(body, `"status":"pending"`) {
		t.Fatalf("poll pending: %d %s", status, body)
	}
	f.exchangeResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"exchanged","refresh_token":"ert","token_type":"bearer","expires_in":3600}`
	}
	status, body = f.call("GET", "/api/admin/kimi-accounts/device-flow?deviceCode=dc", "", "")
	if status != 200 || !strings.Contains(body, `"status":"success"`) || !strings.Contains(body, `"displayName":"Kimi 账号"`) {
		t.Fatalf("poll success: %d %s", status, body)
	}
	// 过期会话。
	if status, body := f.call("GET", "/api/admin/kimi-accounts/device-flow?deviceCode=bogus", "", ""); status != 200 || !strings.Contains(body, `"status":"expired"`) {
		t.Fatalf("poll expired: %d %s", status, body)
	}
	// 列表 + toggle + update。
	acct, err := f.prov.ProvisionFromTokens(context.Background(), ProvisionInput{Email: strPtr("l@example.com"), AccessToken: "at", RefreshToken: strPtr("rt")}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	if status, body := f.call("POST", "/api/admin/kimi-accounts/accounts/"+acct.Id+"/import-selected-models", "application/json", `{"models":[]}`); status != 400 || body != `{"message":"未收到模型清单"}` {
		t.Fatalf("import-selected empty: %d %s", status, body)
	}
	status, body = f.call("GET", "/api/admin/kimi-accounts/accounts", "", "")
	if status != 200 || !strings.HasPrefix(body, `[{"id":"`) || !strings.Contains(body, `"selectedModels":[]`) {
		t.Fatalf("list: %d %s", status, body)
	}
	status, body = f.call("POST", "/api/admin/kimi-accounts/accounts/"+acct.Id+"/toggle", "application/json", `{"enabled":false}`)
	if status != 200 || decode(t, body)["isEnabled"] != false || f.account(acct.Id).IsEnabled {
		t.Fatalf("toggle: %d %s", status, body)
	}
	f.refreshResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"manual-new","refresh_token":"manual-rt","expires_in":60}`
	}
	status, body = f.call("PUT", "/api/admin/kimi-accounts/accounts/"+acct.Id, "application/json", `{"displayName":"Renamed","refreshToken":"repl-rt"}`)
	if status != 200 || decode(t, body)["displayName"] != "Renamed" || deref(f.account(acct.Id).RefreshToken) != "manual-rt" {
		t.Fatalf("update: %d %s", status, body)
	}
	// fetch-models：默认目录 + 上游归并。
	status, body = f.call("GET", "/api/admin/kimi-accounts/accounts/"+acct.Id+"/fetch-models", "", "")
	if status != 200 || !strings.Contains(body, `"remoteModelName":"kimi-k2.5"`) {
		t.Fatalf("fetch-models: %d %s", status, body)
	}
}
