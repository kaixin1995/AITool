package chat

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
)

// Service 在线调试对话服务（路由回退 + 单目标直发 + 流式 SSE 调试）。
type Service struct {
	Metadata       *metadata.Cache
	Executor       TargetExecutor
	Circuit        CircuitRecorder
	SessionFactory StreamSessionFactory
	RecordLog      UsageRecorder
	Now            func() time.Time
	Logger         *slog.Logger
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Service) logUsage(entry *domain.ProxyUsageLog) {
	if s.RecordLog != nil && entry != nil {
		s.RecordLog(entry)
	}
}

func (s *Service) GetModels(ctx context.Context) ([]ChatModelItem, error) {
	if s.Metadata == nil {
		return []ChatModelItem{}, nil
	}
	return s.Metadata.GetChatModels(ctx)
}

func (s *Service) GetTargets(ctx context.Context, modelID string) ([]ChatModelTargetItem, error) {
	if s.Metadata == nil {
		return []ChatModelTargetItem{}, nil
	}
	opts, err := s.Metadata.GetChatTargets(ctx, modelID)
	if err != nil {
		return nil, err
	}
	out := make([]ChatModelTargetItem, 0, len(opts))
	for _, opt := range opts {
		out = append(out, ChatModelTargetItem{
			MappingID:        opt.MappingID,
			ModelID:          opt.ModelID,
			ModelDisplayName: opt.ModelDisplayName,
			SiteName:         opt.SiteName,
			SiteModelName:    opt.SiteModelName,
		})
	}
	return out, nil
}

// Send 执行非流式调试对话。
func (s *Service) Send(ctx context.Context, req ChatSendRequest, clientScope string) ChatSendResult {
	sw := time.Now()
	if s.Metadata == nil {
		return errChatResult("metadata cache unavailable", req.EnableReasoning, false)
	}
	model, ok, err := s.Metadata.GetEnabledModelByID(ctx, req.ModelID)
	if err != nil || !ok {
		return errChatResult("模型不存在或已禁用", req.EnableReasoning, false)
	}
	rtSettings, _ := s.Metadata.GetRuntimeSettings(ctx)
	if rtSettings == nil {
		rtSettings = &domain.SystemRuntimeSettings{
			ProxyRequestTimeoutSeconds:  60,
			ProxyRetryCount:             0,
			RateLimitRetryCount:         2,
			ConcurrencyMode:             0,
			ConcurrencyQueueTimeoutSeconds: 10,
		}
	}

	if hasNonEmptyGUID(req.MappingID) {
		target, resolveErr := s.resolveSelectedTarget(ctx, req.ModelID, req.MappingID)
		if resolveErr != "" {
			return errChatResult(resolveErr, req.EnableReasoning, false)
		}
		return s.sendSingleTarget(ctx, req, model, rtSettings, target, clientScope)
	}

	allRoutes, _ := s.Metadata.GetRouteTargets(ctx, model.ModelName)
	nowLocal := s.now().Local()
	activeRoutes := filterAvailableRoutes(allRoutes, nowLocal)
	if len(activeRoutes) > 0 {
		requestID := newGUID()
		attemptIndex := 0
		attempts := make([]ChatAttemptResult, 0, len(activeRoutes))
		for idx, route := range activeRoutes {
			if s.Circuit != nil && s.Circuit.IsBlocked(route.CircuitKey) {
				continue
			}
			attemptIndex++
			rawBody, clientProto := BuildChatRequestBody(
				route.ProtocolType, route.SiteModelName, req.Message, req.EnableReasoning, false, req.ReasoningEffort,
			)
			res := s.forwardNonStream(ctx, clientProto, route, rawBody, req, rtSettings, clientScope)
			if isConcurrencyBusy(&res) {
				attemptIndex--
				continue
			}
			canFallback := !res.Success && s.hasRemainingUnblocked(activeRoutes[idx+1:])
			attempts = append(attempts, buildAttemptResult(
				attemptIndex, route.SiteName, route.UpstreamModelName, route.SiteModelName,
				&res, res.Success, string(rawBody), string(res.Body),
			))
			mode := "direct"
			s.logUsage(buildUsageLog(
				requestID, route.ProtocolType, &mode, model.ModelName, route.UpstreamModelName,
				route.SiteId, res.Success, "chat", boolRetry(res.Success, attemptIndex),
				res.RateLimitRetryCount, attemptIndex, res.Success || !canFallback, canFallback,
				res.ErrorMessage, res.StatusCode, res.InputTokens, res.CachedTokens, res.OutputTokens,
				false, res.FirstTokenMs, res.StreamDurationMs, res.TotalDurationMs,
				req.EnableReasoning, req.ReasoningEffort, s.now(),
			))

			if res.Success {
				if s.Circuit != nil {
					s.Circuit.Succeed(route.CircuitKey)
				}
				content, reasoning := ExtractChatPayload(res.AdaptedBody, res.Body, clientProto, route.ProtocolType)
				return buildSuccessResult(
					requestID, content, reasoning, req.EnableReasoning, false, &res, attempts, msSince(sw),
				)
			}
			if s.Circuit != nil {
				s.Circuit.Block(route.CircuitKey, route.SiteId, route.SiteName, route.SiteModelName, route.UpstreamModelName)
			}
		}

		msg := "所有路由站点均请求失败"
		return ChatSendResult{
			Success:          false,
			RequestID:        &requestID,
			Error:            &msg,
			DurationMs:       msSince(sw),
			ReasoningEnabled: req.EnableReasoning,
			IsStreaming:      false,
			Attempts:         attempts,
		}
	}

	fallback, ok, err := s.Metadata.GetFallbackTarget(ctx, req.ModelID)
	if err != nil || !ok || fallback == nil {
		return errChatResult("该模型没有可用的站点映射", req.EnableReasoning, false)
	}
	if fallback.ManagedSource != "" && fallback.AccountIdentity == nil {
		return errChatResult("所选托管站点缺失关联账号身份", req.EnableReasoning, false)
	}
	return s.sendSingleTarget(ctx, req, model, rtSettings, fallback, clientScope)
}

