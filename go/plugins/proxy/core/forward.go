package proxycore

// 核心转发执行循环（G3.4，对齐 .NET ProxyForwardService）：
// 尝试次数 = RetryCount+1（401 刷新回调再 +1）；每次尝试独立超时；
// 401 单飞刷新重发 / 403 禁用即失败 / 429 Retry-After 退避（默认 1.5s 封顶 10s）；
// 非流式请求上游回 SSE → 透明聚合（Responses completed / Chat 增量重建）；
// usage 三元组口径与 HasUsableResponse 逐项移植；取消即止不重试。

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/logging"
)

// 常量（对齐 .NET）。
const (
	RateLimitRetryDefaultDelay         = 1500 * time.Millisecond
	RateLimitRetryMaxDelay             = 10 * time.Second
	maxErrorResponseBody               = 8192
	errorBodyReadTimeout               = time.Second
	defaultForwardRequestTimeoutSecond = 60
	// ForceStreamHeader 强制流式标记（网关增强 X-AITool-Force-Stream）。
	ForceStreamHeader = "X-AITool-Force-Stream"
	// AuthModeHeader Anthropic 鉴权形态标记（bearer → Authorization）。
	AuthModeHeader = "X-AITool-Auth-Mode"
)

// ForwardRequest 单次上游转发请求。
type ForwardRequest struct {
	TargetBaseURL         string
	EndpointPathMode      string // standard-root / versioned-base
	TargetPath            string // 如 chat/completions（自动 /v1/ 前缀按模式）
	TargetAPIKey          string
	ProtocolType          string // OpenAI/Anthropic/Responses/Gemini
	TargetModelName       string
	RequestBody           []byte // 客户端原始体（无 Prepared 时改写 model 字段）
	PreparedRequestBody   []byte // 协议转换后的体（优先使用）
	EnableStreaming       bool
	RequestTimeoutSeconds int
	RetryCount            int
	RateLimitRetryCount   int
	ForwardHeaders        http.Header
	ManagedSource            string
	IsGoogleAccount          bool
	StreamIdleTimeoutSeconds int
	// Client 出口客户端（nil = 默认；出口网络/测试注入）。
	Client *http.Client
	// RefreshAPIKey 401 时刷新凭据回调（nil = 不刷新；旧签名兼容测试）。
	RefreshAPIKey func(oldKey string) (string, error)
	// RefreshAPIKeyEx 401 时刷新凭据回调（区分 refused 确定性拒绝与瞬时/网络策略故障，避免误吊销健康账号）。
	RefreshAPIKeyEx func(oldKey string) (newKey string, refused bool, err error)
	// InvalidateCredential 401 后吊销回调（Phase 6 OAuth 失败矩阵）。
	InvalidateCredential func(oldKey string)
	// DisableCredential 403 时禁用回调。
	DisableCredential func()
}

// ForwardResult 转发结果（对齐 .NET ProxyForwardResult）。
type ForwardResult struct {
	Success             bool
	StatusCode          int
	Body                []byte
	InputTokens         int64
	CachedTokens        int64
	OutputTokens        int64
	IsStreaming         bool
	HasStartedStreaming bool
	IsStreamInterrupted bool
	IsCanceled          bool
	FirstTokenMs        int64
	StreamDurationMs    int64
	TotalDurationMs     int64
	ErrorMessage        string
	RateLimitRetryCount int
	RetryAfterSeconds   int
}

// Forwarder 转发器（默认客户端禁自动重定向、禁 Cookie）。
type Forwarder struct {
	Client *http.Client
	// Logger 结构化调试日志器（nil 时回退 slog.Default()）。
	Logger *slog.Logger
	// ChannelRewrite 按 X-AITool-Rewrite-Channel（如 workbuddy）对即将发出的请求体做渠道适配。
	ChannelRewrite func(channel string, body []byte) []byte
	// ChannelPrepare 增强版渠道适配（支持头改写、gzip 请求体、400 恢复重试、SSE/JSON 响应清理）。
	ChannelPrepare func(channel, targetPath string, headers http.Header, body []byte) ChannelPrepared
}

func (f *Forwarder) logger() *slog.Logger {
	if f != nil && f.Logger != nil {
		return f.Logger
	}
	return slog.Default()
}

// NewForwarder 构建默认转发器（使用独立有界连接池 Transport，支持空闲期主动释放连接与 TLS 缓冲区）。
func NewForwarder() *Forwarder {
	return &Forwarder{Client: defaultClient()}
}

// CloseIdleConnections 主动关闭默认转发器中闲置的上游长连接，便于空闲期归还 TLS/socket 缓冲区内存。
func (f *Forwarder) CloseIdleConnections() {
	if f == nil || f.Client == nil {
		return
	}
	f.Client.CloseIdleConnections()
}

func defaultClient() *http.Client {
	tr := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		MaxIdleConns:          64,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse // 禁自动重定向（红线 4）
		},
		Timeout: 0, // 每次尝试用 ctx 超时（对齐 InfiniteTimeSpan）
	}
}

// ResolveEndpointPath 端点路径（对齐 .NET SiteEndpointPathResolver；v1internal:* 保持根相对）。
func ResolveEndpointPath(mode, endpoint string) string {
	normalized := strings.Trim(endpoint, "/")
	if strings.HasPrefix(strings.ToLower(normalized), "v1internal:") {
		return "/" + normalized
	}
	if strings.EqualFold(strings.TrimSpace(mode), "versioned-base") {
		return "/" + normalized
	}
	return "/v1/" + normalized
}

// BuildUpstreamURL 组完整 URL。
func BuildUpstreamURL(baseURL, mode, endpoint string) string {
	return strings.TrimRight(baseURL, "/") + "/" + strings.TrimLeft(ResolveEndpointPath(mode, endpoint), "/")
}

