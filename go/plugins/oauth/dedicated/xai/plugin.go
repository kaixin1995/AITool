package xai

// xAI (Grok) OAuth 插件封装（实现 pluginsdk.Plugin / OAuthProviderPlugin / ExtraRoutesProvider /
// Register(Admin) / Start(5 分钟后台续期巡检) / ApplyFeatureToggle）。

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// PluginDeps 宿主注入。
type PluginDeps struct {
	Writer         *sql.DB
	Reader         *sql.DB
	HTTP           *http.Client
	Operations     netpolicy.OperationPreparer
	NetworkFactory netpolicy.BoundClientFactory
	StateWriter    *oauthcore.StateWriter
	Cache          CacheInvalidator
	Logger         *slog.Logger
	Now            func() time.Time
}

// Plugin xAI OAuth 插件。
type Plugin struct {
	deps      PluginDeps
	oauth     *OAuthClient
	fetcher   *ModelFetcher
	prov      *Provisioner
	refresher *CredentialRefresher
	quota     *QuotaService
	renewer   *TokenRefresher
	admin     *AdminAPI
}

// NewPlugin 构造 xAI OAuth 插件及其内部服务栈。
func NewPlugin(d PluginDeps) *Plugin {
	httpClient := d.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	var policies PolicyStore
	if ps, ok := d.Operations.(PolicyStore); ok {
		policies = ps
	}
	oauth := NewOAuthClient(httpClient)
	oauth.Now = d.Now
	if d.Logger != nil {
		oauth.Logger = d.Logger
	}
	fetcher := &ModelFetcher{HTTP: httpClient, Timeout: 30 * time.Second}
	if d.Logger != nil {
		fetcher.Logger = d.Logger
	}
	prov := NewProvisioner(d.Writer, d.Reader, d.Cache, policies, d.Logger)
	prov.Now = d.Now

	refresher := &CredentialRefresher{
		Writer:         d.Writer,
		Reader:         d.Reader,
		OAuth:          oauth,
		NetworkFactory: d.NetworkFactory,
		Cache:          d.Cache,
		Logger:         d.Logger,
		Now:            d.Now,
	}
	quota := NewQuotaService(d.Writer, d.Reader, d.Logger)
	quota.HTTP = httpClient
	quota.NetworkFactory = d.NetworkFactory
	quota.Now = d.Now
	if d.StateWriter != nil {
		quota.stateWriter = d.StateWriter
	}
	quota.Invalidate = func() {
		if d.Cache != nil {
			d.Cache.InvalidateRouteTargets()
		}
	}
	renewer := NewTokenRefresher(d.Writer, d.Reader, oauth, d.Cache, d.Logger)
	renewer.Now = d.Now
	renewer.NetworkFactory = d.NetworkFactory

	p := &Plugin{
		deps:      d,
		oauth:     oauth,
		fetcher:   fetcher,
		prov:      prov,
		refresher: refresher,
		quota:     quota,
		renewer:   renewer,
	}
	admin := NewAdminAPI(AdminDeps{
		Writer:         d.Writer,
		Reader:         d.Reader,
		OAuth:          oauth,
		ModelFetcher:   fetcher,
		Provisioner:    prov,
		Quota:          quota,
		Refresher:      refresher,
		Cache:          d.Cache,
		Operations:     d.Operations,
		NetworkFactory: d.NetworkFactory,
		FeatureEnabled: p.settingEnabled("CodexFeaturesEnabled"),
		Now:            d.Now,
		Logger:         d.Logger,
	})
	p.admin = admin
	return p
}

func (p *Plugin) settingEnabled(col string) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		var enabled int
		err := p.deps.Reader.QueryRowContext(ctx, "SELECT "+col+" FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return false, nil
			}
			return false, err
		}
		return enabled == 1, nil
	}
}

