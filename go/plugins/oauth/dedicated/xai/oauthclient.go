package xai

// xAI OAuth 协议客户端（对齐 .NET XaiOAuthClient）：OIDC discovery（端点校验 https://auth.x.ai:443）、
// RFC 8628 设备码授权 + 轮询交换、refresh_token 刷新（凭据拒绝 → XaiRefreshTokenInvalid）、
// id_token / access_token 的 JWT claims 提取身份（sub / email）。

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// TokenSet 令牌集合。
type TokenSet struct {
	AccessToken    string
	RefreshToken   string
	TokenType      string
	Scope          *string
	ExpiresAt      *time.Time
	ExternalUserID *string
	Email          *string
}

// ExchangeResult 设备码轮询的令牌交换结果。
type ExchangeResult struct {
	IsSuccess        bool
	IsPending        bool
	IsSlowDown       bool
	Error            *string
	ErrorDescription *string
	TokenSet         *TokenSet
}

// DeviceCodeResponse 设备授权码响应。
type DeviceCodeResponse struct {
	DeviceCode              string
	UserCode                string
	VerificationURI         string
	VerificationURIComplete string
	ExpiresIn               int
	Interval                int
}

// XaiRefreshTokenInvalid xAI refresh_token 已失效（对齐 XaiRefreshTokenInvalidException）。
var XaiRefreshTokenInvalid = errors.New("xAI refresh_token 已失效，请重新登录")

// OAuthClient xAI OAuth 协议客户端。
type OAuthClient struct {
	HTTP *http.Client
	// Logger 桩（nil = 不记）。
	Logger interface {
		Warn(msg string, args ...any)
	}
	Now func() time.Time

	mu         sync.Mutex
	discovered *DiscoveryDocument
}

// NewOAuthClient 创建客户端（nil = http.DefaultClient）。
func NewOAuthClient(httpClient *http.Client) *OAuthClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &OAuthClient{HTTP: httpClient}
}

// WithTransport 基于现有配置派生绑定指定传输层的轻量副本（不修改共享客户端）。
func (c *OAuthClient) WithTransport(rt http.RoundTripper) *OAuthClient {
	timeout := 30 * time.Second
	var logger interface{ Warn(msg string, args ...any) }
	var nowFn func() time.Time
	var disc *DiscoveryDocument
	if c != nil {
		if c.HTTP != nil && c.HTTP.Timeout > 0 {
			timeout = c.HTTP.Timeout
		}
		logger = c.Logger
		nowFn = c.Now
		c.mu.Lock()
		if c.discovered != nil {
			copied := *c.discovered
			disc = &copied
		}
		c.mu.Unlock()
	}
	return &OAuthClient{
		HTTP:       &http.Client{Transport: rt, Timeout: timeout},
		Logger:     logger,
		Now:        nowFn,
		discovered: disc,
	}
}