// Forward 非流式转发（含强制流式聚合）。
func (f *Forwarder) Forward(ctx context.Context, req *ForwardRequest) *ForwardResult {
	attempts := maxInt(0, req.RetryCount) + 1
	maxAttempts := attempts
	if req.RefreshAPIKey != nil || req.RefreshAPIKeyEx != nil {
		maxAttempts++
	}
	tokenRefreshAttempted := false
	currentAPIKey := req.TargetAPIKey
	rateLimit429Count, rateLimit429Retries := 0, 0
	body, bodyIsPrepared := prepareRequestBody(req)
	chPrep := f.applyChannelPrepare(req, body)
	body = chPrep.Body
	effHeaders := chPrep.Headers
	channelRetryStep := 0
	isStreaming := req.EnableStreaming || (!bodyIsPrepared && isStreamingRequest(req.RequestBody))
	fsHdr := strings.TrimSpace(headerGetCI(effHeaders, ForceStreamHeader))
	hasForceStream := strings.EqualFold(fsHdr, "true") || fsHdr == "1"
	upstreamBodyStream := bodyIsPrepared && isStreamingRequest(body)
	forceUpstreamStream := !isStreaming && (hasForceStream || upstreamBodyStream)
	if forceUpstreamStream && hasForceStream {
		body = forceStreamTrue(body, req.ProtocolType)
	}
	totalStart := time.Now()

	attempt := 0
	for attempt < maxAttempts {
		start := time.Now()
		reqTimeoutSec := resolveRequestTimeoutSeconds(req)
		result, consumeAttempt := func() (res *ForwardResult, consume bool) {
			resp, cancelReq, establishTimedOut, err := f.sendWithEstablishTimeout(ctx, req, effHeaders, body, currentAPIKey, isStreaming || forceUpstreamStream, chPrep.GzipBody)
			if err != nil {
				if ctx.Err() != nil {
					return &ForwardResult{IsCanceled: true, IsStreaming: isStreaming,
						TotalDurationMs: msSince(totalStart), ErrorMessage: err.Error()}, true
				}
				// 连接/建连阶段失败（含建连超时）
				if establishTimedOut {
					if attempt >= maxAttempts-1 {
						return &ForwardResult{Success: false, StatusCode: 504, IsStreaming: isStreaming,
							TotalDurationMs: msSince(totalStart), ErrorMessage: "上游请求超时（" + fmt.Sprintf("%ds", reqTimeoutSec) + "）"}, true
					}
					return nil, true // 重试下一尝试
				}
				if attempt >= maxAttempts-1 {
					return &ForwardResult{Success: false, StatusCode: 502, IsStreaming: isStreaming,
						TotalDurationMs: msSince(totalStart), ErrorMessage: upstreamError(err)}, true
				}
				return nil, true
			}
			defer cancelReq()
			defer resp.Body.Close()

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				if resp.StatusCode == http.StatusBadRequest && chPrep.RetryOn400 != nil && channelRetryStep < 2 {
					errBody := readErrorBodyLimited(resp.Body, maxErrorResponseBody, errorBodyReadTimeout)
					if nextBody, ok := chPrep.RetryOn400(body, errBody, channelRetryStep); ok {
						channelRetryStep++
						f.logger().Info("proxy.forward: 渠道 400 恢复重试",
							"step", channelRetryStep,
							"targetPath", req.TargetPath,
							"targetHost", logging.SafeHost(req.TargetBaseURL),
						)
						body = nextBody
						return nil, false
					}
					return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errBody,
						IsStreaming: isStreaming, TotalDurationMs: msSince(totalStart),
						ErrorMessage:        orStr(string(errBody), "上游返回 HTTP 400"),
						RateLimitRetryCount: rateLimit429Retries}, true
				}
				var res *ForwardResult
				var advance bool
				res, advance, currentAPIKey = f.handleUpstreamError(ctx, resp, req, currentAPIKey, &tokenRefreshAttempted,
					&rateLimit429Count, &rateLimit429Retries, isStreaming, totalStart)
				if res != nil {
					return res, true
				}
				return nil, advance // false → 401 刷新/429 退避重发不消耗预算
			}

			if isStreaming || (forceUpstreamStream && strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream")) {
				if chPrep.CleanSSEPayload != nil {
					resp.Body = newSSECleanReadCloser(resp.Body, chPrep.CleanSSEPayload)
				}
				res := f.consumeStreaming(ctx, resp, req, start, totalStart, forceUpstreamStream)
				if res.Success && chPrep.CleanResponseJSON != nil && len(res.Body) > 0 {
					res.Body = chPrep.CleanResponseJSON(res.Body)
				}
				res.RateLimitRetryCount = rateLimit429Retries
				if res.Success || res.IsCanceled || res.HasStartedStreaming || attempt >= maxAttempts-1 {
					return res, true
				}
				return res, true // 已开始流式不回退（红线 6）
			}

			rem := time.Duration(reqTimeoutSec)*time.Second - time.Since(start)
			if rem <= 0 {
				if attempt >= maxAttempts-1 {
					return &ForwardResult{Success: false, StatusCode: 504,
						TotalDurationMs: msSince(totalStart), ErrorMessage: "上游请求超时（" + fmt.Sprintf("%ds", reqTimeoutSec) + "）"}, true
				}
				return nil, true
			}
			var bodyTimedOut atomic.Bool
			bodyTimer := time.AfterFunc(rem, func() {
				bodyTimedOut.Store(true)
				cancelReq()
			})
			raw, err := readBodyLimited(resp.Body, maxResponseBody)
			bodyTimer.Stop()
			if err != nil || bodyTimedOut.Load() {
				if ctx.Err() != nil {
					return &ForwardResult{IsCanceled: true, TotalDurationMs: msSince(totalStart)}, true
				}
				if bodyTimedOut.Load() {
					if attempt >= maxAttempts-1 {
						return &ForwardResult{Success: false, StatusCode: 504,
							TotalDurationMs: msSince(totalStart), ErrorMessage: "上游请求超时（" + fmt.Sprintf("%ds", reqTimeoutSec) + "）"}, true
					}
					return nil, true
				}
				return &ForwardResult{Success: false, StatusCode: 502, TotalDurationMs: msSince(totalStart),
					ErrorMessage: upstreamError(err)}, true
			}
			aggregated := aggregateIfSSE(req.ProtocolType, resp, raw)
			if aggregated != nil {
				raw = aggregated
			}
			if chPrep.CleanResponseJSON != nil && len(raw) > 0 {
				raw = chPrep.CleanResponseJSON(raw)
			}
			in, cached, out := ExtractUsage(raw, req.ProtocolType)
			if hasUsableResponse(raw, req.ProtocolType) {
				return &ForwardResult{Success: true, StatusCode: resp.StatusCode, Body: raw,
					InputTokens: in, CachedTokens: cached, OutputTokens: out,
					TotalDurationMs: msSince(totalStart), RateLimitRetryCount: rateLimit429Retries}, true
			}
			if attempt >= maxAttempts-1 {
				failStatus := resp.StatusCode
				failBody := raw
				failMsg := buildFailureMessage(raw, req.ProtocolType)
				failRetryAfter := 0
				if failStatus >= 200 && failStatus < 300 {
					var sseErr *SSEErrorInfo
					if looksLikeSSE(raw) {
						for _, evt := range splitSSEEvents(string(raw)) {
							if info, ok := ParseSSEErrorPayload(evt); ok {
								sseErr = info
								break
							}
						}
					} else if info, ok := ParseSSEErrorPayload(string(raw)); ok {
						sseErr = info
					}
					if sseErr != nil {
						failStatus = sseErr.StatusCode
						failMsg = sseErr.FormattedMessage()
						failRetryAfter = sseErr.RetryAfterSeconds
						if looksLikeSSE(raw) {
							failBody = nil
						}
					}
				}
				return &ForwardResult{Success: false, StatusCode: failStatus, Body: failBody,
					InputTokens: in, CachedTokens: cached, OutputTokens: out,
					TotalDurationMs: msSince(totalStart), ErrorMessage: failMsg,
					RateLimitRetryCount: rateLimit429Retries, RetryAfterSeconds: failRetryAfter}, true
			}
			return nil, true // 不可用响应 → 重试
		}()
		if result != nil {
			return result
		}
		if consumeAttempt {
			attempt++
		}
		_ = start
	}
	return &ForwardResult{Success: false, StatusCode: 502, IsStreaming: isStreaming,
		TotalDurationMs: msSince(totalStart), ErrorMessage: "转发尝试耗尽",
		RateLimitRetryCount: rateLimit429Retries}
}

