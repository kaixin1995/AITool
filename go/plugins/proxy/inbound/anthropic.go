package inbound

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

// AnthropicPlugin Anthropic Messages 兼容入站插件（POST /v1/messages、POST /v1/messages/count_tokens）。
type AnthropicPlugin struct {
	d Deps
}

// NewAnthropic 构造 Anthropic 入站插件。
func NewAnthropic(d Deps) *AnthropicPlugin {
	return &AnthropicPlugin{d: d}
}

func (p *AnthropicPlugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:             "aitool.inbound.anthropic",
		Name:           "Anthropic Messages Inbound",
		Version:        "0.1.0",
		Category:       pluginsdk.CategoryProxy,
		DefaultEnabled: true,
		Description:    "Anthropic /v1/messages and /v1/messages/count_tokens inbound gateway",
	}
}

func (p *AnthropicPlugin) Register(reg pluginsdk.Registrar) error {
	reg.MountInbound(pluginsdk.RouteMount{Pattern: "/v1", Mount: p.mountRoutes})
	return nil
}

func (p *AnthropicPlugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *AnthropicPlugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *AnthropicPlugin) Stop(context.Context) error                    { return nil }

func (p *AnthropicPlugin) mountRoutes(r chi.Router) {
	r.Post("/messages", p.handleMessages)
	r.Post("/messages/count_tokens", p.handleCountTokens)
}

func (p *AnthropicPlugin) handleMessages(w http.ResponseWriter, r *http.Request) {
	pipe := newPipeline(p.d)
	ak, ok := pipe.authenticateKey(w, r, true)
	if !ok {
		return
	}
	rawBody, err := readLimitedBody(r)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Failed to read request body.")
		return
	}
	var root map[string]any
	if json.Unmarshal(rawBody, &root) != nil || root == nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON request body.")
		return
	}
	modelName := strings.TrimSpace(stringValue(root["model"]))
	if modelName == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required.")
		return
	}
	if !pipe.checkAllowedRouteModel(w, ak, modelName, true) {
		return
	}

	enableStreaming := false
	if b, ok := root["stream"].(bool); ok {
		enableStreaming = b
	}

	pipe.execute(r.Context(), w, r, ak, &inboundRequest{
		ClientProtocol:  "Anthropic",
		ModelName:       modelName,
		RawBody:         rawBody,
		EnableStreaming: enableStreaming,
		ReasoningEffort: extractAnthropicThinkingEffort(root),
		Source:          resolveSource(r),
		IncomingHeaders: r.Header,
		AnthropicErrFmt: true,
	})
}

