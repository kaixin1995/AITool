// Package tlsconfig 管理原生 Go HTTPS 证书、域名绑定、HTTP/强制 HTTPS 模式及证书热重载。
// 无需 Nginx 即可直接对外提供 TLS 1.2/1.3 + HTTP/2 服务；支持定时轮询（跟随软链接，兼容 certbot/acme.sh）、
// SIGHUP 信号与后台按钮触发零停机证书切换。
package tlsconfig

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	FileName = "server-tls.json"

	ModeHTTP         = "http"
	ModeHTTPAndHTTPS = "http_and_https"
	ModeForceHTTPS   = "force_https"

	DefaultHTTPSPort   = 443
	DefaultPollPeriod  = 60 * time.Second
)

// Settings 持久化的 HTTPS 与域名绑定配置（落盘至 server-tls.json，权限 0600）。
type Settings struct {
	Mode         string `json:"mode"`         // "http" | "http_and_https" | "force_https"
	Domains      string `json:"domains"`      // 逗号/换行分隔的绑定域名（留空不限）
	StrictDomain bool   `json:"strictDomain"` // 仅允许绑定域名访问（拦截直接 IP / 未知 Host）
	HTTPSPort    int    `json:"httpsPort"`    // HTTPS 监听端口，默认 443
	CertFile     string `json:"certFile"`     // PEM 证书链文件路径（兼容 symlink，如 fullchain.pem）
	KeyFile      string `json:"keyFile"`      // PEM 私钥文件路径（兼容 symlink，如 privkey.pem）
}

