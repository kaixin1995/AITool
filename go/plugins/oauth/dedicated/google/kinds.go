// Package google Google Antigravity OAuth 专用栈（G6.3）：协议客户端、额度解析、模型拉取、
// 账号供给、额度服务与管理端点。1:1 对照 .NET AITool.Infrastructure/Google + AITool.Web/Services/Google*。
package google

import "strings"

// AccountKind 接入方式（GeminiCli 已下线，仅剩 Antigravity；存量经 NormalizeKind 归一化）。
const (
	KindAntigravity = "Antigravity"
	// ManagedSource 隐藏 Site 的 ManagedSource 标识（站点管理页据此过滤托管 Site）。
	ManagedSource = "Google"

	// AuthorizeURL Google OAuth 授权端点。
	AuthorizeURL = "https://accounts.google.com/o/oauth2/auth"
	// TokenURL Google OAuth 令牌端点（包级变量仅供测试替换）。
	TokenURL = "https://oauth2.googleapis.com/token"
	// UserInfoURL userinfo 端点，登录后获取账号邮箱（包级变量仅供测试替换）。
	UserInfoURL = "https://www.googleapis.com/oauth2/v2/userinfo"
	// ProjectsURL 资源管理器项目列表端点（包级变量仅供测试替换）。
	ProjectsURL = "https://cloudresourcemanager.googleapis.com/v1/projects"
	// RedirectURI 固定回跳地址：Google 桌面客户端允许任意本地回环端口，浏览器会重定向到该地址
	// （即使本机没有服务监听，地址栏也携带 code/state，用户复制粘贴回完成登录）。
	RedirectURI = "http://localhost:17891"

	// AntigravityUserAgent Antigravity CLI 客户端 User-Agent（对齐 agy 1.5.14 真实官方抓包特征）。
	AntigravityUserAgent = "antigravity/cli/1.5.14 (aidev_client; os_type=windows; arch=amd64; cl=1026970498; auth_method=consumer)"
	// AntigravityDesktopUserAgent Desktop language_server identity, captured from Antigravity App 2.34.0.
	AntigravityDesktopUserAgent = "antigravity/hub/2.34.0 (aidev_client; os_type=windows; arch=amd64; cl=1026637980)"

	antigravityClientID     = "1071006060591-tmhssin2h21lcre235vtolojh4g403ep.apps.googleusercontent.com"
	antigravityClientSecret = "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"
)

// 端点（生产常量；测试可替换为本地服务）。
var (
	baseURL     = "https://daily-cloudcode-pa.googleapis.com"
	tokenURL    = TokenURL
	userInfoURL = UserInfoURL
	projectsURL = ProjectsURL
	oauthScopes = []string{
		"openid",
		"https://www.googleapis.com/auth/cloud-platform",
		"https://www.googleapis.com/auth/userinfo.email",
		"https://www.googleapis.com/auth/userinfo.profile",
		"https://www.googleapis.com/auth/cclog",
		"https://www.googleapis.com/auth/experimentsandconfigs",
		"https://www.googleapis.com/auth/aicode",
	}
)

// IsValidKind 判断接入方式是否为合法值（忽略大小写）。
func IsValidKind(accountKind string) bool { return strings.EqualFold(accountKind, KindAntigravity) }

// NormalizeKind 接入方式归一化（历史 GeminiCli 与未知值一并归一化为 Antigravity）。
func NormalizeKind(accountKind string) string { return KindAntigravity }

// BaseURL 上游根地址（仅 Antigravity 一种接入方式）。
func BaseURL() string { return baseURL }

// ClientID OAuth client_id。
func ClientID() string { return antigravityClientID }

// ClientSecret OAuth client_secret。
func ClientSecret() string { return antigravityClientSecret }

// Scopes OAuth scope 列表（空格拼接后放入授权 URL）。
func Scopes() []string { return oauthScopes }

// UserAgent OAuth 账号默认使用官方 CLI 身份（指纹对齐；Desktop 为可选的仿真预设）。
func UserAgent() string { return AntigravityUserAgent }

// isBlank 对齐 string.IsNullOrWhiteSpace。
func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

// floatPtr 浮点指针（窗口时长等可空字段）。
func floatPtr(f float64) *float64 { return &f }
