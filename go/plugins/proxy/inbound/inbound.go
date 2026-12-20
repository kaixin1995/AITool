// Package inbound OpenAI 兼容入站插件（G3.6）：
// /v1/chat/completions、/v1/completions、/v1/embeddings、/v1/models——
// AccessKey 认证 → 路由展开（缓存）→ 白名单/时间窗/熔断/并发过滤 →
// 故障转移循环（首块写出不回退）→ 转发引擎 → 遥测批写 → 熔断回写。
package inbound

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	core "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

// Deps 入站依赖（宿主装配）。
type Deps struct {
	Cache          *metadata.Cache
	Circuits       *core.CircuitStore
	Concurrency    *core.ConcurrencyLimiter
	Forwarder      *core.Forwarder
	Telemetry      *core.UsageLogWriter
	Reader         *sql.DB
	Policy         *core.CandidatePolicy
	Converters     *protocore.ConverterRegistry
	Egress         EgressResolver
	SessionGuard   SessionGuard
	RefGuard       ReferenceGuard
	OAuth             OAuthCoordinator
	HeaderProfiles    HeaderProfileSource
	TraceHook         UsageTraceHook
	GatewayDiag       GatewayDiagHook
	PipelineHooks     func() []pluginsdk.ProxyLifecycleHook
	DeclarativeCompat func(model string) []protocore.CompatibilityRule
	Logger            *slog.Logger
}

func logOrDefault(l *slog.Logger) *slog.Logger {
	if l != nil {
		return l
	}
	return slog.Default()
}

// Plugin 入站协议插件（扩展点 2）。
type Plugin struct {
	d Deps
}

func New(d Deps) *Plugin { return &Plugin{d: d} }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: "aitool.inbound.openai", Name: "OpenAI 入站", Version: "1.0.0",
		Category:       pluginsdk.CategoryProxy,
		Capabilities:   []pluginsdk.Capability{pluginsdk.CapProxyHooks},
		DefaultEnabled: true,
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountInbound(pluginsdk.RouteMount{Pattern: "/v1", Mount: p.mountRoutes})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)

func (p *Plugin) mountRoutes(r chi.Router) {
	r.Get("/models", p.handleModels)
	r.Get("/models/{modelId}", p.handleModelDetail)
	r.Post("/chat/completions", p.handleChatCompletionsV2)
	r.Post("/completions", p.handleCompletionsV2)
	r.Post("/embeddings", p.handleEmbeddingsV2)
}

// ---- 工具 ----

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeError(w http.ResponseWriter, status int, message, errType string) {
	writeErrorWithCode(w, status, message, errType, nil)
}

func writeErrorWithCode(w http.ResponseWriter, status int, message, errType string, code any) {
	if w == nil {
		return
	}
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": message, "type": errType, "code": code},
	})
}

// resolveToken 提取访问令牌（Authorization Bearer 优先；x-api-key 兼容 Anthropic 客户端）。
func resolveToken(r *http.Request) string {
	auth := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
		return strings.TrimSpace(auth[7:])
	}
	if k := r.Header.Get("x-api-key"); k != "" {
		return strings.TrimSpace(k)
	}
	return ""
}

// resolveSource 来源识别（X-AITool-Source 优先；UA 关键字兜底；对齐 .NET）。
func resolveSource(r *http.Request) string {
	if v := strings.TrimSpace(r.Header.Get("X-AITool-Source")); v != "" {
		return core.SanitizeSource(v)
	}
	ua := strings.ToLower(r.UserAgent())
	switch {
	case strings.Contains(ua, "claude"):
		return "claude-code"
	case strings.Contains(ua, "codex"):
		return "codex"
	case strings.Contains(ua, "opencode") || strings.Contains(ua, "open-code"):
		return "open-code"
	case strings.Contains(ua, "zcode"):
		return "zcode"
	case strings.Contains(ua, "deepseek-harness"):
		return "deepseek-harness"
	}
	return "proxy"
}

// ---- /v1/models ----

func isAnthropicModelsRequest(r *http.Request) bool {
	return strings.TrimSpace(r.Header.Get("x-api-key")) != "" ||
		strings.TrimSpace(r.Header.Get("anthropic-version")) != ""
}

