package codex

// Codex OAuth 插件（aitool.oauth.codex）：把 Codex 专用栈装配进微内核——
//   - 管理端点 /api/admin/oauth（+ 旧别名 /api/admin/codex）；
//   - 每 5 分钟凭据续期（CodexTokenRefreshService）与每 2 分钟冷却到期恢复（CodexCooldownRecoveryService）；
//   - 以 pluginsdk.OAuthProviderPlugin 的统一接口（Login / CompleteLogin / Refresh / FetchModels / FetchQuota）
//     与可选能力（CooldownRecoverable / ResetCreditsCapable / QuotaHistoryCapable / ExtraRoutesProvider）
//     向巡检、号池等上层插件暴露能力；上层经 rt.Service(ServiceName) 取 *Plugin 直接使用专用服务。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// PluginID 插件 ID。
	PluginID = "aitool.oauth.codex"
	// ServiceName ServiceBus 服务名（rt.Service(ServiceName) → *Plugin）。
	ServiceName = "aitool.oauth.codex"
	// VendorKey 厂商键（账号 / 凭据快照 / 策略表里的 provider 键）。
	VendorKey = "codex"
)

// PluginDeps 宿主注入。
type PluginDeps struct {
	Writer *sql.DB
	Reader *sql.DB
	// HTTP 出站客户端（nil = http.DefaultClient）；各组件按 .NET 注册的超时各自包一层，复用其 Transport。
	HTTP *http.Client
	// Versions 客户端版本解析器（nil = 请求头模板库 CodexCli 档案优先、配置兜底的默认解析器）。
	Versions VersionResolver
	// EnsureClientFresh 拉取上游模型前按需保鲜 CodexCli 客户端版本模板（可空；失败静默不阻塞）。
	EnsureClientFresh func(ctx context.Context)
	// Pricing 额度周期成本估算（可空）。
	Pricing *pricing.Service
	// Network 账号 / 操作级出口网络绑定（可空 = 不绑定，走共享客户端）。
	Network netpolicy.BoundClientFactory
	// Operations 登录 / 导入的操作级网络上下文构造方；同时实现 PolicyStore 时供给器用它落网络策略。
	Operations netpolicy.OperationPreparer
	// StateWriter 配额启停与复查排程写入器（nil = 按库默认构造）。
	StateWriter *oauthcore.StateWriter
	// Inspection 巡检端点处理器（nil = /inspection/* 返回 501）。
	Inspection InspectionHandler
	// AnchorExecutor 周额度锚定简短会话的单目标转发端口（可空 = 未装配时不发送锚定会话）。
	AnchorExecutor AnchorSessionExecutor
	// RecordUsage 锚定会话的用量日志写入钩子（可空 = 直接落库）。
	RecordUsage func(entry *domain.ProxyUsageLog)
	// Cache 配置变更后的缓存失效（可空）。
	Cache  oauthcore.CacheInvalidator
	Logger *slog.Logger
	Now    func() time.Time
}

// Plugin Codex OAuth 插件。
type Plugin struct {
	d  PluginDeps
	mu sync.Mutex
	sv *services
}

// services 按 .NET DI 注册装配的专用服务集（Start 时创建一次，路由重建复用）。
type services struct {
	oauth       *OAuthClient
	models      *ModelFetcher
	refresher   *CredentialRefresher
	renewal     *TokenRefresher
	quota       *QuotaService
	cooldown    *CooldownService
	reset       *ResetCreditsService
	provisioner *Provisioner
	recovery    *oauthcore.ModelRefetch
	anchor      *WeeklyAnchorService
	admin       *AdminAPI
}

// NewPlugin 创建插件。
func NewPlugin(d PluginDeps) *Plugin { return &Plugin{d: d} }

var (
	_ pluginsdk.Plugin              = (*Plugin)(nil)
	_ pluginsdk.OAuthProviderPlugin = (*Plugin)(nil)
	_ pluginsdk.CooldownRecoverable = (*Plugin)(nil)
	_ pluginsdk.ResetCreditsCapable = (*Plugin)(nil)
	_ pluginsdk.QuotaHistoryCapable = (*Plugin)(nil)
	_ pluginsdk.ExtraRoutesProvider = (*Plugin)(nil)
)

