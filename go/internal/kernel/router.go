package kernel

import (
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// GuardFunc /api 守卫中间件签名（宿主注入 JWT 校验；Phase 0 为占位 401）。
// next 表示通过校验后的处理链。
type GuardFunc func(next http.Handler) http.Handler

// PassthroughGuard 透传守卫：内核级路由生命周期测试用（401 语义由 web 层测试锁定）。
func PassthroughGuard() GuardFunc {
	return func(next http.Handler) http.Handler { return next }
}

// UnauthenticatedGuard Phase 0 占位守卫：除白名单外全部 401 JSON
// （对齐 .NET：{success:false, message, errorCode:"unauthenticated"}）。
func UnauthenticatedGuard(whitelist []string) GuardFunc {
	allow := make(map[string]struct{}, len(whitelist))
	for _, p := range whitelist {
		allow[p] = struct{}{}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, ok := allow[r.URL.Path]; ok {
				next.ServeHTTP(w, r)
				return
			}
			writeUnauthorized(w)
		})
	}
}

func writeUnauthorized(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`))
}

func writeNotFoundJSON(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"success":false,"data":null,"message":"接口不存在","errorCode":"not_found"}`))
}

// ApiAuthWhitelist /api 守卫匿名白名单（与 .NET Program.cs 口径一致，另含图形验证码、ZeroGate OIDC 及手机离线应急回调端点）。
func ApiAuthWhitelist() []string {
	return []string{
		"/api/auth/status",
		"/api/auth/captcha",
		"/api/auth/setup",
		"/api/auth/login",
		"/api/auth/refresh",
		"/api/auth/logout",
		"/api/auth/oidc/login",
		"/api/auth/oidc/callback",
		"/api/auth/oidc/exchange",
		"/api/auth/offline/challenge",
		"/api/auth/offline/submit",
		"/api/auth/offline/poll",
		"/api/auth/offline/exchange",
	}
}

// DynamicRouter 动态路由：插件启停时整体重建 chi.Router 并原子替换
// （chi 无卸载 API；r.Use 只包裹注册时已有路由，因此守卫必须在重建时最先挂入，
// 且重建后的覆盖关系由专门集成测试锁定——见 test/parity）。
type DynamicRouter struct {
	ptr atomic.Pointer[routerBox]
}

// routerBox 装箱：atomic.Pointer 要求指针元素类型，chi.Router 是接口。
type routerBox struct{ r chi.Router }

func (d *DynamicRouter) Load() chi.Router {
	b := d.ptr.Load()
	if b == nil {
		return nil
	}
	return b.r
}

func (d *DynamicRouter) Store(r chi.Router) { d.ptr.Store(&routerBox{r: r}) }

// rebuildRouter 由内核调用：全量重建。
func (k *Kernel) rebuildRouter() {
	root := chi.NewRouter()

	// NotFound 兜底：/api 未知路径同样先过守卫（对齐 .NET「认证中间件先于
	// 路由匹配」，杜绝未知管理路径绕过守卫；透传守卫下表现为 JSON 404）。
	// 插件挂载前缀下的未匹配路径也走它（chi 的 Mount 不会回落到父路由 NotFound）。
	notFound := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") {
			k.guard(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				writeNotFoundJSON(w)
			})).ServeHTTP(w, r)
			return
		}
		writeNotFoundJSON(w)
	})

	// 1) /health（免认证，对齐 .NET MapGet("/health")）
	root.Get("/health", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})

	// 2) 插件中心控制面（内核自带，受 /api 守卫保护）
	root.Group(func(r chi.Router) {
		r.Use(k.guard)
		r.Mount("/api/admin/plugins", k.controlPlaneRouter())
	})

	// 3) 各插件 Admin 模块（同一守卫之下）
	root.Group(func(r chi.Router) {
		r.Use(k.guard)
		reg := k.registry
		reg.mu.RLock()
		mounts := make([]pluginsdk.RouteMount, 0)
		for _, id := range reg.order {
			e := reg.entries[id]
			if e.state != pluginsdk.StateActive || e.contributions == nil {
				continue
			}
			mounts = append(mounts, e.contributions.adminMounts...)
		}
		reg.mu.RUnlock()
		mountGroupedRoutes(r, mounts, notFound)
	})

	// 4) 入站协议（/v1 等代理端点，AccessKey 由入站插件自校验，不走 /api 守卫）
	{
		reg := k.registry
		reg.mu.RLock()
		mounts := make([]pluginsdk.RouteMount, 0)
		for _, id := range reg.order {
			e := reg.entries[id]
			if e.state != pluginsdk.StateActive || e.contributions == nil {
				continue
			}
			mounts = append(mounts, e.contributions.inboundMounts...)
		}
		reg.mu.RUnlock()
		mountGroupedRoutes(root, mounts, notFound)
	}

	// 5) NotFound 兜底：/api 未知路径同样先过守卫（对齐 .NET「认证中间件先于
	// 路由匹配」，杜绝未知管理路径绕过守卫；透传守卫下表现为 JSON 404）。
	root.NotFound(notFound)

	k.router.Store(root)
}

// mountGroupedRoutes 按挂载前缀分组后再 Mount 到 chi：同一前缀由多个插件共同扩展
// （如 OpenAI / Anthropic / Responses / GatewayTools 共用 "/v1"）只创建一个子路由器，
// 避免 chi 对同一路径重复 Mount 引发 panic。
func mountGroupedRoutes(parent chi.Router, mounts []pluginsdk.RouteMount, notFound http.HandlerFunc) {
	if len(mounts) == 0 {
		return
	}
	order := make([]string, 0, len(mounts))
	byPattern := make(map[string][]func(chi.Router), len(mounts))
	for _, m := range mounts {
		if m.Mount == nil || m.Pattern == "" {
			continue
		}
		if _, seen := byPattern[m.Pattern]; !seen {
			order = append(order, m.Pattern)
		}
		byPattern[m.Pattern] = append(byPattern[m.Pattern], m.Mount)
	}
	for _, pattern := range order {
		sub := chi.NewRouter()
		for _, fn := range byPattern[pattern] {
			fn(sub)
		}
		// 插件挂载前缀下的未匹配路径与宿主未知路径同一兜底（chi 的 Mount 不会回落到父路由 NotFound）。
		sub.NotFound(notFound)
		parent.Mount(pattern, sub)
	}
}