func (p *Plugin) handleModels(w http.ResponseWriter, r *http.Request) {
	env, ok := p.authenticate(w, r)
	if !ok {
		return
	}
	models, err := p.d.Cache.GetEnabledRouteModels(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "internal_error")
		return
	}
	if isAnthropicModelsRequest(r) {
		items := make([]map[string]any, 0, len(models))
		for _, m := range models {
			if !allowedModel(env, m.ModelName) {
				continue
			}
			display := m.DisplayName
			if strings.TrimSpace(display) == "" {
				display = m.ModelName
			}
			items = append(items, map[string]any{
				"id":           m.ModelName,
				"type":         "model",
				"display_name": display,
				"created_at":   m.CreatedAt.UTC().Format("2006-01-02T15:04:05Z"),
			})
		}
		var firstID, lastID *string
		if len(items) > 0 {
			s0, _ := items[0]["id"].(string)
			sN, _ := items[len(items)-1]["id"].(string)
			firstID, lastID = &s0, &sN
		}
		writeJSON(w, http.StatusOK, map[string]any{
			"data":     items,
			"has_more": false,
			"first_id": firstID,
			"last_id":  lastID,
		})
		return
	}
	items := make([]map[string]any, 0, len(models))
	for _, m := range models {
		if !allowedModel(env, m.ModelName) {
			continue
		}
		items = append(items, map[string]any{
			"id":       m.ModelName,
			"object":   "model",
			"created":  m.CreatedAt.Unix(),
			"owned_by": "aitool",
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"object": "list", "data": items})
}

func (p *Plugin) handleModelDetail(w http.ResponseWriter, r *http.Request) {
	env, ok := p.authenticate(w, r)
	if !ok {
		return
	}
	modelID := chi.URLParam(r, "modelId")
	if !allowedModel(env, modelID) {
		writeError(w, http.StatusForbidden, "无权访问该模型", "route_forbidden")
		return
	}
	targets, err := p.d.Cache.GetRouteTargets(r.Context(), modelID)
	if err != nil || len(targets) == 0 {
		writeError(w, http.StatusForbidden, "模型不存在", "model_not_found")
		return
	}
	if isAnthropicModelsRequest(r) {
		writeJSON(w, http.StatusOK, map[string]any{
			"id":           modelID,
			"type":         "model",
			"display_name": modelID,
			"created_at":   "2025-01-01T00:00:00Z",
		})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id": modelID, "object": "model", "created": 0, "owned_by": "aitool",
	})
}

// authEnvelope 认证通过后的上下文。
type authEnvelope struct {
	AccessKey *domain.ProxyAccessKey
	Source    string
}

// allowedModel AccessKey 路由白名单（空=全部；大小写不敏感；非空但 JSON 损坏时 fail-closed）。
func allowedModel(env *authEnvelope, modelName string) bool {
	if env == nil || env.AccessKey == nil {
		return false
	}
	raw := strings.TrimSpace(env.AccessKey.AllowedRouteNames)
	if raw == "" {
		return true
	}
	var arr []string
	if err := json.Unmarshal([]byte(raw), &arr); err != nil {
		return false
	}
	if len(arr) == 0 {
		return true
	}
	want := strings.ToLower(strings.TrimSpace(modelName))
	for _, a := range arr {
		if strings.EqualFold(strings.TrimSpace(a), want) {
			return true
		}
	}
	return false
}

func parseAllowed(jsonStr string) map[string]bool {
	out := map[string]bool{}
	if strings.TrimSpace(jsonStr) == "" {
		return out
	}
	var arr []string
	if json.Unmarshal([]byte(jsonStr), &arr) == nil {
		for _, a := range arr {
			if k := strings.ToLower(strings.TrimSpace(a)); k != "" {
				out[k] = true
			}
		}
	}
	return out
}

func (p *Plugin) authenticate(w http.ResponseWriter, r *http.Request) (*authEnvelope, bool) {
	token := resolveToken(r)
	key, err := p.d.Cache.ValidateAccessKey(r.Context(), token)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "认证查询失败", "internal_error")
		return nil, false
	}
	if key == nil {
		writeErrorWithCode(w, http.StatusUnauthorized, "无效的访问密钥", "authentication_error", "invalid_access_key")
		return nil, false
	}
	return &authEnvelope{AccessKey: key, Source: resolveSource(r)}, true
}