// handleUpstreamError 非 2xx 分支。返回 (nil,false)=重发不消耗预算（401 刷新/429 退避）；
// (nil,true)=常规失败消耗预算；非 nil=终态。
func (f *Forwarder) handleUpstreamError(ctx context.Context, resp *http.Response, req *ForwardRequest,
	currentAPIKey string, tokenRefreshed *bool, rlCount, rlRetries *int,
	isStreaming bool, totalStart time.Time) (*ForwardResult, bool, string) {
	if resp.StatusCode == http.StatusUnauthorized && (req.RefreshAPIKeyEx != nil || req.RefreshAPIKey != nil) && !*tokenRefreshed {
		*tokenRefreshed = true
		if req.RefreshAPIKeyEx != nil {
			refreshed, refused, err := req.RefreshAPIKeyEx(currentAPIKey)
			if err == nil && refreshed != "" {
				return nil, false, refreshed // 重发（同一尝试预算）
			}
			// 仅上游确定性拒绝 refresh_token（refused=true）才吊销凭据；网络/代理策略故障与瞬时错误绝不置 RequiresReauth。
			if refused && req.InvalidateCredential != nil {
				req.InvalidateCredential(currentAPIKey)
			}
		} else {
			refreshed, err := req.RefreshAPIKey(currentAPIKey)
			if err == nil && refreshed != "" {
				return nil, false, refreshed // 重发（同一尝试预算）
			}
			if req.InvalidateCredential != nil {
				req.InvalidateCredential(currentAPIKey)
			}
		}
	} else if resp.StatusCode == http.StatusUnauthorized && req.InvalidateCredential != nil {
		// 无刷新能力的账号或已刷新重发仍返回 401 时吊销凭据。
		req.InvalidateCredential(currentAPIKey)
	}
	errorBody := readErrorBodyLimited(resp.Body, maxErrorResponseBody, errorBodyReadTimeout)
	if resp.StatusCode == http.StatusForbidden && req.DisableCredential != nil {
		req.DisableCredential()
		return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errorBody,
			IsStreaming: isStreaming, TotalDurationMs: msSince(totalStart),
			ErrorMessage: orStr(string(errorBody), "上游返回 HTTP 403")}, true, currentAPIKey
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		// 配额/余额耗尽属于确定性耗尽，原地退避重发同一账号毫无意义，直接交由上层切换候选。
		if LooksLikeQuotaExhaustion(string(errorBody)) {
			return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errorBody,
				IsStreaming: isStreaming, TotalDurationMs: msSince(totalStart),
				ErrorMessage:        orStr(string(errorBody), "上游返回 HTTP 429"),
				RateLimitRetryCount: *rlRetries,
				RetryAfterSeconds:   retryAfterSeconds(resp)}, true, currentAPIKey
		}
		*rlCount++
		if *rlCount < maxInt(1, req.RateLimitRetryCount) {
			*rlRetries++
			delay := resolve429Delay(resp)
			if delay > 0 {
				select {
				case <-ctx.Done():
					return &ForwardResult{IsCanceled: true, TotalDurationMs: msSince(totalStart)}, true, currentAPIKey
				case <-time.After(delay):
				}
			}
			return nil, false, currentAPIKey // 重发
		}
		return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errorBody,
			IsStreaming: isStreaming, TotalDurationMs: msSince(totalStart),
			ErrorMessage: string(errorBody), RateLimitRetryCount: *rlRetries,
			RetryAfterSeconds: retryAfterSeconds(resp)}, true, currentAPIKey
	}
	return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errorBody,
		IsStreaming: isStreaming, TotalDurationMs: msSince(totalStart),
		ErrorMessage:        orStr(string(errorBody), "上游返回 HTTP "+strconv.Itoa(resp.StatusCode)),
		RateLimitRetryCount: *rlRetries, RetryAfterSeconds: retryAfterSeconds(resp)}, true, currentAPIKey
}

