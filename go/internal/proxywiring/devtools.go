package proxywiring

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/kaixin1995/AITool/go/internal/bridge/declarative"
	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/devtools/headers"
	"github.com/kaixin1995/AITool/go/plugins/devtools/trace"
	"github.com/kaixin1995/AITool/go/plugins/gateway/enhancements"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/sitequota"
)

// TraceConcurrencyAdapter 将 ConcurrencyLimiter 适配为 trace.ConcurrencyReader。
type TraceConcurrencyAdapter struct {
	Limiter *coreproxy.ConcurrencyLimiter
}

func (a *TraceConcurrencyAdapter) ListRecent() []trace.ConcurrencyEntry {
	if a == nil || a.Limiter == nil {
		return nil
	}
	active := a.Limiter.ListActive()
	out := make([]trace.ConcurrencyEntry, 0, len(active))
	for _, it := range active {
		siteID, modelName := "", ""
		parts := strings.SplitN(it.Key, "|", 3)
		if len(parts) >= 1 {
			siteID = parts[0]
		}
		if len(parts) == 3 {
			modelName = parts[2]
		}
		out = append(out, trace.ConcurrencyEntry{
			SiteID:         siteID,
			ConcurrencyKey: it.Key,
			ModelName:      modelName,
			ActiveCount:    it.ActiveCount,
			Max:            it.Max,
			QueueCount:     it.QueueCount,
			LastSeenAt:     it.LastSeenAt,
		})
	}
	return out
}

// TraceCircuitAdapter 将 CircuitStore 适配为 trace.CircuitManager。
type TraceCircuitAdapter struct {
	Store *coreproxy.CircuitStore
}

func (a *TraceCircuitAdapter) ListStates() []trace.CircuitStateView {
	if a == nil || a.Store == nil {
		return nil
	}
	snaps := a.Store.Snapshot()
	out := make([]trace.CircuitStateView, 0, len(snaps))
	for _, s := range snaps {
		var blockedUntil = s.BlockedUntil
		var untilPtr = &blockedUntil
		if !s.Blocked {
			untilPtr = nil
		}
		siteName, siteModel := "", ""
		if s.Meta != nil {
			siteName = s.Meta.SiteName
			siteModel = s.Meta.SiteModel
		}
		out = append(out, trace.CircuitStateView{
			KeyBytes:     s.Key,
			CircuitKey:   hex.EncodeToString(s.Key[:]),
			IsBlocked:    s.Blocked,
			BlockedUntil: untilPtr,
			FailureCount: s.FailureCount,
			SiteName:     siteName,
			SiteModel:    siteModel,
		})
	}
	return out
}

func (a *TraceCircuitAdapter) ResetByKey(key [16]byte) bool {
	if a == nil || a.Store == nil {
		return false
	}
	wasBlocked := a.Store.IsBlocked(key)
	a.Store.Reset(key)
	return wasBlocked
}

func (a *TraceCircuitAdapter) ResetAll() int {
	if a == nil || a.Store == nil {
		return 0
	}
	snaps := a.Store.Snapshot()
	a.Store.ResetAll()
	return len(snaps)
}

// DiagnosticsExecutorAdapter 将 inbound.Plugin 适配为 diagnostics.TargetExecutor。
type DiagnosticsExecutorAdapter struct {
	Inbound *inbound.Plugin
}

func (a *DiagnosticsExecutorAdapter) Forward(ctx context.Context, clientProto, actualProto string, target *metadata.RouteTarget, rawBody []byte, timeoutSec int) (bool, int, []byte, int64, string) {
	if a == nil || a.Inbound == nil || target == nil {
		return false, http.StatusServiceUnavailable, nil, 0, "inbound executor unavailable"
	}
	res := a.Inbound.ForwardTarget(ctx, inbound.TargetExecInput{
		ClientProtocol: clientProto,
		ActualProtocol: actualProto,
		Candidate:      target,
		RawBody:        rawBody,
		TimeoutSeconds: timeoutSec,
		EgressPurpose:  "proxy",
	})
	if res.Forward == nil {
		return false, http.StatusBadGateway, nil, 0, "empty forward result"
	}
	body := res.AdaptedBody
	if len(body) == 0 {
		body = res.Forward.Body
	}
	return res.Forward.Success, res.Forward.StatusCode, body, res.Forward.TotalDurationMs, res.Forward.ErrorMessage
}

const (
	aiAssistantUsageSource = "ai-assistant"
	emptyUsageAccessKeyID  = "00000000-0000-0000-0000-000000000000"
)