// ---- 生命周期 ----

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: PluginID, Name: "Codex OAuth", Version: "1.0.0",
		Category:     pluginsdk.CategoryOAuth,
		Dependencies: []pluginsdk.PluginDep{{ID: "aitool.storage.sqlite"}},
		Capabilities: []pluginsdk.Capability{pluginsdk.CapNetworkOutbound, pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes, pluginsdk.CapBackgroundJobs},
		DefaultEnabled: true,
		Description:    "Codex OAuth 账号：PKCE 登录 / 凭证导入 / 额度查询 / 冷却恢复 / 模型导入",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	for _, m := range p.ExtraAdminRoutes() {
		reg.MountAdmin(m)
	}
	reg.AddOAuthProvider(p)
	return reg.ProvideService(ServiceName, p)
}

func (p *Plugin) Start(ctx context.Context, rt pluginsdk.Runtime) error {
	sv := p.ensure()
	// 无设置行视为总开关关闭（对齐 settings is { OAuthFeaturesEnabled: false }）。
	var enabled int
	if err := p.d.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if enabled == 1 {
		if err := sv.quota.ApplyFeatureToggle(ctx, true); err != nil {
			p.logger(rt).Warn("Codex feature toggle restore failed", "error", err)
		}
	}
	if err := rt.ScheduleJob(pluginsdk.JobSpec{ID: "token-refresh", Kind: pluginsdk.JobInterval, Interval: RenewalScanInterval,
		Run: func(ctx context.Context) error {
			outcome, err := sv.renewal.RefreshDueAccounts(ctx)
			if err != nil {
				p.logger(rt).Error("Codex token refresh loop error", "error", err)
			} else if outcome.Refreshed > 0 {
				p.logger(rt).Info("Codex token refresh", "considered", outcome.Considered, "refreshed", outcome.Refreshed)
			}
			return err
		}}); err != nil {
		return err
	}
	if err := rt.ScheduleJob(pluginsdk.JobSpec{ID: "cooldown-recovery", Kind: pluginsdk.JobInterval, Interval: CooldownRecoveryInterval,
		Run: func(ctx context.Context) error {
			recovered, err := RecoverDueCooling(ctx, p.d.Writer, p.d.Reader, p.now()(), cacheInvalidate(p.d.Cache))
			if err != nil {
				p.logger(rt).Error("Codex cooldown recovery loop error", "error", err)
			} else if recovered > 0 {
				p.logger(rt).Info("Codex cooldown recovered", "recovered", recovered)
			}
			return err
		}}); err != nil {
		return err
	}
	sv.anchor.Start(ctx)
	return rt.ScheduleJob(pluginsdk.JobSpec{ID: "weekly-anchor-watch", Kind: pluginsdk.JobInterval, Interval: WeeklyAnchorWatchInterval,
		Run: func(ctx context.Context) error {
			if err := sv.anchor.WatchTick(ctx); err != nil {
				p.logger(rt).Error("Codex weekly anchor watch loop error", "error", err)
				return err
			}
			return nil
		}})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error {
	p.mu.Lock()
	sv := p.sv
	p.mu.Unlock()
	if sv != nil && sv.anchor != nil {
		sv.anchor.Stop()
	}
	return nil
}

// ApplyFeatureToggle OAuth 总开关变化（宿主在保存系统设置且开关翻转时调用；对齐 ApplyFeatureToggleAsync）。
func (p *Plugin) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	return p.ensure().quota.ApplyFeatureToggle(ctx, enabled)
}

// ---- 专用服务访问面（上层插件 / 宿主使用） ----

