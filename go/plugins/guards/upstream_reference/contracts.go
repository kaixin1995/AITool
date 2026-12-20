// Package upstream_reference G5.3 Responses 引用归属守卫
// （对齐 .NET UpstreamReferenceOwnerStore.cs / UpstreamReferenceGuard.cs）。
// 引用标识在剥离前提取、强制 owner+origin(protocol 命名空间) 绑定、
// 暴露前原子提交 24h TTL；冲突粘滞至原始到期（粘墓碑，无 last-writer-wins）。
package upstream_reference

import (
	"errors"
	"fmt"
	"strings"
)

// Kind 引用种类（对齐 UpstreamReferenceKind）。
const (
	KindResponse     = 0
	KindConversation = 1
	KindItem         = 2
	KindCompaction   = 3
)

// ExposureStatus 暴露状态（对齐 UpstreamReferenceExposureStatus）。
const ExposureCommittedForExposure = 0

// MaxReferences 单请求引用上限。
const MaxReferences = 256

// Lookup 引用查询键（digest = SHA-256 hex 小写）。
type Lookup struct {
	Kind   int
	Digest string
}

// Restriction 解析出的上游约束（owner + 命名空间）。
type Restriction struct {
	OwnerProviderKey  string
	OwnerAccountID    string
	UpstreamNamespace string
}

// UnknownItemPolicy 对白名单外未知条目家族的处置策略（对齐 UpstreamUnknownItemPolicy）。
type UnknownItemPolicy int

const (
	// PolicyReject 一律 400 拒绝（旧行为）。
	PolicyReject UnknownItemPolicy = 0
	// PolicyWarn 放行 + 消毒遥测 + 路由优先原生透传（默认）。
	PolicyWarn UnknownItemPolicy = 1
)

// ParseUnknownItemPolicy 解析策略字符串（缺省/未知值按 Warn 处理，可用性优先）。
func ParseUnknownItemPolicy(value string) UnknownItemPolicy {
	if strings.EqualFold(strings.TrimSpace(value), "reject") {
		return PolicyReject
	}
	return PolicyWarn
}

// UnknownItemFamily 脱敏后的未知条目家族形状（只含消毒标识标签，绝不记录值）。
type UnknownItemFamily struct {
	Type      string   `json:"type"`
	Fields    []string `json:"fields"`
	KnownType bool     `json:"knownType,omitempty"`
}

// ReferenceResolution 引用解析完整结果（归属约束 + 放行的未知家族列表）。
type ReferenceResolution struct {
	Restriction     *Restriction
	UnknownFamilies []UnknownItemFamily
}

// IDOwnership 单个引用 id 的跨 scope 归属探针结果（对齐 UpstreamReferenceIdOwnership）。
type IDOwnership int

const (
	IDOwnershipUnknown      IDOwnership = 0
	IDOwnershipOwnedByScope IDOwnership = 1
	IDOwnershipOwnedByOther IDOwnership = 2
)

// Context 提交上下文（owner + 命名空间 + 可选代际校验 + 可选约束回验）。
type Context struct {
	ClientScope        string
	Owner              OwnerIdentity
	UpstreamNamespace  string
	OwnerKeyGeneration *string
	Restriction        *Restriction
}

// OwnerIdentity 归属身份（site 派生身份或托管账号）。
type OwnerIdentity struct {
	ProviderKey string
	AccountID   string
}

// Namespace 构造规范命名空间（protocol|origin，对齐 UpstreamReferenceNamespace.Create）。
func Namespace(protocol, origin string) string {
	if protocol == "" || origin == "" {
		return ""
	}
	protocol = strings.ToLower(strings.TrimSpace(protocol))
	origin = strings.ToLower(strings.TrimSpace(origin))
	if protocol == "" || origin == "" {
		return ""
	}
	return protocol + "|" + origin
}

// ReferenceError 引用守卫编码错误（code 可安全回 API；诊断不含客户端值）。
type ReferenceError struct {
	Code       string
	Message    string
	Diagnostic string
}

func (e *ReferenceError) Error() string {
	if e.Diagnostic != "" {
		return e.Code + ": " + e.Diagnostic
	}
	return e.Code + ": " + e.Message
}

func refErr(code, format string, args ...any) *ReferenceError {
	return &ReferenceError{Code: code, Message: fmt.Sprintf(format, args...)}
}

func invalidRef(diagnostic string) *ReferenceError {
	return &ReferenceError{Code: "invalid_reference_shape", Message: "The upstream reference shape is invalid or unsupported.", Diagnostic: diagnostic}
}

func unavailableErr() *ReferenceError {
	return &ReferenceError{Code: "reference_store_unavailable", Message: "Upstream reference ownership could not be persisted or verified."}
}

// validateScope 对齐 .NET ValidateScope。
func validateScope(scope string) error {
	if strings.TrimSpace(scope) == "" || len(scope) > 256 {
		return refErr("invalid_reference_context", "A trusted client scope is required.")
	}
	return nil
}

// validateContext 对齐 .NET ValidateContext（含命名空间规范形与约束回验）。
func validateContext(context Context) error {
	if err := validateScope(context.ClientScope); err != nil {
		return err
	}
	if context.Owner.AccountID == "" || context.Owner.AccountID == "00000000-0000-0000-0000-000000000000" ||
		strings.TrimSpace(context.Owner.ProviderKey) == "" || len(context.Owner.ProviderKey) > 100 ||
		!isLowerASN(context.Owner.ProviderKey) ||
		context.UpstreamNamespace == "" || len(context.UpstreamNamespace) > 2048 {
		return refErr("invalid_reference_context", "The upstream reference context is invalid.")
	}
	split := strings.Split(context.UpstreamNamespace, "|")
	if len(split) != 2 || Namespace(split[0], split[1]) != context.UpstreamNamespace {
		return refErr("invalid_reference_context", "The upstream reference namespace is not canonical.")
	}
	if context.Restriction != nil &&
		(context.Owner.ProviderKey != context.Restriction.OwnerProviderKey ||
			!strings.EqualFold(context.Owner.AccountID, context.Restriction.OwnerAccountID) ||
			context.UpstreamNamespace != context.Restriction.UpstreamNamespace) {
		return refErr("reference_owner_mismatch", "The selected upstream does not match the reference restriction.")
	}
	return nil
}

// validateLookups 引用集形态校验（64 位小写 hex 摘要）。
func validateLookups(references []Lookup) error {
	if len(references) > MaxReferences {
		return refErr("invalid_reference_shape", "The upstream reference set is invalid or exceeds its limit.")
	}
	for _, r := range references {
		if r.Kind < KindResponse || r.Kind > KindCompaction || !isHex64(r.Digest) {
			return refErr("invalid_reference_shape", "The upstream reference set is invalid or exceeds its limit.")
		}
	}
	return nil
}

// isLowerASN 小写 ASCII 字母/数字/连字符。
func isLowerASN(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= 'a' && c <= 'z') && !(c >= '0' && c <= '9') && c != '-' {
			return false
		}
	}
	return true
}

func isHex64(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

var _ = errors.New
