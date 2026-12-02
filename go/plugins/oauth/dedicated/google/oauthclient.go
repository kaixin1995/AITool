package google

// Google OAuth 协议客户端（对齐 .NET GoogleOAuthClient；端点、client 凭据与流程对齐 gcli2api
// reference-projects/gcli2api/src/google_oauth_api.py）：Antigravity 客户端身份，授权码 + refresh_token
// 两种换取方式，以及登录后的 userinfo / 项目列表 / loadCodeAssist 元信息探测。

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// errProhibitedHeader 请求头含禁止的控制字符。
var errProhibitedHeader = errors.New("A client header contains prohibited control characters.")

// TokenSet Google OAuth 令牌交换结果。
type TokenSet struct {
	AccessToken  string
	RefreshToken *string
	ExpiresIn    int
	Scope        *string
}

// ExpiresAt 按当前时间计算出的过期时刻（max(60, ExpiresIn) 秒）。
func (t TokenSet) ExpiresAt(now time.Time) time.Time {
	return now.Add(time.Duration(maxInt(60, t.ExpiresIn)) * time.Second)
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// TokenEndpointError token 端点的业务失败（对齐 InvalidOperationException(message)；消息不含上游原文）。
type TokenEndpointError struct {
	StatusCode int
	Message    string
}

func (e *TokenEndpointError) Error() string { return e.Message }

// OAuthSession 授权会话（state 防 CSRF；Google 桌面客户端流程不需要 PKCE）。
type OAuthSession struct {
	State     string
	CreatedAt time.Time
}

// SessionLifetime 会话有效期（对齐 Codex OAuth 会话的 10 分钟）。
const SessionLifetime = 10 * time.Minute

// IsExpired 会话是否过期。
func (s OAuthSession) IsExpired(now time.Time) bool { return now.Sub(s.CreatedAt) > SessionLifetime }

// CodeAssistProfile loadCodeAssist 响应中提取的账号元信息（project / tier / 积分）。
type CodeAssistProfile struct {
	// ProjectID cloudaicompanionProject（作为请求体 project 字段）。
	ProjectID *string
	// RawTier 原始订阅等级标识（如 g1-pro-tier），已归一化为 free/pro/ultra 的 Tier 字段。
	RawTier *string
	// Tier 归一化订阅等级：free / pro / ultra。
	Tier *string
	// CreditAmount 剩余积分数量（availableCredits[0].creditAmount）。
	CreditAmount *int
}

// OAuthClient Google OAuth 协议客户端。
type OAuthClient struct {
	HTTP *http.Client
	// Headers 内部端点（loadCodeAssist / onboardUser）的客户端特征头。
	Headers *DesktopHeaders
	// Now 时钟（nil = time.Now）。
	Now func() time.Time
	// OnboardPollDelay onboardUser 长时间运行操作的轮询间隔（生产 2s；测试可缩短）。
	OnboardPollDelay time.Duration
	// Sleep 轮询等待（测试可置空）。
	Sleep func(d time.Duration) error
}

// NewOAuthClient 创建客户端（nil = http.DefaultClient）。
func NewOAuthClient(httpClient *http.Client, profiles HeaderProfileSource) *OAuthClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &OAuthClient{HTTP: httpClient, Headers: &DesktopHeaders{Profiles: profiles}, OnboardPollDelay: 2 * time.Second,
		Sleep: func(d time.Duration) error {
			t := time.NewTimer(d)
			defer t.Stop()
			<-t.C
			return nil
		}}
}

// WithTransport 基于现有配置派生绑定指定传输层的轻量副本（不修改共享客户端）。
func (c *OAuthClient) WithTransport(rt http.RoundTripper, timeout time.Duration) *OAuthClient {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	if c == nil {
		return NewOAuthClient(&http.Client{Transport: rt, Timeout: timeout}, nil)
	}
	if c.HTTP != nil && c.HTTP.Timeout > 0 {
		timeout = c.HTTP.Timeout
	}
	return &OAuthClient{
		HTTP:             &http.Client{Transport: rt, Timeout: timeout},
		Headers:          c.Headers,
		Now:              c.Now,
		OnboardPollDelay: c.OnboardPollDelay,
		Sleep:            c.Sleep,
	}
}