func (p *Plugin) OAuth() *OAuthClient              { return p.oauth }
func (p *Plugin) ModelFetcher() *ModelFetcher       { return p.fetcher }
func (p *Plugin) Provisioner() *Provisioner         { return p.prov }
func (p *Plugin) Refresher() *CredentialRefresher   { return p.refresher }
func (p *Plugin) Quota() *QuotaService              { return p.quota }
func (p *Plugin) TokenRefresher() *TokenRefresher   { return p.renewer }
func (p *Plugin) Admin() *AdminAPI                  { return p.admin }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:             PluginID,
		Name:           "xAI (Grok) OAuth",
		Version:        "1.0.0",
		Category:       pluginsdk.CategoryOAuth,
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapNetworkOutbound, pluginsdk.CapStorageRead, pluginsdk.CapStorageWrite, pluginsdk.CapAdminRoutes, pluginsdk.CapBackgroundJobs},
		DefaultEnabled: true,
		Description:    "xAI / Grok RFC 8628 设备码 + ~/.grok/auth.json 导入 + gRPC-web 账单配额解析 + 5 分钟令牌续期。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.AddOAuthProvider(p)
	reg.MountAdmin(pluginsdk.RouteMount{
		Pattern: AdminRoutePrefix,
		Mount:   p.admin.Mount,
	})
	_ = reg.ProvideService(ServiceName, p)
	return nil
}

func (p *Plugin) Start(ctx context.Context, rt pluginsdk.Runtime) error {
	var enabled int
	if err := p.deps.Reader.QueryRowContext(ctx, "SELECT CodexFeaturesEnabled FROM SystemRuntimeSettings WHERE Id=1").Scan(&enabled); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if enabled == 1 {
		if err := p.ApplyFeatureToggle(ctx, true); err != nil && p.deps.Logger != nil {
			p.deps.Logger.Warn("xAI feature toggle restore failed", "error", err)
		}
	}
	if rt == nil {
		return nil
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{
		ID:       "xai-token-refresh",
		Kind:     pluginsdk.JobInterval,
		Interval: RenewalScanInterval,
		Run: func(ctx context.Context) error {
			_, err := p.renewer.RefreshDueAccounts(ctx)
			return err
		},
	})
}

func (p *Plugin) Stop(context.Context) error                { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }

// ---- pluginsdk.OAuthProviderPlugin / ExtraRoutesProvider ----

func (p *Plugin) VendorKey() string                  { return ProviderKey }
func (p *Plugin) AuthFlowKind() pluginsdk.AuthFlowKind { return pluginsdk.FlowDeviceCodePoll }
func (p *Plugin) DisplayName() string                { return "xAI / Grok" }

func (p *Plugin) Login(ctx context.Context, _ pluginsdk.Runtime) (any, error) {
	return p.oauth.StartDeviceFlow(ctx)
}

func (p *Plugin) CompleteLogin(ctx context.Context, _ pluginsdk.Runtime, state map[string]any) (any, error) {
	deviceCode, _ := state["deviceCode"].(string)
	if strings.TrimSpace(deviceCode) == "" {
		return nil, errors.New("xai: deviceCode is required")
	}
	res, err := p.oauth.ExchangeDeviceCode(ctx, deviceCode)
	if err != nil {
		return nil, err
	}
	if !res.IsSuccess || res.TokenSet == nil {
		return res, nil
	}
	displayName, _ := state["displayName"].(string)
	if strings.TrimSpace(displayName) == "" {
		if res.TokenSet.Email != nil && strings.TrimSpace(*res.TokenSet.Email) != "" {
			displayName = *res.TokenSet.Email
		} else {
			displayName = "Grok 账号"
		}
	}
	return p.prov.ProvisionFromTokens(ctx, ProvisionInput{
		DisplayName:    displayName,
		Email:          res.TokenSet.Email,
		ExternalUserID: res.TokenSet.ExternalUserID,
		AccessToken:    res.TokenSet.AccessToken,
		RefreshToken:   optionalStrPtr(res.TokenSet.RefreshToken),
		TokenType:      strPtr(res.TokenSet.TokenType),
		Scope:          res.TokenSet.Scope,
		TokenExpiresAt: res.TokenSet.ExpiresAt,
	}, nil, false)
}

func (p *Plugin) Refresh(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) (map[string]any, error) {
	id, _ := account["id"].(string)
	stale, _ := account["accessToken"].(string)
	token, err := p.refresher.RefreshForAccount(ctx, id, stale)
	if err != nil {
		return nil, err
	}
	return map[string]any{"accessToken": token}, nil
}

func (p *Plugin) FetchModels(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) ([]string, error) {
	token, _ := account["accessToken"].(string)
	models, err := p.fetcher.Fetch(ctx, token)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		out = append(out, m.Slug)
	}
	return out, nil
}

