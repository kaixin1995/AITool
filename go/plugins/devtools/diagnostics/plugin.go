package diagnostics

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

// TargetExecutor 解耦单目标非流式转发端口（由 proxywiring 适配 proxy/inbound.ForwardTarget）。
type TargetExecutor interface {
	Forward(ctx context.Context, clientProto, actualProto string, target *metadata.RouteTarget, rawBody []byte, timeoutSec int) (success bool, statusCode int, body []byte, durationMs int64, errMsg string)
}

// Deps diagnostics 子插件依赖。
type Deps struct {
	Reader               storage.DBTX
	Writer               *sql.DB
	Metadata             *metadata.Cache
	Bus                  EventPublisher
	UpdateCircuitOptions func(blockDuration time.Duration, failThreshold int)
	Dumps                DumpProvider
	SnapshotsPath        string
	Converters           *protocore.ConverterRegistry
	Executor             TargetExecutor
}

type AiDiagnoseRequest struct {
	ModelID              string             `json:"modelId"`
	MappingID            string             `json:"mappingId"`
	EnableReasoning      bool               `json:"enableReasoning"`
	ReasoningEffort      string             `json:"reasoningEffort"`
	Mode                 string             `json:"mode"`
	ClientProtocol       string             `json:"clientProtocol"`
	RequestPath          string             `json:"requestPath"`
	RequestModel         string             `json:"requestModel"`
	AttemptedModel       string             `json:"attemptedModel"`
	TargetSiteID         string             `json:"targetSiteId"`
	TargetSiteName       string             `json:"targetSiteName"`
	UpstreamProtocolType string             `json:"upstreamProtocolType"`
	ForwardingMode       string             `json:"forwardingMode"`
	StatusCode           int                `json:"statusCode"`
	TotalDurationMs      int64              `json:"totalDurationMs"`
	IsStreaming          bool               `json:"isStreaming"`
	ErrorMessage         string             `json:"errorMessage"`
	OriginalRequestBody  string             `json:"originalRequestBody"`
	PreparedRequestBody  string             `json:"preparedRequestBody"`
	DumpFileNames        []string           `json:"dumpFileNames"`
	IncludeRecentDumps   bool               `json:"includeRecentDumps"`
	TraceSummaries       []TraceDiagSummary `json:"traceSummaries"`
}

type AutoDiagnoseLoopRequest struct {
	DiagnosticModelID          string `json:"diagnosticModelId"`
	DiagnosticMappingID        string `json:"diagnosticMappingId"`
	EnableReasoning            bool   `json:"enableReasoning"`
	ReasoningEffort            string `json:"reasoningEffort"`
	TargetSiteID               string `json:"targetSiteId"`
	TargetSiteName             string `json:"targetSiteName"`
	TargetBaseURL              string `json:"targetBaseUrl"`
	TargetAPIKey               string `json:"targetApiKey"`
	TargetEndpointPathMode     string `json:"targetEndpointPathMode"`
	TargetModelName            string `json:"targetModelName"`
	SourceProtocol             string `json:"sourceProtocol"`
	TargetProtocol             string `json:"targetProtocol"`
	OriginalRequestBody        string `json:"originalRequestBody"`
	InitialPreparedRequestBody string `json:"initialPreparedRequestBody"`
	InitialErrorResponse       string `json:"initialErrorResponse"`
	InitialStatusCode          int    `json:"initialStatusCode"`
	MaxRounds                  int    `json:"maxRounds"`
}

type AdminAPI struct {
	d         Deps
	snapshots *configSnapshotStore
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Post("/protocol-diagnostics", a.runProtocolDiagnostics)
	r.Post("/ai-diagnose", a.runAiDiagnose)
	r.Post("/auto-diagnose-loop", a.runAutoDiagnoseLoop)
	r.Post("/ai-config-proposals/apply", a.applyAiConfigProposals)
	r.Get("/ai-config-snapshots", a.listAiConfigSnapshots)
	r.Post("/ai-config-snapshots/{snapshotId}/revert", a.revertAiConfigSnapshot)
}