func (p *Plugin) OAuth() *OAuthClient             { return p.ensure().oauth }
func (p *Plugin) ModelFetcher() *ModelFetcher     { return p.ensure().models }
func (p *Plugin) Refresher() *CredentialRefresher { return p.ensure().refresher }
func (p *Plugin) TokenRefresher() *TokenRefresher { return p.ensure().renewal }
func (p *Plugin) Quota() *QuotaService            { return p.ensure().quota }
func (p *Plugin) Cooldown() *CooldownService      { return p.ensure().cooldown }
func (p *Plugin) ResetCredits() *ResetCreditsService {
	return p.ensure().reset
}
func (p *Plugin) Provisioner() *Provisioner { return p.ensure().provisioner }
func (p *Plugin) ModelRecovery() *oauthcore.ModelRefetch {
	return p.ensure().recovery
}
func (p *Plugin) WeeklyAnchor() *WeeklyAnchorService { return p.ensure().anchor }
func (p *Plugin) Admin() *AdminAPI                   { return p.ensure().admin }

// ensure 懒建服务集（Register 不做 IO；首次访问发生在 Start 或内核重建路由时）。
func (p *Plugin) ensure() *services {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.sv != nil {
		return p.sv
	}
	p.sv = p.build()
	return p.sv
}

func (p *Plugin) build() *services {
	d := p.d
	logger := p.logger(nil)
	transport := http.DefaultTransport
	if d.HTTP != nil && d.HTTP.Transport != nil {
		transport = d.HTTP.Transport
	}
	client := func(timeout time.Duration) *http.Client { return &http.Client{Transport: transport, Timeout: timeout} }
	versions := d.Versions
	if versions == nil {
		versions = &ClientVersionResolver{}
	}
	invalidate := cacheInvalidate(d.Cache)
	// ICodexOAuthClient：HttpClient 20s。
	oauth := NewOAuthClient(client(20 * time.Second))
	// ICodexModelFetcher：30s。
	models := NewModelFetcher(client(30*time.Second), versions)
	invalidator := &oauthcore.InvalidationService{Writer: d.Writer}
	state := d.StateWriter
	if state == nil {
		state = oauthcore.NewStateWriter(d.Writer, d.Reader)
	}
	refresher := &CredentialRefresher{Writer: d.Writer, Reader: d.Reader, OAuth: oauth, Network: d.Network, Now: p.now(), Invalidate: invalidate}
	renewal := NewTokenRefresher(d.Writer, d.Reader, oauth, logger)
	renewal.Now, renewal.Network, renewal.Invalidate = p.now(), d.Network, invalidate
	// CodexQuotaService：HttpClient 20s。
	quota := NewQuotaService(d.Writer, d.Reader, versions, refresher, invalidator, state, logger)
	quota.HTTP, quota.Network, quota.Now, quota.Pricing = client(20*time.Second), d.Network, p.now(), d.Pricing
	cooldown := &CooldownService{Writer: d.Writer, Reader: d.Reader, OAuth: oauth, Network: d.Network, Logger: logger, Now: p.now(), Invalidate: invalidate}
	// ICodexResetCreditsService：30s。
	reset := &ResetCreditsService{HTTP: client(30 * time.Second), Network: d.Network, Logger: logger}
	var policies PolicyStore
	if ps, ok := d.Operations.(PolicyStore); ok {
		policies = ps
	}
	provisioner := NewProvisioner(d.Writer, d.Reader, d.Cache, policies, logger)
	provisioner.Now = p.now()
	recovery := &oauthcore.ModelRefetch{Writer: d.Writer, Reader: d.Reader, Invalidator: invalidator,
		Providers: map[string]oauthcore.RefreshProvider{VendorKey: refresher}}
	anchor := NewWeeklyAnchorService(d.Writer, d.Reader, quota, models, recovery, d.AnchorExecutor, d.RecordUsage, d.Network, invalidate, logger)
	anchor.Now = p.now()
	quota.OnQuotaPersisted = anchor.NotifyQuotaObserved
	admin := NewAdminAPI(AdminDeps{
		Writer: d.Writer, Reader: d.Reader, OAuth: oauth, ModelFetcher: models, Versions: versions,
		EnsureClientFresh: d.EnsureClientFresh,
		Provisioner: provisioner, Quota: quota, Cooldown: cooldown, ResetCredits: reset, ModelRecovery: recovery,
		WeeklyAnchor: anchor,
		Pricing: d.Pricing, Cache: d.Cache, Network: d.Network, Operations: d.Operations,
		FeatureEnabled:    p.settingEnabled("CodexFeaturesEnabled"),
		InspectionEnabled: p.settingEnabled("CodexInspectionEnabled"),
		Inspection:        d.Inspection,
		Now:               p.now(), Logger: logger,
	})
	return &services{oauth: oauth, models: models, refresher: refresher, renewal: renewal, quota: quota, cooldown: cooldown,
		reset: reset, provisioner: provisioner, recovery: recovery, anchor: anchor, admin: admin}
}

