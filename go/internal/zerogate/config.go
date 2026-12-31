// Package zerogate 实现 ZeroGate 统一认证（标准 OIDC 1.0 + PKCE S256）与高危审批中心（Approval Hub）接入。
// 凭证 clientSecret 使用现有 Vault（XChaCha20-Poly1305）加密落盘至 zerogate.json（0600 权限），绝不暴露明文到前端。
package zerogate

import (
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/crypto"
)

const (
	FileName           = "zerogate.json"
	DefaultIssuerURL   = ""
	DefaultOIDCScopes  = "openid profile email groups"
	DefaultApprovalTTL = 180

	secretPurpose = "aitool:zerogate:client-secret:v1"
	secretPrefix  = "zgsec1:"

	HeaderApprovalToken = "X-ZeroGate-Approval-Token"
)

// Settings 落盘至 zerogate.json 的完整配置（EncryptedClientSecret 为密文，绝不下发前端）。
type Settings struct {
	IssuerURL             string          `json:"issuerUrl"`
	ClientID              string          `json:"clientId"`
	EncryptedClientSecret string          `json:"encryptedClientSecret,omitempty"`
	OIDCEnabled           bool            `json:"oidcEnabled"`
	OIDCAutoRedirect      bool            `json:"oidcAutoRedirect"`
	AllowLocalLogin       bool            `json:"allowLocalLogin"`
	OIDCScopes            string          `json:"oidcScopes"`
	AllowedGroups         []string        `json:"allowedGroups"`
	RedirectURI           string          `json:"redirectUri"`
	ApprovalEnabled       bool            `json:"approvalEnabled"`
	ApprovalChannel       string          `json:"approvalChannel"`
	ApprovalTTLSeconds    int             `json:"approvalTtlSeconds"`
	ApprovalActions       map[string]bool `json:"approvalActions"`
}

// PublicSettings 面向管理后台的脱敏配置视图。
type PublicSettings struct {
	IssuerURL          string          `json:"issuerUrl"`
	ClientID           string          `json:"clientId"`
	HasClientSecret    bool            `json:"hasClientSecret"`
	OIDCEnabled        bool            `json:"oidcEnabled"`
	OIDCAutoRedirect   bool            `json:"oidcAutoRedirect"`
	AllowLocalLogin    bool            `json:"allowLocalLogin"`
	OIDCScopes         string          `json:"oidcScopes"`
	AllowedGroups      []string        `json:"allowedGroups"`
	RedirectURI        string          `json:"redirectUri"`
	ApprovalEnabled    bool            `json:"approvalEnabled"`
	ApprovalChannel    string          `json:"approvalChannel"`
	ApprovalTTLSeconds int             `json:"approvalTtlSeconds"`
	ApprovalActions    map[string]bool `json:"approvalActions"`
}

// UpdateRequest 管理后台保存配置请求体。
type UpdateRequest struct {
	IssuerURL          string          `json:"issuerUrl"`
	ClientID           string          `json:"clientId"`
	ClientSecret       *string         `json:"clientSecret,omitempty"`
	ClearClientSecret  bool            `json:"clearClientSecret,omitempty"`
	OIDCEnabled        bool            `json:"oidcEnabled"`
	OIDCAutoRedirect   bool            `json:"oidcAutoRedirect"`
	AllowLocalLogin    bool            `json:"allowLocalLogin"`
	OIDCScopes         string          `json:"oidcScopes"`
	AllowedGroups      []string        `json:"allowedGroups"`
	RedirectURI        string          `json:"redirectUri"`
	ApprovalEnabled    bool            `json:"approvalEnabled"`
	ApprovalChannel    string          `json:"approvalChannel"`
	ApprovalTTLSeconds int             `json:"approvalTtlSeconds"`
	ApprovalActions    map[string]bool `json:"approvalActions"`
}

// Status 管理后台查询返回的完整运行态与动作目录。
type Status struct {
	Settings             PublicSettings     `json:"settings"`
	OIDCActive           bool               `json:"oidcActive"`
	ApprovalActive       bool               `json:"approvalActive"`
	EffectiveLocalLogin  bool               `json:"effectiveLocalLogin"`
	SuggestedRedirectURI string             `json:"suggestedRedirectUri"`
	ActionCatalog        []ActionDef        `json:"actionCatalog"`
	OfflineTrust         OfflineTrustStatus `json:"offlineTrust"`
}

