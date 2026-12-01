package proxywiring

import (
	"context"
	"net/http"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/chat"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/detection"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/sitequota"
)

// ProbeForwarderAdapter 将 proxy/inbound.ForwardTarget 适配为 detection.TargetForwarder。
type ProbeForwarderAdapter struct {
	Inbound *inbound.Plugin
}

func (a *ProbeForwarderAdapter) ForwardProbe(ctx context.Context, req detection.ProbeRequest) detection.ProbeResponse {
	if a == nil || a.Inbound == nil {
		return detection.ProbeResponse{StatusCode: 503, ErrorMessage: "inbound executor unavailable"}
	}
	res := a.Inbound.ForwardTarget(ctx, inbound.TargetExecInput{
		ClientProtocol:           req.ClientProtocol,
		ActualProtocol:           req.ActualProtocol,
		Candidate:                req.Target,
		RawBody:                  req.RawBody,
		EnableStreaming:          false,
		TimeoutSeconds:           req.TimeoutSeconds,
		StreamIdleTimeoutSeconds: req.StreamIdleTimeoutSeconds,
		RetryCount:               req.RetryCount,
		RateLimitRetryCount:      0,
		SessionClientScope:       req.SessionScope,
		EgressPurpose:            req.EgressPurpose,
	})
	if res.Forward == nil {
		return detection.ProbeResponse{StatusCode: 502, ErrorMessage: "empty forward result"}
	}
	f := res.Forward
	return detection.ProbeResponse{
		Success:             f.Success,
		StatusCode:          f.StatusCode,
		ErrorMessage:        f.ErrorMessage,
		RateLimitRetryCount: f.RateLimitRetryCount,
		InputTokens:         f.InputTokens,
		CachedTokens:        f.CachedTokens,
		OutputTokens:        f.OutputTokens,
		IsStreamInterrupted: f.IsStreamInterrupted,
		IsCanceled:          f.IsCanceled,
		FirstTokenMs:        f.FirstTokenMs,
		StreamDurationMs:    f.StreamDurationMs,
		TotalDurationMs:     f.TotalDurationMs,
	}
}

// ChatExecutorAdapter 将 proxy/inbound 单目标执行端口适配为 chat.TargetExecutor。
type ChatExecutorAdapter struct {
	Inbound *inbound.Plugin
}

func (a *ChatExecutorAdapter) ForwardTarget(ctx context.Context, req chat.TargetRequest) chat.TargetOutcome {
	if a == nil || a.Inbound == nil {
		return chat.TargetOutcome{StatusCode: 503, ErrorMessage: "inbound executor unavailable"}
	}
	res := a.Inbound.ForwardTarget(ctx, toInboundTargetExec(req))
	if res.Forward == nil {
		return chat.TargetOutcome{StatusCode: 502, ErrorMessage: "empty forward result", RequestBody: res.RequestBody, ActualProtocol: res.ActualProtocol}
	}
	f := res.Forward
	return chat.TargetOutcome{
		Success:             f.Success,
		StatusCode:          f.StatusCode,
		Body:                f.Body,
		AdaptedBody:         res.AdaptedBody,
		RequestBody:         res.RequestBody,
		ActualProtocol:      res.ActualProtocol,
		InputTokens:         f.InputTokens,
		CachedTokens:        f.CachedTokens,
		OutputTokens:        f.OutputTokens,
		FirstTokenMs:        f.FirstTokenMs,
		StreamDurationMs:    f.StreamDurationMs,
		TotalDurationMs:     f.TotalDurationMs,
		RateLimitRetryCount: f.RateLimitRetryCount,
		ErrorMessage:        f.ErrorMessage,
		IsStreaming:         f.IsStreaming,
		IsStreamInterrupted: f.IsStreamInterrupted,
	}
}