// StreamCallbacks SSE 输出事件回调。
type StreamCallbacks struct {
	OnToken     func(chunk string)
	OnReasoning func(chunk string)
	OnMeta      func(res ChatSendResult)
	OnDone      func(requestID string)
	OnError     func(msg string, attempts []ChatAttemptResult)
}

// SendStream 执行流式调试对话，按序触发 SSE 事件回调。
func (s *Service) SendStream(ctx context.Context, req ChatSendRequest, clientScope string, cb StreamCallbacks) {
	if s.Metadata == nil {
		emitErr(cb, "metadata cache unavailable", nil)
		return
	}
	model, ok, err := s.Metadata.GetEnabledModelByID(ctx, req.ModelID)
	if err != nil || !ok {
		emitErr(cb, "模型不存在或已禁用", nil)
		return
	}
	rtSettings, _ := s.Metadata.GetRuntimeSettings(ctx)
	if rtSettings == nil {
		rtSettings = &domain.SystemRuntimeSettings{
			ProxyRequestTimeoutSeconds:     60,
			RateLimitRetryCount:            2,
			ConcurrencyMode:                0,
			ConcurrencyQueueTimeoutSeconds: 10,
		}
	}

	if hasNonEmptyGUID(req.MappingID) {
		target, resolveErr := s.resolveSelectedTarget(ctx, req.ModelID, req.MappingID)
		if resolveErr != "" {
			emitErr(cb, resolveErr, nil)
			return
		}
		s.sendStreamSingleTarget(ctx, req, model, rtSettings, target, clientScope, cb)
		return
	}

	allRoutes, _ := s.Metadata.GetRouteTargets(ctx, model.ModelName)
	activeRoutes := filterAvailableRoutes(allRoutes, s.now().Local())
	if len(activeRoutes) == 0 {
		fallback, ok, err := s.Metadata.GetFallbackTarget(ctx, req.ModelID)
		if err != nil || !ok || fallback == nil {
			emitErr(cb, "该模型没有可用的站点映射", nil)
			return
		}
		if fallback.ManagedSource != "" && fallback.AccountIdentity == nil {
			emitErr(cb, "所选托管站点缺失关联账号身份", nil)
			return
		}
		s.sendStreamSingleTarget(ctx, req, model, rtSettings, fallback, clientScope, cb)
		return
	}

	requestID := newGUID()
	attemptIndex := 0
	attempts := make([]ChatAttemptResult, 0, len(activeRoutes))
	for idx, route := range activeRoutes {
		if s.Circuit != nil && s.Circuit.IsBlocked(route.CircuitKey) {
			continue
		}
		attemptIndex++
		rawBody, clientProto := BuildChatRequestBody(
			route.ProtocolType, route.SiteModelName, req.Message, req.EnableReasoning, true, req.ReasoningEffort,
		)
		streamRes, reqSent, busy := s.forwardStreamTarget(
			ctx, clientProto, route, rawBody, req, rtSettings, clientScope, cb,
		)
		if busy {
			attemptIndex--
			continue
		}
		outSummary := outcomeFromStream(streamRes)
		attempts = append(attempts, buildAttemptResult(
			attemptIndex, route.SiteName, route.UpstreamModelName, route.SiteModelName,
			outSummary, streamRes.Success, string(reqSent), streamRes.ResponseBodySummary,
		))
		canFallback := !streamRes.Success && !streamRes.HadAnyContent && s.hasRemainingUnblocked(activeRoutes[idx+1:])
		s.logUsage(buildUsageLog(
			requestID, route.ProtocolType, nil, model.ModelName, route.UpstreamModelName,
			route.SiteId, streamRes.Success, "chat", boolRetry(streamRes.Success, attemptIndex),
			0, attemptIndex, streamRes.Success || !canFallback, canFallback,
			streamRes.ErrorMessage, streamRes.StatusCode, streamRes.InputTokens, streamRes.CachedTokens, streamRes.OutputTokens,
			true, int64(streamRes.FirstTokenLatencyMs), 0, int64(streamRes.TotalDurationMs),
			req.EnableReasoning, req.ReasoningEffort, s.now(),
		))

		if streamRes.Success {
			finalRes := ChatSendResult{
				Success:             true,
				RequestID:           &requestID,
				Content:             streamRes.Content,
				ReasoningContent:    streamRes.ReasoningContent,
				DurationMs:          int64(streamRes.TotalDurationMs),
				ReasoningEnabled:    req.EnableReasoning,
				IsStreaming:         true,
				InputTokens:         int(streamRes.InputTokens),
				CachedTokens:        int(streamRes.CachedTokens),
				OutputTokens:        int(streamRes.OutputTokens),
				TotalTokens:         int(streamRes.InputTokens + streamRes.CachedTokens + streamRes.OutputTokens),
				FirstTokenLatencyMs: streamRes.FirstTokenLatencyMs,
				TotalDurationMs:     streamRes.TotalDurationMs,
				Attempts:            attempts,
			}
			if cb.OnMeta != nil {
				cb.OnMeta(finalRes)
			}
			if cb.OnDone != nil {
				cb.OnDone(requestID)
			}
			if s.Circuit != nil {
				s.Circuit.Succeed(route.CircuitKey)
			}
			return
		}

		if s.Circuit != nil {
			s.Circuit.Block(route.CircuitKey, route.SiteId, route.SiteName, route.SiteModelName, route.UpstreamModelName)
		}
		if streamRes.HadAnyContent {
			emitErr(cb, streamRes.ErrorMessage, nil)
			return
		}
	}

	emitErr(cb, "所有路由站点均请求失败", attempts)
}