// AiCompleterOptions AI 助手可观测配置（写入使用日志与结构化日志）。
type AiCompleterOptions struct {
	RecordLog func(*domain.ProxyUsageLog)
	Logger    *slog.Logger
}

// NewHeadersAiCompleter 返回调用「设置 -> AI 助手」配置的默认 AI 站点/模型完成单轮文本补全的函数（对齐 .NET AiAssistantService）。
func NewHeadersAiCompleter(cache *metadata.Cache, inPlugin *inbound.Plugin) headers.AiCompleter {
	return NewHeadersAiCompleterWithOptions(cache, inPlugin, AiCompleterOptions{})
}

// NewHeadersAiCompleterWithOptions 带使用日志记录与结构化日志的 AI 助手文本补全适配器。
func NewHeadersAiCompleterWithOptions(cache *metadata.Cache, inPlugin *inbound.Plugin, opts AiCompleterOptions) headers.AiCompleter {
	return func(ctx context.Context, prompt string) (string, error) {
		if strings.TrimSpace(prompt) == "" {
			return "", errors.New("提示词为空")
		}
		if cache == nil || inPlugin == nil {
			return "", errors.New("AI 助手服务不可用")
		}
		rt, err := cache.GetRuntimeSettings(ctx)
		if err != nil || rt == nil || rt.DefaultAiTargetMappingId == nil {
			return "", errors.New("尚未配置默认 AI 站点/模型，请先到「设置 → AI 助手」选择")
		}
		targetSpec := strings.TrimSpace(*rt.DefaultAiTargetMappingId)
		candidates, err := cache.ResolveAiAssistantCandidates(ctx, targetSpec)
		if err != nil {
			return "", err
		}

		timeoutSec := rt.ProxyRequestTimeoutSeconds
		if timeoutSec < 120 {
			timeoutSec = 120
		}
		effort := rt.EffectiveDefaultAiReasoningEffort()
		maxTokens := 8192
		if effort == "high" || effort == "xhigh" || effort == "max" || effort == "ultra" {
			maxTokens = 16384
		}

		// 单号目标保留 2 次重试（兼容思考型模型空正文）；号池目标按候选顺位自动故障转移（上限 5 个候选）。
		const maxPoolCandidates = 5
		if len(candidates) > maxPoolCandidates {
			candidates = candidates[:maxPoolCandidates]
		}
		purpose := headers.AiCallPurposeFromContext(ctx)
		reqID := uuid.NewString()
		logger := opts.Logger
		if logger == nil {
			logger = slog.Default()
		}

		var lastErr error
		globalAttempt := 0
		for idx, target := range candidates {
			if ctx.Err() != nil {
				lastErr = ctx.Err()
				break
			}
			candCopy := *target
			reqPayload := map[string]any{
				"model":      candCopy.SiteModelName,
				"stream":     false,
				"max_tokens": maxTokens,
				"messages": []map[string]any{
					{"role": "user", "content": prompt},
				},
			}
			if effort != "" {
				// 显式指定 AI 助手思考等级时，同时写入请求体并覆盖候选 OverrideReasoningEffort，
				// 确保 OpenAI / Responses / Anthropic / Gemini 四协议全部准确生效。
				candCopy.OverrideReasoningEffort = effort
				reqPayload["reasoning_effort"] = effort
			}
			reqJSON, _ := json.Marshal(reqPayload)
			maxAttempts := 1
			if len(candidates) == 1 {
				maxAttempts = 2
			}
			for attempt := 1; attempt <= maxAttempts; attempt++ {
				if ctx.Err() != nil {
					lastErr = ctx.Err()
					break
				}
				globalAttempt++
				traceEv := headers.AiCallAttemptTrace{
					AttemptIndex:    globalAttempt,
					CandidateIndex:  idx + 1,
					CandidateTotal:  len(candidates),
					TargetSpec:      targetSpec,
					SiteID:          candCopy.SiteId,
					SiteName:        candCopy.SiteName,
					ModelName:       candCopy.SiteModelName,
					ProtocolType:    candCopy.ProtocolType,
					ReasoningEffort: effort,
					Status:          "running",
				}
				headers.NotifyAiCallObserver(ctx, traceEv)

				started := time.Now()
				res := inPlugin.ForwardTarget(ctx, inbound.TargetExecInput{
					ClientProtocol:  "OpenAI",
					ActualProtocol:  candCopy.ProtocolType,
					Candidate:       &candCopy,
					RawBody:         reqJSON,
					ReasoningEffort: effort,
					TimeoutSeconds:  timeoutSec,
					EgressPurpose:   "proxy",
				})
				elapsedMs := time.Since(started).Milliseconds()

				var (
					succeeded   bool
					txt         string
					attemptErr  string
					httpStatus  int
					firstTokMs  int64
					streamDurMs int64
					inTok       int64
					cachedTok   int64
					outTok      int64
					rateRetries int
					streamInt   bool
					actualProto = candCopy.ProtocolType
				)
				if strings.TrimSpace(res.ActualProtocol) != "" {
					actualProto = res.ActualProtocol
				}
				if res.Forward == nil {
					attemptErr = "AI 调用失败：无转发响应"
					lastErr = errors.New(attemptErr)
				} else {
					httpStatus = res.Forward.StatusCode
					if res.Forward.TotalDurationMs > 0 {
						elapsedMs = res.Forward.TotalDurationMs
					}
					firstTokMs = res.Forward.FirstTokenMs
					streamDurMs = res.Forward.StreamDurationMs
					inTok = res.Forward.InputTokens
					cachedTok = res.Forward.CachedTokens
					outTok = res.Forward.OutputTokens
					rateRetries = res.Forward.RateLimitRetryCount
					streamInt = res.Forward.IsStreamInterrupted
					if !res.Forward.Success {
						attemptErr = fmt.Sprintf("AI 调用失败 (HTTP %d): %s", res.Forward.StatusCode, res.Forward.ErrorMessage)
						lastErr = errors.New(attemptErr)
					} else {
						if t := extractAssistantText(res.AdaptedBody); strings.TrimSpace(t) != "" {
							txt = t
							succeeded = true
						} else if t := extractAssistantText(res.Forward.Body); strings.TrimSpace(t) != "" {
							txt = t
							succeeded = true
						} else if hasReasoningWithoutText(res.AdaptedBody) || hasReasoningWithoutText(res.Forward.Body) {
							attemptErr = "AI 返回了空内容（模型只返回了思考内容没有正文，多为思考型模型在输出上限内未完成推理——建议在「设置 → AI 助手」降低思考等级或换用非思考模型）"
							lastErr = errors.New(attemptErr)
						} else if len(candidates) == 1 {
							attemptErr = fmt.Sprintf("AI 返回了空内容（第 %d/%d 次尝试）", attempt, maxAttempts)
							if attempt >= maxAttempts {
								lastErr = fmt.Errorf("AI 返回了空内容（已自动重试 %d 次）", maxAttempts-1)
							}
						} else {
							attemptErr = fmt.Sprintf("AI 返回了空内容（已尝试 %d/%d 个号池候选）", idx+1, len(candidates))
							lastErr = errors.New(attemptErr)
						}
					}
				}

				willRetrySame := !succeeded && res.Forward != nil && res.Forward.Success && attempt < maxAttempts && ctx.Err() == nil
				willFallbackNext := !succeeded && !willRetrySame && idx+1 < len(candidates) && ctx.Err() == nil
				isFinal := succeeded || (!willRetrySame && !willFallbackNext)

				traceEv.ProtocolType = actualProto
				traceEv.HttpStatus = httpStatus
				traceEv.FirstTokenMs = firstTokMs
				traceEv.DurationMs = elapsedMs
				traceEv.InputTokens = inTok
				traceEv.CachedTokens = cachedTok
				traceEv.OutputTokens = outTok
				if succeeded {
					traceEv.Status = "success"
					traceEv.ResponsePreview = previewTextRunes(txt, 240)
				} else {
					traceEv.Status = "fail"
					traceEv.Error = attemptErr
				}
				headers.NotifyAiCallObserver(ctx, traceEv)

				if opts.RecordLog != nil {
					reqModel := strings.TrimSpace(candCopy.ExternalModelName)
					if reqModel == "" {
						reqModel = candCopy.SiteModelName
					}
					statusWord := "fail"
					if succeeded {
						statusWord = "success"
					}
					var httpCodePtr *int
					if httpStatus > 0 {
						c := httpStatus
						httpCodePtr = &c
					}
					errForLog := attemptErr
					if errForLog != "" && purpose != "" {
						errForLog = "[" + purpose + "] " + errForLog
					}
					opts.RecordLog(&domain.ProxyUsageLog{
						Id:                  uuid.NewString(),
						RequestId:           reqID,
						AccessKeyId:         emptyUsageAccessKeyID,
						ProtocolType:        actualProto,
						RequestModel:        reqModel,
						AttemptedModel:      candCopy.SiteModelName,
						TargetSiteId:        candCopy.SiteId,
						Status:              statusWord,
						Source:              aiAssistantUsageSource,
						RetryCount:          globalAttempt - 1,
						RateLimitRetries:    rateRetries,
						AttemptIndex:        globalAttempt,
						IsFinalResult:       isFinal,
						FallbackTriggered:   !succeeded && !isFinal,
						ErrorMessage:        errForLog,
						HttpStatusCode:      httpCodePtr,
						InputTokens:         int(inTok),
						CachedTokens:        int(cachedTok),
						OutputTokens:        int(outTok),
						TotalTokens:         int(inTok + cachedTok + outTok),
						IsStreaming:         false,
						IsStreamInterrupted: streamInt,
						FirstTokenLatencyMs: int(firstTokMs),
						StreamDurationMs:    int(streamDurMs),
						TotalDurationMs:     int(elapsedMs),
						ReasoningEffort:     effort,
						RequestedAt:         domain.NewDbTime(time.Now().UTC()),
					})
				}

				if succeeded {
					logger.Info("AI 助手调用成功",
						"purpose", purpose,
						"site", candCopy.SiteName,
						"model", candCopy.SiteModelName,
						"protocol", actualProto,
						"reasoningEffort", effort,
						"attempt", globalAttempt,
						"httpStatus", httpStatus,
						"durationMs", elapsedMs,
						"inputTokens", inTok,
						"outputTokens", outTok,
					)
					return txt, nil
				}
				logger.Warn("AI 助手调用失败",
					"purpose", purpose,
					"site", candCopy.SiteName,
					"model", candCopy.SiteModelName,
					"protocol", actualProto,
					"reasoningEffort", effort,
					"attempt", globalAttempt,
					"httpStatus", httpStatus,
					"durationMs", elapsedMs,
					"error", attemptErr,
				)
				if !willRetrySame {
					break
				}
			}
		}
		if lastErr != nil {
			return "", lastErr
		}
		return "", errors.New("AI completion failed")
	}
}