func (c *OAuthClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// CreateSession 创建授权会话：state 为 32 随机字节的 base64url，防 CSRF。
func (c *OAuthClient) CreateSession() OAuthSession {
	var b [32]byte
	_, _ = rand.Read(b[:])
	state := base64.RawURLEncoding.EncodeToString(b[:])
	return OAuthSession{State: state, CreatedAt: c.now()}
}

// escapeDataString 对齐 Uri.EscapeDataString：仅保留非保留字符，空格为 %20。
func escapeDataString(s string) string {
	return strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
}

// BuildAuthorizeURL 构造授权 URL（access_type=offline + prompt=consent 确保返回 refresh_token）。
func (c *OAuthClient) BuildAuthorizeURL(_ string, session OAuthSession) string {
	parameters := [][2]string{
		{"client_id", ClientID()},
		{"redirect_uri", RedirectURI},
		{"scope", strings.Join(Scopes(), " ")},
		{"response_type", "code"},
		{"access_type", "offline"},
		{"prompt", "consent"},
		{"include_granted_scopes", "true"},
		{"state", session.State},
	}
	parts := make([]string, 0, len(parameters))
	for _, kv := range parameters {
		if kv[1] != "" {
			parts = append(parts, escapeDataString(kv[0])+"="+escapeDataString(kv[1]))
		}
	}
	return AuthorizeURL + "?" + strings.Join(parts, "&")
}

var tokenRefreshLocks = &oauthcore.KeyedLock{}

// ExchangeCode 用授权码交换令牌。
func (c *OAuthClient) ExchangeCode(ctx context.Context, _ string, code string) (*TokenSet, error) {
	return c.postTokenEndpoint(ctx, [][2]string{
		{"grant_type", "authorization_code"},
		{"client_id", ClientID()},
		{"client_secret", ClientSecret()},
		{"redirect_uri", RedirectURI},
		{"code", code},
	})
}

// RefreshToken 用 refresh_token 刷新 access_token（按账号类型 + refresh_token 跨实例 single-flight）。
// 新令牌可能不含 refresh_token，调用方需保留旧值。
func (c *OAuthClient) RefreshToken(ctx context.Context, accountKind, refreshToken string) (*TokenSet, error) {
	release, err := refreshLocks.Acquire(ctx, accountKind+"\n"+refreshToken)
	if err != nil {
		return nil, err
	}
	defer release()
	return c.postTokenEndpoint(ctx, [][2]string{
		{"grant_type", "refresh_token"},
		{"client_id", ClientID()},
		{"client_secret", ClientSecret()},
		{"refresh_token", refreshToken},
	})
}

// tokenErrorCodes 错误码白名单（其余一律 upstream_error，不把上游响应体放进异常/日志）。
var tokenErrorCodes = map[string]bool{
	"invalid_grant": true, "invalid_token": true, "invalid_client": true, "invalid_request": true,
	"unauthorized_client": true, "access_denied": true,
}

// postTokenEndpoint 统一的 token 端点 POST：form-urlencoded 请求，解析 JSON 响应为 TokenSet。
func (c *OAuthClient) postTokenEndpoint(ctx context.Context, parameters [][2]string) (*TokenSet, error) {
	form := make([]string, 0, len(parameters))
	isRefresh := false
	for _, kv := range parameters {
		form = append(form, escapeDataString(kv[0])+"="+escapeDataString(kv[1]))
		if kv[0] == "grant_type" && kv[1] == "refresh_token" {
			isRefresh = true
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(strings.Join(form, "&")))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Never put an arbitrary upstream body (possibly echoing credentials) in exceptions/logs.
		code := "upstream_error"
		var root struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &root) == nil && tokenErrorCodes[root.Error] {
			code = root.Error
		}
		message := fmt.Sprintf("Google token endpoint returned %d (%s)", resp.StatusCode, code)
		if isRefresh && oauthcore.IsCredentialRejection(resp.StatusCode, string(body)) {
			return nil, &oauthcore.RefreshRefusedError{StatusCode: resp.StatusCode, Reason: message}
		}
		return nil, &TokenEndpointError{StatusCode: resp.StatusCode, Message: message}
	}
	var root struct {
		AccessToken  *string `json:"access_token"`
		RefreshToken *string `json:"refresh_token"`
		ExpiresIn    *int    `json:"expires_in"`
		Scope        *string `json:"scope"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	if root.AccessToken == nil || *root.AccessToken == "" {
		return nil, &TokenEndpointError{StatusCode: resp.StatusCode, Message: "Google token endpoint response missing access_token"}
	}
	expires := 3600
	if root.ExpiresIn != nil {
		expires = *root.ExpiresIn
	}
	return &TokenSet{AccessToken: *root.AccessToken, RefreshToken: root.RefreshToken, ExpiresIn: expires, Scope: root.Scope}, nil
}

// GetUserEmail 获取授权账号邮箱（userinfo）。失败返回 nil。
func (c *OAuthClient) GetUserEmail(ctx context.Context, accessToken string) *string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, userInfoURL, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil
	}
	var root struct {
		Email *string `json:"email"`
	}
	if json.NewDecoder(resp.Body).Decode(&root) != nil || root.Email == nil {
		return nil
	}
	return root.Email
}

// GetUserProjects 获取用户可访问的活跃 Google Cloud 项目列表（projectId）。失败返回空。
func (c *OAuthClient) GetUserProjects(ctx context.Context, accessToken string) []string {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, projectsURL, nil)
	if err != nil {
		return []string{}
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("User-Agent", "antigravity-oauth/1.0")
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return []string{}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return []string{}
	}
	var root struct {
		Projects []struct {
			LifecycleState *string `json:"lifecycleState"`
			ProjectID      *string `json:"projectId"`
		} `json:"projects"`
	}
	if json.NewDecoder(resp.Body).Decode(&root) != nil {
		return []string{}
	}
	projects := []string{}
	for _, p := range root.Projects {
		// 只取 ACTIVE 项目（对齐 gcli2api get_user_projects）；无 lifecycleState 字段的项目保留。
		if p.LifecycleState != nil && !strings.EqualFold(*p.LifecycleState, "ACTIVE") {
			continue
		}
		if p.ProjectID != nil && strings.TrimSpace(*p.ProjectID) != "" {
			projects = append(projects, *p.ProjectID)
		}
	}
	return projects
}

// LoadCodeAssistProfile 调用 loadCodeAssist 获取 Antigravity 账号的 project/tier/积分
// （对齐 gcli2api fetch_project_id_and_tier，含 onboardUser 轮询回退）。
func (c *OAuthClient) LoadCodeAssistProfile(ctx context.Context, accountKind, accessToken string) CodeAssistProfile {
	profile := c.tryLoadCodeAssist(ctx, accountKind, accessToken)
	if profile.ProjectID != nil {
		return profile
	}
	// 回退 onboardUser（长时间运行操作，需轮询），对齐 gcli2api _try_onboard_user。
	projectID := c.tryOnboardUser(ctx, accountKind, accessToken)
	return CodeAssistProfile{ProjectID: projectID, RawTier: profile.RawTier, Tier: profile.Tier, CreditAmount: profile.CreditAmount}
}

func (c *OAuthClient) tryLoadCodeAssist(ctx context.Context, accountKind, accessToken string) CodeAssistProfile {
	resp, err := c.postInternal(ctx, accountKind, accessToken, "v1internal:loadCodeAssist", `{"metadata":{"ideType":"ANTIGRAVITY"}}`)
	if err != nil {
		return CodeAssistProfile{}
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return CodeAssistProfile{}
	}
	var root map[string]json.RawMessage
	if json.NewDecoder(resp.Body).Decode(&root) != nil || root == nil {
		return CodeAssistProfile{}
	}

	var rawTier *string
	paidTier, hasPaid := root["paidTier"]
	paidID, paidOK := objectString(paidTier, "id")
	currentTier, hasCurrent := root["currentTier"]
	currentID, currentOK := objectString(currentTier, "id")
	if hasPaid && isJSONObject(paidTier) && paidOK {
		rawTier = strPtr(paidID)
	} else if hasCurrent && isJSONObject(currentTier) && currentOK {
		rawTier = strPtr(currentID)
	}

	var creditAmount *int
	if credits, ok := objectArray(paidTier, "availableCredits"); ok && len(credits) > 0 {
		// 只看首个元素：对象且带 creditAmount（数字 → GetInt32；字符串 → int.TryParse）。
		if amount, has := objectRaw(credits[0], "creditAmount"); has {
			creditAmount = rawInt32(amount)
		}
	}

	// 无 currentTier 表示尚未激活，onboardUser 回退处理。
	activated := hasCurrent && isJSONObjectOrString(currentTier)
	var projectID *string
	if project, ok := root["cloudaicompanionProject"]; activated && ok && isJSONString(project) {
		var id string
		_ = json.Unmarshal(project, &id)
		projectID = strPtr(id)
	}
	return CodeAssistProfile{ProjectID: projectID, RawTier: rawTier, Tier: MapRawTier(rawTier), CreditAmount: creditAmount}
}

// objectRaw 对齐 TryGetProperty + ValueKind == Object：raw 为对象时取其属性原文。
func objectRaw(raw json.RawMessage, key string) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if !isJSONObject(raw) || json.Unmarshal(raw, &obj) != nil {
		return nil, false
	}
	v, ok := obj[key]
	return v, ok
}

// objectString 对齐 TryGetProperty + ValueKind == String：对象属性为字符串时取值。
func objectString(raw json.RawMessage, key string) (string, bool) {
	v, ok := objectRaw(raw, key)
	if !ok || !isJSONString(v) {
		return "", false
	}
	var str string
	if json.Unmarshal(v, &str) != nil {
		return "", false
	}
	return str, true
}

// objectArray 对齐 TryGetProperty + ValueKind == Array。
func objectArray(raw json.RawMessage, key string) ([]json.RawMessage, bool) {
	v, ok := objectRaw(raw, key)
	if !ok {
		return nil, false
	}
	var arr []json.RawMessage
	if json.Unmarshal(v, &arr) != nil || !strings.HasPrefix(strings.TrimSpace(string(v)), "[") {
		return nil, false
	}
	return arr, true
}

func isJSONObject(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), "{")
}
func isJSONString(raw json.RawMessage) bool {
	return strings.HasPrefix(strings.TrimSpace(string(raw)), `"`)
}
func isJSONTrue(raw json.RawMessage) bool { return strings.TrimSpace(string(raw)) == "true" }

func isJSONObjectOrString(raw json.RawMessage) bool {
	trimmed := strings.TrimSpace(string(raw))
	return strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, `"`)
}