// RuntimeSnapshot 只读配置快照（含解密后的密钥，仅供后端内部调用 ZeroGate 使用）。
type RuntimeSnapshot struct {
	IssuerURL          string
	ClientID           string
	ClientSecret       string
	OIDCEnabled        bool
	OIDCAutoRedirect   bool
	AllowLocalLogin    bool
	OIDCScopes         string
	AllowedGroups      []string
	RedirectURI        string
	ApprovalEnabled    bool
	ApprovalChannel    string
	ApprovalTTLSeconds int
	ApprovalActions    map[string]bool
}

func (s RuntimeSnapshot) IsOIDCActive() bool {
	return s.OIDCEnabled && s.IssuerURL != "" && s.ClientID != "" && s.ClientSecret != ""
}

func (s RuntimeSnapshot) IsApprovalActive() bool {
	return s.ApprovalEnabled && s.IssuerURL != "" && s.ClientID != "" && s.ClientSecret != ""
}

// Manager ZeroGate 配置、JWKS 缓存、出站客户端与审批票据防重放管理器。
type Manager struct {
	path   string
	vault  *crypto.Vault
	logger *slog.Logger

	mu           sync.RWMutex
	settings     Settings
	clientSecret string

	httpClient *http.Client
	jwks       *JWKSCache
	approvals  *approvalTracker
	offline    *offlineState
}

// NewManager 加载或初始化 zerogate.json。
func NewManager(path string, vault *crypto.Vault, logger *slog.Logger) (*Manager, error) {
	if strings.TrimSpace(path) == "" {
		path = FileName
	}
	if logger == nil {
		logger = slog.Default()
	}
	hc := &http.Client{Timeout: 15 * time.Second}
	m := &Manager{
		path:       path,
		vault:      vault,
		logger:     logger,
		httpClient: hc,
		jwks:       NewJWKSCache(hc),
		approvals:  newApprovalTracker(),
		offline:    newOfflineState(path),
	}

	st := DefaultSettings()
	var secret string
	if raw, err := os.ReadFile(path); err == nil {
		if len(strings.TrimSpace(string(raw))) > 0 {
			var loaded Settings
			if jerr := json.Unmarshal(raw, &loaded); jerr != nil {
				return nil, fmt.Errorf("zerogate: 解析 %s 失败: %w", path, jerr)
			}
			st = normalizeSettings(loaded)
			if st.EncryptedClientSecret != "" {
				dec, derr := m.decryptSecret(st.EncryptedClientSecret)
				if derr != nil {
					m.logger.Warn("zerogate: 解密已保存的 clientSecret 失败，请在系统设置中重新录入", "error", derr)
				} else {
					secret = dec
				}
			}
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("zerogate: 读取 %s 失败: %w", path, err)
	}

	m.settings = st
	m.clientSecret = secret
	return m, nil
}

// SetHTTPClient 供单元测试注入指向 httptest.Server 的客户端。
func (m *Manager) SetHTTPClient(hc *http.Client) {
	if hc == nil {
		hc = &http.Client{Timeout: 15 * time.Second}
	}
	m.mu.Lock()
	m.httpClient = hc
	m.jwks.SetHTTPClient(hc)
	m.mu.Unlock()
}

func (m *Manager) client() *http.Client {
	m.mu.RLock()
	defer m.mu.RUnlock()
	if m.httpClient != nil {
		return m.httpClient
	}
	return http.DefaultClient
}

// DefaultSettings 返回安全默认配置（默认不启用，Issuer 留空由管理员自行填写，默认保留本地登录）。
func DefaultSettings() Settings {
	actions := make(map[string]bool, len(actionCatalog))
	for _, a := range actionCatalog {
		actions[a.Key] = a.DefaultEnabled
	}
	return Settings{
		IssuerURL:          DefaultIssuerURL,
		AllowLocalLogin:    true,
		OIDCScopes:         DefaultOIDCScopes,
		AllowedGroups:      []string{},
		ApprovalChannel:    "auto",
		ApprovalTTLSeconds: DefaultApprovalTTL,
		ApprovalActions:    actions,
	}
}

func normalizeSettings(s Settings) Settings {
	s.IssuerURL = strings.TrimRight(strings.TrimSpace(s.IssuerURL), "/")
	s.ClientID = strings.TrimSpace(s.ClientID)
	s.RedirectURI = strings.TrimSpace(s.RedirectURI)
	s.OIDCScopes = normalizeScopes(s.OIDCScopes)
	s.AllowedGroups = normalizeStringList(s.AllowedGroups)
	s.ApprovalChannel = normalizeChannel(s.ApprovalChannel)
	if s.ApprovalTTLSeconds < 30 {
		s.ApprovalTTLSeconds = DefaultApprovalTTL
	}
	if s.ApprovalTTLSeconds > 600 {
		s.ApprovalTTLSeconds = 600
	}
	actions := make(map[string]bool, len(actionCatalog))
	for _, a := range actionCatalog {
		if s.ApprovalActions != nil {
			if v, ok := s.ApprovalActions[a.Key]; ok {
				actions[a.Key] = v
				continue
			}
		}
		actions[a.Key] = a.DefaultEnabled
	}
	s.ApprovalActions = actions
	return s
}

func normalizeScopes(raw string) string {
	parts := strings.Fields(strings.TrimSpace(raw))
	if len(parts) == 0 {
		return DefaultOIDCScopes
	}
	hasOpenID := false
	seen := make(map[string]struct{}, len(parts)+1)
	out := make([]string, 0, len(parts)+1)
	for _, p := range parts {
		if p == "openid" {
			hasOpenID = true
		}
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if !hasOpenID {
		out = append([]string{"openid"}, out...)
	}
	return strings.Join(out, " ")
}

func normalizeStringList(in []string) []string {
	if len(in) == 0 {
		return []string{}
	}
	seen := make(map[string]struct{}, len(in))
	out := make([]string, 0, len(in))
	for _, item := range in {
		for _, part := range strings.FieldsFunc(item, func(r rune) bool {
			return r == ',' || r == ';' || r == '\n' || r == '\r'
		}) {
			t := strings.TrimSpace(part)
			if t == "" {
				continue
			}
			key := strings.ToLower(t)
			if _, dup := seen[key]; dup {
				continue
			}
			seen[key] = struct{}{}
			out = append(out, t)
		}
	}
	sort.Strings(out)
	return out
}

func normalizeChannel(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "feishu", "telegram", "gotify", "pwa", "all":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "auto"
	}
}

func validateHTTPURL(raw string, label string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return fmt.Errorf("%s 必须是合法的 http:// 或 https:// 地址", label)
	}
	return nil
}

