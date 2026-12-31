package zerogate

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
)

const (
	OfflineTrustFileName       = "zerogate-offline-trust.json"
	OfflineAuditFileName       = "zerogate-offline-audit.json"
	OfflineApprovalTokenPrefix = "zgoff_appr:"
	OfflineProofCodePrefix     = "zgoff1."

	OfflineActionLogin   = "login"
	OfflineActionApprove = "approve"

	OfflineChallengeTTL        = 120 * time.Second
	OfflineReadyProbeTimeout   = 2500 * time.Millisecond
	OfflineTrustSyncInterval   = 15 * time.Minute
	OfflineAuditFlushInterval  = 2 * time.Minute
	OfflineEmergencySessionTTL = 30 * time.Minute
	offlineExchangeTTL         = 60 * time.Second
	offlineApprovalTokenTTL    = 5 * time.Minute
	offlineMaxAuditQueue       = 2000
	offlineAuditBatchLimit     = 100
)

var (
	// ErrZeroGateOnline 触发防降级守卫：ZeroGate /readyz 返回 200，拒绝进入离线应急模式（应映射 HTTP 409）。
	ErrZeroGateOnline = errors.New("ZeroGate 当前在线可用，已拒绝进入离线应急模式，请使用正常在线认证或审批通道")
	// ErrOfflineTrustUnavailable 本地尚未缓存有效的未过期离线信任包或无可用硬件指纹设备。
	ErrOfflineTrustUnavailable = errors.New("本地未缓存有效的 ZeroGate 离线信任包，或尚无可用的硬件指纹信任设备")
	// ErrOfflineChallengeNotFound 离线挑战不存在、已过期或已消费。
	ErrOfflineChallengeNotFound = errors.New("离线应急挑战不存在、已过期或已被使用，请重新生成二维码")
	// ErrOfflineProofInvalid 离线回填码/签名格式无效或验签不通过。
	ErrOfflineProofInvalid = errors.New("离线应急凭证无效或签名校验失败")
)

// OfflineTrustedDevice ZeroGate 离线信任包中的硬件指纹绑定设备条目（从已验签的 trustJwt 中提取）。
type OfflineTrustedDevice struct {
	DeviceID                string   `json:"deviceId"`
	DeviceName              string   `json:"deviceName"`
	UserID                  string   `json:"userId"`
	Username                string   `json:"username"`
	DisplayName             string   `json:"displayName"`
	Role                    string   `json:"role"`
	Groups                  []string `json:"groups"`
	HardwareBiometric       bool     `json:"hardwareBiometric"`
	OfflineSignPublicKeyB64 string   `json:"offlineSignPublicKeyB64"`
	OfflineKMSPublicKeyB64  string   `json:"offlineKmsPublicKeyB64,omitempty"`
}

// DisplayIdentity 返回该设备所属用户在 AI-Tool 侧的展示身份。
func (d OfflineTrustedDevice) DisplayIdentity() string {
	for _, cand := range []string{d.Username, d.DisplayName, d.UserID} {
		if t := strings.TrimSpace(cand); t != "" {
			return t
		}
	}
	return "admin"
}

// OfflineTrustStatus 面向管理后台展示的离线信任包与待补传审计状态。
type OfflineTrustStatus struct {
	Enabled           bool   `json:"enabled"`
	Ready             bool   `json:"ready"`
	DeviceCount       int    `json:"deviceCount"`
	TTLDays           int    `json:"ttlDays"`
	IssuedAt          string `json:"issuedAt,omitempty"`
	ExpiresAt         string `json:"expiresAt,omitempty"`
	LastSyncedAt      string `json:"lastSyncedAt,omitempty"`
	LastSyncError     string `json:"lastSyncError,omitempty"`
	PendingAuditCount int    `json:"pendingAuditCount"`
}

// OfflineChallengeQR 编码在 zg-offline://auth?d=<base64url(json)> 中的挑战体。
type OfflineChallengeQR struct {
	V     int    `json:"v"`
	CID   string `json:"cid"`
	App   string `json:"app"`
	Name  string `json:"name"`
	Host  string `json:"host"`
	Act   string `json:"act"`
	Title string `json:"title"`
	Exp   int64  `json:"exp"`
	CB    string `json:"cb,omitempty"`
}

// OfflineChallengeResponse 面向前端渲染二维码和轮询状态的挑战响应。
type OfflineChallengeResponse struct {
	CID         string `json:"cid"`
	PollToken   string `json:"pollToken"`
	QRPayload   string `json:"qrPayload"`
	Act         string `json:"act"`
	Title       string `json:"title"`
	Host        string `json:"host"`
	CallbackURL string `json:"callbackUrl,omitempty"`
	ExpiresAt   string `json:"expiresAt"`
	ExpiresIn   int    `json:"expiresIn"`
}

// OfflineProof 手机直签回传（或 zgoff1.<base64url> 解码后）的离线凭证 JSON。
type OfflineProof struct {
	V   int    `json:"v"`
	CID string `json:"cid"`
	DID string `json:"did"`
	Act string `json:"act"`
	Exp int64  `json:"exp"`
	Sig string `json:"sig"`
	RD  string `json:"rd,omitempty"`
}

// OfflineSubmitResult POST /api/auth/offline/submit 返回结果（同时兼容 ZeroGate Android 手机直连回传与前端解析）。
type OfflineSubmitResult struct {
	OK            bool   `json:"ok"`
	Message       string `json:"message,omitempty"`
	CID           string `json:"cid"`
	Act           string `json:"act"`
	Status        string `json:"status"`
	DeviceID      string `json:"deviceId"`
	DeviceName    string `json:"deviceName"`
	Actor         string `json:"actor"`
	ExchangeCode  string `json:"exchangeCode,omitempty"`
	ApprovalToken string `json:"approvalToken,omitempty"`
}

// OfflinePollResult 浏览器轮询离线挑战状态的响应。
type OfflinePollResult struct {
	CID              string `json:"cid"`
	Act              string `json:"act"`
	Status           string `json:"status"` // "pending" | "verified" | "expired"
	RemainingSeconds int    `json:"remainingSeconds"`
	DeviceID         string `json:"deviceId,omitempty"`
	DeviceName       string `json:"deviceName,omitempty"`
	Actor            string `json:"actor,omitempty"`
	ExchangeCode     string `json:"exchangeCode,omitempty"`
	ApprovalToken    string `json:"approvalToken,omitempty"`
}

// OfflineAuditEvent 失联期间落盘缓存在本地、恢复后回传 ZeroGate /api/v1/offline-audit 的审计事件。
type OfflineAuditEvent struct {
	At          string `json:"at"`
	Action      string `json:"action"` // "login" | "approve"
	Actor       string `json:"actor"`
	DeviceID    string `json:"deviceId"`
	DeviceName  string `json:"deviceName"`
	SourceIP    string `json:"sourceIp"`
	Host        string `json:"host"`
	ChallengeID string `json:"challengeId"`
	Detail      string `json:"detail"`
}

