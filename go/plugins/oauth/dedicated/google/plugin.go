package google

// Google Antigravity OAuth 插件（aitool.oauth.google）：把专用栈装配进微内核——
//   - 管理端点 /api/admin/google-accounts；
//   - 每 5 分钟凭据续期（GoogleTokenRefreshService）；
//   - 以 pluginsdk.OAuthProviderPlugin 的统一接口向巡检 / 号池等上层插件暴露能力。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// PluginID 插件 ID。
	PluginID = "aitool.oauth.google"
	// ServiceName ServiceBus 服务名（rt.Service(ServiceName) → *Plugin）。
	ServiceName = "aitool.oauth.google"
)

// PluginDeps 宿主注入。
type PluginDeps struct {
	Writer *sql.DB
	Reader *sql.DB
	// HTTP 出站客户端（nil = http.DefaultClient）；各组件复用其 Transport 并按自身超时包装。
	HTTP *http.Client
	// Profiles 请求头模板目录（nil = 默认 CLI 档案）。
	Profiles HeaderProfileSource
	// Network 账号 / 操作级出口网络绑定（可空 = 不绑定）。
	Network netpolicy.BoundClientFactory
	// Operations 登录 / 导入的操作级网络上下文构造方；同时实现 PolicyStore 时供给器用它落 / 校验网络策略。
	Operations netpolicy.OperationPreparer
	// StateWriter 配额启停与复查排程写入器（nil = 按库默认构造）。
	StateWriter *oauthcore.StateWriter
	// Cache 配置变更后的缓存失效（可空）。
	Cache  CacheInvalidator
	Logger *slog.Logger
	Now    func() time.Time
}

// Plugin Google Antigravity OAuth 插件。
type Plugin struct {
	d  PluginDeps
	mu sync.Mutex
	sv *services
}

// services 按 .NET DI 注册装配的专用服务集。
type services struct {
	oauth       *OAuthClient
	models      *ModelFetcher
	refresher   *CredentialRefresher
	renewal     *TokenRefresher
	quota       *QuotaService
	provisioner *Provisioner
	recovery    *oauthcore.ModelRefetch
	admin       *AdminAPI
}

// NewPlugin 创建插件。
func NewPlugin(d PluginDeps) *Plugin { return &Plugin{d: d} }

var (
	_ pluginsdk.Plugin              = (*Plugin)(nil)
	_ pluginsdk.OAuthProviderPlugin = (*Plugin)(nil)
	_ pluginsdk.ExtraRoutesProvider = (*Plugin)(nil)
)

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: PluginID, Name: "Google Antigravity OAuth", Version: "1.0.0",
		Category:     pluginsdk.CategoryOAuth,
		Dependencies: []pluginsdk.PluginDep{{ID: "aitool.storage.sqlite"}},
		Capabilities: []pluginsdk.Capability{pluginsdk.CapNetworkOutbound, pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes, pluginsdk.CapBackgroundJobs},
		DefaultEnabled: true,
		Description:    "Google Antigravity 账号：PKCE 登录 / 凭证导入 / 额度查询 / 模型同步",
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
	var enabled int
	if err := p.d.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if enabled == 1 {
		if err := sv.quota.ApplyFeatureToggle(ctx, true); err != nil {
			p.logger(rt).Warn("Google feature toggle restore failed", "error", err)
		}
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{ID: "token-refresh", Kind: pluginsdk.JobInterval, Interval: RenewalScanInterval,
		Run: func(ctx context.Context) error {
			outcome, err := sv.renewal.RefreshDueAccounts(ctx)
			if err != nil {
				p.logger(rt).Error("Google token refresh loop error", "error", err)
			} else if outcome.Refreshed > 0 {
				p.logger(rt).Info("Google token refresh", "considered", outcome.Considered, "refreshed", outcome.Refreshed)
			}
			return err
		}})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

// ApplyFeatureToggle OAuth 总开关变化（宿主在保存系统设置且开关翻转时调用）。
func (p *Plugin) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	return p.ensure().quota.ApplyFeatureToggle(ctx, enabled)
}

// ---- 专用服务访问面 ----

