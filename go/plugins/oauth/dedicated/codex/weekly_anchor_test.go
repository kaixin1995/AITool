package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

type stubAnchorExecutor struct {
	mu       sync.Mutex
	requests []AnchorSessionRequest
	fn       func(req AnchorSessionRequest, callIndex int) AnchorSessionResponse
}

func (e *stubAnchorExecutor) ExecuteAnchorSession(_ context.Context, req AnchorSessionRequest) AnchorSessionResponse {
	e.mu.Lock()
	idx := len(e.requests)
	e.requests = append(e.requests, req)
	fn := e.fn
	e.mu.Unlock()
	if fn != nil {
		return fn(req, idx)
	}
	return AnchorSessionResponse{
		Success:      true,
		StatusCode:   http.StatusOK,
		InputTokens:  12,
		OutputTokens: 2,
	}
}

func (e *stubAnchorExecutor) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.requests)
}

func (e *stubAnchorExecutor) all() []AnchorSessionRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]AnchorSessionRequest(nil), e.requests...)
}

type anchorFixture struct {
	f        *credFixture
	clock    *time.Time
	clockMu  sync.Mutex
	quota    *QuotaService
	anchor   *WeeklyAnchorService
	executor *stubAnchorExecutor
	quotaFn  func() (int, string)
	quotaHit atomic.Int32
}

func newAnchorFixture(t *testing.T) *anchorFixture {
	t.Helper()
	f := newCredFixture(t)
	f.exec(t, `UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1, CodexWeeklyAnchorEnabled=1, CodexAutoDisableThresholdPercent=95, CodexInspectionIntervalSeconds=1800 WHERE Id=1`)

	now := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	af := &anchorFixture{
		f:        f,
		clock:    &now,
		executor: &stubAnchorExecutor{},
	}
	nowFn := func() time.Time {
		af.clockMu.Lock()
		defer af.clockMu.Unlock()
		return *af.clock
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		af.quotaHit.Add(1)
		w.Header().Set("Content-Type", "application/json")
		status, body := http.StatusOK, ""
		if af.quotaFn != nil {
			status, body = af.quotaFn()
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)

	oauth, _ := newRefreshStub(t, http.StatusOK, `{"access_token":"fresh","expires_in":3600}`)
	refresher := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: nowFn}
	invalidator := &oauthcore.InvalidationService{Writer: f.writer}
	state := oauthcore.NewStateWriter(f.writer, f.reader)
	quota := NewQuotaService(f.writer, f.reader, nil, refresher, invalidator, state, nil)
	quota.Endpoint = srv.URL
	quota.HTTP = srv.Client()
	quota.Now = nowFn

	anchor := NewWeeklyAnchorService(f.writer, f.reader, quota, nil, nil, af.executor, nil, nil, nil, nil)
	anchor.Now = nowFn
	af.quota = quota
	af.anchor = anchor
	return af
}

func (af *anchorFixture) setNow(t time.Time) {
	af.clockMu.Lock()
	*af.clock = t.UTC()
	af.clockMu.Unlock()
}

func (af *anchorFixture) getNow() time.Time {
	af.clockMu.Lock()
	defer af.clockMu.Unlock()
	return *af.clock
}

func makeWeeklyUsageJSON(fiveHourPct, weeklyPct float64, fiveHourReset, weeklyReset time.Time) string {
	return fmt.Sprintf(
		`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":%g,"limit_window_seconds":18000,"reset_at":%d},"secondary_window":{"used_percent":%g,"limit_window_seconds":604800,"reset_at":%d}}}`,
		fiveHourPct, fiveHourReset.Unix(), weeklyPct, weeklyReset.Unix(),
	)
}

