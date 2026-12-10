package host

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/device/vendors"
)

const (
	PluginID    = "aitool.oauth.device"
	ServiceName = "oauth.device"
)

// PluginDeps 宿主装配依赖。
type PluginDeps struct {
	Writer         *sql.DB
	Reader         *sql.DB
	HTTPClient     *http.Client
	Profiles       vendors.HeaderProfileLookup
	Policies       PolicyStore
	Operations     netpolicy.OperationPreparer
	NetworkFactory netpolicy.BoundClientFactory
	ResolveOp      func(ctx context.Context, op netpolicy.NetworkOperationContext) error
	ResolveAccount func(ctx context.Context, account netpolicy.AccountIdentity) error
	StateWriter    *oauthcore.StateWriter
	Invalidator    *oauthcore.InvalidationService
	Cache          CacheInvalidator
	FeatureEnabled func(ctx context.Context) (bool, error)
	Now            func() time.Time
	Logger         *slog.Logger
}

// Plugin Device OAuth 统一宿主插件（12 厂商控制面 + 后台刷新 + 额度查询）。
type Plugin struct {
	deps      PluginDeps
	registry  *vendors.Registry
	factory   *vendors.BoundVendorFactory
	prov      *Provisioner
	refresher *Refresher
	bg        *BackgroundRefresher
	quota     *QuotaService
	admin     *AdminAPI
}

// NewPlugin 构造并串联内部服务。
func NewPlugin(d PluginDeps) *Plugin {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	reg := vendors.NewRegistry(vendors.Deps{
		HTTPClient: d.HTTPClient,
		Profiles:   d.Profiles,
		Now:        d.Now,
	})
	factory := vendors.NewBoundVendorFactory(reg, d.Operations, d.NetworkFactory)
	factory.ResolveOp = d.ResolveOp
	factory.ResolveAccount = d.ResolveAccount

	prov := NewProvisioner(d.Writer, d.Reader, d.Cache, d.Policies, d.Logger)
	prov.Now = d.Now

	refresher := NewRefresher(d.Writer, d.Reader, reg, factory, d.Cache, d.Logger)
	refresher.Now = d.Now

	bg := NewBackgroundRefresher(d.Writer, d.Reader, reg, factory, prov.VendorLocks, d.Cache, d.Logger)
	bg.Now = d.Now

	quota := NewQuotaService(d.Writer, d.Reader, reg, factory, refresher, d.StateWriter, d.Invalidator, d.Cache, d.Logger)
	quota.Now = d.Now

	mr := &oauthcore.ModelRefetch{
		Writer:      d.Writer,
		Reader:      d.Reader,
		Invalidator: d.Invalidator,
		Providers: map[string]oauthcore.RefreshProvider{
			ProviderKey: refresher,
		},
	}

	admin := NewAdminAPI(AdminDeps{
		Writer:         d.Writer,
		Reader:         d.Reader,
		Registry:       reg,
		Factory:        factory,
		Provisioner:    prov,
		Quota:          quota,
		Refresher:      refresher,
		ModelRecovery:  mr,
		Invalidator:    d.Invalidator,
		Operations:     d.Operations,
		FeatureEnabled: d.FeatureEnabled,
		Now:            d.Now,
		Logger:         d.Logger,
	})

	return &Plugin{
		deps:      d,
		registry:  reg,
		factory:   factory,
		prov:      prov,
		refresher: refresher,
		bg:        bg,
		quota:     quota,
		admin:     admin,
	}
}

func (p *Plugin) Registry() *vendors.Registry           { return p.registry }
func (p *Plugin) Factory() *vendors.BoundVendorFactory   { return p.factory }
func (p *Plugin) Provisioner() *Provisioner              { return p.prov }
func (p *Plugin) Refresher() *Refresher                  { return p.refresher }
func (p *Plugin) BackgroundRefresher() *BackgroundRefresher { return p.bg }
func (p *Plugin) Quota() *QuotaService                   { return p.quota }
func (p *Plugin) Admin() *AdminAPI                       { return p.admin }

func (p *Plugin) ApplyFeatureToggle(ctx context.Context, enabled bool) error {
	return p.quota.ApplyFeatureToggle(ctx, enabled)
}

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "Device OAuth 通用厂商栈",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryOAuth,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapNetworkOutbound,
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapBackgroundJobs,
		},
		DefaultEnabled: true,
		Description:    "12 厂商通用设备码/PKCE 账号宿主：登录会话、隐藏站点供给、模型目录导入、5 分钟续期与配额管理。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{
		Pattern: AdminRoutePrefix,
		Mount:   p.admin.Mount,
	})
	_ = reg.ProvideService(ServiceName, p)
	return nil
}

