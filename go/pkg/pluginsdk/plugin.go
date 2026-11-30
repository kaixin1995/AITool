package pluginsdk

import (
	"context"
	"encoding/json"
	"log/slog"
)

// 插件生命周期状态机：Discovered → Validated → Registered → Active ⇄ Disabled → Stopped
type PluginState string

const (
	StateDiscovered PluginState = "discovered"
	StateValidated  PluginState = "validated"
	StateRegistered PluginState = "registered"
	StateActive     PluginState = "active"
	StateDisabled   PluginState = "disabled"
	StateStopped    PluginState = "stopped"
)

// EventHandler 事件总线订阅回调。
type EventHandler func(ctx context.Context, evt Event) error

// Plugin 12 大扩展点的公共基础契约：所有插件（无论实现哪个扩展点）都必须实现。
type Plugin interface {
	// Manifest 元信息：ID 全局唯一；Dependencies 构建启动 DAG。
	Manifest() PluginManifest
	// Register 向内核登记本插件提供的扩展点、路由、后台任务与事件订阅。
	// 仅做"登记"，不得执行 IO 或启动 goroutine（此时依赖插件可能尚未 Start）。
	Register(reg Registrar) error
	// Start 启动插件；依赖插件保证先于本插件就绪。
	Start(ctx context.Context, rt Runtime) error
	// Reload 配置热更新；cfg 为本插件 ConfigSchema 约束的 JSON。
	Reload(ctx context.Context, cfg json.RawMessage) error
	// Stop 停止插件并释放资源（停后台 goroutine、清缓存）；内核停机或禁用时调用。
	Stop(ctx context.Context) error
}

// Runtime 由微内核实现，在 Start 之后提供给插件的基础设施门面。
type Runtime interface {
	Logger() *slog.Logger
	// PluginConfig 返回本插件持久化的 JSON 配置（未配置时返回 null）。
	PluginConfig() json.RawMessage
	// PublishEvent 向事件总线发布领域事件（配置变更/账号禁用/熔断触发等）。
	PublishEvent(topic string, payload any)
	// SubscribeEvent 订阅事件主题；返回退订函数。
	SubscribeEvent(topics []string, handler EventHandler) (unsubscribe func())
	// Service 按名称解析 ServiceBus 中的服务（插件间解耦调用）。
	Service(name string) (any, bool)
	// ScheduleJob 注册后台任务；插件禁用/停机时由内核统一取消。
	ScheduleJob(spec JobSpec) error
	// Storage 全局存储后端（未装配时返回 nil，调用方须判空）。
	Storage() StorageBackend
	// Vault 密钥库（未装配时返回 nil，调用方须判空）。
	Vault() SecretVault
}

// Registrar 由微内核实现，Register 期间收集插件的扩展点贡献。
// 同一贡献器可被多次调用；内核在插件禁用时整体摘除其全部贡献。
type Registrar interface {
	PluginID() string
	// ---- 扩展点 3~6：代理热路径（进入 CompiledPipeline 快照） ----
	AddHook(priority int, hook ProxyLifecycleHook)
	AddRouteFilter(filter RouteCandidateFilter)
	AddRouteScorer(scorer RouteCandidateScorer)
	AddErrorClassifier(classifier FallbackErrorClassifier)
	AddTransformer(transformer ProtocolTransformer)
	AddChannelRewriter(rewriter ChannelRequestRewriter)
	// ---- 扩展点 2：入站协议路由 ----
	MountInbound(mount RouteMount)
	// ---- 扩展点 11：管理端路由（挂 /api/admin 命名空间下） ----
	MountAdmin(mount RouteMount)
	// ---- 扩展点 12：统一工具与可观测性 ----
	AddGatewayTool(tool GatewayToolPlugin)
	AddTelemetrySink(sink TelemetrySinkPlugin)
	// ---- 扩展点 7/8：账号与站点额度 ----
	AddOAuthProvider(provider OAuthProviderPlugin)
	AddSiteQuotaProvider(provider SiteQuotaPlugin)
	// ---- 扩展点 9：存储与密钥底座（全局唯一，重复提供报错） ----
	ProvideStorage(backend StorageBackend) error
	ProvideVault(vault SecretVault) error
	// ---- ServiceBus：插件间按服务名解耦调用 ----
	ProvideService(name string, svc any) error
	// ---- 事件订阅（Start 前登记，激活后生效） ----
	SubscribeEvent(topics []string, handler EventHandler)
}

// 事件总线内置主题约定（Phase 2 起逐步启用；命名对齐 .NET MetadataChanged 语义）。
const (
	// EventMetadataChanged 配置元数据变更；payload 为 MetadataChangedEvent。
	EventMetadataChanged = "metadata.changed"
	// EventAccountChanged OAuth 账号变更（增删改/禁用恢复/凭据轮换）。
	EventAccountChanged = "account.changed"
	// EventProxyFinished 一次代理请求收口；payload 为 ProxyFinishedEvent。
	EventProxyFinished = "proxy.finished"
)

// MetadataChangedEvent 驱动热路径元数据缓存按域失效。
type MetadataChangedEvent struct {
	Domains []string `json:"domains"` // sites/models/routes/compat/access_keys/settings/pools/headers...
}

// ProxyFinishedEvent 单次代理请求（含全部尝试）收口事件，供遥测 Sink 消费。
type ProxyFinishedEvent struct {
	RequestID      string `json:"requestId"`
	AccessKeyID    string `json:"accessKeyId"`
	Success        bool   `json:"success"`
	Canceled       bool   `json:"canceled"`
	StatusCode     int    `json:"statusCode"`
	InputTokens    int64  `json:"inputTokens"`
	CachedTokens   int64  `json:"cachedTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	TotalTokens    int64  `json:"totalTokens"`
	IsStreaming    bool   `json:"isStreaming"`
	DurationMs     int64  `json:"durationMs"`
	FirstTokenMs   int64  `json:"firstTokenMs"`
	AttemptCount   int    `json:"attemptCount"`
	Source         string `json:"source"`
	ProtocolType   string `json:"protocolType"`
	RequestedModel string `json:"requestedModel"`
}
