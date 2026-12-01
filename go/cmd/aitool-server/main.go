// aitool-server 宿主外壳：配置加载、微内核装配、SPA 托管、优雅停机。
// Build Tags：
//
//	默认（full）           —— 全功能 100% 复刻版
//	-tags minimal_gateway  —— 仅核心网关 + 基础管理插件（Phase 2 起生效）
//	-tags embed_frontend   —— go:embed 打包 wwwroot 单文件部署（发布脚本注入）
//	-tags wasm_plugins     —— wazero Tier 3B 插件桥（默认 0 字节）
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"github.com/kaixin1995/AITool/go/internal/config"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/metrics"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/auth"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func main() {
	configPath := flag.String("config", "appsettings.json", "配置文件路径")
	wwwroot := flag.String("wwwroot", "wwwroot", "前端静态资源目录")
	port := flag.Int("port", 0, "覆盖监听端口（优先于配置/环境变量）")
	dbPath := flag.String("db", "aitool.db", "SQLite 数据库路径")
	flag.Parse()

	// 可执行目录兜底：发布形态下配置与 wwwroot 随二进制同目录
	exeDir := ""
	if p, err := os.Executable(); err == nil {
		exeDir = filepath.Dir(p)
	}
	resolvePath := func(p string) string {
		if filepath.IsAbs(p) || p == "" {
			return p
		}
		if _, err := os.Stat(p); err == nil {
			return p
		}
		if exeDir != "" {
			cand := filepath.Join(exeDir, p)
			if _, err := os.Stat(cand); err == nil {
				return cand
			}
		}
		return p
	}

	cfg, err := config.Load(resolvePath(*configPath))
	if err != nil {
		fmt.Fprintf(os.Stderr, "配置加载失败: %v\n", err)
		os.Exit(1)
	}
	if *port > 0 {
		cfg.Server.Port = *port
	}

	logger := logging.New(resolvePath(cfg.Logging.Dir), cfg.Logging.Level)
	config.ApplyMemoryGuard(cfg, logger)

	gauge := metrics.NewGauge(timeNowMillis())
	idleCancel := config.StartIdleReleaser(context.Background(), cfg, gauge, logger)
	defer idleCancel()

	// 本地认证材料：签名密钥（配置优先，否则 .aitool-auth.json 自动生成）
	localAuth := crypto.NewLocalAuthSettings("")
	signingKey, err := localAuth.ResolveSigningKey(cfg.Jwt.SigningKey)
	if err != nil {
		logger.Error("宿主: 解析签名密钥失败", "error", err)
		os.Exit(1)
	}
	authPlugin := &auth.Plugin{Auth: localAuth, Limiter: crypto.NewLoginRateLimitService()}
	// 存储先装配（JWT refresh 落库与 auth status 读设置依赖），JWT 随后构建
	var jwtSvc *crypto.JWTService
	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler {
		if jwtSvc == nil {
			// 存储装配前窗口：保守 401（启动序列毫秒级，无实际请求）
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`))
			})
		}
		return auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())(next)
	}})
	defer k.Shutdown(context.Background())

	srv := &web.Server{Kernel: k, WWWRoot: resolvePath(*wwwroot)}

	if web.WWWRootExists(srv.WWWRoot) {
		logger.Info("宿主: SPA 静态资源已挂载", "wwwroot", srv.WWWRoot)
	} else {
		logger.Warn("宿主: 未找到 wwwroot/index.html，仅提供 API", "wwwroot", srv.WWWRoot)
	}

	// Phase 1：存储底座（30 表幂等初始化 + 老库补列迁移）。
	backend, err := sqlite.Open(resolvePath(*dbPath), logger)
	if err != nil {
		logger.Error("宿主: 打开数据库失败", "error", err, "path", *dbPath)
		os.Exit(1)
	}
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		logger.Error("宿主: 数据库初始化失败", "error", err)
		os.Exit(1)
	}
	if err := k.AttachStateStore(context.Background(), kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		logger.Warn("宿主: 加载插件持久化状态告警", "error", err)
	}
	jwtSvc, err = crypto.NewJWTService(crypto.JWTOptions{
		Issuer: cfg.Jwt.Issuer, Audience: cfg.Jwt.Audience, SigningKey: signingKey,
		AccessTokenMinutes: cfg.Jwt.AccessTokenMinutes, RefreshTokenDays: cfg.Jwt.RefreshTokenDays,
	}, backend.Writer())
	if err != nil {
		logger.Error("宿主: 构建 JWT 服务失败", "error", err)
		os.Exit(1)
	}
	authPlugin.JWT = jwtSvc
	authPlugin.Reader = backend.Reader()
	if err := k.Register(authPlugin); err != nil {
		logger.Error("宿主: 注册认证插件失败", "error", err)
		os.Exit(1)
	}
	// 热路径元数据缓存 + 管理核心（G2.1/G2.4）
	metaCache := metadata.NewCache(backend.Reader(), logger)
	unsubMeta := k.Events().Subscribe([]string{"metadata.changed"}, func(ctx context.Context, evt pluginsdk.Event) error {
		metaCache.Invalidate()
		return nil
	})
	defer unsubMeta()
	// 本地 JSON 文件（价格表 / 厂商目录）以工作目录为准：已存在的运行时文件优先，全新部署用内嵌 .NET 模板兜底。
	pricingSvc := pricing.NewDefault(".", logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(".")
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	gwWiring, err := newGatewayWiring(
		context.Background(),
		resolvePath(*dbPath),
		resolvePath("client-header-profiles.json"),
		resolvePath(*wwwroot),
		backend,
		metaCache,
		circuits,
		forwarder,
		logger,
	)
	if err != nil {
		logger.Error("宿主: 构建网关装配器失败", "error", err)
		os.Exit(1)
	}
	// OAuth 专用栈插件（网络绑定 + 请求头模板库均已接入）。
	codexPlugin := codex.NewPlugin(gwWiring.wireCodexDeps(codex.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Versions: &codex.ClientVersionResolver{},
		Pricing:  pricingSvc,
		Cache:    oauthcore.InvalidateAll(metaCache.Invalidate),
		Logger:   logger,
	}))
	googlePlugin := google.NewPlugin(gwWiring.wireGoogleDeps(google.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Cache:  google.NewCacheAdapter(metaCache.Invalidate),
		Logger: logger,
	}))
	kimiPlugin := kimi.NewPlugin(gwWiring.wireKimiDeps(kimi.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Cache:  kimi.NewCacheAdapter(metaCache.Invalidate),
		Logger: logger,
	}))
	xaiPlugin := xai.NewPlugin(gwWiring.wireXaiDeps(xai.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Cache:  xai.NewCacheAdapter(metaCache.Invalidate),
		Logger: logger,
	}))
	adminCore := admincore.New(gwWiring.wireAdminDeps(admincore.Deps{
		Reader: backend.Reader(), Writer: backend.Writer(), Cache: metaCache,
		Pricing: pricingSvc, VendorCatalog: vendorSvc,
		OnOAuthFeatureToggle: func(enabled bool) {
			// 设置行已落库（.NET：UpdateAsync 先写设置，再通知各额度提供方 ApplyFeatureToggleAsync）。
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, plugin := range []interface {
				ApplyFeatureToggle(ctx context.Context, enabled bool) error
			}{codexPlugin, googlePlugin, kimiPlugin, xaiPlugin, gwWiring.devicePlugin} {
				if err := plugin.ApplyFeatureToggle(ctx, enabled); err != nil {
					logger.Error("开关同步: OAuth 总开关 → 账号启停失败", "enabled", enabled, "error", err)
				}
			}
			logger.Info("开关同步: OAuth 总开关", "enabled", enabled)
		},
	}))
	// G3.6：OpenAI 入站 + 代理组件（熔断/并发/转发/遥测）
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()
	gwWiring.attachTelemetry(telemetry)
	gwWiring.buildInspection(codexPlugin, googlePlugin, kimiPlugin, xaiPlugin)
	inboundDeps := gwWiring.wireInboundDeps(inbound.Deps{Cache: metaCache, Circuits: circuits,
		Concurrency: limiter, Forwarder: forwarder, Telemetry: telemetry},
		codexPlugin, googlePlugin, kimiPlugin, xaiPlugin)
	inboundDeps.PipelineHooks = func() []pluginsdk.ProxyLifecycleHook {
		if s := k.Pipeline(); s != nil {
			return s.Hooks
		}
		return nil
	}
	inboundPlugin := inbound.New(inboundDeps)
	if err := k.Register(inboundPlugin); err != nil {
		logger.Error("宿主: 注册入站插件失败", "error", err)
		os.Exit(1)
	}
	if err := gwWiring.registerExtendedPlugins(k, inboundDeps); err != nil {
		logger.Error("宿主: 注册扩展入站/出口插件失败", "error", err)
		os.Exit(1)
	}
	if err := gwWiring.registerObservabilityPlugins(k, pricingSvc, metaCache, inboundPlugin, circuits, telemetry); err != nil {
		logger.Error("宿主: 注册管理可观测性插件失败", "error", err)
		os.Exit(1)
	}
	if err := gwWiring.registerPhase9Plugins(k, inboundPlugin, limiter, localAuth, authPlugin.Limiter, pricingSvc, resolvePath(cfg.Logging.Dir), resolvePath("plugins"), resolvePath("sql-migrations")); err != nil {
		logger.Error("宿主: 注册网关增强/开发者工具插件失败", "error", err)
		os.Exit(1)
	}
	if err := k.Register(adminCore); err != nil {
		logger.Error("宿主: 注册管理核心失败", "error", err)
		os.Exit(1)
	}
	if err := k.Register(codexPlugin); err != nil {
		logger.Error("宿主: 注册 Codex OAuth 插件失败", "error", err)
		os.Exit(1)
	}
	if err := k.Register(googlePlugin); err != nil {
		logger.Error("宿主: 注册 Google OAuth 插件失败", "error", err)
		os.Exit(1)
	}
	if err := k.Register(kimiPlugin); err != nil {
		logger.Error("宿主: 注册 Kimi OAuth 插件失败", "error", err)
		os.Exit(1)
	}
	if err := k.Register(xaiPlugin); err != nil {
		logger.Error("宿主: 注册 xAI OAuth 插件失败", "error", err)
		os.Exit(1)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		logger.Error("宿主: 注册存储插件失败", "error", err)
		os.Exit(1)
	}
	if err := k.ActivateAll(context.Background()); err != nil {
		logger.Error("宿主: 插件激活失败", "error", err)
		os.Exit(1)
	}
	if gwWiring.declarativeEngine != nil {
		if snap, derr := gwWiring.declarativeEngine.Reload(context.Background()); derr != nil {
			logger.Warn("宿主: 声明式扩展插件加载告警", "error", derr)
		} else if len(snap.Errors) > 0 {
			logger.Warn("宿主: 部分声明式扩展加载失败", "errors", snap.Errors)
		}
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	addr := cfg.ListenAddr()
	logger.Info("宿主: 启动", "addr", addr, "version", config.Version, "buildTime", config.BuildTime)
	if err := srv.ListenAndServe(ctx, addr); err != nil {
		logger.Error("宿主: HTTP 服务异常退出", "error", err)
		k.Shutdown(context.Background())
		os.Exit(1)
	}
	logger.Info("宿主: 已优雅退出")
}

func timeNowMillis() int64 { return time.Now().UnixMilli() }
