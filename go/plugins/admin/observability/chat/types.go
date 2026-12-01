package chat

import (
	"context"
	"net/http"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
)

const (
	AdminChatPrefix = "/api/admin/chat"
	PluginID        = "aitool.admin.observability.chat"
	emptyGUID       = "00000000-0000-0000-0000-000000000000"
)

// ChatModelItem 聊天页模型下拉条目（对齐 .NET ChatModelItem）。
type ChatModelItem = metadata.ChatModelSummary

// ChatModelTargetItem 聊天页站点-密钥直发候选条目（对齐 .NET ChatModelTargetItem）。
type ChatModelTargetItem struct {
	MappingID        string `json:"mappingId"`
	ModelID          string `json:"modelId"`
	ModelDisplayName string `json:"modelDisplayName"`
	SiteName         string `json:"siteName"`
	SiteModelName    string `json:"siteModelName"`
}

// ChatSendRequest 发送对话请求载荷（对齐 .NET ChatSendRequest）。
type ChatSendRequest struct {
	ModelID         string `json:"modelId"`
	MappingID       string `json:"mappingId"`
	Message         string `json:"message"`
	EnableReasoning bool   `json:"enableReasoning"`
	EnableStreaming bool   `json:"enableStreaming"`
	ReasoningEffort string `json:"reasoningEffort"`
}

// ChatAttemptResult 单次上游尝试详情（对齐 .NET ChatAttemptResult）。
type ChatAttemptResult struct {
	AttemptIndex        int    `json:"attemptIndex"`
	SiteName            string `json:"siteName"`
	AttemptedModel      string `json:"attemptedModel"`
	SiteModelName       string `json:"siteModelName"`
	Status              string `json:"status"`
	ErrorMessage        string `json:"errorMessage"`
	IsFinalResult       bool   `json:"isFinalResult"`
	IsStreaming         bool   `json:"isStreaming"`
	InputTokens         int    `json:"inputTokens"`
	CachedTokens        int    `json:"cachedTokens"`
	OutputTokens        int    `json:"outputTokens"`
	TotalTokens         int    `json:"totalTokens"`
	FirstTokenLatencyMs int    `json:"firstTokenLatencyMs"`
	TotalDurationMs     int    `json:"totalDurationMs"`
	RequestBody         string `json:"requestBody"`
	ResponseBody        string `json:"responseBody"`
}

// ChatSendResult 对话发送终态响应（对齐 .NET ChatSendResult）。
type ChatSendResult struct {
	Success             bool                `json:"success"`
	RequestID           *string             `json:"requestId,omitempty"`
	Content             string              `json:"content"`
	ReasoningContent    string              `json:"reasoningContent"`
	Error               *string             `json:"error,omitempty"`
	DurationMs          int64               `json:"durationMs"`
	ReasoningEnabled    bool                `json:"reasoningEnabled"`
	IsStreaming         bool                `json:"isStreaming"`
	InputTokens         int                 `json:"inputTokens"`
	CachedTokens        int                 `json:"cachedTokens"`
	OutputTokens        int                 `json:"outputTokens"`
	TotalTokens         int                 `json:"totalTokens"`
	FirstTokenLatencyMs int                 `json:"firstTokenLatencyMs"`
	TotalDurationMs     int                 `json:"totalDurationMs"`
	Attempts            []ChatAttemptResult `json:"attempts"`
}

// TargetRequest 单目标转发输入（解耦端口，经 proxywiring 适配 proxy/inbound）。
type TargetRequest struct {
	ClientProtocol      string
	ActualProtocol      string
	Candidate           *metadata.RouteTarget
	RawBody             []byte
	EnableStreaming     bool
	ReasoningEffort     string
	SessionClientScope  string
	TimeoutSeconds      int
	RetryCount          int
	RateLimitRetryCount int
	ConcurrencyMode     int
	QueueTimeoutSeconds int
	EgressPurpose       string
}

// TargetOutcome 非流式单目标执行结果。
type TargetOutcome struct {
	Success             bool
	StatusCode          int
	Body                []byte
	AdaptedBody         []byte
	RequestBody         []byte
	ActualProtocol      string
	InputTokens         int64
	CachedTokens        int64
	OutputTokens        int64
	FirstTokenMs        int64
	StreamDurationMs    int64
	TotalDurationMs     int64
	RateLimitRetryCount int
	ErrorMessage        string
	IsStreaming         bool
	IsStreamInterrupted bool
}

// TargetStreamHandle 流式单目标建连句柄（调用方负责 Close Resp.Body 与 Release）。
type TargetStreamHandle struct {
	Resp           *http.Response
	Failed         *TargetOutcome
	ActualProtocol string
	RequestBody    []byte
	Release        func()
}

// TargetExecutor 单目标执行端口（解耦 proxy/inbound）。
type TargetExecutor interface {
	ForwardTarget(ctx context.Context, req TargetRequest) TargetOutcome
	OpenTargetStream(ctx context.Context, req TargetRequest) TargetStreamHandle
}

// CircuitRecorder 熔断回调端口（解耦 proxy/core）。
type CircuitRecorder interface {
	IsBlocked(key [16]byte) bool
	Succeed(key [16]byte)
	Block(key [16]byte, siteID, siteName, siteModel, upstreamModel string)
}

// StreamSession 流式协议转 OpenAI 会话端口（解耦 protocols/composite）。
type StreamSession interface {
	Start(model string) string
	Feed(eventName, payload string) string
	Complete() string
	Usage() (input, cached, output int64)
	Completed() bool
}

// StreamSessionFactory 按目标协议创建流式转 OpenAI 会话。
type StreamSessionFactory func(clientProto, upstreamProto, model string, rawRequest []byte) StreamSession

// UsageRecorder 用量日志写入端口。
type UsageRecorder func(entry *domain.ProxyUsageLog)