func (p *Plugin) logger(rt pluginsdk.Runtime) *slog.Logger {
	if p.d.Logger != nil {
		return p.d.Logger
	}
	if rt != nil {
		return rt.Logger()
	}
	return slog.Default()
}

func (p *Plugin) now() func() time.Time {
	if p.d.Now != nil {
		return p.d.Now
	}
	return time.Now
}

// settingEnabled 读系统设置开关（无设置行视为关闭）。
func (p *Plugin) settingEnabled(column string) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		var enabled int
		err := p.d.Reader.QueryRowContext(ctx, "SELECT "+column+" FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		return enabled == 1, nil
	}
}

func cacheInvalidate(cache oauthcore.CacheInvalidator) func() {
	if cache == nil {
		return nil
	}
	return func() {
		cache.InvalidateRouteTargets()
		cache.InvalidateCodexAccounts()
	}
}

// ---- 扩展点 7：OAuthProviderPlugin ----

func (p *Plugin) VendorKey() string { return VendorKey }
func (p *Plugin) AuthFlowKind() pluginsdk.AuthFlowKind {
	return pluginsdk.FlowPkceCallback
}
func (p *Plugin) DisplayName() string { return "Codex" }

// Login 发起 PKCE 登录：{url, state}（前端跳转 url，用户贴回回调后带 state 调 CompleteLogin）。
func (p *Plugin) Login(ctx context.Context, _ pluginsdk.Runtime) (any, error) {
	url, state, err := p.Admin().StartLogin(ctx, nil, nil)
	if err != nil {
		return nil, err
	}
	return map[string]any{"url": url, "state": state, "authFlowKind": pluginsdk.FlowPkceCallback}, nil
}

// CompleteLogin state：{state, code, displayName?}（displayName 去空白后仅新建账号生效）。
func (p *Plugin) CompleteLogin(ctx context.Context, _ pluginsdk.Runtime, state map[string]any) (any, error) {
	stateID, _ := state["state"].(string)
	code, _ := state["code"].(string)
	if stateID == "" || code == "" {
		return nil, errors.New("codex: state 与 code 必填")
	}
	var displayName *string
	if name, ok := state["displayName"].(string); ok {
		displayName = strPtr(name)
	}
	summary, _, err := p.Admin().CompleteLogin(ctx, stateID, code, displayName)
	return summary, err
}

// Refresh 刷新凭据（预防性巡检与 401 单飞共用；按账号互斥锁内部自串行化）。
func (p *Plugin) Refresh(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) (map[string]any, error) {
	id := accountString(account, "id")
	if id == "" {
		return nil, errors.New("codex: 账号缺少 id")
	}
	token, err := p.Refresher().RefreshForAccount(ctx, id, accountString(account, "accessToken"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessToken": token}, nil
}

// FetchModels 拉取该账号的上游模型 slug 列表。
func (p *Plugin) FetchModels(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) ([]string, error) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	if acct.AccessToken == nil || *acct.AccessToken == "" {
		return nil, errors.New("账号无 access_token")
	}
	workspace := ""
	if acct.AccountId != nil {
		workspace = *acct.AccountId
	}
	p.ensureClientFresh(ctx)
	models, err := p.ModelFetcher().Fetch(ctx, *acct.AccessToken, workspace)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.Slug)
	}
	return out, nil
}

