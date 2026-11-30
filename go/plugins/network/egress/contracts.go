// Package egress G5.1 账号三态出口网络插件（对齐 .NET NetworkTransport.cs /
// AccountNetworkPolicyStore.cs / AccountNetworkClientFactory.cs / ProxyProfileSecretService.cs /
// EgressProxyValidator.cs / ForwardNetworkPolicyResolver.cs + 两个管理控制器）。
// 三态语义：Legacy=默认（历史全局行为）/ Direct=直连 / ProxyProfile=代理方案。
// 红线：Fail-Closed 不回退直连；池键不含凭据；每跳重验策略；禁 Cookie；禁自动重定向。
package egress

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/netpolicy"
)

// 跨插件共享契约（AccountIdentity / AccountNetworkSelection / NetworkOperationContext /
// AccountNetworkPolicyState / PolicyError）已上移到 internal/netpolicy——出口网络插件、各 OAuth 供给器与
// 管理端点共用，属于应用层契约；此处保留别名以维持 egress 包既有 API。
type (
	AccountIdentity           = netpolicy.AccountIdentity
	AccountNetworkSelection   = netpolicy.AccountNetworkSelection
	NetworkOperationContext   = netpolicy.NetworkOperationContext
	AccountNetworkPolicyState = netpolicy.AccountNetworkPolicyState
	PolicyError               = netpolicy.PolicyError
)

// NetworkMode 出口网络模式（对齐 .NET NetworkMode）。
const (
	ModeLegacy       = netpolicy.ModeLegacy
	ModeDirect       = netpolicy.ModeDirect
	ModeProxyProfile = netpolicy.ModeProxyProfile
)

// ValidProvider 合法账号提供方集合。
func ValidProvider(provider string) bool { return netpolicy.ValidProvider(provider) }

// policyErr 对齐 .NET NetworkPolicyException（code 可安全回给 API，不含 URL/密钥）。
func policyErr(code, format string, args ...any) *PolicyError {
	return netpolicy.Err(code, format, args...)
}

// validateAccount 对齐 .NET ValidateAccount。
func validateAccount(account AccountIdentity) error { return netpolicy.ValidateAccount(account) }

// validateSelection 对齐 .NET ValidateSelection。
func validateSelection(selection AccountNetworkSelection) error {
	return netpolicy.ValidateSelection(selection)
}

// ResolvedConfiguration 传输侧材料（凭据不进池键、不序列化、不打日志）。
type ResolvedConfiguration struct {
	Mode            int
	ProxyProfileID  string // GUID 文本；非 ProxyProfile 为空
	ProfileRevision int64
	ProxyEndpoint   *url.URL // 无 userinfo
	Credentials     *ProxyCredentials
}

// LegacyConfig / DirectConfig 预置解析结果。
func LegacyConfig() ResolvedConfiguration { return ResolvedConfiguration{Mode: ModeLegacy} }
func DirectConfig() ResolvedConfiguration { return ResolvedConfiguration{Mode: ModeDirect} }

// ProxyCredentials 显式代理凭据（快照值，非可变对象引用）。
type ProxyCredentials struct {
	UserName string
	Password string
}

// selectionJSON 对齐 .NET AccountNetworkSelection 序列化（camelCase）。
func selectionJSON(s AccountNetworkSelection) map[string]any {
	out := map[string]any{"mode": s.Mode}
	if s.ProxyProfileID != nil {
		out["proxyProfileId"] = *s.ProxyProfileID
	}
	return out
}

func parseSelection(raw json.RawMessage) (AccountNetworkSelection, error) {
	var s AccountNetworkSelection
	if err := json.Unmarshal(raw, &s); err != nil {
		return s, policyErr("invalid_network_selection", "The network selection is invalid.")
	}
	if err := validateSelection(s); err != nil {
		return s, err
	}
	return s, nil
}

// normalizeGUIDLower GUID 归一小写（池键/比较一致性；.NET Guid 原生不区分大小写）。
func normalizeGUIDLower(id string) string {
	return strings.ToLower(strings.TrimSpace(id))
}