// consumeStreaming 流式消费（SSE 行缓冲扩容红线；块间空闲超时/首块时间/中断/取消语义）。
func (f *Forwarder) consumeStreaming(ctx context.Context, resp *http.Response, req *ForwardRequest,
	start, totalStart time.Time, forceStream bool) *ForwardResult {
	res := &ForwardResult{IsStreaming: true, StatusCode: resp.StatusCode}
	idle := resolveStreamIdleTimeout(req)
	var idleTimedOut atomic.Bool
	var idleTimer *time.Timer
	if idle > 0 {
		idleTimer = time.AfterFunc(idle, func() {
			idleTimedOut.Store(true)
			_ = resp.Body.Close()
		})
		defer idleTimer.Stop()
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024) // SSE 行缓冲红线：64KB 起步 8MB 封顶
	firstAt := int64(-1)
	var sawDone bool
	var sseErr *SSEErrorInfo
	var sseBuf bytes.Buffer
	var eventData strings.Builder
	flushSSEEvent := func() bool {
		payload := strings.TrimSpace(eventData.String())
		eventData.Reset()
		if payload == "" {
			return false
		}
		if payload == "[DONE]" {
			sawDone = true
			return true
		}
		if info, ok := ParseSSEErrorPayload(payload); ok && sseErr == nil {
			sseErr = info
		}
		if strings.Contains(payload, `"type":"response.completed"`) || strings.Contains(payload, `"type": "response.completed"`) ||
			strings.Contains(payload, `"type":"response.incomplete"`) || strings.Contains(payload, `"type": "response.incomplete"`) {
			sawDone = true
		} else if strings.EqualFold(req.ProtocolType, "Gemini") && geminiPayloadHasFinishReason(payload) {
			sawDone = true
		}
		if in, cached, out, ok := extractUsageFromSSEPayload(payload, req.ProtocolType); ok {
			if in > 0 {
				res.InputTokens = in
			}
			if cached > 0 {
				res.CachedTokens = cached
			}
			if out > 0 {
				res.OutputTokens = out
			}
		}
		return false
	}
	for scanner.Scan() {
		if idleTimer != nil {
			idleTimer.Reset(idle)
		}
		if ctx.Err() != nil {
			res.IsCanceled = true
			break
		}
		line := scanner.Bytes()
		if forceStream && sseBuf.Len() < maxResponseBody {
			sseBuf.Write(line)
			sseBuf.WriteByte('\n')
		}
		if len(line) == 0 {
			if flushSSEEvent() {
				break
			}
			continue
		}
		if firstAt < 0 {
			firstAt = msSince(start)
			res.FirstTokenMs = firstAt
			res.HasStartedStreaming = true
		}
		res.StreamDurationMs = msSince(start)
		lineStr := string(line)
		if strings.HasPrefix(lineStr, "event:") && strings.EqualFold(strings.TrimSpace(lineStr[6:]), "message_stop") {
			sawDone = true
		}
		if strings.HasPrefix(lineStr, "data:") {
			part := strings.TrimSpace(lineStr[5:])
			if eventData.Len() > 0 {
				prev := strings.TrimSpace(eventData.String())
				if prev == "[DONE]" || part == "[DONE]" || json.Valid([]byte(prev)) {
					if flushSSEEvent() {
						break
					}
				} else {
					eventData.WriteByte('\n')
				}
			}
			eventData.WriteString(part)
		}
	}
	if !res.IsCanceled && eventData.Len() > 0 {
		_ = flushSSEEvent()
	}
	if ctx.Err() != nil {
		res.IsCanceled = true
	} else if idleTimedOut.Load() {
		res.IsStreamInterrupted = true
		res.ErrorMessage = "upstream stream idle timeout"
	} else if scanner.Err() != nil {
		res.IsStreamInterrupted = !res.IsCanceled
		if res.ErrorMessage == "" && !res.IsCanceled {
			res.ErrorMessage = upstreamError(scanner.Err())
		}
	}
	if !sawDone && !res.IsCanceled && !res.IsStreamInterrupted {
		// 无终止符且未取消：中断态（forceStream 聚合路径按失败处理）
		res.IsStreamInterrupted = true
	}
	res.TotalDurationMs = msSince(totalStart)
	if forceStream && !res.IsCanceled {
		rawSSE := sseBuf.Bytes()
		if strings.EqualFold(req.ProtocolType, "Gemini") {
			if geminiSSEHasFinishReason(string(rawSSE)) {
				res.Body = rawSSE
				res.IsStreamInterrupted = false
			} else {
				res.IsStreamInterrupted = true
			}
		} else if agg := aggregateIfSSE(req.ProtocolType, &http.Response{Header: http.Header{"Content-Type": []string{"text/event-stream"}}}, rawSSE); agg != nil {
			res.Body = agg
			res.IsStreamInterrupted = false
			in, cached, out := ExtractUsage(agg, req.ProtocolType)
			if in+cached+out > 0 {
				res.InputTokens, res.CachedTokens, res.OutputTokens = in, cached, out
			}
		}
		// 强制流式聚合失败即失败（非流式语义）
		if res.IsStreamInterrupted || len(res.Body) == 0 || sseErr != nil {
			res.Success = false
			if sseErr != nil {
				res.Body = nil
				if sseErr.StatusCode >= 400 {
					res.StatusCode = sseErr.StatusCode
				}
				if sseErr.RetryAfterSeconds > 0 {
					res.RetryAfterSeconds = sseErr.RetryAfterSeconds
				}
				res.ErrorMessage = sseErr.FormattedMessage()
			} else if res.StatusCode >= 200 && res.StatusCode < 300 {
				if idleTimedOut.Load() {
					res.StatusCode = http.StatusGatewayTimeout
				} else {
					res.StatusCode = http.StatusBadGateway
				}
			}
			if res.ErrorMessage == "" {
				res.ErrorMessage = "上游流未完整收尾"
			}
			return res
		}
		res.Success = true
		return res
	}
	if res.IsCanceled {
		res.Success = false
		return res
	}
	if sseErr != nil {
		res.IsStreamInterrupted = true
		if sseErr.StatusCode >= 400 {
			res.StatusCode = sseErr.StatusCode
		}
		if sseErr.RetryAfterSeconds > 0 {
			res.RetryAfterSeconds = sseErr.RetryAfterSeconds
		}
		res.ErrorMessage = sseErr.FormattedMessage()
	} else if res.IsStreamInterrupted && res.StatusCode >= 200 && res.StatusCode < 300 {
		if idleTimedOut.Load() {
			res.StatusCode = http.StatusGatewayTimeout
		} else {
			res.StatusCode = http.StatusBadGateway
		}
	}
	res.Success = !res.IsStreamInterrupted
	if res.Success && res.ErrorMessage == "" && res.HasStartedStreaming && res.StreamDurationMs == 0 {
		res.StreamDurationMs = msSince(start)
	}
	return res
}

