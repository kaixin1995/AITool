// Package web 宿主 HTTP/HTTPS 层：安全响应头、域名绑定、强制 HTTPS、动态证书热重载、body 上限、gzip、静态 SPA 托管、动态内核路由代理。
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

// Server 宿主 HTTP/HTTPS 服务器。
type Server struct {
	Kernel   *kernel.Kernel
	WWWRoot  string
	InFlight *metrics.Gauge
	TLS      *tlsconfig.Manager

	tlsMu        sync.Mutex
	handler      http.Handler
	httpsSrv     *http.Server
	httpsPort    int
	httpsAddr    string
	httpsRunning bool
}

// Handler 构建最终根路由。
// 关键约束（源自 rust-rewrite 教训）：中间件与守卫的覆盖关系必须有测试锁定，
// SPA fallback 的注册顺序不得影响 /api 守卫语义。
func (s *Server) Handler() http.Handler {
	root := chi.NewRouter()
	root.Use(s.securityHeaders)
	root.Use(s.domainAndHTTPSGuard)
	root.Use(limitBody(maxRequestBody))
	root.Use(gzipAPI)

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
	root.Handle("/v1/*", http.HandlerFunc(dynamicProxy))
	root.Handle("/mcp/*", http.HandlerFunc(dynamicProxy))

	// 其余：静态资源 / SPA fallback（前端 history 路由）。
	root.NotFound(s.serveStaticOrSPA)
	root.MethodNotAllowed(s.serveStaticOrSPA)
	return root
}

// ---- 安全头、域名绑定与强制 HTTPS 中间件 ----

func (s *Server) securityHeaders(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		if strings.HasPrefix(r.URL.Path, "/api/") {
			h.Set("Cache-Control", "no-store")
		}
		if s.TLS != nil && s.TLS.CurrentSettings().Mode == tlsconfig.ModeForceHTTPS {
			if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
				h.Set("Strict-Transport-Security", "max-age=31536000; includeSubDomains")
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) domainAndHTTPSGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.TLS == nil {
			next.ServeHTTP(w, r)
			return
		}
		st := s.TLS.CurrentSettings()
		isLocalHealth := r.URL.Path == "/health" && isLoopbackRemote(r.RemoteAddr)

		// 1) 严格域名绑定：拒绝直接扫 IP 或未绑定的 Host
		if st.StrictDomain && !isLocalHealth && !s.TLS.IsHostAllowed(r.Host) {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusMisdirectedRequest)
			_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"当前服务已启用严格域名绑定，请使用已配置的域名访问","errorCode":"domain_not_allowed"}`)
			return
		}

		// 2) 强制 HTTPS：HTTP 访问自动跳转到 HTTPS（本机 /health 探测豁免）
		if st.Mode == tlsconfig.ModeForceHTTPS && !isLocalHealth &&
			r.TLS == nil && !strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
			targetHost := s.TLS.PrimaryDomain()
			if targetHost == "" {
				targetHost = tlsconfig.StripHostPort(r.Host)
			}
			if targetHost != "" {
				if st.HTTPSPort > 0 && st.HTTPSPort != 443 {
					if strings.Contains(targetHost, ":") {
						targetHost = fmt.Sprintf("[%s]:%d", targetHost, st.HTTPSPort)
					} else {
						targetHost = fmt.Sprintf("%s:%d", targetHost, st.HTTPSPort)
					}
				} else if strings.Contains(targetHost, ":") {
					targetHost = fmt.Sprintf("[%s]", targetHost)
				}
				targetURL := "https://" + targetHost + r.URL.RequestURI()
				code := http.StatusMovedPermanently
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					code = http.StatusPermanentRedirect
				}
				http.Redirect(w, r, targetURL, code)
				return
			}
		}

		next.ServeHTTP(w, r)
	})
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

// gzipAPI 仅对 /api/* 的响应启用 gzip（绝不触碰 /v1、/mcp 的 SSE 流式响应）。
type gzipResponseWriter struct {
	http.ResponseWriter
	acceptsGzip atomic.Bool
	headerOnce  syncOnce
	gw          *gzip.Writer
}

type syncOnce struct{ done atomic.Bool }

// maybeCompress 首次 WriteHeader/Write 时判定：Content-Type 已定 → 立即决定是否压缩
// （必须在 WriteHeader 透传前置好 Content-Encoding，否则头已固化）。
func (g *gzipResponseWriter) maybeCompress() {
	if !g.headerOnce.done.CompareAndSwap(false, true) {
		return
	}
	ct := g.Header().Get("Content-Type")
	if strings.Contains(ct, "application/json") && g.acceptsGzip.Load() {
		g.Header().Set("Content-Encoding", "gzip")
		g.Header().Del("Content-Length")
		g.gw = gzip.NewWriter(g.ResponseWriter)
	}
}

func (g *gzipResponseWriter) WriteHeader(status int) {
	g.maybeCompress()
	g.ResponseWriter.WriteHeader(status)
}

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	g.maybeCompress()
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

// gzipAPI 中间件：请求进入时包装 writer；按首个写出的 Content-Type 决定是否压缩。
func gzipAPI(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		accepts := strings.Contains(r.Header.Get("Accept-Encoding"), "gzip")
		gw := &gzipResponseWriter{ResponseWriter: w}
		gw.acceptsGzip.Store(accepts)
		defer func() {
			if gw.gw != nil {
				_ = gw.gw.Close()
			}
		}()
		next.ServeHTTP(gw, r)
	})
}

// ---- 静态与 SPA ----

func (s *Server) serveStaticOrSPA(w http.ResponseWriter, r *http.Request) {
	// /api 未匹配 → 401（对齐 .NET：认证守卫先于路由匹配，未认证一律 401 不泄露端点存在性；
	// Phase 1 认证插件接管后，已认证的未知路径再回 JSON 404）。
	if strings.HasPrefix(r.URL.Path, "/api/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`)
		return
	}
	// /v1 与 /mcp 未匹配路由：JSON 404（代理端点自带 AccessKey 认证，不走 /api 守卫）。
	if strings.HasPrefix(r.URL.Path, "/v1/") || strings.HasPrefix(r.URL.Path, "/mcp/") {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `{"success":false,"data":null,"message":"接口不存在","errorCode":"not_found"}`)
		return
	}

	if s.WWWRoot != "" {
		// /assets/* 强缓存 1 年 immutable（对齐 .NET UseStaticFiles 策略，附加目录越界校验）。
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

		// 其他 GET → index.html（SPA history fallback，no-cache）。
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

// 静态目录存在性检查（启动日志用）。
func WWWRootExists(dir string) bool {
	if hasEmbeddedFrontend() {
		return true
	}
	if dir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, "index.html"))
	return err == nil && !fi.IsDir()
}