type persistedOfflineTrust struct {
	IssuerURL string       `json:"issuerUrl"`
	ClientID  string       `json:"clientId"`
	Enabled   bool         `json:"enabled"`
	TTLDays   int          `json:"ttlDays"`
	IssuedAt  string       `json:"issuedAt,omitempty"`
	ExpiresAt string       `json:"expiresAt,omitempty"`
	SyncedAt  string       `json:"syncedAt,omitempty"`
	TrustJWT  string       `json:"trustJwt,omitempty"`
	JWKS      jwksDocument `json:"jwks"`
}

type persistedOfflineAudit struct {
	Events []OfflineAuditEvent `json:"events"`
}

type verifiedOfflineTrust struct {
	Issuer    string
	ClientID  string
	TTLDays   int
	IssuedAt  time.Time
	ExpiresAt time.Time
	Devices   []OfflineTrustedDevice
}

type offlineApprovalBinding struct {
	ActionKey      string
	ActionTitle    string
	Method         string
	Path           string
	Actor          string
	TargetResource string
}

type offlineChallenge struct {
	CID             string
	PollToken       string
	ClientID        string
	Host            string
	Act             string
	Title           string
	ExpUnix         int64
	ExpiresAt       time.Time
	ApprovalBinding *offlineApprovalBinding

	Status        string // "pending" | "verified"
	VerifiedAt    time.Time
	DeviceID      string
	DeviceName    string
	Actor         string
	ExchangeCode  string
	ApprovalToken string
	Claimed       bool
}

type offlineLoginExchange struct {
	Subject   string
	ExpiresAt time.Time
}

type offlineState struct {
	trustPath string
	auditPath string

	mu             sync.Mutex
	trust          *persistedOfflineTrust
	lastSyncErr    string
	auditQueue     []OfflineAuditEvent
	challenges     map[string]*offlineChallenge
	loginExchanges map[string]offlineLoginExchange
}

func newOfflineState(configPath string) *offlineState {
	dir := filepath.Dir(configPath)
	st := &offlineState{
		trustPath:      filepath.Join(dir, OfflineTrustFileName),
		auditPath:      filepath.Join(dir, OfflineAuditFileName),
		challenges:     make(map[string]*offlineChallenge),
		loginExchanges: make(map[string]offlineLoginExchange),
	}
	st.loadFromDisk()
	return st
}

func (s *offlineState) loadFromDisk() {
	if raw, err := os.ReadFile(s.trustPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var t persistedOfflineTrust
		if json.Unmarshal(raw, &t) == nil {
			s.trust = &t
		}
	}
	if raw, err := os.ReadFile(s.auditPath); err == nil && len(bytes.TrimSpace(raw)) > 0 {
		var a persistedOfflineAudit
		if json.Unmarshal(raw, &a) == nil && len(a.Events) > 0 {
			s.auditQueue = a.Events
		}
	}
}

func saveJSONFileAtomic(path string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
	}
	tmp := fmt.Sprintf("%s.%d.tmp", path, time.Now().UnixNano())
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.WriteFile(path, b, 0o600)
		_ = os.Remove(tmp)
	}
	return nil
}

func (s *offlineState) clearTrust() {
	s.mu.Lock()
	s.trust = nil
	s.lastSyncErr = ""
	s.mu.Unlock()
	_ = os.Remove(s.trustPath)
}

func (s *offlineState) pruneLocked(now time.Time) {
	for id, ch := range s.challenges {
		// 待验证挑战过期超过 30 秒或已验证挑战留存超过 3 分钟后清理
		if ch.Status == "verified" {
			if now.After(ch.VerifiedAt.Add(3 * time.Minute)) {
				delete(s.challenges, id)
			}
		} else if now.After(ch.ExpiresAt.Add(30 * time.Second)) {
			delete(s.challenges, id)
		}
	}
	if len(s.challenges) > 256 {
		for id := range s.challenges {
			delete(s.challenges, id)
			if len(s.challenges) <= 128 {
				break
			}
		}
	}
	for code, ex := range s.loginExchanges {
		if now.After(ex.ExpiresAt) {
			delete(s.loginExchanges, code)
		}
	}
	if len(s.loginExchanges) > 256 {
		for code := range s.loginExchanges {
			delete(s.loginExchanges, code)
			if len(s.loginExchanges) <= 128 {
				break
			}
		}
	}
}

// ---- NIST P-256 离线签名校验（与 ZeroGate internal/crypto/offline_p256.go 逐字节一致） ----

// ValidateP256PublicKeyB64 校验 65 字节非压缩 SEC1 NIST P-256 公钥（0x04 || X(32) || Y(32)）。
func ValidateP256PublicKeyB64(b64 string) ([]byte, error) {
	s := strings.TrimSpace(b64)
	if s == "" {
		return nil, errors.New("空的 P-256 公钥")
	}
	raw, err := decodeBase64Flexible(s)
	if err != nil {
		return nil, fmt.Errorf("P-256 公钥 Base64 解码失败: %w", err)
	}
	if len(raw) != 65 || raw[0] != 0x04 {
		return nil, errors.New("P-256 公钥必须为 65 字节非压缩 SEC1 点")
	}
	if _, err := ecdh.P256().NewPublicKey(raw); err != nil {
		return nil, fmt.Errorf("无效的 P-256 曲线点: %w", err)
	}
	return raw, nil
}

// ParseECDSAP256PublicKey 将 65 字节非压缩 SEC1 P-256 公钥解析为 *ecdsa.PublicKey。
func ParseECDSAP256PublicKey(b64 string) (*ecdsa.PublicKey, error) {
	raw, err := ValidateP256PublicKeyB64(b64)
	if err != nil {
		return nil, err
	}
	x := new(big.Int).SetBytes(raw[1:33])
	y := new(big.Int).SetBytes(raw[33:65])
	return &ecdsa.PublicKey{Curve: elliptic.P256(), X: x, Y: y}, nil
}

// OfflineCanonicalSignPayload 生成与 ZeroGate 手机端完全一致的规范签名原文：
// zerogate:offline:v1:<clientId>:<hostLower>:<act>:<cid>:<did>:<expUnix>:<rdSha256Hex>
func OfflineCanonicalSignPayload(clientID, host, action, challengeID, deviceID string, expUnix int64, rd string) string {
	rdHash := ""
	if trimmed := strings.TrimSpace(rd); trimmed != "" {
		sum := sha256.Sum256([]byte(trimmed))
		rdHash = hex.EncodeToString(sum[:])
	}
	return fmt.Sprintf("zerogate:offline:v1:%s:%s:%s:%s:%s:%d:%s",
		strings.TrimSpace(clientID),
		strings.ToLower(strings.TrimSpace(host)),
		strings.TrimSpace(action),
		strings.TrimSpace(challengeID),
		strings.TrimSpace(deviceID),
		expUnix,
		rdHash,
	)
}

