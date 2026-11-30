// Package web 宿主 HTTP 层：body 上限、gzip、静态 SPA 托管、动态内核路由代理。
package web

import (
	"compress/gzip"
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/kernel"
)

const (
	maxRequestBody = 100 << 20 // 100MB（对齐 .NET Kestrel 多模态 base64 需求）
	shutdownWait   = 15 * time.Second
)

// Server 宿主 HTTP 服务器。
type Server struct {
	Kernel  *kernel.Kernel
	WWWRoot string
}

// Handler 构建最终根路由。
// 关键约束（源自 rust-rewrite 教训）：中间件与守卫的覆盖关系必须有测试锁定，
// SPA fallback 的注册顺序不得影响 /api 守卫语义。
func (s *Server) Handler() http.Handler {
	root := chi.NewRouter()
	root.Use(limitBody(maxRequestBody))
	root.Use(gzipAPI)

	// 健康检查（免认证；动态内核路由中亦有同名端点，此处先行注册保证可达）
	root.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"status":"ok"}`)
	})

	// 登录前可用的状态端点（Phase 0 stub；Phase 1 auth 插件接管真实实现）。
	root.Get("/api/auth/status", s.handleAuthStatusStub)

	// 插件挂载命名空间 → 动态委托内核路由（内核内部已含守卫与热切换快照）。
	// 每次请求取 kernel.Router() 原子快照：插件启停即刻生效。
	dynamic := func(w http.ResponseWriter, r *http.Request) {
		s.Kernel.Router().ServeHTTP(w, r)
	}
	root.Handle("/api/admin/*", http.HandlerFunc(dynamic))
	root.Handle("/v1/*", http.HandlerFunc(dynamic))
	root.Handle("/mcp/*", http.HandlerFunc(dynamic))

	// 其余：静态资源 / SPA fallback（前端 history 路由）。
	root.NotFound(s.serveStaticOrSPA)
	root.MethodNotAllowed(s.serveStaticOrSPA)
	return root
}

// handleAuthStatusStub 对齐 .NET AuthApiController.Status 的响应形状
//（裸对象非信封；Phase 0 全 false，Phase 1 由 auth 插件提供真实数据）。
func (s *Server) handleAuthStatusStub(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_, _ = io.WriteString(w, `{"hasPassword":false,"isAuthenticated":false,"version":"`+
		appVersion+`","buildTime":"`+appBuildTime+`","features":{"oauthEnabled":false,`+
		`"oauthInspectionEnabled":false,"developerEnabled":false,"developerTabs":{`+
		`"invocations":false,"diagnosticDumps":false,"simulator":false,`+
		`"protocolDiagnostics":false,"sqlMigrations":false,"proxyProfiles":false}}}`)
}

var (
	appVersion   = "dev"
	appBuildTime = "dev"
)

// SetAppVersion 注入版本元数据（main 经 -ldflags 变量调用）。
func SetAppVersion(version, buildTime string) {
	if version != "" {
		appVersion = version
	}
	if buildTime != "" {
		appBuildTime = buildTime
	}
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

func (g *gzipResponseWriter) Write(b []byte) (int, error) {
	if !g.headerOnce.done.Load() {
		g.headerOnce.done.Store(true)
		ct := g.Header().Get("Content-Type")
		if strings.Contains(ct, "application/json") && g.acceptsGzip.Load() {
			g.Header().Set("Content-Encoding", "gzip")
			g.Header().Del("Content-Length")
			g.gw = gzip.NewWriter(g.ResponseWriter)
		}
	}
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
	if s.WWWRoot == "" {
		http.NotFound(w, r)
		return
	}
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

	// /assets/* 强缓存 1 年 immutable（对齐 .NET UseStaticFiles 策略）。
	if strings.HasPrefix(r.URL.Path, "/assets/") {
		p := filepath.Join(s.WWWRoot, filepath.Clean("/"+r.URL.Path))
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
			http.ServeFile(w, r, p)
			return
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
	http.NotFound(w, r)
}

// 静态目录存在性检查（启动日志用）。
func WWWRootExists(dir string) bool {
	if dir == "" {
		return false
	}
	fi, err := os.Stat(filepath.Join(dir, "index.html"))
	return err == nil && !fi.IsDir()
}

// ListenAndServe 带优雅停机的服务入口。
func (s *Server) ListenAndServe(baseCtx context.Context, addr string) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           s.Handler(),
		ReadHeaderTimeout: 20 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			errCh <- err
			return
		}
		errCh <- nil
	}()
	ctx, cancel := context.WithTimeout(baseCtx, shutdownWait)
	defer cancel()
	select {
	case err := <-errCh:
		return err
	case <-baseCtx.Done():
		_ = srv.Shutdown(ctx)
		return nil
	}
}
