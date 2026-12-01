package main

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/bridge/declarative"
	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/proxywiring"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/analytics"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/chat"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/detection"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/health"
	"github.com/kaixin1995/AITool/go/plugins/admin/observability/usagelogs"
	"github.com/kaixin1995/AITool/go/plugins/devtools/diagnostics"
	"github.com/kaixin1995/AITool/go/plugins/devtools/dumps"
	"github.com/kaixin1995/AITool/go/plugins/devtools/headers"
	"github.com/kaixin1995/AITool/go/plugins/devtools/sqlmigrations"
	"github.com/kaixin1995/AITool/go/plugins/devtools/trace"
	"github.com/kaixin1995/AITool/go/plugins/gateway/enhancements"
	"github.com/kaixin1995/AITool/go/plugins/guards/session_isolation"
	"github.com/kaixin1995/AITool/go/plugins/guards/upstream_reference"
	"github.com/kaixin1995/AITool/go/plugins/network/egress"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/core/inspection"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	devicehost "github.com/kaixin1995/AITool/go/plugins/oauth/device/host"
	"github.com/kaixin1995/AITool/go/plugins/pools"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	"github.com/kaixin1995/AITool/go/plugins/protocols/workbuddy"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/sitequota"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// gatewayWiring 封装 Milestone 2+ 跨插件基础设施与宿主适配器装配（G3.x~G7.x）。
type gatewayWiring struct {
	dbDir              string
	vault              *crypto.Vault
	declarativeEngine  *declarative.Engine
	egressPlugin       *egress.Plugin
	egressAdapter      *proxywiring.EgressAdapter
	headerCatalog      *headerprofile.Catalog
	headerAdapter      *proxywiring.HeaderProfilesAdapter
	sessionSvc         *session_isolation.Service
	sessionAdapt       *proxywiring.SessionAdapter
	refGuard           *upstream_reference.Guard
	refAdapt           *proxywiring.ReferenceAdapter
	backend            *sqlite.Backend
	metaCache          *metadata.Cache
	circuits           *coreproxy.CircuitStore
	policy             *coreproxy.CandidatePolicy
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
	logger             *slog.Logger
}