func (c *OAuthClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// DiscoverEndpoints OIDC discovery（单飞缓存；端点必须 https://auth.x.ai:443）。
func (c *OAuthClient) DiscoverEndpoints(ctx context.Context) (DiscoveryDocument, error) {
	c.mu.Lock()
	cached := c.discovered
	c.mu.Unlock()
	if cached != nil {
		return *cached, nil
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, DiscoveryURL, nil)
	if err != nil {
		return DiscoveryDocument{}, err
	}
	request.Header.Set("User-Agent", OAuthUserAgent)
	status, body, err := c.do(request)
	if err != nil {
		return DiscoveryDocument{}, err
	}
	if status < 200 || status >= 300 {
		return DiscoveryDocument{}, fmt.Errorf("xAI OIDC Discovery 请求失败 (%d)", status)
	}
	var root struct {
		DeviceAuthorizationEndpoint string `json:"device_authorization_endpoint"`
		TokenEndpoint               string `json:"token_endpoint"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return DiscoveryDocument{}, err
	}
	if !ValidateXaiEndpoint(root.DeviceAuthorizationEndpoint) || !ValidateXaiEndpoint(root.TokenEndpoint) {
		return DiscoveryDocument{}, errors.New("xAI 认证端点 URL 无效（须为 https://auth.x.ai:443）")
	}
	document := DiscoveryDocument{DeviceAuthorizationEndpoint: root.DeviceAuthorizationEndpoint, TokenEndpoint: root.TokenEndpoint}
	c.mu.Lock()
	c.discovered = &document
	c.mu.Unlock()
	return document, nil
}

// StartDeviceFlow 发起设备码授权。
func (c *OAuthClient) StartDeviceFlow(ctx context.Context) (DeviceCodeResponse, error) {
	endpoints, err := c.DiscoverEndpoints(ctx)
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	form := url.Values{"client_id": {ClientID}, "scope": {Scope}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.DeviceAuthorizationEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", OAuthUserAgent)
	status, body, err := c.do(request)
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	if status < 200 || status >= 300 {
		if c.Logger != nil {
			c.Logger.Warn("xAI device code request failed", "status", status, "body", string(body))
		}
		return DeviceCodeResponse{}, fmt.Errorf("xAI 设备授权请求失败 (%d)：%s", status, describeError(body))
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return DeviceCodeResponse{}, err
	}
	deviceCode := rawString(root, "device_code")
	userCode := rawString(root, "user_code")
	verificationURI := rawString(root, "verification_uri")
	complete := rawString(root, "verification_uri_complete")
	if strings.TrimSpace(complete) == "" {
		// 完整链接优先（已带 user_code，用户点击即填）；缺失时手工拼接。
		complete = verificationURI + "?user_code=" + url.QueryEscape(userCode)
	}
	return DeviceCodeResponse{
		DeviceCode: deviceCode, UserCode: userCode, VerificationURI: verificationURI, VerificationURIComplete: complete,
		ExpiresIn: rawIntOr(root, "expires_in", 600), Interval: rawIntOr(root, "interval", 5),
	}, nil
}

// ExchangeDeviceCode 用设备码交换令牌（轮询一次）。
func (c *OAuthClient) ExchangeDeviceCode(ctx context.Context, deviceCode string) (ExchangeResult, error) {
	if strings.TrimSpace(deviceCode) == "" {
		return ExchangeResult{}, errors.New("deviceCode 不能为空")
	}
	endpoints, err := c.DiscoverEndpoints(ctx)
	if err != nil {
		return ExchangeResult{}, err
	}
	form := url.Values{
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
		"client_id":   {ClientID},
		"device_code": {strings.TrimSpace(deviceCode)},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return ExchangeResult{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", OAuthUserAgent)
	status, body, err := c.do(request)
	if err != nil {
		return ExchangeResult{}, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return ExchangeResult{}, err
	}
	// OAuth 错误以 application/json 的 error 字段返回（authorization_pending 等）。
	if errText, ok := rawStringOK(root, "error"); ok && errText != "" {
		var descPtr *string
		if desc, ok := rawStringOK(root, "error_description"); ok {
			descPtr = strPtr(desc)
		}
		switch strings.ToLower(errText) {
		case "authorization_pending":
			return ExchangeResult{IsPending: true, Error: strPtr(errText), ErrorDescription: descPtr}, nil
		case "slow_down":
			return ExchangeResult{IsSlowDown: true, Error: strPtr(errText), ErrorDescription: descPtr}, nil
		}
		if descPtr == nil {
			descPtr = strPtr("授权失败或已过期")
		}
		return ExchangeResult{Error: strPtr(errText), ErrorDescription: descPtr}, nil
	}
	if status < 200 || status >= 300 {
		return ExchangeResult{Error: strPtr("http_error"),
			ErrorDescription: strPtr(fmt.Sprintf("xAI Token 请求失败 (%d)", status))}, nil
	}
	tokenSet := parseTokenSet(root, c.now())
	if tokenSet == nil {
		return ExchangeResult{Error: strPtr("empty_access_token"),
			ErrorDescription: strPtr("xAI 响应中未包含有效的 access_token")}, nil
	}
	return ExchangeResult{IsSuccess: true, TokenSet: tokenSet}, nil
}

// RefreshToken 用 refresh_token 刷新；凭据拒绝 / invalid_grant / invalid_token → XaiRefreshTokenInvalid。
func (c *OAuthClient) RefreshToken(ctx context.Context, refreshToken string) (*TokenSet, error) {
	if strings.TrimSpace(refreshToken) == "" {
		return nil, errors.New("refreshToken 不能为空")
	}
	endpoints, err := c.DiscoverEndpoints(ctx)
	if err != nil {
		return nil, err
	}
	release, err := refreshLocks.Acquire(ctx, strings.TrimSpace(refreshToken))
	if err != nil {
		return nil, err
	}
	defer release()
	form := url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {ClientID},
		"refresh_token": {strings.TrimSpace(refreshToken)},
		"scope":         {Scope},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoints.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	request.Header.Set("User-Agent", OAuthUserAgent)
	status, body, err := c.do(request)
	if err != nil {
		return nil, err
	}
	// Only an explicit OAuth credential rejection proves the refresh token invalid.
	if oauthcore.IsCredentialRejection(status, string(body)) {
		return nil, XaiRefreshTokenInvalid
	}
	if status < 200 || status >= 300 {
		return nil, fmt.Errorf("xAI 刷新 Token 失败 (%d)：%s", status, describeError(body))
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	if errText, ok := rawStringOK(root, "error"); ok && errText != "" {
		if strings.EqualFold(errText, "invalid_grant") || strings.EqualFold(errText, "invalid_token") {
			return nil, XaiRefreshTokenInvalid
		}
		return nil, fmt.Errorf("xAI 刷新 Token 失败 (%d)：%s", status, errText)
	}
	tokenSet := parseTokenSet(root, c.now())
	if tokenSet == nil {
		return nil, errors.New("xAI 刷新响应中未包含有效的 access_token")
	}
	return tokenSet, nil
}

// refreshLocks 按 refresh_token 的 single-flight 锁。
var refreshLocks = &oauthcore.KeyedLock{}

// parseTokenSet 对齐 ParseTokenSet：access_token 缺失 → nil；ExpiresAt 仅 expires_in > 0 时设置；
// 身份优先 id_token claims，回退 access_token claims（sub / email|preferred_username|name）。
func parseTokenSet(root map[string]json.RawMessage, now time.Time) *TokenSet {
	accessToken := rawString(root, "access_token")
	if strings.TrimSpace(accessToken) == "" {
		return nil
	}
	set := &TokenSet{AccessToken: accessToken, TokenType: "bearer"}
	if refresh, ok := rawStringOK(root, "refresh_token"); ok {
		set.RefreshToken = refresh
	}
	if tt, ok := rawStringOK(root, "token_type"); ok && tt != "" {
		set.TokenType = tt
	}
	if scope, ok := rawStringOK(root, "scope"); ok {
		set.Scope = strPtr(scope)
	}
	expiresIn := rawIntOr(root, "expires_in", 0)
	if expiresIn > 0 {
		at := now.Add(time.Duration(expiresIn) * time.Second)
		set.ExpiresAt = &at
	}
	idToken, hasID := rawStringOK(root, "id_token")
	claims := (*jwtClaims)(nil)
	if hasID {
		claims = parseJWTClaims(idToken)
	}
	if claims == nil {
		claims = parseJWTClaims(accessToken)
	}
	if claims != nil && strings.TrimSpace(claims.sub) != "" {
		set.ExternalUserID = strPtr(strings.TrimSpace(claims.sub))
		set.Email = claims.email
	}
	return set
}

type jwtClaims struct {
	sub   string
	email *string
}

// parseJWTClaims JWT payload 解码（只解码不验签——token 来自 auth.x.ai 的 TLS 通道）。
func parseJWTClaims(token string) *jwtClaims {
	parts := strings.Split(token, ".")
	if len(parts) < 2 {
		return nil
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		// .NET 用标准 Base64 + 补齐；兼容两种。
		payload, err = base64.StdEncoding.DecodeString(padBase64(strings.NewReplacer("-", "+", "_", "/").Replace(parts[1])))
		if err != nil {
			return nil
		}
	}
	var root map[string]json.RawMessage
	if json.Unmarshal(payload, &root) != nil || root == nil {
		return nil
	}
	sub, _ := rawStringOK(root, "sub")
	if strings.TrimSpace(sub) == "" {
		return nil
	}
	claims := &jwtClaims{sub: sub}
	for _, name := range []string{"email", "preferred_username", "name"} {
		if value, ok := rawStringOK(root, name); ok && strings.TrimSpace(value) != "" {
			claims.email = strPtr(value)
			break
		}
	}
	return claims
}

func padBase64(s string) string {
	switch len(s) % 4 {
	case 2:
		return s + "=="
	case 3:
		return s + "="
	}
	return s
}

// describeError 错误响应摘要：JSON error 字段优先，否则截断原文。
func describeError(body []byte) string {
	var root map[string]json.RawMessage
	if json.Unmarshal(body, &root) == nil {
		if errText, ok := rawStringOK(root, "error"); ok && errText != "" {
			if desc, ok := rawStringOK(root, "error_description"); ok {
				return errText + ": " + desc
			}
			return errText
		}
	}
	text := string(body)
	if len(text) > 200 {
		text = text[:200]
	}
	return text
}

func (c *OAuthClient) do(request *http.Request) (int, []byte, error) {
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, body, nil
}

func rawString(root map[string]json.RawMessage, field string) string {
	value, _ := rawStringOK(root, field)
	return value
}

func rawStringOK(root map[string]json.RawMessage, field string) (string, bool) {
	raw, ok := root[field]
	if !ok || !strings.HasPrefix(strings.TrimSpace(string(raw)), `"`) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func rawIntOr(root map[string]json.RawMessage, field string, def int) int {
	raw, ok := root[field]
	if !ok {
		return def
	}
	var number int
	if json.Unmarshal(raw, &number) != nil {
		return def
	}
	return number
}

func strPtr(s string) *string { return &s }