func (a *AdminAPI) enabled(ctx context.Context) bool {
	if a.d.Metadata == nil {
		return true
	}
	rt, err := a.d.Metadata.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return true
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperProtocolDiagnosticsEnabled
}

func (a *AdminAPI) aiAdvisorEnabled(ctx context.Context) bool {
	if a.d.Metadata == nil {
		return true
	}
	rt, err := a.d.Metadata.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return true
	}
	return rt.DeveloperFeaturesEnabled &&
		(rt.DeveloperProtocolDiagnosticsEnabled || rt.DeveloperFailureDumpEnabled || rt.DeveloperTraceEnabled)
}

func (a *AdminAPI) runProtocolDiagnostics(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var req ProtocolDiagnosticsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("payload 不是合法 JSON", "invalid_json"))
		return
	}
	if errMsg, errCode := ValidateDiagnosticsRequest(req); errMsg != "" {
		writeJSON(w, http.StatusBadRequest, domain.Failure(errMsg, errCode))
		return
	}
	res := RunProtocolDiagnostics(req, a.d.Converters)
	writeJSON(w, http.StatusOK, domain.OK[any](res))
}

func (a *AdminAPI) runAiDiagnose(w http.ResponseWriter, r *http.Request) {
	if !a.aiAdvisorEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var req AiDiagnoseRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}

	target, errMsg := a.resolveDiagTarget(r.Context(), req.ModelID, req.MappingID)
	if errMsg != "" {
		if errMsg == "invalid_model" {
			writeJSON(w, http.StatusBadRequest, domain.Failure("请选择用于诊断的 AI 模型", "invalid_model"))
			return
		}
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": errMsg}))
		return
	}
	if a.d.Executor == nil {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "诊断执行器不可用"}))
		return
	}

	diagCtx := a.collectDiagnosticContext(r.Context(), req)
	prompt := buildConfigAdvisorPrompt(req, diagCtx)
	if req.EnableReasoning && strings.TrimSpace(req.ReasoningEffort) != "" {
		tCopy := *target
		tCopy.OverrideReasoningEffort = strings.TrimSpace(req.ReasoningEffort)
		target = &tCopy
	}
	rawBody := buildSimpleChatBody(target.ProtocolType, target.SiteModelName, prompt, req.EnableReasoning, req.ReasoningEffort)
	ok, _, respBody, _, ferr := a.d.Executor.Forward(r.Context(), "OpenAI", target.ProtocolType, target, rawBody, 120)
	if !ok {
		if ferr == "" {
			ferr = "诊断模型请求失败"
		}
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": ferr}))
		return
	}
	content := extractTextFromCompletion(respBody)
	parsed := parseAndGroundAiDiagnosis(content, diagCtx)
	if reasoning := extractReasoningFromCompletion(respBody); reasoning != "" {
		parsed["reasoning"] = reasoning
	}
	parsed["success"] = true
	parsed["content"] = content
	writeJSON(w, http.StatusOK, domain.OK[any](parsed))
}