func TestWeeklyAnchorScheduledResetDueAndAutoRecovery(t *testing.T) {
	ctx := context.Background()
	af := newAnchorFixture(t)
	now := af.getNow()

	// 账号此前因周额度耗尽被自动禁用，原定重置时间就是当前 now（刚到期）。
	af.f.seedSite(t, credSiteID, "at-1", false)
	af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
	oldQuota := makeWeeklyUsageJSON(0, 98, now.Add(3*time.Hour), now)
	af.f.exec(t, `UPDATE CodexAccounts SET IsEnabled=0, LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=?`,
		oldQuota, domain.FormatDbTime(now.Add(-20*time.Minute)), credAccID)

	// 到期后上游返回新的未激活周窗口（0%，重置时间为 now + 7 天）。
	newReset := now.Add(7 * 24 * time.Hour)
	af.quotaFn = func() (int, string) {
		return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)
	}

	if err := af.anchor.WatchTick(ctx); err != nil {
		t.Fatalf("WatchTick: %v", err)
	}
	if af.executor.count() != 1 {
		t.Fatalf("应触发 1 次简短会话, got %d", af.executor.count())
	}

	acct, err := loadAccountById(ctx, af.f.reader, credAccID)
	if err != nil || acct == nil {
		t.Fatalf("loadAccountById: %v", err)
	}
	if !acct.IsEnabled {
		t.Fatal("额度耗尽自动禁用账号在周额度到期重置后应自动恢复启用")
	}
	if acct.AnchoredWeeklyResetAt == nil || !acct.AnchoredWeeklyResetAt.Time.UTC().Equal(newReset) {
		t.Fatalf("AnchoredWeeklyResetAt 错误: got %v want %v", acct.AnchoredWeeklyResetAt, newReset)
	}
	if acct.LastWeeklyAnchorAt == nil || !acct.LastWeeklyAnchorAt.Time.UTC().Equal(now) {
		t.Fatalf("LastWeeklyAnchorAt 错误: got %v want %v", acct.LastWeeklyAnchorAt, now)
	}
	if acct.LastWeeklyAnchorError != nil {
		t.Fatalf("成功后错误应清空: %v", *acct.LastWeeklyAnchorError)
	}

	// 验证写入了 source='codex-weekly-anchor' 的用量日志。
	var logCount int
	if err := af.f.reader.QueryRow(`SELECT COUNT(*) FROM ProxyUsageLogs WHERE TargetSiteId=? AND Source='codex-weekly-anchor' AND Status='success'`, credSiteID).Scan(&logCount); err != nil || logCount != 1 {
		t.Fatalf("应写入 1 条锚定用量日志, got %d err=%v", logCount, err)
	}

	// 刚锚定 1 分钟后再次心跳：即使 used_percent 依然是 0% 且 reset 仍贴近 now+7d，也绝不重复触发！
	af.setNow(now.Add(time.Minute))
	if err := af.anchor.WatchTick(ctx); err != nil {
		t.Fatalf("second WatchTick: %v", err)
	}
	if af.executor.count() != 1 {
		t.Fatalf("已锚定周期内不应重复发简短会话, got %d", af.executor.count())
	}
}

func TestWeeklyAnchorSuddenOfficialResetTriggersAgainViaHook(t *testing.T) {
	ctx := context.Background()
	af := newAnchorFixture(t)
	now := af.getNow()

	af.f.seedSite(t, credSiteID, "at-1", true)
	af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)

	// 账号在 2 天前已经锚定过，原定重置时间是 now + 5 天。
	oldAnchored := now.Add(5 * 24 * time.Hour)
	af.f.exec(t, `UPDATE CodexAccounts SET AnchoredWeeklyResetAt=?, LastWeeklyAnchorAt=? WHERE Id=?`,
		domain.FormatDbTime(oldAnchored), domain.FormatDbTime(now.Add(-48*time.Hour)), credAccID)

	// 绑定异步持久化回调并启动后台 worker（验证无 QuotaService 锁重入死锁）。
	af.quota.OnQuotaPersisted = af.anchor.NotifyQuotaObserved
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	af.anchor.Start(wctx)
	defer af.anchor.Stop()

	// 官方突然在今日提前重置：新周期 0%，reset_at 跳变为 now + 7 天（偏离原锚点 2 天）。
	suddenNewReset := now.Add(7 * 24 * time.Hour)
	af.quotaFn = func() (int, string) {
		return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), suddenNewReset)
	}

	if _, err := af.quota.Query(ctx, credAccID, true); err != nil {
		t.Fatalf("Query: %v", err)
	}

	// 等待异步 worker 完成锚定。
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		acct, _ := loadAccountById(ctx, af.f.reader, credAccID)
		if acct != nil && acct.AnchoredWeeklyResetAt != nil && acct.AnchoredWeeklyResetAt.Time.UTC().Equal(suddenNewReset) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}

	if af.executor.count() != 1 {
		t.Fatalf("官方突然刷新后应通过异步钩子触发 1 次锚定会话, got %d", af.executor.count())
	}
	acct, err := loadAccountById(ctx, af.f.reader, credAccID)
	if err != nil || acct == nil || acct.AnchoredWeeklyResetAt == nil || !acct.AnchoredWeeklyResetAt.Time.UTC().Equal(suddenNewReset) {
		t.Fatalf("未更新到新的官方刷新锚点: %+v", acct)
	}
}