func (s *Service) sendSingleTarget(
	ctx context.Context,
	req ChatSendRequest,
	model domain.ModelLibraryItem,
	rtSettings *domain.SystemRuntimeSettings,
	target *metadata.RouteTarget,
	clientScope string,
) ChatSendResult {
	sw := time.Now()
	requestID := newGUID()
	rawBody, clientProto := BuildChatRequestBody(
		target.ProtocolType, target.SiteModelName, req.Message, req.EnableReasoning, false, req.ReasoningEffort,
	)
	res := s.forwardNonStream(ctx, clientProto, target, rawBody, req, rtSettings, clientScope)
	if isConcurrencyBusy(&res) {
		return ChatSendResult{
			Success:          false,
			RequestID:        &requestID,
			Error:            strPtr("该模型当前无可用并发槽位"),
			DurationMs:       msSince(sw),
			ReasoningEnabled: req.EnableReasoning,
			IsStreaming:      false,
			Attempts:         []ChatAttemptResult{},
		}
	}

	mode := "direct"
	s.logUsage(buildUsageLog(
		requestID, target.ProtocolType, &mode, model.ModelName, target.SiteModelName,
		target.SiteId, res.Success, "chat", 0,
		res.RateLimitRetryCount, 1, true, false,
		res.ErrorMessage, res.StatusCode, res.InputTokens, res.CachedTokens, res.OutputTokens,
		false, res.FirstTokenMs, res.StreamDurationMs, res.TotalDurationMs,
		req.EnableReasoning, req.ReasoningEffort, s.now(),
	))

	attempts := []ChatAttemptResult{
		buildAttemptResult(1, target.SiteName, target.SiteModelName, target.SiteModelName, &res, true, string(rawBody), string(res.Body)),
	}
	if !res.Success {
		errMsg := res.ErrorMessage
		if strings.TrimSpace(errMsg) == "" {
			errMsg = "上游请求失败"
		}
		return ChatSendResult{
			Success:          false,
			RequestID:        &requestID,
			Error:            &errMsg,
			DurationMs:       msSince(sw),
			ReasoningEnabled: req.EnableReasoning,
			IsStreaming:      false,
			Attempts:         attempts,
		}
	}

	content, reasoning := ExtractChatPayload(res.AdaptedBody, res.Body, clientProto, target.ProtocolType)
	return buildSuccessResult(requestID, content, reasoning, req.EnableReasoning, false, &res, attempts, msSince(sw))
}

