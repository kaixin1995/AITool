// Package clientsync 实现面向可信桌面客户端（如 AIToolManager）的安全凭据下发与本地调用日志回传插件。
//
// 安全基线（公网 HTTPS 场景纵深防御）：
//  1. 专用同步密钥（Bearer 仅作定位哈希，实际请求必须通过 HMAC-SHA256 签名校验）；
//  2. 时间戳窗（±300s）+ Nonce 一次性防重放 + SHA256(Body) 完整性绑定，杜绝篡改与重放；
//  3. 细粒度最小权限 Scope（codex:read / codex:lease / codex:report / codex:usage / google:read / google:lease / google:report / google:usage）；
//  4. 可选客户端 CIDR/IP 白名单 + 独立 IP 防爆破限流（5 次失败锁定 15 分钟）；
//  5. 密钥创建/轮换仅展示一次明文，库内 KeyHash 为 SHA256，SigningSecret 经 Vault 确定性 SIV 加密落库；
//  6. 全量高危审计（ClientSyncAuditLogs）记录每一次凭据下发、轮换回推、日志入库与鉴权失败。
package clientsync

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	// PluginID 插件唯一 ID。
	PluginID = "aitool.clientsync"
	// AdminRoutePrefix 管理后台配置客户端令牌与查看审计的前缀（受 /api JWT + ZeroGate 高危审批保护）。
	AdminRoutePrefix = "/api/admin/client-sync"
	// SyncRoutePrefix 桌面端同步专用入口（独立 HMAC-SHA256 + Nonce 防重放守卫）。
	SyncRoutePrefix = "/sync/v1"

	// HeaderClientID / HeaderTimestamp / HeaderNonce / HeaderSignature 请求签名头。
	HeaderClientID  = "X-Sync-Client-Id"
	HeaderTimestamp = "X-Sync-Timestamp"
	HeaderNonce     = "X-Sync-Nonce"
	HeaderSignature = "X-Sync-Signature"

	// KeyPrefix 同步密钥统一前缀（易于识别与防误填普通 AccessKey）。
	KeyPrefix = "atsync_"

	// 时间漂移容忍窗与 Nonce 防重放保留期。
	maxClockSkew       = 5 * time.Minute
	nonceRetention     = 10 * time.Minute
	maxNonceCache      = 50000
	maxNoncesPerClient = 10000

	// 请求体上限：避免恶意超大包耗尽内存。
	maxSyncBodyBytes = 4 << 20 // 4 MiB

	// 审计日志最大保留条数（避免长期运行膨胀）与定期清理步长。
	maxAuditRetention  = 5000
	auditPruneInterval = 100

	// 匿名无效令牌审计节流窗口（防未鉴权扫接口冲刷合法高危审计日志）。
	anonAuditWindow   = 60 * time.Second
	maxAnonAuditTrack = 4096

	// LastUsedAt/LastUsedIp 写库节流间隔（避免高频请求争抢 SQLite 单写锁）。
	touchLastUsedInterval = 60 * time.Second

	// 批量回传单次上限。
	maxUsageBatchSize = 500
)

// 细粒度权限 Scope 常量。
const (
	ScopeCodexRead    = "codex:read"
	ScopeCodexLease   = "codex:lease"
	ScopeCodexReport  = "codex:report"
	ScopeCodexUsage   = "codex:usage"
	ScopeGoogleRead   = "google:read"
	ScopeGoogleLease  = "google:lease"
	ScopeGoogleReport = "google:report"
	ScopeGoogleUsage  = "google:usage"
)

// AllScopes 全部合法 Scope 定义（有序，供管理端 UI 展示与校验）。
var AllScopes = []string{
	ScopeCodexRead,
	ScopeCodexLease,
	ScopeCodexReport,
	ScopeCodexUsage,
	ScopeGoogleRead,
	ScopeGoogleLease,
	ScopeGoogleReport,
	ScopeGoogleUsage,
}

// DefaultScopes 默认推荐授予 AIToolManager 的最小权限集（Codex + Google 全套）。
var DefaultScopes = []string{
	ScopeCodexRead,
	ScopeCodexLease,
	ScopeCodexReport,
	ScopeCodexUsage,
	ScopeGoogleRead,
	ScopeGoogleLease,
	ScopeGoogleReport,
	ScopeGoogleUsage,
}

var validScopeSet = func() map[string]struct{} {
	m := make(map[string]struct{}, len(AllScopes))
	for _, s := range AllScopes {
		m[s] = struct{}{}
	}
	return m
}()

// ClientRecord ClientSyncClients 表行模型。
type ClientRecord struct {
	ID            string
	Name          string
	KeyPrefix     string
	KeyHash       string
	SigningSecret string
	Scopes        []string
	AllowedCIDRs  []string
	IsEnabled     bool
	LastUsedAt    *time.Time
	LastUsedIP    string
	ExpiresAt     *time.Time
	CreatedAt     time.Time
	UpdatedAt     time.Time
}

