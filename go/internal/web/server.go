// Package web 宿主单端口 HTTP/HTTPS 层：安全响应头、域名绑定、同端口 HTTP/HTTPS 二选一热切换、
// 动态证书热重载、body 上限、gzip、静态 SPA 托管、动态内核路由代理。
package web

import (
	"compress/gzip"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metrics"
	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
)

const (
	maxRequestBody = 100 << 20 // 100MB（对齐 .NET Kestrel 多模态 base64 需求）
	shutdownWait   = 15 * time.Second
)

// Server 宿主单端口 HTTP/HTTPS 服务器（端口启动时固定，HTTP 与 HTTPS 二选一不并存）。
type Server struct {
	Kernel   *kernel.Kernel
	WWWRoot  string
	InFlight *metrics.Gauge
	TLS      *tlsconfig.Manager

	tlsMu       sync.Mutex
	listenAddr  string
	listenPort  int
	httpsActive atomic.Bool
}

// Handler 构建最终根路由。
// 关键约束（源自 rust-rewrite 教训）：中间件与守卫的覆盖关系必须有测试锁定，
// SPA fallback 的注册顺序不得影响 /api 守卫语义。
func (s *Server) Handler() http.Handler {
	root := chi.NewRouter()
	root.Use(s.securityHeaders)
	root.Use(s.domainAndProtocolGuard)
	root.Use(limitBody(maxRequestBody))
	root.Use(gzipMiddleware)

	// 健康检查（免认证；动态内核路由中亦有同名端点，此处先行注册保证可达）
	root.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})

	// 插件挂载命名空间 → 动态委托内核路由（内核内部已含守卫与热切换快照）。
	// 每次请求取 kernel.Router() 原子快照：插件启停即刻生效。
	dynamic := func(w http.ResponseWriter, r *http.Request) {
		s.Kernel.Router().ServeHTTP(w, r)
	}
	dynamicProxy := func(w http.ResponseWriter, r *http.Request) {
		if s.InFlight != nil {
			s.InFlight.Inc(time.Now().UnixMilli())
			defer func() { s.InFlight.Dec(time.Now().UnixMilli()) }()
		}
		s.Kernel.Router().ServeHTTP(w, r)
	}
	root.Handle("/api/auth/*", http.HandlerFunc(dynamic))
	root.Handle("/api/admin/*", http.HandlerFunc(dynamic))
	root.Handle("/sync/*", http.HandlerFunc(dynamicProxy))
	root.Handle("/v1/*", http.HandlerFunc(dynamicProxy))
	root.Handle("/mcp/*", http.HandlerFunc(dynamicProxy))

	// 其余：静态资源 / SPA fallback（前端 history 路由）。
	root.NotFound(s.serveStaticOrSPA)
	root.MethodNotAllowed(s.serveStaticOrSPA)
	return root
}

// ---- 安全头、域名绑定与单端口协议守卫中间件 ----

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/") || strings.HasPrefix(r.URL.Path, "/sync/") {
			h.Set("Cache-Control", "no-store")
		}
		if s.TLS != nil && s.TLS.CurrentSettings().Mode == tlsconfig.ModeHTTPS {
			if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) domainAndProtocolGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.TLS == nil {
			next.ServeHTTP(w, r)
			return
		}
		st := s.TLS.CurrentSettings()
		isLocalHealth := r.URL.Path == "/health" && isLoopbackRemote(r.RemoteAddr)

		// 1) 严格域名绑定：拒绝直接扫 IP 或未绑定的 Host（本机 /health 探测豁免）
		if st.StrictDomain && !isLocalHealth && !s.TLS.IsHostAllowed(r.Host) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"当前服务已启用严格域名绑定，请使用已配置的域名访问","errorCode":"domain_not_allowed"}`)
			return
		}

		// 2) 单端口 HTTP/HTTPS 二选一防串线守卫：
		//    当协议刚切换时，已有 keep-alive 旧连接若复用到新模式，立即强制关闭连接并 301/308 引导至当前生效协议。
		//    （反向代理终止 TLS 且通过回环传入 X-Forwarded-Proto: https 时按 HTTPS 识别）
		isHTTPSReq := r.TLS != nil || (isLoopbackRemote(r.RemoteAddr) && strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https"))
		if st.Mode == tlsconfig.ModeHTTPS && !isHTTPSReq && !isLocalHealth {
			s.redirectToActiveScheme(w, r, tlsconfig.ModeHTTPS)
			return
		}
		if st.Mode == tlsconfig.ModeHTTP && r.TLS != nil {
			s.redirectToActiveScheme(w, r, tlsconfig.ModeHTTP)
			return
		}

		next.ServeHTTP(w, r)
	})
}

func (s *Server) redirectToActiveScheme(w http.ResponseWriter, r *http.Request, targetScheme string) {
	_, _, port := s.ListenerState()
	targetHost := ""
	if s.TLS != nil {
		targetHost = s.TLS.PrimaryDomain()
	}
	if targetHost == "" {
		targetHost = tlsconfig.StripHostPort(r.Host)
	}
	if port <= 0 {
		port = tlsconfig.ParseListenPort(r.Host)
	}
	w.Header().Set("Connection", "close")
	if base := tlsconfig.BuildEntryURL(targetScheme, targetHost, port); base != "" {
		code := http.StatusMovedPermanently
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			code = http.StatusPermanentRedirect
		}
		http.Redirect(w, r, base+r.URL.RequestURI(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUpgradeRequired)
	_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"协议模式已切换，请使用最新入口地址重新访问","errorCode":"protocol_mismatch"}`)
}