func TestWeeklyAnchorModesAndGuards(t *testing.T) {
	ctx := context.Background()
	af := newAnchorFixture(t)
	now := af.getNow()
	newReset := now.Add(7 * 24 * time.Hour)
	af.quotaFn = func() (int, string) {
		return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)
	}

	// 准备 3 个账号：
	// 1) acc1: 全局关 + 单号强制开(1) → 应触发
	// 2) acc2: 全局开 + 单号强制关(2) → 跳过
	// 3) acc3: 全局开 + 手动禁用 → 跳过
	const site2 = "22222222-2222-2222-2222-222222222222"
	const site3 = "33333333-3333-3333-3333-333333333333"
	const acc3 = "44444444-4444-4444-4444-444444444444"

	af.f.seedSite(t, credSiteID, "at-1", true)
	af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
	af.f.exec(t, `UPDATE CodexAccounts SET WeeklyAnchorMode=1 WHERE Id=?`, credAccID)

	af.f.seedSite(t, site2, "at-2", true)
	af.f.exec(t, `INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth,
		DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, AccessToken, RefreshToken, CreatedAt, WeeklyAnchorMode)
		VALUES (?, 'acc2', 0, ?, 1, 0, 0, 0, 0, 'at-2', 'rt-2', ?, 2)`, credAccID2, site2, domain.FormatDbTime(now))

	af.f.seedSite(t, site3, "at-3", false)
	af.f.exec(t, `INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth,
		DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, AccessToken, RefreshToken, CreatedAt, WeeklyAnchorMode)
		VALUES (?, 'acc3', 0, ?, 0, 0, 0, 1, 0, 'at-3', 'rt-3', ?, 1)`, acc3, site3, domain.FormatDbTime(now))

	// 阶段 1：关闭全局开关，仅有单号强制开且非手动禁用的 acc1 触发。
	af.f.exec(t, `UPDATE SystemRuntimeSettings SET CodexWeeklyAnchorEnabled=0 WHERE Id=1`)
	if err := af.anchor.WatchTick(ctx); err != nil {
		t.Fatalf("WatchTick phase1: %v", err)
	}
	if af.executor.count() != 1 {
		t.Fatalf("全局关时仅单号强制开的 acc1 应触发, got %d", af.executor.count())
	}
	if af.executor.all()[0].Target.AccountIdentity.AccountID != credAccID {
		t.Fatalf("触发了错误账号: %+v", af.executor.all()[0].Target.AccountIdentity)
	}

	// 阶段 2：开启全局开关，acc2（单号关）与 acc3（手动禁用）依然全部跳过。
	af.f.exec(t, `UPDATE SystemRuntimeSettings SET CodexWeeklyAnchorEnabled=1 WHERE Id=1`)
	if err := af.anchor.WatchTick(ctx); err != nil {
		t.Fatalf("WatchTick phase2: %v", err)
	}
	if af.executor.count() != 1 {
		t.Fatalf("单号强制关与手动禁用账号不应触发, got %d", af.executor.count())
	}
}