// CertInfo 当前内存加载证书的只读摘要（供管理后台展示到期天数与 SAN 域名）。
type CertInfo struct {
	Loaded        bool       `json:"loaded"`
	Subject       string     `json:"subject,omitempty"`
	Issuer        string     `json:"issuer,omitempty"`
	DNSNames      []string   `json:"dnsNames,omitempty"`
	NotBefore     *time.Time `json:"notBefore,omitempty"`
	NotAfter      *time.Time `json:"notAfter,omitempty"`
	DaysRemaining int        `json:"daysRemaining"`
	LoadedAt      *time.Time `json:"loadedAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
}

// Status 管理后台查询返回的完整运行态。
type Status struct {
	Settings       Settings `json:"settings"`
	HTTPSListening bool     `json:"httpsListening"`
	HTTPSAddr      string   `json:"httpsAddr,omitempty"`
	Cert           CertInfo `json:"cert"`
}

// ListenerStateProvider 由宿主 web.Server 注入，报告当前 HTTPS 实际监听状态。
type ListenerStateProvider func() (listening bool, addr string)

// ApplyFunc 配置变更时由宿主 web.Server 动态启停/重绑 HTTPS 监听器的回调。
type ApplyFunc func(next Settings) error

// Manager 原生 HTTPS 证书热重载与域名策略管理器。
type Manager struct {
	path       string
	logger     *slog.Logger
	pollPeriod time.Duration

	mu          sync.Mutex
	settings    atomic.Pointer[Settings]
	domains     atomic.Pointer[[]string]
	cert        atomic.Pointer[tls.Certificate]
	certInfo    CertInfo
	lastDigest  string
	onApply     ApplyFunc
	listenState ListenerStateProvider
}

// NewManager 加载或初始化 server-tls.json（文件不存在时默认为纯 HTTP 模式）。
func NewManager(path string, logger *slog.Logger) (*Manager, error) {
	if strings.TrimSpace(path) == "" {
		path = FileName
	}
	if logger == nil {
		logger = slog.Default()
	}
	m := &Manager{
		path:       path,
		logger:     logger,
		pollPeriod: DefaultPollPeriod,
	}
	st := defaultSettings()
	if raw, err := os.ReadFile(path); err == nil {
		if len(strings.TrimSpace(string(raw))) > 0 {
			var loaded Settings
			if jerr := json.Unmarshal(raw, &loaded); jerr != nil {
				return nil, fmt.Errorf("tlsconfig: 解析 %s 失败: %w", path, jerr)
			}
			st = normalizeSettings(loaded)
		}
	} else if !os.IsNotExist(err) {
		return nil, fmt.Errorf("tlsconfig: 读取 %s 失败: %w", path, err)
	}
	m.storeSettings(st)
	if st.Mode != ModeHTTP && st.CertFile != "" && st.KeyFile != "" {
		if _, err := m.ReloadCertificate(); err != nil {
			m.logger.Warn("tlsconfig: 启动加载证书失败，将继续以 HTTP 运行直至证书就绪", "error", err)
		}
	}
	return m, nil
}

func defaultSettings() Settings {
	return Settings{
		Mode:      ModeHTTP,
		HTTPSPort: DefaultHTTPSPort,
	}
}

func normalizeSettings(s Settings) Settings {
	mode := strings.ToLower(strings.TrimSpace(s.Mode))
	switch mode {
	case ModeHTTPAndHTTPS, ModeForceHTTPS:
		s.Mode = mode
	default:
		s.Mode = ModeHTTP
	}
	if s.HTTPSPort <= 0 || s.HTTPSPort > 65535 {
		s.HTTPSPort = DefaultHTTPSPort
	}
	s.CertFile = strings.TrimSpace(s.CertFile)
	s.KeyFile = strings.TrimSpace(s.KeyFile)
	parsed := parseDomains(s.Domains)
	s.Domains = strings.Join(parsed, ", ")
	if len(parsed) == 0 {
		s.StrictDomain = false
	}
	return s
}

func parseDomains(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	fields := strings.FieldsFunc(raw, func(r rune) bool {
		return r == ',' || r == ';' || r == '\n' || r == '\r' || r == ' ' || r == '\t'
	})
	seen := make(map[string]struct{}, len(fields))
	var out []string
	for _, f := range fields {
		d := strings.ToLower(strings.TrimSpace(f))
		d = strings.TrimPrefix(d, "https://")
		d = strings.TrimPrefix(d, "http://")
		if idx := strings.IndexByte(d, '/'); idx >= 0 {
			d = d[:idx]
		}
		if h, _, err := net.SplitHostPort(d); err == nil {
			d = h
		}
		d = strings.Trim(d, ".[]")
		if d == "" {
			continue
		}
		if _, dup := seen[d]; dup {
			continue
		}
		seen[d] = struct{}{}
		out = append(out, d)
	}
	return out
}

func (m *Manager) storeSettings(st Settings) {
	cp := st
	m.settings.Store(&cp)
	doms := parseDomains(st.Domains)
	m.domains.Store(&doms)
}

// SetHooks 绑定宿主 web.Server 的动态监听器回调与状态查询钩子。
func (m *Manager) SetHooks(onApply ApplyFunc, listenState ListenerStateProvider) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.onApply = onApply
	m.listenState = listenState
}

// CurrentSettings 无锁读取当前配置快照（热路径中间件使用）。
func (m *Manager) CurrentSettings() Settings {
	if p := m.settings.Load(); p != nil {
		return *p
	}
	return defaultSettings()
}

// AllowedDomains 无锁返回归一化绑定域名列表。
func (m *Manager) AllowedDomains() []string {
	if p := m.domains.Load(); p != nil {
		return *p
	}
	return nil
}

// PrimaryDomain 返回主绑定域名（用于强制 HTTPS 跳转目标）。
func (m *Manager) PrimaryDomain() string {
	doms := m.AllowedDomains()
	if len(doms) > 0 {
		return doms[0]
	}
	return ""
}

// IsHostAllowed 判断请求 Host 是否符合域名绑定策略。
func (m *Manager) IsHostAllowed(hostHeader string) bool {
	st := m.CurrentSettings()
	if !st.StrictDomain {
		return true
	}
	doms := m.AllowedDomains()
	if len(doms) == 0 {
		return true
	}
	h := stripHostPort(hostHeader)
	if h == "" {
		return false
	}
	for _, allowed := range doms {
		if strings.EqualFold(h, allowed) {
			return true
		}
	}
	return false
}

// StripHostPort 剥离 Host 头中的端口与 IPv6 方括号。
func StripHostPort(hostHeader string) string { return stripHostPort(hostHeader) }

func stripHostPort(hostHeader string) string {
	h := strings.TrimSpace(hostHeader)
	if h == "" {
		return ""
	}
	if parsed, _, err := net.SplitHostPort(h); err == nil {
		h = parsed
	}
	return strings.ToLower(strings.Trim(h, "[]"))
}

// GetCertificate 供 tls.Config.GetCertificate 每次新握手零锁调用，直接返回最新内存证书。
func (m *Manager) GetCertificate(*tls.ClientHelloInfo) (*tls.Certificate, error) {
	if c := m.cert.Load(); c != nil {
		return c, nil
	}
	return nil, errors.New("tlsconfig: 尚未加载有效的 HTTPS 证书")
}

// HasLoadedCertificate 返回内存是否已持有可用证书。
func (m *Manager) HasLoadedCertificate() bool {
	return m.cert.Load() != nil
}

// Status 返回当前配置、监听态与证书详情。
func (m *Manager) Status() Status {
	m.mu.Lock()
	info := m.certInfo
	lp := m.listenState
	m.mu.Unlock()

	if info.NotAfter != nil {
		info.DaysRemaining = int(math.Floor(time.Until(*info.NotAfter).Hours() / 24.0))
	}
	listening, addr := false, ""
	if lp != nil {
		listening, addr = lp()
	}
	return Status{
		Settings:       m.CurrentSettings(),
		HTTPSListening: listening,
		HTTPSAddr:      addr,
		Cert:           info,
	}
}

// Update 校验证书与参数、实时应用到 HTTPS 监听器并原子落盘；任一步失败自动回滚到旧配置。
func (m *Manager) Update(next Settings) (Status, error) {
	norm := normalizeSettings(next)
	if norm.Mode != ModeHTTP {
		if norm.CertFile == "" || norm.KeyFile == "" {
			return Status{}, errors.New("启用 HTTPS 时必须填写证书文件路径（certFile）与私钥文件路径（keyFile）")
		}
		if norm.HTTPSPort < 1 || norm.HTTPSPort > 65535 {
			return Status{}, errors.New("HTTPS 端口必须在 1-65535 之间")
		}
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	prevSettings := m.CurrentSettings()
	prevCert := m.cert.Load()
	prevInfo := m.certInfo
	prevDigest := m.lastDigest

	var newCert *tls.Certificate
	var newInfo CertInfo
	var newDigest string
	if norm.Mode != ModeHTTP {
		c, info, dig, err := loadKeyPairFromDisk(norm.CertFile, norm.KeyFile)
		if err != nil {
			return Status{}, fmt.Errorf("证书校验失败（未保存，当前服务不受影响）：%w", err)
		}
		newCert = c
		newInfo = info
		newDigest = dig
	}

	// 先切换内存证书与配置，再让宿主尝试绑定/更新 HTTPS 监听器；失败则完整回滚。
	if newCert != nil {
		m.cert.Store(newCert)
		m.certInfo = newInfo
		m.lastDigest = newDigest
	} else {
		m.cert.Store(nil)
		m.certInfo = CertInfo{}
		m.lastDigest = ""
	}
	m.storeSettings(norm)

	if m.onApply != nil {
		if err := m.onApply(norm); err != nil {
			// 回滚内存状态，保证旧服务继续运行不中断
			m.cert.Store(prevCert)
			m.certInfo = prevInfo
			m.lastDigest = prevDigest
			m.storeSettings(prevSettings)
			_ = m.onApply(prevSettings)
			return Status{}, err
		}
	}

	if err := m.saveLocked(norm); err != nil {
		m.cert.Store(prevCert)
		m.certInfo = prevInfo
		m.lastDigest = prevDigest
		m.storeSettings(prevSettings)
		if m.onApply != nil {
			_ = m.onApply(prevSettings)
		}
		return Status{}, fmt.Errorf("保存 TLS 配置文件失败：%w", err)
	}

	listening, addr := false, ""
	if m.listenState != nil {
		listening, addr = m.listenState()
	}
	return Status{
		Settings:       norm,
		HTTPSListening: listening,
		HTTPSAddr:      addr,
		Cert:           m.certInfo,
	}, nil
}

// ReloadCertificate 从磁盘重新读取证书并原子切换；若新文件尚未写完或非法则保留旧证书继续服务。
func (m *Manager) ReloadCertificate() (CertInfo, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.reloadLocked(true)
}

func (m *Manager) reloadLocked(force bool) (CertInfo, error) {
	st := m.CurrentSettings()
	if st.CertFile == "" || st.KeyFile == "" {
		return m.certInfo, errors.New("未配置证书或私钥路径")
	}
	cert, info, digest, err := loadKeyPairFromDisk(st.CertFile, st.KeyFile)
	if err != nil {
		m.certInfo.LastError = err.Error()
		return m.certInfo, err
	}
	if !force && digest == m.lastDigest && m.cert.Load() != nil {
		return m.certInfo, nil
	}
	m.cert.Store(cert)
	m.certInfo = info
	m.lastDigest = digest
	m.logger.Info("tlsconfig: 已热加载 HTTPS 证书",
		"subject", info.Subject,
		"notAfter", info.NotAfter,
		"daysRemaining", info.DaysRemaining)
	return info, nil
}

// StartWatcher 启动后台定时监控协程（默认每 60 秒检测 certFile/keyFile 内容摘要变化并零停机热重载）。
// 兼容 certbot/acme.sh 替换软链接目标与原地覆盖写两种续期方式。
func (m *Manager) StartWatcher(ctx context.Context) {
	period := m.pollPeriod
	if period <= 0 {
		period = DefaultPollPeriod
	}
	go func() {
		ticker := time.NewTicker(period)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				m.checkAndReloadIfChanged()
			}
		}
	}()
}

func (m *Manager) checkAndReloadIfChanged() {
	st := m.CurrentSettings()
	if st.Mode == ModeHTTP || st.CertFile == "" || st.KeyFile == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	prevDigest := m.lastDigest
	info, err := m.reloadLocked(false)
	if err != nil {
		m.logger.Warn("tlsconfig: 定时检测重载证书失败（继续使用旧证书）", "error", err)
		return
	}
	if prevDigest != "" && m.lastDigest != prevDigest {
		m.logger.Info("tlsconfig: 检测到证书文件续期，已自动无缝切换新证书", "notAfter", info.NotAfter)
	}
}

// SetPollPeriodForTest 仅供测试加速轮询周期。
func (m *Manager) SetPollPeriodForTest(d time.Duration) {
	m.mu.Lock()
	m.pollPeriod = d
	m.mu.Unlock()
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

func loadKeyPairFromDisk(certFile, keyFile string) (*tls.Certificate, CertInfo, string, error) {
	certPEM, err := os.ReadFile(certFile)
	if err != nil {
		return nil, CertInfo{}, "", fmt.Errorf("读取证书文件失败: %w", err)
	}
	keyPEM, err := os.ReadFile(keyFile)
	if err != nil {
		return nil, CertInfo{}, "", fmt.Errorf("读取私钥文件失败: %w", err)
	}
	pair, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, CertInfo{}, "", fmt.Errorf("证书与私钥解析/配对失败: %w", err)
	}
	if len(pair.Certificate) == 0 {
		return nil, CertInfo{}, "", errors.New("证书文件未包含任何 X.509 证书")
	}
	leaf, err := x509.ParseCertificate(pair.Certificate[0])
	if err != nil {
		return nil, CertInfo{}, "", fmt.Errorf("解析叶子证书失败: %w", err)
	}
	pair.Leaf = leaf

	h := sha256.New()
	h.Write(certPEM)
	h.Write([]byte{0})
	h.Write(keyPEM)
	digest := hex.EncodeToString(h.Sum(nil))

	now := time.Now().UTC()
	nb := leaf.NotBefore.UTC()
	na := leaf.NotAfter.UTC()
	days := int(math.Floor(na.Sub(now).Hours() / 24.0))
	info := CertInfo{
		Loaded:        true,
		Subject:       leaf.Subject.CommonName,
		Issuer:        leaf.Issuer.CommonName,
		DNSNames:      append([]string(nil), leaf.DNSNames...),
		NotBefore:     &nb,
		NotAfter:      &na,
		DaysRemaining: days,
		LoadedAt:      &now,
	}
	return &pair, info, digest, nil
}
