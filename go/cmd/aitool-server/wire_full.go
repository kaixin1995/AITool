//go:build !minimal_gateway

package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/bridge/declarative"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/proxywiring"
	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/analytics"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/chat"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/detection"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/health"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/usagelogs"
	"github.com/kaixin1995/AITool/go/plugins/clientsync"
	"github.com/kaixin1995/AITool/go/plugins/devtools/diagnostics"
	"github.com/kaixin1995/AITool/go/plugins/devtools/dumps"
	"github.com/kaixin1995/AITool/go/plugins/devtools/headers"
	"github.com/kaixin1995/AITool/go/plugins/devtools/sqlmigrations"
	"github.com/kaixin1995/AITool/go/plugins/devtools/trace"
	"github.com/kaixin1995/AITool/go/plugins/gateway/enhancements"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/core/inspection"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	devicehost "github.com/kaixin1995/AITool/go/plugins/oauth/device/host"
	"github.com/kaixin1995/AITool/go/plugins/pools"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/sitequota"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

const buildFlavor = "full"

type gatewayExtras struct {
	declarativeEngine  *declarative.Engine
	scheduleStore      *inspection.RecheckScheduleStore
	stateWriter        *oauthcore.StateWriter
	invalidator        *oauthcore.InvalidationService
	cacheAdapter       *proxywiring.CacheInvalidatorAdapter
	usageTracker       *inspection.SiteUsageTracker
	devicePlugin       *devicehost.Plugin
	poolsPlugin        *pools.Plugin
	siteQuotaPlugin    *sitequota.Plugin
	inspectionHandler  inspection.HTTPHandler
	inspectionPlugin   *inspection.Plugin
	enhancementsPlugin *enhancements.Plugin
	tracePlugin        *trace.Plugin
	dumpsPlugin        *dumps.Plugin
	diagnosticsPlugin  *diagnostics.Plugin
	headersPlugin      *headers.Plugin
	sqlMigPlugin       *sqlmigrations.Plugin
	analyticsPlugin    *analytics.Plugin
	clientSyncPlugin   *clientsync.Plugin
}

func (w *gatewayWiring) initFullExtras(ctx context.Context, telemetry *coreproxy.UsageLogWriter) {
	declEngine := declarative.NewEngine(filepath.Join(w.dbDir, "plugins"), nil, http.DefaultClient, w.logger)
	w.declarativeEngine = declEngine
	w.headerAdapter.Declarative = declEngine

	w.scheduleStore = inspection.NewRecheckScheduleStore(w.backend.Writer(), w.backend.Reader(), nil)
	w.stateWriter = oauthcore.NewStateWriter(w.backend.Writer(), w.backend.Reader())
	w.stateWriter.Lease = w.scheduleStore
	w.invalidator = &oauthcore.InvalidationService{
		Writer:          w.backend.Writer(),
		InvalidateCache: w.metaCache.Invalidate,
	}
	w.cacheAdapter = &proxywiring.CacheInvalidatorAdapter{Cache: w.metaCache}
	w.usageTracker = inspection.NewSiteUsageTracker()
	if telemetry != nil {
		telemetry.SetSiteUsageHook(w.usageTracker.Record)
	}
	featureEnabled := func(fctx context.Context) (bool, error) {
		return proxywiring.LoadOAuthFeaturesEnabled(fctx, w.backend.Reader())
	}
	w.devicePlugin = devicehost.NewPlugin(devicehost.PluginDeps{
		Writer:         w.backend.Writer(),
		Reader:         w.backend.Reader(),
		HTTPClient:     http.DefaultClient,
		Profiles:       w.headerAdapter,
		Policies:       w.egressPlugin.Store(),
		Operations:     w.egressPlugin.Store(),
		NetworkFactory: w.egressPlugin.Factory(),
		ResolveOp: func(rctx context.Context, op netpolicy.NetworkOperationContext) error {
			_, rerr := w.egressPlugin.Store().Resolve(rctx, op)
			return rerr
		},
		ResolveAccount: func(rctx context.Context, acct netpolicy.AccountIdentity) error {
			_, rerr := w.egressPlugin.Store().ResolveForAccount(rctx, acct)
			return rerr
		},
		StateWriter:    w.stateWriter,
		Invalidator:    w.invalidator,
		Cache:          w.cacheAdapter,
		FeatureEnabled: featureEnabled,
		Logger:         w.logger,
	})
	w.poolsPlugin = pools.NewPlugin(pools.PluginDeps{
		Writer:         w.backend.Writer(),
		Reader:         w.backend.Reader(),
		Cache:          w.cacheAdapter,
		DeviceVendors:  proxywiring.DeviceVendorsForPools(w.devicePlugin),
		FeatureEnabled: featureEnabled,
		Logger:         w.logger,
	})
	w.siteQuotaPlugin = sitequota.NewPlugin(sitequota.Deps{
		Writer:        w.backend.Writer(),
		Reader:        w.backend.Reader(),
		ResolveClient: proxywiring.NewSiteQuotaClientResolver(w.egressAdapter),
		BalanceLookup: proxywiring.SiteQuotaBalanceLookup(func() *declarative.Engine { return w.declarativeEngine }),
		Logger:        w.logger,
	})
}