func TestWeeklyAnchorAbsorbsExistingUsageAndFallbackModelAndReasoningRetry(t *testing.T) {
	ctx := context.Background()

	t.Run("新周期起点附近已有用户成功调用则直接吸收锚点不发会话", func(t *testing.T) {
		af := newAnchorFixture(t)
		now := af.getNow()
		newReset := now.Add(7 * 24 * time.Hour)
		af.f.seedSite(t, credSiteID, "at-1", true)
		af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
		// 模拟用户 30 秒前刚成功发起过一次真实代理请求。
		seedUsage(t, af.f, credSiteID, "gpt-6-luna", now.Add(-30*time.Second), 50, 0, 10, 60, "success")

		info := windowInfo("weekly", 0, newReset, weeklySeconds)
		acct, anchored, err := af.anchor.AnchorIfNeeded(ctx, credAccID, info, now, false)
		if err != nil {
			t.Fatalf("AnchorIfNeeded: %v", err)
		}
		if anchored || af.executor.count() != 0 {
			t.Fatalf("已有近期真实成功调用不应重发会话: anchored=%v calls=%d", anchored, af.executor.count())
		}
		if acct.AnchoredWeeklyResetAt == nil || !acct.AnchoredWeeklyResetAt.Time.UTC().Equal(newReset) {
			t.Fatalf("应直接吸收 AnchoredWeeklyResetAt: %+v", acct.AnchoredWeeklyResetAt)
		}
	})

	t.Run("无模型映射时自动回退目录轻量模型且 reasoning 400 自动降级重试", func(t *testing.T) {
		af := newAnchorFixture(t)
		now := af.getNow()
		newReset := now.Add(7 * 24 * time.Hour)
		af.f.seedSite(t, credSiteID, "at-1", true)
		af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
		af.f.exec(t, `UPDATE CodexAccounts SET PlanType='plus' WHERE Id=?`, credAccID)

		af.quotaFn = func() (int, string) {
			return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)
		}
		af.executor.fn = func(req AnchorSessionRequest, callIndex int) AnchorSessionResponse {
			var body map[string]any
			_ = json.Unmarshal(req.RawBody, &body)
			if callIndex == 0 {
				if _, has := body["reasoning"]; !has {
					t.Errorf("首次请求应携带低思考 reasoning 字段")
				}
				return AnchorSessionResponse{Success: false, StatusCode: http.StatusBadRequest, ErrorMessage: "reasoning unsupported"}
			}
			if _, has := body["reasoning"]; has {
				t.Errorf("400 降级重试时不应再携带 reasoning 字段")
			}
			return AnchorSessionResponse{Success: true, StatusCode: http.StatusOK, InputTokens: 8, OutputTokens: 1}
		}

		info := windowInfo("weekly", 0, newReset, weeklySeconds)
		acct, anchored, err := af.anchor.AnchorIfNeeded(ctx, credAccID, info, now, false)
		if err != nil || !anchored {
			t.Fatalf("应降级成功: anchored=%v err=%v", anchored, err)
		}
		reqs := af.executor.all()
		if len(reqs) != 2 {
			t.Fatalf("应执行 2 次请求（首次 400 + 降级成功）, got %d", len(reqs))
		}
		if strings.Contains(strings.ToLower(reqs[0].Target.SiteModelName), "image") ||
			strings.Contains(strings.ToLower(reqs[0].Target.SiteModelName), "auto-review") {
			t.Fatalf("不应选择图片或审查模型: %s", reqs[0].Target.SiteModelName)
		}
		if reqs[0].Target.AccountIdentity == nil || reqs[0].Target.AccountIdentity.AccountID != credAccID {
			t.Fatalf("必须携带账号网络身份以遵守出口隔离策略: %+v", reqs[0].Target.AccountIdentity)
		}
		if acct.LastWeeklyAnchorError != nil || acct.AnchoredWeeklyResetAt == nil {
			t.Fatalf("落盘状态异常: %+v", acct)
		}
	})
}

func TestAdminAPIWeeklyAnchorModeAndManualTrigger(t *testing.T) {
	f := newAdminFixture(t)
	f.exec(`UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1`)
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	newReset := now.Add(7 * 24 * time.Hour)

	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)))
	}))
	t.Cleanup(quotaSrv.Close)

	f.api.d.Quota.Endpoint = quotaSrv.URL
	f.api.d.Quota.HTTP = quotaSrv.Client()
	f.api.d.Quota.Now = func() time.Time { return now }

	execStub := &stubAnchorExecutor{}
	anchorSvc := NewWeeklyAnchorService(f.writer, f.reader, f.api.d.Quota, nil, nil, execStub, nil, nil, nil, nil)
	anchorSvc.Now = func() time.Time { return now }
	f.api.d.WeeklyAnchor = anchorSvc

	siteID := newGUIDD()
	acctID := newGUIDD()
	f.exec(`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
		SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt, ManagedSource)
		VALUES (?, 'Codex', 'https://chatgpt.com/backend-api/codex', 'versioned-base', 'at-1', 'OpenAI', 'CodexCli', 1, 0, 0, 1, ?, 'Codex')`,
		siteID, domain.FormatDbTime(now))
	f.exec(`INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth,
		DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, AccessToken, RefreshToken, CreatedAt, WeeklyAnchorMode)
		VALUES (?, 'Codex-A', 0, ?, 1, 0, 0, 0, 0, 'at-1', 'rt-1', ?, 0)`,
		acctID, siteID, domain.FormatDbTime(now))

	// 非法模式 → 400
	status, _ := f.call("PUT", "/api/admin/oauth/accounts/"+acctID, "application/json", `{"displayName":"Codex-A","weeklyAnchorMode":9}`)
	if status != http.StatusBadRequest {
		t.Fatalf("非法 weeklyAnchorMode 应 400, got %d", status)
	}

	// 合法模式更新 → 200 并回显 weeklyAnchorMode=1
	status, body := f.call("PUT", "/api/admin/oauth/accounts/"+acctID, "application/json", `{"displayName":"Codex-A","weeklyAnchorMode":1}`)
	if status != http.StatusOK {
		t.Fatalf("更新 weeklyAnchorMode 失败: %d %s", status, body)
	}
	m := decodeBody(t, body)
	if int(m["weeklyAnchorMode"].(float64)) != 1 {
		t.Fatalf("weeklyAnchorMode 未回显为 1: %s", body)
	}

	// 手动立即触发固定 → 200，执行一次会话并返回 anchoredWeeklyResetAt / lastWeeklyAnchorAt
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acctID+"/anchor-weekly", "", "")
	if status != http.StatusOK {
		t.Fatalf("anchor-weekly 失败: %d %s", status, body)
	}
	if execStub.count() != 1 {
		t.Fatalf("手动触发应执行 1 次简短会话, got %d", execStub.count())
	}
	m = decodeBody(t, body)
	if m["anchoredWeeklyResetAt"] == nil || m["lastWeeklyAnchorAt"] == nil {
		t.Fatalf("手动锚定响应缺少时间字段: %s", body)
	}
}

