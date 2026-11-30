package proxycore

// 核心转发执行循环（G3.4，对齐 .NET ProxyForwardService）：
// 尝试次数 = RetryCount+1（401 刷新回调再 +1）；每次尝试独立超时；
// 401 单飞刷新重发 / 403 禁用即失败 / 429 Retry-After 退避（默认 1.5s 封顶 10s）；
// 非流式请求上游回 SSE → 透明聚合（Responses completed / Chat 增量重建）；
// usage 三元组口径与 HasUsableResponse 逐项移植；取消即止不重试。

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// 常量（对齐 .NET）。
const (
	RateLimitRetryDefaultDelay = 1500 * time.Millisecond
	RateLimitRetryMaxDelay     = 10 * time.Second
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
	ManagedSource         string
	// Client 出口客户端（nil = 默认；出口网络/测试注入）。
	Client *http.Client
	// RefreshAPIKey 401 时刷新凭据回调（nil = 不刷新）。
	RefreshAPIKey func(oldKey string) (string, error)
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
}

// NewForwarder 构建默认转发器。
func NewForwarder() *Forwarder {
	return &Forwarder{Client: defaultClient()}
}

func defaultClient() *http.Client {
	return &http.Client{
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse // 禁自动重定向（红线 4）
		},
		Timeout: 0, // 每次尝试用 ctx 超时（对齐 InfiniteTimeSpan）
	}
}

// ResolveEndpointPath 端点路径（对齐 .NET SiteEndpointPathResolver）。
func ResolveEndpointPath(mode, endpoint string) string {
	normalized := strings.Trim(endpoint, "/")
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
	if req.RefreshAPIKey != nil {
		maxAttempts++
	}
	tokenRefreshAttempted := false
	currentAPIKey := req.TargetAPIKey
	rateLimit429Count, rateLimit429Retries := 0, 0
	body, bodyIsPrepared := prepareRequestBody(req)
	isStreaming := req.EnableStreaming || (!bodyIsPrepared && isStreamingRequest(req.RequestBody))
	forceUpstreamStream := !isStreaming && strings.EqualFold(strings.TrimSpace(req.ForwardHeaders.Get(ForceStreamHeader)), "true")
	if forceUpstreamStream {
		body = forceStreamTrue(body)
	}
	totalStart := time.Now()

	attempt := 0
	for attempt < maxAttempts {
		attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(maxInt(1, req.RequestTimeoutSeconds))*time.Second)
		start := time.Now()
		result, consumeAttempt := func() (res *ForwardResult, consume bool) {
			var resp *http.Response
			var err error
			resp, err = f.send(attemptCtx, req, body, currentAPIKey, isStreaming || forceUpstreamStream)
			if err != nil {
				if ctx.Err() != nil {
					return &ForwardResult{IsCanceled: true, IsStreaming: isStreaming,
						TotalDurationMs: msSince(totalStart), ErrorMessage: err.Error()}, true
				}
				// 连接层失败（含单次超时）
				if attemptCtx.Err() != nil && ctx.Err() == nil {
					if attempt >= maxAttempts-1 {
						return &ForwardResult{Success: false, StatusCode: 504, IsStreaming: isStreaming,
							TotalDurationMs: msSince(totalStart), ErrorMessage: "上游请求超时（" + fmt.Sprintf("%ds", req.RequestTimeoutSeconds) + "）"}, true
					}
					return nil, true // 重试下一尝试
				}
				if attempt >= maxAttempts-1 {
					return &ForwardResult{Success: false, StatusCode: 502, IsStreaming: isStreaming,
						TotalDurationMs: msSince(totalStart), ErrorMessage: upstreamError(err)}, true
				}
				return nil, true
			}
			defer resp.Body.Close()

			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				var res *ForwardResult
				var advance bool
				res, advance, currentAPIKey = f.handleUpstreamError(ctx, resp, req, currentAPIKey, &tokenRefreshAttempted,
					&rateLimit429Count, &rateLimit429Retries, isStreaming, totalStart)
				if res != nil {
					return res, true
				}
				return nil, advance // false → 401 刷新/429 退避重发不消耗预算
			}

			if isStreaming || forceUpstreamStream {
				res := f.consumeStreaming(attemptCtx, resp, req, start, totalStart, forceUpstreamStream)
				res.RateLimitRetryCount = rateLimit429Retries
				if res.Success || res.IsCanceled || res.HasStartedStreaming || attempt >= maxAttempts-1 {
					return res, true
				}
				return res, true // 已开始流式不回退（红线 6）
			}

			raw, err := readBodyLimited(resp.Body, maxResponseBody)
			if err != nil {
				if ctx.Err() != nil {
					return &ForwardResult{IsCanceled: true, TotalDurationMs: msSince(totalStart)}, true
				}
				return &ForwardResult{Success: false, StatusCode: 502, TotalDurationMs: msSince(totalStart),
					ErrorMessage: upstreamError(err)}, true
			}
			aggregated := aggregateIfSSE(req.ProtocolType, resp, raw)
			if aggregated != nil {
				raw = aggregated
			}
			in, cached, out := ExtractUsage(raw, req.ProtocolType)
			if hasUsableResponse(raw, req.ProtocolType) {
				return &ForwardResult{Success: true, StatusCode: resp.StatusCode, Body: raw,
					InputTokens: in, CachedTokens: cached, OutputTokens: out,
					TotalDurationMs: msSince(totalStart), RateLimitRetryCount: rateLimit429Retries}, true
			}
			if attempt >= maxAttempts-1 {
				return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: raw,
					InputTokens: in, CachedTokens: cached, OutputTokens: out,
					TotalDurationMs: msSince(totalStart), ErrorMessage: buildFailureMessage(raw, req.ProtocolType),
					RateLimitRetryCount: rateLimit429Retries}, true
			}
			return nil, true // 不可用响应 → 重试
		}()
		cancel()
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
	if resp.StatusCode == http.StatusUnauthorized && req.RefreshAPIKey != nil && !*tokenRefreshed {
		*tokenRefreshed = true
		refreshed, err := req.RefreshAPIKey(currentAPIKey)
		if err == nil && refreshed != "" {
			return nil, false, refreshed // 重发（同一尝试预算）
		}
	}
	if resp.StatusCode == http.StatusUnauthorized && req.InvalidateCredential != nil {
		req.InvalidateCredential(currentAPIKey)
	}
	errorBody, _ := readBodyLimited(resp.Body, maxResponseBody)
	if resp.StatusCode == http.StatusForbidden && req.DisableCredential != nil {
		req.DisableCredential()
		return &ForwardResult{Success: false, StatusCode: resp.StatusCode, Body: errorBody,
			IsStreaming: isStreaming, TotalDurationMs: msSince(totalStart),
			ErrorMessage: orStr(string(errorBody), "上游返回 HTTP 403")}, true, currentAPIKey
	}
	if resp.StatusCode == http.StatusTooManyRequests {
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

// consumeStreaming 流式消费（SSE 行缓冲扩容红线；首块时间/中断/取消语义）。
func (f *Forwarder) consumeStreaming(ctx context.Context, resp *http.Response, req *ForwardRequest,
	start, totalStart time.Time, forceStream bool) *ForwardResult {
	res := &ForwardResult{IsStreaming: true, StatusCode: resp.StatusCode}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64*1024), 8*1024*1024) // SSE 行缓冲红线：64KB 起步 8MB 封顶
	firstAt := int64(-1)
	var sawDone bool
	for scanner.Scan() {
		if ctx.Err() != nil {
			res.IsCanceled = true
			break
		}
		line := scanner.Bytes()
		if len(line) == 0 {
			continue
		}
		if firstAt < 0 {
			firstAt = msSince(start)
			res.FirstTokenMs = firstAt
			res.HasStartedStreaming = true
		}
		res.StreamDurationMs = msSince(start)
		if strings.HasPrefix(string(line), "data:") {
			payload := strings.TrimSpace(string(line[5:]))
			if payload == "[DONE]" {
				sawDone = true
				break
			}
			if in, cached, out, ok := extractUsageFromSSEPayload(payload, req.ProtocolType); ok {
				res.InputTokens, res.CachedTokens, res.OutputTokens = in, cached, out
			}
		}
	}
	if scanner.Err() != nil {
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
		// 强制流式聚合失败即失败（非流式语义）
		if res.IsStreamInterrupted {
			res.Success = false
			if res.ErrorMessage == "" {
				res.ErrorMessage = "上游流未完整收尾"
			}
			return res
		}
	}
	if res.IsCanceled {
		res.Success = false
		return res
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
	return f.send(ctx, req, body, req.TargetAPIKey, req.EnableStreaming)
}

