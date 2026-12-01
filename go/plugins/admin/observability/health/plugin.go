package health

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const PluginID = "aitool.admin.observability.health"

// Deps 插件依赖。
type Deps struct {
	Writer *sql.DB
	Reader *sql.DB
	Now    func() time.Time
}

// Plugin 模型健康监控面板插件。
type Plugin struct {
	svc *Service
}

func NewPlugin(d Deps) *Plugin {
	return &Plugin{svc: &Service{Writer: d.Writer, Reader: d.Reader, Now: d.Now}}
}

func (p *Plugin) Service() *Service { return p.svc }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "模型健康监控",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
		},
		DefaultEnabled: true,
		Description:    "48 段时间线健康看板、孤儿监控清理及跨站点无歧义调用归因。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminRoutePrefix, Mount: p.svc.Mount})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
