package pluginsdk

import "context"

// RoutingPolicyPlugin 扩展点 5：路由过滤、评分与故障分类插件容器契约。
type RoutingPolicyPlugin interface {
	Plugin
}

// RouteCandidate 热路径路由候选（由元数据缓存展开，多 Key 展开后一 Key 一候选）。
type RouteCandidate struct {
	EntryName         string // 路由入口名（对外模型名）
	RuleID            string
	UpstreamModelName string // 上游模型组名
	SiteID            string
	SiteKeyID         string // 可为空（站点级 ApiKey）
	SiteModelName     string
	SiteBaseURL       string
	EndpointPathMode  string // standard-root / versioned-base
	ProtocolType      string // 站点声明协议（OpenAI/Anthropic/Responses/Gemini）
	TargetKind        string // Site / RouteEntry（引用）
	Priority          int    // 三级优先级，越小越优先
	ModelPriority     int
	InstancePriority  int
	AvailabilityMode  string
	TimeRanges        string
	CircuitKey        string // SHA256(siteId+siteKeyId+siteModel) 前 16 字节 GUID 形态
	MaxConcurrency    int
	// Owner / OriginProtocol 引用归属守卫绑定的身份信息。
	Owner           string
	OriginNamespace string
}

// RouteCandidateFilter 硬过滤：返回 false 剔除候选（任一 false 即出局）。
type RouteCandidateFilter interface {
	Name() string
	Filter(ctx context.Context, cand *RouteCandidate, env *ProxyRequestEnvelope) bool
}

// RouteCandidateScorer 评分链：按注册顺序叠加，分数影响排序（低分优先）。
type RouteCandidateScorer interface {
	Name() string
	Score(ctx context.Context, cand *RouteCandidate, env *ProxyRequestEnvelope) float64
}

// AttemptOutcome 单次上游尝试的结果摘要，供错误归因。
type AttemptOutcome struct {
	StatusCode    int
	ErrorMessage  string
	ResponseBody  []byte
	Canceled      bool
	StreamStarted bool // 已向客户端写出首字节（严格限制回退资格）
	HTTP429       bool
	RetryAfterMs  int64
}

// ErrorClass 错误归类（对齐 .NET UsageLogErrorClassifier / 分级冷却语义）。
type ErrorClass string

const (
	ClassNone          ErrorClass = ""
	ClassCanceled      ErrorClass = "canceled"
	ClassAuth          ErrorClass = "auth"
	ClassRateLimit     ErrorClass = "rate_limit"
	ClassQuotaExceeded ErrorClass = "quota_exceeded"
	ClassClientError   ErrorClass = "client_error"
	ClassServerError   ErrorClass = "server_error"
	ClassTimeout       ErrorClass = "timeout"
	ClassStreamBroken  ErrorClass = "stream_interrupted"
	ClassNetwork       ErrorClass = "network"
	ClassUnknown       ErrorClass = "unknown"
)

// CooldownAdvice 错误归因后的冷却建议（分级冷却：配额封顶 8 天 / 429 封顶 1 小时 / 其余走熔断）。
type CooldownAdvice struct {
	Class           ErrorClass
	ShouldFallback  bool // 是否允许回退下一候选（canceled 恒 false）
	DisableRoute    bool // 是否加入熔断/冷却
	CooldownUntil   int64 // Unix 毫秒；0=按熔断器默认窗口
	Reason          string
}

// FallbackErrorClassifier 错误归因与冷却决策。
type FallbackErrorClassifier interface {
	Name() string
	Classify(ctx context.Context, attempt *AttemptOutcome) CooldownAdvice
}