// VerifyOfflineP256 校验固定 64 字节 IEEE P1363 (R(32) || S(32)) ECDSA-P256-SHA256 签名。
func VerifyOfflineP256(pubB64 string, message []byte, sigB64URL string) bool {
	pub, err := ParseECDSAP256PublicKey(pubB64)
	if err != nil {
		return false
	}
	sig, err := decodeBase64Flexible(strings.TrimSpace(sigB64URL))
	if err != nil || len(sig) != 64 {
		return false
	}
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	hash := sha256.Sum256(message)
	return ecdsa.Verify(pub, hash[:], r, s)
}

func decodeBase64Flexible(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("空输入")
	}
	for _, enc := range []*base64.Encoding{
		base64.RawURLEncoding,
		base64.URLEncoding,
		base64.StdEncoding,
		base64.RawStdEncoding,
	} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("无效的 Base64/Base64URL 编码")
}

// VerifyOfflineTrustJWT 使用离线缓存的 JWKS 严格校验 trustJwt 的 RS256 签名、typ、iss、aud、exp，
// 并仅从验签通过的 JWT claims 中解析授权设备列表（绝不信任明文 devices JSON）。
func VerifyOfflineTrustJWT(rawJWT string, jwks jwksDocument, expectedIssuer, expectedClientID string, now time.Time) (*verifiedOfflineTrust, error) {
	rawJWT = strings.TrimSpace(rawJWT)
	expectedIssuer = strings.TrimRight(strings.TrimSpace(expectedIssuer), "/")
	expectedClientID = strings.TrimSpace(expectedClientID)
	if rawJWT == "" {
		return nil, errors.New("离线信任包 trustJwt 为空")
	}
	if expectedIssuer == "" || expectedClientID == "" {
		return nil, errors.New("ZeroGate Issuer 或 Client ID 未配置")
	}
	keys := make(map[string]*rsa.PublicKey, len(jwks.Keys))
	for _, k := range jwks.Keys {
		if !strings.EqualFold(k.Kty, "RSA") || k.N == "" || k.E == "" {
			continue
		}
		pub, err := parseRSAPublicKey(k.N, k.E)
		if err != nil {
			continue
		}
		keys[strings.TrimSpace(k.Kid)] = pub
	}
	if len(keys) == 0 {
		return nil, errors.New("离线信任包 JWKS 未包含有效 RSA 公钥")
	}

	var mc jwt.MapClaims
	tok, err := jwt.ParseWithClaims(
		rawJWT,
		&mc,
		func(t *jwt.Token) (any, error) {
			if t.Method != jwt.SigningMethodRS256 {
				return nil, fmt.Errorf("离线信任包签名算法不支持: %v", t.Header["alg"])
			}
			kid, _ := t.Header["kid"].(string)
			pub, ok := lookupKeyLocked(keys, kid)
			if !ok {
				return nil, fmt.Errorf("离线 JWKS 中未找到匹配的 kid=%q", kid)
			}
			return pub, nil
		},
		jwt.WithValidMethods([]string{jwt.SigningMethodRS256.Alg()}),
		jwt.WithLeeway(jwtClockLeeway),
		jwt.WithExpirationRequired(),
		jwt.WithAudience(expectedClientID),
		jwt.WithTimeFunc(func() time.Time { return now }),
	)
	if err != nil || tok == nil || !tok.Valid {
		return nil, fmt.Errorf("离线信任包验签失败: %w", err)
	}
	if claimString(mc, "typ") != "zerogate.offline_trust" {
		return nil, errors.New("离线信任包 typ 声明不匹配")
	}
	gotIss := strings.TrimRight(claimString(mc, "iss"), "/")
	if gotIss != expectedIssuer {
		return nil, fmt.Errorf("离线信任包 iss 不匹配（期望 %s，实际 %s）", expectedIssuer, gotIss)
	}
	expTime, err := mc.GetExpirationTime()
	if err != nil || expTime == nil {
		return nil, errors.New("离线信任包缺少有效期")
	}
	var iatTime time.Time
	if iat, ierr := mc.GetIssuedAt(); ierr == nil && iat != nil {
		iatTime = iat.Time
	}

	var devices []OfflineTrustedDevice
	if rawDevs, ok := mc["devices"]; ok && rawDevs != nil {
		b, merr := json.Marshal(rawDevs)
		if merr != nil {
			return nil, fmt.Errorf("解析离线信任包设备列表失败: %w", merr)
		}
		if uerr := json.Unmarshal(b, &devices); uerr != nil {
			return nil, fmt.Errorf("解析离线信任包设备列表失败: %w", uerr)
		}
	}

	ttlDays := 0
	if rawTTL, ok := mc["ttl_days"].(float64); ok && rawTTL > 0 {
		ttlDays = int(rawTTL)
	}

	return &verifiedOfflineTrust{
		Issuer:    gotIss,
		ClientID:  expectedClientID,
		TTLDays:   ttlDays,
		IssuedAt:  iatTime,
		ExpiresAt: expTime.Time,
		Devices:   devices,
	}, nil
}

func filterEligibleOfflineDevices(devices []OfflineTrustedDevice, allowedGroups []string) []OfflineTrustedDevice {
	out := make([]OfflineTrustedDevice, 0, len(devices))
	for _, d := range devices {
		if !d.HardwareBiometric || strings.TrimSpace(d.DeviceID) == "" || strings.TrimSpace(d.OfflineSignPublicKeyB64) == "" {
			continue
		}
		if _, err := ValidateP256PublicKeyB64(d.OfflineSignPublicKeyB64); err != nil {
			continue
		}
		if !GroupAllowed(allowedGroups, d.Groups) {
			continue
		}
		out = append(out, d)
	}
	return out
}

// verifyCachedOfflineTrustLocked 使用当前快照与本地落盘的 trustJwt/jwks 进行完整密码学验签。
func (m *Manager) verifyCachedOfflineTrust(now time.Time) (*verifiedOfflineTrust, []OfflineTrustedDevice, *persistedOfflineTrust, error) {
	snap := m.Snapshot()
	if snap.IssuerURL == "" || snap.ClientID == "" {
		return nil, nil, nil, ErrOfflineTrustUnavailable
	}
	m.offline.mu.Lock()
	cached := m.offline.trust
	var copyCached *persistedOfflineTrust
	if cached != nil {
		cp := *cached
		cp.JWKS.Keys = append([]jwkItem(nil), cached.JWKS.Keys...)
		copyCached = &cp
	}
	m.offline.mu.Unlock()

	if copyCached == nil || !copyCached.Enabled || strings.TrimSpace(copyCached.TrustJWT) == "" {
		return nil, nil, copyCached, ErrOfflineTrustUnavailable
	}
	verified, err := VerifyOfflineTrustJWT(copyCached.TrustJWT, copyCached.JWKS, snap.IssuerURL, snap.ClientID, now)
	if err != nil {
		return nil, nil, copyCached, fmt.Errorf("%w: %v", ErrOfflineTrustUnavailable, err)
	}
	eligible := filterEligibleOfflineDevices(verified.Devices, snap.AllowedGroups)
	if len(eligible) == 0 {
		return verified, nil, copyCached, fmt.Errorf("%w（已验签信任包中暂无符合分组策略的硬件指纹设备）", ErrOfflineTrustUnavailable)
	}
	return verified, eligible, copyCached, nil
}

