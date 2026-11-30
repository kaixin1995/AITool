package egress

// 代理方案凭据保护 + URL 规范化（对齐 .NET ProxyProfileSecretService.cs / EgressProxyValidator.cs）。
// 凭据与公开端点独立保护：purpose 绑定用途 + profile Id 绑定行（跨行串用密文解不开=Fail-Closed）。

import (
	"context"
	"net/url"
	"strings"
)

// UndecryptableReason 密钥库不可读时隔离方案的固定错误码。
const UndecryptableReason = "proxy_secrets_undecryptable"

const vaultPurposeBase = "egress-proxy-profile-credentials"

// SecretVault 密钥库最小接口（对齐 pluginsdk.SecretVault，便于单测替换）。
type SecretVault interface {
	Encrypt(ctx context.Context, purpose string, plaintext []byte) ([]byte, error)
	Decrypt(ctx context.Context, purpose string, ciphertext []byte) ([]byte, error)
}

// SecretService 代理凭据保护服务。
type SecretService struct {
	vault SecretVault
}

// NewSecretService 创建服务。
func NewSecretService(vault SecretVault) *SecretService {
	return &SecretService{vault: vault}
}

// profilePurpose 对齐 .NET ForProfile：基础 purpose + profile GUID（"N" 无连字符格式）。
func profilePurpose(profileID, field string) string {
	compact := ""
	for _, ch := range profileID {
		if ch != '-' {
			compact += string(ch)
		}
	}
	return vaultPurposeBase + "." + compact + "." + field
}

// HasCredentials 方案是否持有受保护凭据。
func HasCredentials(profile ProxyProfileRow) bool {
	return HasCredentialsRow(profile)
}

// ReadCredentials 读取凭据；半/损坏数据 Fail-Closed（绝不回退无认证出口）。
func (s *SecretService) ReadCredentials(ctx context.Context, profile ProxyProfileRow) (*ProxyCredentials, error) {
	if !HasCredentials(profile) {
		return nil, nil
	}
	// 部分数据按损坏处理。
	if !HasCredentialsRow(profile) || profile.ProtectedUsername == nil || profile.ProtectedPassword == nil || *profile.ProtectedUsername == "" || *profile.ProtectedPassword == "" {
		return nil, policyErr("proxy_credentials_unavailable", "Proxy credentials are incomplete.")
	}
	username, err := s.vault.Decrypt(ctx, profilePurpose(profile.ID, "username"), []byte(derefStr(profile.ProtectedUsername)))
	if err != nil {
		return nil, policyErr("proxy_credentials_unavailable", "Proxy credentials could not be decrypted.")
	}
	password, err := s.vault.Decrypt(ctx, profilePurpose(profile.ID, "password"), []byte(derefStr(profile.ProtectedPassword)))
	if err != nil {
		return nil, policyErr("proxy_credentials_unavailable", "Proxy credentials could not be decrypted.")
	}
	return &ProxyCredentials{UserName: string(username), Password: string(password)}, nil
}

// ProtectCredentials 保护凭据入行（保存路径）。
func (s *SecretService) ProtectCredentials(ctx context.Context, profileID string, creds *ProxyCredentials) (protectedUser, protectedPass string, err error) {
	encUser, err := s.vault.Encrypt(ctx, profilePurpose(profileID, "username"), []byte(creds.UserName))
	if err != nil {
		return "", "", err
	}
	encPass, err := s.vault.Encrypt(ctx, profilePurpose(profileID, "password"), []byte(creds.Password))
	if err != nil {
		return "", "", err
	}
	return string(encUser), string(encPass), nil
}

