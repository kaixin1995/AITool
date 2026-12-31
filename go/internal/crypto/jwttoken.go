package crypto

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

// JWTOptions 对齐 appsettings Jwt 节。
type JWTOptions struct {
	Issuer             string
	Audience           string
	SigningKey         string // ≥32 字节
	AccessTokenMinutes int
	RefreshTokenDays   int
}

// TokenPair access+refresh 对（.NET TokenPair 语义）。
type TokenPair struct {
	AccessToken           string    `json:"accessToken"`
	RefreshToken          string    `json:"refreshToken"`
	AccessTokenExpiresAt  time.Time `json:"accessTokenExpiresAt"`
	RefreshTokenExpiresAt time.Time `json:"refreshTokenExpiresAt"`
}

// JWTService HS256 签发/校验 + RefreshToken 持久化轮换（单飞串行消费，跨请求原子）。
type JWTService struct {
	opts     JWTOptions
	keyBytes []byte
	db       *sql.DB // writer

	mu             sync.Mutex
	lastCleanupUtc atomic.Int64
}

// NewJWTService 校验密钥长度并构建。
func NewJWTService(opts JWTOptions, writer *sql.DB) (*JWTService, error) {
	if len([]byte(opts.SigningKey)) < 32 {
		return nil, fmt.Errorf("crypto: Jwt:SigningKey 长度不足（当前 %d 字节，至少 32 字节/256 位）", len([]byte(opts.SigningKey)))
	}
	if opts.AccessTokenMinutes < 1 {
		opts.AccessTokenMinutes = 15
	}
	if opts.RefreshTokenDays < 1 {
		opts.RefreshTokenDays = 7
	}
	return &JWTService{opts: opts, keyBytes: []byte(opts.SigningKey), db: writer}, nil
}

// Claims 校验通过后的访问令牌身份。
type Claims struct {
	Subject string
	Expires time.Time
}

// ParseAccessToken 校验 access token（签名/签发者/受众/有效期）。
func (s *JWTService) ParseAccessToken(token string) (*Claims, error) {
	return s.ParseAccessTokenAt(token, time.Now())
}

// ParseAccessTokenAt 指定当前时刻校验（黄金夹具静态时间戳用；生产走 ParseAccessToken）。
func (s *JWTService) ParseAccessTokenAt(token string, now time.Time) (*Claims, error) {
	parsed, err := jwt.Parse(token, func(t *jwt.Token) (any, error) {
		if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
			return nil, fmt.Errorf("非预期签名算法 %v", t.Header["alg"])
		}
		return s.keyBytes, nil
	}, jwt.WithIssuer(s.opts.Issuer), jwt.WithAudience(s.opts.Audience),
		jwt.WithValidMethods([]string{"HS256"}), jwt.WithLeeway(30*time.Second), jwt.WithTimeFunc(func() time.Time { return now }))
	if err != nil || !parsed.Valid {
		return nil, fmt.Errorf("crypto: access token 无效: %w", err)
	}
	claims, ok := parsed.Claims.(jwt.MapClaims)
	if !ok {
		return nil, fmt.Errorf("crypto: claims 形态异常")
	}
	sub, _ := claims["sub"].(string)
	var exp time.Time
	if e, err := claims.GetExpirationTime(); err == nil && e != nil {
		exp = e.Time
	}
	return &Claims{Subject: sub, Expires: exp}, nil
}

// IssueTokens 签发新 token 对并持久化 refresh（串行化 + 惰性清理）。
func (s *JWTService) IssueTokens(ctx context.Context, subjectID string) (TokenPair, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.issueLocked(ctx, subjectID)
}

const maxEmergencySessionTTL = 30 * time.Minute

// IssueEmergencyTokens 签发 ZeroGate 失联离线应急短期会话令牌：
// 严格上限 30 分钟且不签发 RefreshToken，防止离线应急会话被静默续期。
func (s *JWTService) IssueEmergencyTokens(subjectID string, ttl time.Duration) (TokenPair, error) {
	if ttl <= 0 || ttl > maxEmergencySessionTTL {
		ttl = maxEmergencySessionTTL
	}
	now := time.Now()
	accessExp := now.Add(ttl)
	claims := jwt.MapClaims{
		"sub":               subjectID,
		"name":              "admin",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name": "admin",
		"jti":               newGuidN(),
		"nbf":               now.Unix(),
		"exp":               accessExp.Unix(),
		"iss":               s.opts.Issuer,
		"aud":               s.opts.Audience,
		"amr":               []string{"zg_offline"},
		"offline_emergency": true,
	}
	access, err := jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.keyBytes)
	if err != nil {
		return TokenPair{}, err
	}
	return TokenPair{
		AccessToken:           access,
		RefreshToken:          "",
		AccessTokenExpiresAt:  accessExp,
		RefreshTokenExpiresAt: accessExp,
	}, nil
}