func (w *gatewayWiring) attachTelemetry(t *coreproxy.UsageLogWriter) {
	if t != nil && w.usageTracker != nil {
		t.SetSiteUsageHook(w.usageTracker.Record)
	}
}

func (w *gatewayWiring) wireCodexDeps(d codex.PluginDeps) codex.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.Network = w.egressPlugin.Factory()
	d.Versions = &codex.ClientVersionResolver{Profiles: w.headerCatalog}
	d.StateWriter = w.stateWriter
	d.Inspection = &w.inspectionHandler
	return d
}

func (w *gatewayWiring) wireGoogleDeps(d google.PluginDeps) google.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.Network = w.egressPlugin.Factory()
	d.Profiles = w.headerCatalog
	d.StateWriter = w.stateWriter
	return d
}

func (w *gatewayWiring) wireKimiDeps(d kimi.PluginDeps) kimi.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.NetworkFactory = w.egressPlugin.Factory()
	d.StateWriter = w.stateWriter
	return d
}

func (w *gatewayWiring) wireXaiDeps(d xai.PluginDeps) xai.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.NetworkFactory = w.egressPlugin.Factory()
	d.StateWriter = w.stateWriter
	return d
}

func (w *gatewayWiring) buildInspection(codexP *codex.Plugin, googleP *google.Plugin, kimiP *kimi.Plugin, xaiP *xai.Plugin) {
	providers := proxywiring.BuildQuotaProviders(
		w.backend.Reader(), w.stateWriter, w.metaCache,
		codexP.Quota(), googleP.Quota(), kimiP.Quota(), xaiP.Quota(), w.devicePlugin.Quota(),
	)
	svc := inspection.NewService(
		providers, w.scheduleStore, w.usageTracker, &proxywiring.RoutePolicyAdapter{Policy: w.policy},
		func(ctx context.Context) (inspection.InspectionSettings, error) {
			return proxywiring.LoadInspectionSettings(ctx, w.backend.Reader())
		},
		w.logger,
	)
	w.inspectionHandler.Svc = svc
	w.inspectionPlugin = inspection.NewPlugin(inspection.PluginDeps{Service: svc, Logger: w.logger})
}

func (w *gatewayWiring) wireAdminDeps(d admincore.Deps) admincore.Deps {
	d.CatalogHTTP = w.egressAdapter.ResolveCatalogClient
	if w.siteQuotaPlugin != nil {
		d.SiteQuota = w.siteQuotaPlugin.Service()
	}
	d.ExtraVendorResolver = proxywiring.VendorExtraResolver(func() *declarative.Engine { return w.declarativeEngine })
	if d.Logger == nil {
		d.Logger = w.logger
	}
	return d
}