// rawInt32 对齐 TryGetInt32 / int.TryParse：数字或整数字符串 → int，其余 nil。
func rawInt32(raw json.RawMessage) *int {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return nil
		}
		if n, ok := mvcbind.ParseInt32(text); ok {
			return &n
		}
		return nil
	}
	var n int
	if json.Unmarshal(raw, &n) != nil {
		return nil
	}
	return &n
}

// MapRawTier 对齐 _map_raw_tier：未知取值按 pro 处理。
func MapRawTier(rawTier *string) *string {
	if rawTier == nil || strings.TrimSpace(*rawTier) == "" {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(*rawTier)) {
	case "g1-ultra-tier", "ws-ai-ultra-business-tier":
		return strPtr("ultra")
	case "g1-pro-tier", "helium-tier", "standard-tier":
		return strPtr("pro")
	case "free-tier":
		return strPtr("free")
	}
	return strPtr("pro")
}

func (c *OAuthClient) tryOnboardUser(ctx context.Context, accountKind, accessToken string) *string {
	// 先取默认 tier（对齐 gcli2api _get_onboard_tier）。
	loadBody := `{"metadata":{"ideType":"ANTIGRAVITY","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}}`
	tierID := "LEGACY"
	resp, err := c.postInternal(ctx, accountKind, accessToken, "v1internal:loadCodeAssist", loadBody)
	if err != nil {
		return nil
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var root map[string]json.RawMessage
		if json.NewDecoder(resp.Body).Decode(&root) == nil {
			if tiers, ok := root["allowedTiers"]; ok {
				var arr []json.RawMessage
				if json.Unmarshal(tiers, &arr) == nil {
					for _, tier := range arr {
						if isDefault, has := objectRaw(tier, "isDefault"); has && isJSONTrue(isDefault) {
							if id, ok := objectString(tier, "id"); ok {
								tierID = id
								break
							}
						}
					}
				}
			}
		}
	}
	_ = resp.Body.Close()

	onboardBody := `{"tierId":` + mustJSONString(tierID) +
		`,"metadata":{"ideType":"ANTIGRAVITY","platform":"PLATFORM_UNSPECIFIED","pluginType":"GEMINI"}}`
	// 长时间运行操作轮询（对齐 gcli2api：5 次 × 2 秒）。
	for attempt := 0; attempt < 5; attempt++ {
		resp, err := c.postInternal(ctx, accountKind, accessToken, "v1internal:onboardUser", onboardBody)
		if err != nil {
			return nil
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			_ = resp.Body.Close()
			return nil
		}
		var root map[string]json.RawMessage
		decodeErr := json.NewDecoder(resp.Body).Decode(&root)
		_ = resp.Body.Close()
		if decodeErr != nil || root == nil {
			return nil
		}
		if done, ok := root["done"]; !ok || !isJSONTrue(done) {
			if c.Sleep != nil {
				if err := c.Sleep(c.OnboardPollDelay); err != nil {
					return nil
				}
			}
			continue
		}
		if response, ok := root["response"]; ok {
			if project, has := objectRaw(response, "cloudaicompanionProject"); has {
				switch {
				case isJSONString(project):
					var id string
					if json.Unmarshal(project, &id) == nil {
						return strPtr(id)
					}
				case isJSONObject(project):
					if id, ok := objectString(project, "id"); ok {
						return strPtr(id)
					}
				}
			}
		}
		return nil
	}
	return nil
}

func mustJSONString(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

// postInternal 内部端点 POST：Bearer + Antigravity 客户端特征头，响应按需透明 gzip 解压。
func (c *OAuthClient) postInternal(ctx context.Context, accountKind, accessToken, method, body string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, BaseURL()+"/"+method, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if c.Headers != nil {
		if err := c.Headers.Apply(req); err != nil {
			return nil, err
		}
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	return DecodeResponse(resp), nil
}

func strPtr(s string) *string { return &s }