// Send 暴露给入站流式直连（返回未读响应体，调用方负责关闭）。
func (f *Forwarder) Send(ctx context.Context, req *ForwardRequest) (*http.Response, error) {
	body, _ := prepareRequestBody(req)
	chPrep := f.applyChannelPrepare(req, body)
	resp, err := f.send(ctx, req, chPrep.Headers, chPrep.Body, req.TargetAPIKey, req.EnableStreaming, chPrep.GzipBody)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && chPrep.CleanSSEPayload != nil &&
		strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") {
		resp.Body = newSSECleanReadCloser(resp.Body, chPrep.CleanSSEPayload)
	}
	return resp, nil
}

// SendWithRetry 流式转发前建连阶段支持建连超时、401 刷新/吊销、403 禁用、429 退避与连接级重试。
// 成功返回 2xx *http.Response + resolvedKey（响应体 Close 时自动清理建连上下文，不再受建连超时限制）。
func (f *Forwarder) SendWithRetry(ctx context.Context, req *ForwardRequest) (*http.Response, *ForwardResult, string) {
	attempts := maxInt(0, req.RetryCount) + 1
	maxAttempts := attempts
	if req.RefreshAPIKey != nil || req.RefreshAPIKeyEx != nil {
		maxAttempts++
	}
	tokenRefreshAttempted := false
	currentAPIKey := req.TargetAPIKey
	rateLimit429Count, rateLimit429Retries := 0, 0
	body, _ := prepareRequestBody(req)
	chPrep := f.applyChannelPrepare(req, body)
	body = chPrep.Body
	effHeaders := chPrep.Headers
	channelRetryStep := 0
	totalStart := time.Now()
	reqTimeoutSec := resolveRequestTimeoutSeconds(req)

	for attempt := 0; attempt < maxAttempts; {
		resp, cancelReq, establishTimedOut, err := f.sendWithEstablishTimeout(ctx, req, effHeaders, body, currentAPIKey, req.EnableStreaming, chPrep.GzipBody)
		if err != nil {
			if ctx.Err() != nil {
				return nil, &ForwardResult{IsCanceled: true, IsStreaming: req.EnableStreaming,
					TotalDurationMs: msSince(totalStart), ErrorMessage: err.Error()}, currentAPIKey
			}
			if attempt >= maxAttempts-1 {
				if establishTimedOut {
					return nil, &ForwardResult{Success: false, StatusCode: 504, IsStreaming: req.EnableStreaming,
						TotalDurationMs:     msSince(totalStart),
						ErrorMessage:        "上游请求超时（" + fmt.Sprintf("%ds", reqTimeoutSec) + "）",
						RateLimitRetryCount: rateLimit429Retries}, currentAPIKey
				}
				return nil, &ForwardResult{Success: false, StatusCode: 502, IsStreaming: req.EnableStreaming,
					TotalDurationMs: msSince(totalStart), ErrorMessage: upstreamError(err), RateLimitRetryCount: rateLimit429Retries}, currentAPIKey
			}
			attempt++
			continue
		}
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			innerBody := resp.Body
			if chPrep.CleanSSEPayload != nil &&
				(strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") || req.EnableStreaming) {
				innerBody = newSSECleanReadCloser(innerBody, chPrep.CleanSSEPayload)
			}
			resp.Body = &closeHookReadCloser{ReadCloser: innerBody, onClose: cancelReq}
			return resp, nil, currentAPIKey
		}
		if resp.StatusCode == http.StatusBadRequest && chPrep.RetryOn400 != nil && channelRetryStep < 2 {
			errBody := readErrorBodyLimited(resp.Body, maxErrorResponseBody, errorBodyReadTimeout)
			_ = resp.Body.Close()
			cancelReq()
			if nextBody, ok := chPrep.RetryOn400(body, errBody, channelRetryStep); ok {
				channelRetryStep++
				f.logger().Info("proxy.forward: 渠道 400 恢复重试",
					"step", channelRetryStep,
					"targetPath", req.TargetPath,
					"targetHost", logging.SafeHost(req.TargetBaseURL),
				)
				body = nextBody
				continue
			}
			return nil, &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errBody,
				IsStreaming: req.EnableStreaming, TotalDurationMs: msSince(totalStart),
				ErrorMessage:        orStr(string(errBody), "上游返回 HTTP 400"),
				RateLimitRetryCount: rateLimit429Retries}, currentAPIKey
		}
		res, advance, nextKey := f.handleUpstreamError(ctx, resp, req, currentAPIKey, &tokenRefreshAttempted,
			&rateLimit429Count, &rateLimit429Retries, req.EnableStreaming, totalStart)
		_ = resp.Body.Close()
		cancelReq()
		currentAPIKey = nextKey
		if res != nil {
			return nil, res, currentAPIKey
		}
		if advance {
			attempt++
		}
	}
	return nil, &ForwardResult{Success: false, StatusCode: 502, IsStreaming: req.EnableStreaming,
		TotalDurationMs: msSince(totalStart), ErrorMessage: "转发尝试耗尽", RateLimitRetryCount: rateLimit429Retries}, currentAPIKey
}