func newGatewayWiring(
	ctx context.Context,
	dbFilePath string,
	headerCatalogPath string,
	wwwrootDir string,
	backend *sqlite.Backend,
	metaCache *metadata.Cache,
	circuits *coreproxy.CircuitStore,
	forwarder *coreproxy.Forwarder,
	logger *slog.Logger,
) (*gatewayWiring, error) {
	vaultPath := filepath.Join(filepath.Dir(dbFilePath), ".aitool-master.key")
	vault, err := crypto.OpenVault(vaultPath)
	if err != nil {
		return nil, err
	}
	secrets := egress.NewSecretService(&proxywiring.VaultAdapter{Vault: vault})
	egStore := &egress.PolicyStore{
		Writer:  backend.Writer(),
		Reader:  backend.Reader(),
		Secrets: secrets,
	}
	egPlugin, err := egress.New(egStore, secrets, egress.DefaultTransportCapacity)
	if err != nil {
		return nil, err
	}
	egAdapter := &proxywiring.EgressAdapter{Plugin: egPlugin}

	templatePath := ""
	if strings.TrimSpace(wwwrootDir) != "" {
		templatePath = filepath.Join(wwwrootDir, headerprofile.CatalogFileName)
	}
	catalog := headerprofile.NewCatalog(headerCatalogPath, templatePath)

	ks := &session_isolation.KeyStore{Writer: backend.Writer(), Reader: backend.Reader()}
	if err := ks.EnsureInitialized(ctx); err != nil {
		logger.Warn("宿主: 会话隔离密钥初始化告警", "error", err)
	}
	sessionSvc := &session_isolation.Service{
		Deriver: session_isolation.NewDeriver(ks),
		DB:      backend.Reader(),
	}

	ownerStore, err := upstream_reference.NewOwnerStore(backend.Writer(), backend.Reader(), nil, ks)
	if err != nil {
		return nil, err
	}

	if forwarder != nil {
		forwarder.ChannelRewrite = func(channel string, body []byte) []byte {
			if strings.EqualFold(channel, "workbuddy") {
				return workbuddy.Rewrite(body)
			}
			return body
		}
	}

	dbDir := filepath.Dir(dbFilePath)
	declEngine := declarative.NewEngine(filepath.Join(dbDir, "plugins"), nil, http.DefaultClient, logger)
	headerAdapter := &proxywiring.HeaderProfilesAdapter{Catalog: catalog, Declarative: declEngine}
	var wPtr *gatewayWiring
	scheduleStore := inspection.NewRecheckScheduleStore(backend.Writer(), backend.Reader(), nil)
	stateWriter := oauthcore.NewStateWriter(backend.Writer(), backend.Reader())
	stateWriter.Lease = scheduleStore
	invalidator := &oauthcore.InvalidationService{
		Writer:          backend.Writer(),
		InvalidateCache: metaCache.Invalidate,
	}
	cacheAdapter := &proxywiring.CacheInvalidatorAdapter{Cache: metaCache}
	usageTracker := inspection.NewSiteUsageTracker()
	featureEnabled := func(fctx context.Context) (bool, error) {
		return proxywiring.LoadOAuthFeaturesEnabled(fctx, backend.Reader())
	}
	devPlugin := devicehost.NewPlugin(devicehost.PluginDeps{
		Writer:         backend.Writer(),
		Reader:         backend.Reader(),
		HTTPClient:     http.DefaultClient,
		Profiles:       headerAdapter,
		Policies:       egPlugin.Store(),
		Operations:     egPlugin.Store(),
		NetworkFactory: egPlugin.Factory(),
		ResolveOp: func(rctx context.Context, op netpolicy.NetworkOperationContext) error {
			_, rerr := egPlugin.Store().Resolve(rctx, op)
			return rerr
		},
		ResolveAccount: func(rctx context.Context, acct netpolicy.AccountIdentity) error {
			_, rerr := egPlugin.Store().ResolveForAccount(rctx, acct)
			return rerr
		},
		StateWriter:    stateWriter,
		Invalidator:    invalidator,
		Cache:          cacheAdapter,
		FeatureEnabled: featureEnabled,
		Logger:         logger,
	})
	poolsPlugin := pools.NewPlugin(pools.PluginDeps{
		Writer:         backend.Writer(),
		Reader:         backend.Reader(),
		Cache:          cacheAdapter,
		DeviceVendors:  proxywiring.DeviceVendorsForPools(devPlugin),
		FeatureEnabled: featureEnabled,
		Logger:         logger,
	})
	siteQuotaPlugin := sitequota.NewPlugin(sitequota.Deps{
		Writer:        backend.Writer(),
		Reader:        backend.Reader(),
		ResolveClient: proxywiring.NewSiteQuotaClientResolver(egAdapter),
		BalanceLookup: proxywiring.SiteQuotaBalanceLookup(func() *declarative.Engine {
			if wPtr != nil {
				return wPtr.declarativeEngine
			}
			return declEngine
		}),
		Logger: logger,
	})

	wPtr = &gatewayWiring{
		dbDir:             dbDir,
		vault:             vault,
		declarativeEngine: declEngine,
		egressPlugin:      egPlugin,
		egressAdapter:   egAdapter,
		headerCatalog:   catalog,
		headerAdapter:   headerAdapter,
		sessionSvc:      sessionSvc,
		sessionAdapt:    &proxywiring.SessionAdapter{Service: sessionSvc},
		refGuard:        upstream_reference.NewGuard(ownerStore),
		refAdapt:        &proxywiring.ReferenceAdapter{Guard: upstream_reference.NewGuard(ownerStore)},
		backend:         backend,
		metaCache:       metaCache,
		circuits:        circuits,
		policy:          coreproxy.NewCandidatePolicy(backend.Reader(), circuits, coreproxy.NewSessionAffinity()),
		scheduleStore:   scheduleStore,
		stateWriter:     stateWriter,
		invalidator:     invalidator,
		cacheAdapter:    cacheAdapter,
		usageTracker:    usageTracker,
		devicePlugin:    devPlugin,
		poolsPlugin:     poolsPlugin,
		siteQuotaPlugin: siteQuotaPlugin,
		sqlMigPlugin:      nil,
		logger:            logger,
	}
	return wPtr, nil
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

func (w *gatewayWiring) attachTelemetry(t *coreproxy.UsageLogWriter) {
	if t != nil && w.usageTracker != nil {
		t.SetSiteUsageHook(w.usageTracker.Record)
	}
}

func (w *gatewayWiring) buildInspection(
	codexP *codex.Plugin,
	googleP *google.Plugin,
	kimiP *kimi.Plugin,
	xaiP *xai.Plugin,
) {
	providers := proxywiring.BuildQuotaProviders(
		w.backend.Reader(),
		w.stateWriter,
		w.metaCache,
		codexP.Quota(),
		googleP.Quota(),
		kimiP.Quota(),
		xaiP.Quota(),
		w.devicePlugin.Quota(),
	)
	svc := inspection.NewService(
		providers,
		w.scheduleStore,
		w.usageTracker,
		&proxywiring.RoutePolicyAdapter{Policy: w.policy},
		func(ctx context.Context) (inspection.InspectionSettings, error) {
			return proxywiring.LoadInspectionSettings(ctx, w.backend.Reader())
		},
		w.logger,
	)
	w.inspectionHandler.Svc = svc
	w.inspectionPlugin = inspection.NewPlugin(inspection.PluginDeps{
		Service: svc,
		Logger:  w.logger,
	})
}

func (w *gatewayWiring) wireAdminDeps(d admincore.Deps) admincore.Deps {
	d.CatalogHTTP = w.egressAdapter.ResolveCatalogClient
	if w.siteQuotaPlugin != nil {
		d.SiteQuota = w.siteQuotaPlugin.Service()
	}
	d.ExtraVendorResolver = proxywiring.VendorExtraResolver(func() *declarative.Engine {
		return w.declarativeEngine
	})
	return d
}

func (w *gatewayWiring) wireInboundDeps(
	d inbound.Deps,
	codexP *codex.Plugin,
	googleP *google.Plugin,
	kimiP *kimi.Plugin,
	xaiP *xai.Plugin,
) inbound.Deps {
	d.Reader = w.backend.Reader()
	d.Policy = w.policy
	d.Converters = composite.Registry()
	d.Egress = w.egressAdapter
	d.SessionGuard = w.sessionAdapt
	d.RefGuard = w.refAdapt
	d.HeaderProfiles = w.headerAdapter
	d.DeclarativeCompat = func(model string) []protocore.CompatibilityRule {
		if w.declarativeEngine != nil {
			return w.declarativeEngine.CompatRulesForModel(model)
		}
		return nil
	}
	d.OAuth = &proxywiring.OAuthAdapter{
		Resolver: &oauthcore.Resolver{
			Reader:     w.backend.Reader(),
			DeviceLock: oauthcore.CredentialLocks,
		},
		Invalidator: w.invalidator,
		Refreshers: map[string]oauthcore.RefreshProvider{
			"codex":                   codexP.Refresher(),
			"google":                  googleP.Refresher(),
			"kimi":                    kimiP.Refresher(),
			"xai":                     xaiP.Refresher(),
			devicehost.ProviderKey:    w.devicePlugin.Refresher(),
		},
		GoogleDisabler: googleP.Refresher().Disable,
	}
	return d
}

func (w *gatewayWiring) registerExtendedPlugins(k *kernel.Kernel, inDeps inbound.Deps) error {
	if err := k.Register(w.egressPlugin); err != nil {
		return err
	}
	if err := k.Register(w.devicePlugin); err != nil {
		return err
	}
	if err := k.Register(w.poolsPlugin); err != nil {
		return err
	}
	if w.siteQuotaPlugin != nil {
		if err := k.Register(w.siteQuotaPlugin); err != nil {
			return err
		}
	}
	if w.inspectionPlugin != nil {
		if err := k.Register(w.inspectionPlugin); err != nil {
			return err
		}
	}
	if err := k.Register(inbound.NewAnthropic(inDeps)); err != nil {
		return err
	}
	if err := k.Register(inbound.NewResponses(inDeps)); err != nil {
		return err
	}
	return nil
}

// registerObservabilityPlugins 注册 Phase 8 管理可观测性与调试对话五大插件（用量日志/分析/健康/探测/对话）。
func (w *gatewayWiring) registerObservabilityPlugins(
	k *kernel.Kernel,
	pricingSvc *pricing.Service,
	metaCache *metadata.Cache,
	inPlugin *inbound.Plugin,
	circuits *coreproxy.CircuitStore,
	telemetry *coreproxy.UsageLogWriter,
) error {
	recordUsage := proxywiring.NewUsageRecorder(telemetry)
	ulPlugin := usagelogs.NewPlugin(usagelogs.Deps{
		Writer:  w.backend.Writer(),
		Reader:  w.backend.Reader(),
		Pricing: pricingSvc,
		Logger:  w.logger,
	})
	anPlugin := analytics.NewPlugin(analytics.Deps{
		Reader:  w.backend.Reader(),
		Pricing: pricingSvc,
		Logger:  w.logger,
	})
	hlPlugin := health.NewPlugin(health.Deps{
		Writer: w.backend.Writer(),
		Reader: w.backend.Reader(),
	})
	detPlugin := detection.NewPlugin(detection.Deps{
		Writer:    w.backend.Writer(),
		Reader:    w.backend.Reader(),
		Forwarder: &proxywiring.ProbeForwarderAdapter{Inbound: inPlugin},
		RecordLog: recordUsage,
		Logger:    w.logger,
	})
	chatPlugin := chat.NewPlugin(chat.Deps{
		Metadata:       metaCache,
		Executor:       &proxywiring.ChatExecutorAdapter{Inbound: inPlugin},
		Circuit:        &proxywiring.ChatCircuitAdapter{Store: circuits},
		SessionFactory: proxywiring.NewChatStreamSessionFactory(),
		RecordLog:      recordUsage,
		Logger:         w.logger,
	})
	if err := k.Register(ulPlugin); err != nil {
		return err
	}
	if err := k.Register(anPlugin); err != nil {
		return err
	}
	if err := k.Register(hlPlugin); err != nil {
		return err
	}
	if err := k.Register(detPlugin); err != nil {
		return err
	}
	if err := k.Register(chatPlugin); err != nil {
		return err
	}
	return nil
}

// registerPhase9Plugins 注册 Phase 9 网关增强（预算/保活/工具/MCP）、开发者排障 5 件套与 Tier 2 声明式扩展引擎。
func (w *gatewayWiring) registerPhase9Plugins(
	k *kernel.Kernel,
	inPlugin *inbound.Plugin,
	limiter *coreproxy.ConcurrencyLimiter,
	localAuth *crypto.LocalAuthSettings,
	loginLimiter *crypto.LoginRateLimitService,
	pricingSvc *pricing.Service,
	logsDir, pluginsDir, sqlDir string,
) error {
	if strings.TrimSpace(logsDir) == "" {
		logsDir = filepath.Join(w.dbDir, "logs")
	}
	if strings.TrimSpace(pluginsDir) != "" && w.declarativeEngine != nil {
		// Recreate or reuse engine pointing at explicit plugins dir if configured differently.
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

	enhPlugin := enhancements.NewPlugin(enhancements.Deps{
		ConfigPath: filepath.Join(w.dbDir, "gateway-enhancements.json"),
		Vault:      &proxywiring.VaultAdapter{Vault: w.vault},
		Reader:     w.backend.Reader(),
		Writer:     w.backend.Writer(),
		Metadata:   w.metaCache,
		Pricing:    pricingSvc,
		HTTPClient: http.DefaultClient,
		LocalChat:  proxywiring.NewLocalChatInvoker(k),
		PipelineTools: func() []pluginsdk.GatewayToolPlugin {
			if snap := k.Pipeline(); snap != nil {
				return snap.Tools
			}
			return nil
		},
		Logger: w.logger,
	})
	trPlugin := trace.NewPlugin(trace.Deps{
		Reader:      w.backend.Reader(),
		Metadata:    w.metaCache,
		Concurrency: &proxywiring.TraceConcurrencyAdapter{Limiter: limiter},
		Circuits:    &proxywiring.TraceCircuitAdapter{Store: w.circuits},
	})
	dmPlugin := dumps.NewPlugin(dumps.Deps{
		LogsDir:  logsDir,
		Metadata: w.metaCache,
		Logger:   w.logger,
	})
	diagPlugin := diagnostics.NewPlugin(diagnostics.Deps{
		Reader:     w.backend.Reader(),
		Metadata:   w.metaCache,
		Converters: composite.Registry(),
		Executor:   &proxywiring.DiagnosticsExecutorAdapter{Inbound: inPlugin},
	})
	hdrPlugin := headers.NewPlugin(headers.Deps{
		Catalog:        w.headerCatalog,
		Metadata:       w.metaCache,
		ReleaseFeed:    headers.NewReleaseFeedService(nil),
		AiComplete:     proxywiring.NewHeadersAiCompleter(w.metaCache, inPlugin),
		ResolveHeaders: proxywiring.NewHeadersResolver(w.declarativeEngine),
	})
	var verifier sqlmigrations.PasswordVerifier
	if localAuth != nil {
		verifier = sqlmigrations.LocalAuthVerifier(localAuth)
	}
	sqlPlugin := sqlmigrations.NewPlugin(sqlmigrations.Deps{
		ScriptsDir:  sqlDir,
		Reader:      w.backend.Reader(),
		Writer:      w.backend.Writer(),
		Metadata:    w.metaCache,
		VerifyPass:  verifier,
		RateLimiter: loginLimiter,
		Logger:      w.logger,
	})

	w.enhancementsPlugin = enhPlugin
	w.tracePlugin = trPlugin
	w.dumpsPlugin = dmPlugin
	w.diagnosticsPlugin = diagPlugin
	w.headersPlugin = hdrPlugin
	w.sqlMigPlugin = sqlPlugin

	for _, p := range []pluginsdk.Plugin{enhPlugin, trPlugin, dmPlugin, diagPlugin, hdrPlugin, sqlPlugin} {
		if err := k.Register(p); err != nil {
			return err
		}
	}
	return nil
}