func (w *gatewayWiring) wireInboundDeps(d inbound.Deps, codexP *codex.Plugin, googleP *google.Plugin, kimiP *kimi.Plugin, xaiP *xai.Plugin) inbound.Deps {
	d = w.wireCoreInboundDeps(d)
	d.DeclarativeCompat = func(model string) []protocore.CompatibilityRule {
		if w.declarativeEngine != nil {
			return w.declarativeEngine.CompatRulesForModel(model)
		}
		return nil
	}
	d.OAuth = &proxywiring.OAuthAdapter{
		Resolver:    &oauthcore.Resolver{Reader: w.backend.Reader(), DeviceLock: oauthcore.CredentialLocks},
		Invalidator: w.invalidator,
		Refreshers: map[string]oauthcore.RefreshProvider{
			"codex":                codexP.Refresher(),
			"google":               googleP.Refresher(),
			"kimi":                 kimiP.Refresher(),
			"xai":                  xaiP.Refresher(),
			devicehost.ProviderKey: w.devicePlugin.Refresher(),
		},
		GoogleDisabler: googleP.Refresher().Disable,
	}
	d.GatewayDiag = w.gatewayDiagHook()
	return d
}

type fullGatewayDiagHook struct {
	w *gatewayWiring
}

func (w *gatewayWiring) gatewayDiagHook() inbound.GatewayDiagHook {
	return &fullGatewayDiagHook{w: w}
}

func (h *fullGatewayDiagHook) runtimeSettings(ctx context.Context) (traceEnabled, dumpEnabled bool) {
	if h.w == nil || h.w.metaCache == nil {
		return false, false
	}
	rt, err := h.w.metaCache.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return false, false
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperTraceEnabled,
		rt.DeveloperFeaturesEnabled && rt.DeveloperFailureDumpEnabled
}

func flattenDiagHeaders(hdr http.Header) map[string]string {
	out := make(map[string]string, len(hdr))
	for k, vs := range hdr {
		if len(vs) > 0 {
			out[k] = strings.Join(vs, ", ")
		}
	}
	return out
}

func (h *fullGatewayDiagHook) OnUnknownItemsAdmitted(ctx context.Context, reqID, clientProto, source, reqPath, modelName string, headers http.Header, rawBody []byte, remoteAddr string, families []inbound.UnknownItemFamily) {
	_, dumpOn := h.runtimeSettings(ctx)
	if !dumpOn || h.w.dumpsPlugin == nil || h.w.dumpsPlugin.Service() == nil {
		return
	}
	h.w.dumpsPlugin.Service().RecordUnknownItemAllowed(dumps.DiagnosticRecordInput{
		RequestID:      reqID,
		ClientProtocol: clientProto,
		RequestSource:  source,
		ClientIP:       remoteAddr,
		UserAgent:      headers.Get("User-Agent"),
		RequestPath:    reqPath,
		RouteName:      "gateway unknown item",
		RequestModel:   modelName,
		ClientHeaders:  flattenDiagHeaders(headers),
		RawRequestBody: string(rawBody),
		Success:        true,
		StatusCode:     http.StatusOK,
		ErrorMessage:   "unknown_item_allowed: " + inbound.FormatUnknownFamilies(families),
	})
}

