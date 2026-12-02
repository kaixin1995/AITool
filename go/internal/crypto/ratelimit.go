package crypto

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// LoginRateLimitService IP 登录防爆破（正确语义版）：
// 5 次失败 → 锁定 15 分钟；锁定过期后重新计数；惰性清理防字典增长。
// （.NET 原版存在 lockedUntil=now 比较导致计数永不累计的缺陷，此处按注释意图实现。）
type LoginRateLimitService struct {
	mu       sync.Mutex
	failures map[string]*failureRecord
}

const (
	maxFailedAttempts = 5
	lockDuration      = 15 * time.Minute
	retainAfterUnlock = time.Hour // 解锁后保留 1 小时供观测，随后清理
)

type failureRecord struct {
	count       int
	lastFailed  time.Time
	lockedUntil time.Time
}

// NewLoginRateLimitService 构造。
func NewLoginRateLimitService() *LoginRateLimitService {
	return &LoginRateLimitService{failures: map[string]*failureRecord{}}
}

// CheckLocked 锁定时返回剩余秒数；未锁定 nil。
func (s *LoginRateLimitService) CheckLocked(ip string) *int {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupIfDue()
	rec, ok := s.failures[ip]
	if !ok {
		return nil
	}
	now := time.Now()
	if rec.lockedUntil.After(now) {
		secs := int((rec.lockedUntil.Sub(now) + time.Second - 1) / time.Second)
		return &secs
	}
	return nil
}

// RecordFailure 记录失败；达阈值自动锁定。
func (s *LoginRateLimitService) RecordFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupIfDue()
	now := time.Now()
	existing, ok := s.failures[ip]
	count := 1
	if ok {
		// 失败窗口=锁定时长：窗口内连续失败累计；锁定过期或久远失败重新计数
		if now.Sub(existing.lastFailed) < lockDuration {
			count = existing.count + 1
		}
	}
	lockedUntil := now
	if count >= maxFailedAttempts {
		lockedUntil = now.Add(lockDuration)
	}
	s.failures[ip] = &failureRecord{count: count, lastFailed: now, lockedUntil: lockedUntil}
}

// RecordSuccess 清除失败记录。
func (s *LoginRateLimitService) RecordSuccess(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failures, ip)
}

// cleanupIfDue 惰性清理过期记录（量小 O(n) 即可）。
func (s *LoginRateLimitService) cleanupIfDue() {
	now := time.Now()
	for ip, rec := range s.failures {
		if rec.lockedUntil.Before(now) && rec.lastFailed.Before(now.Add(-retainAfterUnlock)) {
			delete(s.failures, ip)
		}
	}
}

// ExtractClientIP 提取真实客户端 IP（剥离端口；仅直连为本地回环反代时才信任 X-Forwarded-For / X-Real-IP）。
func ExtractClientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	host := strings.TrimSpace(r.RemoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	if zone := strings.IndexByte(host, '%'); zone > 0 {
		host = host[:zone]
	}

	if parsed := net.ParseIP(host); parsed != nil && parsed.IsLoopback() {
		if xff := r.Header.Get("X-Forwarded-For"); strings.TrimSpace(xff) != "" {
			for _, part := range strings.Split(xff, ",") {
				cand := strings.Trim(strings.TrimSpace(part), "[]")
				if ip := net.ParseIP(cand); ip != nil {
					return ip.String()
				}
			}
		}
		if xri := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
	}
	return host
}

// RandomTokenHex 随机 32 字节大写 hex（migrate CLI / bootstrap 用）。
func RandomTokenHex() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func randRead(b []byte) (int, error) { return rand.Read(b) }
func hexEncodeLower(b []byte) string { return hex.EncodeToString(b) }
