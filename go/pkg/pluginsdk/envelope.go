package pluginsdk

import (
	"context"
	"encoding/json"
	"net/http"
)

// ProtocolKind 协议标识（大小写不敏感对齐 .NET 字符串形态）。
type ProtocolKind string

const (
	ProtocolOpenAI    ProtocolKind = "OpenAI"
	ProtocolAnthropic ProtocolKind = "Anthropic"
	ProtocolResponses ProtocolKind = "Responses"
	ProtocolGemini    ProtocolKind = "Gemini"
)

// GatewayError 网关统一错误（对齐 .NET 错误码语义：invalid_access_key/route_forbidden/no_available_route/invalid_body/model_not_found 等）。
type GatewayError struct {
	StatusCode int    `json:"-"`
	Code       string `json:"code,omitempty"`
	Message    string `json:"message"`
	Type       string `json:"type,omitempty"` // OpenAI error.type 形态
}

func (e *GatewayError) Error() string { return e.Message }

// ProxyRequestEnvelope 入站协议解析后的统一请求信封：热路径全部阶段共享此视图。
type ProxyRequestEnvelope struct {
	RequestID       string       `json:"requestId"`
	AccessKeyID     string       `json:"accessKeyId"`
	AccessKeyName   string       `json:"accessKeyName,omitempty"`
	ClientProtocol  ProtocolKind `json:"clientProtocol"`
	Model           string       `json:"model"`
	Stream          bool         `json:"stream"`
	ReasoningEffort string       `json:"reasoningEffort,omitempty"`
	Source          string       `json:"source"` // claude-code/codex/open-code/zcode/deepseek-harness/chat/proxy...
	RequestPath     string       `json:"requestPath,omitempty"`
	RawBody         []byte       `json:"-"`
	Headers         http.Header  `json:"-"`
	RemoteAddr      string       `json:"remoteAddr,omitempty"`
	IsWebSocket     bool         `json:"isWebSocket,omitempty"`
	// SessionSeed 衍生会话隔离的原始种子（提取自客户端会话字段；缺失时请求级随机）。
	SessionSeed string `json:"sessionSeed,omitempty"`
	// Values 供入站插件与钩子间传递阶段产物（引用提取、追踪句柄等）。
	Values map[string]any `json:"-"`
}

// HookDecision 钩子对管线的裁决：继续 / 短路（跳过当前候选）/ 中止（终止请求）。
type HookDecision int

const (
	DecisionContinue     HookDecision = iota
	DecisionShortCircuit              // 跳过当前候选路由，继续下一候选
	DecisionAbort                     // 终止请求（钩子已自行写出响应）
)

// StreamEventAdapter 流式事件适配器：把上游 SSE 事件块实时转换为客户端协议事件块。
// 由调用方逐块喂数据；返回空切片表示该块暂无可输出内容。
type StreamEventAdapter interface {
	Transform(chunk []byte) (out [][]byte, err error)
	// Finalize 上游流结束后的收尾补齐（补终止事件/usage 还原）；仅调用一次。
	Finalize() (out [][]byte, err error)
	// ConversionFailed 转换失败标记：尚未写出首字节时保留 fallback 资格。
	ConversionFailed() bool
}

// TransformRequest 协议请求转换的输入输出。
type TransformRequest struct {
	ClientProtocol  ProtocolKind
	TargetProtocol  ProtocolKind
	Body            []byte // 客户端原始请求体
	TargetModel     string // 上游实际模型名
	EnableStreaming bool
	// OverrideReasoningEffort 模型库强制覆盖的思考等级（空=透传）。
	OverrideReasoningEffort string
	TargetBaseURL           string // 用于 Codex/Antigravity 等目标特化判定
	CompatibilityRules      json.RawMessage
	IsPassthrough           bool
}

// TransformResponse 协议响应转换的输入输出。
type TransformResponse struct {
	ClientProtocol   ProtocolKind
	UpstreamProtocol ProtocolKind
	Body             []byte
	IsStreaming      bool // true 时 Body 为聚合后的整段流文本
	ModelName        string
	InputTokens      int64
	CachedTokens     int64
	OutputTokens     int64
}

// ContextKey 热路径上下文键统一类型。
type ContextKey string

// CtxKeyAuthSubject JWT 守卫注入的已认证主体。
const CtxKeyAuthSubject ContextKey = "auth.subject"

// ctxKeyInternalVisionBridge 进程内自动识图桥接调用标记（私有键，外部 HTTP 不可伪造）。
type ctxKeyInternalVisionBridge struct{}

// WithInternalVisionBridge 标记当前上下文来自网关内部自动识图桥接调用，用于防递归死循环与防预算锁自死锁。
func WithInternalVisionBridge(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxKeyInternalVisionBridge{}, true)
}

// IsInternalVisionBridge 判断当前请求是否为网关内部自动识图桥接发起的调用。
func IsInternalVisionBridge(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v, ok := ctx.Value(ctxKeyInternalVisionBridge{}).(bool)
	return ok && v
}

// WithValue / ValueValue 是热路径上下文的小封装，避免各插件自造键冲突。
func WithValue(ctx context.Context, key ContextKey, val any) context.Context {
	return context.WithValue(ctx, key, val)
}

func ValueFrom(ctx context.Context, key ContextKey) (any, bool) {
	v := ctx.Value(key)
	if v == nil {
		return nil, false
	}
	return v, true
}