func (h *fullGatewayDiagHook) OnGatewayRejected(ctx context.Context, reqID, clientProto, source, reqPath, modelName string, headers http.Header, rawBody []byte, remoteAddr string, statusCode int, category, diagnostic string) {
	traceOn, dumpOn := h.runtimeSettings(ctx)
	flatHdrs := flattenDiagHeaders(headers)
	ua := headers.Get("User-Agent")
	if traceOn && h.w.tracePlugin != nil && h.w.tracePlugin.Store() != nil {
		h.w.tracePlugin.Store().RecordGatewayRejection(trace.TraceRequest{
			RequestID:      reqID,
			Source:         source,
			UserAgent:      ua,
			ClientIP:       remoteAddr,
			ProtocolType:   clientProto,
			RequestPath:    reqPath,
			RequestModel:   modelName,
			RequestBody:    string(rawBody),
			RequestHeaders: flatHdrs,
		}, statusCode, category, diagnostic)
	}
	if dumpOn && h.w.dumpsPlugin != nil && h.w.dumpsPlugin.Service() != nil {
		msg := trace.SafeGatewayRejectionLabel(category)
		if strings.TrimSpace(diagnostic) != "" {
			msg = msg + ": " + diagnostic
		}
		clientErrBody := buildGatewayRejectionResponseBody(category, diagnostic)
		h.w.dumpsPlugin.Service().Record(dumps.DiagnosticRecordInput{
			RequestID:          reqID,
			ClientProtocol:     clientProto,
			RequestSource:      source,
			ClientIP:           remoteAddr,
			UserAgent:          ua,
			RequestPath:        reqPath,
			RouteName:          "gateway rejection",
			RequestModel:       modelName,
			ClientHeaders:      flatHdrs,
			RawRequestBody:     string(rawBody),
			Success:            false,
			StatusCode:         statusCode,
			ErrorMessage:       msg,
			ResponseBody:       clientErrBody,
			ClientResponseBody: clientErrBody,
		})
	}
}

func buildGatewayRejectionResponseBody(category, diagnostic string) string {
	code := trace.SafeGatewayRejectionLabel(category)
	msg := gatewayRejectionClientMessage(code, diagnostic)
	b, err := json.Marshal(map[string]any{
		"error": map[string]any{
			"type":    "invalid_request_error",
			"code":    code,
			"message": msg,
		},
	})
	if err != nil {
		return ""
	}
	return string(b)
}

func gatewayRejectionClientMessage(code, diagnostic string) string {
	switch code {
	case "invalid_reference_shape":
		return "The upstream reference shape is invalid or unsupported."
	case "invalid_reference_context":
		return "The upstream reference context is invalid."
	case "unknown_reference":
		return "The upstream reference is unknown or expired."
	case "reference_conflict":
		return "The upstream reference conflicts with another owner."
	case "reference_replay_required":
		return "The upstream reference requires full inline replay."
	case "reference_owner_mismatch":
		return "The selected upstream does not match the reference restriction."
	case "reference_store_unavailable":
		return "Upstream reference ownership could not be persisted or verified."
	case "unsupported_item_type_for_conversion":
		trimmed := strings.TrimSpace(diagnostic)
		if strings.HasPrefix(trimmed, "item_type=") {
			itemType := strings.TrimSpace(strings.TrimPrefix(trimmed, "item_type="))
			if itemType != "" {
				return fmt.Sprintf("请求包含协议转换不支持的条目类型 %q：当前可用站点均不支持 Responses 原生转发。请为该模型配置 Responses 原生站点后重试。", itemType)
			}
		}
		return "请求包含协议转换不支持的条目类型：当前可用站点均不支持 Responses 原生转发。请为该模型配置 Responses 原生站点后重试。"
	default:
		if strings.TrimSpace(diagnostic) != "" {
			return code + ": " + diagnostic
		}
		return code
	}
}

func (w *gatewayWiring) registerExtendedPlugins(k *kernel.Kernel, inDeps inbound.Deps) error {
	for _, p := range []pluginsdk.Plugin{
		w.egressPlugin, w.devicePlugin, w.poolsPlugin, w.siteQuotaPlugin, w.inspectionPlugin,
		inbound.NewAnthropic(inDeps), inbound.NewResponses(inDeps),
	} {
		if p == nil {
			continue
		}
		if err := k.Register(p); err != nil {
			return err
		}
	}
	return nil
}

