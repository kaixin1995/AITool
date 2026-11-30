package pluginsdk

import "context"

// ProtocolBridgePlugin 扩展点 3：协议互转与渠道适配插件。
// 实现 Plugin 基础契约，并在 Register 中向 Registrar 贡献 Transformer / Rewriter。
type ProtocolBridgePlugin interface {
	Plugin
}

// ProtocolTransformer (source, target) 双向转换器。
type ProtocolTransformer interface {
	Name() string
	Supports(src, dst ProtocolKind) bool
	// TransformRequest 请求体转换（含 ReasoningEffort 覆盖、目标特化、兼容规则集，
	// 与 .NET PrepareRequestBody 后处理链顺序一致：effort → Responses 归一 → 规则集）。
	TransformRequest(ctx context.Context, in *TransformRequest) ([]byte, error)
	// TransformResponse 非流式响应/整段聚合流式响应转换（.NET AdaptResponseBodyForClient 语义）。
	TransformResponse(ctx context.Context, in *TransformResponse) ([]byte, error)
	// NewStreamAdapter 增量流式状态机（边收边转）；失败时不混入原协议 SSE。
	NewStreamAdapter(ctx context.Context, client, upstream ProtocolKind) (StreamEventAdapter, error)
}

// ChannelRequestRewriter 渠道级请求体规范化改写（如 WorkBuddy 11128 提示词适配、
// Codex 工具规范化），在协议转换之后、临发之前执行。
type ChannelRequestRewriter interface {
	// Channel 渠道标识（workbuddy/codex…），由预设头模板的内部标记触发。
	Channel() string
	Rewrite(ctx context.Context, body []byte, meta map[string]any) (out []byte, rewritten bool, err error)
}
