package kimi

// Kimi OAuth 协议客户端（对齐 .NET KimiOAuthClient；流程与 reference-projects/CLIProxyAPI 的 kimi.go 对齐）：
// RFC 8628 设备码授权 + 轮询令牌交换 + refresh_token 刷新。

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"strings"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// TokenSet 令牌集合。
type TokenSet struct {
	AccessToken  string
	RefreshToken string
	TokenType    string
	ExpiresIn    float64
	Scope        *string
	ExpiresAt    *time.Time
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
	DeviceID                string
}

// OAuthClient Kimi OAuth 协议客户端。
type OAuthClient struct {
	HTTP *http.Client
	// Logger 桩（nil = 不记）。
	Logger interface {
		Warn(msg string, args ...any)
	}
	// Now 时钟（nil = time.Now）。
	Now func() time.Time
	// HostName X-Msh-Device-Name（生产取 Environment.MachineName；测试可注入）。
	HostName string
	// DeviceModel X-Msh-Device-Model（生产按 OS 推导；测试可注入）。
	DeviceModel string
}

// NewOAuthClient 创建客户端（nil = http.DefaultClient）。
func NewOAuthClient(httpClient *http.Client) *OAuthClient {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &OAuthClient{HTTP: httpClient, HostName: hostName(), DeviceModel: deviceModel()}
}

// WithTransport 基于现有配置派生绑定指定传输层的轻量副本（不修改共享客户端）。
func (c *OAuthClient) WithTransport(rt http.RoundTripper) *OAuthClient {
	timeout := 30 * time.Second
	var logger interface{ Warn(msg string, args ...any) }
	var nowFn func() time.Time
	host, model := hostName(), deviceModel()
	if c != nil {
		if c.HTTP != nil && c.HTTP.Timeout > 0 {
			timeout = c.HTTP.Timeout
		}
		logger = c.Logger
		nowFn = c.Now
		if c.HostName != "" {
			host = c.HostName
		}
		if c.DeviceModel != "" {
			model = c.DeviceModel
		}
	}
	return &OAuthClient{
		HTTP:        &http.Client{Transport: rt, Timeout: timeout},
		Logger:      logger,
		Now:         nowFn,
		HostName:    host,
		DeviceModel: model,
	}
}

func hostName() string {
	h, err := os.Hostname()
	if err != nil {
		return ""
	}
	return h
}

// deviceModel 对齐 GetDeviceModel：Windows/macOS/Linux + 进程架构。
func deviceModel() string {
	switch runtime.GOOS {
	case "windows":
		return "Windows " + runtime.GOARCH
	case "darwin":
		return "macOS " + runtime.GOARCH
	case "linux":
		return "Linux " + runtime.GOARCH
	}
	return runtime.GOOS + " " + runtime.GOARCH
}

func (c *OAuthClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// applyCommonHeaders 对齐 ApplyCommonHeaders：X-Msh-* 五头（DeviceId 空白时取新 Guid）。
func (c *OAuthClient) applyCommonHeaders(request *http.Request, deviceID string) string {
	resolved := strings.TrimSpace(deviceID)
	if resolved == "" {
		resolved = newDeviceGUID()
	}
	request.Header.Set("X-Msh-Platform", "CLIProxyAPI")
	request.Header.Set("X-Msh-Version", ClientVersion)
	request.Header.Set("X-Msh-Device-Name", c.HostName)
	request.Header.Set("X-Msh-Device-Model", c.DeviceModel)
	request.Header.Set("X-Msh-Device-Id", resolved)
	return resolved
}

// newDeviceGUID D 格式 Guid v4。
func newDeviceGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, 36)
	seg := func(bs ...byte) {
		for _, x := range bs {
			out = append(out, hexd[x>>4], hexd[x&0x0f])
		}
	}
	seg(b[3], b[2], b[1], b[0])
	out = append(out, '-')
	seg(b[5], b[4])
	out = append(out, '-')
	seg(b[7], b[6])
	out = append(out, '-')
	seg(b[8], b[9])
	out = append(out, '-')
	seg(b[10], b[11], b[12], b[13], b[14], b[15])
	return string(out)
}