func (f *Forwarder) sendWithEstablishTimeout(ctx context.Context, req *ForwardRequest, headers http.Header, body []byte, apiKey string, streaming, gzipBody bool) (*http.Response, context.CancelFunc, bool, error) {
	timeoutSec := resolveRequestTimeoutSeconds(req)
	reqCtx, cancelReq := context.WithCancel(ctx)
	var timedOut atomic.Bool
	timer := time.AfterFunc(time.Duration(timeoutSec)*time.Second, func() {
		timedOut.Store(true)
		cancelReq()
	})
	resp, err := f.send(reqCtx, req, headers, body, apiKey, streaming, gzipBody)
	timer.Stop()
	if err != nil || timedOut.Load() {
		if resp != nil {
			_ = resp.Body.Close()
		}
		cancelReq()
		if err == nil {
			err = context.DeadlineExceeded
		}
		return nil, nil, timedOut.Load(), err
	}
	return resp, cancelReq, false, nil
}

type closeHookReadCloser struct {
	io.ReadCloser
	once    sync.Once
	onClose func()
}

func (c *closeHookReadCloser) Close() error {
	err := c.ReadCloser.Close()
	c.once.Do(func() {
		if c.onClose != nil {
			c.onClose()
		}
	})
	return err
}

func resolveRequestTimeoutSeconds(req *ForwardRequest) int {
	if req != nil && req.RequestTimeoutSeconds > 0 {
		return req.RequestTimeoutSeconds
	}
	return defaultForwardRequestTimeoutSecond
}

func resolveStreamIdleTimeout(req *ForwardRequest) time.Duration {
	if req != nil && req.StreamIdleTimeoutSeconds > 0 {
		return time.Duration(req.StreamIdleTimeoutSeconds) * time.Second
	}
	return time.Duration(resolveRequestTimeoutSeconds(req)) * time.Second
}

func readErrorBodyLimited(body io.ReadCloser, maxBytes int64, timeout time.Duration) []byte {
	if body == nil {
		return nil
	}
	if timeout > 0 {
		timer := time.AfterFunc(timeout, func() { _ = body.Close() })
		defer timer.Stop()
	}
	data, _ := readBodyLimited(body, maxBytes)
	return data
}

// DetectWorkBuddyFallbackChannel 根据目标 URL 与请求头特征识别 WorkBuddy 渠道兜底值（"workbuddy-ai" / "workbuddy" / ""）。
// 严格按国际版信号优先于 CN 信号判定，避免 WorkBuddyGlobalChatUserAgent 中的 "WorkBuddy/" 误判为 CN。
func DetectWorkBuddyFallbackChannel(targetURL string, headers http.Header) string {
	xDomain := strings.ToLower(strings.TrimSpace(headerGetCI(headers, "X-Domain")))
	ua := strings.ToLower(strings.TrimSpace(headerGetCI(headers, "User-Agent")))
	ideType := strings.TrimSpace(headerGetCI(headers, "X-IDE-Type"))
	ideName := strings.TrimSpace(headerGetCI(headers, "X-IDE-Name"))
	codeBuddyReq := strings.TrimSpace(headerGetCI(headers, "X-CodeBuddy-Request"))

	// 1. 国际版域名/URL 优先
	if matchesDomainSignal(targetURL, xDomain, "workbuddy.ai") {
		return "workbuddy-ai"
	}
	// 2. 国际版 UA 优先于 CN UA（WorkBuddyGlobal UA 同时包含 WorkBuddy/ 与 workbuddy-ai/）
	if strings.Contains(ua, "workbuddy-ai/") {
		return "workbuddy-ai"
	}
	// 3. CN 域名/URL
	if matchesDomainSignal(targetURL, xDomain, "copilot.tencent.com") ||
		matchesDomainSignal(targetURL, xDomain, "codebuddy.cn") {
		return "workbuddy"
	}
	// 4. CN UA
	if strings.Contains(ua, "workbuddy/") {
		return "workbuddy"
	}
	// 5. IDE / CodeBuddy 头兜底
	if strings.EqualFold(ideType, "WorkBuddy") ||
		strings.EqualFold(ideName, "WorkBuddy") ||
		codeBuddyReq != "" {
		if matchesDomainSignal(targetURL, xDomain, "workbuddy.ai") ||
			strings.Contains(ua, "workbuddy-ai") {
			return "workbuddy-ai"
		}
		return "workbuddy"
	}
	return ""
}

func matchesDomainSignal(rawURL, xDomain, domainSuffix string) bool {
	if hostMatchesSuffix(extractURLHost(rawURL), domainSuffix) {
		return true
	}
	return hostMatchesSuffix(extractDomainHost(xDomain), domainSuffix)
}

func extractURLHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	if u, err := url.Parse(trimmed); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname())
	}
	return ""
}

func extractDomainHost(rawDomain string) string {
	trimmed := strings.TrimSpace(rawDomain)
	if trimmed == "" {
		return ""
	}
	if !strings.Contains(trimmed, "://") {
		trimmed = "https://" + trimmed
	}
	if u, err := url.Parse(trimmed); err == nil && u.Hostname() != "" {
		return strings.ToLower(u.Hostname())
	}
	return ""
}

func hostMatchesSuffix(host, domainSuffix string) bool {
	if host == "" || domainSuffix == "" {
		return false
	}
	return host == domainSuffix || strings.HasSuffix(host, "."+domainSuffix)
}

// applyChannelPrepare 渠道内容与请求头适配（WorkBuddy CN/AI 11128、fitTools、确定性 ID、gzip、响应清理等）。
func (f *Forwarder) applyChannelPrepare(req *ForwardRequest, body []byte) ChannelPrepared {
	if req == nil {
		return ChannelPrepared{Body: body}
	}
	headers := req.ForwardHeaders
	ch := strings.TrimSpace(headerGetCI(headers, RewriteChannelHeader))
	usedFallback := false
	if ch == "" {
		ch = DetectWorkBuddyFallbackChannel(req.TargetBaseURL, headers)
		usedFallback = ch != ""
	}
	if ch == "" {
		return ChannelPrepared{Body: body, Headers: headers}
	}
	if usedFallback {
		f.logger().Info("proxy.forward: 触发 WorkBuddy 渠道特征兜底",
			"detectedChannel", ch,
			"targetPath", req.TargetPath,
			"targetHost", logging.SafeHost(req.TargetBaseURL),
		)
	} else {
		f.logger().Debug("proxy.forward: 应用渠道适配器",
			"channel", ch,
			"targetPath", req.TargetPath,
			"source", "header",
		)
	}
	if f.ChannelPrepare != nil {
		cloned := cloneHeader(headers)
		if cloned == nil {
			cloned = http.Header{}
		}
		if usedFallback {
			cloned.Set(RewriteChannelHeader, ch)
		}
		prep := f.ChannelPrepare(ch, req.TargetPath, cloned, body)
		if prep.Headers == nil {
			prep.Headers = cloned
		}
		return prep
	}
	if f.ChannelRewrite != nil {
		return ChannelPrepared{Body: f.ChannelRewrite(ch, body), Headers: headers}
	}
	return ChannelPrepared{Body: body, Headers: headers}
}

// send 构建并发送上游请求（认证头对齐 .NET BuildRequestMessage：Anthropic x-api-key
// 默认 / bearer 模式切换；Gemini x-goog-api-key 或 Google Antigravity Bearer + chunked + gzip）。

