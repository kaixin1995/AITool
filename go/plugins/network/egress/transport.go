package egress

// 隔离传输池（对齐 .NET NetworkTransport.cs：Singleton、有界、账号隔离连接池）。
// 锁内不做策略查询与网络 IO；退役条目在最后一个租约结束前保活并占容量。

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaixin1995/AITool/go/internal/netpolicy"
)

// DefaultTransportCapacity 默认池容量（.NET 64 池）。
const DefaultTransportCapacity = 64

// poolKey 池键：Scope/Purpose/Mode/ProfileId/Revision/CredDigest（仅存哈希不含明文，凭据变动自动隔离新池）。
type poolKey struct {
	scope      string
	purpose    string
	mode       int
	profileID  string
	revision   int64
	credDigest string
}

type poolEntry struct {
	key      poolKey
	client   *http.Client
	refs     int
	lastUsed uint64
	retired  bool
}

// TransportPool 有界账号隔离 HTTP 客户端池。
type TransportPool struct {
	mu        sync.Mutex
	available map[poolKey]*poolEntry
	live      map[*poolEntry]struct{}
	capacity  int
	clock     uint64
	disposed  bool
	// configureTLS 供测试注入 loopback 证书信任（生产为 nil，不得放开证书校验）。
	configureTLS func(*tls.Config)
}

// NewTransportPool 创建池（capacity ≥ 1）。
func NewTransportPool(capacity int) (*TransportPool, error) {
	if capacity < 1 {
		return nil, errors.New("egress: 池容量必须 ≥ 1")
	}
	return &TransportPool{
		available: map[poolKey]*poolEntry{},
		live:      map[*poolEntry]struct{}{},
		capacity:  capacity,
	}, nil
}

// Lease 池租约：持有至响应体/流消费完毕；不得改 client 默认设置或默认头。
type Lease struct {
	p     *TransportPool
	entry *poolEntry
	done  atomic.Bool
}

// Client 返回租约内的 HTTP 客户端。释放后再取用属调用方编程错误：
// 池端仅关闭空闲连接（活跃连接随响应体消费自然结束），不会撕裂进行中的流。
func (l *Lease) Client() *http.Client {
	if l == nil {
		return nil
	}
	return l.entry.client
}

// Release 归还租约（幂等）。
func (l *Lease) Release() {
	if l == nil {
		return
	}
	if l.done.CompareAndSwap(false, true) {
		l.p.release(l.entry)
	}
}