func makeFiveHourOnlyUsageJSON(fiveHourPct float64, fiveHourReset time.Time) string {
	return fmt.Sprintf(
		`{"plan_type":"plus","rate_limit":{"primary_window":{"used_percent":%g,"limit_window_seconds":18000,"reset_at":%d}}}`,
		fiveHourPct, fiveHourReset.Unix(),
	)
}

func TestWeeklyAnchorExpiredResetPollCooldownAndCleanup(t *testing.T) {
	ctx := context.Background()

	t.Run("上游重置延迟返回过期reset_at时触发5分钟轮询冷却且不污染错误字段", func(t *testing.T) {
		af := newAnchorFixture(t)
		t0 := af.getNow()

		af.f.seedSite(t, credSiteID, "at-1", true)
		af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
		// 本地缓存显示原定周重置时间已到（等于 t0）。
		staleQuota := makeWeeklyUsageJSON(10, 80, t0.Add(3*time.Hour), t0)
		af.f.exec(t, `UPDATE CodexAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=?`,
			staleQuota, domain.FormatDbTime(t0.Add(-15*time.Minute)), credAccID)

		// 上游重置延迟：返回 Success=true 但 reset_at 仍停留在 t0（<= now）。
		rolled := false
		af.quotaFn = func() (int, string) {
			cur := af.getNow()
			if !rolled {
				return http.StatusOK, makeWeeklyUsageJSON(10, 80, cur.Add(3*time.Hour), t0)
			}
			return http.StatusOK, makeWeeklyUsageJSON(0, 0, cur.Add(5*time.Hour), cur.Add(7*24*time.Hour))
		}

		// t0：首次到期穿透查询，因 reset_at 未滚动跳过锚定并进入 5 分钟冷却。
		if err := af.anchor.WatchTick(ctx); err != nil {
			t.Fatalf("WatchTick t0: %v", err)
		}
		if af.quotaHit.Load() != 1 || af.executor.count() != 0 {
			t.Fatalf("t0 应仅查 1 次额度且不发会话: quotaHit=%d exec=%d", af.quotaHit.Load(), af.executor.count())
		}
		acct, err := loadAccountById(ctx, af.f.reader, credAccID)
		if err != nil || acct == nil || acct.LastWeeklyAnchorError != nil {
			t.Fatalf("延迟轮询冷却不应污染 LastWeeklyAnchorError: acct=%+v err=%v", acct, err)
		}

		// t0+1m ~ t0+4m：冷却期内每分钟心跳都不得穿透上游。
		for _, m := range []time.Duration{1, 2, 3, 4} {
			af.setNow(t0.Add(m * time.Minute))
			if err := af.anchor.WatchTick(ctx); err != nil {
				t.Fatalf("WatchTick +%dm: %v", m, err)
			}
		}
		if af.quotaHit.Load() != 1 {
			t.Fatalf("5 分钟冷却期内不应高频穿透打上游: got quotaHit=%d want 1", af.quotaHit.Load())
		}

		// t0+5m：冷却到期且上游已滚动至新窗口，重新刷新并完成锚定。
		rolled = true
		t5 := t0.Add(5 * time.Minute)
		af.setNow(t5)
		if err := af.anchor.WatchTick(ctx); err != nil {
			t.Fatalf("WatchTick +5m: %v", err)
		}
		if af.executor.count() != 1 {
			t.Fatalf("冷却到期且上游滚动后应完成 1 次锚定会话: got %d", af.executor.count())
		}
		// 1（t0）+ 1（t0+5m 刷新）+ 1（锚定后二次查询锁定时间）= 3
		if af.quotaHit.Load() != 3 {
			t.Fatalf("预期总查额度 3 次: got %d", af.quotaHit.Load())
		}
		wantReset := t5.Add(7 * 24 * time.Hour)
		acct, _ = loadAccountById(ctx, af.f.reader, credAccID)
		if acct == nil || acct.AnchoredWeeklyResetAt == nil || !acct.AnchoredWeeklyResetAt.Time.UTC().Equal(wantReset) {
			t.Fatalf("滚动后应更新 AnchoredWeeklyResetAt=%v, got %+v", wantReset, acct)
		}
	})

	t.Run("上游不再含周窗口时自动清理过期AnchoredWeeklyResetAt并冷却不反复刷上游", func(t *testing.T) {
		af := newAnchorFixture(t)
		t0 := af.getNow()

		af.f.seedSite(t, credSiteID, "at-1", true)
		af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
		// 无缓存快照，但库内保留了已过期的 AnchoredWeeklyResetAt。
		af.f.exec(t, `UPDATE CodexAccounts SET AnchoredWeeklyResetAt=? WHERE Id=?`,
			domain.FormatDbTime(t0.Add(-2*time.Minute)), credAccID)

		// 上游返回仅含 5 小时窗口的响应（无 weekly 窗口）。
		af.quotaFn = func() (int, string) {
			cur := af.getNow()
			return http.StatusOK, makeFiveHourOnlyUsageJSON(15, cur.Add(4*time.Hour))
		}

		if err := af.anchor.WatchTick(ctx); err != nil {
			t.Fatalf("WatchTick t0: %v", err)
		}
		if af.quotaHit.Load() != 1 || af.executor.count() != 0 {
			t.Fatalf("首次触发应查 1 次额度且不发会话: quotaHit=%d exec=%d", af.quotaHit.Load(), af.executor.count())
		}
		acct, err := loadAccountById(ctx, af.f.reader, credAccID)
		if err != nil || acct == nil {
			t.Fatalf("loadAccountById: %v", err)
		}
		if acct.AnchoredWeeklyResetAt != nil {
			t.Fatalf("上游无周窗口时应清理已过期失效的 AnchoredWeeklyResetAt, got %v", acct.AnchoredWeeklyResetAt)
		}
		if acct.LastWeeklyAnchorError != nil {
			t.Fatalf("清理过期锚点不应写入错误字段: %s", *acct.LastWeeklyAnchorError)
		}

		// 冷却期内（+1m, +2m）及冷却结束后（+6m, +10m，未到 30m fallbackPoll）均不得再穿透打上游。
		for _, m := range []time.Duration{1, 2, 6, 10} {
			af.setNow(t0.Add(m * time.Minute))
			if err := af.anchor.WatchTick(ctx); err != nil {
				t.Fatalf("WatchTick +%dm: %v", m, err)
			}
		}
		if af.quotaHit.Load() != 1 {
			t.Fatalf("无周窗口清理并冷却后不应反复穿透打上游: got quotaHit=%d want 1", af.quotaHit.Load())
		}
	})

	t.Run("有效缓存快照已明确无周窗口时不再回退过期AnchoredWeeklyResetAt", func(t *testing.T) {
		af := newAnchorFixture(t)
		t0 := af.getNow()

		af.f.seedSite(t, credSiteID, "at-1", true)
		af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
		// 已有 5 分钟前的有效快照（仅含 5 小时窗口），同时库内仍有旧的过期 AnchoredWeeklyResetAt。
		fiveHourOnly := makeFiveHourOnlyUsageJSON(20, t0.Add(4*time.Hour))
		af.f.exec(t, `UPDATE CodexAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=?, AnchoredWeeklyResetAt=? WHERE Id=?`,
			fiveHourOnly, domain.FormatDbTime(t0.Add(-5*time.Minute)), domain.FormatDbTime(t0.Add(-1*time.Hour)), credAccID)

		if err := af.anchor.WatchTick(ctx); err != nil {
			t.Fatalf("WatchTick: %v", err)
		}
		if af.quotaHit.Load() != 0 {
			t.Fatalf("有效缓存明确无周窗口时不应回退过期锚点触发分支 A: got quotaHit=%d", af.quotaHit.Load())
		}
	})
}