func (f *Forwarder) send(ctx context.Context, req *ForwardRequest, forwardHeaders http.Header, body []byte, apiKey string, streaming, gzipBody bool) (*http.Response, error) {
	url := BuildUpstreamURL(req.TargetBaseURL, req.EndpointPathMode, req.TargetPath)
	googleAccount := req.IsGoogleAccount || strings.EqualFold(req.ManagedSource, "Google")
	wireBody := body
	encodedGzip := false
	if gzipBody && !googleAccount && len(body) > 0 {
		if gz, err := gzipBytes(body); err == nil {
			wireBody = gz
			encodedGzip = true
		}
	}
	var reqBody io.Reader
	if googleAccount {
		// 隐藏 Content-Length 触发 Transfer-Encoding: chunked（对齐官方 Antigravity CLI 抓包）
		reqBody = struct{ io.Reader }{bytes.NewReader(wireBody)}
	} else {
		reqBody = bytes.NewReader(wireBody)
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, reqBody)
	if err != nil {
		return nil, err
	}
	if googleAccount {
		httpReq.ContentLength = -1
	}
	proto := req.ProtocolType
	switch {
	case googleAccount:
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	case strings.EqualFold(proto, "Anthropic"):
		isBearer := strings.EqualFold(strings.TrimSpace(headerGetCI(forwardHeaders, AuthModeHeader)), "bearer")
		if isBearer {
			httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		} else {
			httpReq.Header.Set("x-api-key", apiKey)
		}
		if ver := strings.TrimSpace(headerGetCI(forwardHeaders, "anthropic-version")); ver != "" {
			httpReq.Header.Set("anthropic-version", ver)
		} else {
			httpReq.Header.Set("anthropic-version", "2023-06-01")
		}
		if isBearer {
			mergedBeta := mergeCommaTokensCI(headerValuesCI(forwardHeaders, "anthropic-beta"), "oauth-2025-04-20")
			httpReq.Header.Set("anthropic-beta", mergedBeta)
		}
	case strings.EqualFold(proto, "Gemini"):
		httpReq.Header.Set("x-goog-api-key", apiKey)
	default:
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, vs := range forwardHeaders {
		for _, v := range vs {
			if err := clientemulation.ValidateHeaderPair(k, v); err != nil {
				return nil, fmt.Errorf("proxy: 请求头非法: %w", err)
			}
		}
		lk := strings.ToLower(k)
		switch lk {
		case "authorization", "x-api-key", "x-goog-api-key", "anthropic-version", "host", "content-length",
			"x-aitool-rewrite-channel", "x-aitool-force-stream", "x-aitool-auth-mode",
			"x-aitool-schema-mode", "x-aitool-prompt-mode", "x-aitool-tool-mode":
			continue // 保留上文设置的鉴权头；禁透传 hop 与内部标记头
		case "anthropic-beta":
			if httpReq.Header.Get("anthropic-beta") != "" {
				continue // 已在上文并入 oauth-2025-04-20
			}
		}
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}
	if encodedGzip {
		httpReq.Header.Set("Content-Encoding", "gzip")
	}
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if httpReq.Header.Get("Accept") == "" {
		if streaming {
			httpReq.Header.Set("Accept", "text/event-stream")
		} else {
			httpReq.Header.Set("Accept", "application/json")
		}
	}
	client := f.Client
	if req.Client != nil {
		client = req.Client
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Encoding")), "gzip") {
		gz, gerr := gzip.NewReader(resp.Body)
		if gerr == nil {
			resp.Body = &gzipReadCloser{gz: gz, raw: resp.Body}
			resp.Header.Del("Content-Encoding")
			resp.Header.Del("Content-Length")
			resp.ContentLength = -1
		}
	}
	return resp, nil
}

type gzipReadCloser struct {
	gz  *gzip.Reader
	raw io.ReadCloser
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }
func (g *gzipReadCloser) Close() error {
	_ = g.gz.Close()
	return g.raw.Close()
}

// ---- 请求体准备 ----

const maxResponseBody = 32 << 20

func prepareRequestBody(req *ForwardRequest) ([]byte, bool) {
	if len(req.PreparedRequestBody) > 0 {
		return req.PreparedRequestBody, true
	}
	return modifyModelField(req.RequestBody, req.TargetModelName), false
}

// modifyModelField 改写 model 字段（解析失败原样返回）。
func modifyModelField(body []byte, model string) []byte {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil || model == "" {
		return body
	}
	root["model"] = model
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

func isStreamingRequest(body []byte) bool {
	var probe struct {
		Stream *bool `json:"stream"`
	}
	if json.Unmarshal(body, &probe) != nil || probe.Stream == nil {
		return false
	}
	return *probe.Stream
}

// forceStreamTrue 注入 stream:true（Chat 形态补齐 stream_options.include_usage=true）。
func forceStreamTrue(body []byte, protocolType string) []byte {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body
	}
	root["stream"] = true
	if !strings.EqualFold(protocolType, "Responses") &&
		!strings.EqualFold(protocolType, "Anthropic") &&
		!strings.EqualFold(protocolType, "Gemini") {
		if opts, ok := root["stream_options"].(map[string]any); ok && opts != nil {
			opts["include_usage"] = true
		} else {
			root["stream_options"] = map[string]any{"include_usage": true}
		}
	}
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

func headerGetCI(h http.Header, key string) string {
	if h == nil {
		return ""
	}
	if v := h.Get(key); v != "" {
		return v
	}
	for k, vs := range h {
		if strings.EqualFold(k, key) && len(vs) > 0 {
			return vs[0]
		}
	}
	return ""
}

func headerValuesCI(h http.Header, key string) []string {
	if h == nil {
		return nil
	}
	var out []string
	for k, vs := range h {
		if strings.EqualFold(k, key) {
			out = append(out, vs...)
		}
	}
	return out
}

func mergeCommaTokensCI(baseValues []string, additions ...string) string {
	var tokens []string
	seen := make(map[string]struct{})
	appendRaw := func(raw string) {
		for _, part := range strings.Split(raw, ",") {
			tok := strings.TrimSpace(part)
			if tok == "" {
				continue
			}
			lk := strings.ToLower(tok)
			if _, exists := seen[lk]; exists {
				continue
			}
			seen[lk] = struct{}{}
			tokens = append(tokens, tok)
		}
	}
	for _, v := range baseValues {
		appendRaw(v)
	}
	for _, v := range additions {
		appendRaw(v)
	}
	return strings.Join(tokens, ",")
}

func geminiPayloadHasFinishReason(payload string) bool {
	var root map[string]any
	if json.Unmarshal([]byte(payload), &root) != nil {
		return false
	}
	for _, c := range candidatesOf(root) {
		cand, _ := c.(map[string]any)
		if fr, ok := cand["finishReason"].(string); ok && strings.TrimSpace(fr) != "" {
			return true
		}
		if fr, ok := cand["finish_reason"].(string); ok && strings.TrimSpace(fr) != "" {
			return true
		}
	}
	return false
}

// ---- 429 退避 ----

func resolve429Delay(resp *http.Response) time.Duration {
	ra := resp.Header.Get("Retry-After")
	if ra == "" {
		return RateLimitRetryDefaultDelay
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs > 0 {
		d := time.Duration(secs) * time.Second
		if d > RateLimitRetryMaxDelay {
			return RateLimitRetryMaxDelay
		}
		return d
	}
	if t, err := http.ParseTime(strings.TrimSpace(ra)); err == nil {
		d := time.Until(t)
		if d > 0 {
			if d > RateLimitRetryMaxDelay {
				return RateLimitRetryMaxDelay
			}
			return d
		}
	}
	return RateLimitRetryDefaultDelay
}

func retryAfterSeconds(resp *http.Response) int {
	ra := resp.Header.Get("Retry-After")
	if ra == "" {
		return 0
	}
	if secs, err := strconv.Atoi(strings.TrimSpace(ra)); err == nil && secs > 0 {
		return secs
	}
	if t, err := http.ParseTime(strings.TrimSpace(ra)); err == nil {
		s := int(time.Until(t).Seconds())
		if s > 0 {
			return s
		}
	}
	return 0
}

// ---- 小工具 ----

func readBodyLimited(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return data[:max], nil
	}
	return data, nil
}

func msSince(t time.Time) int64 {
	elapsed := time.Since(t)
	if elapsed <= 0 {
		return 1
	}
	d := elapsed.Milliseconds()
	if d <= 0 {
		return 1
	}
	return d
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func orStr(v, def string) string {
	if strings.TrimSpace(v) == "" {
		return def
	}
	return v
}

func upstreamError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if i := strings.Index(msg, ": "); i >= 0 {
		msg = msg[i+2:]
	}
	return msg
}