func (a *AdminAPI) runAutoDiagnoseLoop(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var req AutoDiagnoseLoopRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 4*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}
	diagTarget, errMsg := a.resolveDiagTarget(r.Context(), req.DiagnosticModelID, req.DiagnosticMappingID)
	if errMsg != "" {
		if errMsg == "invalid_model" {
			writeJSON(w, http.StatusBadRequest, domain.Failure("请选择用于诊断的 AI 模型", "invalid_diagnostic_model"))
			return
		}
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": errMsg}))
		return
	}
	testTarget, terr := a.resolveTestTarget(r.Context(), req)
	if terr != "" {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": terr}))
		return
	}
	if a.d.Executor == nil {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "诊断执行器不可用"}))
		return
	}

	maxRounds := req.MaxRounds
	if maxRounds < 1 {
		maxRounds = 1
	} else if maxRounds > 5 {
		maxRounds = 5
	}

	currentPayload := strings.TrimSpace(req.InitialPreparedRequestBody)
	if currentPayload == "" {
		currentPayload = req.OriginalRequestBody
	}
	currentErr := req.InitialErrorResponse
	currentStatus := req.InitialStatusCode
	rounds := make([]map[string]any, 0, maxRounds)
	var succeeded bool
	var workingPayload string

	for round := 1; round <= maxRounds; round++ {
		prompt := fmt.Sprintf("第 %d/%d 轮协议调试：来源=%s，目标=%s，模型=%s，状态=%d，错误=%s，当前请求体=%s。请只输出 JSON {\"hypothesis\":\"...\",\"explanation\":\"...\",\"adjustedPayload\":{...}}。",
			round, maxRounds, req.SourceProtocol, req.TargetProtocol, req.TargetModelName, currentStatus, currentErr, currentPayload)
		aiTarget := diagTarget
		if req.EnableReasoning && strings.TrimSpace(req.ReasoningEffort) != "" {
			tCopy := *diagTarget
			tCopy.OverrideReasoningEffort = strings.TrimSpace(req.ReasoningEffort)
			aiTarget = &tCopy
		}
		aiBody := buildSimpleChatBody(aiTarget.ProtocolType, aiTarget.SiteModelName, prompt, req.EnableReasoning, req.ReasoningEffort)
		ok, _, aiResp, _, _ := a.d.Executor.Forward(r.Context(), "OpenAI", aiTarget.ProtocolType, aiTarget, aiBody, 120)
		hypothesis, explanation, adjusted := "模型建议参数修正", "", currentPayload
		if ok {
			aiText := extractTextFromCompletion(aiResp)
			if obj := extractJSONMap(aiText); obj != nil {
				if h, _ := obj["hypothesis"].(string); h != "" {
					hypothesis = h
				}
				if ex, _ := obj["explanation"].(string); ex != "" {
					explanation = ex
				}
				if adj, exists := obj["adjustedPayload"]; exists && adj != nil {
					if b, merr := json.Marshal(adj); merr == nil {
						adjusted = string(b)
					}
				}
			}
		}

		pOk, pStatus, pBody, pDur, pErr := a.d.Executor.Forward(
			r.Context(), testTarget.ProtocolType, testTarget.ProtocolType, testTarget, []byte(adjusted), 60,
		)
		rounds = append(rounds, map[string]any{
			"roundNumber":         round,
			"hypothesis":          hypothesis,
			"adjustedRequestBody": adjusted,
			"explanation":         explanation,
			"statusCode":          pStatus,
			"success":             pOk,
			"responseBody":        string(pBody),
			"durationMs":          pDur,
			"errorMessage":        pErr,
		})
		if pOk {
			succeeded = true
			workingPayload = adjusted
			break
		}
		currentPayload = adjusted
		currentErr = string(pBody)
		if currentErr == "" {
			currentErr = pErr
		}
		currentStatus = pStatus
	}

	summary := "已完成全部试探轮次"
	rootCause := currentErr
	action := "建议结合兼容规则剥离不被上游支持的字段。"
	if succeeded {
		summary = fmt.Sprintf("第 %d 轮试探已获得上游 2xx 成功响应", len(rounds))
		action = "可按最终 workingPayload 调整兼容改写规则。"
	}
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"success":         succeeded,
		"totalRounds":     len(rounds),
		"rounds":          rounds,
		"rootCause":       rootCause,
		"summary":         summary,
		"suggestedAction": action,
		"workingPayload":  workingPayload,
		"rules":           []any{},
	}))
}

