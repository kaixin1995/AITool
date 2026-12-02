package codex

// Codex OAuth 协议客户端（对齐 .NET CodexOAuthClient；常量与流程源自 CPA openai_auth.go）。
// 登录：PKCE（S256）授权码流程；刷新：同一 refresh_token 跨实例 single-flight。

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// OAuth 端点与凭据常量（CPA openai_auth.go）。
const (
	AuthURL     = "https://auth.openai.com/oauth/authorize"
	TokenURL    = "https://auth.openai.com/oauth/token"
	ClientID    = "app_EMoamEEZ73f0CkXaXp7hrann"
	RedirectURI = "http://localhost:1455/auth/callback"

	// authorizeScope 授权请求的 scope。
	authorizeScope = "openid email profile offline_access"
	// refreshScope 刷新 scope 与授权不同：无 offline_access。
	refreshScope = "openid profile email"

	// verifierByteLength PKCE verifier 随机字节数（CPA pkce.go：96 字节）。
	verifierByteLength = 96
	stateByteLength    = 32

	// defaultTokenTimeout token 端点默认超时（登录/刷新不应长时间悬挂）。
	defaultTokenTimeout = 30 * time.Second
)

// IsCredentialRejection 刷新拒绝判定（跨厂商共享实现见 oauthcore）。
func IsCredentialRejection(status int, body string) bool {
	return oauthcore.IsCredentialRejection(status, body)
}

// TokenEndpointError token 端点返回非 2xx 且非确定性凭据拒绝
// （对齐 .NET 的 InvalidOperationException "Codex token endpoint returned {status}"；
// Go 以状态码承载语义，后台续期据此分类而非匹配错误文案）。
type TokenEndpointError struct{ StatusCode int }

func (e *TokenEndpointError) Error() string {
	return fmt.Sprintf("Codex token endpoint returned %d", e.StatusCode)
}

// TokenSet token 端点响应（对齐 CodexTokenSet）。
type TokenSet struct {
	AccessToken  string
	RefreshToken string
	IDToken      string
	TokenType    string
	ExpiresIn    int
}

// tokenEndpoint 实际请求的 token 端点（生产恒为 TokenURL；测试可替换为本地服务）。
var tokenEndpoint = TokenURL

// OAuthClient Codex OAuth 协议客户端。
type OAuthClient struct {
	HTTP *http.Client
}

// NewOAuthClient 创建客户端（http.Client 为 nil 时用带默认超时的客户端）。
func NewOAuthClient(httpClient *http.Client) *OAuthClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: defaultTokenTimeout}
	}
	return &OAuthClient{HTTP: httpClient}
}

// WithTransport 基于现有超时派生绑定指定传输层的轻量副本（不修改共享客户端）。
func (c *OAuthClient) WithTransport(rt http.RoundTripper) *OAuthClient {
	timeout := defaultTokenTimeout
	if c != nil && c.HTTP != nil && c.HTTP.Timeout > 0 {
		timeout = c.HTTP.Timeout
	}
	return NewOAuthClient(&http.Client{Transport: rt, Timeout: timeout})
}

// CreateOAuthSession 生成 state（回调匹配凭据）与 PKCE verifier。
func (c *OAuthClient) CreateOAuthSession() (state, verifier string, err error) {
	stateBytes := make([]byte, stateByteLength)
	if _, err = rand.Read(stateBytes); err != nil {
		return "", "", fmt.Errorf("codex oauth: 生成 state 失败")
	}
	verifier, err = generateCodeVerifier()
	if err != nil {
		return "", "", err
	}
	return base64URLEncode(stateBytes), verifier, nil
}

// BuildAuthorizeURL 构造授权 URL。参数顺序与 CPA 一致、
// 表单编码语义对齐 FormUrlEncodedContent（空格 → '+'），按插入序拼接。
func (c *OAuthClient) BuildAuthorizeURL(state, verifier string) (string, error) {
	parameters := [][2]string{
		{"client_id", ClientID},
		{"response_type", "code"},
		{"redirect_uri", RedirectURI},
		{"scope", authorizeScope},
		{"state", state},
		{"code_challenge", generateCodeChallenge(verifier)},
		{"code_challenge_method", "S256"},
		{"prompt", "login"},
		{"id_token_add_organizations", "true"},
		{"codex_cli_simplified_flow", "true"},
	}
	return AuthURL + "?" + encodeForm(parameters), nil
}

// ExchangeCode 授权码换令牌。
func (c *OAuthClient) ExchangeCode(ctx context.Context, code, verifier string) (*TokenSet, error) {
	return c.postTokenEndpoint(ctx, [][2]string{
		{"grant_type", "authorization_code"},
		{"client_id", ClientID},
		{"code", code},
		{"redirect_uri", RedirectURI},
		{"code_verifier", verifier},
	})
}

