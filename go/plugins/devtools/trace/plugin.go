package trace

import (
	"context"
	"encoding/json"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Plugin 开发者实时调用追踪与并发/熔断面板子插件。
type Plugin struct {
	d     Deps
	store *Store
	admin *AdminAPI
	hook  *TraceHook
}

func NewPlugin(d Deps) *Plugin {
	store := d.Store
	if store == nil {
		if d.CacheDir != "" {
			store = NewStoreWithDir(d.CacheDir, d.Logger)
		} else {
			store = NewStore()
		}
	}
	d.Store = store
	return &Plugin{
		d:     d,
		store: store,
		admin: &AdminAPI{d: d},
		hook:  &TraceHook{Store: store, Metadata: d.Metadata},
	}
}

func (p *Plugin) Store() *Store      { return p.store }
func (p *Plugin) Admin() *AdminAPI   { return p.admin }
func (p *Plugin) Hook() *TraceHook   { return p.hook }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "开发者调用追踪与并发熔断",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryDevTools,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapProxyHooks,
			pluginsdk.CapBackgroundJobs,
		},
		DefaultEnabled: true,
		Description:    "本地磁盘缓存保留最近 200 条/2 小时调用追踪（页面最多展示前 100 条、4MB 正文+256MB 自动清理+敏感头脱敏）、并发占有及熔断管理。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.AddHook(20, p.hook)
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminPrefix, Mount: p.admin.Mount})
	return nil
}

func (p *Plugin) Start(_ context.Context, rt pluginsdk.Runtime) error {
	if rt != nil && p.store != nil {
		_ = rt.ScheduleJob(pluginsdk.JobSpec{
			ID:       "trace-purge",
			Kind:     pluginsdk.JobInterval,
			Interval: 5 * time.Minute,
			Run: func(context.Context) error {
				p.store.PurgeExpired()
				return nil
			},
		})
	}
	return nil
}
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