// FetchQuota 拉取并解析额度窗口（强制刷新，穿透 30s 结果缓存）。
func (p *Plugin) FetchQuota(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) ([]pluginsdk.QuotaWindow, error) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	info, err := p.Quota().QueryAccount(ctx, acct, true)
	if err != nil {
		return nil, err
	}
	if !info.Success {
		msg := "额度查询失败"
		if info.Error != "" {
			msg = info.Error
		}
		return nil, errors.New(msg)
	}
	out := make([]pluginsdk.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		qw := pluginsdk.QuotaWindow{Key: w.ID, Label: w.Label}
		if w.UsedPercent != nil {
			qw.UsedPercent = *w.UsedPercent
		}
		if w.ResetAtUTC != nil {
			qw.ResetAt = *w.ResetAtUTC
		}
		out = append(out, qw)
	}
	return out, nil
}

// SelectDisablePercent 自动禁用口径：任一额度窗口达到阈值即触发，取全部窗口最大值。
func (p *Plugin) SelectDisablePercent(windows []pluginsdk.QuotaWindow) float64 {
	var best float64
	for _, w := range windows {
		if w.UsedPercent > best {
			best = w.UsedPercent
		}
	}
	return best
}

// ---- 可选能力 ----

// CooldownUntil 冷却到期时刻（未冷却 → false）。
func (p *Plugin) CooldownUntil(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) (time.Time, bool) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil || !acct.IsQuotaCooling || acct.QuotaCoolingUntil == nil {
		return time.Time{}, false
	}
	return acct.QuotaCoolingUntil.Time, true
}

// ApplyCooldown 标记冷却并停用关联站点。
func (p *Plugin) ApplyCooldown(ctx context.Context, _ pluginsdk.Runtime, account map[string]any, until time.Time) error {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return err
	}
	return p.Cooldown().ApplyCooldown(ctx, acct.Id, acct.LinkedSiteId, until)
}

// ResetCreditsInfo 查询手动重置 credits（剩余次数 + 每张过期时间）。
func (p *Plugin) ResetCreditsInfo(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) (any, error) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	info := p.ResetCredits().Query(ctx, acct)
	dto := resetCreditsDTO{AvailableCount: info.AvailableCount, Credits: []resetCreditDTO{}, Success: info.Success}
	if info.Error != "" {
		dto.Error = strPtr(info.Error)
	}
	if info.RawJSON != "" {
		dto.RawJSON = strPtr(info.RawJSON)
	}
	for _, c := range info.Credits {
		dto.Credits = append(dto.Credits, resetCreditDTO{ID: c.ID, Status: c.Status, GrantedAt: dtoTimePtr(c.GrantedAt), ExpiresAt: dtoTimePtr(c.ExpiresAt)})
	}
	return dto, nil
}

// ConsumeResetCredit 消耗一张 reset credit（redeem 请求 Id 每次新生成）。
func (p *Plugin) ConsumeResetCredit(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) error {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return err
	}
	if ok, msg := p.ResetCredits().Consume(ctx, acct, newGUIDD()); !ok {
		return errors.New(msg)
	}
	return nil
}

// FetchQuotaHistory 额度观测周期（since 之后仍有观测的，最近 100 条内）。
func (p *Plugin) FetchQuotaHistory(ctx context.Context, _ pluginsdk.Runtime, account map[string]any, since time.Time) (any, error) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	periods, err := listRecentPeriods(ctx, p.d.Writer, acct.Id, 100)
	if err != nil {
		return nil, err
	}
	now := p.now()()
	values := make([]domain.CodexQuotaPeriod, 0, len(periods))
	for _, period := range periods {
		values = append(values, *period)
	}
	links := PreviousPeriodLinks(values)
	out := make([]quotaPeriodDTO, 0, len(periods))
	for _, period := range periods {
		if period.LastObservedAt.Before(since) {
			continue
		}
		out = append(out, periodDTOOf(period, nil, links, now))
	}
	return out, nil
}