// hasControlChar 是否含控制字符。
func hasControlChar(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// allowedProxyScheme 代理协议白名单（.NET EgressProxyValidator）。
func allowedProxyScheme(scheme string) bool {
	switch strings.ToLower(scheme) {
	case "http", "https", "socks4", "socks4a", "socks5":
		return true
	}
	return false
}

// ValidateEgressProxyURL 对齐 .NET EgressProxyValidator.TryValidate：
// 空/None/direct 视为直连；profile:<guid> 为方案引用；其余须为绝对 URL + 合法端口。
// 返回 (合法, 错误消息)。
func ValidateEgressProxyURL(proxyURL string) (bool, string) {
	if strings.TrimSpace(proxyURL) == "" {
		return true, ""
	}
	trimmed := strings.TrimSpace(proxyURL)
	lower := strings.ToLower(trimmed)
	if lower == "none" || lower == "direct" {
		return true, ""
	}
	if strings.HasPrefix(lower, "profile:") {
		id := strings.TrimSpace(trimmed[len("profile:"):])
		if isGUID(id) && id != "00000000-0000-0000-0000-000000000000" {
			return true, ""
		}
		return false, "出口代理方案引用必须包含有效的方案 ID"
	}
	u, err := url.Parse(trimmed)
	if err != nil || !u.IsAbs() {
		return false, "出口网络代理地址不是合法的绝对 URL，例如：http://127.0.0.1:7890 或 socks5://127.0.0.1:10808"
	}
	if !allowedProxyScheme(u.Scheme) {
		return false, "不支持的代理协议 '" + u.Scheme + "'。仅支持 http://, https://, socks5://, socks4://, socks4a://"
	}
	if u.Hostname() == "" {
		return false, "出口网络代理地址缺少有效的主机名或 IP 地址"
	}
	port := u.Port()
	if port == "" {
		// .NET Uri.Port 对默认端口补全（http=80 等）；显式要求端口更严格。
		return false, "出口网络代理端口号无效（必须在 1 到 65535 之间）"
	}
	if p := parsePort(port); p <= 0 || p > 65535 {
		return false, "出口网络代理端口号无效（必须在 1 到 65535 之间）"
	}
	return true, ""
}

// TryNormalizeProxyURL 对齐 .NET ProxyProfileSecretService.TryNormalizeProxyUrl：
// 仅输入侧接受 userinfo；先分割再百分号解码（编码冒号/@ 保留在值内；'+' 不当空格）。
// 返回 (端点, 嵌入凭据, 错误)。错误为常量文案，不含提交的 URL 或凭据。
func TryNormalizeProxyURL(value string) (endpoint string, credentials *ProxyCredentials, errMsg string) {
	const defaultError = "代理地址必须是有效的 HTTP、HTTPS 或 SOCKS 端点，不能包含路径、查询或片段"
	if strings.TrimSpace(value) == "" {
		return "", nil, defaultError
	}
	input := strings.TrimSpace(value)
	if hasControlChar(input) || strings.Contains(input, "\\") || !strings.Contains(input, "://") {
		return "", nil, defaultError
	}
	u, err := url.Parse(input)
	if err != nil || !u.IsAbs() {
		return "", nil, defaultError
	}
	if ok, _ := ValidateEgressProxyURL(input); !ok {
		return "", nil, defaultError
	}
	if u.Hostname() == "" {
		return "", nil, defaultError
	}
	port := parsePort(u.Port())
	if port <= 0 || port > 65535 {
		return "", nil, defaultError
	}
	if u.Path != "" && u.Path != "/" {
		return "", nil, defaultError
	}
	if u.RawQuery != "" || u.RawFragment != "" || u.Fragment != "" {
		return "", nil, defaultError
	}

	// authority 截取（先于解码分割，. / ? # 截断）。
	schemeEnd := strings.Index(input, "://") + 3
	authority := input[schemeEnd:]
	if cut := strings.IndexAny(authority, "/?#"); cut >= 0 {
		authority = authority[:cut]
	}
	at := strings.LastIndex(authority, "@")
	userInfo := ""
	if at >= 0 {
		userInfo = authority[:at]
	}
	if strings.Contains(userInfo, "@") {
		return "", nil, defaultError
	}
	if userInfo != "" {
		// % 后必须跟两位十六进制。
		for i := 0; i < len(userInfo); i++ {
			if userInfo[i] != '%' {
				continue
			}
			if i+2 >= len(userInfo) || !isHexDigit(userInfo[i+1]) || !isHexDigit(userInfo[i+2]) {
				return "", nil, defaultError
			}
			i += 2
		}
		separator := strings.Index(userInfo, ":")
		usernameRaw := userInfo
		passwordRaw := ""
		if separator >= 0 {
			usernameRaw = userInfo[:separator]
			passwordRaw = userInfo[separator+1:]
		}
		username := unescapeDataString(usernameRaw)
		password := unescapeDataString(passwordRaw)
		if username == "" || hasControlChar(username) || hasControlChar(password) {
			return "", nil, defaultError
		}
		credentials = &ProxyCredentials{UserName: username, Password: password}
	} else if strings.Contains(authority, "@") {
		return "", nil, defaultError
	}

	endpoint = u.Scheme + "://" + u.Host
	if endpoint[len(endpoint)-1] == '/' {
		endpoint = endpoint[:len(endpoint)-1]
	}
	if len(endpoint) > 512 {
		return "", nil, defaultError
	}
	return endpoint, credentials, ""
}

// unescapeDataString 对齐 Uri.UnescapeDataString：'+' 不转空格。
func unescapeDataString(s string) string {
	if !strings.Contains(s, "%") {
		return s
	}
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '%' && i+2 < len(s) && isHexDigit(s[i+1]) && isHexDigit(s[i+2]) {
			sb.WriteByte(hexVal(s[i+1])<<4 | hexVal(s[i+2]))
			i += 2
			continue
		}
		sb.WriteByte(s[i])
	}
	return sb.String()
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	default:
		return c - 'A' + 10
	}
}

