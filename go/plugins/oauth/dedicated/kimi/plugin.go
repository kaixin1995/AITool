package kimi

// Kimi OAuth 插件（aitool.oauth.kimi）：管理端点 + 每 5 分钟续期任务 + 统一 OAuth 接口。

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
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	// PluginID 插件 ID。
	PluginID = "aitool.oauth.kimi"
	// ServiceName ServiceBus 服务名。
	ServiceName = "aitool.oauth.kimi"
)

// PluginDeps 宿主注入。
type PluginDeps struct {
	Writer *sql.DB
	Reader *sql.DB
	// HTTP 出站客户端（nil = http.DefaultClient）。
	HTTP *http.Client
	// Operations 登录的操作级网络上下文构造方；同时实现 PolicyStore 时供给器用它落网络策略。
	Operations     netpolicy.OperationPreparer
	NetworkFactory netpolicy.BoundClientFactory
	// StateWriter 配额启停与复查排程写入器（nil = 按库默认构造）。
	StateWriter *oauthcore.StateWriter
	// Cache 配置变更后的缓存失效（可空）。
	Cache  CacheInvalidator
	Logger *slog.Logger
	Now    func() time.Time
}

// Plugin Kimi OAuth 插件。
type Plugin struct {
	d  PluginDeps
	mu sync.Mutex
	sv *services
}

type services struct {
	oauth       *OAuthClient
	models      *ModelFetcher
	refresher   *CredentialRefresher
	renewal     *TokenRefresher
	quota       *QuotaService
	provisioner *Provisioner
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
		ID: PluginID, Name: "Kimi OAuth", Version: "1.0.0",
		Category:     pluginsdk.CategoryOAuth,
		Dependencies: []pluginsdk.PluginDep{{ID: "aitool.storage.sqlite"}},
		Capabilities: []pluginsdk.Capability{pluginsdk.CapNetworkOutbound, pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes, pluginsdk.CapBackgroundJobs},
		DefaultEnabled: true,
		Description:    "Kimi 账号：RFC 8628 设备码登录 / 额度查询 / 模型同步",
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
			p.logger(rt).Warn("Kimi feature toggle restore failed", "error", err)
		}
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{ID: "token-refresh", Kind: pluginsdk.JobInterval, Interval: RenewalScanInterval,
		Run: func(ctx context.Context) error {
			outcome, err := sv.renewal.RefreshDueAccounts(ctx)
			if err != nil {
				p.logger(rt).Error("Kimi token refresh loop error", "error", err)
			} else if outcome.Refreshed > 0 {
				p.logger(rt).Info("Kimi token refresh", "considered", outcome.Considered, "refreshed", outcome.Refreshed)
			}
			return err
		}})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

// ApplyFeatureToggle OAuth 总开关变化。
func (p *Plugin) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	return p.ensure().quota.ApplyFeatureToggle(ctx, enabled)
}

// ---- 专用服务访问面 ----

func (p *Plugin) OAuth() *OAuthClient             { return p.ensure().oauth }
func (p *Plugin) ModelFetcher() *ModelFetcher     { return p.ensure().models }
func (p *Plugin) Refresher() *CredentialRefresher { return p.ensure().refresher }
func (p *Plugin) TokenRefresher() *TokenRefresher { return p.ensure().renewal }
func (p *Plugin) Quota() *QuotaService            { return p.ensure().quota }
func (p *Plugin) Provisioner() *Provisioner       { return p.ensure().provisioner }
func (p *Plugin) Admin() *AdminAPI                { return p.ensure().admin }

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
	oauth := NewOAuthClient(client(30 * time.Second))
	models := &ModelFetcher{HTTP: client(30 * time.Second)}
	refresher := &CredentialRefresher{Writer: d.Writer, Reader: d.Reader, OAuth: oauth, NetworkFactory: d.NetworkFactory, Cache: d.Cache, Logger: logger, Now: p.now()}
	renewal := NewTokenRefresher(d.Writer, d.Reader, oauth, d.Cache, logger)
	renewal.Now, renewal.NetworkFactory = p.now(), d.NetworkFactory
	quota := NewQuotaService(d.Writer, d.Reader, refresher, invalidator, state, logger)
	quota.HTTP, quota.NetworkFactory, quota.Now = client(30*time.Second), d.NetworkFactory, p.now()
	var policies PolicyStore
	if ps, ok := d.Operations.(PolicyStore); ok {
		policies = ps
	}
	provisioner := NewProvisioner(d.Writer, d.Reader, d.Cache, policies, logger)
	provisioner.Now = p.now()
	admin := NewAdminAPI(AdminDeps{Writer: d.Writer, Reader: d.Reader, OAuth: oauth, ModelFetcher: models, Provisioner: provisioner,
		Quota: quota, Refresher: refresher, Operations: d.Operations, NetworkFactory: d.NetworkFactory,
		FeatureEnabled: p.settingEnabled("CodexFeaturesEnabled"), Now: p.now(), Logger: logger})
	return &services{oauth: oauth, models: models, refresher: refresher, renewal: renewal, quota: quota,
		provisioner: provisioner, admin: admin}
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

func (p *Plugin) VendorKey() string                    { return ProviderKey }
func (p *Plugin) AuthFlowKind() pluginsdk.AuthFlowKind { return pluginsdk.FlowDeviceCodePoll }
func (p *Plugin) DisplayName() string                  { return "Kimi" }

