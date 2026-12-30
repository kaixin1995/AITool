package domain

import "strings"

// 领域常量（对齐 .NET Domain 层常量族；跨协议/厂商指纹共享）。

// 客户端模拟预设名（Sites.ClientEmulation / ModelLibraryItems.ClientEmulation / 映射三层）。
const (
	EmulationNone               = "None"
	EmulationOpenCode           = "OpenCode"
	EmulationClaudeCode         = "ClaudeCode"
	EmulationClaudeCodeDesktop  = "ClaudeCodeDesktop"
	EmulationCodexCli           = "CodexCli"
	EmulationCodexVsCode        = "CodexVsCode"
	EmulationZCode              = "ZCode"
	EmulationAntigravity        = "Antigravity"
	EmulationAntigravityDesktop = "AntigravityDesktop"
	EmulationKimi               = "Kimi"
	EmulationWorkBuddy          = "WorkBuddy"
	EmulationWorkBuddyGlobal    = "WorkBuddyGlobal"
	EmulationCustom             = "Custom"
)

// NormalizeEmulation 归一化（去 -/_ 后大小写不敏感匹配；无效值回退 None）。
func NormalizeEmulation(s string) string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return EmulationNone
	}
	cleaned := strings.ToLower(strings.NewReplacer("-", "", "_", "").Replace(trimmed))
	switch cleaned {
	case "", "none", "default":
		return EmulationNone
	case "opencode":
		return EmulationOpenCode
	case "claudecode":
		return EmulationClaudeCode
	case "claudecodedesktop":
		return EmulationClaudeCodeDesktop
	case "codexcli", "codex":
		return EmulationCodexCli
	case "codexvscode":
		return EmulationCodexVsCode
	case "zcode":
		return EmulationZCode
	case "antigravity":
		return EmulationAntigravity
	case "antigravitydesktop":
		return EmulationAntigravityDesktop
	case "kimi":
		return EmulationKimi
	case "workbuddy":
		return EmulationWorkBuddy
	case "workbuddyglobal", "workbuddyai":
		return EmulationWorkBuddyGlobal
	case "custom":
		return EmulationCustom
	default:
		return EmulationNone
	}
}

// WorkBuddy 客户端指纹常量（WorkBuddyClientConstants）。
const (
	WorkBuddyClientVersion           = "5.9.3"
	WorkBuddyCliVersion              = "2.165.0"
	WorkBuddyStainlessPackageVersion = "6.25.0"
	WorkBuddyStainlessRuntimeVersion = "v22.21.1"
)

// 隐藏站点 ManagedSource 取值。
const (
	ManagedSourceCodex       = "Codex"
	ManagedSourceGoogle      = "Google"
	ManagedSourceKimi        = "Kimi"
	ManagedSourceXai         = "xai"
	ManagedSourceDeviceOAuth = "device_oauth"
)

// 账号网络策略模式。
const (
	NetworkModeLegacy       = 0
	NetworkModeDirect       = 1
	NetworkModeProxyProfile = 2
)

// ProviderKey 取值（AccountNetworkPolicies / QuotaRecheckSchedules 维度）。
const (
	ProviderCodex       = "codex"
	ProviderGoogle      = "google"
	ProviderKimi        = "kimi"
	ProviderXai         = "xai"
	ProviderDeviceOAuth = "device-oauth"
)

// Sources 用量日志来源标识（对齐 .NET ResolveRequestSource）。
const (
	SourceProxy           = "proxy"
	SourceChat            = "chat"
	SourceDetectionTask   = "detection-task"
	SourceClaudeCode      = "claude-code"
	SourceCodex           = "codex"
	SourceAntigravity     = "antigravity"
	SourceOpenCode        = "open-code"
	SourceZCode           = "zcode"
	SourceDeepseekHarness = "deepseek-harness"
)

// 本地压缩标记（Phase 4 协议桥使用）。
const (
	CompactPrefix        = "aitool-compact-v1:"
	MagpiePrefix         = "magpie1:"
	ThinkingBridgePrefix = "aitool-anthropic-thinking-v1:"
	RedactedBridgePrefix = "aitool-anthropic-redacted-v1:"
)
