package inbound

import (
	"context"
	"net/http"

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

// ReferenceGuard Responses 引用归属守卫端口（G5.3 解耦端口）。
type ReferenceGuard interface {
	ResolveRequest(ctx context.Context, clientScope string, rawBody []byte) (*ReferenceRestriction, *ReferenceGuardError)
	CommitOutput(ctx context.Context, commitCtx ReferenceCommitContext, bodyOrEventJSON string, native bool) *ReferenceGuardError
	Namespace(protocol, origin string) string
}

// OAuthLease 发送边界凭据租约（含 401 刷新、401 吊销、403 禁用回调）。
type OAuthLease struct {
	APIKey             string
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