func parsePort(s string) int {
	n := 0
	if s == "" {
		return -1
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return -1
		}
		n = n*10 + int(s[i]-'0')
		if n > 65535 {
			return n
		}
	}
	return n
}

// isGUID 8-4-4-4-12 hex 形态校验（不验证版本位）。
func isGUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	dashes := map[int]bool{8: true, 13: true, 18: true, 23: true}
	for i, ch := range s {
		if dashes[i] {
			if ch != '-' {
				return false
			}
			continue
		}
		if !isHexDigit(byte(ch)) {
			return false
		}
	}
	return true
}

// TryApplyForSave 对齐 .NET TryApplyForSave：省略动作时保留旧凭据（legacy URL 显式
// 提供 userinfo 则替换）；显式 Keep/Replace/Clear 恒生效；Replace 需双字段。
func (s *SecretService) TryApplyForSave(ctx context.Context, profileID string, existing ProxyProfileRow,
	proxyURL, credentialAction, username, password *string,
) (endpoint string, protectedUser, protectedPass string, hasCreds bool, errMsg string, ok bool) {
	var rawURL string
	if proxyURL != nil {
		rawURL = *proxyURL
	}
	normEndpoint, legacyCredentials, normErr := TryNormalizeProxyURL(rawURL)
	if normErr != "" {
		return "", "", "", false, normErr, false
	}
	action := ""
	if credentialAction != nil {
		action = strings.TrimSpace(*credentialAction)
	}
	if action == "" {
		if username != nil || password != nil {
			return "", "", "", false, "设置凭据必须显式指定 Replace 操作", false
		}
		if legacyCredentials == nil {
			action = "Keep"
		} else {
			action = "Replace"
			u := legacyCredentials.UserName
			p := legacyCredentials.Password
			username = &u
			password = &p
		}
	}

	switch {
	case strings.EqualFold(action, "Replace"):
		if username == nil || *username == "" || password == nil || hasControlChar(*username) || hasControlChar(*password) {
			return "", "", "", false, "替换凭据必须提供用户名和密码（密码允许为空）", false
		}
		pu, pp, err := s.ProtectCredentials(ctx, profileID, &ProxyCredentials{UserName: *username, Password: *password})
		if err != nil {
			return "", "", "", false, "凭据保护失败", false
		}
		protectedUser, protectedPass, hasCreds = pu, pp, true
	case strings.EqualFold(action, "Clear"):
		protectedUser, protectedPass, hasCreds = "", "", false
	case strings.EqualFold(action, "Keep"):
		protectedUser, protectedPass, hasCreds = derefStr(existing.ProtectedUsername), derefStr(existing.ProtectedPassword), HasCredentials(existing)
	default:
		return "", "", "", false, "凭据操作仅支持 Keep、Replace 或 Clear", false
	}
	return normEndpoint, protectedUser, protectedPass, hasCreds, "", true
}

// ProxyProfileRow ProxyProfiles 表行（凭据受保护字段经 SecretService 读写）。
type ProxyProfileRow struct {
	ID                            string   `db:"Id" json:"id"`
	Key                           string   `db:"Key" json:"key"`
	Name                          string   `db:"Name" json:"name"`
	ProxyURL                      string   `db:"ProxyUrl" json:"proxyUrl"`
	Revision                      int64    `db:"Revision" json:"revision"`
	ProtectedUsername             *string  `db:"ProtectedUsername" json:"-"`
	ProtectedPassword             *string  `db:"ProtectedPassword" json:"-"`
	ConfigurationError            *string  `db:"ConfigurationError" json:"configurationError"`
	ProtectedLegacyConfiguration  *string  `db:"ProtectedLegacyConfiguration" json:"-"`
	Description                   *string  `db:"Description" json:"description"`
	IsEnabled                     bool     `db:"IsEnabled" json:"isEnabled"`
	SortOrder                     int      `db:"SortOrder" json:"sortOrder"`
	CreatedAt                     string   `db:"CreatedAt" json:"createdAt"`
	UpdatedAt                     *string  `db:"UpdatedAt" json:"updatedAt,omitempty"`
}

// TableName 表名（dbutil 反射映射）。
func (ProxyProfileRow) TableName() string { return "ProxyProfiles" }

// HasCredentialsRow 行级凭据存在性（供 API 层）。
func HasCredentialsRow(profile ProxyProfileRow) bool {
	return (profile.ProtectedUsername != nil && *profile.ProtectedUsername != "") ||
		(profile.ProtectedPassword != nil && *profile.ProtectedPassword != "")
}

// withCreds 行指针化适配（SecretService 接口形态）。
func (s *SecretService) readCredentials(ctx context.Context, profile ProxyProfileRow) (*ProxyCredentials, error) {
	return s.ReadCredentials(ctx, profile)
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}
