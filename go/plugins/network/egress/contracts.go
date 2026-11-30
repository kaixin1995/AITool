// Package egress G5.1 账号三态出口网络插件（对齐 .NET NetworkTransport.cs /
// AccountNetworkPolicyStore.cs / AccountNetworkClientFactory.cs / ProxyProfileSecretService.cs /
// EgressProxyValidator.cs / ForwardNetworkPolicyResolver.cs + 两个管理控制器）。
// 三态语义：Legacy=默认（历史全局行为）/ Direct=直连 / ProxyProfile=代理方案。
// 红线：Fail-Closed 不回退直连；池键不含凭据；每跳重验策略；禁 Cookie；禁自动重定向。
package egress

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// NetworkMode 出口网络模式（对齐 .NET NetworkMode）。
const (
	ModeLegacy       = 0
	ModeDirect       = 1
	ModeProxyProfile = 2
)

// AccountIdentity 账号身份（providerKey ∈ codex/google/kimi/xai/device-oauth）。
type AccountIdentity struct {
	ProviderKey string `json:"providerKey"`
	AccountID   string `json:"accountId"` // GUID 文本
}

// AccountNetworkSelection 冻结的三态选择。
type AccountNetworkSelection struct {
	Mode           int     `json:"mode"`
	ProxyProfileID *string `json:"proxyProfileId,omitempty"`
}

// NetworkOperationContext 操作级冻结选择（登录等未落库操作）。
type NetworkOperationContext struct {
	Account                 *AccountIdentity        `json:"account,omitempty"`
	IsolationKey            string                  `json:"isolationKey"`
	Selection               AccountNetworkSelection `json:"selection"`
	ExpectedProfileRevision *int64                  `json:"expectedProfileRevision,omitempty"`
}

// AccountNetworkPolicyState 读回状态（Revision=nil 表示无策略行=Legacy）。
type AccountNetworkPolicyState struct {
	Account           AccountIdentity         `json:"account"`
	Selection         AccountNetworkSelection `json:"selection"`
	Revision          *string                 `json:"revision,omitempty"`
	UpdatedAtUtcTicks *int64                  `json:"updatedAtUtcTicks,omitempty"`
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

// PolicyError 对齐 .NET NetworkPolicyException（code 可安全回给 API，不含 URL/密钥）。
type PolicyError struct {
	Code    string
	Message string
}

func (e *PolicyError) Error() string { return e.Message }

func policyErr(code, format string, args ...any) *PolicyError {
	return &PolicyError{Code: code, Message: fmt.Sprintf(format, args...)}
}

// ValidProvider 合法账号提供方集合。
func ValidProvider(provider string) bool {
	switch provider {
	case "codex", "google", "kimi", "xai", "device-oauth":
		return true
	}
	return false
}

// validateAccount 对齐 .NET ValidateAccount。
func validateAccount(account AccountIdentity) error {
	if account.AccountID == "" || account.AccountID == "00000000-0000-0000-0000-000000000000" ||
		!ValidProvider(account.ProviderKey) {
		return policyErr("invalid_account_identity", "The account identity is invalid.")
	}
	return nil
}

// validateSelection 对齐 .NET ValidateSelection。
func validateSelection(selection AccountNetworkSelection) error {
	if selection.Mode != ModeLegacy && selection.Mode != ModeDirect && selection.Mode != ModeProxyProfile {
		return policyErr("invalid_network_selection", "The network selection is invalid.")
	}
	if selection.Mode == ModeProxyProfile {
		if selection.ProxyProfileID == nil || *selection.ProxyProfileID == "" ||
			*selection.ProxyProfileID == "00000000-0000-0000-0000-000000000000" {
			return policyErr("invalid_network_selection", "The network selection is invalid.")
		}
	} else if selection.ProxyProfileID != nil {
		return policyErr("invalid_network_selection", "The network selection is invalid.")
	}
	return nil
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
