package chat

import (
	"context"
	"encoding/json"
	"log/slog"
	"time"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Deps 在线调试对话插件依赖。
type Deps struct {
	Metadata       *metadata.Cache
	Executor       TargetExecutor
	Circuit        CircuitRecorder
	SessionFactory StreamSessionFactory
	RecordLog      UsageRecorder
	Now            func() time.Time
	Logger         *slog.Logger
}

// Plugin 在线调试对话管理面插件。
type Plugin struct {
	svc   *Service
	admin *AdminAPI
}

func NewPlugin(d Deps) *Plugin {
	l := d.Logger
	if l == nil {
		l = slog.Default()
	}
	svc := &Service{
		Metadata:       d.Metadata,
		Executor:       d.Executor,
		Circuit:        d.Circuit,
		SessionFactory: d.SessionFactory,
		RecordLog:      d.RecordLog,
		Now:            d.Now,
		Logger:         l,
	}
	admin := NewAdminAPI(svc, l)
	return &Plugin{svc: svc, admin: admin}
}

func (p *Plugin) Service() *Service { return p.svc }
func (p *Plugin) Admin() *AdminAPI  { return p.admin }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "在线调试对话与流式回放",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryAdmin,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapNetworkOutbound,
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
		},
		DefaultEnabled: true,
		Description:    "支持单站点直发、路由自动回退、思考链路解析与 OpenAI/Anthropic/Responses/Gemini 流式调试。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminChatPrefix, Mount: p.admin.Mount})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
