package inbound

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// ResponsesPlugin OpenAI Responses API 兼容入站插件：
// POST /v1/responses、POST /v1/responses/compact、GET /v1/responses (WebSocket)。
type ResponsesPlugin struct {
	d Deps
}

// NewResponses 构造 Responses 入站插件。
func NewResponses(d Deps) *ResponsesPlugin {
	return &ResponsesPlugin{d: d}
}

func (p *ResponsesPlugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:             "aitool.inbound.responses",
		Name:           "OpenAI Responses Inbound",
		Version:        "0.1.0",
		Category:       pluginsdk.CategoryProxy,
		DefaultEnabled: true,
		Description:    "OpenAI /v1/responses, /v1/responses/compact and WebSocket inbound gateway",
	}
}

func (p *ResponsesPlugin) Register(reg pluginsdk.Registrar) error {
	reg.MountInbound(pluginsdk.RouteMount{Pattern: "/v1", Mount: p.mountRoutes})
	return nil
}

func (p *ResponsesPlugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *ResponsesPlugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *ResponsesPlugin) Stop(context.Context) error                    { return nil }

func (p *ResponsesPlugin) mountRoutes(r chi.Router) {
	r.Post("/responses", p.handleResponses)
	r.Get("/responses", p.handleResponsesWebSocket)
	r.Post("/responses/compact", p.handleResponsesCompact)
}

func (p *ResponsesPlugin) handleResponses(w http.ResponseWriter, r *http.Request) {
	p.handleResponsesCore(w, r, false)
}

func (p *ResponsesPlugin) handleResponsesCompact(w http.ResponseWriter, r *http.Request) {
	p.handleResponsesCore(w, r, true)
}

func (p *ResponsesPlugin) handleResponsesCore(w http.ResponseWriter, r *http.Request, isCompact bool) {
	pipe := newPipeline(p.d)
	ak, ok := pipe.authenticateKey(w, r, false)
	if !ok {
		return
	}
	rawBody, err := readLimitedBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Failed to read request body.", "invalid_request_error")
		return
	}

	var root map[string]any
	if json.Unmarshal(rawBody, &root) != nil || root == nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON request body.", "invalid_request_error")
		return
	}
	modelName := strings.TrimSpace(stringValue(root["model"]))
	if modelName == "" {
		writeError(w, http.StatusBadRequest, "请求体缺少 model 字段，请指定要调用的模型名称", "invalid_request_error")
		return
	}
	if !pipe.checkAllowedRouteModel(w, ak, modelName, false) {
		return
	}

	// G5.3：必须在任何剥离或本地压缩展开之前从原始字节解析上游引用归属，并按策略处置未知条目家族。
	rt := pipe.loadRuntimeSettings(r.Context())
	unknownItemPolicy := ParseUnknownItemPolicy(rt.EffectiveResponsesUnknownItemPolicy())
	var restriction *ReferenceRestriction
	var unknownFamilies []UnknownItemFamily
	if pipe.d.RefGuard != nil {
		res, refErr := pipe.d.RefGuard.ResolveRequestDetailed(r.Context(), ak.Id, rawBody, unknownItemPolicy)
		if refErr != nil {
			safeCode := SafeReferenceCode(refErr.Code)
			pipe.recordGatewayRejection(r.Context(), r, newUUIDv7String(), "Responses", modelName, rawBody, refErr.HTTPStatus(), safeCode, refErr.Diagnostic)
			writeJSON(w, refErr.HTTPStatus(), map[string]any{
				"error": map[string]any{
					"type":    "invalid_request_error",
					"code":    safeCode,
					"message": refErr.Message,
				},
			})
			return
		}
		restriction = res.Restriction
		unknownFamilies = res.UnknownFamilies
		if len(unknownFamilies) > 0 {
			slog.Warn("Responses unknown item families admitted (policy=warn)",
				"model", modelName, "compact", isCompact, "families", FormatUnknownFamilies(unknownFamilies))
			pipe.recordUnknownItemsAdmitted(r.Context(), r, newUUIDv7String(), "Responses", modelName, rawBody, unknownFamilies)
		}
	}

	hasCompactTrig := !isCompact && pipe.d.Converters != nil && pipe.d.Converters.Compact != nil &&
		pipe.d.Converters.Compact.HasCompactionTrigger != nil && pipe.d.Converters.Compact.HasCompactionTrigger(rawBody)

	enableStreaming := false
	if !isCompact {
		if b, ok := root["stream"].(bool); ok {
			enableStreaming = b
		}
	}

	pipe.execute(r.Context(), w, r, ak, &inboundRequest{
		ClientProtocol:  "Responses",
		ModelName:       modelName,
		RawBody:         rawBody,
		EnableStreaming: enableStreaming,
		ReasoningEffort: extractReasoningEffortFromMap(root),
		Source:          resolveSource(r),
		IsCompact:       isCompact,
		HasCompactTrig:  hasCompactTrig,
		Restriction:     restriction,
		UnknownFamilies: unknownFamilies,
		IncomingHeaders: r.Header,
	})
}