func TestWeeklyAnchorSiteEgressProxyUrlPropagation(t *testing.T) {
	ctx := context.Background()
	af := newAnchorFixture(t)
	now := af.getNow()
	newReset := now.Add(7 * 24 * time.Hour)

	const siteProxy = "profile:aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	af.f.seedSite(t, credSiteID, "at-1", true)
	af.f.exec(t, `UPDATE Sites SET EgressProxyUrl=? WHERE Id=?`, siteProxy, credSiteID)
	af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)

	site, err := loadSiteById(ctx, af.f.reader, credSiteID)
	if err != nil || site == nil {
		t.Fatalf("loadSiteById: site=%v err=%v", site, err)
	}
	if site.EgressProxyUrl == nil || *site.EgressProxyUrl != siteProxy {
		t.Fatalf("loadSiteById 未读取 Sites.EgressProxyUrl: got %v want %q", site.EgressProxyUrl, siteProxy)
	}

	af.quotaFn = func() (int, string) {
		return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)
	}

	// 1) 无映射目录回退路径：RouteTarget 应继承站点级 EgressProxyUrl。
	info := windowInfo("weekly", 0, newReset, weeklySeconds)
	if _, anchored, err := af.anchor.AnchorIfNeeded(ctx, credAccID, info, now, false); err != nil || !anchored {
		t.Fatalf("AnchorIfNeeded(catalog fallback): anchored=%v err=%v", anchored, err)
	}
	reqs := af.executor.all()
	if len(reqs) != 1 || reqs[0].Target.EgressProxyUrl != siteProxy {
		t.Fatalf("锚定请求未透传站点级 EgressProxyUrl: reqs=%+v", reqs)
	}
	if reqs[0].Target.AccountIdentity == nil || reqs[0].Target.AccountIdentity.AccountID != credAccID {
		t.Fatalf("锚定请求缺少 AccountIdentity: %+v", reqs[0].Target.AccountIdentity)
	}

	// 2) 已映射路径：映射未设代理时继承站点级代理，映射显式指定代理时覆盖站点级代理。
	modelID1 := newGUIDD()
	modelID2 := newGUIDD()
	af.f.exec(t, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES (?, 'gpt-5-mini', 'gpt-5-mini', 'chat', '', 'None', 1, ?)`, modelID1, domain.FormatDbTime(now))
	af.f.exec(t, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES (?, 'gpt-5-nano', 'gpt-5-nano', 'chat', '', 'None', 1, ?)`, modelID2, domain.FormatDbTime(now))
	af.f.exec(t, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation, EgressProxyUrl)
		VALUES (?, ?, ?, 'gpt-5-mini', 'success', 0, 1, 'None', NULL)`, newGUIDD(), credSiteID, modelID1)
	af.f.exec(t, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation, EgressProxyUrl)
		VALUES (?, ?, ?, 'gpt-5-nano', 'success', 0, 1, 'None', 'direct')`, newGUIDD(), credSiteID, modelID2)

	acct, _ := loadAccountById(ctx, af.f.reader, credAccID)
	cands := af.anchor.resolveAnchorCandidates(ctx, acct, site)
	gotByModel := map[string]string{}
	for _, c := range cands {
		gotByModel[c.SiteModelName] = c.EgressProxyUrl
	}
	if gotByModel["gpt-5-mini"] != siteProxy {
		t.Fatalf("映射无代理时应继承站点级代理: got %q want %q", gotByModel["gpt-5-mini"], siteProxy)
	}
	if gotByModel["gpt-5-nano"] != "direct" {
		t.Fatalf("映射显式代理应覆盖站点级代理: got %q want direct", gotByModel["gpt-5-nano"])
	}
}