func isLoopbackRemote(remoteAddr string) bool {
	host := strings.TrimSpace(remoteAddr)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	host = strings.Trim(host, "[]")
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// ---- 中间件 ----

func limitBody(n int64) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Body != nil {
				r.Body = http.MaxBytesReader(w, r.Body, n)
			}
			next.ServeHTTP(w, r)
		})
	}
}

// gzipMiddleware 对 /api/* JSON 响应及前端静态文本资源（JS/CSS/HTML/SVG）启用 gzip 压缩，
// 绝不触碰 /v1/*、/mcp/*、/sync/* 等代理与流式端点，也不干扰 Range 分片请求。
var gzipWriterPool = sync.Pool{
	New: func() any {
		gw, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		return gw
	},
}

type gzipResponseWriter struct {
	http.ResponseWriter
	acceptsGzip atomic.Bool
	isHead      bool
	headerOnce  syncOnce
	gw          *gzip.Writer
}

type syncOnce struct{ done atomic.Bool }

func isCompressibleContentType(ct string) bool {
	ct = strings.ToLower(strings.TrimSpace(ct))
	if idx := strings.IndexByte(ct, ';'); idx >= 0 {
		ct = strings.TrimSpace(ct[:idx])
	}
	switch ct {
	case "application/json",
		"text/javascript",
		"application/javascript",
		"application/x-javascript",
		"text/css",
		"text/html",
		"image/svg+xml",
		"text/plain",
		"application/xml",
		"text/xml":
		return true
	default:
		return strings.HasSuffix(ct, "+json") || strings.HasSuffix(ct, "+xml")
	}
}

func (g *gzipResponseWriter) maybeCompress(status int) {
	if !g.headerOnce.done.CompareAndSwap(false, true) {
		return
	}
	if g.isHead || !g.acceptsGzip.Load() {
		return
	}
	if status < http.StatusOK || status == http.StatusNoContent || status == http.StatusNotModified {
		return
	}
	h := g.Header()
	if h.Get("Content-Encoding") != "" {
		return
	}
	if !isCompressibleContentType(h.Get("Content-Type")) {
		return
	}
	h.Set("Content-Encoding", "gzip")
	h.Add("Vary", "Accept-Encoding")
	h.Del("Content-Length")
	h.Del("Accept-Ranges")
	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(g.ResponseWriter)
	g.gw = gw
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	g.maybeCompress(status)
	g.ResponseWriter.WriteHeader(status)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	g.maybeCompress(http.StatusOK)
	if g.gw != nil {
		return g.gw.Write(b)
	}
	return g.ResponseWriter.Write(b)
}

func (g *gzipResponseWriter) Flush() {
	if g.gw != nil {
		_ = g.gw.Flush()
		if f, ok := g.ResponseWriter.(http.Flusher); ok {
			f.Flush()
		}
		return
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

func (g *gzipResponseWriter) closeGzip() {
	if g.gw != nil {
		_ = g.gw.Close()
		g.gw.Reset(io.Discard)
		gzipWriterPool.Put(g.gw)
		g.gw = nil
	}
}

func shouldBypassGzipPath(path string) bool {
	return path == "/health" ||
		strings.HasPrefix(path, "/v1/") ||
		strings.HasPrefix(path, "/mcp/") ||
		strings.HasPrefix(path, "/sync/")
}

func gzipMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if shouldBypassGzipPath(r.URL.Path) || r.Header.Get("Range") != "" {
			next.ServeHTTP(w, r)
			return
		}
		accepts := strings.Contains(strings.ToLower(r.Header.Get("Accept-Encoding")), "gzip")
		if !accepts {
			next.ServeHTTP(w, r)
			return
		}
		gw := &gzipResponseWriter{
			ResponseWriter: w,
			isHead:         r.Method == http.MethodHead,
		}
		gw.acceptsGzip.Store(true)
		defer gw.closeGzip()
		next.ServeHTTP(gw, r)
	})
}

// ---- 静态与 SPA ----

