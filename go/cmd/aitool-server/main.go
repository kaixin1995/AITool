// aitool-server 宿主外壳：配置加载、微内核装配、SPA 托管、优雅停机。
// 在 Windows 下默认以原生桌面 GUI（WebView2 + 系统托盘）形态运行，传入 --headless 或使用
// -tags headless_server 时切换为无头 Web 服务；Linux / Docker 默认始终为无头 Web 服务。
// Build Tags：
//
//	默认（full）           —— 全功能 100% 复刻版
//	-tags minimal_gateway  —— 仅核心网关 + 基础管理插件（低内存裁剪）
//	-tags embed_frontend   —— go:embed 打包 wwwroot 单文件部署
//	-tags wasm_plugins     —— wazero Tier 3B 插件桥（默认 0 字节）
//	-tags headless_server  —— 强制无头服务端构建（Windows 排除 GUI 依赖）
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
	_ "time/tzdata"

	"github.com/kaixin1995/AITool/go/internal/bridge/wasm"
	"github.com/kaixin1995/AITool/go/internal/config"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/metrics"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/web"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/auth"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type appLaunchOptions struct {
	Paths        runtimePaths
	PortOverride int
	PprofAddr    string
	Headless     bool
}

func main() {
	envDataDir := strings.TrimSpace(os.Getenv("AI_TOOL_DATA_DIR"))
	envDBPath := strings.TrimSpace(os.Getenv("AI_TOOL_DB_PATH"))
	envHeadlessRaw := strings.TrimSpace(os.Getenv("AI_TOOL_HEADLESS"))
	envHeadless := envHeadlessRaw == "1" || strings.EqualFold(envHeadlessRaw, "true")

	defaultDB := "aitool.db"
	if envDBPath != "" {
		defaultDB = envDBPath
	}

	dataDir := flag.String("data-dir", envDataDir, "运行时数据目录（统一存放数据库、密钥、价格表、厂商目录、日志与插件）")
	configPath := flag.String("config", "appsettings.json", "配置文件路径")
	wwwroot := flag.String("wwwroot", "wwwroot", "前端静态资源目录")
	port := flag.Int("port", 0, "覆盖监听端口（优先于配置/环境变量）")
	dbPath := flag.String("db", defaultDB, "SQLite 数据库路径")
	pprofAddr := flag.String("pprof", os.Getenv("AI_TOOL_PPROF_ADDR"), "可选 pprof 监听地址（默认关闭，例 127.0.0.1:6060）")
	headless := flag.Bool("headless", envHeadless, "以无头 Web 服务模式运行（不弹出桌面窗口，适用于命令行/服务托管）")
	showVersion := flag.Bool("version", false, "打印版本后退出")
	flag.Parse()

	if *showVersion {
		fmt.Printf("aitool-server %s (%s built %s)\n", config.EffectiveVersion(), buildFlavor, config.EffectiveBuildTime())
		return
	}

	explicit := map[string]bool{}
	flag.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	cwd, _ := os.Getwd()
	exePath, _ := os.Executable()
	exeDir := ""
	if exePath != "" {
		exeDir = filepath.Dir(exePath)
	}
	paths := resolveRuntimePaths(runtimePathInput{
		DataDir:         *dataDir,
		ConfigFlag:      *configPath,
		DBFlag:          *dbPath,
		WWWRootFlag:     *wwwroot,
		ExplicitDataDir: explicit["data-dir"] || envDataDir != "",
		ExplicitConfig:  explicit["config"],
		ExplicitDB:      explicit["db"] || envDBPath != "",
		ExplicitWWWRoot: explicit["wwwroot"],
		CWD:             cwd,
		ExeDir:          exeDir,
		TempDir:         os.TempDir(),
	})

	code := runPlatformApp(appLaunchOptions{
		Paths:        paths,
		PortOverride: *port,
		PprofAddr:    strings.TrimSpace(*pprofAddr),
		Headless:     *headless,
	})
	if code != 0 {
		os.Exit(code)
	}
}