func previewTextRunes(s string, maxRunes int) string {
	s = strings.TrimSpace(s)
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	count := 0
	for i := range s {
		if count == maxRunes {
			return s[:i] + "…"
		}
		count++
	}
	return s
}

func extractAssistantText(raw []byte) string {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return ""
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				switch c := msg["content"].(type) {
				case string:
					if c != "" {
						return c
					}
				case []any:
					var sb strings.Builder
					for _, part := range c {
						if pm, ok := part.(map[string]any); ok {
							if pt, _ := pm["type"].(string); pt == "" || pt == "text" || pt == "output_text" {
								if txt, _ := pm["text"].(string); txt != "" {
									sb.WriteString(txt)
								}
							}
						}
					}
					if sb.Len() > 0 {
						return sb.String()
					}
				}
			}
			if txt, ok := c0["text"].(string); ok && txt != "" {
				return txt
			}
		}
	}
	if txt, ok := obj["output_text"].(string); ok && txt != "" {
		return txt
	}
	if output, ok := obj["output"].([]any); ok {
		var sb strings.Builder
		for _, item := range output {
			if im, ok := item.(map[string]any); ok && im["type"] == "message" {
				if content, ok := im["content"].([]any); ok {
					for _, part := range content {
						if pm, ok := part.(map[string]any); ok && pm["type"] == "output_text" {
							if txt, _ := pm["text"].(string); txt != "" {
								sb.WriteString(txt)
							}
						}
					}
				}
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	if content, ok := obj["content"].([]any); ok {
		var sb strings.Builder
		for _, it := range content {
			if m, ok := it.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "" || t == "text" {
					if txt, ok := m["text"].(string); ok {
						sb.WriteString(txt)
					}
				}
			}
		}
		return sb.String()
	}
	return ""
}

func hasReasoningWithoutText(raw []byte) bool {
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil || obj == nil {
		return false
	}
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		if c0, ok := choices[0].(map[string]any); ok {
			if msg, ok := c0["message"].(map[string]any); ok {
				for _, k := range []string{"reasoning_content", "reasoning", "thinking"} {
					if s, ok := msg[k].(string); ok && strings.TrimSpace(s) != "" {
						return true
					}
				}
			}
		}
	}
	if content, ok := obj["content"].([]any); ok {
		for _, it := range content {
			if m, ok := it.(map[string]any); ok && m["type"] == "thinking" {
				return true
			}
		}
	}
	if output, ok := obj["output"].([]any); ok {
		for _, it := range output {
			if m, ok := it.(map[string]any); ok && m["type"] == "reasoning" {
				return true
			}
		}
	}
	return false
}