func (p *AnthropicPlugin) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	pipe := newPipeline(p.d)
	ak, ok := pipe.authenticateKey(w, r, true)
	if !ok {
		return
	}
	rawBody, err := readLimitedBody(r)
	if err != nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Failed to read request body.")
		return
	}
	var root map[string]any
	if json.Unmarshal(rawBody, &root) != nil || root == nil {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Invalid JSON request body.")
		return
	}
	modelName := strings.TrimSpace(stringValue(root["model"]))
	if modelName == "" {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "model is required.")
		return
	}
	if !pipe.checkAllowedRouteModel(w, ak, modelName, true) {
		return
	}

	// 若命中原生 Anthropic 上游且非受限目标，优先透传上游 count_tokens，失败后退回本地精确估算。
	// 严格遵守可用时间窗、出口代理隔离（fail-closed）、OAuth 凭据刷新与并发闸门。
	if pipe.d.Cache != nil && pipe.d.Forwarder != nil {
		if routes, rerr := pipe.d.Cache.GetRouteTargets(r.Context(), modelName); rerr == nil {
			now := time.Now()
			for _, cand := range routes {
				if !metadata.IsTargetAvailable(now, cand) {
					continue
				}
				if p.d.Circuits != nil && p.d.Circuits.IsBlocked(cand.CircuitKey) {
					continue
				}
				actualProto := cand.ResolveProtocolForClient("Anthropic")
				if !strings.EqualFold(actualProto, "Anthropic") {
					continue
				}
				// 并发控制（非阻塞快速尝试）
				var releaseSlot func()
				if p.d.Concurrency != nil && cand.MaxConcurrency > 0 {
					limitKey := cand.SiteId + "|" + cand.SiteKeyId + "|" + cand.SiteModelName
					slot := p.d.Concurrency.Acquire(r.Context(), limitKey, cand.MaxConcurrency, proxycore.AcquireMode(0), 0)
					if !slot.Acquired {
						continue
					}
					releaseSlot = slot.Release
				}
				// OAuth 凭据解析（失败时 fail-closed，跳过该候选）
				apiKey := cand.ApiKey
				if p.d.OAuth != nil {
					lease, lerr := p.d.OAuth.ResolveCredential(r.Context(), cand)
					if lerr != nil {
						if releaseSlot != nil {
							releaseSlot()
						}
						continue
					}
					if lease != nil && strings.TrimSpace(lease.APIKey) != "" {
						apiKey = lease.APIKey
					}
				}
				// 出口代理 fail-closed
				var egressClient *http.Client
				var releaseEgress func()
				if p.d.Egress != nil {
					eg, egErr := p.d.Egress.ResolveForForward(r.Context(), cand, "proxy")
					if egErr != nil {
						if releaseSlot != nil {
							releaseSlot()
						}
						continue
					}
					egressClient = eg.Client
					releaseEgress = eg.Release
				}
				isAnti := isGoogleManagedTarget(cand.BaseUrl, cand.ManagedSource)
				bodyCopy := rewriteModelField(rawBody, cand.SiteModelName)
				hdrs, _ := resolveCandidateHeaders(cand, actualProto, isAnti, r.Header, pipe.d.HeaderProfiles, bodyCopy)
				res := pipe.d.Forwarder.Forward(r.Context(), &proxycore.ForwardRequest{
					TargetBaseURL:         cand.BaseUrl,
					EndpointPathMode:      cand.EndpointPathMode,
					TargetPath:            "messages/count_tokens",
					TargetAPIKey:          apiKey,
					ProtocolType:          "Anthropic",
					TargetModelName:       cand.SiteModelName,
					PreparedRequestBody:   bodyCopy,
					RequestTimeoutSeconds: 15,
					ForwardHeaders:        hdrs,
					ManagedSource:         cand.ManagedSource,
					IsGoogleAccount:       isAnti,
					Client:                egressClient,
				})
				if releaseEgress != nil {
					releaseEgress()
				}
				if releaseSlot != nil {
					releaseSlot()
				}
				if res != nil && res.Success && len(res.Body) > 0 {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusOK)
					_, _ = w.Write(res.Body)
					return
				}
				break
			}
		}
	}

	writeJSON(w, http.StatusOK, map[string]any{
		"input_tokens": estimateAnthropicInputTokens(root),
	})
}

func estimateAnthropicInputTokens(root map[string]any) int {
	chars := 0
	if sys := root["system"]; sys != nil {
		chars += countTextChars(sys)
	}
	if msgs, ok := root["messages"].([]any); ok {
		for _, m := range msgs {
			chars += countTextChars(m) + 12
		}
	}
	if tools, ok := root["tools"].([]any); ok {
		for _, t := range tools {
			chars += countTextChars(t) + 20
		}
	}
	est := (chars + 2) / 3
	if est < 1 {
		return 1
	}
	return est
}

func countTextChars(node any) int {
	switch v := node.(type) {
	case string:
		return utf8.RuneCountInString(v)
	case []any:
		sum := 0
		for _, it := range v {
			sum += countTextChars(it)
		}
		return sum
	case map[string]any:
		sum := 0
		for k, val := range v {
			if k == "text" || k == "content" || k == "thinking" || k == "name" || k == "description" {
				sum += countTextChars(val)
			} else if k == "input_schema" || k == "input" {
				b, _ := json.Marshal(val)
				sum += len(b)
			}
		}
		return sum
	default:
		return 0
	}
}

func extractAnthropicThinkingEffort(root map[string]any) string {
	if eff := extractReasoningEffortFromMap(root); eff != "" {
		return eff
	}
	if outCfg, ok := root["output_config"].(map[string]any); ok {
		if eff, ok := outCfg["effort"].(string); ok {
			return strings.TrimSpace(eff)
		}
	}
	return ""
}
