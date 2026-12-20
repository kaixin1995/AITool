package inbound

import (
	"context"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
)

// EgressResolution 出口网络客户端解析租约。
type EgressResolution struct {
	Client  *http.Client
	Release func()
}

// EgressResolver 按候选账号与出口选择器解析代理客户端（G5.1 解耦端口）。
type EgressResolver interface {
	ResolveForForward(ctx context.Context, cand *metadata.RouteTarget, purpose string) (EgressResolution, error)
}

// SessionGuard 衍生会话隔离守卫端口（G5.2 解耦端口）。
type SessionGuard interface {
	Capture(clientScope string, headers http.Header, body []byte, fallbackSeed string) any
	Apply(ctx context.Context, captured any, cand *metadata.RouteTarget, protocolType string, isAntigravity bool, preparedBody []byte, forwardHeaders http.Header) ([]byte, http.Header, error)
	DeriveReferenceOwner(ctx context.Context, cand *metadata.RouteTarget) (providerKey, accountID, keyGen string, err error)
}

// ReferenceRestriction 请求侧解析出的上游引用归属约束（G5.3）。
type ReferenceRestriction struct {
	OwnerProviderKey  string
	OwnerAccountID    string
	UpstreamNamespace string
}

// ReferenceCommitContext 输出侧提交上下文。
type ReferenceCommitContext struct {
	ClientScope        string
	OwnerProviderKey   string
	OwnerAccountID     string
	UpstreamNamespace  string
	OwnerKeyGeneration *string
	Restriction        *ReferenceRestriction
}

// ReferenceGuardError Responses 引用守卫结构化错误。
type ReferenceGuardError struct {
	Code       string
	Message    string
	Diagnostic string
}

// Error 实现 error 接口。
func (e *ReferenceGuardError) Error() string {
	if e == nil {
		return ""
	}
	return e.Code + ": " + e.Message
}

// HTTPStatus 对齐 .NET ReferenceFailureStatusCode。
func (e *ReferenceGuardError) HTTPStatus() int {
	if e != nil && e.Code == "reference_store_unavailable" {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadRequest
}

// UnknownItemPolicy 对白名单外未知条目家族的处置策略（对齐 UpstreamUnknownItemPolicy）。
type UnknownItemPolicy int

const (
	UnknownItemPolicyReject UnknownItemPolicy = 0
	UnknownItemPolicyWarn   UnknownItemPolicy = 1
)

// ParseUnknownItemPolicy 解析未知条目家族策略（缺省或无法识别均按 Warn 处理）。
func ParseUnknownItemPolicy(value string) UnknownItemPolicy {
	if strings.EqualFold(strings.TrimSpace(value), "reject") {
		return UnknownItemPolicyReject
	}
	return UnknownItemPolicyWarn
}

// UnknownItemFamily 脱敏后的未知条目家族标签（不含客户端值）。
type UnknownItemFamily struct {
	Type      string
	Fields    []string
	KnownType bool
}

// ReferenceResolution 引用解析完整结果。
type ReferenceResolution struct {
	Restriction     *ReferenceRestriction
	UnknownFamilies []UnknownItemFamily
}

// FormatUnknownFamilies 格式化未知家族摘要（只含消毒标签，仅用于日志/错误摘要）。
func FormatUnknownFamilies(families []UnknownItemFamily) string {
	if len(families) == 0 {
		return ""
	}
	parts := make([]string, 0, len(families))
	for _, f := range families {
		parts = append(parts, f.Type+"("+strings.Join(f.Fields, ",")+")")
	}
	return strings.Join(parts, ";")
}

// SafeReferenceCode 对齐 .NET SafeReferenceCode，确保对外 error.code 仅来自受控白名单。
func SafeReferenceCode(code string) string {
	switch code {
	case "invalid_reference_shape", "invalid_reference_context", "unknown_reference",
		"reference_conflict", "reference_replay_required", "reference_owner_mismatch",
		"reference_store_unavailable", "unsupported_item_type_for_conversion":
		return code
	default:
		return "reference_rejected"
	}
}

// ReferenceGuard Responses 引用归属守卫端口（G5.3 解耦端口）。
type ReferenceGuard interface {
	ResolveRequest(ctx context.Context, clientScope string, rawBody []byte) (*ReferenceRestriction, *ReferenceGuardError)
	ResolveRequestDetailed(ctx context.Context, clientScope string, rawBody []byte, policy UnknownItemPolicy) (ReferenceResolution, *ReferenceGuardError)
	CommitOutput(ctx context.Context, commitCtx ReferenceCommitContext, bodyOrEventJSON string, native bool) *ReferenceGuardError
	Namespace(protocol, origin string) string
}

// GatewayDiagHook 可选网关前置诊断端口（用于未知家族放行遥测转储及前置拒绝追踪；避免入站直接依赖 devtools/*）。
type GatewayDiagHook interface {
	OnUnknownItemsAdmitted(ctx context.Context, reqID, clientProto, source, reqPath, modelName string, headers http.Header, rawBody []byte, remoteAddr string, families []UnknownItemFamily)
	OnGatewayRejected(ctx context.Context, reqID, clientProto, source, reqPath, modelName string, headers http.Header, rawBody []byte, remoteAddr string, statusCode int, category, diagnostic string)
}

// OAuthLease 发送边界凭据租约（含 401 刷新、401 吊销、403 禁用及设备锁释放回调）。
type OAuthLease struct {
	APIKey             string
	Release            func()
	InvalidateSnapshot func(ctx context.Context, sentToken string)
	RefreshToken       func(ctx context.Context, staleToken string) (newToken string, refused bool, err error)
	DisableAccount     func(ctx context.Context, reason, sentToken string)
}

// OAuthCoordinator OAuth 凭据解析与生命周期协调端口（G6.x 解耦端口）。
type OAuthCoordinator interface {
	ResolveCredential(ctx context.Context, cand *metadata.RouteTarget) (*OAuthLease, error)
}

// HeaderProfileSource 请求头模板档案目录端口（优先于内置静态预设）。
type HeaderProfileSource interface {
	GetActiveHeaders(key string) (map[string]string, bool)
}

// UsageTraceHook 可选调用追踪钩子（Phase 9 开发者面板保留位）。
type UsageTraceHook interface {
	OnUsageLog(entry *domain.ProxyUsageLog)
}
