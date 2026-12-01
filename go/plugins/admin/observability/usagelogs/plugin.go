package usagelogs

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const PluginID = "aitool.admin.observability.usagelogs"

// Deps 插件依赖。
type Deps struct {
	Writer  *sql.DB
	Reader  *sql.DB
	Pricing *pricing.Service
	Now     func() time.Time
	Logger  *slog.Logger
}

// Plugin 用量日志、回退分析与每日保留清理插件。
type Plugin struct {
	usage     *UsageLogsService
	fallback  *RouteFallbackService
	retention *RetentionService
	scheduler *PruneScheduler
	logger    *slog.Logger
}

func NewPlugin(d Deps) *Plugin {
	l := d.Logger
	if l == nil {
		l = slog.Default()
	}
	u := &UsageLogsService{Reader: d.Reader, Pricing: d.Pricing, Now: d.Now, Logger: l}
	fb := &RouteFallbackService{Reader: d.Reader}
	ret := &RetentionService{Writer: d.Writer, Reader: d.Reader, Now: d.Now, Logger: l}
	sched := &PruneScheduler{Service: ret, NowLocal: d.Now, Logger: l, PruneHourLocal: defaultPruneHourLocal}
	return &Plugin{usage: u, fallback: fb, retention: ret, scheduler: sched, logger: l}
}

func (p *Plugin) UsageLogs() *UsageLogsService     { return p.usage }
func (p *Plugin) RouteFallback() *RouteFallbackService { return p.fallback }
func (p *Plugin) Retention() *RetentionService     { return p.retention }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "用量日志与回退分析",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapBackgroundJobs,
		},
		DefaultEnabled: true,
		Description:    "用量日志分页过滤计价、请求回退链路事件追踪及每日 03:00 日志清理。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminUsageLogsPrefix, Mount: p.usage.Mount})
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminRouteFallbackPrefix, Mount: p.fallback.Mount})
	return nil
}

func (p *Plugin) Start(_ context.Context, rt pluginsdk.Runtime) error {
	if rt == nil {
		return nil
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{
		ID:       "usage-log-retention-prune",
		Kind:     pluginsdk.JobInterval,
		Interval: time.Hour,
		Run:      p.scheduler.Tick,
	})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