// ExtraAdminRoutes 厂商专属管理接口：规范前缀 + 旧客户端兼容别名。
func (p *Plugin) ExtraAdminRoutes() []pluginsdk.RouteMount {
	return []pluginsdk.RouteMount{
		{Pattern: AdminRoutePrefix, Mount: p.mount},
		{Pattern: AdminLegacyRoutePrefix, Mount: p.mount},
	}
}

func (p *Plugin) mount(r chi.Router) { p.Admin().Mount(r) }

func (p *Plugin) loadAccount(ctx context.Context, account map[string]any) (*domain.CodexAccount, error) {
	id := accountString(account, "id")
	if id == "" {
		return nil, errors.New("codex: 账号缺少 id")
	}
	acct, err := loadAccountById(ctx, p.d.Reader, id)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return nil, accountNotFoundError{id}
	}
	return acct, nil
}

// accountString 账号 map 的字符串字段（兼容 json.Number）。
func accountString(account map[string]any, key string) string {
	switch v := account[key].(type) {
	case string:
		return v
	case json.Number:
		return v.String()
	}
	return ""
}

func (p *Plugin) ensureClientFresh(ctx context.Context) {
	if p.d.EnsureClientFresh == nil {
		return
	}
	p.d.EnsureClientFresh(ctx)
}

// BootstrapAccountModels 为尚未配置模型映射的 Codex 账号自动拉取远端模型并落库；上游拉取失败时回退内置套餐目录。
func (p *Plugin) BootstrapAccountModels(ctx context.Context, accountID string) (int, string, error) {
	acct, err := loadAccountById(ctx, p.d.Reader, accountID)
	if err != nil {
		return 0, "", err
	}
	if acct == nil || !acct.IsEnabled {
		return 0, "", nil
	}

	var remoteModels []RemoteModel
	var warning string
	if acct.AccessToken != nil && *acct.AccessToken != "" {
		p.ensureClientFresh(ctx)
		var lastRefreshAt *time.Time
		var lastRefreshKey *string
		if acct.LastRefreshAt != nil {
			t := acct.LastRefreshAt.Time
			k := domain.FormatDbTime(t)
			lastRefreshAt = &t
			lastRefreshKey = &k
		}
		snapshot := oauthcore.NewCredentialSnapshot(VendorKey, acct.Id, acct.LinkedSiteId, *acct.AccessToken, acct.RefreshToken, lastRefreshAt, lastRefreshKey)
		workspace := ""
		if acct.AccountId != nil {
			workspace = *acct.AccountId
		}
		fetcher := p.Admin().modelFetcherForAccount(acct.Id, "models")
		res, ferr := p.Admin().modelRecovery().FetchWithRecovery(ctx, snapshot, func(fctx context.Context, token string) (any, error) {
			return fetcher.Fetch(fctx, token, workspace)
		}, false)
		if ferr != nil {
			if ctx.Err() != nil {
				return 0, "", ctx.Err()
			}
			warning = "Codex 账号「" + acct.DisplayName + "」拉取远端模型失败（" + ferr.Error() + "），已回退内置套餐模型目录"
		} else {
			remoteModels, _ = res.([]RemoteModel)
		}
	}

	if len(remoteModels) == 0 {
		plan := ""
		if acct.PlanType != nil {
			plan = *acct.PlanType
		}
		catalog := NewModelCatalog(p.d.HTTP)
		rctx, rcancel := context.WithTimeout(ctx, 5*time.Second)
		_ = catalog.TryRefreshFromRemote(rctx)
		rcancel()
		fallback := catalog.GetModelsForPlan(plan)
		for _, slug := range fallback {
			remoteModels = append(remoteModels, RemoteModel{Slug: slug, DisplayName: slug})
		}
		if warning == "" && len(remoteModels) > 0 {
			warning = "Codex 账号「" + acct.DisplayName + "」远端模型为空，已回退内置套餐模型目录"
		}
	}
	if len(remoteModels) == 0 {
		return 0, warning, nil
	}
	if err := p.Provisioner().UpsertRemoteModels(ctx, acct.LinkedSiteId, remoteModels); err != nil {
		return 0, warning, err
	}
	return len(remoteModels), warning, nil
}