// ClientDTO 管理端脱敏展示模型（绝不返回 KeyHash 或 SigningSecret）。
type ClientDTO struct {
	ID           string   `json:"id"`
	Name         string   `json:"name"`
	KeyPrefix    string   `json:"keyPrefix"`
	Scopes       []string `json:"scopes"`
	AllowedCIDRs []string `json:"allowedCidrs"`
	IsEnabled    bool     `json:"isEnabled"`
	LastUsedAt   *string  `json:"lastUsedAt"`
	LastUsedIP   string   `json:"lastUsedIp"`
	ExpiresAt    *string  `json:"expiresAt"`
	CreatedAt    string   `json:"createdAt"`
	UpdatedAt    string   `json:"updatedAt"`
}

// IssuedClientDTO 创建或轮换令牌时的一次性响应（仅本次返回明文 Token，之后不可再查看）。
type IssuedClientDTO struct {
	Client ClientDTO `json:"client"`
	Token  string    `json:"token"`
}

// AuditLogDTO 审计日志展示项。
type AuditLogDTO struct {
	ID         string  `json:"id"`
	ClientID   *string `json:"clientId"`
	ClientName string  `json:"clientName"`
	Action     string  `json:"action"`
	Provider   string  `json:"provider"`
	AccountID  *string `json:"accountId"`
	RemoteIP   string  `json:"remoteIp"`
	Success    bool    `json:"success"`
	Detail     string  `json:"detail"`
	CreatedAt  string  `json:"createdAt"`
}

// NormalizeScopes 归一化并校验 Scope 列表（去重/保序/拒绝未知值）。
func NormalizeScopes(raw []string) ([]string, error) {
	if len(raw) == 0 {
		return nil, fmt.Errorf("至少选择一个权限范围")
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		s := strings.ToLower(strings.TrimSpace(item))
		if s == "" {
			continue
		}
		if _, ok := validScopeSet[s]; !ok {
			return nil, fmt.Errorf("不支持的权限范围: %s", item)
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("至少选择一个权限范围")
	}
	return out, nil
}

// NormalizeCIDRs 校验并归一化 IP / CIDR 白名单（空列表表示不限制来源 IP）。
func NormalizeCIDRs(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, entry := range raw {
		s := strings.TrimSpace(entry)
		if s == "" {
			continue
		}
		if strings.Contains(s, "/") {
			if _, ipNet, err := net.ParseCIDR(s); err != nil || ipNet == nil {
				return nil, fmt.Errorf("无效的 CIDR 网段: %s", entry)
			} else {
				s = ipNet.String()
			}
		} else {
			ip := net.ParseIP(s)
			if ip == nil {
				return nil, fmt.Errorf("无效的 IP 地址: %s", entry)
			}
			s = ip.String()
		}
		if _, dup := seen[s]; !dup {
			seen[s] = struct{}{}
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out, nil
}

// MatchCIDRList 检查 remoteIP 是否匹配白名单（空白名单默认放行）。
func MatchCIDRList(remoteIP string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	ip := net.ParseIP(strings.TrimSpace(remoteIP))
	if ip == nil {
		return false
	}
	for _, rule := range allowed {
		r := strings.TrimSpace(rule)
		if r == "" {
			continue
		}
		if strings.Contains(r, "/") {
			if _, ipNet, err := net.ParseCIDR(r); err == nil && ipNet != nil && ipNet.Contains(ip) {
				return true
			}
			continue
		}
		if target := net.ParseIP(r); target != nil && target.Equal(ip) {
			return true
		}
	}
	return false
}

// GenerateSyncToken 生成高熵同步令牌：atsync_<keyIdHex12>.<secretBase64Url43>（总计 >= 256 bit 熵）。
func GenerateSyncToken() (plainToken, keyPrefix, keyHash, signingSecret string, err error) {
	idBytes := make([]byte, 6)
	secretBytes := make([]byte, 32)
	if _, err = rand.Read(idBytes); err != nil {
		return "", "", "", "", err
	}
	if _, err = rand.Read(secretBytes); err != nil {
		return "", "", "", "", err
	}
	keyID := hex.EncodeToString(idBytes)
	secretPart := base64.RawURLEncoding.EncodeToString(secretBytes)
	plainToken = KeyPrefix + keyID + "." + secretPart
	keyPrefix = KeyPrefix + keyID
	keyHash = HashToken(plainToken)
	// SigningSecret 直接保存派生自完整令牌的 32 字节 HMAC 密钥（Base64URL），
	// 与客户端由 plainToken 确定性派生的签名密钥完全一致，无需明文保存 plainToken。
	signingSecret = DeriveSigningKeyBase64(plainToken)
	return plainToken, keyPrefix, keyHash, signingSecret, nil
}

// HashToken 计算同步令牌的 SHA-256 大写 hex 摘要（用于数据库唯一查找与恒定时间比对）。
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(token)))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}