func (m *Manager) encryptSecret(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	if m.vault == nil {
		return "", errors.New("未初始化密钥库（Vault），无法安全加密保存 Client Secret")
	}
	sealed, err := m.vault.Encrypt(secretPurpose, []byte(plain))
	if err != nil {
		return "", fmt.Errorf("加密 Client Secret 失败: %w", err)
	}
	return secretPrefix + base64.RawStdEncoding.EncodeToString(sealed), nil
}

func (m *Manager) decryptSecret(stored string) (string, error) {
	if stored == "" {
		return "", nil
	}
	if !strings.HasPrefix(stored, secretPrefix) {
		return "", errors.New("Client Secret 密文格式无效")
	}
	if m.vault == nil {
		return "", errors.New("未初始化密钥库（Vault），无法解密 Client Secret")
	}
	raw, err := base64.RawStdEncoding.DecodeString(strings.TrimPrefix(stored, secretPrefix))
	if err != nil {
		return "", fmt.Errorf("Client Secret 密文解码失败: %w", err)
	}
	pt, err := m.vault.Decrypt(secretPurpose, raw)
	if err != nil {
		return "", fmt.Errorf("Client Secret 解密校验失败: %w", err)
	}
	return string(pt), nil
}

// Snapshot 返回当前线程安全的只读快照。
func (m *Manager) Snapshot() RuntimeSnapshot {
	m.mu.RLock()
	defer m.mu.RUnlock()
	actions := make(map[string]bool, len(m.settings.ApprovalActions))
	for k, v := range m.settings.ApprovalActions {
		actions[k] = v
	}
	groups := append([]string(nil), m.settings.AllowedGroups...)
	return RuntimeSnapshot{
		IssuerURL:          m.settings.IssuerURL,
		ClientID:           m.settings.ClientID,
		ClientSecret:       m.clientSecret,
		OIDCEnabled:        m.settings.OIDCEnabled,
		OIDCAutoRedirect:   m.settings.OIDCAutoRedirect,
		AllowLocalLogin:    m.settings.AllowLocalLogin,
		OIDCScopes:         m.settings.OIDCScopes,
		AllowedGroups:      groups,
		RedirectURI:        m.settings.RedirectURI,
		ApprovalEnabled:    m.settings.ApprovalEnabled,
		ApprovalChannel:    m.settings.ApprovalChannel,
		ApprovalTTLSeconds: m.settings.ApprovalTTLSeconds,
		ApprovalActions:    actions,
	}
}

