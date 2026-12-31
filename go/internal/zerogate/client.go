package zerogate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OIDCTokenResponse ZeroGate /oauth2/token 响应体。
type OIDCTokenResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token,omitempty"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	IDToken      string `json:"id_token"`
	Scope        string `json:"scope"`
}

// ConnectionTestResult 管理后台“测试连接”返回结果。
type ConnectionTestResult struct {
	Reachable          bool     `json:"reachable"`
	Issuer             string   `json:"issuer"`
	AuthorizationURL   string   `json:"authorizationEndpoint,omitempty"`
	TokenURL           string   `json:"tokenEndpoint,omitempty"`
	JWKSKeyCount       int      `json:"jwksKeyCount"`
	CredentialsChecked bool     `json:"credentialsChecked"`
	CredentialsValid   bool     `json:"credentialsValid"`
	ScopesSupported    []string `json:"scopesSupported,omitempty"`
	Message            string   `json:"message"`
}

// ApprovalCreateRequest 调用 ZeroGate POST /api/v1/approvals 请求体。
type ApprovalCreateRequest struct {
	ActionTitle    string `json:"actionTitle"`
	ActionDetail   string `json:"actionDetail"`
	RiskLevel      string `json:"riskLevel"`
	SourceIP       string `json:"sourceIp"`
	Actor          string `json:"actor"`
	TargetResource string `json:"targetResource"`
	SessionID      string `json:"sessionId,omitempty"`
	TTLSeconds     int    `json:"ttlSeconds"`
	Channel        string `json:"channel"`
}

// ApprovalCreateResponse ZeroGate 创建审批单响应（兼容 v2.8+ 高权缓存直通）。
type ApprovalCreateResponse struct {
	TicketID                string   `json:"ticketId"`
	Status                  string   `json:"status"`
	ChannelsSent            []string `json:"channelsSent"`
	ApprovePageURL          string   `json:"approvePageUrl"`
	ChallengeCode           string   `json:"challengeCode,omitempty"`
	RequireBiometric        bool     `json:"requireBiometric"`
	ExpiresAt               string   `json:"expiresAt,omitempty"`
	ExpiresIn               int      `json:"expiresIn"`
	ApprovalJWT             string   `json:"approvalJwt,omitempty"`
	AutoApproved            bool     `json:"autoApproved,omitempty"`
	ElevationCached         bool     `json:"elevationCached,omitempty"`
	ElevationExpiresAt      string   `json:"elevationExpiresAt,omitempty"`
	ElevationParentTicketID string   `json:"elevationParentTicketId,omitempty"`
}

// ApprovalStatusResponse ZeroGate 查询/长轮询审批单响应。
type ApprovalStatusResponse struct {
	TicketID         string   `json:"ticketId"`
	AppID            string   `json:"appId,omitempty"`
	AppName          string   `json:"appName,omitempty"`
	ActionTitle      string   `json:"actionTitle,omitempty"`
	RiskLevel        string   `json:"riskLevel,omitempty"`
	Status           string   `json:"status"`
	DecidedBy        string   `json:"decidedBy,omitempty"`
	DecidedVia       string   `json:"decidedVia,omitempty"`
	ChannelsSent     []string `json:"channelsSent,omitempty"`
	ChallengeCode    string   `json:"challengeCode,omitempty"`
	RequireBiometric bool     `json:"requireBiometric"`
	RemainingSeconds int      `json:"remainingSeconds"`
	ApprovalJWT      string   `json:"approvalJwt,omitempty"`
}