func (p *Plugin) FetchQuota(ctx context.Context, _ pluginsdk.Runtime, account map[string]any) ([]pluginsdk.QuotaWindow, error) {
	id, _ := account["id"].(string)
	row, err := loadAccountT(ctx, p.deps.Reader, id)
	if err != nil {
		return nil, err
	}
	if row == nil {
		return nil, ErrAccountGone
	}
	info, err := p.quota.Query(ctx, row, true)
	if err != nil {
		return nil, err
	}
	out := make([]pluginsdk.QuotaWindow, 0, len(info.Windows))
	for _, w := range info.Windows {
		item := pluginsdk.QuotaWindow{
			Key:         w.ID,
			Label:       w.Label,
			UsedPercent: w.UsedPercent,
		}
		if w.ResetAtUtc != nil {
			item.ResetAt = *w.ResetAtUtc
		}
		out = append(out, item)
	}
	return out, nil
}

func (p *Plugin) SelectDisablePercent(windows []pluginsdk.QuotaWindow) float64 {
	var best float64
	for _, w := range windows {
		if !w.DisplayOnly && w.UsedPercent > best {
			best = w.UsedPercent
		}
	}
	return best
}

func (p *Plugin) ExtraAdminRoutes() []pluginsdk.RouteMount {
	return []pluginsdk.RouteMount{{Pattern: AdminRoutePrefix, Mount: p.admin.Mount}}
}

// ApplyFeatureToggle 同步系统级 OAuth 开关。
func (p *Plugin) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	return p.quota.ApplyFeatureToggle(ctx, enabled)
}

// BootstrapAccountModels 为尚未配置模型映射的 xAI 账号自动拉取远端模型并落库；拉取失败回退默认模型目录。
func (p *Plugin) BootstrapAccountModels(ctx context.Context, accountID string) (int, string, error) {
	acct, err := loadAccountT(ctx, p.deps.Reader, accountID)
	if err != nil {
		return 0, "", err
	}
	if acct == nil || acct.IsDeleted || !acct.IsEnabled {
		return 0, "", nil
	}
	var lastRefresh *time.Time
	var lastRefreshKey *string
	if acct.LastRefreshAt != nil {
		t := acct.LastRefreshAt.Time
		k := domain.FormatDbTime(t)
		lastRefresh = &t
		lastRefreshKey = &k
	}
	snapshot := oauthcore.NewCredentialSnapshot(
		ProviderKey, acct.Id, acct.LinkedSiteId, deref(acct.AccessToken),
		acct.RefreshToken, lastRefresh, lastRefreshKey,
	)
	fetcher := p.admin.fetcherForAccount(netpolicy.AccountIdentity{ProviderKey: ProviderKey, AccountID: acct.Id}, "models")
	recovery := &oauthcore.ModelRefetch{
		Writer:      p.deps.Writer,
		Reader:      p.deps.Reader,
		Invalidator: &oauthcore.InvalidationService{Writer: p.deps.Writer, InvalidateCache: p.admin.invalidate},
		Providers:   map[string]oauthcore.RefreshProvider{ProviderKey: p.refresher},
	}
	raw, ferr := recovery.FetchWithRecovery(ctx, snapshot, func(fctx context.Context, token string) (any, error) {
		return fetcher.Fetch(fctx, token)
	}, false)
	var sels []ModelSelection
	var warning string
	if ferr != nil {
		if ctx.Err() != nil {
			return 0, "", ctx.Err()
		}
		warning = "xAI 账号「" + acct.DisplayName + "」拉取远端模型失败，已使用内置默认目录"
	} else if models, _ := raw.([]RemoteModel); len(models) > 0 {
		for _, m := range models {
			sels = append(sels, ModelSelection{Slug: m.Slug, DisplayName: m.DisplayName, Selected: true})
		}
	}
	if len(sels) == 0 {
		for _, m := range DefaultModels {
			sels = append(sels, ModelSelection{Slug: m.Slug, DisplayName: m.DisplayName, Selected: true})
		}
	}
	if len(sels) == 0 {
		return 0, warning, nil
	}
	if err := p.prov.SyncRemoteModels(ctx, acct.LinkedSiteId, sels); err != nil {
		return 0, warning, err
	}
	return len(sels), warning, nil
}

var (
	_ pluginsdk.Plugin              = (*Plugin)(nil)
	_ pluginsdk.OAuthProviderPlugin = (*Plugin)(nil)
	_ pluginsdk.ExtraRoutesProvider = (*Plugin)(nil)
	_ oauthcore.RefreshProvider     = (*CredentialRefresher)(nil)
	_ *domain.XaiAccount            = (*domain.XaiAccount)(nil)
)