// DeriveSigningKeyBase64 由完整同步令牌确定性派生 32 字节 HMAC 签名密钥（Base64URL 编码）。
// 服务端仅保存该派生密钥（经 Vault 加密），客户端在内存中按同一算法派生，两者都能计算/验证请求签名。
func DeriveSigningKeyBase64(plainToken string) string {
	mac := hmac.New(sha256.New, []byte("aitool:client-sync:hmac-key:v1"))
	_, _ = mac.Write([]byte(strings.TrimSpace(plainToken)))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

// ComputeRequestSignature 计算规范化请求签名：
// HMAC-SHA256(signingKey, "v1\nMETHOD\nPATH_AND_QUERY\nTIMESTAMP\nNONCE\nLOWER_HEX_SHA256(BODY)") -> hex lowercase。
func ComputeRequestSignature(signingKeyBase64, method, pathWithQuery, timestamp, nonce string, body []byte) (string, error) {
	key, err := base64.RawURLEncoding.DecodeString(strings.TrimSpace(signingKeyBase64))
	if err != nil || len(key) < 16 {
		return "", errors.New("invalid signing key")
	}
	bodySum := sha256.Sum256(body)
	canonical := strings.Join([]string{
		"v1",
		strings.ToUpper(strings.TrimSpace(method)),
		pathWithQuery,
		strings.TrimSpace(timestamp),
		strings.TrimSpace(nonce),
		hex.EncodeToString(bodySum[:]),
	}, "\n")
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write([]byte(canonical))
	return hex.EncodeToString(mac.Sum(nil)), nil
}

// VerifyRequestSignature 恒定时间比对请求 HMAC 签名。
func VerifyRequestSignature(signingKeyBase64, method, pathWithQuery, timestamp, nonce string, body []byte, providedHex string) bool {
	expected, err := ComputeRequestSignature(signingKeyBase64, method, pathWithQuery, timestamp, nonce, body)
	if err != nil {
		return false
	}
	provided := strings.ToLower(strings.TrimSpace(providedHex))
	if len(provided) != len(expected) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(expected), []byte(provided)) == 1
}

// nonceConsumeStatus Nonce 消费状态（Fail-Closed：缓存满时拒绝而非随机淘汰未过期 Nonce）。
type nonceConsumeStatus int

const (
	nonceAccepted nonceConsumeStatus = iota
	nonceReplayed
	nonceCapacityExceeded
)

type nonceEntry struct {
	clientKey string
	expiresAt time.Time
}

// nonceTracker 进程内一次性 Nonce 防重放缓存（有界容量 + 过期淘汰 + Fail-Closed 永不驱逐未过期 Nonce）。
type nonceTracker struct {
	mu          sync.Mutex
	entries     map[string]nonceEntry
	clientCount map[string]int
}

func newNonceTracker() *nonceTracker {
	return &nonceTracker{
		entries:     make(map[string]nonceEntry, 256),
		clientCount: make(map[string]int, 16),
	}
}

func (n *nonceTracker) purgeExpiredLocked(now time.Time) {
	for k, ent := range n.entries {
		if !ent.expiresAt.After(now) {
			delete(n.entries, k)
			if cnt := n.clientCount[ent.clientKey] - 1; cnt <= 0 {
				delete(n.clientCount, ent.clientKey)
			} else {
				n.clientCount[ent.clientKey] = cnt
			}
		}
	}
}

// IsUsed 只读预检 Nonce 是否已被消费（在读取大请求体之前拦截重放）。
func (n *nonceTracker) IsUsed(key string, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if ent, exists := n.entries[key]; exists && ent.expiresAt.After(now) {
		return true
	}
	return false
}

// Consume 原子消费 nonce：首次返回 nonceAccepted，重复返回 nonceReplayed，未过期缓存满返回 nonceCapacityExceeded。
func (n *nonceTracker) Consume(clientKey, nonce string, now time.Time) nonceConsumeStatus {
	key := clientKey + ":" + nonce
	n.mu.Lock()
	defer n.mu.Unlock()
	if len(n.entries) > 2048 {
		n.purgeExpiredLocked(now)
	}
	if ent, exists := n.entries[key]; exists && ent.expiresAt.After(now) {
		return nonceReplayed
	}
	if len(n.entries) >= maxNonceCache || n.clientCount[clientKey] >= maxNoncesPerClient {
		n.purgeExpiredLocked(now)
		if len(n.entries) >= maxNonceCache || n.clientCount[clientKey] >= maxNoncesPerClient {
			// 绝不随机删除未过期 Nonce，保持防重放语义 Fail-Closed。
			return nonceCapacityExceeded
		}
	}
	n.entries[key] = nonceEntry{
		clientKey: clientKey,
		expiresAt: now.Add(nonceRetention),
	}
	n.clientCount[clientKey]++
	return nonceAccepted
}

