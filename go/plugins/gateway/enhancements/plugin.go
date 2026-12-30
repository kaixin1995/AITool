package enhancements

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const PluginID = "aitool.gateway.enhancements"

// Deps 网关增强与统一工具/MCP 插件依赖。
type Deps struct {
	ConfigPath    string
	Vault         pluginsdk.SecretVault
	Reader        *sql.DB
	Writer        *sql.DB
	Metadata      *metadata.Cache
	Pricing       *pricing.Service
	HTTPClient    *http.Client
	LocalChat     LocalChatInvoker
	PipelineTools func() []pluginsdk.GatewayToolPlugin
	Now           func() time.Time
	Logger        *slog.Logger
}

// Plugin 网关增强插件（BudgetGate / SSE KeepAlive / InFlight / HTTP+MCP Tools）。
type Plugin struct {
	d        Deps
	settings *SettingsStore
	gate     *BudgetGate
	hook     *LifecycleHook
	admin    *AdminAPI
	tools    *toolRuntime
	search   *builtinToolPlugin
	vision   *builtinToolPlugin
}

func NewPlugin(d Deps) *Plugin {
	settings := NewSettingsStore(d.ConfigPath, d.Vault)
	gate := NewBudgetGate()
	bridge := NewVisionBridge(settings, d.LocalChat, d.Logger)
	bridge.Now = d.Now
	hook := &LifecycleHook{
		Settings: settings,
		Gate:     gate,
		Bridge:   bridge,
		Reader:   d.Reader,
		Writer:   d.Writer,
		Pricing:  d.Pricing,
		Now:      d.Now,
	}
	admin := &AdminAPI{
		Settings: settings,
		Reader:   d.Reader,
		Writer:   d.Writer,
		Now:      d.Now,
	}
	tools := &toolRuntime{d: ToolRouterDeps{
		Settings:      settings,
		Metadata:      d.Metadata,
		HTTPClient:    d.HTTPClient,
		LocalChat:     d.LocalChat,
		PipelineTools: d.PipelineTools,
	}}
	p := &Plugin{
		d:        d,
		settings: settings,
		gate:     gate,
		hook:     hook,
		admin:    admin,
		tools:    tools,
	}
	p.search = &builtinToolPlugin{
		id:     "aitool.tool.search",
		name:   pluginsdk.ToolWebSearch,
		desc:   "Search the web using the administrator-configured search service.",
		schema: []byte(searchInputSchema),
		exec: func(ctx context.Context, args json.RawMessage) (pluginsdk.ToolResult, error) {
			var in GatewayToolRequest
			_ = json.Unmarshal(args, &in)
			opts := settings.Current()
			if len(opts.SearchEndpoint) == 0 {
				return pluginsdk.ToolResult{Content: "尚未配置搜索服务。", IsError: true}, nil
			}
			raw, st, msg := tools.execSearchRaw(ctx, opts, in.Query)
			if st != http.StatusOK {
				return pluginsdk.ToolResult{Content: msg, IsError: true}, nil
			}
			return pluginsdk.ToolResult{Content: string(raw)}, nil
		},
	}
	p.vision = &builtinToolPlugin{
		id:     "aitool.tool.describe_image",
		name:   pluginsdk.ToolDescribeImage,
		desc:   "Describe an image using the administrator-configured vision route.",
		schema: []byte(describeInputSchema),
		exec: func(ctx context.Context, args json.RawMessage) (pluginsdk.ToolResult, error) {
			return pluginsdk.ToolResult{Content: string(args)}, nil
		},
	}
	return p
}

func (p *Plugin) Settings() *SettingsStore { return p.settings }
func (p *Plugin) Gate() *BudgetGate        { return p.gate }
func (p *Plugin) Hook() *LifecycleHook     { return p.hook }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "网关增强与统一工具/MCP",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryGateway,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapNetworkOutbound,
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapProxyHooks,
			pluginsdk.CapSecretsRead,
		},
		DefaultEnabled: true,
		Description:    "AccessKey 周期预算门控、在飞流量追踪、SSE 心跳保活、SearXNG 搜索、识图与无状态 MCP。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.AddHook(10, p.hook)
	reg.AddGatewayTool(p.search)
	reg.AddGatewayTool(p.vision)
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminRoutePrefix, Mount: p.admin.Mount})
	reg.MountInbound(pluginsdk.RouteMount{Pattern: "/v1", Mount: p.tools.mountV1Tools})
	reg.MountInbound(pluginsdk.RouteMount{Pattern: "/mcp", Mount: p.tools.mountMCP})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)

type builtinToolPlugin struct {
	id     string
	name   string
	desc   string
	schema []byte
	exec   func(ctx context.Context, args json.RawMessage) (pluginsdk.ToolResult, error)
}

func (t *builtinToolPlugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{ID: t.id, Name: t.name, Version: "1.0.0", Category: pluginsdk.CategoryGateway, DefaultEnabled: true}
}
func (t *builtinToolPlugin) Register(pluginsdk.Registrar) error              { return nil }
func (t *builtinToolPlugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (t *builtinToolPlugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (t *builtinToolPlugin) Stop(context.Context) error                     { return nil }
func (t *builtinToolPlugin) ToolName() string                               { return t.name }
func (t *builtinToolPlugin) Description() string                            { return t.desc }
func (t *builtinToolPlugin) InputSchema() []byte                            { return t.schema }
func (t *builtinToolPlugin) Execute(ctx context.Context, _ pluginsdk.Runtime, args json.RawMessage) (pluginsdk.ToolResult, error) {
	return t.exec(ctx, args)
}