// HTTPSState 返回当前 HTTPS 监听状态（供 tlsconfig.Manager 展示）。
func (s *Server) HTTPSState() (bool, string) {
	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()
	return s.httpsRunning, s.httpsAddr
}

// ApplyTLS 动态启停或重绑原生 HTTPS 监听器（无需重启进程；证书内容变更时零断连热切换）。
func (s *Server) ApplyTLS(st tlsconfig.Settings) error {
	s.tlsMu.Lock()
	defer s.tlsMu.Unlock()

	if st.Mode == tlsconfig.ModeHTTP {
		s.stopHTTPSLocked()
		return nil
	}
	if s.TLS == nil || !s.TLS.HasLoadedCertificate() {
		return fmt.Errorf("尚未加载有效 HTTPS 证书")
	}
	// 同端口已在运行：GetCertificate 自动取最新内存证书，无需重绑端口，零断连！
	if s.httpsRunning && s.httpsPort == st.HTTPSPort {
		return nil
	}
	h := s.handler
	if h == nil {
		h = s.Handler()
		s.handler = h
	}
	addr := fmt.Sprintf(":%d", st.HTTPSPort)
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("HTTPS 端口 %d 监听失败（%v）；如使用 443 端口请确认权限或执行 setcap 'cap_net_bind_service=+ep' aitool-server，或改用 8443 等非特权端口", st.HTTPSPort, err)
	}
	tlsCfg := &tls.Config{
		MinVersion:     tls.VersionTLS12,
		GetCertificate: s.TLS.GetCertificate,
		NextProtos:     []string{"h2", "http/1.1"},
	}
	tlsLn := tls.NewListener(ln, tlsCfg)
	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}

	// 新端口监听就绪后再平滑关闭旧 HTTPS 监听
	oldSrv := s.httpsSrv
	s.httpsSrv = srv
	s.httpsPort = st.HTTPSPort
	s.httpsAddr = addr
	s.httpsRunning = true

	go func(cur *http.Server, l net.Listener) {
		_ = cur.Serve(l)
		s.tlsMu.Lock()
		if s.httpsSrv == cur {
			s.httpsSrv = nil
			s.httpsRunning = false
			s.httpsAddr = ""
			s.httpsPort = 0
		}
		s.tlsMu.Unlock()
	}(srv, tlsLn)

	if oldSrv != nil {
		go func(o *http.Server) {
			ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
			defer cancel()
			_ = o.Shutdown(ctx)
		}(oldSrv)
	}
	return nil
}

func (s *Server) stopHTTPSLocked() {
	if s.httpsSrv == nil {
		s.httpsRunning = false
		s.httpsAddr = ""
		s.httpsPort = 0
		return
	}
	old := s.httpsSrv
	s.httpsSrv = nil
	s.httpsRunning = false
	s.httpsAddr = ""
	s.httpsPort = 0
	go func(o *http.Server) {
		ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
		defer cancel()
		_ = o.Shutdown(ctx)
	}(old)
}

// ListenAndServe 带优雅停机的 HTTP (+ 可选原生 HTTPS) 服务入口。
func (s *Server) ListenAndServe(baseCtx context.Context, addr string) error {
	h := s.Handler()
	s.tlsMu.Lock()
	s.handler = h
	s.tlsMu.Unlock()

	if s.TLS != nil {
		s.TLS.SetHooks(s.ApplyTLS, s.HTTPSState)
		if cur := s.TLS.CurrentSettings(); cur.Mode != tlsconfig.ModeHTTP && s.TLS.HasLoadedCertificate() {
			if err := s.ApplyTLS(cur); err != nil {
				// HTTPS 端口绑定失败不阻断 HTTP 管理入口，管理员可登录 HTTP 修正配置
				fmt.Fprintf(os.Stderr, "[warn] 启动原生 HTTPS 监听失败: %v\n", err)
			}
		}
		s.TLS.StartWatcher(baseCtx)
	}

	srv := &http.Server{
		Addr:              addr,
		Handler:           h,
		ReadHeaderTimeout: 20 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	select {
	case err := <-errCh:
		s.tlsMu.Lock()
		s.stopHTTPSLocked()
		s.tlsMu.Unlock()
		return err
	case <-baseCtx.Done():
		ctx, cancel := context.WithTimeout(context.Background(), shutdownWait)
		defer cancel()
		s.tlsMu.Lock()
		httpsSrv := s.httpsSrv
		s.httpsSrv = nil
		s.httpsRunning = false
		s.tlsMu.Unlock()
		if httpsSrv != nil {
			_ = httpsSrv.Shutdown(ctx)
		}
		_ = srv.Shutdown(ctx)
		return nil
	}
}