func (a *ChatExecutorAdapter) OpenTargetStream(ctx context.Context, req chat.TargetRequest) chat.TargetStreamHandle {
	if a == nil || a.Inbound == nil {
		return chat.TargetStreamHandle{Failed: &chat.TargetOutcome{StatusCode: 503, ErrorMessage: "inbound executor unavailable"}}
	}
	h := a.Inbound.OpenTargetStream(ctx, toInboundTargetExec(req))
	var failed *chat.TargetOutcome
	if h.Failed != nil {
		f := h.Failed
		failed = &chat.TargetOutcome{
			Success:             f.Success,
			StatusCode:          f.StatusCode,
			Body:                f.Body,
			ErrorMessage:        f.ErrorMessage,
			TotalDurationMs:     f.TotalDurationMs,
			RateLimitRetryCount: f.RateLimitRetryCount,
			IsStreaming:         true,
		}
	}
	return chat.TargetStreamHandle{
		Resp:           h.Resp,
		Failed:         failed,
		ActualProtocol: h.ActualProtocol,
		RequestBody:    h.RequestBody,
		Release:        h.Release,
	}
}

func toInboundTargetExec(req chat.TargetRequest) inbound.TargetExecInput {
	return inbound.TargetExecInput{
		ClientProtocol:      req.ClientProtocol,
		ActualProtocol:      req.ActualProtocol,
		Candidate:           req.Candidate,
		RawBody:             req.RawBody,
		EnableStreaming:     req.EnableStreaming,
		ReasoningEffort:     req.ReasoningEffort,
		SessionClientScope:  req.SessionClientScope,
		TimeoutSeconds:      req.TimeoutSeconds,
		RetryCount:          req.RetryCount,
		RateLimitRetryCount: req.RateLimitRetryCount,
		ConcurrencyMode:     req.ConcurrencyMode,
		QueueTimeoutSeconds: req.QueueTimeoutSeconds,
		EgressPurpose:       req.EgressPurpose,
	}
}

// ChatCircuitAdapter 将 CircuitStore 适配为 chat.CircuitRecorder。
type ChatCircuitAdapter struct {
	Store *coreproxy.CircuitStore
}

func (c *ChatCircuitAdapter) IsBlocked(key [16]byte) bool {
	if c == nil || c.Store == nil {
		return false
	}
	return c.Store.IsBlocked(key)
}

func (c *ChatCircuitAdapter) Succeed(key [16]byte) {
	if c != nil && c.Store != nil {
		c.Store.Succeed(key)
	}
}

func (c *ChatCircuitAdapter) Block(key [16]byte, siteID, siteName, siteModel, upstreamModel string) {
	if c != nil && c.Store != nil {
		c.Store.Block(key, &coreproxy.CircuitRouteMeta{
			SiteId:        siteID,
			SiteName:      siteName,
			SiteModel:     siteModel,
			UpstreamModel: upstreamModel,
		})
	}
}

// NewUsageRecorder 将异步批写队列适配为可观测性插件共享的日志记录函数。
func NewUsageRecorder(w *coreproxy.UsageLogWriter) func(*domain.ProxyUsageLog) {
	return func(entry *domain.ProxyUsageLog) {
		if w != nil && entry != nil {
			w.Enqueue(entry)
		}
	}
}

// NewChatStreamSessionFactory 将 protocols/composite 流式桥适配器注入 chat 插件。
func NewChatStreamSessionFactory() chat.StreamSessionFactory {
	reg := composite.Registry()
	return func(clientProto, upstreamProto, model string, rawRequest []byte) chat.StreamSession {
		if reg == nil || reg.NewStreamSession == nil {
			return nil
		}
		return reg.NewStreamSession(clientProto, upstreamProto, model, rawRequest)
	}
}

// NewSiteQuotaClientResolver 将出口网络适配器适配为 sitequota.ClientResolver（Fail-Closed）。
func NewSiteQuotaClientResolver(eg *EgressAdapter) sitequota.ClientResolver {
	return func(ctx context.Context, _, _, _, egressProxyURL string) (*http.Client, func(), error) {
		return eg.ResolveCatalogClient(ctx, egressProxyURL)
	}
}
