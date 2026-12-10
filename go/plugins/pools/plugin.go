package pools

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	PluginID    = "aitool.pools"
	ServiceName = "account.pools"
)

// PluginDeps 宿主依赖。
type PluginDeps struct {
	Writer         *sql.DB
	Reader         *sql.DB
	Cache          CacheInvalidator
	DeviceVendors  func() []VendorDescriptor
	FeatureEnabled func(ctx context.Context) (bool, error)
	VendorResolver VendorResolver
	Bootstrapper   ModelBootstrapper
	Now            func() time.Time
	Logger         *slog.Logger
}

// Plugin 生成式号池插件。
type Plugin struct {
	deps      PluginDeps
	sync      *SyncService
	reconcile *ReconciliationService
	admin     *AdminAPI
}

// NewPlugin 构造号池插件。
func NewPlugin(d PluginDeps) *Plugin {
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.Logger == nil {
		d.Logger = slog.Default()
	}
	syncSvc := NewSyncService(d.Writer, d.Reader, d.Cache, d.Logger)
	syncSvc.Now = d.Now
	syncSvc.VendorResolver = d.VendorResolver
	syncSvc.Bootstrapper = d.Bootstrapper
	rec := NewReconciliationService(syncSvc, d.Logger)
	admin := NewAdminAPI(syncSvc, rec, d.DeviceVendors, d.FeatureEnabled, d.Logger)
	return &Plugin{deps: d, sync: syncSvc, reconcile: rec, admin: admin}
}

func (p *Plugin) Sync() *SyncService                   { return p.sync }
func (p *Plugin) Reconciliation() *ReconciliationService { return p.reconcile }
func (p *Plugin) Admin() *AdminAPI                       { return p.admin }

// SetVendorResolver 注入模型厂商解析器（宿主在 vendorcatalog 初始化后调用）。
func (p *Plugin) SetVendorResolver(r VendorResolver) {
	if p != nil && p.sync != nil {
		p.sync.VendorResolver = r
	}
}

// SetBootstrapper 注入缺失模型自动引导器（宿主在各 OAuth/站点插件装配完成后调用）。
func (p *Plugin) SetBootstrapper(b ModelBootstrapper) {
	if p != nil && p.sync != nil {
		p.sync.Bootstrapper = b
	}
}

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "生成式账号池",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapBackgroundJobs,
		},
		DefaultEnabled: true,
		Description:    "多厂商同模型账号打包、冲突安全生成托管路由规则与 5 秒一致性后台对账。",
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

func (p *Plugin) Start(_ context.Context, rt pluginsdk.Runtime) error {
	if rt == nil {
		return nil
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{
		ID:       "account-pool-reconcile",
		Kind:     pluginsdk.JobInterval,
		Interval: reconcileInterval,
		Run: func(jctx context.Context) error {
			return p.reconcile.RunOnce(jctx)
		},
	})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
