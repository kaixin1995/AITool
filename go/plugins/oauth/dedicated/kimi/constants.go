// Package kimi Kimi CLI OAuth 专用栈（G6.4）：RFC 8628 设备码登录、令牌刷新、模型清单与规范化、
// 额度解析。1:1 对照 .NET AITool.Infrastructure/Kimi + AITool.Application/Kimi。
package kimi

import "strings"

// Kimi OAuth 常量（与 reference-projects/CLIProxyAPI 中的 kimi.go 对齐）。
const (
	// ClientID Kimi Code 官方 OAuth 客户端 ID。
	ClientID = "17e5f671-d194-4dfb-9706-5516cb48c098"
	// OAuthHost Kimi OAuth 主机地址。
	OAuthHost = "https://auth.kimi.com"
	// DeviceAuthorizationEndpoint 设备码授权端点。
	DeviceAuthorizationEndpoint = "https://auth.kimi.com/api/oauth/device_authorization"
	// TokenEndpoint 令牌交换与刷新端点（包级变量仅供测试替换）。
	TokenEndpoint = "https://auth.kimi.com/api/oauth/token"
	// ApiBaseURL Kimi API 业务基础 URL。
	ApiBaseURL = "https://api.kimi.com/coding"
	// ManagedSource 托管站点标识源。
	ManagedSource = "kimi_oauth"
	// ClientVersion 模拟的 Kimi Code CLI 版本号（X-Msh-Version 值，不带 v 前缀）。
	ClientVersion = "1.49.0"
	// ClientUserAgent 发往 api.kimi.com 的 User-Agent（官方 Kimi Code CLI 1.49.0 真实抓包）。
	ClientUserAgent = "KimiCLI/1.49.0"
)

// deviceAuthURL / modelsURL / usagesURL 业务端点（生产常量；测试可替换）。
var (
	deviceAuthURL = DeviceAuthorizationEndpoint
	tokenURL      = TokenEndpoint
	modelsURL     = ApiBaseURL + "/v1/models"
	usagesURL     = ApiBaseURL + "/v1/usages"
)

// DefaultModel 默认知名模型（对外公开名，与 CLIProxyAPI 注册表一致）。
type DefaultModel struct {
	Slug        string
	DisplayName string
}

// DefaultModels 默认知名模型清单（对外公开名；上游 ID 由 NormalizeUpstreamModel 换算）。
var DefaultModels = []DefaultModel{
	{"kimi-k2", "Kimi K2"},
	{"kimi-k2-thinking", "Kimi K2 Thinking"},
	{"kimi-k2.5", "Kimi K2.5"},
	{"kimi-k2.6", "Kimi K2.6"},
	{"kimi-k2.7-code", "Kimi K2.7 Code"},
	{"kimi-k2.7-code-highspeed", "Kimi K2.7 Code HighSpeed"},
	{"kimi-k3", "Kimi K3"},
	{"kimi-k3-256k", "Kimi K3 256K"},
}

// NormalizeUpstreamModel 把对外模型名归一化为上游规范 ID（幂等）：
// 剥离 CLIProxyAPI 风格的 kimi- 前缀与 [1m] 上下文后缀，k2.7 Code 别名重映射为官方模型 ID。
func NormalizeUpstreamModel(model string) string {
	trimmed := strings.TrimSpace(model)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	if strings.HasSuffix(lower, "[1m]") {
		lower = strings.TrimSuffix(lower, "[1m]")
	}
	switch lower {
	case "kimi-k2.7-code", "k2.7-code", "kimi-for-coding", "for-coding":
		return "kimi-for-coding"
	case "kimi-k2.7-code-highspeed", "k2.7-code-highspeed", "kimi-for-coding-highspeed", "for-coding-highspeed":
		return "kimi-for-coding-highspeed"
	}
	if strings.HasPrefix(lower, "kimi-") {
		return lower[len("kimi-"):]
	}
	return lower
}

// PublicModelNameFromUpstream 把上游规范 ID 反查为对外公开名（如 k2.5→kimi-k2.5、
// kimi-for-coding→kimi-k2.7-code）；不在已知清单中的 ID 原样返回（小写化）。
func PublicModelNameFromUpstream(upstreamModel string) string {
	trimmed := strings.TrimSpace(upstreamModel)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	switch lower {
	case "k2":
		return "kimi-k2"
	case "k2-thinking":
		return "kimi-k2-thinking"
	case "k2.5":
		return "kimi-k2.5"
	case "k2.6":
		return "kimi-k2.6"
	case "kimi-for-coding", "k2.7-code":
		return "kimi-k2.7-code"
	case "kimi-for-coding-highspeed", "k2.7-code-highspeed":
		return "kimi-k2.7-code-highspeed"
	case "k3":
		return "kimi-k3"
	case "k3-256k":
		return "kimi-k3-256k"
	}
	return lower
}
