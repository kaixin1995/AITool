package analytics

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	PluginID    = "aitool.admin.observability.analytics"
	ServiceName = "admin.analytics"
)

// Deps 插件依赖。
type Deps struct {
	Reader     *sql.DB
	Pricing    *pricing.Service
	WaitBudget time.Duration
	Now        func() time.Time
	Logger     *slog.Logger
}

// Plugin 多维分析统计插件。
type Plugin struct {
	exec *BackgroundExecutor
	svc  *Service
}

func NewPlugin(d Deps) *Plugin {
	l := d.Logger
	if l == nil {
		l = slog.Default()
	}
	exec := NewBackgroundExecutor()
	svc := &Service{
		Reader:     d.Reader,
		Pricing:    d.Pricing,
		Executor:   exec,
		WaitBudget: d.WaitBudget,
		Now:        d.Now,
		Logger:     l,
	}
	return &Plugin{exec: exec, svc: svc}
}

func (p *Plugin) Service() *Service           { return p.svc }
func (p *Plugin) Executor() *BackgroundExecutor { return p.exec }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "多维统计分析",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapAdminRoutes,
		},
		DefaultEnabled: true,
		Description:    "多维汇总、趋势分桶、错误分类/延迟百分位及 64 条/20s 后台有界执行器。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminRoutePrefix, Mount: p.svc.Mount})
	_ = reg.ProvideService(ServiceName, p.svc)
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error {
	if p.exec != nil {
		p.exec.Close()
	}
	return nil
}

var _ pluginsdk.Plugin = (*Plugin)(nil)