func (p *Plugin) Start(ctx context.Context, rt pluginsdk.Runtime) error {
	if p.deps.FeatureEnabled != nil {
		if on, err := p.deps.FeatureEnabled(ctx); err == nil && on {
			if err := p.ApplyFeatureToggle(ctx, true); err != nil && p.deps.Logger != nil {
				p.deps.Logger.Warn("Device OAuth feature toggle restore failed", "error", err)
			}
		}
	}
	if err := p.bg.SyncManagedSiteHeaders(ctx); err != nil {
		p.deps.Logger.Warn("Device OAuth 启动期站点头同步失败", "error", err)
	}
	if err := p.bg.NormalizeLegacyDefaultNames(ctx); err != nil {
		p.deps.Logger.Warn("Device OAuth 启动期默认名规范化失败", "error", err)
	}
	if rt == nil {
		return nil
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{
		ID:       "device-oauth-token-refresh",
		Kind:     pluginsdk.JobInterval,
		Interval: renewalScanInterval,
		Run: func(jctx context.Context) error {
			return p.bg.RefreshDueAccounts(jctx)
		},
	})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

// BootstrapAccountModels 为尚未配置模型映射且支持聊天转发的 Device OAuth 账号自动拉取/兜底导入模型映射。
func (p *Plugin) BootstrapAccountModels(ctx context.Context, accountID string) (int, string, error) {
	acc, err := loadAccount(ctx, p.deps.Reader, accountID)
	if err != nil {
		return 0, "", err
	}
	if acc == nil || acc.IsDeleted || !acc.IsEnabled {
		return 0, "", nil
	}
	v := p.registry.Find(acc.VendorKey)
	if v == nil || v.ChatSiteConfig() == nil || acc.LinkedSiteId == "" || acc.LinkedSiteId == emptyGUID {
		return 0, "", nil
	}
	if site, _ := loadSite(ctx, p.deps.Reader, acc.LinkedSiteId); site == nil {
		return 0, "", nil
	}

	var sels []ModelSelection
	var warning string
	if v.SupportsModelFetch() {
		token, terr := p.refresher.EnsureFresh(ctx, acc.Id, false)
		if terr != nil {
			if ctx.Err() != nil {
				return 0, "", ctx.Err()
			}
			warning = v.Label() + " 账号「" + acc.DisplayName + "」令牌刷新失败，已尝试使用默认模型目录"
		} else {
			remoteVendor := v
			if p.factory != nil {
				if bound, ferr := p.factory.ForAccount(acc.VendorKey, acc.Id, acc.IsDeleted, "device-oauth-models"); ferr == nil && bound != nil {
					remoteVendor = bound
				}
			}
			var lr *time.Time
			var lrKey *string
			if acc.LastRefreshAt != nil {
				t := acc.LastRefreshAt.Time
				k := domain.FormatDbTime(t)
				lr = &t
				lrKey = &k
			}
			mr := &oauthcore.ModelRefetch{
				Writer:      p.deps.Writer,
				Reader:      p.deps.Reader,
				Invalidator: p.deps.Invalidator,
				Providers:   map[string]oauthcore.RefreshProvider{ProviderKey: p.refresher},
			}
			snap := oauthcore.NewCredentialSnapshot(ProviderKey, acc.Id, acc.LinkedSiteId, token.AccessToken, token.RefreshToken, lr, lrKey)
			raw, ferr := mr.FetchWithRecovery(ctx, snap, func(fctx context.Context, access string) (any, error) {
				ts := vendors.TokenSet{AccessToken: access, RefreshToken: token.RefreshToken, ExpiresAt: token.ExpiresAt}
				return remoteVendor.FetchModels(fctx, ts, acc.ExtraJson)
			}, false)
			if ferr != nil {
				if ctx.Err() != nil {
					return 0, "", ctx.Err()
				}
				warning = v.Label() + " 账号「" + acc.DisplayName + "」拉取远端模型失败，已尝试使用默认模型目录"
			} else if list, _ := raw.([]vendors.RemoteModel); len(list) > 0 {
				for _, m := range list {
					sels = append(sels, ModelSelection{Slug: m.Slug, DisplayName: m.DisplayName, Selected: true})
				}
			}
		}
	}
	if len(sels) == 0 {
		for _, m := range v.DefaultModels() {
			sels = append(sels, ModelSelection{Slug: m.Slug, DisplayName: m.DisplayName, Selected: true})
		}
	}
	if len(sels) == 0 {
		return 0, warning, nil
	}
	if _, err := p.prov.SyncSelectedModels(ctx, acc.Id, sels); err != nil {
		return 0, warning, err
	}
	return len(sels), warning, nil
}

var _ pluginsdk.Plugin = (*Plugin)(nil)
