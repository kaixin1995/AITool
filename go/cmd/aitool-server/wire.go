package main

import (
	"context"
	"log/slog"
	"net/http"
	"path/filepath"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/proxywiring"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/gateway/enhancements"
	"github.com/kaixin1995/AITool/go/plugins/guards/session_isolation"
	"github.com/kaixin1995/AITool/go/plugins/guards/upstream_reference"
	"github.com/kaixin1995/AITool/go/plugins/network/egress"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/workbuddy"
	coreproxy "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// gatewayWiring 封装核心跨插件基础设施与宿主适配器装配（full 与 minimal_gateway 共用）。
type gatewayWiring struct {
	dbDir         string
	vault         *crypto.Vault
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
	gatewayExtras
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
	return newGatewayWiringWithVault(ctx, dbFilePath, headerCatalogPath, wwwrootDir, backend, metaCache, circuits, forwarder, nil, logger)
}

func newGatewayWiringWithVault(
	ctx context.Context,
	dbFilePath string,
	headerCatalogPath string,
	wwwrootDir string,
	backend *sqlite.Backend,
	metaCache *metadata.Cache,
	circuits *coreproxy.CircuitStore,
	forwarder *coreproxy.Forwarder,
	vault *crypto.Vault,
	logger *slog.Logger,
) (*gatewayWiring, error) {
	dbDir := filepath.Dir(dbFilePath)
	if vault == nil {
		vaultPath := crypto.ResolveMasterKeyPath("", dbFilePath)
		var err error
		vault, err = crypto.OpenVault(vaultPath)
		if err != nil {
			return nil, err
		}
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
			if workbuddy.IsWorkBuddyChannel(channel) {
				return workbuddy.Rewrite(body)
			}
			return body
		}
		forwarder.ChannelPrepare = func(channel, targetPath string, headers http.Header, body []byte) coreproxy.ChannelPrepared {
			if !workbuddy.IsWorkBuddyChannel(channel) {
				return coreproxy.ChannelPrepared{Body: body, Headers: headers}
			}
			tp := strings.ToLower(strings.TrimSpace(targetPath))
			isChatPath := tp == "" || strings.Contains(tp, "chat/completions")
			if !isChatPath {
				return coreproxy.ChannelPrepared{Body: body, Headers: headers}
			}
			prep := workbuddy.PrepareRequest(body, workbuddy.RequestOptions{
				IsGlobal:            workbuddy.IsWorkBuddyGlobalChannel(channel),
				HideDeepSeekHarness: true,
				Headers:             headers,
			})
			toolMap := prep.ToolNameMap
			return coreproxy.ChannelPrepared{
				Body:     prep.Body,
				Headers:  headers,
				GzipBody: prep.IsChatRequest,
				CleanResponseJSON: func(raw []byte) []byte {
					return workbuddy.CleanResponseJSON(raw, toolMap)
				},
				CleanSSEPayload: func(payload string) (string, bool) {
					return workbuddy.CleanSSEPayload(payload, toolMap)
				},
				RetryOn400: workbuddy.RetryOn400,
			}
		}
	}

	refGuard := upstream_reference.NewGuard(ownerStore)
	headerAdapter := &proxywiring.HeaderProfilesAdapter{Catalog: catalog}
	return &gatewayWiring{
		dbDir:         dbDir,
		vault:         vault,
		egressPlugin:  egPlugin,
		egressAdapter: egAdapter,
		headerCatalog: catalog,
		headerAdapter: headerAdapter,
		sessionSvc:    sessionSvc,
		sessionAdapt:  &proxywiring.SessionAdapter{Service: sessionSvc},
		refGuard:      refGuard,
		refAdapt:      &proxywiring.ReferenceAdapter{Guard: refGuard},
		backend:       backend,
		metaCache:     metaCache,
		circuits:      circuits,
		policy:        coreproxy.NewCandidatePolicy(backend.Reader(), circuits, coreproxy.NewSessionAffinity()),
		logger:        logger,
	}, nil
}

func (w *gatewayWiring) wireCoreInboundDeps(d inbound.Deps) inbound.Deps {
	d.Reader = w.backend.Reader()
	d.Policy = w.policy
	d.Converters = composite.Registry()
	d.Egress = w.egressAdapter
	d.SessionGuard = w.sessionAdapt
	d.RefGuard = w.refAdapt
	d.HeaderProfiles = w.headerAdapter
	if d.Logger == nil {
		d.Logger = w.logger
	}
	return d
}

func (w *gatewayWiring) converters() *protocore.ConverterRegistry {
	return composite.Registry()
}

func (w *gatewayWiring) buildEnhancementsPlugin(k *kernel.Kernel, pricingSvc *pricing.Service) *enhancements.Plugin {
	return enhancements.NewPlugin(enhancements.Deps{
		ConfigPath: filepath.Join(w.dbDir, "gateway-enhancements.json"),
		Vault:      &proxywiring.VaultAdapter{Vault: w.vault},
		Reader:     w.backend.Reader(),
		Writer:     w.backend.Writer(),
		Metadata:   w.metaCache,
		Pricing:    pricingSvc,
		LocalChat:  proxywiring.NewLocalChatInvoker(k),
		PipelineTools: func() []pluginsdk.GatewayToolPlugin {
			if snap := k.Pipeline(); snap != nil {
				return snap.Tools
			}
			return nil
		},
		Logger: w.logger,
	})
}
