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
	captchaFailureThreshold = 2
	maxFailedAttempts       = 5
	lockDuration            = 15 * time.Minute
	retainAfterUnlock       = time.Hour       // 解锁后保留 1 小时供观测，随后清理
	captchaRetainTTL        = 24 * time.Hour  // 持续验证码标记最多保留 24 小时无活动后清理，防内存无限增长
	maxTrackedIPs           = 10000           // 内存中最多跟踪 IP 数，超出淘汰最旧记录防 OOM
)

type failureRecord struct {
	count           int
	captchaRequired bool
	lastFailed      time.Time
	lockedUntil     time.Time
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

// CaptchaRequired 报告该 IP 是否因连续两次及以上登录失败而需要持续校验图形验证码（直到成功登录才解除）。
func (s *LoginRateLimitService) CaptchaRequired(ip string) bool {
	if strings.TrimSpace(ip) == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.failures[ip]
	return ok && rec.captchaRequired
}

// RecordFailure 记录失败；达 2 次持续开启验证码，达 5 次自动锁定。
func (s *LoginRateLimitService) RecordFailure(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cleanupIfDue()
	now := time.Now()
	existing, ok := s.failures[ip]
	count := 1
	needCaptcha := false
	if ok {
		needCaptcha = existing.captchaRequired
		// 失败窗口=锁定时长：窗口内连续失败累计；锁定过期或久远失败重新计数
		if now.Sub(existing.lastFailed) < lockDuration {
			count = existing.count + 1
		}
	}
	if count >= captchaFailureThreshold {
		needCaptcha = true
	}
	lockedUntil := now
	if count >= maxFailedAttempts {
		lockedUntil = now.Add(lockDuration)
	}
	if !ok && len(s.failures) >= maxTrackedIPs {
		s.evictOldestLocked()
	}
	s.failures[ip] = &failureRecord{count: count, captchaRequired: needCaptcha, lastFailed: now, lockedUntil: lockedUntil}
}

func (s *LoginRateLimitService) evictOldestLocked() {
	var oldestIP string
	var oldestTime time.Time
	for ip, rec := range s.failures {
		if oldestIP == "" || rec.lastFailed.Before(oldestTime) {
			oldestIP = ip
			oldestTime = rec.lastFailed
		}
	}
	if oldestIP != "" {
		delete(s.failures, oldestIP)
	}
}

// RecordSuccess 清除失败记录与验证码强制标记。
func (s *LoginRateLimitService) RecordSuccess(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.failures, ip)
}

// cleanupIfDue 惰性清理过期记录（持续需要验证码的 IP 保留 24 小时无活动后清理，防内存无限膨胀）。
func (s *LoginRateLimitService) cleanupIfDue() {
	now := time.Now()
	for ip, rec := range s.failures {
		if rec.lockedUntil.After(now) {
			continue
		}
		if rec.captchaRequired {
			if rec.lastFailed.Before(now.Add(-captchaRetainTTL)) {
				delete(s.failures, ip)
			}
			continue
		}
		if rec.lastFailed.Before(now.Add(-retainAfterUnlock)) {
			delete(s.failures, ip)
		}
	}
}

// ExtractClientIP 提取真实客户端 IP（剥离端口；仅直连为本地回环反代时才信任反代头）。
// 优先信任 Nginx 覆写的 X-Real-IP；回退 X-Forwarded-For 时从右往左取最右侧合法 IP，
// 防止攻击者在客户端伪造左侧 X-Forwarded-For 绕过限流与验证码。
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
		if xri := strings.Trim(strings.TrimSpace(r.Header.Get("X-Real-IP")), "[]"); xri != "" {
			if ip := net.ParseIP(xri); ip != nil {
				return ip.String()
			}
		}
		if xff := r.Header.Get("X-Forwarded-For"); strings.TrimSpace(xff) != "" {
			parts := strings.Split(xff, ",")
			for i := len(parts) - 1; i >= 0; i-- {
				cand := strings.Trim(strings.TrimSpace(parts[i]), "[]")
				if ip := net.ParseIP(cand); ip != nil {
					return ip.String()
				}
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
