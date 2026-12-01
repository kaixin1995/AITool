package inspection

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	PluginID    = "aitool.oauth.inspection"
	ServiceName = "oauth.inspection"
)

// PluginDeps 统一巡检插件依赖。
type PluginDeps struct {
	Service *Service
	Logger  *slog.Logger
}

// Plugin 统一 OAuth 配额巡检插件（负责 10s 心跳调度 + Codex/OAuth inspection HTTP 处理器）。
type Plugin struct {
	svc    *Service
	logger *slog.Logger
}

// NewPlugin 创建插件。
func NewPlugin(d PluginDeps) *Plugin {
	l := d.Logger
	if l == nil {
		l = slog.Default()
	}
	return &Plugin{svc: d.Service, logger: l}
}

func (p *Plugin) Service() *Service { return p.svc }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "OAuth 账号配额巡检",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryOAuth,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapBackgroundJobs,
		},
		DefaultEnabled: true,
		Description:    "10 秒心跳 + 40-60 分钟随机复查日程 + 8% 滞回恢复与缓存命中优化。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	_ = reg.ProvideService(ServiceName, p)
	return nil
}

func (p *Plugin) Start(_ context.Context, rt pluginsdk.Runtime) error {
	if rt == nil || p.svc == nil {
		return nil
	}
	return rt.ScheduleJob(pluginsdk.JobSpec{
		ID:       "oauth-quota-inspection",
		Kind:     pluginsdk.JobInterval,
		Interval: tickInterval,
		Run: func(ctx context.Context) error {
			return p.svc.Tick(ctx)
		},
	})
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)

// HTTPHandler 提供与 .NET CodexApiController 对齐的裸 JSON 巡检端点实现。
type HTTPHandler struct {
	Svc *Service
}

func (h HTTPHandler) Run(w http.ResponseWriter, r *http.Request) {
	force := ParseBoolParam(r, "force")
	res, err := h.Svc.RunManual(r.Context(), force)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	mvcbind.WriteJSON(w, http.StatusOK, mvcbind.JSONContentType, res)
}

func (h HTTPHandler) Status(w http.ResponseWriter, _ *http.Request) {
	mvcbind.WriteJSON(w, http.StatusOK, mvcbind.JSONContentType, h.Svc.GetStatus())
}

func (h HTTPHandler) LastRun(w http.ResponseWriter, _ *http.Request) {
	lr := h.Svc.GetLastRun()
	if lr == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	mvcbind.WriteJSON(w, http.StatusOK, mvcbind.JSONContentType, lr)
}

func (h HTTPHandler) Logs(w http.ResponseWriter, _ *http.Request) {
	mvcbind.WriteJSON(w, http.StatusOK, mvcbind.JSONContentType, h.Svc.GetLogs())
}