func TestWeeklyAnchorLockRecheckFailBackoffPreventsDoubleSend(t *testing.T) {
	ctx := context.Background()
	af := newAnchorFixture(t)
	now := af.getNow()

	af.f.seedSite(t, credSiteID, "at-1", true)
	af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
	oldQuota := makeWeeklyUsageJSON(0, 90, now.Add(3*time.Hour), now)
	af.f.exec(t, `UPDATE CodexAccounts SET LastQuotaRawJson=?, LastQuotaCheckedAt=? WHERE Id=?`,
		oldQuota, domain.FormatDbTime(now.Add(-20*time.Minute)), credAccID)

	newReset := now.Add(7 * 24 * time.Hour)
	af.quotaFn = func() (int, string) {
		return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)
	}

	// 绑定异步回调并启动后台 worker：refreshAndAnchor 查询额度落盘后会触发异步入队，
	// 与 refreshAndAnchor 同步调用 AnchorIfNeeded 形成锁竞争。
	af.quota.OnQuotaPersisted = af.anchor.NotifyQuotaObserved
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	af.anchor.Start(wctx)
	defer af.anchor.Stop()

	firstEntered := make(chan struct{})
	releaseFirst := make(chan struct{})
	af.executor.fn = func(req AnchorSessionRequest, callIndex int) AnchorSessionResponse {
		if callIndex == 0 {
			close(firstEntered)
			<-releaseFirst
		}
		return AnchorSessionResponse{
			Success:      false,
			StatusCode:   http.StatusInternalServerError,
			ErrorMessage: "upstream 500",
		}
	}

	watchDone := make(chan error, 1)
	go func() {
		watchDone <- af.anchor.WatchTick(ctx)
	}()

	<-firstEntered
	// 同步再启动一路自动 AnchorIfNeeded，连同后台队列一起在锁外等待首次失败释放锁。
	info := windowInfo("weekly", 0, newReset, weeklySeconds)
	secondDone := make(chan struct{})
	go func() {
		defer close(secondDone)
		_, _, _ = af.anchor.AnchorIfNeeded(ctx, credAccID, info, now, false)
	}()
	// 留出时间让后台队列 worker 与并发调用方均通过外部检查并排队到 s.locks 上。
	time.Sleep(80 * time.Millisecond)
	close(releaseFirst)

	if err := <-watchDone; err != nil {
		t.Fatalf("WatchTick: %v", err)
	}
	<-secondDone
	time.Sleep(80 * time.Millisecond)

	if af.executor.count() != 1 {
		t.Fatalf("首次锚定失败写入退避后，锁内复查应拦截并发/队列重复请求: got %d want 1", af.executor.count())
	}
	acct, err := loadAccountById(ctx, af.f.reader, credAccID)
	if err != nil || acct == nil || acct.LastWeeklyAnchorError == nil {
		t.Fatalf("失败错误应落盘: acct=%+v err=%v", acct, err)
	}
}

