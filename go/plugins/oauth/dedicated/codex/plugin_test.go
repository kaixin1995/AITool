package codex

// 插件装配测试：真实内核 + SQLite，验证生命周期（注册 / 路由挂载 / 后台任务 / 停用摘除）、
// 统一 OAuth 接口与可选能力、总开关语义。

import (
	"context"
	"database/sql"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type pluginFixture struct {
	t   *testing.T
	k   *kernel.Kernel
	p   *Plugin
	db  *sql.DB
	rdb *sql.DB
	ts  *tokenServer
}

func newPluginFixture(t *testing.T) *pluginFixture {
	t.Helper()
	backend, err := sqlite.Open(t.TempDir()+"/plugin.db", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Writer().ExecContext(context.Background(), "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	ts, _ := newTokenServer(t)
	cache := &provCache{}
	p := NewPlugin(PluginDeps{Writer: backend.Writer(), Reader: backend.Reader(), Cache: cache, Logger: logging.Discard()})
	k := kernel.New(kernel.Options{Logger: logging.Discard(), Guard: kernel.PassthroughGuard()})
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	for _, plugin := range []pluginsdk.Plugin{sqlite.NewStoragePlugin(backend), p} {
		if err := k.Register(plugin); err != nil {
			t.Fatal(err)
		}
	}
	if err := k.ActivateAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &pluginFixture{t: t, k: k, p: p, db: backend.Writer(), rdb: backend.Reader(), ts: ts}
}

func (f *pluginFixture) get(path string) (int, string) {
	f.t.Helper()
	rec := httptest.NewRecorder()
	f.k.Router().ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec.Code, rec.Body.String()
}

func (f *pluginFixture) jobInterval(id string) string {
	f.t.Helper()
	for _, st := range f.k.Scheduler().StatusList() {
		if st.Key == PluginID+"/"+id {
			return st.Interval
		}
	}
	return ""
}

func TestPluginKernelIntegration(t *testing.T) {
	f := newPluginFixture(t)
	// 清单与统一接口登记。
	m := f.p.Manifest()
	if m.ID != PluginID || m.Category != pluginsdk.CategoryOAuth || !m.DefaultEnabled || !m.HasCapability(pluginsdk.CapBackgroundJobs) {
		t.Fatalf("manifest: %+v", m)
	}
	if len(f.k.Pipeline().OAuthProviders) != 1 || f.k.Pipeline().OAuthProviders[0].VendorKey() != "codex" {
		t.Fatal("应登记 1 个 OAuth 提供方 codex")
	}
	if svc, ok := f.k.Services().Resolve(ServiceName); !ok || svc != any(f.p) {
		t.Fatal("ServiceBus 应暴露 *Plugin")
	}
	// 后台任务：5 分钟续期 + 2 分钟冷却恢复。
	if got := f.jobInterval("token-refresh"); got != RenewalScanInterval.String() {
		t.Fatalf("token-refresh 间隔 %q", got)
	}
	if got := f.jobInterval("cooldown-recovery"); got != CooldownRecoveryInterval.String() {
		t.Fatalf("cooldown-recovery 间隔 %q", got)
	}
	// 两个前缀都挂上；关闭总开关 → 404 文案。
	for _, prefix := range []string{"/api/admin/oauth", "/api/admin/codex"} {
		status, body := f.get(prefix + "/accounts")
		if status != http.StatusOK || body != "[]" {
			t.Fatalf("%s/accounts → %d %s", prefix, status, body)
		}
	}
	// 插件前缀下的未匹配路径走内核兜底（非 chi 默认文本 404）。
	status, body := f.get("/api/admin/oauth/accounts/abc/quota-periods")
	if status != http.StatusNotFound || !strings.Contains(body, `"errorCode":"not_found"`) {
		t.Fatalf("未匹配路径应内核 JSON 404: %d %s", status, body)
	}
	// 停用：路由与任务整体摘除。
	if err := f.k.Deactivate(PluginID); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.get("/api/admin/oauth/accounts"); status != http.StatusNotFound {
		t.Fatalf("停用后路由应 404: %d", status)
	}
	if f.jobInterval("token-refresh") != "" || f.jobInterval("cooldown-recovery") != "" {
		t.Fatal("停用后任务应移除")
	}
	if len(f.k.Pipeline().OAuthProviders) != 0 {
		t.Fatal("停用后应摘除 OAuth 提供方")
	}
	// 重新激活：路由恢复。
	if err := f.k.Activate(context.Background(), PluginID); err != nil {
		t.Fatal(err)
	}
	if status, _ := f.get("/api/admin/oauth/accounts"); status != http.StatusOK {
		t.Fatalf("重新激活后路由应恢复: %d", status)
	}
}

func TestPluginOAuthProviderInterface(t *testing.T) {
	f := newPluginFixture(t)
	ctx := context.Background()
	models := newJSONServer(t, http.StatusOK, `{"models":[{"slug":"gpt-a","display_name":"A"}]}`, nil)
	usage := newJSONServer(t, http.StatusOK, usageBody, nil)
	f.p.ModelFetcher().Endpoint = models.URL
	f.p.Quota().Endpoint = usage.URL + "/wham/usage"
	f.p.ResetCredits().QueryEndpoint = newJSONServer(t, http.StatusOK, `{"available_count":2,"credits":[]}`, nil).URL

	if f.p.AuthFlowKind() != pluginsdk.FlowPkceCallback || f.p.DisplayName() != "Codex" {
		t.Fatal("厂商元信息错误")
	}
	// Login / CompleteLogin。
	login, err := f.p.Login(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, _ := login.(map[string]any)["state"].(string)
	if state == "" || !strings.Contains(login.(map[string]any)["url"].(string), "state="+state) {
		t.Fatalf("Login: %+v", login)
	}
	if _, err := f.p.CompleteLogin(ctx, nil, map[string]any{"code": "c"}); err == nil {
		t.Fatal("缺 state 应报错")
	}
	f.ts.body = `{"access_token":"at-login","refresh_token":"rt-login","id_token":"` + loginJWT("ws-1", "u@example.com", "plus", "u-1") + `","expires_in":3600}`
	summary, err := f.p.CompleteLogin(ctx, nil, map[string]any{"state": state, "code": "c", "displayName": "Named"})
	if err != nil {
		t.Fatal(err)
	}
	acctID := summary.(accountSummary).ID
	if acctID == "" || summary.(accountSummary).DisplayName != "Named" || derefPtr(summary.(accountSummary).Email) != "u@example.com" {
		t.Fatalf("CompleteLogin: %+v", summary)
	}
	account := map[string]any{"id": acctID, "accessToken": "at-login"}
	// Refresh（刷新器按账号互斥，上游返回新 token）。
	f.ts.body = `{"access_token":"fresh","expires_in":3600}`
	refreshed, err := f.p.Refresh(ctx, nil, account)
	if err != nil || refreshed["accessToken"] != "fresh" {
		t.Fatalf("Refresh: %v %v", refreshed, err)
	}
	// FetchModels / FetchQuota / SelectDisablePercent。
	slugs, err := f.p.FetchModels(ctx, nil, account)
	if err != nil || len(slugs) != 1 || slugs[0] != "gpt-a" {
		t.Fatalf("FetchModels: %v %v", slugs, err)
	}
	windows, err := f.p.FetchQuota(ctx, nil, account)
	if err != nil || len(windows) != 2 || windows[0].Key != "five-hour" || windows[0].UsedPercent != 42.5 || windows[1].Key != "weekly" {
		t.Fatalf("FetchQuota: %+v %v", windows, err)
	}
	if got := f.p.SelectDisablePercent(windows); got != 42.5 {
		t.Fatalf("SelectDisablePercent: %v", got)
	}
	// 冷却能力。
	if _, cooling := f.p.CooldownUntil(ctx, nil, account); cooling {
		t.Fatal("初始不应冷却")
	}
	until := time.Now().Add(time.Hour)
	if err := f.p.ApplyCooldown(ctx, nil, account, until); err != nil {
		t.Fatal(err)
	}
	if got, cooling := f.p.CooldownUntil(ctx, nil, account); !cooling || got.Sub(until).Abs() > time.Minute {
		t.Fatalf("冷却到期时刻: %v %v", got, cooling)
	}
	// 重置额度 credits。
	info, err := f.p.ResetCreditsInfo(ctx, nil, account)
	if err != nil {
		t.Fatal(err)
	}
	if info.(resetCreditsDTO).AvailableCount != 2 {
		t.Fatalf("ResetCreditsInfo: %+v", info)
	}
	f.p.ResetCredits().ConsumeEndpoint = newJSONServer(t, http.StatusInternalServerError, `nope`, nil).URL
	if err := f.p.ConsumeResetCredit(ctx, nil, account); err == nil {
		t.Fatal("上游失败应报错")
	}
	// 历史周期。
	history, err := f.p.FetchQuotaHistory(ctx, nil, account, time.Time{}.AddDate(1, 0, 0))
	if err != nil {
		t.Fatal(err)
	}
	if got := history.([]quotaPeriodDTO); len(got) != 0 {
		t.Fatalf("无观测应为空: %+v", got)
	}
	// 缺 id。
	if _, err := f.p.Refresh(ctx, nil, map[string]any{}); err == nil {
		t.Fatal("缺 id 应报错")
	}
}

func TestPluginFeatureToggle(t *testing.T) {
	f := newPluginFixture(t)
	ctx := context.Background()
	acct := mustProvision(&provFixture{t: t, writer: f.db, reader: f.rdb, p: f.p.Provisioner()},
		provInput(sp("ws-t"), sp("t@example.com"), sp("plus"), "at-t"))
	// 开关关闭：端点 404。
	if _, err := f.db.ExecContext(ctx, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=0 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	if status, body := f.get("/api/admin/oauth/accounts"); status != http.StatusNotFound || !strings.Contains(body, "OAuth 账号功能未启用") {
		t.Fatalf("关闭后应 404: %d %s", status, body)
	}
	// ApplyFeatureToggle(false)：账号与站点停用并打 DisabledByFeatureToggle。
	if err := f.p.ApplyFeatureToggle(ctx, false); err != nil {
		t.Fatal(err)
	}
	row, err := loadAccountById(ctx, f.rdb, acct.Id)
	if err != nil || row.IsEnabled || !row.DisabledByFeatureToggle {
		t.Fatalf("关闭开关应停用账号: %+v %v", row, err)
	}
	// 重开：设置行先落 1（对齐 SystemRuntimeSettingsService.UpdateAsync 先写设置再通知提供方），
	// 恢复启用要过 StateWriter 的资格校验。
	if _, err := f.db.ExecContext(ctx, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	if err := f.p.ApplyFeatureToggle(ctx, true); err != nil {
		t.Fatal(err)
	}
	row, err = loadAccountById(ctx, f.rdb, acct.Id)
	if err != nil || !row.IsEnabled || row.DisabledByFeatureToggle {
		t.Fatalf("重开开关应恢复账号: %+v %v", row, err)
	}
}