// issueLocked 已持锁的签发实现（Refresh 轮换复用，避免互斥锁重入死锁）。
func (s *JWTService) issueLocked(ctx context.Context, subjectID string) (TokenPair, error) {
	if err := s.cleanupExpiredIfNeeded(ctx); err != nil {
		return TokenPair{}, err // 写库失败必须报错（refresh 持久化是轮换安全的前提）
	}
	now := time.Now()
	accessExp := now.Add(time.Duration(s.opts.AccessTokenMinutes) * time.Minute)
	refreshExp := now.AddDate(0, 0, s.opts.RefreshTokenDays)

	access, err := s.buildAccessToken(subjectID, now, accessExp)
	if err != nil {
		return TokenPair{}, err
	}
	refresh := RandomRefreshToken()
	rec := &domain.RefreshTokenRecord{
		Token:     ProtectRefreshToken(s.keyBytes, refresh),
		SubjectId: subjectID,
		ExpiresAt: domain.NewDbTime(refreshExp),
		CreatedAt: domain.NewDbTime(now),
	}
	if err := storage.Insert(ctx, s.db, rec); err != nil {
		return TokenPair{}, fmt.Errorf("crypto: 写入 refresh token 失败: %w", err)
	}
	return TokenPair{AccessToken: access, RefreshToken: refresh, AccessTokenExpiresAt: accessExp, RefreshTokenExpiresAt: refreshExp}, nil
}

// Refresh 轮换：消费旧 refresh（DB 删除是跨请求仲裁）签发新对；失败旧 token 一律作废。
func (s *JWTService) Refresh(ctx context.Context, refreshToken string) (TokenPair, error) {
	if refreshToken == "" {
		return TokenPair{}, fmt.Errorf("crypto: refresh token 为空")
	}
	protected := ProtectRefreshToken(s.keyBytes, refreshToken)
	s.mu.Lock()
	defer s.mu.Unlock()

	var rec domain.RefreshTokenRecord
	found, err := storage.QueryFirst(ctx, s.db, &rec, `Token = ?`, protected)
	if err != nil {
		return TokenPair{}, err
	}
	// 无论后续是否过期，先删除旧 token（轮换语义：一次性消费）
	res, err := s.db.ExecContext(ctx, `DELETE FROM "RefreshToken" WHERE "Token" = ?`, protected)
	if err != nil {
		return TokenPair{}, err
	}
	consumed, _ := res.RowsAffected()
	if !found || consumed != 1 {
		return TokenPair{}, fmt.Errorf("crypto: refresh token 无效")
	}
	if domain.NewDbTime(time.Now()).Time.After(rec.ExpiresAt.Time) {
		return TokenPair{}, fmt.Errorf("crypto: refresh token 已过期")
	}
	return s.issueLocked(ctx, rec.SubjectId)
}

// Revoke 吊销单条 refresh token。
func (s *JWTService) Revoke(ctx context.Context, refreshToken string) {
	if refreshToken == "" {
		return
	}
	protected := ProtectRefreshToken(s.keyBytes, refreshToken)
	_, _ = s.db.ExecContext(ctx, `DELETE FROM "RefreshToken" WHERE "Token" = ?`, protected)
}

// RevokeAll 吊销全部已有 refresh token（修改管理密码后使所有历史会话立即失效）。
func (s *JWTService) RevokeAll(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err := s.db.ExecContext(ctx, `DELETE FROM "RefreshToken"`)
	return err
}

// buildAccessToken claims 对齐 .NET：sub/name/schema-name/jti(N 格式 Guid)。
func (s *JWTService) buildAccessToken(subject string, notBefore, expires time.Time) (string, error) {
	claims := jwt.MapClaims{
		"sub":  subject,
		"name": "admin",
		"http://schemas.xmlsoap.org/ws/2005/05/identity/claims/name": "admin",
		"jti": newGuidN(),
		"nbf": notBefore.Unix(),
		"exp": expires.Unix(),
		"iss": s.opts.Issuer,
		"aud": s.opts.Audience,
	}
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(s.keyBytes)
}

// cleanupExpiredIfNeeded 惰性清理（5 分钟节流；失败不阻断签发）。
func (s *JWTService) cleanupExpiredIfNeeded(ctx context.Context) error {
	now := time.Now().UTC()
	last := s.lastCleanupUtc.Load()
	if last != 0 && now.Unix()-last < 5*60 {
		return nil
	}
	threshold := domain.NewDbTime(now)
	if _, err := s.db.ExecContext(ctx, `DELETE FROM "RefreshToken" WHERE "ExpiresAt" <= ?`, threshold); err != nil {
		return fmt.Errorf("crypto: 清理过期 refresh 失败: %w", err) // 对齐 .NET：清理失败报错（持久化优先）
	}
	s.lastCleanupUtc.Store(now.Unix())
	return nil
}

func hmacSha256(key, data []byte) []byte {
	m := hmac.New(sha256.New, key)
	m.Write(data)
	return m.Sum(nil)
}

// newGuidN N 格式 Guid（32 位无连字符小写 hex，对齐 .NET Guid.ToString("N")）。
func newGuidN() string {
	var b [16]byte
	if _, err := randRead(b[:]); err != nil {
		panic(err)
	}
	return hexEncodeLower(b[:])
}
