// Package inbound OpenAI 兼容入站插件（G3.6）：
// /v1/chat/completions、/v1/completions、/v1/embeddings、/v1/models——
// AccessKey 认证 → 路由展开（缓存）→ 白名单/时间窗/熔断/并发过滤 →
// 故障转移循环（首块写出不回退）→ 转发引擎 → 遥测批写 → 熔断回写。
package inbound

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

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
	writeJSON(w, status, map[string]any{
		"error": map[string]any{"message": message, "type": errType, "code": nil},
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
		writeError(w, http.StatusUnauthorized, "无效的访问密钥", "invalid_access_key")
		return nil, false
	}
	return &authEnvelope{AccessKey: key, Source: resolveSource(r)}, true
}

// ---- 生成端点公共链路 ----

type genRequest struct {
	Model        string
	Stream       bool
	Body         []byte
	IsEmbeddings bool
}

func parseGenRequest(w http.ResponseWriter, r *http.Request, embeddings bool) (*genRequest, bool) {
	defer func() { _ = r.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(r.Body, 100<<20))
	if err != nil || len(raw) == 0 {
		writeError(w, http.StatusBadRequest, "请求体读取失败", "invalid_body")
		return nil, false
	}
	var probe struct {
		Model  string `json:"model"`
		Stream *bool  `json:"stream"`
	}
	if json.Unmarshal(raw, &probe) != nil || strings.TrimSpace(probe.Model) == "" {
		writeError(w, http.StatusBadRequest, "请求体缺少 model 字段或 JSON 非法", "invalid_body")
		return nil, false
	}
	stream := probe.Stream != nil && *probe.Stream
	if embeddings && stream {
		writeError(w, http.StatusBadRequest, "embeddings 不支持流式", "invalid_body")
		return nil, false
	}
	return &genRequest{Model: strings.TrimSpace(probe.Model), Stream: stream, Body: raw, IsEmbeddings: embeddings}, true
}

func (p *Plugin) handleChatCompletions(w http.ResponseWriter, r *http.Request) {
	p.process(w, r, false)
}

func (p *Plugin) handleCompletions(w http.ResponseWriter, r *http.Request) {
	p.process(w, r, false) // legacy completions 桥接形态 Phase 4 接入，当前按 chat 透传
}

func (p *Plugin) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	p.process(w, r, true)
}

// process 生成端点全链路。
func (p *Plugin) process(w http.ResponseWriter, r *http.Request, embeddings bool) {
	env, ok := p.authenticate(w, r)
	if !ok {
		return
	}
	gen, ok := parseGenRequest(w, r, embeddings)
	if !ok {
		return
	}
	settings, err := p.d.Cache.GetRuntimeSettings(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "运行时设置读取失败", "internal_error")
		return
	}
	targets, err := p.d.Cache.GetRouteTargets(r.Context(), gen.Model)
	if err != nil {
		writeError(w, http.StatusInternalServerError, err.Error(), "internal_error")
		return
	}
	// 白名单过滤
	allowed := parseAllowed(env.AccessKey.AllowedRouteNames)
	if len(allowed) > 0 && !allowed[strings.ToLower(gen.Model)] {
		writeError(w, http.StatusForbidden, "无权访问该模型", "route_forbidden")
		return
	}
	if len(targets) == 0 {
		writeError(w, http.StatusForbidden, "无可用路由", "no_available_route")
		return
	}
	now := time.Now()
	nowLocal := now
	// 过滤链：时间窗 → 熔断
	candidates := make([]*metadata.RouteTarget, 0, len(targets))
	for _, t := range targets {
		if !metadata.IsTargetAvailable(nowLocal, t) {
			continue
		}
		if p.d.Circuits.IsBlocked(t.CircuitKey) {
			continue
		}
		candidates = append(candidates, t)
	}
	if len(candidates) == 0 {
		writeError(w, http.StatusForbidden, "无可用路由", "no_available_route")
		return
	}

	requestID := newRequestID()
	var attemptIndex int
	var fallbackTriggered bool
	lastResult := (*core.ForwardResult)(nil)

	for _, cand := range candidates {
		if r.Context().Err() != nil {
			break // 客户端取消即止
		}
		attempt := attemptIndex
		attemptIndex++
		// 并发闸门（映射上限优先，缺失回退缓存 limit）
		maxConc := cand.MaxConcurrency
		if maxConc <= 0 {
			maxConc, _ = p.d.Cache.GetModelConcurrencyLimit(r.Context(), cand.SiteId, cand.SiteKeyId, cand.SiteModelName)
		}
		mode := core.AcquireMode(settings.ConcurrencyMode)
		lease := p.d.Concurrency.Acquire(r.Context(), cand.SiteKeyId+"|"+cand.SiteModelName, maxConc, mode,
			time.Duration(settings.ConcurrencyQueueTimeoutSeconds)*time.Second)
		if !lease.Acquired {
			lease.Release()
			continue
		}
		isFinal := attempt == len(candidates)-1
		res := p.forwardAttempt(r.Context(), w, r, env, cand, gen, requestID, attempt, isFinal, &fallbackTriggered, settings)
		lease.Release()
		// 熔断回写
		if res.Success {
			p.d.Circuits.Succeed(cand.CircuitKey)
		} else if !res.IsCanceled {
			p.d.Circuits.Block(cand.CircuitKey, &core.CircuitRouteMeta{
				SiteId: cand.SiteId, SiteName: cand.SiteName, SiteModel: cand.SiteModelName,
				UpstreamModel: cand.UpstreamModelName,
			})
		}
		lastResult = res
		// 成功 / 已写首字节（不回退）/ 取消 → 终止循环
		if res.Success || res.HasStartedStreaming || res.IsCanceled {
			return
		}
		fallbackTriggered = true
	}
	// 全部失败
	status := 502
	msg := "全部候选路由失败"
	if lastResult != nil {
		if lastResult.StatusCode > 0 {
			status = lastResult.StatusCode
		}
		if lastResult.ErrorMessage != "" {
			msg = lastResult.ErrorMessage
		}
	}
	writeError(w, status, msg, "all_routes_failed")
}