// StartDeviceFlow 发起设备码授权。
func (c *OAuthClient) StartDeviceFlow(ctx context.Context, deviceID string) (DeviceCodeResponse, error) {
	resolvedDeviceID := strings.TrimSpace(deviceID)
	if resolvedDeviceID == "" {
		resolvedDeviceID = newDeviceGUID()
	}
	form := url.Values{"client_id": {ClientID}}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, deviceAuthURL, strings.NewReader(form.Encode()))
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.applyCommonHeaders(request, resolvedDeviceID)
	body, status, err := c.do(request)
	if err != nil {
		return DeviceCodeResponse{}, err
	}
	if status < 200 || status >= 300 {
		if c.Logger != nil {
			c.Logger.Warn("Kimi device code request failed", "status", status, "body", body)
		}
		return DeviceCodeResponse{}, fmt.Errorf("Kimi 设备授权请求失败 (%d)：%s", status, body)
	}
	var root struct {
		DeviceCode              *string `json:"device_code"`
		UserCode                *string `json:"user_code"`
		VerificationURI         *string `json:"verification_uri"`
		VerificationURIComplete *string `json:"verification_uri_complete"`
		ExpiresIn               *int    `json:"expires_in"`
		Interval                *int    `json:"interval"`
	}
	if err := json.Unmarshal(body, &root); err != nil {
		return DeviceCodeResponse{}, err
	}
	deviceCode := deref(root.DeviceCode)
	userCode := deref(root.UserCode)
	verificationURI := deref(root.VerificationURI)
	verificationURIComplete := deref(root.VerificationURIComplete)
	expiresIn, interval := 300, 5
	if root.ExpiresIn != nil {
		expiresIn = *root.ExpiresIn
	}
	if root.Interval != nil {
		interval = *root.Interval
	}
	if strings.TrimSpace(verificationURIComplete) == "" && strings.TrimSpace(verificationURI) != "" && strings.TrimSpace(userCode) != "" {
		verificationURIComplete = verificationURI + "?user_code=" + url.QueryEscape(userCode)
	}
	return DeviceCodeResponse{DeviceCode: deviceCode, UserCode: userCode, VerificationURI: verificationURI,
		VerificationURIComplete: verificationURIComplete, ExpiresIn: expiresIn, Interval: interval, DeviceID: resolvedDeviceID}, nil
}