func TestWeeklyAnchorQueuedPathAutoRecoversQuotaDisabledAccountAndManualNilGuard(t *testing.T) {
	ctx := context.Background()

	t.Run("processQueuedAccount路径下额度恢复账号自动重新启用并完成锚定", func(t *testing.T) {
		af := newAnchorFixture(t)
		now := af.getNow()

		// 账号及隐藏站点处于额度自动禁用态（非手动禁用/非开关禁用/无需重登/非冷却）。
		af.f.seedSite(t, credSiteID, "at-1", false)
		af.f.seedAccount(t, credAccID, "at-1", "rt-1", nil, nil)
		af.f.exec(t, `UPDATE CodexAccounts SET IsEnabled=0, ManuallyDisabled=0, DisabledByFeatureToggle=0, RequiresReauth=0, IsQuotaCooling=0 WHERE Id=?`, credAccID)

		af.quota.OnQuotaPersisted = af.anchor.NotifyQuotaObserved
		wctx, cancel := context.WithCancel(ctx)
		defer cancel()
		af.anchor.Start(wctx)
		defer af.anchor.Stop()

		newReset := now.Add(7 * 24 * time.Hour)
		af.quotaFn = func() (int, string) {
			return http.StatusOK, makeWeeklyUsageJSON(0, 0, now.Add(5*time.Hour), newReset)
		}

		// 模拟常规/手动额度查询刷新到已重置的 0% 快照，触发异步队列路径而非 WatchTick 分支 A。
		if _, err := af.quota.Query(ctx, credAccID, true); err != nil {
			t.Fatalf("Query: %v", err)
		}

		deadline := time.Now().Add(3 * time.Second)
		for time.Now().Before(deadline) {
			acct, _ := loadAccountById(ctx, af.f.reader, credAccID)
			if acct != nil && acct.IsEnabled && acct.AnchoredWeeklyResetAt != nil && acct.AnchoredWeeklyResetAt.Time.UTC().Equal(newReset) {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}

		acct, err := loadAccountById(ctx, af.f.reader, credAccID)
		if err != nil || acct == nil {
			t.Fatalf("loadAccountById: %v", err)
		}
		if !acct.IsEnabled {
			t.Fatal("异步队列路径拿到恢复后的额度快照应自动恢复账号启用")
		}
		site, err := loadSiteById(ctx, af.f.reader, credSiteID)
		if err != nil || site == nil || !site.IsEnabled {
			t.Fatalf("关联隐藏站点应同步恢复启用: site=%+v err=%v", site, err)
		}
		if acct.AnchoredWeeklyResetAt == nil || !acct.AnchoredWeeklyResetAt.Time.UTC().Equal(newReset) {
			t.Fatalf("异步队列路径应完成周刷新锚定: got %v want %v", acct.AnchoredWeeklyResetAt, newReset)
		}
		if af.executor.count() != 1 {
			t.Fatalf("应发送 1 次简短会话: got %d", af.executor.count())
		}
	})

	t.Run("AnchorManual在Quota未装配时返回明确错误不panic", func(t *testing.T) {
		af := newAnchorFixture(t)
		svc := NewWeeklyAnchorService(af.f.writer, af.f.reader, nil, nil, nil, af.executor, nil, nil, nil, nil)
		if _, err := svc.AnchorManual(ctx, credAccID); err == nil {
			t.Fatal("s.Quota 为 nil 时 AnchorManual 应返回错误而非静默或 panic")
		}
	})
}
