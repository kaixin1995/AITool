// aitool-server 宿主外壳：配置加载、微内核装配、SPA 托管、优雅停机。
// Build Tags：
//
//	默认（full）           —— 全功能 100% 复刻版
//	-tags minimal_gateway  —— 仅核心网关 + 基础管理插件（低内存裁剪）
//	-tags embed_frontend   —— go:embed 打包 wwwroot 单文件部署
//	-tags wasm_plugins     —— wazero Tier 3B 插件桥（默认 0 字节）
package main

import (
	"context"
	"flag"
	"fmt"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/bridge/wasm"
	"github.com/kaixin1995/AITool/go/internal/config"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/metrics"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/auth"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func main() {
	configPath := flag.String("config", "appsettings.json", "配置文件路径")
	wwwroot := flag.String("wwwroot", "wwwroot", "前端静态资源目录")
	port := flag.Int("port", 0, "覆盖监听端口（优先于配置/环境变量）")
	dbPath := flag.String("db", "aitool.db", "SQLite 数据库路径")
	masterKeyPath := flag.String("master-key", "", "主密钥文件路径（默认按 AI_TOOL_MASTER_KEY_FILE -> $CREDENTIALS_DIRECTORY/master.key -> 数据库同目录 .aitool-master.key 解析）")
	pprofAddr := flag.String("pprof", os.Getenv("AI_TOOL_PPROF_ADDR"), "可选 pprof 监听地址（默认关闭，例 127.0.0.1:6060）")
	showVersion := flag.Bool("version", false, "打印版本后退出")
	flag.Parse()

	if *showVersion {
		fmt.Printf("aitool-server %s (%s built %s)\n", config.EffectiveVersion(), buildFlavor, config.EffectiveBuildTime())
		return
	}

	exePath, _ := os.Executable()
	exeDir := filepath.Dir(exePath)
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

	if *pprofAddr != "" {
		addr := *pprofAddr
		go func() {
			logger.Info("宿主: 启动 pprof 诊断端口", "addr", addr)
			if perr := http.ListenAndServe(addr, nil); perr != nil {
				logger.Warn("宿主: pprof 监听退出", "error", perr)
			}
		}()
	}

	gauge := metrics.NewGauge(timeNowMillis())

	resolvedDB := resolvePath(*dbPath)
	authPath := resolveAuthPath(resolvedDB, resolvePath(".aitool-auth.json"))
	localAuth := crypto.NewLocalAuthSettings(authPath)
	signingKey, err := localAuth.ResolveSigningKey(cfg.Jwt.SigningKey)
	if err != nil {
		logger.Error("宿主: 解析签名密钥失败", "error", err)
		os.Exit(1)
	}
	authPlugin := &auth.Plugin{
		Auth:    localAuth,
		Limiter: crypto.NewLoginRateLimitService(),
		Captcha: crypto.NewCaptchaService(),
	}

	var jwtSvc *crypto.JWTService
	var zgMgr *zerogate.Manager
	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if jwtSvc == nil {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`))
				return
			}
			guarded := next
			if zgMgr != nil {
				guarded = zerogate.ApprovalGuard(zgMgr)(guarded)
			}
			auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())(guarded).ServeHTTP(w, r)
		})
	}})
	defer k.Shutdown(context.Background())

	tlsPath := filepath.Join(filepath.Dir(resolvedDB), tlsconfig.FileName)
	tlsMgr, err := tlsconfig.NewManager(tlsPath, logger)
	if err != nil {
		logger.Warn("宿主: 加载 TLS 配置失败，将回退 HTTP 模式", "error", err)
		tlsMgr, _ = tlsconfig.NewManager(filepath.Join(os.TempDir(), tlsconfig.FileName), logger)
	}
	srv := &web.Server{Kernel: k, WWWRoot: resolvePath(*wwwroot), InFlight: gauge, TLS: tlsMgr}
	if web.WWWRootExists(srv.WWWRoot) {
		logger.Info("宿主: SPA 静态资源已挂载", "wwwroot", srv.WWWRoot)
	} else if web.HasEmbeddedFrontend() {
		logger.Info("宿主: 已启用内嵌前端静态资源 (embed_frontend)")
	} else {
		logger.Warn("宿主: 未找到 wwwroot/index.html，仅提供 API", "wwwroot", srv.WWWRoot)
	}

	resolvedMasterKey := crypto.ResolveMasterKeyPath(*masterKeyPath, resolvedDB)
	vault, err := crypto.OpenVault(resolvedMasterKey)
	if err != nil {
		logger.Error("宿主: 加载主密钥失败", "error", err)
		os.Exit(1)
	}
	storage.SetSecretCodec(vault)
	logger.Info("宿主: 已加载主密钥", "source", masterKeySourceLabel(resolvedMasterKey, resolvedDB))

	zgPath := filepath.Join(filepath.Dir(resolvedDB), zerogate.FileName)
	zgMgr, err = zerogate.NewManager(zgPath, vault, logger)
	if err != nil {
		logger.Warn("宿主: 加载 ZeroGate 配置失败，将回退默认未启用状态", "error", err)
		zgMgr, _ = zerogate.NewManager(filepath.Join(os.TempDir(), zerogate.FileName), vault, logger)
	}
	authPlugin.ZeroGate = zgMgr

	backend, err := sqlite.OpenWithVault(resolvedDB, vault, logger)
	if err != nil {
		logger.Error("宿主: 打开数据库失败", "error", err, "path", *dbPath)
		os.Exit(1)
	}
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		logger.Error("宿主: 数据库初始化失败", "error", err)
		os.Exit(1)
	}
	if _, _, err := backend.SealPlaintextSecrets(context.Background(), vault, false); err != nil {
		logger.Error("宿主: 数据库敏感字段加密加固失败", "error", err)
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
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		logger.Error("宿主: 注册存储插件失败", "error", err)
		os.Exit(1)
	}

	metaCache := metadata.NewCache(backend.Reader(), logger)
	unsubMeta := k.Events().Subscribe([]string{"metadata.changed"}, func(ctx context.Context, evt pluginsdk.Event) error {
		metaCache.Invalidate()
		return nil
	})
	defer unsubMeta()

	pricingSvc := pricing.NewDefault(".", logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(".")
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	if rt, rerr := metaCache.GetRuntimeSettings(context.Background()); rerr == nil && rt != nil {
		blockDur := 2 * time.Minute
		if rt.CircuitBreakerRecoveryMinutes > 0 {
			blockDur = time.Duration(rt.CircuitBreakerRecoveryMinutes) * time.Minute
		}
		failThreshold := 5
		if rt.CircuitBreakerFailureThreshold > 0 {
			failThreshold = rt.CircuitBreakerFailureThreshold
		}
		circuits.UpdateOptions(blockDur, failThreshold)
	}
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	forwarder.Logger = logger
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	defer telemetry.Close()

	afterActivate, err := setupFullOrMinimalStackWithSecurity(
		context.Background(), k, resolvedDB, resolvePath(*wwwroot),
		backend, metaCache, pricingSvc, vendorSvc,
		localAuth, authPlugin.Limiter, tlsMgr, vault, zgMgr, circuits, limiter, forwarder, telemetry,
		resolvePath(cfg.Logging.Dir), resolvePath("plugins"), resolvePath("sql-migrations"),
		logger,
	)
	if err != nil {
		logger.Error("宿主: 装配插件栈失败", "error", err)
		os.Exit(1)
	}

	if err := k.ActivateAll(context.Background()); err != nil {
		logger.Error("宿主: 插件激活失败", "error", err)
		os.Exit(1)
	}
	if afterActivate != nil {
		afterActivate(context.Background())
	}

	idleCancel := config.StartIdleReleaser(context.Background(), cfg, gauge, logger,
		func() { backend.ShrinkMemory(context.Background()) },
		func() { forwarder.CloseIdleConnections() },
		func() {
			if tr, ok := http.DefaultTransport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		},
		func() { k.Events().Publish("runtime.idle", nil) },
	)
	defer idleCancel()

	wasmEng := wasm.NewEngine()
	defer wasmEng.Close(context.Background())

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if zgMgr != nil {
		stopZGSync := zgMgr.StartBackgroundSync(ctx)
		defer stopZGSync()
	}
	startSIGHUPCertReloader(ctx, tlsMgr, logger)
	addr := cfg.ListenAddr()
	logger.Info("宿主: 启动", "addr", addr, "flavor", buildFlavor, "wasm", wasmEng.Enabled(), "version", config.EffectiveVersion(), "buildTime", config.EffectiveBuildTime())
	if err := srv.ListenAndServe(ctx, addr); err != nil {
		logger.Error("宿主: HTTP 服务异常退出", "error", err)
		k.Shutdown(context.Background())
		os.Exit(1)
	}
	logger.Info("宿主: 已优雅退出")
}

// resolveAuthPath 将 .aitool-auth.json 绑定到数据库所在目录（若为相对当前目录则回退默认路径）。
func resolveAuthPath(resolvedDB, fallbackAuthPath string) string {
	if dbDir := filepath.Dir(resolvedDB); dbDir != "" && dbDir != "." {
		return filepath.Join(dbDir, ".aitool-auth.json")
	}
	return fallbackAuthPath
}

func timeNowMillis() int64 { return time.Now().UnixMilli() }

func masterKeySourceLabel(resolvedKeyPath, resolvedDB string) string {
	if credDir := strings.TrimSpace(os.Getenv("CREDENTIALS_DIRECTORY")); credDir != "" {
		if strings.HasPrefix(filepath.Clean(resolvedKeyPath), filepath.Clean(credDir)) {
			return "systemd-credential"
		}
	}
	defaultPath := filepath.Clean(filepath.Join(filepath.Dir(resolvedDB), ".aitool-master.key"))
	if filepath.Clean(resolvedKeyPath) == defaultPath {
		return "db-dir"
	}
	return "external-path"
}