// ExchangeDeviceCode 用设备码交换令牌（轮询一次；authorization_pending / slow_down 以标志位返回）。
func (c *OAuthClient) ExchangeDeviceCode(ctx context.Context, deviceCode, deviceID string) (ExchangeResult, error) {
	if strings.TrimSpace(deviceCode) == "" {
		return ExchangeResult{}, errors.New("deviceCode 不能为空")
	}
	form := url.Values{
		"client_id":   {ClientID},
		"device_code": {strings.TrimSpace(deviceCode)},
		"grant_type":  {"urn:ietf:params:oauth:grant-type:device_code"},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return ExchangeResult{}, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.applyCommonHeaders(request, deviceID)
	body, _, err := c.do(request)
	if err != nil {
		return ExchangeResult{}, err
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return ExchangeResult{}, err
	}
	if errText, ok := stringField(root, "error"); ok && strings.TrimSpace(errText) != "" {
		result := ExchangeResult{Error: strPtr(errText)}
		if desc, ok := stringField(root, "error_description"); ok {
			result.ErrorDescription = strPtr(desc)
		}
		switch strings.ToLower(errText) {
		case "authorization_pending":
			result.IsPending = true
		case "slow_down":
			result.IsSlowDown = true
		}
		return result, nil
	}
	accessToken, _ := stringField(root, "access_token")
	if strings.TrimSpace(accessToken) == "" {
		return ExchangeResult{Error: strPtr("empty_access_token"),
			ErrorDescription: strPtr("Kimi 响应中未包含有效的 access_token")}, nil
	}
	return ExchangeResult{IsSuccess: true, TokenSet: parseTokenSet(root, accessToken, c.now())}, nil
}

// RefreshToken 用 refresh_token 刷新（按 refresh_token single-flight）。
func (c *OAuthClient) RefreshToken(ctx context.Context, refreshToken, deviceID string) (*TokenSet, error) {
	release, err := refreshLocks.Acquire(ctx, refreshToken)
	if err != nil {
		return nil, err
	}
	defer release()
	form := url.Values{
		"client_id":     {ClientID},
		"grant_type":    {"refresh_token"},
		"refresh_token": {refreshToken},
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	c.applyCommonHeaders(request, deviceID)
	body, status, err := c.do(request)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		// 消息含响应体（对齐 .NET）；确定性凭据拒绝 → RefreshRefusedError，其余 → TokenEndpointError。
		message := fmt.Sprintf("Kimi 刷新 Token 失败 (%d)：%s", status, string(body))
		if oauthcore.IsCredentialRejection(status, string(body)) {
			return nil, &oauthcore.RefreshRefusedError{StatusCode: status, Reason: message}
		}
		return nil, &TokenEndpointError{StatusCode: status, Message: message}
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal(body, &root); err != nil {
		return nil, err
	}
	accessToken, _ := stringField(root, "access_token")
	if strings.TrimSpace(accessToken) == "" {
		return nil, &TokenEndpointError{StatusCode: status, Message: "Kimi 刷新响应中未包含有效的 access_token"}
	}
	set := parseTokenSet(root, accessToken, c.now())
	if strings.TrimSpace(set.RefreshToken) == "" {
		// 上游可能不回传新 refresh_token，此时保留旧值。
		set.RefreshToken = strings.TrimSpace(refreshToken)
	}
	return set, nil
}

// TokenEndpointError token 端点业务失败（对齐 InvalidOperationException；消息不含上游原文）。
type TokenEndpointError struct {
	StatusCode int
	Message    string
}

func (e *TokenEndpointError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return fmt.Sprintf("Kimi token endpoint returned %d", e.StatusCode)
}

// refreshLocks 按 refresh_token 的 single-flight 锁。
var refreshLocks = &oauthcore.KeyedLock{}

// parseTokenSet 对齐解析规则：缺省 token_type=bearer、expires_in 缺省 0（>0 才有 ExpiresAt）。
func parseTokenSet(root map[string]json.RawMessage, accessToken string, now time.Time) *TokenSet {
	set := &TokenSet{AccessToken: accessToken, TokenType: "bearer"}
	if refresh, ok := stringField(root, "refresh_token"); ok {
		set.RefreshToken = refresh
	}
	if tt, ok := stringField(root, "token_type"); ok && strings.TrimSpace(tt) != "" {
		set.TokenType = tt
	}
	if scope, ok := stringField(root, "scope"); ok {
		set.Scope = strPtr(scope)
	}
	if raw, ok := root["expires_in"]; ok {
		var number float64
		if json.Unmarshal(raw, &number) == nil {
			set.ExpiresIn = number
		}
	}
	if set.ExpiresIn > 0 {
		at := now.Add(time.Duration(set.ExpiresIn * float64(time.Second)))
		set.ExpiresAt = &at
	}
	return set
}

func (c *OAuthClient) do(request *http.Request) ([]byte, int, error) {
	client := c.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(request)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

func stringField(source map[string]json.RawMessage, field string) (string, bool) {
	raw, ok := source[field]
	if !ok || !strings.HasPrefix(strings.TrimSpace(string(raw)), `"`) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func strPtr(s string) *string { return &s }