func (w *gatewayWiring) registerObservabilityPlugins(
	k *kernel.Kernel,
	pricingSvc *pricing.Service,
	metaCache *metadata.Cache,
	inPlugin *inbound.Plugin,
	circuits *coreproxy.CircuitStore,
	telemetry *coreproxy.UsageLogWriter,
) error {
	recordUsage := proxywiring.NewUsageRecorder(telemetry)
	analyticsPlugin := analytics.NewPlugin(analytics.Deps{Reader: w.backend.Reader(), Pricing: pricingSvc, Logger: w.logger})
	w.analyticsPlugin = analyticsPlugin
	k.Events().Subscribe([]string{"runtime.idle"}, func(context.Context, pluginsdk.Event) error {
		analyticsPlugin.Executor().PurgeExpired()
		return nil
	})
	for _, p := range []pluginsdk.Plugin{
		usagelogs.NewPlugin(usagelogs.Deps{Writer: w.backend.Writer(), Reader: w.backend.Reader(), Pricing: pricingSvc, Logger: w.logger}),
		analyticsPlugin,
		health.NewPlugin(health.Deps{Writer: w.backend.Writer(), Reader: w.backend.Reader()}),
		detection.NewPlugin(detection.Deps{
			Writer: w.backend.Writer(), Reader: w.backend.Reader(),
			Forwarder: &proxywiring.ProbeForwarderAdapter{Inbound: inPlugin}, RecordLog: recordUsage, Logger: w.logger,
		}),
		chat.NewPlugin(chat.Deps{
			Metadata: metaCache, Executor: &proxywiring.ChatExecutorAdapter{Inbound: inPlugin},
			Circuit: &proxywiring.ChatCircuitAdapter{Store: circuits}, SessionFactory: proxywiring.NewChatStreamSessionFactory(),
			RecordLog: recordUsage, Logger: w.logger,
		}),
	} {
		if err := k.Register(p); err != nil {
			return err
		}
	}
	return nil
}