// NewHeadersResolver 返回合并内置预设、自定义请求头及声明式 TOML 预设的求值器。
func NewHeadersResolver(decl *declarative.Engine) headers.HeaderResolver {
	return func(preset string, extra map[string]string, modelName, projectID string, isAntigravity bool) map[string]string {
		mergedExtra := make(map[string]string, len(extra))
		if decl != nil && strings.TrimSpace(preset) != "" {
			if dh, ok := decl.RawHeaderPreset(preset); ok {
				for k, v := range dh {
					mergedExtra[k] = clientemulation.EvaluatePlaceholders(v, modelName, projectID)
				}
			}
		}
		for k, v := range extra {
			mergedExtra[k] = v
		}
		hdr, err := coreproxy.ResolveHeaders(preset, mergedExtra, modelName, projectID, isAntigravity)
		if err != nil {
			return mergedExtra
		}
		out := make(map[string]string, len(hdr))
		for k, vs := range hdr {
			if len(vs) > 0 {
				out[k] = strings.Join(vs, ", ")
			}
		}
		return out
	}
}

// NewLocalChatInvoker 构造进程内直调 /v1/chat/completions 的适配器（供 gateway.enhancements 识图复用）。
func NewLocalChatInvoker(k *kernel.Kernel) enhancements.LocalChatInvoker {
	return func(ctx context.Context, authHeader, sessionID string, body []byte) (int, []byte, error) {
		if k == nil || k.Router() == nil {
			return http.StatusServiceUnavailable, nil, errors.New("gateway router unavailable")
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", bytes.NewReader(body))
		if err != nil {
			return http.StatusBadRequest, nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if authHeader != "" {
			req.Header.Set("Authorization", authHeader)
		}
		if sessionID != "" {
			req.Header.Set("X-Session-Id", sessionID)
		}
		rec := httptest.NewRecorder()
		k.Router().ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes(), nil
	}
}

// KernelDeclarativeHost 将 kernel.Kernel 适配为 declarative.RegistrarHost。
type KernelDeclarativeHost struct {
	K *kernel.Kernel
}

func (h KernelDeclarativeHost) RegisterDynamic(p pluginsdk.Plugin) error {
	return h.K.Register(p)
}

func (h KernelDeclarativeHost) UnregisterDynamic(id string) error {
	return h.K.Unregister(id)
}

func (h KernelDeclarativeHost) Activate(ctx context.Context, id string) error {
	return h.K.Activate(ctx, id)
}

// SiteQuotaBalanceLookup 按 plugin.toml 里的 [[site_quota_rules]] 为未显式配置 QuotaBalanceJson 的站点提供声明式余额查询规则。
func SiteQuotaBalanceLookup(declFn func() *declarative.Engine) func(baseURL string) *sitequota.BalanceConfig {
	return func(baseURL string) *sitequota.BalanceConfig {
		if declFn == nil {
			return nil
		}
		decl := declFn()
		if decl == nil {
			return nil
		}
		u, err := url.Parse(strings.TrimSpace(baseURL))
		host := strings.ToLower(strings.TrimSpace(u.Hostname()))
		if err != nil || host == "" {
			host = strings.ToLower(strings.TrimSpace(baseURL))
		}
		trimmedBase := strings.TrimRight(strings.TrimSpace(baseURL), "/")
		for _, rule := range decl.SiteQuotaRules() {
			mh := strings.ToLower(strings.TrimSpace(rule.MatchHost))
			if mh != "" && (host == mh || strings.Contains(host, mh)) {
				targetURL := strings.ReplaceAll(rule.URL, "{baseUrl}", trimmedBase)
				if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
					targetURL = trimmedBase + "/" + strings.TrimLeft(targetURL, "/")
				}
				return &sitequota.BalanceConfig{
					URL:        targetURL,
					Method:     rule.Method,
					Expression: rule.Expression,
					Currency:   rule.Currency,
				}
			}
		}
		return nil
	}
}

// VendorExtraResolver 按 plugin.toml 里的 [[vendor_patterns]] 扩展未分类模型的厂商识别。
func VendorExtraResolver(declFn func() *declarative.Engine) func(modelName string) (vendorcatalog.Definition, bool) {
	return func(modelName string) (vendorcatalog.Definition, bool) {
		if declFn == nil {
			return vendorcatalog.Definition{}, false
		}
		decl := declFn()
		if decl == nil {
			return vendorcatalog.Definition{}, false
		}
		vp, ok := decl.MatchVendor(modelName)
		if !ok {
			return vendorcatalog.Definition{}, false
		}
		name := strings.TrimSpace(vp.DisplayName)
		if name == "" {
			name = vp.Vendor
		}
		return vendorcatalog.Definition{
			VendorName:       name,
			HeaderBackground: "#4b5563",
			SortOrder:        500,
		}, true
	}
}