func isValidNonceFormat(s string) bool {
	if len(s) < 12 || len(s) > 128 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
	}
	return true
}

func isValidHexSignatureFormat(s string) bool {
	if len(s) != 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

// ---- 存储操作 ----

type lastUsedMemo struct {
	at time.Time
	ip string
}

type Store struct {
	Writer *sql.DB
	Reader *sql.DB
	Now    func() time.Time
	Logger *slog.Logger

	auditWrites  atomic.Int64
	touchMu      sync.Mutex
	touchCache   map[string]lastUsedMemo
	anonAuditMu  sync.Mutex
	anonAuditMap map[string]time.Time
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

func (s *Store) ListClients(ctx context.Context) ([]ClientRecord, error) {
	rows, err := s.Reader.QueryContext(ctx, `SELECT Id, Name, KeyPrefix, KeyHash, SigningSecret, ScopesJson, AllowedCidrsJson,
		IsEnabled, LastUsedAt, LastUsedIp, ExpiresAt, CreatedAt, UpdatedAt
		FROM ClientSyncClients ORDER BY CreatedAt DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ClientRecord
	for rows.Next() {
		rec, err := scanClientRecord(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

func (s *Store) FindByID(ctx context.Context, id string) (*ClientRecord, error) {
	row := s.Reader.QueryRowContext(ctx, `SELECT Id, Name, KeyPrefix, KeyHash, SigningSecret, ScopesJson, AllowedCidrsJson,
		IsEnabled, LastUsedAt, LastUsedIp, ExpiresAt, CreatedAt, UpdatedAt
		FROM ClientSyncClients WHERE Id=? COLLATE NOCASE`, id)
	rec, err := scanClientRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) FindByKeyHash(ctx context.Context, keyHash string) (*ClientRecord, error) {
	row := s.Reader.QueryRowContext(ctx, `SELECT Id, Name, KeyPrefix, KeyHash, SigningSecret, ScopesJson, AllowedCidrsJson,
		IsEnabled, LastUsedAt, LastUsedIp, ExpiresAt, CreatedAt, UpdatedAt
		FROM ClientSyncClients WHERE KeyHash=? LIMIT 1`, keyHash)
	rec, err := scanClientRecord(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *Store) CreateClient(ctx context.Context, name string, scopes, cidrs []string, expiresAt *time.Time) (ClientRecord, string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return ClientRecord{}, "", fmt.Errorf("客户端名称不能为空")
	}
	if len(name) > 120 {
		return ClientRecord{}, "", fmt.Errorf("客户端名称长度不能超过 120 字符")
	}
	normScopes, err := NormalizeScopes(scopes)
	if err != nil {
		return ClientRecord{}, "", err
	}
	normCIDRs, err := NormalizeCIDRs(cidrs)
	if err != nil {
		return ClientRecord{}, "", err
	}
	plainToken, prefix, keyHash, signingSecret, err := GenerateSyncToken()
	if err != nil {
		return ClientRecord{}, "", err
	}
	now := s.now()
	id := strings.ToLower(uuid.NewString())
	scopesJSON, _ := json.Marshal(normScopes)
	cidrsJSON, _ := json.Marshal(normCIDRs)
	var expArg any
	if expiresAt != nil {
		expArg = domain.FormatDbTime(*expiresAt)
	}
	_, err = s.Writer.ExecContext(ctx, `INSERT INTO ClientSyncClients
		(Id, Name, KeyPrefix, KeyHash, SigningSecret, ScopesJson, AllowedCidrsJson, IsEnabled, LastUsedAt, LastUsedIp, ExpiresAt, CreatedAt, UpdatedAt)
		VALUES (?,?,?,?,?,?,?,?,NULL,NULL,?,?,?)`,
		id, name, prefix, keyHash, storage.SealText(signingSecret), string(scopesJSON), string(cidrsJSON),
		1, expArg, domain.FormatDbTime(now), domain.FormatDbTime(now))
	if err != nil {
		return ClientRecord{}, "", err
	}
	rec := ClientRecord{
		ID: id, Name: name, KeyPrefix: prefix, KeyHash: keyHash, SigningSecret: signingSecret,
		Scopes: normScopes, AllowedCIDRs: normCIDRs, IsEnabled: true,
		ExpiresAt: expiresAt, CreatedAt: now, UpdatedAt: now,
	}
	return rec, plainToken, nil
}

func (s *Store) UpdateClient(ctx context.Context, id string, name string, scopes, cidrs []string, isEnabled bool, expiresAt *time.Time) (*ClientRecord, error) {
	existing, err := s.FindByID(ctx, id)
	if err != nil || existing == nil {
		return nil, err
	}
	name = strings.TrimSpace(name)
	if name == "" {
		return nil, fmt.Errorf("客户端名称不能为空")
	}
	if len(name) > 120 {
		return nil, fmt.Errorf("客户端名称长度不能超过 120 字符")
	}
	normScopes, err := NormalizeScopes(scopes)
	if err != nil {
		return nil, err
	}
	normCIDRs, err := NormalizeCIDRs(cidrs)
	if err != nil {
		return nil, err
	}
	now := s.now()
	scopesJSON, _ := json.Marshal(normScopes)
	cidrsJSON, _ := json.Marshal(normCIDRs)
	var expArg any
	if expiresAt != nil {
		expArg = domain.FormatDbTime(*expiresAt)
	}
	enabledInt := 0
	if isEnabled {
		enabledInt = 1
	}
	_, err = s.Writer.ExecContext(ctx, `UPDATE ClientSyncClients
		SET Name=?, ScopesJson=?, AllowedCidrsJson=?, IsEnabled=?, ExpiresAt=?, UpdatedAt=?
		WHERE Id=? COLLATE NOCASE`,
		name, string(scopesJSON), string(cidrsJSON), enabledInt, expArg, domain.FormatDbTime(now), existing.ID)
	if err != nil {
		return nil, err
	}
	existing.Name = name
	existing.Scopes = normScopes
	existing.AllowedCIDRs = normCIDRs
	existing.IsEnabled = isEnabled
	existing.ExpiresAt = expiresAt
	existing.UpdatedAt = now
	return existing, nil
}

func (s *Store) RotateClientToken(ctx context.Context, id string) (*ClientRecord, string, error) {
	existing, err := s.FindByID(ctx, id)
	if err != nil || existing == nil {
		return nil, "", err
	}
	plainToken, prefix, keyHash, signingSecret, err := GenerateSyncToken()
	if err != nil {
		return nil, "", err
	}
	now := s.now()
	_, err = s.Writer.ExecContext(ctx, `UPDATE ClientSyncClients
		SET KeyPrefix=?, KeyHash=?, SigningSecret=?, UpdatedAt=?
		WHERE Id=? COLLATE NOCASE`,
		prefix, keyHash, storage.SealText(signingSecret), domain.FormatDbTime(now), existing.ID)
	if err != nil {
		return nil, "", err
	}
	existing.KeyPrefix = prefix
	existing.KeyHash = keyHash
	existing.SigningSecret = signingSecret
	existing.UpdatedAt = now
	return existing, plainToken, nil
}

func (s *Store) DeleteClient(ctx context.Context, id string) (bool, error) {
	res, err := s.Writer.ExecContext(ctx, `DELETE FROM ClientSyncClients WHERE Id=? COLLATE NOCASE`, id)
	if err != nil {
		return false, err
	}
	n, _ := res.RowsAffected()
	return n > 0, nil
}

func (s *Store) TouchLastUsed(ctx context.Context, id, remoteIP string) {
	now := s.now()
	ip := strings.TrimSpace(remoteIP)
	key := strings.ToLower(strings.TrimSpace(id))

	s.touchMu.Lock()
	if s.touchCache == nil {
		s.touchCache = make(map[string]lastUsedMemo, 16)
	}
	if memo, ok := s.touchCache[key]; ok && memo.ip == ip && now.Sub(memo.at) < touchLastUsedInterval {
		s.touchMu.Unlock()
		return
	}
	s.touchCache[key] = lastUsedMemo{at: now, ip: ip}
	s.touchMu.Unlock()

	_, _ = s.Writer.ExecContext(ctx, `UPDATE ClientSyncClients SET LastUsedAt=?, LastUsedIp=? WHERE Id=? COLLATE NOCASE`,
		domain.FormatDbTime(now), ip, id)
}

func (s *Store) allowAnonAudit(remoteIP string, now time.Time) bool {
	ip := strings.TrimSpace(remoteIP)
	if ip == "" {
		ip = "unknown"
	}
	s.anonAuditMu.Lock()
	defer s.anonAuditMu.Unlock()
	if s.anonAuditMap == nil {
		s.anonAuditMap = make(map[string]time.Time, 64)
	}
	if last, ok := s.anonAuditMap[ip]; ok && now.Sub(last) < anonAuditWindow {
		return false
	}
	if len(s.anonAuditMap) >= maxAnonAuditTrack {
		for k, t := range s.anonAuditMap {
			if now.Sub(t) >= anonAuditWindow {
				delete(s.anonAuditMap, k)
			}
		}
		if len(s.anonAuditMap) >= maxAnonAuditTrack {
			// 分布式扫描风暴保护：表满时跳过匿名审计落库，避免顶掉已认证高危审计日志。
			return false
		}
	}
	s.anonAuditMap[ip] = now
	return true
}

func (s *Store) AppendAudit(ctx context.Context, clientID *string, clientName, action, provider string, accountID *string, remoteIP string, success bool, detail string) {
	if s.Writer == nil {
		return
	}
	now := s.now()
	// 未识别客户端的匿名失败按 IP 节流，防止扫描流量写爆 SQLite 并把真实凭据下发审计顶出保留窗。
	if (clientID == nil || strings.TrimSpace(*clientID) == "") && !success && action == "auth_failed" {
		if !s.allowAnonAudit(remoteIP, now) {
			return
		}
	}
	if len(detail) > 950 {
		detail = detail[:950] + "…"
	}
	var cidArg, aidArg any
	if clientID != nil && strings.TrimSpace(*clientID) != "" {
		cidArg = *clientID
	}
	if accountID != nil && strings.TrimSpace(*accountID) != "" {
		aidArg = *accountID
	}
	okInt := 0
	if success {
		okInt = 1
	}
	_, err := s.Writer.ExecContext(ctx, `INSERT INTO ClientSyncAuditLogs
		(Id, ClientId, ClientName, Action, Provider, AccountId, RemoteIp, Success, Detail, CreatedAt)
		VALUES (?,?,?,?,?,?,?,?,?,?)`,
		strings.ToLower(uuid.NewString()), cidArg, clientName, action, provider, aidArg,
		strings.TrimSpace(remoteIP), okInt, detail, domain.FormatDbTime(now))
	if err != nil && s.Logger != nil {
		s.Logger.Warn("clientsync: 写入审计日志失败", "error", err)
		return
	}
	// 每写入 auditPruneInterval 条执行一次轻量截断，避免每次写审计都触发全表排序删除。
	if s.auditWrites.Add(1)%auditPruneInterval == 0 {
		_, _ = s.Writer.ExecContext(ctx, `DELETE FROM ClientSyncAuditLogs WHERE Id IN (
			SELECT Id FROM ClientSyncAuditLogs ORDER BY CreatedAt DESC LIMIT -1 OFFSET ?
		)`, maxAuditRetention)
	}
}

func (s *Store) ListAudits(ctx context.Context, limit int) ([]AuditLogDTO, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.Reader.QueryContext(ctx, `SELECT Id, ClientId, ClientName, Action, Provider, AccountId, RemoteIp, Success, Detail, CreatedAt
		FROM ClientSyncAuditLogs ORDER BY CreatedAt DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]AuditLogDTO, 0, limit)
	for rows.Next() {
		var item AuditLogDTO
		var cid, aid, created sql.NullString
		var okInt int
		if err := rows.Scan(&item.ID, &cid, &item.ClientName, &item.Action, &item.Provider, &aid, &item.RemoteIP, &okInt, &item.Detail, &created); err != nil {
			return nil, err
		}
		if cid.Valid && strings.TrimSpace(cid.String) != "" {
			v := cid.String
			item.ClientID = &v
		}
		if aid.Valid && strings.TrimSpace(aid.String) != "" {
			v := aid.String
			item.AccountID = &v
		}
		item.Success = okInt != 0
		if t := parseStoredTime(created); t != nil {
			item.CreatedAt = domain.FormatDbTimeJSON(*t)
		} else {
			item.CreatedAt = created.String
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

type rowScanner interface{ Scan(dest ...any) error }

func scanClientRecord(rs rowScanner) (ClientRecord, error) {
	var rec ClientRecord
	var scopesJSON, cidrsJSON string
	var enabledInt int
	var lastUsedAt, lastUsedIP, expiresAt, createdAt, updatedAt sql.NullString
	if err := rs.Scan(&rec.ID, &rec.Name, &rec.KeyPrefix, &rec.KeyHash, &rec.SigningSecret,
		&scopesJSON, &cidrsJSON, &enabledInt, &lastUsedAt, &lastUsedIP, &expiresAt, &createdAt, &updatedAt); err != nil {
		return ClientRecord{}, err
	}
	_ = json.Unmarshal([]byte(scopesJSON), &rec.Scopes)
	_ = json.Unmarshal([]byte(cidrsJSON), &rec.AllowedCIDRs)
	if rec.Scopes == nil {
		rec.Scopes = []string{}
	}
	if rec.AllowedCIDRs == nil {
		rec.AllowedCIDRs = []string{}
	}
	rec.IsEnabled = enabledInt != 0
	rec.LastUsedAt = parseStoredTime(lastUsedAt)
	rec.LastUsedIP = lastUsedIP.String
	rec.ExpiresAt = parseStoredTime(expiresAt)
	if t := parseStoredTime(createdAt); t != nil {
		rec.CreatedAt = *t
	}
	if t := parseStoredTime(updatedAt); t != nil {
		rec.UpdatedAt = *t
	}
	return rec, nil
}

func (r ClientRecord) ToDTO() ClientDTO {
	var lastUsed, exp *string
	if r.LastUsedAt != nil {
		s := domain.FormatDbTimeJSON(*r.LastUsedAt)
		lastUsed = &s
	}
	if r.ExpiresAt != nil {
		s := domain.FormatDbTimeJSON(*r.ExpiresAt)
		exp = &s
	}
	scopes := append([]string(nil), r.Scopes...)
	if scopes == nil {
		scopes = []string{}
	}
	cidrs := append([]string(nil), r.AllowedCIDRs...)
	if cidrs == nil {
		cidrs = []string{}
	}
	return ClientDTO{
		ID:           r.ID,
		Name:         r.Name,
		KeyPrefix:    r.KeyPrefix,
		Scopes:       scopes,
		AllowedCIDRs: cidrs,
		IsEnabled:    r.IsEnabled,
		LastUsedAt:   lastUsed,
		LastUsedIP:   r.LastUsedIP,
		ExpiresAt:    exp,
		CreatedAt:    domain.FormatDbTimeJSON(r.CreatedAt),
		UpdatedAt:    domain.FormatDbTimeJSON(r.UpdatedAt),
	}
}

func (r ClientRecord) HasScope(scope string) bool {
	for _, s := range r.Scopes {
		if strings.EqualFold(s, scope) {
			return true
		}
	}
	return false
}

func parseStoredTime(v sql.NullString) *time.Time {
	if !v.Valid || strings.TrimSpace(v.String) == "" {
		return nil
	}
	t, err := domain.ParseDbStoredText(v.String)
	if err != nil {
		return nil
	}
	return &t.Time
}

// ---- 请求体读取与认证上下文 ----

type ctxKeyClient struct{}
type ctxKeyBody struct{}

func clientFromContext(ctx context.Context) *ClientRecord {
	if v, ok := ctx.Value(ctxKeyClient{}).(*ClientRecord); ok {
		return v
	}
	return nil
}

func bodyFromContext(ctx context.Context) []byte {
	if v, ok := ctx.Value(ctxKeyBody{}).([]byte); ok {
		return v
	}
	return nil
}

// syncAuthMiddleware 执行 5 层安全校验（全部元数据鉴权必须在读取 Body 之前完成，杜绝未认证 4 MiB 内存耗尽攻击）：
//  1. 独立 IP 防爆破限流（防枚举与撞库）；
//  2. Bearer 令牌哈希查表 + 启停 / 过期 / IP 白名单 / 客户端 ID 校验；
//  3. 时间戳漂移窗（±5 分钟）+ Nonce/Signature 格式与重放预检；
//  4. 受限读取请求体（上限 4 MiB）；
//  5. HMAC-SHA256 全请求签名校验 + Nonce 原子一次性消费（Fail-Closed）。
func (p *Plugin) syncAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteIP := crypto.ExtractClientIP(r)
		if p.limiter != nil && remoteIP != "" {
			if rem := p.limiter.CheckLocked(remoteIP); rem != nil {
				w.Header().Set("Retry-After", strconv.Itoa(*rem))
				writeSyncError(w, http.StatusTooManyRequests, fmt.Sprintf("同步认证失败次数过多，IP 已临时锁定 %d 秒", *rem), "rate_limited")
				return
			}
		}

		token := extractBearerToken(r.Header.Get("Authorization"))
		if !strings.HasPrefix(token, KeyPrefix) || len(token) > 512 {
			p.recordAuthFailure(r.Context(), nil, "unknown", remoteIP, "missing_or_invalid_bearer")
			writeSyncError(w, http.StatusUnauthorized, "缺少有效的同步授权令牌", "invalid_sync_token")
			return
		}

		client, err := p.store.FindByKeyHash(r.Context(), HashToken(token))
		if err != nil {
			writeSyncError(w, http.StatusInternalServerError, "同步认证服务异常", "internal_error")
			return
		}
		if client == nil {
			p.recordAuthFailure(r.Context(), nil, "unknown", remoteIP, "token_not_found")
			writeSyncError(w, http.StatusUnauthorized, "同步授权令牌无效或已吊销", "invalid_sync_token")
			return
		}
		if !client.IsEnabled {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "client_disabled")
			writeSyncError(w, http.StatusForbidden, "同步客户端已被禁用", "client_disabled")
			return
		}
		now := p.now()
		if client.ExpiresAt != nil && !client.ExpiresAt.After(now) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "client_expired")
			writeSyncError(w, http.StatusForbidden, "同步授权令牌已过期", "token_expired")
			return
		}
		if !MatchCIDRList(remoteIP, client.AllowedCIDRs) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "ip_not_allowed")
			writeSyncError(w, http.StatusForbidden, "来源 IP 不在允许白名单内", "ip_forbidden")
			return
		}

		// 若客户端携带 X-Sync-Client-Id，必须与查到的客户端 ID 一致
		if hdrID := strings.TrimSpace(r.Header.Get(HeaderClientID)); hdrID != "" && !strings.EqualFold(hdrID, client.ID) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "client_id_mismatch")
			writeSyncError(w, http.StatusUnauthorized, "客户端标识不匹配", "invalid_signature")
			return
		}

		tsStr := strings.TrimSpace(r.Header.Get(HeaderTimestamp))
		nonce := strings.TrimSpace(r.Header.Get(HeaderNonce))
		sig := strings.TrimSpace(r.Header.Get(HeaderSignature))
		if tsStr == "" || nonce == "" || sig == "" {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "missing_signature_headers")
			writeSyncError(w, http.StatusUnauthorized, "缺少请求签名头（X-Sync-Timestamp / X-Sync-Nonce / X-Sync-Signature）", "missing_signature")
			return
		}
		if !isValidNonceFormat(nonce) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "invalid_nonce_format")
			writeSyncError(w, http.StatusUnauthorized, "请求 Nonce 格式无效", "invalid_nonce")
			return
		}
		if !isValidHexSignatureFormat(sig) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "invalid_signature_format")
			writeSyncError(w, http.StatusUnauthorized, "请求签名格式无效", "invalid_signature")
			return
		}
		tsSec, err := strconv.ParseInt(tsStr, 10, 64)
		if err != nil {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "invalid_timestamp")
			writeSyncError(w, http.StatusUnauthorized, "请求时间戳无效", "invalid_timestamp")
			return
		}
		skew := now.Sub(time.Unix(tsSec, 0))
		if skew < -maxClockSkew || skew > maxClockSkew {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "timestamp_out_of_window")
			writeSyncError(w, http.StatusUnauthorized, "请求时间戳超出允许漂移范围，请校对本机时钟", "timestamp_expired")
			return
		}

		clientKey := strings.ToLower(client.ID)
		if p.nonces.IsUsed(clientKey+":"+nonce, now) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "nonce_replayed")
			writeSyncError(w, http.StatusUnauthorized, "检测到重放请求", "replay_detected")
			return
		}

		// 已通过客户端身份、CIDR 白名单与时间窗校验后，再受限读取请求体（上限 maxSyncBodyBytes）
		var bodyBytes []byte
		if r.Body != nil {
			limited := http.MaxBytesReader(w, r.Body, maxSyncBodyBytes)
			bodyBytes, err = io.ReadAll(limited)
			_ = r.Body.Close()
			if err != nil {
				writeSyncError(w, http.StatusRequestEntityTooLarge, "请求体超过上限", "payload_too_large")
				return
			}
			r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
		}

		pathWithQuery := r.URL.RequestURI()
		if !VerifyRequestSignature(client.SigningSecret, r.Method, pathWithQuery, tsStr, nonce, bodyBytes, sig) {
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "signature_mismatch")
			writeSyncError(w, http.StatusUnauthorized, "请求签名校验失败", "invalid_signature")
			return
		}

		switch p.nonces.Consume(clientKey, nonce, now) {
		case nonceReplayed:
			p.recordAuthFailure(r.Context(), &client.ID, client.Name, remoteIP, "nonce_replayed")
			writeSyncError(w, http.StatusUnauthorized, "检测到重放请求", "replay_detected")
			return
		case nonceCapacityExceeded:
			p.store.AppendAudit(r.Context(), &client.ID, client.Name, "auth_throttled", "", nil, remoteIP, false, "nonce_cache_full")
			w.Header().Set("Retry-After", "30")
			writeSyncError(w, http.StatusTooManyRequests, "同步防重放队列已满，请稍后重试", "rate_limited")
			return
		}

		if p.limiter != nil && remoteIP != "" {
			p.limiter.RecordSuccess(remoteIP)
		}
		p.store.TouchLastUsed(r.Context(), client.ID, remoteIP)

		ctx := context.WithValue(r.Context(), ctxKeyClient{}, client)
		ctx = context.WithValue(ctx, ctxKeyBody{}, bodyBytes)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func (p *Plugin) requireScope(scope string) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			c := clientFromContext(r.Context())
			if c == nil || !c.HasScope(scope) {
				remoteIP := crypto.ExtractClientIP(r)
				var cid *string
				cname := "unknown"
				if c != nil {
					cid = &c.ID
					cname = c.Name
				}
				p.store.AppendAudit(r.Context(), cid, cname, "scope_denied", "", nil, remoteIP, false, "missing scope "+scope)
				writeSyncError(w, http.StatusForbidden, "当前同步令牌未授予权限: "+scope, "insufficient_scope")
				return
			}
			next.ServeHTTP(w, r)
		})
	}
}

func (p *Plugin) recordAuthFailure(ctx context.Context, clientID *string, clientName, remoteIP, reason string) {
	if p.limiter != nil && remoteIP != "" {
		p.limiter.RecordFailure(remoteIP)
	}
	p.store.AppendAudit(ctx, clientID, clientName, "auth_failed", "", nil, remoteIP, false, reason)
}

func extractBearerToken(authHeader string) string {
	h := strings.TrimSpace(authHeader)
	if len(h) < 7 || !strings.EqualFold(h[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

func writeSyncJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeSyncError(w http.ResponseWriter, status int, message, code string) {
	writeSyncJSON(w, status, domain.Failure(message, code))
}

// Unused import guard for chi.
var _ chi.Router