func (m *Manager) PublicSettings() PublicSettings {
	snap := m.Snapshot()
	return PublicSettings{
		IssuerURL:          snap.IssuerURL,
		ClientID:           snap.ClientID,
		HasClientSecret:    snap.ClientSecret != "",
		OIDCEnabled:        snap.OIDCEnabled,
		OIDCAutoRedirect:   snap.OIDCAutoRedirect,
		AllowLocalLogin:    snap.AllowLocalLogin,
		OIDCScopes:         snap.OIDCScopes,
		AllowedGroups:      snap.AllowedGroups,
		RedirectURI:        snap.RedirectURI,
		ApprovalEnabled:    snap.ApprovalEnabled,
		ApprovalChannel:    snap.ApprovalChannel,
		ApprovalTTLSeconds: snap.ApprovalTTLSeconds,
		ApprovalActions:    snap.ApprovalActions,
	}
}

func (m *Manager) Status(suggestedRedirectURI string) Status {
	snap := m.Snapshot()
	oidcActive := snap.IsOIDCActive()
	approvalActive := snap.IsApprovalActive()
	effectiveLocal := snap.AllowLocalLogin || !oidcActive
	return Status{
		Settings:             m.PublicSettings(),
		OIDCActive:           oidcActive,
		ApprovalActive:       approvalActive,
		EffectiveLocalLogin:  effectiveLocal,
		SuggestedRedirectURI: suggestedRedirectURI,
		ActionCatalog:        ActionCatalog(),
		OfflineTrust:         m.OfflineTrustStatus(),
	}
}

func (m *Manager) IsOIDCActive() bool     { return m.Snapshot().IsOIDCActive() }
func (m *Manager) IsApprovalActive() bool { return m.Snapshot().IsApprovalActive() }

// EffectiveAllowLocalLogin 当 OIDC 未完整生效时始终强制允许本地登录，避免误配置锁死后台。
func (m *Manager) EffectiveAllowLocalLogin() bool {
	snap := m.Snapshot()
	if !snap.IsOIDCActive() {
		return true
	}
	return snap.AllowLocalLogin
}