func (w *gatewayWiring) registerPhase9Plugins(
	k *kernel.Kernel,
	inPlugin *inbound.Plugin,
	limiter *coreproxy.ConcurrencyLimiter,
	localAuth *crypto.LocalAuthSettings,
	loginLimiter *crypto.LoginRateLimitService,
	pricingSvc *pricing.Service,
	logsDir, pluginsDir, sqlDir string,
) error {
	// 开发者调用追踪与诊断抓包统一存放于程序根目录下的 cache/ 子目录，与业务日志 logs/ 解耦，不常驻内存。
	cacheRoot := filepath.Join(w.dbDir, "cache")
	traceCacheDir := filepath.Join(cacheRoot, "traces")
	dumpsCacheDir := filepath.Join(cacheRoot, "diagnostic-dumps")
	_ = logsDir // 保留参数签名兼容，应用文本日志仍由 logging.New 管理
	if strings.TrimSpace(pluginsDir) != "" && w.declarativeEngine != nil {
		w.declarativeEngine = declarative.NewEngine(pluginsDir, proxywiring.KernelDeclarativeHost{K: k}, http.DefaultClient, w.logger)
		if w.headerAdapter != nil {
			w.headerAdapter.Declarative = w.declarativeEngine
		}
	} else if w.declarativeEngine != nil {
		w.declarativeEngine.SetHost(proxywiring.KernelDeclarativeHost{K: k})
	}
	if strings.TrimSpace(sqlDir) == "" {
		sqlDir = filepath.Join(w.dbDir, "sql-migrations")
	}
	k.SetOnReloadAll(func(ctx context.Context) error {
		if w.declarativeEngine == nil {
			return nil
		}
		_, err := w.declarativeEngine.Reload(ctx)
		return err
	})
	var verifier sqlmigrations.PasswordVerifier
	if localAuth != nil {
		verifier = sqlmigrations.LocalAuthVerifier(localAuth)
	}
	w.enhancementsPlugin = w.buildEnhancementsPlugin(k, pricingSvc)
	w.tracePlugin = trace.NewPlugin(trace.Deps{
		Reader: w.backend.Reader(), Metadata: w.metaCache,
		Concurrency: &proxywiring.TraceConcurrencyAdapter{Limiter: limiter},
		Circuits:    &proxywiring.TraceCircuitAdapter{Store: w.circuits},
		CacheDir:    traceCacheDir,
		Logger:      w.logger,
	})
	w.dumpsPlugin = dumps.NewPlugin(dumps.Deps{LogsDir: dumpsCacheDir, Metadata: w.metaCache, Logger: w.logger})
	k.Events().Subscribe([]string{"runtime.idle"}, func(context.Context, pluginsdk.Event) error {
		if w.tracePlugin != nil && w.tracePlugin.Store() != nil {
			w.tracePlugin.Store().PurgeExpired()
		}
		if w.policy != nil && w.policy.Affinity != nil {
			w.policy.Affinity.PurgeExpired()
		}
		return nil
	})
	w.diagnosticsPlugin = diagnostics.NewPlugin(diagnostics.Deps{
		Reader: w.backend.Reader(), Metadata: w.metaCache, Converters: w.converters(),
		Executor: &proxywiring.DiagnosticsExecutorAdapter{Inbound: inPlugin},
	})
	w.headersPlugin = headers.NewPlugin(headers.Deps{
		Catalog: w.headerCatalog, Metadata: w.metaCache, ReleaseFeed: headers.NewReleaseFeedService(nil),
		AiComplete:     proxywiring.NewHeadersAiCompleter(w.metaCache, inPlugin),
		ResolveHeaders: proxywiring.NewHeadersResolver(w.declarativeEngine),
		Logger:         w.logger,
	})
	w.sqlMigPlugin = sqlmigrations.NewPlugin(sqlmigrations.Deps{
		ScriptsDir: sqlDir, Reader: w.backend.Reader(), Writer: w.backend.Writer(), Metadata: w.metaCache,
		VerifyPass: verifier, RateLimiter: loginLimiter, Logger: w.logger,
	})
	for _, p := range []pluginsdk.Plugin{w.enhancementsPlugin, w.tracePlugin, w.dumpsPlugin, w.diagnosticsPlugin, w.headersPlugin, w.sqlMigPlugin} {
		if err := k.Register(p); err != nil {
			return err
		}
	}
	return nil
}

// setupFullOrMinimalStack 启动入口统一装配 full 全部 35+ 插件（兼容旧签名，默认无 TLS 管理器）。
func setupFullOrMinimalStack(
	ctx context.Context,
	k *kernel.Kernel,
	dbFilePath string,
	wwwrootDir string,
	backend *sqlite.Backend,
	metaCache *metadata.Cache,
	pricingSvc *pricing.Service,
	vendorSvc *vendorcatalog.Service,
	localAuth *crypto.LocalAuthSettings,
	loginLimiter *crypto.LoginRateLimitService,
	circuits *coreproxy.CircuitStore,
	limiter *coreproxy.ConcurrencyLimiter,
	forwarder *coreproxy.Forwarder,
	telemetry *coreproxy.UsageLogWriter,
	logsDir, pluginsDir, sqlDir string,
	logger *slog.Logger,
) (func(context.Context), error) {
	return setupFullOrMinimalStackWithTLS(ctx, k, dbFilePath, wwwrootDir, backend, metaCache, pricingSvc, vendorSvc,
		localAuth, loginLimiter, nil, circuits, limiter, forwarder, telemetry, logsDir, pluginsDir, sqlDir, logger)
}