func (a *AdminAPI) resolveDiagTarget(ctx context.Context, modelID, mappingID string) (*metadata.RouteTarget, string) {
	if !hasNonZeroGUID(modelID) && !hasNonZeroGUID(mappingID) {
		if a.d.Metadata == nil {
			return nil, "未选择诊断模型，且「设置 → AI 助手」尚未配置默认 AI 站点/模型"
		}
		rt, err := a.d.Metadata.GetRuntimeSettings(ctx)
		if err != nil || rt == nil || rt.DefaultAiTargetMappingId == nil || metadata.ParseAiTargetSpec(*rt.DefaultAiTargetMappingId).Kind == "" {
			return nil, "未选择诊断模型，且「设置 → AI 助手」尚未配置默认 AI 站点/模型"
		}
		candidates, cerr := a.d.Metadata.ResolveAiAssistantCandidates(ctx, *rt.DefaultAiTargetMappingId)
		if cerr != nil || len(candidates) == 0 {
			return nil, "没有可用的模型路由目标"
		}
		candCopy := *candidates[0]
		if eff := rt.EffectiveDefaultAiReasoningEffort(); eff != "" {
			candCopy.OverrideReasoningEffort = eff
		}
		return &candCopy, ""
	}
	if !hasNonZeroGUID(modelID) {
		return nil, "invalid_model"
	}
	if a.d.Metadata == nil {
		return nil, "没有可用的模型路由目标"
	}
	m, ok, _ := a.d.Metadata.GetEnabledModelByID(ctx, modelID)
	if !ok {
		return nil, "所选诊断模型不存在或已禁用"
	}
	if hasNonZeroGUID(mappingID) {
		targets, _ := a.d.Metadata.GetChatTargets(ctx, modelID)
		for _, t := range targets {
			if strings.EqualFold(t.MappingID, mappingID) && t.Target != nil {
				return t.Target, ""
			}
		}
	}
	routes, _ := a.d.Metadata.GetRouteTargets(ctx, m.ModelName)
	if len(routes) > 0 {
		return routes[0], ""
	}
	fb, ok, _ := a.d.Metadata.GetFallbackTarget(ctx, modelID)
	if ok && fb != nil {
		return fb, ""
	}
	return nil, "没有可用的模型路由目标"
}

func (a *AdminAPI) resolveTestTarget(ctx context.Context, req AutoDiagnoseLoopRequest) (*metadata.RouteTarget, string) {
	if strings.TrimSpace(req.TargetBaseURL) != "" {
		proto := req.TargetProtocol
		if proto == "" {
			proto = "OpenAI"
		}
		mode := req.TargetEndpointPathMode
		if mode == "" {
			mode = "standard-root"
		}
		return &metadata.RouteTarget{
			SiteId:           req.TargetSiteID,
			SiteName:         req.TargetSiteName,
			BaseUrl:          req.TargetBaseURL,
			ApiKey:           req.TargetAPIKey,
			EndpointPathMode: mode,
			ProtocolType:     proto,
			SiteModelName:    req.TargetModelName,
		}, ""
	}
	if hasNonZeroGUID(req.TargetSiteID) && a.d.Reader != nil {
		var site domain.Site
		if found, err := storage.QueryFirst(ctx, a.d.Reader, &site, `LOWER(Id) = LOWER(?)`, req.TargetSiteID); err == nil && found && strings.TrimSpace(site.BaseUrl) != "" {
			proto := req.TargetProtocol
			if proto == "" {
				proto = metadata.ResolveSiteProtocolType(site.SupportsOpenAi, site.SupportsAnthropic, site.SupportsResponses, site.ProtocolType)
			}
			return &metadata.RouteTarget{
				SiteId:           site.Id,
				SiteName:         site.Name,
				BaseUrl:          site.BaseUrl,
				ApiKey:           site.ApiKey,
				EndpointPathMode: site.EndpointPathMode,
				ProtocolType:     proto,
				SiteModelName:    req.TargetModelName,
			}, ""
		}
	}
	return nil, "未找到目标测试站点或目标 BaseUrl 为空，无法发起实机试探"
}

func hasNonZeroGUID(s string) bool {
	return mvcbind.IsValidGuid(s) && strings.TrimSpace(s) != "00000000-0000-0000-0000-000000000000"
}