func (p *Plugin) OAuth() *OAuthClient                    { return p.ensure().oauth }
func (p *Plugin) ModelFetcher() *ModelFetcher            { return p.ensure().models }
func (p *Plugin) Refresher() *CredentialRefresher        { return p.ensure().refresher }
func (p *Plugin) TokenRefresher() *TokenRefresher        { return p.ensure().renewal }
func (p *Plugin) Quota() *QuotaService                   { return p.ensure().quota }
func (p *Plugin) Provisioner() *Provisioner              { return p.ensure().provisioner }
func (p *Plugin) ModelRecovery() *oauthcore.ModelRefetch { return p.ensure().recovery }
func (p *Plugin) Admin() *AdminAPI                       { return p.ensure().admin }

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
	invalidator := &oauthcore.InvalidationService{Writer: d.Writer}
	state := d.StateWriter
	if state == nil {
		state = oauthcore.NewStateWriter(d.Writer, d.Reader)
	}
	oauth := NewOAuthClient(client(30*time.Second), d.Profiles)
	models := &ModelFetcher{HTTP: client(30 * time.Second), Profiles: d.Profiles}
	refresher := &CredentialRefresher{Writer: d.Writer, Reader: d.Reader, OAuth: oauth, Network: d.Network, Cache: d.Cache, Logger: logger, Now: p.now()}
	renewal := NewTokenRefresher(d.Writer, d.Reader, oauth, d.Cache, logger)
	renewal.Now, renewal.Network = p.now(), d.Network
	quota := NewQuotaService(d.Writer, d.Reader, refresher, invalidator, state, logger)
	quota.HTTP, quota.Network, quota.Now = client(30*time.Second), d.Network, p.now()
	quota.Headers = &DesktopHeaders{Profiles: d.Profiles}
	var policies PolicyStore
	if ps, ok := d.Operations.(PolicyStore); ok {
		policies = ps
	}
	provisioner := NewProvisioner(d.Writer, d.Reader, d.Cache, policies, logger)
	provisioner.Now = p.now()
	recovery := &oauthcore.ModelRefetch{Writer: d.Writer, Reader: d.Reader, Invalidator: invalidator,
		Providers: map[string]oauthcore.RefreshProvider{ProviderKey: refresher}}
	admin := NewAdminAPI(AdminDeps{Writer: d.Writer, Reader: d.Reader, OAuth: oauth, ModelFetcher: models, Provisioner: provisioner,
		Quota: quota, Refresher: refresher, ModelRecovery: recovery, Invalidator: invalidator, Network: d.Network, Operations: d.Operations,
		FeatureEnabled: p.settingEnabled("CodexFeaturesEnabled"), Now: p.now(), Logger: logger})
	return &services{oauth: oauth, models: models, refresher: refresher, renewal: renewal, quota: quota, provisioner: provisioner,
		recovery: recovery, admin: admin}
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

// ---- 扩展点 7：OAuthProviderPlugin ----

func (p *Plugin) VendorKey() string { return ProviderKey }
func (p *Plugin) AuthFlowKind() pluginsdk.AuthFlowKind {
	return pluginsdk.FlowPkceCallback
}
func (p *Plugin) DisplayName() string { return "Google Antigravity" }

// Login 发起 PKCE 登录：{url, state, kind}。
func (p *Plugin) Login(ctx context.Context, _ pluginsdk.Runtime) (any, error) {
	operation, err := netpolicy.PrepareOperation(ctx, p.d.Operations, nil)
	if err != nil {
		return nil, err
	}
	session := p.OAuth().CreateSession()
	credentialsAtStart := map[string]CredentialVersion{}
	accounts, err := (&Provisioner{Reader: p.d.Reader}).listAccounts(ctx, p.d.Reader)
	if err != nil {
		return nil, err
	}
	for _, acct := range accounts {
		credentialsAtStart[strings.ToLower(acct.Id)] = CredentialVersion{AccessToken: acct.AccessToken, RefreshToken: acct.RefreshToken,
			LastRefreshAt: dbTimePtr(acct.LastRefreshAt)}
	}
	api := p.Admin()
	api.mu.Lock()
	api.sessions[session.State] = oauthSession{state: session.State, accountKind: KindAntigravity, expiresAt: p.now()().Add(sessionTTL),
		network: operation, credentialsAtStart: credentialsAtStart}
	api.mu.Unlock()
	return map[string]any{"url": p.OAuth().BuildAuthorizeURL(KindAntigravity, session), "state": session.State, "kind": KindAntigravity,
		"authFlowKind": pluginsdk.FlowPkceCallback}, nil
}

// CompleteLogin state：{state, code, displayName?}。
func (p *Plugin) CompleteLogin(ctx context.Context, _ pluginsdk.Runtime, state map[string]any) (any, error) {
	stateID, _ := state["state"].(string)
	code, _ := state["code"].(string)
	if stateID == "" || code == "" {
		return nil, errors.New("google: state 与 code 必填")
	}
	var displayName *string
	if name, ok := state["displayName"].(string); ok {
		displayName = strPtr(name)
	}
	api := p.Admin()
	api.mu.Lock()
	session, found := api.sessions[stateID]
	delete(api.sessions, stateID)
	api.mu.Unlock()
	if !found {
		return nil, errors.New("state 无效或已过期（10 分钟），请重新开始登录")
	}
	tokens, err := api.oauthFor(session.network, "login-exchange").ExchangeCode(ctx, session.accountKind, code)
	if err != nil {
		return nil, err
	}
	input, err := api.buildProvisionInput(ctx, session.accountKind, tokens, displayName, nil, &session.network)
	if err != nil {
		return nil, err
	}
	account, err := p.Provisioner().ProvisionFromTokens(ctx, input, ProvisionOptions{Operation: &session.network,
		UpdateNetworkPolicy: session.updateNetworkPolicy, CredentialsBeforeExchange: session.credentialsAtStart})
	if err != nil {
		return nil, err
	}
	return api.summary(account, nil, nil), nil
}