// refreshLocks 同一 refresh_token 跨客户端实例只触发一次真实上游请求。
var refreshLocks = &oauthcore.KeyedLock{}

// RefreshToken 刷新令牌（按 refresh_token single-flight）。
func (c *OAuthClient) RefreshToken(ctx context.Context, refreshToken string) (*TokenSet, error) {
	release, err := refreshLocks.Acquire(ctx, refreshToken)
	if err != nil {
		return nil, err
	}
	defer release()
	return c.postTokenEndpoint(ctx, [][2]string{
		{"client_id", ClientID},
		{"grant_type", "refresh_token"},
		{"refresh_token", refreshToken},
		{"scope", refreshScope},
	})
}

// postTokenEndpoint 统一 token 端点 POST：form-urlencoded，解析 JSON 响应。
// 非成功状态：刷新请求命中确定性凭据拒绝 → *oauthcore.RefreshRefusedError；其余普通错误。
func (c *OAuthClient) postTokenEndpoint(ctx context.Context, parameters [][2]string) (*TokenSet, error) {
	body := encodeForm(parameters)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("codex oauth: token 端点请求失败: %w", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, fmt.Errorf("codex oauth: 读取 token 端点响应失败: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// 确定性凭据拒绝 → RefreshRefusedError（调用方据此禁用账号）；
		// 其余非 2xx → 结构化 TokenEndpointError（调用方按状态码分类，不靠匹配错误文案）。
		if isRefreshGrant(parameters) && oauthcore.IsCredentialRejection(resp.StatusCode, string(raw)) {
			return nil, &oauthcore.RefreshRefusedError{StatusCode: resp.StatusCode, Reason: fmt.Sprintf("token endpoint returned %d", resp.StatusCode)}
		}
		return nil, &TokenEndpointError{StatusCode: resp.StatusCode}
	}
	return parseTokenSet(string(raw))
}

func isRefreshGrant(parameters [][2]string) bool {
	for _, kv := range parameters {
		if kv[0] == "grant_type" {
			return kv[1] == "refresh_token"
		}
	}
	return false
}

// parseTokenSet 解析 token 响应（对齐 .NET：各字段类型不符时取默认值）。
func parseTokenSet(body string) (*TokenSet, error) {
	root, err := decodeRoot(body)
	if err != nil || root == nil {
		return nil, fmt.Errorf("codex oauth: token 端点响应非 JSON 对象")
	}
	set := &TokenSet{TokenType: "Bearer", ExpiresIn: 3600}
	set.AccessToken = deref(optionalString(root, "access_token"))
	set.RefreshToken = deref(optionalString(root, "refresh_token"))
	set.IDToken = deref(optionalString(root, "id_token"))
	if t := optionalString(root, "token_type"); t != nil {
		set.TokenType = *t
	}
	if num, ok := root["expires_in"].(json.Number); ok {
		if secs, err := num.Int64(); err == nil && secs >= int64(minInt32) && secs <= int64(maxInt32) {
			set.ExpiresIn = int(secs)
		}
	}
	return set, nil
}

const (
	minInt32 = -1 << 31
	maxInt32 = 1<<31 - 1
)

// ---- PKCE / 编码工具 ----

func generateCodeVerifier() (string, error) {
	bytes := make([]byte, verifierByteLength)
	if _, err := rand.Read(bytes); err != nil {
		return "", fmt.Errorf("codex oauth: 生成 verifier 失败")
	}
	return base64URLEncode(bytes), nil
}

// generateCodeChallenge BASE64URL(SHA256(verifier))，无 padding。
func generateCodeChallenge(verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	return base64URLEncode(sum[:])
}

// base64URLEncode base64url（无 padding）。
func base64URLEncode(b []byte) string {
	return base64.RawURLEncoding.EncodeToString(b)
}

// encodeForm 按给定顺序做 application/x-www-form-urlencoded 编码
// （对齐 FormUrlEncodedContent：空格 → '+'，保留字百分号编码）。
func encodeForm(parameters [][2]string) string {
	parts := make([]string, 0, len(parameters))
	for _, kv := range parameters {
		parts = append(parts, url.QueryEscape(kv[0])+"="+url.QueryEscape(kv[1]))
	}
	return strings.Join(parts, "&")
}

// 解析授权 URL 的 query（测试与回调校验用）。
func parseAuthorizeURL(raw string) (map[string]string, error) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for key, values := range u.Query() {
		if len(values) > 0 {
			out[key] = values[0]
		}
	}
	return out, nil
}