// send 构建并发送上游请求（认证头对齐 .NET BuildRequestMessage：Anthropic x-api-key
// 默认 / bearer 模式切换；Gemini x-goog-api-key；其余 Bearer）。

func (f *Forwarder) send(ctx context.Context, req *ForwardRequest, body []byte, apiKey string, streaming bool) (*http.Response, error) {
	url := BuildUpstreamURL(req.TargetBaseURL, req.EndpointPathMode, req.TargetPath)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	proto := req.ProtocolType
	switch {
	case strings.EqualFold(proto, "Anthropic"):
		if strings.EqualFold(strings.TrimSpace(req.ForwardHeaders.Get(AuthModeHeader)), "bearer") {
			httpReq.Header.Set("Authorization", "Bearer "+apiKey)
		} else {
			httpReq.Header.Set("x-api-key", apiKey)
		}
		if req.ForwardHeaders.Get("anthropic-version") != "" {
			httpReq.Header.Set("anthropic-version", req.ForwardHeaders.Get("anthropic-version"))
		}
	case strings.EqualFold(proto, "Gemini"):
		httpReq.Header.Set("x-goog-api-key", apiKey)
	default:
		httpReq.Header.Set("Authorization", "Bearer "+apiKey)
	}
	for k, vs := range req.ForwardHeaders {
		lk := strings.ToLower(k)
		switch lk {
		case "authorization", "x-api-key", "anthropic-version", "host", "content-length":
			continue // 保留上文设置的鉴权头；禁透传 hop 头
		}
		for _, v := range vs {
			httpReq.Header.Add(k, v)
		}
	}
	if httpReq.Header.Get("Content-Type") == "" {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	httpReq.Header.Set("Accept", "text/event-stream")
	client := f.Client
	if req.Client != nil {
		client = req.Client
	}
	return client.Do(httpReq)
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

// forceStreamTrue 注入 stream:true（保留既有字段）。
func forceStreamTrue(body []byte) []byte {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body
	}
	root["stream"] = true
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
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
	d := time.Since(t).Milliseconds()
	if d < 0 {
		return 0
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