// OfflineTrustStatus 返回当前离线信任包运行状态与待回传审计数。
func (m *Manager) OfflineTrustStatus() OfflineTrustStatus {
	now := time.Now().UTC()
	m.offline.mu.Lock()
	pendingAudits := len(m.offline.auditQueue)
	lastErr := m.offline.lastSyncErr
	m.offline.mu.Unlock()

	verified, eligible, cached, err := m.verifyCachedOfflineTrust(now)
	st := OfflineTrustStatus{
		PendingAuditCount: pendingAudits,
		LastSyncError:     lastErr,
	}
	if cached != nil {
		st.Enabled = cached.Enabled
		st.TTLDays = cached.TTLDays
		st.IssuedAt = cached.IssuedAt
		st.ExpiresAt = cached.ExpiresAt
		st.LastSyncedAt = cached.SyncedAt
	}
	if verified != nil {
		st.Enabled = true
		if verified.TTLDays > 0 {
			st.TTLDays = verified.TTLDays
		}
		if !verified.IssuedAt.IsZero() {
			st.IssuedAt = verified.IssuedAt.UTC().Format(time.RFC3339)
		}
		if !verified.ExpiresAt.IsZero() {
			st.ExpiresAt = verified.ExpiresAt.UTC().Format(time.RFC3339)
		}
		st.DeviceCount = len(eligible)
		st.Ready = err == nil && len(eligible) > 0
	}
	return st
}

// IsOfflineFallbackReady 是否满足离线应急兜底前置条件（已启用 ZeroGate 且本地存在已验签、未过期、含可用设备的 trustJwt）。
func (m *Manager) IsOfflineFallbackReady() bool {
	snap := m.Snapshot()
	if !snap.IsOIDCActive() && !snap.IsApprovalActive() {
		return false
	}
	_, eligible, _, err := m.verifyCachedOfflineTrust(time.Now().UTC())
	return err == nil && len(eligible) > 0
}

// ---- 拉取离线信任包 & 补传离线审计 & 后台定时同步 ----

