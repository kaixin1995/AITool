package zerogate

import (
	"context"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

const (
	jwksCacheTTL       = 10 * time.Minute
	jwksMinRefreshWait = 3 * time.Second
	jwtClockLeeway     = 30 * time.Second
)

// IDTokenClaims 验签后的 OIDC ID Token 核心声明。
type IDTokenClaims struct {
	Subject           string   `json:"sub"`
	Issuer            string   `json:"iss"`
	PreferredUsername string   `json:"preferred_username"`
	Name              string   `json:"name"`
	Email             string   `json:"email"`
	Nonce             string   `json:"nonce"`
	Groups            []string `json:"groups"`
	AMR               []string `json:"amr"`
}

// DisplayIdentity 返回用于 AI-Tool 会话和审批日志的人类可读标识。
func (c *IDTokenClaims) DisplayIdentity() string {
	for _, cand := range []string{c.PreferredUsername, c.Email, c.Name, c.Subject} {
		if t := strings.TrimSpace(cand); t != "" {
			return t
		}
	}
	return "admin"
}

// ApprovalClaims 验签后的 ZeroGate approvalJwt 核心声明。
type ApprovalClaims struct {
	TicketID   string
	Subject    string
	AppName    string
	Action     string
	Decision   string
	DecidedVia string
	ExpiresAt  time.Time
}

type jwksDocument struct {
	Keys []jwkItem `json:"keys"`
}

type jwkItem struct {
	Kty string `json:"kty"`
	Use string `json:"use"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	N   string `json:"n"`
	E   string `json:"e"`
}

// JWKSCache 内存 JWKS 公钥缓存（支持 ZeroGate 双 kid 平滑密钥轮换）。
type JWKSCache struct {
	mu           sync.Mutex
	httpClient   *http.Client
	issuer       string
	keys         map[string]*rsa.PublicKey
	fetchedAt    time.Time
	lastRefresh  time.Time
}

func NewJWKSCache(hc *http.Client) *JWKSCache {
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	return &JWKSCache{
		httpClient: hc,
		keys:       make(map[string]*rsa.PublicKey),
	}
}

func (c *JWKSCache) SetHTTPClient(hc *http.Client) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	c.httpClient = hc
	c.keys = make(map[string]*rsa.PublicKey)
	c.fetchedAt = time.Time{}
	c.lastRefresh = time.Time{}
}

func (c *JWKSCache) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.keys = make(map[string]*rsa.PublicKey)
	c.fetchedAt = time.Time{}
	c.lastRefresh = time.Time{}
}

// FetchKeys 拉取并解析目标 issuer 的 JWKS 公钥集合。
func (c *JWKSCache) FetchKeys(ctx context.Context, issuerURL string) (map[string]*rsa.PublicKey, error) {
	iss := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	if iss == "" {
		return nil, errors.New("ZeroGate Issuer URL 为空")
	}
	jwksURL := iss + "/.well-known/jwks.json"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, jwksURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")

	c.mu.Lock()
	hc := c.httpClient
	c.mu.Unlock()
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}

	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("拉取 ZeroGate JWKS 失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 512<<10))
	if err != nil {
		return nil, fmt.Errorf("读取 ZeroGate JWKS 响应失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("ZeroGate JWKS 返回异常状态码 %d", resp.StatusCode)
	}

	var doc jwksDocument
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("解析 ZeroGate JWKS 失败: %w", err)
	}
	parsed := make(map[string]*rsa.PublicKey, len(doc.Keys))
	for _, k := range doc.Keys {
		if !strings.EqualFold(k.Kty, "RSA") || k.N == "" || k.E == "" {
			continue
		}
		pub, perr := parseRSAPublicKey(k.N, k.E)
		if perr != nil {
			continue
		}
		kid := strings.TrimSpace(k.Kid)
		parsed[kid] = pub
	}
	if len(parsed) == 0 {
		return nil, errors.New("ZeroGate JWKS 未包含有效的 RSA 公钥")
	}

	now := time.Now()
	c.mu.Lock()
	c.issuer = iss
	c.keys = parsed
	c.fetchedAt = now
	c.lastRefresh = now
	c.mu.Unlock()
	return parsed, nil
}

func (c *JWKSCache) getKey(ctx context.Context, issuerURL, kid string) (*rsa.PublicKey, error) {
	iss := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	now := time.Now()

	c.mu.Lock()
	sameIssuer := c.issuer == iss
	fresh := sameIssuer && !c.fetchedAt.IsZero() && now.Sub(c.fetchedAt) < jwksCacheTTL
	if fresh {
		if pub, ok := lookupKeyLocked(c.keys, kid); ok {
			c.mu.Unlock()
			return pub, nil
		}
	}
	canForceRefresh := !sameIssuer || c.lastRefresh.IsZero() || now.Sub(c.lastRefresh) >= jwksMinRefreshWait
	if !canForceRefresh && sameIssuer && len(c.keys) > 0 {
		if pub, ok := lookupKeyLocked(c.keys, kid); ok {
			c.mu.Unlock()
			return pub, nil
		}
		c.mu.Unlock()
		return nil, fmt.Errorf("JWKS 中未找到匹配的签名密钥 kid=%q", kid)
	}
	c.mu.Unlock()

	keys, err := c.FetchKeys(ctx, iss)
	if err != nil {
		return nil, err
	}
	if pub, ok := lookupKeyLocked(keys, kid); ok {
		return pub, nil
	}
	return nil, fmt.Errorf("JWKS 中未找到匹配的签名密钥 kid=%q", kid)
}

func lookupKeyLocked(keys map[string]*rsa.PublicKey, kid string) (*rsa.PublicKey, bool) {
	kid = strings.TrimSpace(kid)
	if kid != "" {
		if pub, ok := keys[kid]; ok {
			return pub, true
		}
		return nil, false
	}
	if len(keys) == 1 {
		for _, pub := range keys {
			return pub, true
		}
	}
	if pub, ok := keys[""]; ok {
		return pub, true
	}
	return nil, false
}

func parseRSAPublicKey(nB64, eB64 string) (*rsa.PublicKey, error) {
	nb, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(nB64, "="))
	if err != nil {
		return nil, err
	}
	eb, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(eB64, "="))
	if err != nil {
		return nil, err
	}
	n := new(big.Int).SetBytes(nb)
	e := new(big.Int).SetBytes(eb)
	if n.BitLen() < 1024 || !e.IsInt64() || e.Int64() < 3 {
		return nil, errors.New("无效的 RSA JWK 参数")
	}
	return &rsa.PublicKey{N: n, E: int(e.Int64())}, nil
}

// VerifyIDToken 校验 OIDC RS256 ID Token 签名及 iss/aud/exp/nonce 声明。
func (c *JWKSCache) VerifyIDToken(ctx context.Context, issuerURL, rawToken, expectedClientID, expectedNonce string) (*IDTokenClaims, error) {
	iss := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	if rawToken == "" {
		return nil, errors.New("OIDC 响应未包含 id_token")
	}
	if expectedClientID == "" {
		return nil, errors.New("缺少 Client ID")
	}

	var mc jwt.MapClaims
	tok, err := jwt.ParseWithClaims(
		rawToken,
		&mc,
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodRS256 {
				return nil, fmt.Errorf("不支持的签名算法: %v", t.Header["alg"])
			}
			kid, _ := t.Header["kid"].(string)
			return c.getKey(ctx, iss, kid)
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithLeeway(jwtClockLeeway),
		jwt.WithExpirationRequired(),
		jwt.WithAudience(expectedClientID),
	)
	if err != nil || tok == nil || !tok.Valid {
		return nil, fmt.Errorf("ID Token 验签失败: %w", err)
	}

	gotIss := strings.TrimRight(claimString(mc, "iss"), "/")
	if gotIss != iss {
		return nil, fmt.Errorf("ID Token iss 不匹配（期望 %s，实际 %s）", iss, gotIss)
	}
	gotNonce := claimString(mc, "nonce")
	if expectedNonce != "" && !constantTimeEqual(gotNonce, expectedNonce) {
		return nil, errors.New("ID Token nonce 校验失败")
	}
	sub := claimString(mc, "sub")
	if sub == "" {
		return nil, errors.New("ID Token 缺少 sub 声明")
	}

	return &IDTokenClaims{
		Subject:           sub,
		Issuer:            gotIss,
		PreferredUsername: claimString(mc, "preferred_username"),
		Name:              claimString(mc, "name"),
		Email:             claimString(mc, "email"),
		Nonce:             gotNonce,
		Groups:            claimStringSlice(mc, "groups"),
		AMR:               claimStringSlice(mc, "amr"),
	}, nil
}

// VerifyApprovalJWT 校验 ZeroGate 颁发的 RS256 approvalJwt。
func (c *JWKSCache) VerifyApprovalJWT(ctx context.Context, issuerURL, rawToken, expectedClientID, expectedTicketID string) (*ApprovalClaims, error) {
	iss := strings.TrimRight(strings.TrimSpace(issuerURL), "/")
	if strings.TrimSpace(rawToken) == "" {
		return nil, errors.New("缺少 ZeroGate 审批票据")
	}

	var mc jwt.MapClaims
	tok, err := jwt.ParseWithClaims(
		strings.TrimSpace(rawToken),
		&mc,
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodRS256 {
				return nil, fmt.Errorf("不支持的审批票据签名算法: %v", t.Header["alg"])
			}
			kid, _ := t.Header["kid"].(string)
			return c.getKey(ctx, iss, kid)
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithLeeway(jwtClockLeeway),
		jwt.WithExpirationRequired(),
		jwt.WithAudience(expectedClientID),
	)
	if err != nil || tok == nil || !tok.Valid {
		return nil, fmt.Errorf("审批票据验签失败: %w", err)
	}

	gotIss := strings.TrimRight(claimString(mc, "iss"), "/")
	if gotIss != iss {
		return nil, fmt.Errorf("审批票据 iss 不匹配")
	}
	if claimString(mc, "typ") != "zerogate.approval" {
		return nil, errors.New("审批票据类型 (typ) 不匹配")
	}
	if claimString(mc, "decision") != "approved" {
		return nil, errors.New("审批票据未处于批准状态")
	}
	ticketID := claimString(mc, "ticket_id")
	if ticketID == "" {
		return nil, errors.New("审批票据缺少 ticket_id")
	}
	if expectedTicketID != "" && !constantTimeEqual(ticketID, expectedTicketID) {
		return nil, errors.New("审批票据与审批单号不匹配")
	}
	expTime, err := mc.GetExpirationTime()
	if err != nil || expTime == nil {
		return nil, errors.New("审批票据缺少有效期")
	}
	return &ApprovalClaims{
		TicketID:   ticketID,
		Subject:    claimString(mc, "sub"),
		AppName:    claimString(mc, "app_name"),
		Action:     claimString(mc, "action"),
		Decision:   claimString(mc, "decision"),
		DecidedVia: claimString(mc, "decided_via"),
		ExpiresAt:  expTime.Time,
	}, nil
}

func claimString(mc jwt.MapClaims, key string) string {
	v, ok := mc[key]
	if !ok || v == nil {
		return ""
	}
	s, _ := v.(string)
	return strings.TrimSpace(s)
}

func claimStringSlice(mc jwt.MapClaims, key string) []string {
	v, ok := mc[key]
	if !ok || v == nil {
		return nil
	}
	switch arr := v.(type) {
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok && strings.TrimSpace(s) != "" {
				out = append(out, strings.TrimSpace(s))
			}
		}
		return out
	case []string:
		return append([]string(nil), arr...)
	default:
		return nil
	}
}
