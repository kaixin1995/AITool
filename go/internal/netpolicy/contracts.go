// Package netpolicy 账号出口网络策略的共享契约（对齐 .NET AITool.Application.Networking 中的
// AccountIdentity / AccountNetworkSelection / NetworkOperationContext 与 NetworkPolicyException）。
//
// 这些类型被出口网络插件（plugins/network/egress）、各 OAuth 供给器与管理端点共用，属于跨插件的
// 应用层契约，故放在 internal 而非某个插件包内——插件之间不直接互相导入。
package netpolicy

import "fmt"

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

// PolicyError 对齐 .NET NetworkPolicyException（code 可安全回给 API，不含 URL/密钥）。
type PolicyError struct {
	Code    string
	Message string
}

func (e *PolicyError) Error() string { return e.Message }

// Err 构造策略错误。
func Err(code, format string, args ...any) *PolicyError {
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

// ValidateAccount 对齐 .NET ValidateAccount。
func ValidateAccount(account AccountIdentity) error {
	if account.AccountID == "" || account.AccountID == "00000000-0000-0000-0000-000000000000" ||
		!ValidProvider(account.ProviderKey) {
		return Err("invalid_account_identity", "The account identity is invalid.")
	}
	return nil
}

// ValidateSelection 对齐 .NET ValidateSelection。
func ValidateSelection(selection AccountNetworkSelection) error {
	if selection.Mode != ModeLegacy && selection.Mode != ModeDirect && selection.Mode != ModeProxyProfile {
		return Err("invalid_network_selection", "The network selection is invalid.")
	}
	if selection.Mode == ModeProxyProfile {
		if selection.ProxyProfileID == nil || *selection.ProxyProfileID == "" ||
			*selection.ProxyProfileID == "00000000-0000-0000-0000-000000000000" {
			return Err("invalid_network_selection", "The network selection is invalid.")
		}
	} else if selection.ProxyProfileID != nil {
		return Err("invalid_network_selection", "The network selection is invalid.")
	}
	return nil
}