func (s *Service) sendStreamSingleTarget(
	ctx context.Context,
	req ChatSendRequest,
	model domain.ModelLibraryItem,
	rtSettings *domain.SystemRuntimeSettings,
	target *metadata.RouteTarget,
	clientScope string,
	cb StreamCallbacks,
) {
	requestID := newGUID()
	rawBody, clientProto := BuildChatRequestBody(
		target.ProtocolType, target.SiteModelName, req.Message, req.EnableReasoning, true, req.ReasoningEffort,
	)
	streamRes, reqSent, busy := s.forwardStreamTarget(
		ctx, clientProto, target, rawBody, req, rtSettings, clientScope, cb,
	)
	if busy {
		emitErr(cb, "该模型当前无可用并发槽位", nil)
		return
	}

	attempts := []ChatAttemptResult{
		buildAttemptResult(
			1, target.SiteName, target.SiteModelName, target.SiteModelName,
			outcomeFromStream(streamRes), true, string(reqSent), streamRes.ResponseBodySummary,
		),
	}
	mode := "direct"
	s.logUsage(buildUsageLog(
		requestID, target.ProtocolType, &mode, model.ModelName, target.SiteModelName,
		target.SiteId, streamRes.Success, "chat", 0,
		0, 1, true, false,
		streamRes.ErrorMessage, streamRes.StatusCode, streamRes.InputTokens, streamRes.CachedTokens, streamRes.OutputTokens,
		true, int64(streamRes.FirstTokenLatencyMs), 0, int64(streamRes.TotalDurationMs),
		req.EnableReasoning, req.ReasoningEffort, s.now(),
	))

	if !streamRes.Success {
		msg := streamRes.ErrorMessage
		if strings.TrimSpace(msg) == "" {
			msg = "上游请求失败"
		}
		emitErr(cb, msg, attempts)
		return
	}

	finalRes := ChatSendResult{
		Success:             true,
		RequestID:           &requestID,
		Content:             streamRes.Content,
		ReasoningContent:    streamRes.ReasoningContent,
		DurationMs:          int64(streamRes.TotalDurationMs),
		ReasoningEnabled:    req.EnableReasoning,
		IsStreaming:         true,
		InputTokens:         int(streamRes.InputTokens),
		CachedTokens:        int(streamRes.CachedTokens),
		OutputTokens:        int(streamRes.OutputTokens),
		TotalTokens:         int(streamRes.InputTokens + streamRes.CachedTokens + streamRes.OutputTokens),
		FirstTokenLatencyMs: streamRes.FirstTokenLatencyMs,
		TotalDurationMs:     streamRes.TotalDurationMs,
		Attempts:            attempts,
	}
	if cb.OnMeta != nil {
		cb.OnMeta(finalRes)
	}
	if cb.OnDone != nil {
		cb.OnDone(requestID)
	}
}