// SyncOfflineTrust 从 ZeroGate GET /api/v1/offline-trust 静默拉取并验签落盘 30 天滚动离线信任包。
func (m *Manager) SyncOfflineTrust(ctx context.Context) (*OfflineTrustStatus, error) {
	snap := m.Snapshot()
	if snap.IssuerURL == "" || snap.ClientID == "" || snap.ClientSecret == "" {
		return nil, errors.New("ZeroGate 地址、Client ID 或 Client Secret 未配置完整")
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, snap.IssuerURL+"/api/v1/offline-trust", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-ZeroGate-Client-Id", snap.ClientID)
	req.Header.Set("Authorization", "Bearer "+snap.ClientSecret)
	req.Header.Set("Accept", "application/json")

	resp, err := m.client().Do(req)
	if err != nil {
		m.setOfflineSyncError(err.Error())
		return nil, fmt.Errorf("拉取 ZeroGate 离线信任包失败: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		m.setOfflineSyncError(err.Error())
		return nil, fmt.Errorf("读取 ZeroGate 离线信任包失败: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		msg := fmt.Sprintf("ZeroGate 返回 %d: %s", resp.StatusCode, extractRemoteError(raw))
		m.setOfflineSyncError(msg)
		return nil, errors.New(msg)
	}

	var out struct {
		OK          bool         `json:"ok"`
		Enabled     bool         `json:"enabled"`
		TTLDays     int          `json:"ttlDays"`
		IssuedAt    string       `json:"issuedAt"`
		ExpiresAt   string       `json:"expiresAt"`
		DeviceCount int          `json:"deviceCount"`
		TrustJWT    string       `json:"trustJwt"`
		JWKS        jwksDocument `json:"jwks"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		m.setOfflineSyncError("响应 JSON 解析失败")
		return nil, fmt.Errorf("解析 ZeroGate 离线信任包响应失败: %w", err)
	}

	now := time.Now().UTC()
	next := &persistedOfflineTrust{
		IssuerURL: snap.IssuerURL,
		ClientID:  snap.ClientID,
		Enabled:   out.Enabled,
		TTLDays:   out.TTLDays,
		IssuedAt:  out.IssuedAt,
		ExpiresAt: out.ExpiresAt,
		SyncedAt:  now.Format(time.RFC3339),
		TrustJWT:  strings.TrimSpace(out.TrustJWT),
		JWKS:      out.JWKS,
	}

	if out.Enabled {
		// 写入磁盘前强制执行 RS256 验签，避免异常或被篡改的响应覆盖已有的健康信任包
		verified, verr := VerifyOfflineTrustJWT(next.TrustJWT, next.JWKS, snap.IssuerURL, snap.ClientID, now)
		if verr != nil {
			m.setOfflineSyncError(verr.Error())
			return nil, fmt.Errorf("新拉取的离线信任包验签未通过，已保留旧缓存: %w", verr)
		}
		if next.IssuedAt == "" && !verified.IssuedAt.IsZero() {
			next.IssuedAt = verified.IssuedAt.UTC().Format(time.RFC3339)
		}
		if next.ExpiresAt == "" && !verified.ExpiresAt.IsZero() {
			next.ExpiresAt = verified.ExpiresAt.UTC().Format(time.RFC3339)
		}
	} else {
		next.TrustJWT = ""
	}

	if err := saveJSONFileAtomic(m.offline.trustPath, next); err != nil {
		m.setOfflineSyncError(err.Error())
		return nil, fmt.Errorf("保存离线信任包到磁盘失败: %w", err)
	}
	m.offline.mu.Lock()
	m.offline.trust = next
	m.offline.lastSyncErr = ""
	pending := len(m.offline.auditQueue)
	m.offline.mu.Unlock()

	// 若存在历史待补传的失联审计事件，顺带回传一次
	if pending > 0 {
		if _, ferr := m.FlushOfflineAudit(ctx); ferr != nil && m.logger != nil {
			m.logger.Warn("zerogate: 离线审计回传暂未成功，稍后自动重试", "error", ferr)
		}
	}

	st := m.OfflineTrustStatus()
	return &st, nil
}

func (m *Manager) setOfflineSyncError(msg string) {
	m.offline.mu.Lock()
	m.offline.lastSyncErr = strings.TrimSpace(msg)
	m.offline.mu.Unlock()
}

func (m *Manager) recordOfflineAudit(ev OfflineAuditEvent) {
	if strings.TrimSpace(ev.At) == "" {
		ev.At = time.Now().UTC().Format(time.RFC3339)
	}
	m.offline.mu.Lock()
	m.offline.auditQueue = append(m.offline.auditQueue, ev)
	if len(m.offline.auditQueue) > offlineMaxAuditQueue {
		m.offline.auditQueue = m.offline.auditQueue[len(m.offline.auditQueue)-offlineMaxAuditQueue:]
	}
	snapshot := append([]OfflineAuditEvent(nil), m.offline.auditQueue...)
	m.offline.mu.Unlock()

	if err := saveJSONFileAtomic(m.offline.auditPath, persistedOfflineAudit{Events: snapshot}); err != nil && m.logger != nil {
		m.logger.Warn("zerogate: 持久化离线审计事件失败", "error", err)
	}
}

// FlushOfflineAudit 将本地暂存的离线应急事件分批（单批最多 100 条）回传 ZeroGate POST /api/v1/offline-audit。
func (m *Manager) FlushOfflineAudit(ctx context.Context) (int, error) {
	snap := m.Snapshot()
	if snap.IssuerURL == "" || snap.ClientID == "" || snap.ClientSecret == "" {
		return 0, nil
	}

	totalAccepted := 0
	for {
		m.offline.mu.Lock()
		n := len(m.offline.auditQueue)
		if n == 0 {
			m.offline.mu.Unlock()
			return totalAccepted, nil
		}
		batchSize := n
		if batchSize > offlineAuditBatchLimit {
			batchSize = offlineAuditBatchLimit
		}
		batch := append([]OfflineAuditEvent(nil), m.offline.auditQueue[:batchSize]...)
		m.offline.mu.Unlock()

		payload, err := json.Marshal(map[string]any{"events": batch})
		if err != nil {
			return totalAccepted, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, snap.IssuerURL+"/api/v1/offline-audit", bytes.NewReader(payload))
		if err != nil {
			return totalAccepted, err
		}
		req.Header.Set("X-ZeroGate-Client-Id", snap.ClientID)
		req.Header.Set("Authorization", "Bearer "+snap.ClientSecret)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")

		resp, err := m.client().Do(req)
		if err != nil {
			return totalAccepted, fmt.Errorf("回传 ZeroGate 离线审计失败: %w", err)
		}
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 128<<10))
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return totalAccepted, fmt.Errorf("ZeroGate 离线审计回传返回 %d: %s", resp.StatusCode, extractRemoteError(raw))
		}

		// 移除已确认接收的前 batchSize 条事件并落盘
		m.offline.mu.Lock()
		if len(m.offline.auditQueue) >= batchSize {
			m.offline.auditQueue = m.offline.auditQueue[batchSize:]
		} else {
			m.offline.auditQueue = nil
		}
		remaining := append([]OfflineAuditEvent(nil), m.offline.auditQueue...)
		m.offline.mu.Unlock()

		if len(remaining) == 0 {
			_ = os.Remove(m.offline.auditPath)
		} else if err := saveJSONFileAtomic(m.offline.auditPath, persistedOfflineAudit{Events: remaining}); err != nil && m.logger != nil {
			m.logger.Warn("zerogate: 更新本地离线审计队列失败", "error", err)
		}
		totalAccepted += batchSize
		if len(remaining) == 0 {
			return totalAccepted, nil
		}
	}
}

// StartBackgroundSync 启动 15 分钟周期离线信任包拉取 + 2 分钟周期待补传离线审计回传任务。
func (m *Manager) StartBackgroundSync(ctx context.Context) func() {
	runCtx, cancel := context.WithCancel(ctx)
	go func() {
		// 启动后立即尝试一次同步（若已启用 ZeroGate）
		m.backgroundSyncTick(runCtx, true)

		trustTicker := time.NewTicker(OfflineTrustSyncInterval)
		auditTicker := time.NewTicker(OfflineAuditFlushInterval)
		defer trustTicker.Stop()
		defer auditTicker.Stop()

		for {
			select {
			case <-runCtx.Done():
				return
			case <-trustTicker.C:
				m.backgroundSyncTick(runCtx, true)
			case <-auditTicker.C:
				m.backgroundSyncTick(runCtx, false)
			}
		}
	}()
	return cancel
}

func (m *Manager) backgroundSyncTick(ctx context.Context, syncTrust bool) {
	snap := m.Snapshot()
	if !snap.IsOIDCActive() && !snap.IsApprovalActive() {
		return
	}
	tctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()

	if syncTrust {
		if st, err := m.SyncOfflineTrust(tctx); err != nil {
			if m.logger != nil {
				m.logger.Debug("zerogate: 静默同步离线信任包未成功（若 ZeroGate 离线则属正常）", "error", err)
			}
		} else if m.logger != nil && st != nil && st.Ready {
			m.logger.Debug("zerogate: 离线信任包同步成功", "devices", st.DeviceCount, "expiresAt", st.ExpiresAt)
		}
		return
	}

	m.offline.mu.Lock()
	pending := len(m.offline.auditQueue)
	m.offline.mu.Unlock()
	if pending > 0 {
		if n, err := m.FlushOfflineAudit(tctx); err == nil && n > 0 && m.logger != nil {
			m.logger.Info("zerogate: 已自动回传离线应急审计事件至 ZeroGate", "accepted", n)
		}
	}
}

// ---- 防降级守卫：2.5 秒探活 GET {ISSUER_URL}/readyz ----

// CheckZeroGateOnline 以 2.5 秒严格超时探测 ZeroGate /readyz。
// 返回 true 表示 ZeroGate 当前在线可用（此时必须以 409 Conflict 拒绝进入离线应急模式）。
func (m *Manager) CheckZeroGateOnline(ctx context.Context) bool {
	snap := m.Snapshot()
	if snap.IssuerURL == "" {
		return false
	}
	probeCtx, cancel := context.WithTimeout(ctx, OfflineReadyProbeTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, snap.IssuerURL+"/readyz", nil)
	if err != nil {
		return false
	}
	req.Header.Set("Accept", "application/json")

	base := m.client()
	hc := &http.Client{
		Transport: base.Transport,
		Timeout:   OfflineReadyProbeTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// ---- 离线挑战签发、验证与轮询 ----

func isLoopbackHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "" {
		return true
	}
	if strings.HasPrefix(h, "[") {
		if end := strings.IndexByte(h, ']'); end > 0 {
			h = h[1:end]
		}
	} else if idx := strings.LastIndexByte(h, ':'); idx > 0 && !strings.Contains(h[:idx], ":") {
		h = h[:idx]
	}
	return h == "localhost" || h == "127.0.0.1" || h == "::1"
}

func (m *Manager) resolvePublicOrigin(r *http.Request) (scheme, host string) {
	var reqScheme, reqHost string
	if r != nil {
		if h := strings.TrimSpace(r.Host); h != "" {
			reqScheme = "http"
			if r.TLS != nil {
				reqScheme = "https"
			} else if strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https") {
				reqScheme = "https"
			}
			reqHost = strings.ToLower(h)
		}
	}
	if reqHost != "" && !isLoopbackHost(reqHost) {
		return reqScheme, reqHost
	}
	snap := m.Snapshot()
	if snap.RedirectURI != "" {
		if u, err := url.Parse(snap.RedirectURI); err == nil && u.Host != "" && !isLoopbackHost(u.Host) {
			return strings.ToLower(u.Scheme), strings.ToLower(u.Host)
		}
	}
	if reqHost != "" {
		return reqScheme, reqHost
	}
	return "http", "localhost"
}

func randomHexBytes(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

func randomB64URLBytes(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

// CreateOfflineLoginChallenge 生成 120 秒单次有效的失联应急登录挑战二维码（先执行 /readyz 防降级守卫）。
func (m *Manager) CreateOfflineLoginChallenge(ctx context.Context, r *http.Request) (*OfflineChallengeResponse, error) {
	snap := m.Snapshot()
	if !snap.IsOIDCActive() {
		return nil, errors.New("ZeroGate OIDC 单点登录未启用")
	}
	return m.createOfflineChallenge(ctx, r, OfflineActionLogin, "AI-Tool · 失联应急登录", nil)
}

// CreateOfflineApprovalChallenge 生成 120 秒单次有效的离线高危审批挑战二维码（先执行 /readyz 防降级守卫）。
func (m *Manager) CreateOfflineApprovalChallenge(ctx context.Context, r *http.Request, in StartApprovalInput) (*OfflineChallengeResponse, error) {
	snap := m.Snapshot()
	if !snap.IsApprovalActive() {
		return nil, errors.New("ZeroGate 高危审批未启用")
	}
	method := strings.ToUpper(strings.TrimSpace(in.Method))
	path := normalizeRequestPath(in.Path)
	act, defaultTarget, ok := MatchSensitiveRequest(method, path)
	if !ok {
		return nil, errors.New("该操作不在高危审批保护范围内")
	}
	if in.ActionKey != "" && in.ActionKey != act.Key {
		return nil, errors.New("审批动作标识与请求路径不一致")
	}
	if !snap.ApprovalActions[act.Key] {
		return nil, errors.New("该操作的高危审批开关未启用")
	}
	target := strings.TrimSpace(in.TargetResource)
	if target == "" {
		target = defaultTarget
	}
	binding := &offlineApprovalBinding{
		ActionKey:      act.Key,
		ActionTitle:    act.Title,
		Method:         method,
		Path:           path,
		Actor:          subjectFromRequest(r),
		TargetResource: target,
	}
	return m.createOfflineChallenge(ctx, r, OfflineActionApprove, "AI-Tool · 离线审批："+act.Title, binding)
}

func (m *Manager) createOfflineChallenge(ctx context.Context, r *http.Request, act, title string, binding *offlineApprovalBinding) (*OfflineChallengeResponse, error) {
	snap := m.Snapshot()
	now := time.Now().UTC()

	// 1. 严格验签本地缓存的 trustJwt，确认离线信任包未过期且存在可用硬件指纹设备
	if _, _, _, err := m.verifyCachedOfflineTrust(now); err != nil {
		return nil, err
	}

	// 2. 防降级守卫：2.5 秒探测 ZeroGate /readyz，在线则返回 ErrZeroGateOnline (409 Conflict)
	if m.CheckZeroGateOnline(ctx) {
		return nil, ErrZeroGateOnline
	}

	cid, err := randomHexBytes(16) // 128-bit 随机挑战 ID
	if err != nil {
		return nil, err
	}
	pollToken, err := randomB64URLBytes(24)
	if err != nil {
		return nil, err
	}

	scheme, host := m.resolvePublicOrigin(r)
	cb := ""
	if host != "" {
		cb = scheme + "://" + host + "/api/auth/offline/submit"
	}

	exp := now.Add(OfflineChallengeTTL)
	expUnix := exp.Unix()

	qrObj := OfflineChallengeQR{
		V:     1,
		CID:   cid,
		App:   snap.ClientID,
		Name:  "AI-Tool",
		Host:  host,
		Act:   act,
		Title: title,
		Exp:   expUnix,
		CB:    cb,
	}
	qrJSON, err := json.Marshal(qrObj)
	if err != nil {
		return nil, err
	}
	qrPayload := "zg-offline://auth?d=" + base64.RawURLEncoding.EncodeToString(qrJSON)

	m.offline.mu.Lock()
	m.offline.pruneLocked(now)
	m.offline.challenges[cid] = &offlineChallenge{
		CID:             cid,
		PollToken:       pollToken,
		ClientID:        snap.ClientID,
		Host:            host,
		Act:             act,
		Title:           title,
		ExpUnix:         expUnix,
		ExpiresAt:       exp,
		ApprovalBinding: binding,
		Status:          "pending",
	}
	m.offline.mu.Unlock()

	return &OfflineChallengeResponse{
		CID:         cid,
		PollToken:   pollToken,
		QRPayload:   qrPayload,
		Act:         act,
		Title:       title,
		Host:        host,
		CallbackURL: cb,
		ExpiresAt:   exp.Format(time.RFC3339),
		ExpiresIn:   int(OfflineChallengeTTL.Seconds()),
	}, nil
}

// ParseOfflineProofPayload 解析双通道输入：
// 1) 手机直连 cb POST 的裸 Proof JSON；
// 2) 浏览器手动粘贴封装 {"code":"zgoff1.<base64url>"} / {"proof":"zgoff1.<base64url>"}；
// 3) 裸文本 zgoff1.<base64url>。
func ParseOfflineProofPayload(rawBody []byte) (*OfflineProof, string, error) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, "", fmt.Errorf("%w: 请求体为空", ErrOfflineProofInvalid)
	}

	// 情形 A：裸文本 zgoff1.<base64url>
	if bytes.HasPrefix(trimmed, []byte(OfflineProofCodePrefix)) {
		p, err := decodeOfflineProofCode(string(trimmed))
		return p, "", err
	}

	// 情形 B：JSON 对象（可能是裸 Proof，也可能是 { code/proof, pollToken }）
	var wrapper struct {
		Code      string `json:"code"`
		Proof     string `json:"proof"`
		PollToken string `json:"pollToken"`
	}
	if err := json.Unmarshal(trimmed, &wrapper); err != nil {
		return nil, "", fmt.Errorf("%w: 请求体不是有效的 JSON 或 zgoff1 回填码", ErrOfflineProofInvalid)
	}
	codeStr := strings.TrimSpace(wrapper.Code)
	if codeStr == "" {
		codeStr = strings.TrimSpace(wrapper.Proof)
	}
	if codeStr != "" {
		p, err := decodeOfflineProofCode(codeStr)
		return p, strings.TrimSpace(wrapper.PollToken), err
	}

	var proof OfflineProof
	if err := json.Unmarshal(trimmed, &proof); err != nil {
		return nil, "", fmt.Errorf("%w: 离线凭证 JSON 解析失败", ErrOfflineProofInvalid)
	}
	if proof.CID == "" || proof.DID == "" || proof.Sig == "" {
		return nil, "", fmt.Errorf("%w: 缺少 cid、did 或 sig 字段", ErrOfflineProofInvalid)
	}
	return &proof, strings.TrimSpace(wrapper.PollToken), nil
}

func decodeOfflineProofCode(code string) (*OfflineProof, error) {
	s := strings.TrimSpace(code)
	if strings.HasPrefix(s, OfflineProofCodePrefix) {
		b, err := decodeBase64Flexible(strings.TrimPrefix(s, OfflineProofCodePrefix))
		if err != nil {
			return nil, fmt.Errorf("%w: zgoff1 回填码 Base64URL 解码失败", ErrOfflineProofInvalid)
		}
		var proof OfflineProof
		if err := json.Unmarshal(b, &proof); err != nil {
			return nil, fmt.Errorf("%w: zgoff1 回填码内嵌 JSON 无效", ErrOfflineProofInvalid)
		}
		return &proof, nil
	}
	// 兼容用户直接粘贴明文 JSON
	if strings.HasPrefix(s, "{") {
		var proof OfflineProof
		if err := json.Unmarshal([]byte(s), &proof); err == nil && proof.CID != "" {
			return &proof, nil
		}
	}
	return nil, fmt.Errorf("%w: 离线回填码必须以 zgoff1. 开头", ErrOfflineProofInvalid)
}

// SubmitOfflineProof 校验并原子消费一次离线手机直签凭证（支持手机直连 cb 与浏览器粘贴 zgoff1 回填码）。
func (m *Manager) SubmitOfflineProof(ctx context.Context, r *http.Request, rawBody []byte) (*OfflineSubmitResult, error) {
	return m.SubmitOfflineProofForAction(ctx, r, rawBody, "")
}

// SubmitOfflineProofForAction 与 SubmitOfflineProof 相同，但当 expectedAct 非空时在消费挑战前强制校验动作类型。
func (m *Manager) SubmitOfflineProofForAction(ctx context.Context, r *http.Request, rawBody []byte, expectedAct string) (*OfflineSubmitResult, error) {
	proof, pollToken, err := ParseOfflineProofPayload(rawBody)
	if err != nil {
		return nil, err
	}
	if proof.V != 1 {
		return nil, fmt.Errorf("%w: 不支持的离线凭证协议版本 v=%d", ErrOfflineProofInvalid, proof.V)
	}
	cid := strings.TrimSpace(proof.CID)
	did := strings.TrimSpace(proof.DID)
	act := strings.TrimSpace(proof.Act)
	if cid == "" || did == "" || act == "" || strings.TrimSpace(proof.Sig) == "" {
		return nil, fmt.Errorf("%w: 离线凭证关键字段缺失", ErrOfflineProofInvalid)
	}
	if expectedAct != "" && act != expectedAct {
		return nil, fmt.Errorf("%w: 当前入口仅接受 %s 类型的离线回填码", ErrOfflineProofInvalid, expectedAct)
	}

	now := time.Now().UTC()

	// 1. 先检查挑战是否存在且未过期（不立即消费，待验签通过后再原子置位，避免错误重试被锁死但仍防重放）
	m.offline.mu.Lock()
	m.offline.pruneLocked(now)
	ch, exists := m.offline.challenges[cid]
	if !exists {
		m.offline.mu.Unlock()
		return nil, ErrOfflineChallengeNotFound
	}
	if ch.Status != "pending" {
		m.offline.mu.Unlock()
		return nil, errors.New("该离线挑战已被验证消费，请勿重复提交")
	}
	if now.After(ch.ExpiresAt) {
		delete(m.offline.challenges, cid)
		m.offline.mu.Unlock()
		return nil, ErrOfflineChallengeNotFound
	}
	if ch.Act != act {
		m.offline.mu.Unlock()
		return nil, fmt.Errorf("%w: 凭证动作类型 (%s) 与挑战 (%s) 不一致", ErrOfflineProofInvalid, act, ch.Act)
	}
	if proof.Exp != ch.ExpUnix {
		m.offline.mu.Unlock()
		return nil, fmt.Errorf("%w: 凭证过期时间戳与挑战不匹配", ErrOfflineProofInvalid)
	}
	clientID := ch.ClientID
	host := ch.Host
	expUnix := ch.ExpUnix
	m.offline.mu.Unlock()

	// 2. 强制用缓存的 JWKS 重新验签 trustJwt，严禁信任明文 devices 列表
	_, eligible, _, err := m.verifyCachedOfflineTrust(now)
	if err != nil {
		return nil, err
	}
	var matchedDev *OfflineTrustedDevice
	for i := range eligible {
		if eligible[i].DeviceID == did {
			matchedDev = &eligible[i]
			break
		}
	}
	if matchedDev == nil {
		return nil, fmt.Errorf("%w: 设备 %s 不在当前有效离线信任包或允许访问的分组中", ErrOfflineProofInvalid, did)
	}

	// 3. 校验 ECDSA-P256-SHA256 P1363 64 字节 R||S 签名
	canonical := OfflineCanonicalSignPayload(clientID, host, act, cid, did, expUnix, proof.RD)
	if !VerifyOfflineP256(matchedDev.OfflineSignPublicKeyB64, []byte(canonical), proof.Sig) {
		return nil, fmt.Errorf("%w: 手机 P-256 硬件签名校验未通过", ErrOfflineProofInvalid)
	}

	// 4. 原子消费挑战并签发一次性交换码（登录）或本地一次性离线审批票据（高危审批）
	actor := matchedDev.DisplayIdentity()
	var exchangeCode string
	var approvalToken string
	var bindingCopy *offlineApprovalBinding
	var titleCopy string

	m.offline.mu.Lock()
	ch, exists = m.offline.challenges[cid]
	if !exists || ch.Status != "pending" || now.After(ch.ExpiresAt) {
		m.offline.mu.Unlock()
		return nil, ErrOfflineChallengeNotFound
	}

	switch ch.Act {
	case OfflineActionLogin:
		code, rerr := randomB64URLBytes(32)
		if rerr != nil {
			m.offline.mu.Unlock()
			return nil, rerr
		}
		exchangeCode = code
		m.offline.loginExchanges[code] = offlineLoginExchange{
			Subject:   actor,
			ExpiresAt: now.Add(offlineExchangeTTL),
		}
	case OfflineActionApprove:
		if ch.ApprovalBinding == nil {
			m.offline.mu.Unlock()
			return nil, errors.New("离线审批挑战缺少操作绑定元数据")
		}
		rawTok, rerr := randomB64URLBytes(32)
		if rerr != nil {
			m.offline.mu.Unlock()
			return nil, rerr
		}
		approvalToken = OfflineApprovalTokenPrefix + rawTok
		b := *ch.ApprovalBinding
		bindingCopy = &b
		m.approvals.register(trackedTicket{
			TicketID:       approvalToken,
			ActionKey:      b.ActionKey,
			Method:         b.Method,
			Path:           b.Path,
			Actor:          b.Actor,
			TargetResource: b.TargetResource,
			ExpiresAt:      now.Add(offlineApprovalTokenTTL),
			Offline:        true,
		})
	default:
		m.offline.mu.Unlock()
		return nil, fmt.Errorf("%w: 不支持的离线动作 %q", ErrOfflineProofInvalid, ch.Act)
	}

	ch.Status = "verified"
	ch.VerifiedAt = now
	ch.DeviceID = matchedDev.DeviceID
	ch.DeviceName = matchedDev.DeviceName
	ch.Actor = actor
	ch.ExchangeCode = exchangeCode
	ch.ApprovalToken = approvalToken
	titleCopy = ch.Title

	// 仅当调用方携带了匹配的 pollToken（浏览器手动粘贴回填码）时直接在响应返回凭证并标记已领取；
	// 手机直连 cb 时不含 pollToken，凭证留给发起方浏览器通过 poll 领取。
	returnExchange := ""
	returnApproval := ""
	if pollToken != "" && constantTimeEqual(ch.PollToken, pollToken) {
		ch.Claimed = true
		returnExchange = exchangeCode
		returnApproval = approvalToken
	}
	m.offline.mu.Unlock()

	// 5. 落盘记录离线审计事件（待 ZeroGate 恢复后自动回传 /api/v1/offline-audit）
	detail := titleCopy
	if bindingCopy != nil {
		detail = fmt.Sprintf("离线高危审批：%s (%s %s · 目标=%s)", bindingCopy.ActionTitle, bindingCopy.Method, bindingCopy.Path, bindingCopy.TargetResource)
	} else {
		detail = "ZeroGate 失联期间通过手机硬件指纹完成离线应急登录（会话固定 ≤ 30 分钟）"
	}
	m.recordOfflineAudit(OfflineAuditEvent{
		At:          now.Format(time.RFC3339),
		Action:      act,
		Actor:       actor,
		DeviceID:    matchedDev.DeviceID,
		DeviceName:  matchedDev.DeviceName,
		SourceIP:    crypto.ExtractClientIP(r),
		Host:        host,
		ChallengeID: cid,
		Detail:      detail,
	})

	if m.logger != nil {
		m.logger.Warn("zerogate: 已放行离线应急授权（已记入本地待补传审计队列）",
			"action", act, "actor", actor, "deviceId", matchedDev.DeviceID, "deviceName", matchedDev.DeviceName, "cid", cid)
	}

	msg := "AI-Tool 已验证并放行离线应急授权"
	if act == OfflineActionLogin {
		msg = "AI-Tool 已验证并放行离线应急登录（最长 30 分钟）"
	} else if act == OfflineActionApprove {
		msg = "AI-Tool 已验证并放行本次离线高危审批"
	}

	return &OfflineSubmitResult{
		OK:            true,
		Message:       msg,
		CID:           cid,
		Act:           act,
		Status:        "verified",
		DeviceID:      matchedDev.DeviceID,
		DeviceName:    matchedDev.DeviceName,
		Actor:         actor,
		ExchangeCode:  returnExchange,
		ApprovalToken: returnApproval,
	}, nil
}

// PollOfflineChallenge 由发起方浏览器使用 (cid, pollToken) 轮询手机直连回调是否已完成验证。
func (m *Manager) PollOfflineChallenge(cid, pollToken, expectedAct, expectedActor string) (*OfflinePollResult, error) {
	cid = strings.TrimSpace(cid)
	pollToken = strings.TrimSpace(pollToken)
	if cid == "" || pollToken == "" {
		return nil, errors.New("缺少 cid 或 pollToken")
	}
	now := time.Now().UTC()

	m.offline.mu.Lock()
	defer m.offline.mu.Unlock()
	m.offline.pruneLocked(now)

	ch, exists := m.offline.challenges[cid]
	if !exists {
		return &OfflinePollResult{CID: cid, Act: expectedAct, Status: "expired", RemainingSeconds: 0}, nil
	}
	if !constantTimeEqual(ch.PollToken, pollToken) {
		return nil, errors.New("轮询凭证不匹配")
	}
	if expectedAct != "" && ch.Act != expectedAct {
		return nil, errors.New("挑战动作类型不匹配")
	}
	if expectedActor != "" && ch.ApprovalBinding != nil && ch.ApprovalBinding.Actor != "" && ch.ApprovalBinding.Actor != expectedActor {
		return nil, errors.New("无权轮询他人的离线审批挑战")
	}

	if ch.Status == "verified" {
		res := &OfflinePollResult{
			CID:              ch.CID,
			Act:              ch.Act,
			Status:           "verified",
			RemainingSeconds: 0,
			DeviceID:         ch.DeviceID,
			DeviceName:       ch.DeviceName,
			Actor:            ch.Actor,
		}
		if !ch.Claimed {
			ch.Claimed = true
			res.ExchangeCode = ch.ExchangeCode
			res.ApprovalToken = ch.ApprovalToken
		}
		return res, nil
	}

	if now.After(ch.ExpiresAt) {
		delete(m.offline.challenges, cid)
		return &OfflinePollResult{CID: cid, Act: ch.Act, Status: "expired", RemainingSeconds: 0}, nil
	}

	rem := int(time.Until(ch.ExpiresAt).Seconds())
	if rem < 0 {
		rem = 0
	}
	return &OfflinePollResult{
		CID:              ch.CID,
		Act:              ch.Act,
		Status:           "pending",
		RemainingSeconds: rem,
	}, nil
}

// ConsumeOfflineLoginExchange 一次性消费离线应急登录交换码，返回经过手机签名的身份主体。
func (m *Manager) ConsumeOfflineLoginExchange(code string) (string, bool) {
	code = strings.TrimSpace(code)
	if code == "" {
		return "", false
	}
	now := time.Now().UTC()
	m.offline.mu.Lock()
	defer m.offline.mu.Unlock()
	m.offline.pruneLocked(now)

	entry, ok := m.offline.loginExchanges[code]
	if !ok {
		return "", false
	}
	delete(m.offline.loginExchanges, code)
	if now.After(entry.ExpiresAt) {
		return "", false
	}
	subject := strings.TrimSpace(entry.Subject)
	if subject == "" {
		subject = "admin"
	}
	return subject, true
}
