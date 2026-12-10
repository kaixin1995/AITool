package xai

// xAI / Grok 常量与模型规范化（对齐 .NET XaiConstants）。

import (
	"net/url"
	"strings"
)

const (
	// Issuer OIDC issuer。
	Issuer = "https://auth.x.ai"
)

// DiscoveryURL OIDC discovery 端点（包级变量仅供测试替换）。
var DiscoveryURL = "https://auth.x.ai/.well-known/openid-configuration"

const (
	// ClientID xAI OAuth 客户端 ID。
	ClientID = "b1a00492-073a-47ea-816f-4c329264a828"
	// Scope OAuth scope。
	Scope = "openid profile email offline_access grok-cli:access api:access"
	// OAuthUserAgent OAuth 请求的 UA。
	OAuthUserAgent = "AITool-xai-oauth"
	// ApiBaseURL xAI API 业务基础 URL。
	ApiBaseURL = "https://api.x.ai/v1"
)

// GrokBillingEndpoint Grok 账单 gRPC-web 端点（包级变量仅供测试替换）。
var GrokBillingEndpoint = "https://grok.com/grok_api_v2.GrokBuildBilling/GetGrokCreditsConfig"

const (
	// ManagedSource 托管站点标识源。
	ManagedSource = "xai_oauth"
	// TokenRefreshBuffer 刷新提前量。
	TokenRefreshBuffer = 60 * time_Second
)

// time_Second 秒（避免直接引 time 到常量文件）。
const time_Second = 1_000_000_000

// DefaultModel 默认模型条目。
type DefaultModel struct {
	Slug        string
	DisplayName string
}

// DefaultModels 默认知名模型清单。
var DefaultModels = []DefaultModel{
	{"grok-4.7", "Grok 4.7"},
	{"grok-4.5", "Grok 4.5"},
	{"grok-4-fast", "Grok 4 Fast"},
	{"grok-code-fast-1", "Grok Code Fast 1"},
}

// DiscoveryDocument OIDC discovery 结果。
type DiscoveryDocument struct {
	DeviceAuthorizationEndpoint string
	TokenEndpoint               string
}

// 生产端点常量（discovery 兜底；测试可替换）。
const (
	fallbackDeviceAuthEndpoint = "https://auth.x.ai/api/oauth/device/authorize"
	fallbackTokenEndpoint      = "https://auth.x.ai/api/oauth/token"
)

// ValidateXaiEndpoint 对齐 ValidateXaiEndpoint：须为 https://auth.x.ai（默认或显式 443 端口、无 userinfo、无控制字符/反斜杠）。
func ValidateXaiEndpoint(value string) bool {
	if value == "" || strings.ContainsAny(value, "\\\r\n\t ") {
		return false
	}
	u, err := url.Parse(value)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.User != nil {
		return false
	}
	if !strings.EqualFold(u.Hostname(), "auth.x.ai") {
		return false
	}
	if p := u.Port(); p != "" && p != "443" {
		return false
	}
	return strings.HasPrefix(u.Path, "/")
}
