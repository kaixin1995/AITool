// Package tlsconfig 管理原生 Go 单端口 HTTP / HTTPS 二选一切换、域名绑定及证书零停机热重载。
// 监听端口在程序启动时固定（--listen），HTTP 与 HTTPS 互斥不并存；支持定时轮询（跟随软链接，兼容 certbot/acme.sh）、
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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	FileName = "server-tls.json"

	// ModeHTTP 与 ModeHTTPS 为同固定端口二选一模式，不允许并存。
	ModeHTTP  = "http"
	ModeHTTPS = "https"

	DefaultPollPeriod = 60 * time.Second
)

// Settings 持久化的单端口协议模式、域名绑定与证书路径配置（落盘至 server-tls.json，权限 0600）。
type Settings struct {
	Mode         string `json:"mode"`         // "http" | "https"（二选一，共用启动固定端口）
	Domains      string `json:"domains"`      // 逗号/换行分隔的绑定域名（留空不限；首个非通配域名作为主入口域名）
	StrictDomain bool   `json:"strictDomain"` // 仅允许绑定域名访问（拦截直接 IP / 未知 Host）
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
	ListenAddr     string   `json:"listenAddr,omitempty"`
	ListenPort     int      `json:"listenPort,omitempty"`
	ActiveScheme   string   `json:"activeScheme"`
	PrimaryDomain  string   `json:"primaryDomain,omitempty"`
	EntryURL       string   `json:"entryUrl,omitempty"`
	Cert           CertInfo `json:"cert"`
}

// ListenerStateProvider 由宿主 web.Server 注入，报告当前固定监听地址/端口及 HTTPS 是否处于激活态。
type ListenerStateProvider func() (httpsActive bool, listenAddr string, listenPort int)

// ApplyFunc 配置变更时由宿主 web.Server 原子切换单端口 HTTP / HTTPS 协议态的回调。
type ApplyFunc func(next Settings) error

// Manager 单端口 HTTP/HTTPS 二选一与证书热重载管理器。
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
	if st.Mode == ModeHTTPS && st.CertFile != "" && st.KeyFile != "" {
		if _, err := m.ReloadCertificate(); err != nil {
			m.logger.Warn("tlsconfig: 启动加载证书失败，将回退 HTTP 运行直至证书就绪", "error", err)
		}
	}
	return m, nil
}

func defaultSettings() Settings {
	return Settings{
		Mode: ModeHTTP,
	}
}

func normalizeSettings(s Settings) Settings {
	mode := strings.ToLower(strings.TrimSpace(s.Mode))
	switch mode {
	case ModeHTTPS, "force_https", "http_and_https":
		// 兼容旧配置值：统一归并为单端口纯 HTTPS 模式
		s.Mode = ModeHTTPS
	default:
		s.Mode = ModeHTTP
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

// SetHooks 绑定宿主 web.Server 的动态协议切换回调与状态查询钩子。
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

// PrimaryDomain 返回主绑定域名（首个非通配域名，用于生成面板入口地址）。
func (m *Manager) PrimaryDomain() string {
	for _, d := range m.AllowedDomains() {
		if !strings.HasPrefix(d, "*.") {
			return d
		}
	}
	return ""
}

// IsHostAllowed 判断请求 Host 是否符合域名绑定策略（支持精确匹配与单层通配符 *.example.com）。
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
		if strings.HasPrefix(allowed, "*.") {
			suffix := allowed[1:] // ".example.com"
			if len(h) > len(suffix) && strings.HasSuffix(h, suffix) {
				prefix := h[:len(h)-len(suffix)]
				if prefix != "" && !strings.Contains(prefix, ".") {
					return true
				}
			}
			continue
		}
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

// ParseListenPort 从监听地址（如 ":5029"、"0.0.0.0:443"）提取端口号。
func ParseListenPort(addr string) int {
	_, portStr, err := net.SplitHostPort(strings.TrimSpace(addr))
	if err != nil {
		return 0
	}
	p, err := strconv.Atoi(portStr)
	if err != nil || p <= 0 || p > 65535 {
		return 0
	}
	return p
}

// BuildEntryURL 根据协议、主机名和固定端口拼装标准入口 URL（80/443 自动省略默认端口）。
func BuildEntryURL(scheme, host string, port int) string {
	host = stripHostPort(host)
	if host == "" {
		return ""
	}
	if scheme != ModeHTTPS {
		scheme = ModeHTTP
	}
	formattedHost := host
	if strings.Contains(host, ":") {
		formattedHost = "[" + host + "]"
	}
	if port <= 0 || (scheme == ModeHTTP && port == 80) || (scheme == ModeHTTPS && port == 443) {
		return scheme + "://" + formattedHost
	}
	return fmt.Sprintf("%s://%s:%d", scheme, formattedHost, port)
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

// Status 返回当前配置、固定监听端口状态与证书详情。
func (m *Manager) Status() Status {
	m.mu.Lock()
	info := m.certInfo
	lp := m.listenState
	m.mu.Unlock()

	if info.NotAfter != nil {
		info.DaysRemaining = int(math.Floor(time.Until(*info.NotAfter).Hours() / 24.0))
	}
	return m.buildStatus(m.CurrentSettings(), info, lp)
}

func (m *Manager) buildStatus(st Settings, info CertInfo, lp ListenerStateProvider) Status {
	httpsActive, listenAddr, listenPort := false, "", 0
	if lp != nil {
		httpsActive, listenAddr, listenPort = lp()
	} else {
		httpsActive = st.Mode == ModeHTTPS && m.HasLoadedCertificate()
	}
	activeScheme := ModeHTTP
	if httpsActive {
		activeScheme = ModeHTTPS
	}
	primary := m.PrimaryDomain()
	entryURL := ""
	if primary != "" {
		entryURL = BuildEntryURL(activeScheme, primary, listenPort)
	}
	return Status{
		Settings:       st,
		HTTPSListening: httpsActive,
		ListenAddr:     listenAddr,
		ListenPort:     listenPort,
		ActiveScheme:   activeScheme,
		PrimaryDomain:  primary,
		EntryURL:       entryURL,
		Cert:           info,
	}
}

// Update 校验证书与参数、在同一固定端口上切换 HTTP/HTTPS 并原子落盘；任一步失败自动回滚到旧配置。
func (m *Manager) Update(next Settings) (Status, error) {
	norm := normalizeSettings(next)
	if norm.Mode == ModeHTTPS {
		if norm.CertFile == "" || norm.KeyFile == "" {
			return Status{}, errors.New("启用 HTTPS 时必须填写证书文件路径（certFile）与私钥文件路径（keyFile）")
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
	if norm.Mode == ModeHTTPS {
		c, info, dig, err := loadKeyPairFromDisk(norm.CertFile, norm.KeyFile)
		if err != nil {
			return Status{}, fmt.Errorf("证书校验失败（未保存，当前服务不受影响）：%w", err)
		}
		newCert = c
		newInfo = info
		newDigest = dig
	}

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

	return m.buildStatus(norm, m.certInfo, m.listenState), nil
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
	if st.Mode != ModeHTTPS || st.CertFile == "" || st.KeyFile == "" {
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