// Acquire 获取（或复用）与解析配置匹配的隔离客户端。
// 同 scope+purpose 出现不同配置 → 替换而非复用（策略撤销每跳生效）；
// 容量满时 LRU 逐出零引用条目；全部活跃则拒绝（不阻塞、不回退）。
func (p *TransportPool) Acquire(ctx context.Context, cfg ResolvedConfiguration, scope, purpose string) (*Lease, error) {
	if cfg.Mode == 0 && cfg.ProxyProfileID == "" && cfg.ProxyEndpoint == nil && cfg.ProfileRevision == 0 && cfg.Mode != ModeLegacy {
		return nil, errors.New("egress: 解析配置不能为零值")
	}
	if strings.TrimSpace(scope) == "" || strings.TrimSpace(purpose) == "" {
		return nil, errors.New("egress: 隔离范围与用途必填")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := validateResolved(cfg); err != nil {
		return nil, err
	}
	credDigest := ""
	if cfg.Credentials != nil {
		sum := sha256.Sum256([]byte(cfg.Credentials.UserName + "\x00" + cfg.Credentials.Password))
		credDigest = hex.EncodeToString(sum[:])
	}
	key := poolKey{
		scope:      scope,
		purpose:    purpose,
		mode:       cfg.Mode,
		profileID:  normalizeGUIDLower(cfg.ProxyProfileID),
		revision:   cfg.ProfileRevision,
		credDigest: credDigest,
	}

	var toDispose []*http.Client
	defer func() {
		for _, c := range toDispose {
			c.CloseIdleConnections()
		}
	}()

	p.mu.Lock()
	defer p.mu.Unlock()
	if p.disposed {
		return nil, errors.New("egress: 传输池已停止")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if existing, ok := p.available[key]; ok {
		existing.refs++
		p.clock++
		existing.lastUsed = p.clock
		return &Lease{p: p, entry: existing}, nil
	}

	// 同 scope+purpose 的旧配置条目替换而非重配。
	for _, old := range p.availableEntries() {
		if old.key.scope == key.scope && old.key.purpose == key.purpose {
			p.retire(old)
			if old.refs == 0 {
				toDispose = append(toDispose, old.client)
			}
		}
	}

	for len(p.live) >= p.capacity {
		victim := p.lruIdleVictim()
		if victim == nil {
			return nil, errors.New("egress: 传输池容量被活跃租约占满；请释放已完成请求租约或扩大容量")
		}
		p.retire(victim)
		if victim.refs == 0 {
			toDispose = append(toDispose, victim.client)
		}
	}

	entry := &poolEntry{
		key:      key,
		client:   p.createClient(cfg),
		refs:     1,
		lastUsed: p.clock + 1,
	}
	p.clock++
	p.live[entry] = struct{}{}
	p.available[key] = entry
	return &Lease{p: p, entry: entry}, nil
}

func (p *TransportPool) availableEntries() []*poolEntry {
	out := make([]*poolEntry, 0, len(p.available))
	for _, e := range p.available {
		out = append(out, e)
	}
	return out
}

// lruIdleVictim 最近最少使用的零引用条目。
func (p *TransportPool) lruIdleVictim() *poolEntry {
	var victim *poolEntry
	for _, e := range p.available {
		if e.refs != 0 {
			continue
		}
		if victim == nil || e.lastUsed < victim.lastUsed {
			victim = e
		}
	}
	return victim
}

func (p *TransportPool) retire(entry *poolEntry) {
	delete(p.available, entry.key)
	entry.retired = true
	if entry.refs == 0 {
		delete(p.live, entry)
	}
}

func (p *TransportPool) release(entry *poolEntry) {
	var dispose *http.Client
	p.mu.Lock()
	entry.refs--
	if entry.refs == 0 && entry.retired {
		delete(p.live, entry)
		dispose = entry.client
	}
	p.mu.Unlock()
	if dispose != nil {
		dispose.CloseIdleConnections()
	}
}

// Stop 停止获取；活跃流在最后租约释放前保活。
func (p *TransportPool) Stop() {
	var toDispose []*http.Client
	p.mu.Lock()
	if p.disposed {
		p.mu.Unlock()
		return
	}
	p.disposed = true
	for _, e := range p.availableEntries() {
		p.retire(e)
		if e.refs == 0 {
			toDispose = append(toDispose, e.client)
		}
	}
	p.mu.Unlock()
	for _, c := range toDispose {
		c.CloseIdleConnections()
	}
}

// validateResolved 对齐 .NET Validate：代理端点必须无 userinfo/路径/查询/片段。
func validateResolved(cfg ResolvedConfiguration) error {
	if cfg.Mode != ModeLegacy && cfg.Mode != ModeDirect && cfg.Mode != ModeProxyProfile {
		return policyErr("invalid_network_request", "Unsupported network mode.")
	}
	if cfg.Mode != ModeProxyProfile {
		return nil
	}
	id := normalizeGUIDLower(cfg.ProxyProfileID)
	emptyGUID := "00000000-0000-0000-0000-000000000000"
	if id == "" || id == emptyGUID || cfg.ProfileRevision < 1 ||
		cfg.ProxyEndpoint == nil || !cfg.ProxyEndpoint.IsAbs() ||
		cfg.ProxyEndpoint.User != nil || cfg.ProxyEndpoint.Hostname() == "" ||
		cfg.ProxyEndpoint.Port() == "" || cfg.ProxyEndpoint.RawQuery != "" || cfg.ProxyEndpoint.RawFragment != "" ||
		(cfg.ProxyEndpoint.Path != "" && cfg.ProxyEndpoint.Path != "/") {
		// 错误不得包含代理 URL、用户名、密码或底层异常。
		return policyErr("invalid_network_request", "A valid resolved proxy profile is required.")
	}
	switch strings.ToLower(cfg.ProxyEndpoint.Scheme) {
	case "http", "https", "socks4", "socks4a", "socks5":
	default:
		return policyErr("invalid_network_request", "A valid resolved proxy profile is required.")
	}
	return nil
}

// createClient 构建隔离客户端（无 IO；全部设置发布前一次性赋值；
// per-request 认证/Cookie 绝不进共享 client 状态）。
func (p *TransportPool) createClient(cfg ResolvedConfiguration) *http.Client {
	transport := &http.Transport{
		MaxIdleConns:        8,
		IdleConnTimeout:     2 * time.Minute,
		TLSHandshakeTimeout: 10 * time.Second,
	}
	if p.configureTLS != nil {
		tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
		p.configureTLS(tlsCfg)
		transport.TLSClientConfig = tlsCfg
	}
	if cfg.Mode == ModeLegacy {
		// Legacy 模式显式继承系统/环境代理（Windows 自动感知注册表 Internet Settings），与强制直连 Direct (Proxy: nil) 严格区分。
		transport.Proxy = netpolicy.SystemProxy
	} else if cfg.Mode == ModeProxyProfile && cfg.ProxyEndpoint != nil {
		proxyURL := *cfg.ProxyEndpoint
		proxyURL.User = nil
		switch strings.ToLower(proxyURL.Scheme) {
		case "http", "https":
			// 凭据放进 proxyURL.User：Go http.Transport 仅在 HTTPS CONNECT 握手或明文代理转发时发送 Proxy-Authorization，
			// 绝不透传进 TLS 隧道泄露给远端 AI 上游，且同时覆盖主转发、目录抓取与 OAuth 全部链路。
			if cfg.Credentials != nil {
				proxyURL.User = url.UserPassword(cfg.Credentials.UserName, cfg.Credentials.Password)
			}
			transport.Proxy = http.ProxyURL(&proxyURL)
		case "socks5":
			if cfg.Credentials != nil {
				proxyURL.User = url.UserPassword(cfg.Credentials.UserName, cfg.Credentials.Password)
			}
			transport.Proxy = http.ProxyURL(&proxyURL)
		case "socks4", "socks4a":
			// stdlib 不支持 SOCKS4：自实现 dialer（socks4a 由代理解析域名）。
			dialer := newSocks4Dialer(proxyURL.Host, strings.EqualFold(proxyURL.Scheme, "socks4a"), proxyCredentialsUser(cfg))
			transport.DialContext = dialer.DialContext
		}
	}
	return &http.Client{
		Transport: transport,
		// 总超时由调用方 per-request 控制（流式场景共享客户端不设）。
		Timeout: 0,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// 禁自动重定向：返回既达响应，由调用方决定是否显式重发（每跳重验策略）。
			return http.ErrUseLastResponse
		},
	}
}

func proxyCredentialsUser(cfg ResolvedConfiguration) string {
	if cfg.Credentials != nil {
		return cfg.Credentials.UserName
	}
	return ""
}

var _ = url.User // 保留 url 引用（proxyURL 复制用）
var _ = net.Dialer{}