// gatewayRuntime 封装一次完整本地微内核网关的运行期生命周期，供无头模式与 Windows 桌面模式复用。
type gatewayRuntime struct {
	LocalURL   string
	ListenAddr string
	DataDir    string
	Port       int
	Logger     *slog.Logger

	runCancel    context.CancelFunc
	errCh        chan error
	cleanups     []func()
	shutdownOnce sync.Once
}

func (r *gatewayRuntime) Wait() <-chan error { return r.errCh }

// Shutdown 幂等地优雅停止 HTTP 服务、排空在飞请求并逆序释放全部内核与存储资源。
func (r *gatewayRuntime) Shutdown() {
	if r == nil {
		return
	}
	r.shutdownOnce.Do(func() {
		if r.runCancel != nil {
			r.runCancel()
		}
		if r.errCh != nil {
			select {
			case <-r.errCh:
			case <-time.After(18 * time.Second):
			}
		}
		for i := len(r.cleanups) - 1; i >= 0; i-- {
			if fn := r.cleanups[i]; fn != nil {
				fn()
			}
		}
	})
}

func startGatewayRuntime(paths runtimePaths, portOverride int, pprofAddr string) (*gatewayRuntime, error) {
	ensureLoopbackNoProxy()
	if tr, ok := http.DefaultTransport.(*http.Transport); ok {
		tr.Proxy = netpolicy.SystemProxy
	}
	if err := os.MkdirAll(paths.DataDir, 0o755); err != nil {
		return nil, fmt.Errorf("创建数据目录失败 (%s): %w", paths.DataDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(paths.DBPath), 0o755); err != nil {
		return nil, fmt.Errorf("创建数据库目录失败 (%s): %w", filepath.Dir(paths.DBPath), err)
	}

	cfg, err := config.Load(paths.ConfigPath)
	if err != nil {
		return nil, fmt.Errorf("配置加载失败: %w", err)
	}
	if portOverride > 0 {
		cfg.Server.Port = portOverride
	}

	var cleanups []func()
	addCleanup := func(fn func()) {
		if fn != nil {
			cleanups = append(cleanups, fn)
		}
	}
	rollback := func() {
		for i := len(cleanups) - 1; i >= 0; i-- {
			cleanups[i]()
		}
	}

	logDir := resolveLoggingDir(paths.DataDir, cfg.Logging.Dir)
	logger, closeLog := logging.NewWithCloser(logDir, cfg.Logging.Level)
	if closeLog != nil {
		addCleanup(func() { _ = closeLog() })
	}
	slog.SetDefault(logger)
	config.ApplyMemoryGuard(cfg, logger)

	if pprofAddr != "" {
		addr := pprofAddr
		go func() {
			logger.Info("宿主: 启动 pprof 诊断端口", "addr", addr)
			if perr := http.ListenAndServe(addr, nil); perr != nil {
				logger.Warn("宿主: pprof 监听退出", "error", perr)
			}
		}()
	}

	gauge := metrics.NewGauge(timeNowMillis())

	localAuth := crypto.NewLocalAuthSettings(paths.AuthPath)
	signingKey, err := localAuth.ResolveSigningKey(cfg.Jwt.SigningKey)
	if err != nil {
		logger.Error("宿主: 解析签名密钥失败", "error", err)
		rollback()
		return nil, fmt.Errorf("解析签名密钥失败: %w", err)
	}
	authPlugin := &auth.Plugin{
		Auth:    localAuth,
		Limiter: crypto.NewLoginRateLimitService(),
		Captcha: crypto.NewCaptchaService(),
	}

	var jwtSvc *crypto.JWTService
	k := kernel.New(kernel.Options{Logger: logger, Guard: func(next http.Handler) http.Handler {
		if jwtSvc == nil {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"message":"未认证","errorCode":"unauthenticated"}`))
			})
		}
		return auth.JWTGuard(jwtSvc, kernel.ApiAuthWhitelist())(next)
	}})
	addCleanup(func() { k.Shutdown(context.Background()) })

	srv := &web.Server{Kernel: k, WWWRoot: paths.WWWRoot, InFlight: gauge}
	if web.DiskWWWRootExists(srv.WWWRoot) {
		logger.Info("宿主: 外置 SPA 静态资源已挂载", "wwwroot", srv.WWWRoot)
	} else if web.HasEmbeddedFrontend() {
		logger.Info("宿主: 已启用内嵌前端静态资源 (embed_frontend)")
	} else {
		logger.Warn("宿主: 未找到 wwwroot/index.html，仅提供 API", "wwwroot", srv.WWWRoot)
	}

	backend, err := sqlite.Open(paths.DBPath, logger)
	if err != nil {
		logger.Error("宿主: 打开数据库失败", "error", err, "path", paths.DBPath)
		rollback()
		return nil, fmt.Errorf("打开数据库失败 (%s): %w", paths.DBPath, err)
	}
	storageRegistered := false
	addCleanup(func() {
		// 若 storage 插件尚未接管内核停机流程，显式关闭 SQLite 连接句柄。
		if !storageRegistered {
			_ = backend.Close()
		}
	})
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		logger.Error("宿主: 数据库初始化失败", "error", err)
		rollback()
		return nil, fmt.Errorf("数据库初始化失败: %w", err)
	}
	idleCancel := config.StartIdleReleaser(context.Background(), cfg, gauge, logger,
		func() { backend.ShrinkMemory(context.Background()) },
		func() {
			if tr, ok := http.DefaultTransport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
		},
	)
	addCleanup(idleCancel)

	if err := k.AttachStateStore(context.Background(), kernel.NewSQLitePluginStateStore(backend.Writer(), backend.Reader())); err != nil {
		logger.Warn("宿主: 加载插件持久化状态告警", "error", err)
	}

	jwtSvc, err = crypto.NewJWTService(crypto.JWTOptions{
		Issuer: cfg.Jwt.Issuer, Audience: cfg.Jwt.Audience, SigningKey: signingKey,
		AccessTokenMinutes: cfg.Jwt.AccessTokenMinutes, RefreshTokenDays: cfg.Jwt.RefreshTokenDays,
	}, backend.Writer())
	if err != nil {
		logger.Error("宿主: 构建 JWT 服务失败", "error", err)
		rollback()
		return nil, fmt.Errorf("构建 JWT 服务失败: %w", err)
	}
	authPlugin.JWT = jwtSvc
	authPlugin.Reader = backend.Reader()
	if err := k.Register(authPlugin); err != nil {
		logger.Error("宿主: 注册认证插件失败", "error", err)
		rollback()
		return nil, fmt.Errorf("注册认证插件失败: %w", err)
	}
	if err := k.Register(sqlite.NewStoragePlugin(backend)); err != nil {
		logger.Error("宿主: 注册存储插件失败", "error", err)
		rollback()
		return nil, fmt.Errorf("注册存储插件失败: %w", err)
	}
	storageRegistered = true

	metaCache := metadata.NewCache(backend.Reader(), logger)
	unsubMeta := k.Events().Subscribe([]string{"metadata.changed"}, func(ctx context.Context, evt pluginsdk.Event) error {
		metaCache.Invalidate()
		return nil
	})
	addCleanup(unsubMeta)

	pricingSvc := pricing.NewDefault(paths.PricingDir, logger)
	pricingSvc.SetEmbeddedTemplate(pricing.DefaultTemplate)
	vendorSvc := vendorcatalog.NewDefault(paths.VendorDir)
	vendorSvc.SetEmbeddedTemplate(vendorcatalog.DefaultTemplate)
	circuits := coreproxy.NewCircuitStore(0, 0)
	{
		var failThreshold, recoveryMinutes int
		if qerr := backend.Reader().QueryRowContext(context.Background(),
			`SELECT CircuitBreakerFailureThreshold, CircuitBreakerRecoveryMinutes FROM SystemRuntimeSettings WHERE Id = 1`).
			Scan(&failThreshold, &recoveryMinutes); qerr == nil && failThreshold > 0 && recoveryMinutes > 0 {
			circuits.UpdateOptions(time.Duration(recoveryMinutes)*time.Minute, failThreshold)
		}
	}
	limiter := coreproxy.NewConcurrencyLimiter()
	forwarder := coreproxy.NewForwarder()
	forwarder.Logger = logger
	telemetry := coreproxy.NewUsageLogWriter(backend.Writer(), logger)
	addCleanup(telemetry.Close)

	afterActivate, err := setupFullOrMinimalStack(
		context.Background(), k, paths.DBPath, paths.WWWRoot,
		backend, metaCache, pricingSvc, vendorSvc,
		localAuth, authPlugin.Limiter, circuits, limiter, forwarder, telemetry,
		logDir, paths.PluginsDir, paths.SQLMigDir,
		logger,
	)
	if err != nil {
		logger.Error("宿主: 装配插件栈失败", "error", err)
		rollback()
		return nil, fmt.Errorf("装配插件栈失败: %w", err)
	}

	if err := k.ActivateAll(context.Background()); err != nil {
		logger.Error("宿主: 插件激活失败", "error", err)
		rollback()
		return nil, fmt.Errorf("插件激活失败: %w", err)
	}
	if afterActivate != nil {
		afterActivate(context.Background())
	}

	wasmEng := wasm.NewEngine()
	addCleanup(func() { _ = wasmEng.Close(context.Background()) })

	addr := cfg.ListenAddr()
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		logger.Error("宿主: 监听端口失败", "addr", addr, "error", err)
		rollback()
		return nil, fmt.Errorf("端口 %d (%s) 无法监听，可能已被其他程序占用：\n%w", cfg.Server.Port, addr, err)
	}

	actualPort := cfg.Server.Port
	if tcpAddr, ok := ln.Addr().(*net.TCPAddr); ok && tcpAddr.Port > 0 {
		actualPort = tcpAddr.Port
	}
	localURL := buildLocalClientURL(cfg.Server.Bind, actualPort)

	runCtx, runCancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)

	logger.Info("宿主: 启动",
		"addr", ln.Addr().String(),
		"localURL", localURL,
		"dataDir", paths.DataDir,
		"flavor", buildFlavor,
		"wasm", wasmEng.Enabled(),
		"version", config.EffectiveVersion(),
		"buildTime", config.EffectiveBuildTime(),
	)

	go func() {
		errCh <- srv.Serve(runCtx, ln)
	}()

	return &gatewayRuntime{
		LocalURL:   localURL,
		ListenAddr: ln.Addr().String(),
		DataDir:    paths.DataDir,
		Port:       actualPort,
		Logger:     logger,
		runCancel:  runCancel,
		errCh:      errCh,
		cleanups:   cleanups,
	}, nil
}

// ensureLoopbackNoProxy 确保本机回环地址不被系统 HTTP_PROXY 环境变量劫持，不影响外网上游请求代理配置。
func ensureLoopbackNoProxy() {
	required := []string{"127.0.0.1", "localhost", "::1"}
	for _, key := range []string{"NO_PROXY", "no_proxy"} {
		cur := strings.TrimSpace(os.Getenv(key))
		parts := []string{}
		seen := map[string]bool{}
		for _, item := range strings.Split(cur, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			parts = append(parts, item)
			seen[strings.ToLower(item)] = true
		}
		changed := false
		for _, req := range required {
			if !seen[req] {
				parts = append(parts, req)
				changed = true
			}
		}
		if changed {
			_ = os.Setenv(key, strings.Join(parts, ","))
		}
	}
}

// buildLocalClientURL 将服务端监听绑定地址归一化为本机桌面/浏览器可访问的 HTTP URL。
func buildLocalClientURL(bind string, port int) string {
	host := strings.TrimSpace(bind)
	host = strings.TrimPrefix(host, "[")
	host = strings.TrimSuffix(host, "]")
	if host == "" || host == "0.0.0.0" || host == "::" || host == "*" {
		host = "127.0.0.1"
	}
	return "http://" + net.JoinHostPort(host, strconv.Itoa(port))
}

// runHeadless 无头 Web 服务端阻塞主循环（Linux / Docker / --headless）。
func runHeadless(opts appLaunchOptions) int {
	rt, err := startGatewayRuntime(opts.Paths, opts.PortOverride, opts.PprofAddr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "%v\n", err)
		return 1
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var exitErr error
	select {
	case err := <-rt.Wait():
		exitErr = err
	case <-sigCtx.Done():
	}

	rt.Shutdown()
	if exitErr != nil && !errors.Is(exitErr, context.Canceled) {
		fmt.Fprintf(os.Stderr, "HTTP 服务异常退出: %v\n", exitErr)
		return 1
	}
	if rt.Logger != nil {
		rt.Logger.Info("宿主: 已优雅退出")
	}
	return 0
}

// resolveAuthPath 将 .aitool-auth.json 绑定到数据库所在目录（若为相对当前目录则回退默认路径）。
func resolveAuthPath(resolvedDB, fallbackAuthPath string) string {
	if dbDir := filepath.Dir(resolvedDB); dbDir != "" && dbDir != "." {
		return filepath.Join(dbDir, ".aitool-auth.json")
	}
	return fallbackAuthPath
}

type runtimePathInput struct {
	DataDir         string
	ConfigFlag      string
	DBFlag          string
	WWWRootFlag     string
	ExplicitDataDir bool
	ExplicitConfig  bool
	ExplicitDB      bool
	ExplicitWWWRoot bool
	CWD             string
	ExeDir          string
	TempDir         string
}

type runtimePaths struct {
	DataDir    string
	ConfigPath string
	DBPath     string
	AuthPath   string
	WWWRoot    string
	PricingDir string
	VendorDir  string
	PluginsDir string
	SQLMigDir  string
}

func isTransientExeDir(exeDir, tempDir string) bool {
	cleaned := strings.TrimSpace(exeDir)
	if cleaned == "" {
		return true
	}
	cleaned = filepath.Clean(cleaned)
	lower := strings.ToLower(cleaned)
	if strings.Contains(lower, "go-build") {
		return true
	}
	if t := strings.TrimSpace(tempDir); t != "" {
		tLower := strings.ToLower(filepath.Clean(t))
		sep := string(filepath.Separator)
		if lower == tLower || strings.HasPrefix(lower, tLower+sep) {
			return true
		}
	}
	return false
}

func absOrJoin(base, p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return filepath.Clean(base)
	}
	if filepath.IsAbs(p) {
		return filepath.Clean(p)
	}
	return filepath.Join(base, p)
}

func findExistingFile(p string, bases ...string) (string, bool) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", false
	}
	if filepath.IsAbs(p) {
		if _, err := os.Stat(p); err == nil {
			return filepath.Clean(p), true
		}
		return "", false
	}
	for _, b := range bases {
		if strings.TrimSpace(b) == "" {
			continue
		}
		cand := filepath.Join(b, p)
		if _, err := os.Stat(cand); err == nil {
			return filepath.Clean(cand), true
		}
	}
	return "", false
}

func resolveRuntimeSubDir(baseDir, stableExeDir, sub string) string {
	primary := filepath.Join(baseDir, sub)
	if fi, err := os.Stat(primary); err == nil && fi.IsDir() {
		return primary
	}
	if stableExeDir != "" {
		cand := filepath.Join(stableExeDir, sub)
		if fi, err := os.Stat(cand); err == nil && fi.IsDir() {
			return cand
		}
	}
	return primary
}

func resolveRuntimePaths(in runtimePathInput) runtimePaths {
	cwd := strings.TrimSpace(in.CWD)
	if cwd == "" {
		cwd = "."
	} else {
		cwd = filepath.Clean(cwd)
	}
	stableExeDir := ""
	if !isTransientExeDir(in.ExeDir, in.TempDir) {
		stableExeDir = filepath.Clean(in.ExeDir)
	}

	var baseDir, resolvedDB string
	switch {
	case in.ExplicitDataDir && strings.TrimSpace(in.DataDir) != "":
		baseDir = absOrJoin(cwd, in.DataDir)
		if in.ExplicitDB && strings.TrimSpace(in.DBFlag) != "" {
			resolvedDB = absOrJoin(baseDir, in.DBFlag)
		} else {
			resolvedDB = filepath.Join(baseDir, "aitool.db")
		}
	case in.ExplicitDB && strings.TrimSpace(in.DBFlag) != "":
		if found, ok := findExistingFile(in.DBFlag, cwd, stableExeDir); ok {
			resolvedDB = found
		} else {
			resolvedDB = absOrJoin(cwd, in.DBFlag)
		}
		baseDir = filepath.Dir(resolvedDB)
	default:
		_, hasCwdDB := os.Stat(filepath.Join(cwd, "aitool.db"))
		_, hasCwdCfg := os.Stat(filepath.Join(cwd, "appsettings.json"))
		if hasCwdDB == nil || hasCwdCfg == nil {
			baseDir = cwd
		} else if stableExeDir != "" {
			baseDir = stableExeDir
		} else {
			baseDir = cwd
		}
		resolvedDB = filepath.Join(baseDir, "aitool.db")
	}

	cfgFlag := strings.TrimSpace(in.ConfigFlag)
	if cfgFlag == "" {
		cfgFlag = "appsettings.json"
	}
	var configPath string
	if in.ExplicitConfig {
		if found, ok := findExistingFile(cfgFlag, cwd, baseDir, stableExeDir); ok {
			configPath = found
		} else {
			configPath = absOrJoin(cwd, cfgFlag)
		}
	} else {
		if found, ok := findExistingFile(cfgFlag, baseDir, cwd, stableExeDir); ok {
			configPath = found
		} else {
			configPath = filepath.Join(baseDir, cfgFlag)
		}
	}

	wwwFlag := strings.TrimSpace(in.WWWRootFlag)
	if wwwFlag == "" {
		wwwFlag = "wwwroot"
	}
	var wwwroot string
	if in.ExplicitWWWRoot {
		if found, ok := findExistingFile(wwwFlag, cwd, baseDir, stableExeDir); ok {
			wwwroot = found
		} else {
			wwwroot = absOrJoin(cwd, wwwFlag)
		}
	} else {
		wwwroot = filepath.Join(baseDir, wwwFlag)
		for _, b := range []string{baseDir, cwd, stableExeDir} {
			if strings.TrimSpace(b) == "" {
				continue
			}
			cand := filepath.Join(b, wwwFlag)
			if _, err := os.Stat(filepath.Join(cand, "index.html")); err == nil {
				wwwroot = filepath.Clean(cand)
				break
			}
		}
	}

	return runtimePaths{
		DataDir:    baseDir,
		ConfigPath: configPath,
		DBPath:     resolvedDB,
		AuthPath:   resolveAuthPath(resolvedDB, filepath.Join(baseDir, ".aitool-auth.json")),
		WWWRoot:    wwwroot,
		PricingDir: baseDir,
		VendorDir:  baseDir,
		PluginsDir: resolveRuntimeSubDir(baseDir, stableExeDir, "plugins"),
		SQLMigDir:  resolveRuntimeSubDir(baseDir, stableExeDir, "sql-migrations"),
	}
}

func resolveLoggingDir(baseDir, cfgDir string) string {
	dir := strings.TrimSpace(cfgDir)
	if dir == "" {
		return filepath.Join(baseDir, "logs")
	}
	if filepath.IsAbs(dir) {
		return filepath.Clean(dir)
	}
	return filepath.Join(baseDir, dir)
}

func timeNowMillis() int64 { return time.Now().UnixMilli() }