func buildSimpleChatBody(proto, modelName, prompt string, enableReasoning bool, effort string) []byte {
	payload := map[string]any{
		"model":      modelName,
		"messages":   []map[string]any{{"role": "user", "content": prompt}},
		"stream":     false,
		"max_tokens": 4096,
	}
	if enableReasoning && effort != "" {
		payload["reasoning_effort"] = effort
	}
	b, _ := json.Marshal(payload)
	return b
}

func buildAiDiagPrompt(req AiDiagnoseRequest) string {
	return fmt.Sprintf("分析代理请求失败原因并返回 JSON {\"summary\":\"\",\"rootCause\":\"\",\"suggestedAction\":\"\",\"rules\":[]}: client=%s upstream=%s path=%s requestModel=%s attemptedModel=%s site=%s status=%d err=%s orig=%s prep=%s",
		req.ClientProtocol, req.UpstreamProtocolType, req.RequestPath, req.RequestModel, req.AttemptedModel, req.TargetSiteName, req.StatusCode, req.ErrorMessage, req.OriginalRequestBody, req.PreparedRequestBody)
}

func extractTextFromCompletion(raw []byte) string {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return string(raw)
	}
	if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
		if m, ok := choices[0].(map[string]any); ok {
			if msg, ok := m["message"].(map[string]any); ok {
				if c, ok := msg["content"].(string); ok && c != "" {
					return c
				}
			}
		}
	}
	if txt, ok := root["output_text"].(string); ok && txt != "" {
		return txt
	}
	if output, ok := root["output"].([]any); ok && len(output) > 0 {
		var sb strings.Builder
		for _, item := range output {
			im, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if content, ok := im["content"].([]any); ok {
				for _, part := range content {
					if pm, ok := part.(map[string]any); ok {
						if txt, ok := pm["text"].(string); ok && txt != "" {
							sb.WriteString(txt)
						}
					}
				}
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	if content, ok := root["content"].([]any); ok && len(content) > 0 {
		if m, ok := content[0].(map[string]any); ok {
			if txt, ok := m["text"].(string); ok && txt != "" {
				return txt
			}
		}
	}
	return string(raw)
}

func extractJSONMap(raw string) map[string]any {
	s := strings.IndexByte(raw, '{')
	e := strings.LastIndexByte(raw, '}')
	if s < 0 || e <= s {
		return nil
	}
	var m map[string]any
	if json.Unmarshal([]byte(raw[s:e+1]), &m) == nil {
		return m
	}
	return nil
}

func parseAiDiagnosisJSON(content string) map[string]any {
	out := map[string]any{
		"summary":         "",
		"rootCause":       "",
		"suggestedAction": "",
		"rules":           []any{},
	}
	if m := extractJSONMap(content); m != nil {
		for _, k := range []string{"summary", "rootCause", "suggestedAction", "rules"} {
			if v, exists := m[k]; exists && v != nil {
				out[k] = v
			}
		}
	} else {
		out["summary"] = content
	}
	return out
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Plugin 协议离线诊断与 AI 自动修复子插件。
type Plugin struct {
	admin *AdminAPI
}

func NewPlugin(d Deps) *Plugin {
	return &Plugin{admin: &AdminAPI{
		d:         d,
		snapshots: newConfigSnapshotStore(d.SnapshotsPath),
	}}
}

func (p *Plugin) Admin() *AdminAPI { return p.admin }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "协议离线诊断与 AI 自愈分析",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryDevTools,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapStorageWrite,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapNetworkOutbound,
		},
		DefaultEnabled: true,
		Description:    "离线协议转换/规则试运行、AI 配置诊断对比替换回退及单次/多轮 AI 协议自愈归因闭环。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminPrefix, Mount: p.admin.Mount})
	return nil
}

func (p *Plugin) Start(context.Context, pluginsdk.Runtime) error { return nil }
func (p *Plugin) Reload(context.Context, json.RawMessage) error  { return nil }
func (p *Plugin) Stop(context.Context) error                     { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