// forwardAttempt 单候选转发 + 遥测 + 错误回写（非流式 JSON / 流式透传双路）。
func (p *Plugin) forwardAttempt(ctx context.Context, w http.ResponseWriter, r *http.Request, env *authEnvelope,
	cand *metadata.RouteTarget, gen *genRequest, requestID string, attempt int, isFinal bool,
	fallbackTriggered *bool, settings *domain.SystemRuntimeSettings) *core.ForwardResult {

	headers := http.Header{}
	if cand.ExtraHeadersJson != "" {
		var obj map[string]any
		if json.Unmarshal([]byte(cand.ExtraHeadersJson), &obj) == nil {
			for k, v := range obj {
				if s, ok := v.(string); ok {
					headers.Set(k, s)
				}
			}
		}
	}
	headers.Set("X-AITool-Source", env.Source)
	fwd := &core.ForwardRequest{
		TargetBaseURL: cand.BaseUrl, EndpointPathMode: cand.EndpointPathMode,
		TargetPath:   defaultTargetPath(cand.ProtocolType, gen.IsEmbeddings),
		TargetAPIKey: cand.ApiKey, ProtocolType: cand.ProtocolType,
		TargetModelName: cand.SiteModelName,
		RequestBody:     gen.Body, EnableStreaming: gen.Stream,
		RequestTimeoutSeconds: settings.ProxyRequestTimeoutSeconds,
		RetryCount:            0, // 候选级故障转移已在外层循环；单候选内部不重试（对齐 .NET Development 快速失败外的语义由 RetryCount 驱动）
		RateLimitRetryCount:   settings.RateLimitRetryCount,
		ForwardHeaders:        headers,
	}
	if gen.Stream {
		fwd.RequestBody = forceStreamBody(gen.Body)
	}

	if gen.Stream {
		return p.forwardStreaming(ctx, w, r, fwd, cand, gen, requestID, attempt, isFinal, fallbackTriggered, env)
	}
	res := p.d.Forwarder.Forward(ctx, fwd)
	p.telemetry(ctx, env, cand, gen, requestID, attempt, isFinal, *fallbackTriggered, res, false)
	if res.Success {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(res.StatusCode)
		_, _ = w.Write(res.Body)
		return res
	}
	// 未写首字节：保留 fallback（错误由外层最终处理）
	return res
}