func setupFullOrMinimalStackWithTLS(
	ctx context.Context,
	k *kernel.Kernel,
	dbFilePath string,
	wwwrootDir string,
	backend *sqlite.Backend,
	metaCache *metadata.Cache,
	pricingSvc *pricing.Service,
	vendorSvc *vendorcatalog.Service,
	localAuth *crypto.LocalAuthSettings,
	loginLimiter *crypto.LoginRateLimitService,
	tlsMgr *tlsconfig.Manager,
	circuits *coreproxy.CircuitStore,
	limiter *coreproxy.ConcurrencyLimiter,
	forwarder *coreproxy.Forwarder,
	telemetry *coreproxy.UsageLogWriter,
	logsDir, pluginsDir, sqlDir string,
	logger *slog.Logger,
) (func(context.Context), error) {
	return setupFullOrMinimalStackWithVault(ctx, k, dbFilePath, wwwrootDir, backend, metaCache, pricingSvc, vendorSvc,
		localAuth, loginLimiter, tlsMgr, nil, circuits, limiter, forwarder, telemetry, logsDir, pluginsDir, sqlDir, logger)
}

func setupFullOrMinimalStackWithVault(
	ctx context.Context,
	k *kernel.Kernel,
	dbFilePath string,
	wwwrootDir string,
	backend *sqlite.Backend,
	metaCache *metadata.Cache,
	pricingSvc *pricing.Service,
	vendorSvc *vendorcatalog.Service,
	localAuth *crypto.LocalAuthSettings,
	loginLimiter *crypto.LoginRateLimitService,
	tlsMgr *tlsconfig.Manager,
	vault *crypto.Vault,
	circuits *coreproxy.CircuitStore,
	limiter *coreproxy.ConcurrencyLimiter,
	forwarder *coreproxy.Forwarder,
	telemetry *coreproxy.UsageLogWriter,
	logsDir, pluginsDir, sqlDir string,
	logger *slog.Logger,
) (func(context.Context), error) {
	return setupFullOrMinimalStackWithSecurity(ctx, k, dbFilePath, wwwrootDir, backend, metaCache, pricingSvc, vendorSvc,
		localAuth, loginLimiter, tlsMgr, vault, nil, circuits, limiter, forwarder, telemetry, logsDir, pluginsDir, sqlDir, logger)
}