func (s *Server) serveStaticOrSPA(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`)
		return
	}
	if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/mcp/") || strings.HasPrefix(r.URL.Path, "/sync/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"接口不存在","errorCode":"not_found"}`)
		return
	}

	if s.WWWRoot != "" && WWWRootExists(s.WWWRoot) {
		if strings.HasPrefix(r.URL.Path, "/assets/") {
			rootAbs, rerr := filepath.Abs(s.WWWRoot)
			cand := filepath.Join(s.WWWRoot, filepath.Clean("/"+r.URL.Path))
			candAbs, cerr := filepath.Abs(cand)
			if rerr == nil && cerr == nil {
				if rel, err := filepath.Rel(rootAbs, candAbs); err == nil && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
					if fi, err := os.Stat(candAbs); err == nil && !fi.IsDir() {
						w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
						http.ServeFile(w, r, candAbs)
						return
					}
				}
			}
			http.NotFound(w, r)
			return
		}

		if r.Method == http.MethodGet || r.Method == http.MethodHead {
			p := filepath.Join(s.WWWRoot, "index.html")
			if data, err := os.ReadFile(p); err == nil {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write(data)
				return
			}
		}
	}

	if serveEmbeddedSPA(w, r) {
		return
	}
	http.NotFound(w, r)
}

// WWWRootExists 检查磁盘上指定静态资源目录是否存在 index.html（不含 embed_frontend 回退，内嵌检测用 HasEmbeddedFrontend）。
func WWWRootExists(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, "index.html"))
	return err == nil && !fi.IsDir()
}

// ListenerState 返回当前单端口是否处于 HTTPS 态、固定监听地址与端口号（供 tlsconfig.Manager 展示）。
func (s *Server) ListenerState() (bool, string, int) {
	s.tlsMu.Lock()
	addr, port := s.listenAddr, s.listenPort
	s.tlsMu.Unlock()
	return s.httpsActive.Load(), addr, port
}

// ApplyTLS 原子切换同一固定端口上的 HTTP / HTTPS 协议模式（二选一，不重绑端口、不重启进程；
// 处于 HTTPS 时证书文件更新由 tls.Config.GetCertificate 零断连热生效）。
func (s *Server) ApplyTLS(st tlsconfig.Settings) error {
	if st.Mode == tlsconfig.ModeHTTP {
		s.httpsActive.Store(false)
		return nil
	}
	if s.TLS == nil || !s.TLS.HasLoadedCertificate() {
		return fmt.Errorf("尚未加载有效 HTTPS 证书")
	}
	s.httpsActive.Store(true)
	return nil
}

// singlePortTLSListener 在单个固定 TCP 监听端口上按原子标志二选一提供 HTTP 或 TLS（HTTPS/HTTP2）。
// Accept 本身无任何阻塞读，免疫慢连接攻击；切换协议无需重绑端口。
type singlePortTLSListener struct {
	net.Listener
	server *Server
	tlsCfg *tls.Config
}

func (l *singlePortTLSListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if l.server.httpsActive.Load() && l.tlsCfg != nil {
		return tls.Server(conn, l.tlsCfg), nil
	}
	return conn, nil
}

// ListenAndServe 在固定地址上启动单端口 HTTP/HTTPS 二选一服务（带优雅停机）。
func (s *Server) ListenAndServe(baseCtx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	s.tlsMu.Lock()
	s.listenAddr = addr
	s.listenPort = tlsconfig.ParseListenPort(addr)
	s.tlsMu.Unlock()
	return s.ServeListener(baseCtx, ln)
}

// ServeListener 使用既有 TCP 监听器提供单端口 HTTP/HTTPS 二选一服务（便于测试注入随机空闲端口）。
func (s *Server) ServeListener(baseCtx context.Context, ln net.Listener) error {
	s.tlsMu.Lock()
	if s.listenAddr == "" {
		s.listenAddr = ln.Addr().String()
	}
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		s.listenPort = tcpAddr.Port
	} else if s.listenPort == 0 {
		s.listenPort = tlsconfig.ParseListenPort(ln.Addr().String())
	}
	s.tlsMu.Unlock()

	var tlsCfg *tls.Config
	if s.TLS != nil {
		tlsCfg = &tls.Config{
			MinVersion:     tls.VersionTLS12,
			GetCertificate: s.TLS.GetCertificate,
			NextProtos:     []string{"h2", "http/1.1"},
		}
		s.TLS.SetHooks(s.ApplyTLS, s.ListenerState)
		if cur := s.TLS.CurrentSettings(); cur.Mode == tlsconfig.ModeHTTPS && s.TLS.HasLoadedCertificate() {
			s.httpsActive.Store(true)
		} else {
			s.httpsActive.Store(false)
		}
		s.TLS.StartWatcher(baseCtx)
	}

	h := s.Handler()
	srv := &http.Server{
		Addr:              s.listenAddr,
		Handler:           h,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	dynLn := &singlePortTLSListener{
		Listener: ln,
		server:   s,
		tlsCfg:   tlsCfg,
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(dynLn); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	select {
	case err := <-errCh:
		return err
	case <-baseCtx.Done():
		ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
		defer cancel()
		_ = srv.Shutdown(ctx)
		return nil
	}
}