// Update 校验并原子保存 ZeroGate 配置。
func (m *Manager) Update(req UpdateRequest) (PublicSettings, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	next := normalizeSettings(Settings{
		IssuerURL:          req.IssuerURL,
		ClientID:           req.ClientID,
		OIDCEnabled:        req.OIDCEnabled,
		OIDCAutoRedirect:   req.OIDCAutoRedirect,
		AllowLocalLogin:    req.AllowLocalLogin,
		OIDCScopes:         req.OIDCScopes,
		AllowedGroups:      req.AllowedGroups,
		RedirectURI:        req.RedirectURI,
		ApprovalEnabled:    req.ApprovalEnabled,
		ApprovalChannel:    req.ApprovalChannel,
		ApprovalTTLSeconds: req.ApprovalTTLSeconds,
		ApprovalActions:    req.ApprovalActions,
	})

	if err := validateHTTPURL(next.IssuerURL, "ZeroGate 地址 (Issuer URL)"); err != nil {
		return PublicSettings{}, err
	}
	if err := validateHTTPURL(next.RedirectURI, "自定义 OIDC 回调地址 (Redirect URI)"); err != nil {
		return PublicSettings{}, err
	}

	nextSecret := m.clientSecret
	nextEnc := m.settings.EncryptedClientSecret
	if req.ClearClientSecret {
		nextSecret = ""
		nextEnc = ""
	} else if req.ClientSecret != nil && strings.TrimSpace(*req.ClientSecret) != "" {
		plain := strings.TrimSpace(*req.ClientSecret)
		enc, err := m.encryptSecret(plain)
		if err != nil {
			return PublicSettings{}, err
		}
		nextSecret = plain
		nextEnc = enc
	}
	next.EncryptedClientSecret = nextEnc

	if next.OIDCEnabled || next.ApprovalEnabled {
		if next.IssuerURL == "" {
			return PublicSettings{}, errors.New("启用 ZeroGate 功能时必须填写 ZeroGate 地址 (Issuer URL)")
		}
		if next.ClientID == "" {
			return PublicSettings{}, errors.New("启用 ZeroGate 功能时必须填写 Client ID")
		}
		if nextSecret == "" {
			return PublicSettings{}, errors.New("启用 ZeroGate 功能时必须填写 Client Secret")
		}
	}

	if !next.OIDCEnabled {
		// OIDC 未启用时自动保持本地密码登录可用，防止锁死后台。
		next.AllowLocalLogin = true
		next.OIDCAutoRedirect = false
	}

	if err := m.saveLocked(next); err != nil {
		return PublicSettings{}, fmt.Errorf("保存 ZeroGate 配置失败: %w", err)
	}

	issuerChanged := m.settings.IssuerURL != next.IssuerURL
	clientChanged := m.settings.ClientID != next.ClientID
	m.settings = next
	m.clientSecret = nextSecret
	if issuerChanged {
		m.jwks.Invalidate()
	}
	if issuerChanged || clientChanged {
		m.offline.clearTrust()
	}

	actions := make(map[string]bool, len(next.ApprovalActions))
	for k, v := range next.ApprovalActions {
		actions[k] = v
	}
	return PublicSettings{
		IssuerURL:          next.IssuerURL,
		ClientID:           next.ClientID,
		HasClientSecret:    nextSecret != "",
		OIDCEnabled:        next.OIDCEnabled,
		OIDCAutoRedirect:   next.OIDCAutoRedirect,
		AllowLocalLogin:    next.AllowLocalLogin,
		OIDCScopes:         next.OIDCScopes,
		AllowedGroups:      append([]string(nil), next.AllowedGroups...),
		RedirectURI:        next.RedirectURI,
		ApprovalEnabled:    next.ApprovalEnabled,
		ApprovalChannel:    next.ApprovalChannel,
		ApprovalTTLSeconds: next.ApprovalTTLSeconds,
		ApprovalActions:    actions,
	}, nil
}

func (m *Manager) saveLocked(st Settings) error {
	b, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(m.path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := fmt.Sprintf("%s.%d.tmp", m.path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, m.path); err != nil {
		_ = os.WriteFile(m.path, b, 0o600)
		_ = os.Remove(tmp)
	}
	return nil
}

// ResolveRedirectURI 推导 OIDC 回调地址（优先使用手动配置，否则根据当前请求的协议与 Host 自动拼接）。
func (m *Manager) ResolveRedirectURI(r *http.Request) string {
	snap := m.Snapshot()
	if snap.RedirectURI != "" {
		return snap.RedirectURI
	}
	return SuggestRedirectURI(r)
}

// SuggestRedirectURI 根据当前 HTTP 请求构造默认的 OIDC 回调地址。
func SuggestRedirectURI(r *http.Request) string {
	if r == nil {
		return ""
	}
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	} else if proto := strings.ToLower(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto"))); proto == "https" {
		scheme = "https"
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	return scheme + "://" + host + "/api/auth/oidc/callback"
}

// GroupAllowed 校验用户分组是否命中可选的本地允许分组白名单（白名单为空时放行全部）。
func GroupAllowed(allowedGroups, userGroups []string) bool {
	if len(allowedGroups) == 0 {
		return true
	}
	set := make(map[string]struct{}, len(userGroups))
	for _, g := range userGroups {
		if t := strings.ToLower(strings.TrimSpace(g)); t != "" {
			set[t] = struct{}{}
		}
	}
	for _, allow := range allowedGroups {
		if _, ok := set[strings.ToLower(strings.TrimSpace(allow))]; ok {
			return true
		}
	}
	return false
}

func constantTimeEqual(a, b string) bool {
	if len(a) != len(b) || len(a) == 0 {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