// Login 发起设备码授权：{deviceCode, userCode, verificationUriComplete, interval}。
func (p *Plugin) Login(ctx context.Context, _ pluginsdk.Runtime) (any, error) {
	resp, err := p.OAuth().StartDeviceFlow(ctx, "")
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"deviceCode": resp.DeviceCode, "userCode": resp.UserCode, "verificationUri": resp.VerificationURI,
		"verificationUriComplete": resp.VerificationURIComplete, "expiresIn": resp.ExpiresIn, "interval": resp.Interval,
		"authFlowKind": pluginsdk.FlowDeviceCodePoll,
	}, nil
}

// CompleteLogin state：{deviceCode}（轮询一次；pending / slow_down / expired 以 message 返回）。
func (p *Plugin) CompleteLogin(ctx context.Context, _ pluginsdk.Runtime, state map[string]any) (any, error) {
	deviceCode, _ := state["deviceCode"].(string)
	if deviceCode == "" {
		return nil, errors.New("kimi: deviceCode 必填")
	}
	result, err := p.OAuth().ExchangeDeviceCode(ctx, deviceCode, "")
	if err != nil {
		return nil, err
	}
	switch {
	case result.IsPending:
		return map[string]any{"status": "pending"}, nil
	case result.IsSlowDown:
		return map[string]any{"status": "slow_down"}, nil
	case !result.IsSuccess:
		return map[string]any{"status": "error", "message": deref(result.Error)}, nil
	}
	account, err := p.Provisioner().ProvisionFromTokens(ctx, ProvisionInput{
		DeviceID: strPtr(""), AccessToken: result.TokenSet.AccessToken, RefreshToken: strPtr(result.TokenSet.RefreshToken),
		TokenType: strPtr(result.TokenSet.TokenType), Scope: result.TokenSet.Scope, TokenExpiresAt: result.TokenSet.ExpiresAt,
	}, nil, false)
	if err != nil {
		return nil, err
	}
	return p.Admin().summary(account, nil, nil), nil
}

// Refresh 刷新凭据（按账号互斥锁内部自串行化）。
func (p *Plugin) Refresh(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) (map[string]any, error) {
	id := accountString(account, "id")
	if id == "" {
		return nil, errors.New("kimi: 账号缺少 id")
	}
	token, err := p.Refresher().RefreshForAccount(ctx, id, accountString(account, "accessToken"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessToken": token}, nil
}

// FetchModels 拉取该账号的可用模型公开名（失败回落默认目录）。
func (p *Plugin) FetchModels(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) ([]string, error) {
	acct, err := p.loadAccount(ctx, account)
	if err != nil {
		return nil, err
	}
	models, err := p.ModelFetcher().Fetch(ctx, deref(acct.AccessToken), deref(acct.DeviceId))
	if err != nil {
		models = defaultCatalog()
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

// SelectDisablePercent 未覆写：全窗口最大已用百分比（对齐 .NET Kimi 不覆写默认实现）。
func (p *Plugin) SelectDisablePercent(windows []pluginsdk.QuotaWindow) float64 {
	var best float64
	for _, w := range windows {
		if w.UsedPercent > best {
			best = w.UsedPercent
		}
	}
	return best
}

// ExtraAdminRoutes 厂商专属管理接口。
func (p *Plugin) ExtraAdminRoutes() []pluginsdk.RouteMount {
	return []pluginsdk.RouteMount{{Pattern: AdminRoutePrefix, Mount: func(r chi.Router) { p.Admin().Mount(r) }}}
}

func (p *Plugin) loadAccount(ctx context.Context, account map[string]any) (*domain.KimiAccount, error) {
	id := accountString(account, "id")
	if id == "" {
		return nil, errors.New("kimi: 账号缺少 id")
	}
	acct, err := loadAccountT(ctx, p.d.Reader, id)
	if err != nil {
		return nil, err
	}
	if acct == nil {
		return nil, ErrAccountGone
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

// BootstrapAccountModels 为尚未配置模型映射的 Kimi 账号自动拉取远端模型并落库；拉取失败回退内置默认目录。
func (p *Plugin) BootstrapAccountModels(ctx context.Context, accountID string) (int, string, error) {
	acct, err := loadAccountT(ctx, p.d.Reader, accountID)
	if err != nil {
		return 0, "", err
	}
	if acct == nil || acct.IsDeleted || !acct.IsEnabled {
		return 0, "", nil
	}
	fetcher := p.Admin().fetcherForAccount(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: acct.Id}, "models")
	var invCache func()
	if p.Refresher() != nil {
		invCache = p.Refresher().invalidate
	}
	recovery := &oauthcore.ModelRefetch{
		Writer:      p.d.Writer,
		Reader:      p.d.Reader,
		Invalidator: &oauthcore.InvalidationService{Writer: p.d.Writer, InvalidateCache: invCache},
		Providers:   map[string]oauthcore.RefreshProvider{ProviderKey: p.Refresher()},
	}
	raw, ferr := recovery.FetchWithRecovery(ctx, credentialSnapshot(acct), func(fctx context.Context, token string) (any, error) {
		return fetcher.Fetch(fctx, token, deref(acct.DeviceId))
	}, false)
	var models []RemoteModel
	var warning string
	if ferr != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		warning = "Kimi 账号「" + acct.DisplayName + "」拉取远端模型失败，已使用内置默认目录"
		models = defaultCatalog()
	} else {
		models, _ = raw.([]RemoteModel)
		if len(models) == 0 {
			models = defaultCatalog()
		}
	}
	sels := make([]ModelSelection, 0, len(models))
	for _, m := range models {
		sels = append(sels, ModelSelection{Slug: m.Slug, DisplayName: m.DisplayName, Selected: true})
	}
	if len(sels) == 0 {
		return 0, warning, nil
	}
	if err := p.Provisioner().SyncRemoteModels(ctx, acct.LinkedSiteId, sels); err != nil {
		return 0, warning, err
	}
	return len(sels), warning, nil
}