func (s *Service) forwardNonStream(
	ctx context.Context,
	clientProto string,
	target *metadata.RouteTarget,
	rawBody []byte,
	req ChatSendRequest,
	rt *domain.SystemRuntimeSettings,
	clientScope string,
) TargetOutcome {
	if s.Executor == nil {
		return TargetOutcome{StatusCode: http.StatusServiceUnavailable, ErrorMessage: "chat executor unavailable"}
	}
	effort := ""
	if req.EnableReasoning {
		effort = NormalizeReasoningEffort(req.ReasoningEffort)
	}
	return s.Executor.ForwardTarget(ctx, TargetRequest{
		ClientProtocol:      clientProto,
		ActualProtocol:      target.ProtocolType,
		Candidate:           target,
		RawBody:             rawBody,
		EnableStreaming:     false,
		ReasoningEffort:     effort,
		SessionClientScope:  clientScope,
		TimeoutSeconds:      rt.ProxyRequestTimeoutSeconds,
		RetryCount:          rt.ProxyRetryCount,
		RateLimitRetryCount: rt.RateLimitRetryCount,
		ConcurrencyMode:     rt.ConcurrencyMode,
		QueueTimeoutSeconds: rt.ConcurrencyQueueTimeoutSeconds,
		EgressPurpose:       "admin-chat",
	})
}

