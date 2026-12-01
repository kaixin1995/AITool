package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/proxywiring"
	admincore "github.com/kaixin1995/AITool/go/plugins/admin/core"
	"github.com/kaixin1995/AITool/go/plugins/guards/session_isolation"
	"github.com/kaixin1995/AITool/go/plugins/guards/upstream_reference"
	"github.com/kaixin1995/AITool/go/plugins/network/egress"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/codex"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/google"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/kimi"
	"github.com/kaixin1995/AITool/go/plugins/oauth/dedicated/xai"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	"github.com/kaixin1995/AITool/go/plugins/protocols/workbuddy"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// gatewayWiring 封装 Milestone 2+ 跨插件基础设施与宿主适配器装配（G3.x~G6.x）。
type gatewayWiring struct {
	egressPlugin  *egress.Plugin
	egressAdapter *proxywiring.EgressAdapter
	headerCatalog *headerprofile.Catalog
	headerAdapter *proxywiring.HeaderProfilesAdapter
	sessionSvc    *session_isolation.Service
	sessionAdapt  *proxywiring.SessionAdapter
	refGuard      *upstream_reference.Guard
	refAdapt      *proxywiring.ReferenceAdapter
	backend       *sqlite.Backend
	metaCache     *metadata.Cache
	circuits      *coreproxy.CircuitStore
	policy        *coreproxy.CandidatePolicy
	logger        *slog.Logger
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

	return &gatewayWiring{
		egressPlugin:  egPlugin,
		egressAdapter: egAdapter,
		headerCatalog: catalog,
		headerAdapter: &proxywiring.HeaderProfilesAdapter{Catalog: catalog},
		sessionSvc:    sessionSvc,
		sessionAdapt:  &proxywiring.SessionAdapter{Service: sessionSvc},
		refGuard:      upstream_reference.NewGuard(ownerStore),
		refAdapt:      &proxywiring.ReferenceAdapter{Guard: upstream_reference.NewGuard(ownerStore)},
		backend:       backend,
		metaCache:     metaCache,
		circuits:      circuits,
		policy:        coreproxy.NewCandidatePolicy(backend.Reader(), circuits, coreproxy.NewSessionAffinity()),
		logger:        logger,
	}, nil
}

func (w *gatewayWiring) wireCodexDeps(d codex.PluginDeps) codex.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.Network = w.egressPlugin.Factory()
	d.Versions = &codex.ClientVersionResolver{Profiles: w.headerCatalog}
	return d
}

func (w *gatewayWiring) wireGoogleDeps(d google.PluginDeps) google.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.Network = w.egressPlugin.Factory()
	d.Profiles = w.headerCatalog
	return d
}

func (w *gatewayWiring) wireKimiDeps(d kimi.PluginDeps) kimi.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.NetworkFactory = w.egressPlugin.Factory()
	return d
}

func (w *gatewayWiring) wireXaiDeps(d xai.PluginDeps) xai.PluginDeps {
	d.Operations = w.egressPlugin.Store()
	d.NetworkFactory = w.egressPlugin.Factory()
	return d
}

func (w *gatewayWiring) wireAdminDeps(d admincore.Deps) admincore.Deps {
	d.CatalogHTTP = w.egressAdapter.ResolveCatalogClient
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
	d.OAuth = &proxywiring.OAuthAdapter{
		Resolver: &oauthcore.Resolver{
			Reader:     w.backend.Reader(),
			DeviceLock: oauthcore.CredentialLocks,
		},
		Invalidator: &oauthcore.InvalidationService{
			Writer:          w.backend.Writer(),
			InvalidateCache: w.metaCache.Invalidate,
		},
		Refreshers: map[string]oauthcore.RefreshProvider{
			"codex":  codexP.Refresher(),
			"google": googleP.Refresher(),
			"kimi":   kimiP.Refresher(),
			"xai":    xaiP.Refresher(),
		},
		GoogleDisabler: googleP.Refresher().Disable,
	}
	return d
}

func (w *gatewayWiring) registerExtendedPlugins(k *kernel.Kernel, inDeps inbound.Deps) error {
	if err := k.Register(w.egressPlugin); err != nil {
		return err
	}
	if err := k.Register(inbound.NewAnthropic(inDeps)); err != nil {
		return err
	}
	if err := k.Register(inbound.NewResponses(inDeps)); err != nil {
		return err
	}
	return nil
}
