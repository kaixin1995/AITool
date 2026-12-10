package headers

import (
	"context"
	"strings"
)

// AiCallAttemptTrace 描述 AI 助手单次上游候选调用的可观测明细。
type AiCallAttemptTrace struct {
	AttemptIndex    int    `json:"attemptIndex"`
	CandidateIndex  int    `json:"candidateIndex"`
	CandidateTotal  int    `json:"candidateTotal"`
	TargetSpec      string `json:"targetSpec,omitempty"`
	SiteID          string `json:"siteId,omitempty"`
	SiteName        string `json:"siteName,omitempty"`
	ModelName       string `json:"modelName,omitempty"`
	ProtocolType    string `json:"protocolType,omitempty"`
	ReasoningEffort string `json:"reasoningEffort,omitempty"`
	Status          string `json:"status"` // running / success / fail
	HttpStatus      int    `json:"httpStatus,omitempty"`
	FirstTokenMs    int64  `json:"firstTokenMs,omitempty"`
	DurationMs      int64  `json:"durationMs"`
	InputTokens     int64  `json:"inputTokens,omitempty"`
	CachedTokens    int64  `json:"cachedTokens,omitempty"`
	OutputTokens    int64  `json:"outputTokens,omitempty"`
	Error           string `json:"error,omitempty"`
	ResponsePreview string `json:"responsePreview,omitempty"`
}

// AiCallObserver 接收 AI 助手单次尝试的开始/结束事件（用于实时进度与操作日志）。
type AiCallObserver func(event AiCallAttemptTrace)

type aiTraceCtxKey struct{}
type aiPurposeCtxKey struct{}

// WithAiCallObserver 将 AI 调用观测回调注入 ctx。
func WithAiCallObserver(ctx context.Context, fn AiCallObserver) context.Context {
	if ctx == nil || fn == nil {
		return ctx
	}
	return context.WithValue(ctx, aiTraceCtxKey{}, fn)
}

// NotifyAiCallObserver 向 ctx 中注册的观测回调发送单次调用事件（若未注册则静默跳过）。
func NotifyAiCallObserver(ctx context.Context, ev AiCallAttemptTrace) {
	if ctx == nil {
		return
	}
	if fn, ok := ctx.Value(aiTraceCtxKey{}).(AiCallObserver); ok && fn != nil {
		fn(ev)
	}
}

// WithAiCallPurpose 为本次 AI 助手调用附加业务用途标签（写入日志与使用日志便于排查）。
func WithAiCallPurpose(ctx context.Context, purpose string) context.Context {
	if ctx == nil {
		return ctx
	}
	p := strings.TrimSpace(purpose)
	if p == "" {
		return ctx
	}
	return context.WithValue(ctx, aiPurposeCtxKey{}, p)
}

// AiCallPurposeFromContext 提取本次 AI 助手调用的业务用途标签。
func AiCallPurposeFromContext(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if p, ok := ctx.Value(aiPurposeCtxKey{}).(string); ok {
		return p
	}
	return ""
}