func (s *Service) forwardStreamTarget(
	ctx context.Context,
	clientProto string,
	target *metadata.RouteTarget,
	rawBody []byte,
	req ChatSendRequest,
	rt *domain.SystemRuntimeSettings,
	clientScope string,
	cb StreamCallbacks,
) (streamParseResult, []byte, bool) {
	if s.Executor == nil {
		return streamParseResult{StatusCode: http.StatusServiceUnavailable, ErrorMessage: "chat executor unavailable"}, rawBody, false
	}
	effort := ""
	if req.EnableReasoning {
		effort = NormalizeReasoningEffort(req.ReasoningEffort)
	}
	h := s.Executor.OpenTargetStream(ctx, TargetRequest{
		ClientProtocol:      clientProto,
		ActualProtocol:      target.ProtocolType,
		Candidate:           target,
		RawBody:             rawBody,
		EnableStreaming:     true,
		ReasoningEffort:     effort,
		SessionClientScope:  clientScope,
		TimeoutSeconds:      rt.ProxyRequestTimeoutSeconds,
		RetryCount:          0,
		RateLimitRetryCount: rt.RateLimitRetryCount,
		ConcurrencyMode:     rt.ConcurrencyMode,
		QueueTimeoutSeconds: rt.ConcurrencyQueueTimeoutSeconds,
		EgressPurpose:       "admin-chat-stream",
	})
	if h.Release != nil {
		defer h.Release()
	}
	reqSent := h.RequestBody
	if len(reqSent) == 0 {
		reqSent = rawBody
	}
	if h.Failed != nil || h.Resp == nil {
		if h.Failed != nil && isConcurrencyBusy(h.Failed) {
			return streamParseResult{}, reqSent, true
		}
		errMsg := "上游请求失败"
		status := http.StatusBadGateway
		var totalMs int
		var respBody string
		if h.Failed != nil {
			status = h.Failed.StatusCode
			totalMs = int(h.Failed.TotalDurationMs)
			respBody = string(h.Failed.Body)
			if strings.TrimSpace(h.Failed.ErrorMessage) != "" {
				errMsg = h.Failed.ErrorMessage
			} else if status > 0 {
				errMsg = fmt.Sprintf("上游返回 %d", status)
			}
		}
		return streamParseResult{
			Success:             false,
			StatusCode:          status,
			TotalDurationMs:     totalMs,
			ErrorMessage:        errMsg,
			ResponseBodySummary: respBody,
		}, reqSent, false
	}
	defer h.Resp.Body.Close()

	idleSec := rt.ProxyStreamIdleTimeoutSeconds
	if idleSec <= 0 {
		idleSec = rt.ProxyRequestTimeoutSeconds
	}
	parsed := consumeUpstreamStream(
		ctx, h.Resp, h.ActualProtocol, target.SiteModelName, reqSent,
		idleSec, s.SessionFactory, cb.OnToken, cb.OnReasoning,
	)
	return parsed, reqSent, false
}

func (s *Service) resolveSelectedTarget(ctx context.Context, modelID, mappingID string) (*metadata.RouteTarget, string) {
	opts, err := s.Metadata.GetChatTargets(ctx, modelID)
	if err != nil {
		return nil, "所选站点模型不存在或已禁用"
	}
	for _, opt := range opts {
		if strings.EqualFold(opt.MappingID, mappingID) && opt.Target != nil {
			if opt.Target.ManagedSource != "" && opt.Target.AccountIdentity == nil {
				return nil, "所选托管站点缺失关联账号身份"
			}
			return opt.Target, ""
		}
	}
	return nil, "所选站点模型不存在或已禁用"
}

func (s *Service) hasRemainingUnblocked(rest []*metadata.RouteTarget) bool {
	for _, c := range rest {
		if s.Circuit == nil || !s.Circuit.IsBlocked(c.CircuitKey) {
			return true
		}
	}
	return false
}

func filterAvailableRoutes(all []*metadata.RouteTarget, nowLocal time.Time) []*metadata.RouteTarget {
	out := make([]*metadata.RouteTarget, 0, len(all))
	for _, r := range all {
		if metadata.IsTargetAvailable(nowLocal, r) {
			out = append(out, r)
		}
	}
	return out
}

func isConcurrencyBusy(res *TargetOutcome) bool {
	return res != nil && res.StatusCode == http.StatusTooManyRequests &&
		strings.Contains(strings.ToLower(res.ErrorMessage), "concurrency")
}

func hasNonEmptyGUID(id string) bool {
	trimmed := strings.TrimSpace(id)
	return trimmed != "" && trimmed != emptyGUID
}

func outcomeFromStream(st streamParseResult) *TargetOutcome {
	return &TargetOutcome{
		Success:         st.Success,
		StatusCode:      st.StatusCode,
		InputTokens:     st.InputTokens,
		CachedTokens:    st.CachedTokens,
		OutputTokens:    st.OutputTokens,
		FirstTokenMs:    int64(st.FirstTokenLatencyMs),
		TotalDurationMs: int64(st.TotalDurationMs),
		ErrorMessage:    st.ErrorMessage,
		IsStreaming:     true,
	}
}