// Refresh 刷新凭据（按账号互斥锁内部自串行化）。
func (p *Plugin) Refresh(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) (map[string]any, error) {
	id := accountString(account, "id")
	if id == "" {
		return nil, errors.New("google: 账号缺少 id")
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
	models, err := p.ModelFetcher().Fetch(ctx, acct.AccountKind, deref(acct.AccessToken))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.Slug)
	}
	return out, nil
}

// FetchQuota 拉取并解析额度窗口（强制刷新）。
func (p *Plugin) FetchQuota(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) ([]pluginsdk.QuotaWindow, error) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	info, err := p.Quota().Query(ctx, acct, true)
	if err != nil {
		return nil, err
	}
	if !info.Success {
		msg := "额度查询失败"
		if info.Error != nil {
			msg = *info.Error
		}
		return nil, errors.New(msg)
	}
	out := make([]pluginsdk.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		qw := pluginsdk.QuotaWindow{Key: w.ID, Label: w.Label, UsedPercent: w.UsedPercent}
		if w.ResetAtUtc != nil {
			qw.ResetAt = *w.ResetAtUtc
		}
		out = append(out, qw)
	}
	return out, nil
}

// SelectDisablePercent 仅看 Gemini 系列窗口（Claude/GPT-OSS 桶耗尽不禁用）；无 Gemini 窗口 → 0。
func (p *Plugin) SelectDisablePercent(windows []pluginsdk.QuotaWindow) float64 {
	var best float64
	for _, w := range windows {
		if IsGeminiBucket(w.Key) && w.UsedPercent > best {
			best = w.UsedPercent
		}
	}
	return best
}

// ExtraAdminRoutes 厂商专属管理接口。
func (p *Plugin) ExtraAdminRoutes() []pluginsdk.RouteMount {
	return []pluginsdk.RouteMount{{Pattern: AdminRoutePrefix, Mount: func(r chi.Router) { p.Admin().Mount(r) }}}
}

func (p *Plugin) loadAccount(ctx context.Context, account map[string]any) (*domain.GoogleAccount, error) {
	id := accountString(account, "id")
	if id == "" {
		return nil, errors.New("google: 账号缺少 id")
	}
	acct, err := loadAccount(ctx, p.d.Reader, id)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return nil, errors.New("Google account " + id + " not found")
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

func lowerID(id string) string {
	lowered := strings.ToLower(id)
	return strings.ReplaceAll(lowered, "-", "")
}

// BootstrapAccountModels 为尚未配置模型映射的 Google/Antigravity 账号自动拉取远端模型并落库。
func (p *Plugin) BootstrapAccountModels(ctx context.Context, accountID string) (int, string, error) {
	acct, err := loadAccount(ctx, p.d.Reader, accountID)
	if err != nil {
		return 0, "", err
	}
	if acct == nil || !acct.IsEnabled {
		return 0, "", nil
	}
	accessToken := deref(acct.AccessToken)
	credentialAccount := acct
	if acct.TokenExpiresAt == nil || !acct.TokenExpiresAt.Time.After(p.now()().Add(fetchModelsLead)) {
		refreshed, rerr := p.Refresher().RefreshAccountSnapshot(ctx, acct.Id, accessToken)
		if rerr != nil {
			if ctx.Err() != nil {
				return 0, "", ctx.Err()
			}
			return 0, "Antigravity 账号「" + acct.DisplayName + "」令牌刷新失败：" + rerr.Error(), nil
		}
		if refreshed != nil {
			credentialAccount = refreshed
		}
	}
	snapshot := credentialSnapshot(credentialAccount)
	fetcher := p.Admin().modelFetcherForAccount(acct.Id, "models")
	raw, ferr := p.Admin().modelRecovery().FetchWithRecovery(ctx, snapshot, func(fctx context.Context, token string) (any, error) {
		return fetcher.Fetch(fctx, acct.AccountKind, token)
	}, credentialAccount != acct)
	if ferr != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		return 0, "Antigravity 账号「" + acct.DisplayName + "」拉取模型失败：" + ferr.Error(), nil
	}
	models, _ := raw.([]RemoteModel)
	if len(models) == 0 {
		return 0, "", nil
	}
	if err := p.Provisioner().UpsertRemoteModels(ctx, acct.LinkedSiteId, models); err != nil {
		return 0, "", err
	}
	return len(models), "", nil
}
