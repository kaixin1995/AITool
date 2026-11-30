package pluginsdk

import (
	"context"
	"log/slog"
	"net/http"
	"time"
)

// 代理全链路 7 阶段钩子（扩展点 6）。按 Priority 升序预编译进不可变快照链；
// 非关键插件由内核包裹 recover + 超时，单插件异常不中断转发。
type ProxyLifecycleHook interface {
	Name() string
	// 1. 请求进入：在飞计数、预算准入、限流。
	OnRequestReceived(ctx context.Context, hc *HookContext) (HookDecision, *GatewayError)
	// 2. 路由选择前：Responses 引用前置提取（字段剥离前）等。
	BeforeRouteSelect(ctx context.Context, hc *HookContext) (HookDecision, *GatewayError)
	// 3. 上游发送前：凭据临发重验、会话隔离改写、Trace 捕获。
	BeforeUpstreamSend(ctx context.Context, hc *HookContext, req *UpstreamSendRequest) (HookDecision, *GatewayError)
	// 4. 上游响应头到达：401 单飞刷新决策、首包状态监控。
	OnUpstreamResponseHead(ctx context.Context, hc *HookContext, status int, header http.Header) (HookDecision, *GatewayError)
	// 5. 流式分块：首包缓冲、循环检测、保活注入、脱敏审计。
	OnStreamChunk(ctx context.Context, hc *HookContext, chunk *StreamChunk) (HookDecision, *GatewayError)
	// 6. 客户端暴露前：引用归属原子提交边界（先落库再暴露 ID）。
	BeforeClientExpose(ctx context.Context, hc *HookContext, expose *ExposePayload) (HookDecision, *GatewayError)
	// 7. 请求收口：异步用量落库、预算结算、Trace 收口（失败不影响响应）。
	OnRequestFinished(ctx context.Context, hc *HookContext, outcome *RequestOutcome)
}

// HookContext 贯穿单次代理请求的钩子上下文。
type HookContext struct {
	RequestID string
	Envelope  *ProxyRequestEnvelope
	Values    map[string]any // 阶段间共享（引用提取结果、预算句柄、追踪句柄…）
	Logger    *slog.Logger
	StartedAt time.Time
	AccessKey *AccessKeyInfo
	ValuesMu  ValuesLocker // 并发保护 Values 的锁接口（内核提供 noop 或真锁）
}

// ValuesLocker Values 的并发保护接口（流式阶段多 goroutine 读写）。
type ValuesLocker interface {
	Lock()
	Unlock()
}

// AccessKeyInfo 钩子可见的访问密钥摘要（不含明文）。
type AccessKeyInfo struct {
	ID                string   `json:"id"`
	Name              string   `json:"name"`
	AllowedRouteNames []string `json:"allowedRouteNames"` // 空=全部允许
}

// UpstreamSendRequest 临发上游请求的可变视图（头改写/体改写/出口绑定）。
type UpstreamSendRequest struct {
	Method  string
	URL     string
	Header  http.Header
	Body    []byte
	Timeout time.Duration
	// Values 出口网络等阶段把 lease/凭据快照挂到这里。
	Values map[string]any
}

// StreamChunk 流式分块视图；Data 支持被钩子原位改写（保活注入等）。
type StreamChunk struct {
	Data        []byte
	IsHead      bool   // 是否首块（尚未向客户端写出）
	ClientFlush func() // 写出并 Flush（内核注入）
}

// ExposePayload 即将暴露给客户端的载荷（JSON/SSE 块/WS 帧）。
type ExposePayload struct {
	Payload []byte
	Kind    string // json / sse / ws
}

// RequestOutcome 请求收口数据（成功/失败/取消终态 + 四元组口径）。
type RequestOutcome struct {
	Success              bool
	Canceled             bool
	StreamForwardOutcome string // "" / "completed"（上游完成后客户端断开→success）/ "interrupted" / "canceled"
	StatusCode           int
	InputTokens          int64
	CachedTokens         int64
	OutputTokens         int64
	TotalTokens          int64
	AttemptCount         int
	DurationMs           int64
	FirstTokenMs         int64
	ErrorMessage         string
}

// HookBase 全部方法的空实现：非全量参与 7 阶段的钩子嵌入本结构体按需覆盖。
type HookBase struct{}

func (HookBase) Name() string { return "" }
func (HookBase) OnRequestReceived(context.Context, *HookContext) (HookDecision, *GatewayError) {
	return DecisionContinue, nil
}
func (HookBase) BeforeRouteSelect(context.Context, *HookContext) (HookDecision, *GatewayError) {
	return DecisionContinue, nil
}
func (HookBase) BeforeUpstreamSend(context.Context, *HookContext, *UpstreamSendRequest) (HookDecision, *GatewayError) {
	return DecisionContinue, nil
}
func (HookBase) OnUpstreamResponseHead(context.Context, *HookContext, int, http.Header) (HookDecision, *GatewayError) {
	return DecisionContinue, nil
}
func (HookBase) OnStreamChunk(context.Context, *HookContext, *StreamChunk) (HookDecision, *GatewayError) {
	return DecisionContinue, nil
}
func (HookBase) BeforeClientExpose(context.Context, *HookContext, *ExposePayload) (HookDecision, *GatewayError) {
	return DecisionContinue, nil
}
func (HookBase) OnRequestFinished(context.Context, *HookContext, *RequestOutcome) {}