// BuildAuthorizeURL 构造标准 OIDC 1.0 Authorization Code + PKCE S256 授权跳转地址。
func (m *Manager) BuildAuthorizeURL(redirectURI, state, nonce, codeChallenge string) (string, error) {
	snap := m.Snapshot()
	if !snap.IsOIDCActive() {
		return "", errors.New("ZeroGate OIDC 登录未启用或配置不完整")
	}
	u, err := url.Parse(snap.IssuerURL + "/oauth2/authorize")
	if err != nil {
		return "", err
	}
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", snap.ClientID)
	q.Set("redirect_uri", redirectURI)
	q.Set("scope", snap.OIDCScopes)
	q.Set("state", state)
	q.Set("nonce", nonce)
	q.Set("code_challenge", codeChallenge)
	q.Set("code_challenge_method", "S256")
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// ExchangeCodeAndVerify 后端向 ZeroGate /oauth2/token 换取令牌并校验 RS256 ID Token + 分组权限。
func (m *Manager) ExchangeCodeAndVerify(ctx context.Context, code, redirectURI, codeVerifier, expectedNonce string) (*IDTokenClaims, error) {
	snap := m.Snapshot()
	if !snap.IsOIDCActive() {
		return nil, errors.New("ZeroGate OIDC 登录未启用或配置不完整")
	}
	form := url.Values{}
	form.Set("grant_type", "authorization_code")
	form.Set("code", code)
	form.Set("redirect_uri", redirectURI)
	form.Set("code_verifier", codeVerifier)

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.IssuerURL+"/oauth2/token", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	req.SetBasicAuth(snap.ClientID, snap.ClientSecret)

	resp, err := m.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("连接 ZeroGate 换取令牌失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, fmt.Errorf("读取 ZeroGate 令牌响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ZeroGate 令牌换取失败 (%d): %s", resp.StatusCode, extractRemoteError(body))
	}

	var tok OIDCTokenResponse
	if err := json.Unmarshal(body, &tok); err != nil {
		return nil, fmt.Errorf("解析 ZeroGate 令牌响应失败: %w", err)
	}

	claims, err := m.jwks.VerifyIDToken(ctx, snap.IssuerURL, tok.IDToken, snap.ClientID, expectedNonce)
	if err != nil {
		return nil, err
	}
	if !GroupAllowed(snap.AllowedGroups, claims.Groups) {
		return nil, errors.New("当前 ZeroGate 账号不在允许访问 AI-Tool 的分组白名单中")
	}
	return claims, nil
}

// TestConnection 探测 ZeroGate Discovery、JWKS 公钥，并在提供凭证时无副作用验证 Client ID / Secret。
func (m *Manager) TestConnection(ctx context.Context, issuerURL, clientID, clientSecret string) (*ConnectionTestResult, error) {
	snap := m.Snapshot()
	iss := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	if iss == "" {
		iss = snap.IssuerURL
	}
	if err := validateHTTPURL(iss, "ZeroGate 地址"); err != nil || iss == "" {
		return nil, errors.New("请填写有效的 ZeroGate 地址（例如 https://auth.example.com）")
	}
	cid := strings.TrimSpace(clientID)
	if cid == "" {
		cid = snap.ClientID
	}
	csec := strings.TrimSpace(clientSecret)
	if csec == "" {
		csec = snap.ClientSecret
	}

	// 1. 拉取 OIDC Discovery
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, iss+"/.well-known/openid-configuration", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := m.client().Do(req)
	if err != nil {
		return nil, fmt.Errorf("无法访问 ZeroGate Discovery: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if err != nil {
		return nil, fmt.Errorf("读取 Discovery 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("Discovery 接口返回异常状态码 %d: %s", resp.StatusCode, extractRemoteError(body))
	}
	var disc struct {
		Issuer                string   `json:"issuer"`
		AuthorizationEndpoint string   `json:"authorization_endpoint"`
		TokenEndpoint         string   `json:"token_endpoint"`
		IntrospectEndpoint    string   `json:"introspection_endpoint"`
		ScopesSupported       []string `json:"scopes_supported"`
	}
	if err := json.Unmarshal(body, &disc); err != nil || disc.AuthorizationEndpoint == "" || disc.TokenEndpoint == "" {
		return nil, errors.New("Discovery 响应不是有效的 OIDC 元数据")
	}

	// 2. 拉取并校验 JWKS 公钥
	keys, err := m.jwks.FetchKeys(ctx, iss)
	if err != nil {
		return nil, err
	}

	res := &ConnectionTestResult{
		Reachable:        true,
		Issuer:           strings.TrimRight(disc.Issuer, "/"),
		AuthorizationURL: disc.AuthorizationEndpoint,
		TokenURL:         disc.TokenEndpoint,
		JWKSKeyCount:     len(keys),
		ScopesSupported:  disc.ScopesSupported,
		Message:          fmt.Sprintf("连通正常（已加载 %d 把 RS256 公钥）", len(keys)),
	}

	// 3. 若同时提供了 Client ID 与 Client Secret，通过无副作用的 /oauth2/introspect 校验凭证真伪
	if cid != "" && csec != "" {
		res.CredentialsChecked = true
		introspectURL := strings.TrimSpace(disc.IntrospectEndpoint)
		if introspectURL == "" {
			introspectURL = iss + "/oauth2/introspect"
		}
		form := url.Values{}
		form.Set("token", "aitool_connectivity_probe")
		ireq, ierr := http.NewRequestWithContext(ctx, http.MethodPost, introspectURL, strings.NewReader(form.Encode()))
		if ierr != nil {
			return res, nil
		}
		ireq.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		ireq.SetBasicAuth(cid, csec)
		iresp, ierr := m.client().Do(ireq)
		if ierr != nil {
			return nil, fmt.Errorf("凭证校验请求失败: %w", ierr)
		}
		ibody, _ := io.ReadAll(io.LimitReader(iresp.Body, 64<<10))
		_ = iresp.Body.Close()
		if iresp.StatusCode == http.StatusOK {
			res.CredentialsValid = true
			res.Message = fmt.Sprintf("连通与凭证校验通过（已加载 %d 把 RS256 公钥）", len(keys))
		} else if iresp.StatusCode == http.StatusUnauthorized || iresp.StatusCode == http.StatusForbidden {
			res.CredentialsValid = false
			res.Message = "ZeroGate 服务可达，但 Client ID 或 Client Secret 校验失败，请检查应用凭证"
		} else if iresp.StatusCode == http.StatusLocked {
			res.CredentialsValid = false
			res.Message = "ZeroGate 服务当前处于密封锁定态 (423)，请先在 ZeroGate 解封保险库"
		} else {
			res.CredentialsValid = false
			res.Message = fmt.Sprintf("凭证校验返回 %d：%s", iresp.StatusCode, extractRemoteError(ibody))
		}
	}

	return res, nil
}

func (m *Manager) doApprovalJSON(ctx context.Context, timeout time.Duration, method, path string, reqBody any, out any) error {
	snap := m.Snapshot()
	if !snap.IsApprovalActive() {
		return errors.New("ZeroGate 高危审批未启用或配置不完整")
	}
	var bodyReader io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return err
		}
		bodyReader = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, snap.IssuerURL+path, bodyReader)
	if err != nil {
		return err
	}
	req.Header.Set("X-ZeroGate-Client-Id", snap.ClientID)
	req.Header.Set("Authorization", "Bearer "+snap.ClientSecret)
	req.Header.Set("Accept", "application/json")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	hc := m.client()
	if timeout > 0 && hc.Timeout > 0 && timeout > hc.Timeout {
		// 长轮询接口需要更长读取超时；浅拷贝 Transport 避免污染默认客户端。
		cp := *hc
		cp.Timeout = timeout
		hc = &cp
	}

	resp, err := hc.Do(req)
	if err != nil {
		return fmt.Errorf("调用 ZeroGate 审批接口失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return fmt.Errorf("读取 ZeroGate 审批响应失败: %w", err)
	}
	if resp.StatusCode == http.StatusLocked {
		return errors.New("ZeroGate 保险库当前处于密封锁定态，请先解封后再发起审批")
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return fmt.Errorf("ZeroGate 拒绝请求 (%d): %s", resp.StatusCode, extractRemoteError(raw))
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("ZeroGate 审批接口返回异常 (%d): %s", resp.StatusCode, extractRemoteError(raw))
	}
	if out != nil && len(bytes.TrimSpace(raw)) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return fmt.Errorf("解析 ZeroGate 审批响应失败: %w", err)
		}
	}
	return nil
}

// RevokeElevations 用户登出时主动通知 ZeroGate 作废本应用活跃的高权审批缓存（尽力而为，不阻塞登出）。
func (m *Manager) RevokeElevations(ctx context.Context) error {
	if !m.IsApprovalActive() {
		return nil
	}
	rctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	return m.doApprovalJSON(rctx, 3*time.Second, http.MethodPost, "/api/v1/approvals/elevations/revoke", nil, nil)
}

func extractRemoteError(body []byte) string {
	var m map[string]any
	if json.Unmarshal(body, &m) == nil {
		for _, k := range []string{"error_description", "error", "message"} {
			if s, ok := m[k].(string); ok && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	txt := strings.TrimSpace(string(body))
	if len(txt) > 200 {
		txt = txt[:200] + "..."
	}
	if txt == "" {
		return "未知错误"
	}
	return txt
}