// forwardStreaming 流式透传：行缓冲（红线 6 扩容）+ 逐块 flush + [DONE] 兜底 + usage 扫描。
func (p *Plugin) forwardStreaming(ctx context.Context, w http.ResponseWriter, req *http.Request, fwd *core.ForwardRequest,
	cand *metadata.RouteTarget, gen *genRequest, requestID string, attempt int, isFinal bool,
	fallbackTriggered *bool, env *authEnvelope) *core.ForwardResult {

	res := &core.ForwardResult{}
	// 经转发器尝试（send 层；流式读取在此实现以保持首块时序）
	resp, err := p.d.Forwarder.Send(ctx, fwd)
	if err != nil {
		res.IsCanceled = ctx.Err() != nil
		res.ErrorMessage = err.Error()
		p.telemetry(ctx, env, cand, gen, requestID, attempt, isFinal, *fallbackTriggered, res, false)
		return res
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
		res.StatusCode = resp.StatusCode
		res.Body = body
		res.ErrorMessage = strings.TrimSpace(string(body))
		p.telemetry(ctx, env, cand, gen, requestID, attempt, isFinal, *fallbackTriggered, res, false)
		return res
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)

	started := time.Now()
	res.HasStartedStreaming = true
	var inputTokens, cachedTokens, outputTokens int64
	sawDone := false
	tmp := make([]byte, 32*1024)
	readCtx := req.Context()
	ctxCancelled := func() bool { return ctx.Err() != nil || readCtx.Err() != nil }
	for {
		if ctxCancelled() {
			res.IsCanceled = true
			break
		}
		n, err := resp.Body.Read(tmp)
		if n > 0 {
			chunk := tmp[:n]
			if firstWrite := res.FirstTokenMs == 0; firstWrite {
				res.FirstTokenMs = time.Since(started).Milliseconds()
			}
			// usage 扫描（流中断前尽量拿到）
			if strings.Contains(string(chunk), `"usage"`) {
				if in, cached, out, ok := core.ExtractUsageFromChunk(chunk, cand.ProtocolType); ok {
					inputTokens, cachedTokens, outputTokens = in, cached, out
				}
			}
			if strings.Contains(string(chunk), "data: [DONE]") {
				sawDone = true
			}
			if _, werr := w.Write(chunk); werr != nil {
				res.IsCanceled = true // 客户端写失败 = 断开
				break
			}
			if canFlush {
				flusher.Flush()
			}
			res.StreamDurationMs = time.Since(started).Milliseconds()
		}
		if err != nil {
			if err.Error() != "EOF" && !res.IsCanceled {
				res.IsStreamInterrupted = true
			}
			break
		}
	}
	res.Success = !res.IsCanceled && !res.IsStreamInterrupted && sawDone
	res.InputTokens, res.CachedTokens, res.OutputTokens = inputTokens, cachedTokens, outputTokens
	res.TotalDurationMs = time.Since(started).Milliseconds()
	// 终止符兜底（断开/已含 [DONE] 均跳过）
	core.EnsureSSEClosed(w, res.IsCanceled, sawDone, "")
	// 取消不回退：已写首字节
	p.telemetry(readCtx, env, cand, gen, requestID, attempt, isFinal, *fallbackTriggered, res, true)
	return res
}

// telemetry 用量落库（遥测契约：取消也落库；四元组合并）。
func (p *Plugin) telemetry(ctx context.Context, env *authEnvelope, cand *metadata.RouteTarget,
	gen *genRequest, requestID string, attempt int, isFinal bool, fallbackTriggered bool,
	res *core.ForwardResult, streamed bool) {

	status := "fail"
	if res.Success {
		status = "success"
	}
	errMsg := res.ErrorMessage
	category := ""
	if res.IsCanceled {
		category = "canceled"
	} else if res.IsStreamInterrupted {
		category = "stream_interrupted"
	}
	total := res.InputTokens + res.CachedTokens + res.OutputTokens
	entry := &domain.ProxyUsageLog{
		Id: newRequestID(), RequestId: requestIdOf(requestID), AccessKeyId: env.AccessKey.Id,
		ProtocolType: cand.ProtocolType, ForwardingMode: strPtr("direct"),
		RequestModel: gen.Model, AttemptedModel: cand.SiteModelName,
		TargetSiteId: cand.SiteId, Status: status, Source: env.Source,
		AttemptIndex: attempt, IsFinalResult: isFinal, FallbackTriggered: fallbackTriggered,
		ErrorMessage: errMsg, ErrorCategory: optStr(category),
		InputTokens: int(res.InputTokens), CachedTokens: int(res.CachedTokens),
		OutputTokens: int(res.OutputTokens), TotalTokens: int(total),
		IsStreaming: gen.Stream, IsStreamInterrupted: res.IsStreamInterrupted,
		FirstTokenLatencyMs: int(res.FirstTokenMs), StreamDurationMs: int(res.StreamDurationMs),
		TotalDurationMs: int(res.TotalDurationMs),
		RequestedAt:     domain.NowDbTime(),
	}
	_ = ctx
	_ = p.d.Telemetry.Enqueue(entry)
}
