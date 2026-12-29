//go:build minimal_gateway

package main

import (
	"context"
	"log/slog"
	"path/filepath"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/tlsconfig"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

const buildFlavor = "minimal_gateway"

type gatewayExtras struct{}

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
	_ *crypto.LocalAuthSettings,
	_ *crypto.LoginRateLimitService,
	tlsMgr *tlsconfig.Manager,
	vault *crypto.Vault,
	zgMgr *zerogate.Manager,
	circuits *coreproxy.CircuitStore,
	limiter *coreproxy.ConcurrencyLimiter,
	forwarder *coreproxy.Forwarder,
	telemetry *coreproxy.UsageLogWriter,
	_, _, _ string,
	logger *slog.Logger,
) (func(context.Context), error) {
	gw, err := newGatewayWiringWithVault(ctx, dbFilePath, filepath.Join(filepath.Dir(dbFilePath), "client-header-profiles.json"), wwwrootDir, backend, metaCache, circuits, forwarder, vault, logger)
	if err != nil {
		return nil, err
	}
	adminCore := admincore.New(admincore.Deps{
		Reader:               backend.Reader(),
		Writer:               backend.Writer(),
		Cache:                metaCache,
		Bus:                  k.Events(),
		UpdateCircuitOptions: circuits.UpdateOptions,
		Pricing:              pricingSvc,
		VendorCatalog:        vendorSvc,
		CatalogHTTP:          gw.egressAdapter.ResolveCatalogClient,
		TLS:                  tlsMgr,
		ZeroGate:             zgMgr,
		Logger:               logger,
	})
	inDeps := gw.wireCoreInboundDeps(inbound.Deps{
		Cache: metaCache, Circuits: circuits, Concurrency: limiter, Forwarder: forwarder, Telemetry: telemetry,
	})
	inDeps.PipelineHooks = func() []pluginsdk.ProxyLifecycleHook {
		if s := k.Pipeline(); s != nil {
			return s.Hooks
		}
		return nil
	}
	inPlugin := inbound.New(inDeps)

	for _, p := range []pluginsdk.Plugin{
		gw.egressPlugin, inPlugin, inbound.NewAnthropic(inDeps), inbound.NewResponses(inDeps),
		adminCore, gw.buildEnhancementsPlugin(k, pricingSvc),
	} {
		if err := k.Register(p); err != nil {
			return nil, err
		}
	}
	return nil, nil
}