func setupFullOrMinimalStackWithSecurity(
	ctx context.Context,
	k *kernel.Kernel,
	dbFilePath string,
	wwwrootDir string,
	backend *sqlite.Backend,
	metaCache *metadata.Cache,
	pricingSvc *pricing.Service,
	vendorSvc *vendorcatalog.Service,
	localAuth *crypto.LocalAuthSettings,
	loginLimiter *crypto.LoginRateLimitService,
	tlsMgr *tlsconfig.Manager,
	vault *crypto.Vault,
	zgMgr *zerogate.Manager,
	circuits *coreproxy.CircuitStore,
	limiter *coreproxy.ConcurrencyLimiter,
	forwarder *coreproxy.Forwarder,
	telemetry *coreproxy.UsageLogWriter,
	logsDir, pluginsDir, sqlDir string,
	logger *slog.Logger,
) (func(context.Context), error) {
	gw, err := newGatewayWiringWithVault(ctx, dbFilePath, filepath.Join(filepath.Dir(dbFilePath), "client-header-profiles.json"), wwwrootDir, backend, metaCache, circuits, forwarder, vault, logger)
	if err != nil {
		return nil, err
	}
	gw.initFullExtras(ctx, telemetry)
	codexPlugin := codex.NewPlugin(gw.wireCodexDeps(codex.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Versions: &codex.ClientVersionResolver{}, Pricing: pricingSvc,
		Cache: oauthcore.InvalidateAll(metaCache.Invalidate), Logger: logger,
	}))
	googlePlugin := google.NewPlugin(gw.wireGoogleDeps(google.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Pricing: pricingSvc,
		Cache: google.NewCacheAdapter(metaCache.Invalidate), Logger: logger,
	}))
	kimiPlugin := kimi.NewPlugin(gw.wireKimiDeps(kimi.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Cache: kimi.NewCacheAdapter(metaCache.Invalidate), Logger: logger,
	}))
	xaiPlugin := xai.NewPlugin(gw.wireXaiDeps(xai.PluginDeps{
		Writer: backend.Writer(), Reader: backend.Reader(), HTTP: http.DefaultClient,
		Cache: xai.NewCacheAdapter(metaCache.Invalidate), Logger: logger,
	}))
	gw.buildInspection(codexPlugin, googlePlugin, kimiPlugin, xaiPlugin)

	inDeps := gw.wireInboundDeps(inbound.Deps{
		Cache: metaCache, Circuits: circuits, Concurrency: limiter, Forwarder: forwarder, Telemetry: telemetry,
	}, codexPlugin, googlePlugin, kimiPlugin, xaiPlugin)
	inDeps.PipelineHooks = func() []pluginsdk.ProxyLifecycleHook {
		if s := k.Pipeline(); s != nil {
			return s.Hooks
		}
		return nil
	}
	inPlugin := inbound.New(inDeps)
	aiCompleter := proxywiring.NewHeadersAiCompleter(metaCache, inPlugin)

	adminCore := admincore.New(gw.wireAdminDeps(admincore.Deps{
		Reader: backend.Reader(), Writer: backend.Writer(), Cache: metaCache, Bus: k.Events(),
		UpdateCircuitOptions: circuits.UpdateOptions,
		Pricing: pricingSvc, PriceSource: pricing.NewSourceService(nil), AiComplete: aiCompleter, VendorCatalog: vendorSvc,
		TLS: tlsMgr, ZeroGate: zgMgr,
		OnOAuthFeatureToggle: func(enabled bool) {
			tctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			for _, plugin := range []interface {
				ApplyFeatureToggle(ctx context.Context, enabled bool) error
			}{codexPlugin, googlePlugin, kimiPlugin, xaiPlugin, gw.devicePlugin} {
				if err := plugin.ApplyFeatureToggle(tctx, enabled); err != nil {
					logger.Error("开关同步: OAuth 总开关 → 账号启停失败", "enabled", enabled, "error", err)
				}
			}
			logger.Info("开关同步: OAuth 总开关", "enabled", enabled)
		},
	}))

	for _, p := range []pluginsdk.Plugin{inPlugin, adminCore, codexPlugin, googlePlugin, kimiPlugin, xaiPlugin} {
		if err := k.Register(p); err != nil {
			return nil, err
		}
	}
	if err := gw.registerExtendedPlugins(k, inDeps); err != nil {
		return nil, err
	}
	if err := gw.registerObservabilityPlugins(k, pricingSvc, metaCache, inPlugin, circuits, telemetry); err != nil {
		return nil, err
	}
	if err := gw.registerPhase9Plugins(k, inPlugin, limiter, localAuth, loginLimiter, pricingSvc, logsDir, pluginsDir, sqlDir); err != nil {
		return nil, err
	}
	gw.clientSyncPlugin = clientsync.NewPlugin(clientsync.Deps{
		Writer:       backend.Writer(),
		Reader:       backend.Reader(),
		CodexPlugin:  codexPlugin,
		GooglePlugin: googlePlugin,
		Cache:        metaCache,
		Pricing:      pricingSvc,
		SiteUsageHook: func(siteID string, at time.Time) {
			if gw.usageTracker != nil {
				gw.usageTracker.Record(siteID, at)
			}
		},
		AnalyticsInvalidator: func() {
			if gw.analyticsPlugin != nil && gw.analyticsPlugin.Executor() != nil {
				gw.analyticsPlugin.Executor().InvalidateAll()
			}
		},
		Logger: logger,
	})
	if err := k.Register(gw.clientSyncPlugin); err != nil {
		return nil, err
	}
	return func(actCtx context.Context) {
		if gw.declarativeEngine != nil {
			if snap, derr := gw.declarativeEngine.Reload(actCtx); derr != nil {
				logger.Warn("宿主: 声明式扩展插件加载告警", "error", derr)
			} else if len(snap.Errors) > 0 {
				logger.Warn("宿主: 部分声明式扩展加载失败", "errors", snap.Errors)
			}
		}
	}, nil
}

var _ = headerprofile.CatalogFileName
