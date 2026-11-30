package pluginsdk

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
)

// 编译期断言：mock 实现满足全部 12 大扩展点契约（对象安全/接口一致性验证）。

type mockPlugin struct{ HookBase }

func (m *mockPlugin) Manifest() PluginManifest {
	return PluginManifest{ID: "mock", Name: "Mock", Version: "0.0.1", Category: CategoryFoundation, DefaultEnabled: true}
}
func (m *mockPlugin) Register(reg Registrar) error { return nil }
func (m *mockPlugin) Start(ctx context.Context, rt Runtime) error {
	rt.PublishEvent("mock.event", map[string]string{"ok": "1"})
	_ = rt.ScheduleJob(JobSpec{ID: "j1", Kind: JobInterval, Interval: 3600e9, Run: func(ctx context.Context) error { return nil }})
	_, _ = rt.Service("missing")
	_, _, _, _ = rt.Storage(), rt.Vault(), rt.PluginConfig(), rt.Logger()
	rt.SubscribeEvent([]string{"x"}, func(ctx context.Context, evt Event) error { return nil })
	return nil
}
func (m *mockPlugin) Reload(ctx context.Context, cfg json.RawMessage) error { return nil }
func (m *mockPlugin) Stop(ctx context.Context) error                        { return nil }

// 扩展点 1：Plugin
var _ Plugin = (*mockPlugin)(nil)

// 扩展点 2：InboundProtocolPlugin
type mockInbound struct{ mockPlugin }

func (m *mockInbound) ProtocolID() ProtocolKind { return ProtocolOpenAI }
func (m *mockInbound) Routes() []RouteMount {
	return []RouteMount{{Pattern: "/v1", Mount: func(r chi.Router) {}}}
}
func (m *mockInbound) ParseEnvelope(ctx context.Context, r *http.Request, body []byte) (*ProxyRequestEnvelope, *GatewayError) {
	return &ProxyRequestEnvelope{}, nil
}
func (m *mockInbound) FormatError(ctx context.Context, env *ProxyRequestEnvelope, gw *GatewayError) (int, []byte) {
	return 500, nil
}

var _ InboundProtocolPlugin = (*mockInbound)(nil)

// 扩展点 3：ProtocolBridgePlugin + Transformer + Rewriter + StreamAdapter
type mockBridge struct{ mockPlugin }
type mockTransformer struct{}

func (mockTransformer) Name() string { return "mock" }
func (mockTransformer) Supports(src, dst ProtocolKind) bool {
	return src == ProtocolOpenAI && dst == ProtocolAnthropic
}
func (mockTransformer) TransformRequest(ctx context.Context, in *TransformRequest) ([]byte, error) {
	return in.Body, nil
}
func (mockTransformer) TransformResponse(ctx context.Context, in *TransformResponse) ([]byte, error) {
	return in.Body, nil
}
func (mockTransformer) NewStreamAdapter(ctx context.Context, client, upstream ProtocolKind) (StreamEventAdapter, error) {
	return &mockStreamAdapter{}, nil
}

type mockStreamAdapter struct{ done bool }

func (a *mockStreamAdapter) Transform(chunk []byte) ([][]byte, error) { return nil, nil }
func (a *mockStreamAdapter) Finalize() ([][]byte, error)              { a.done = true; return nil, nil }
func (a *mockStreamAdapter) ConversionFailed() bool                   { return false }

type mockRewriter struct{}

func (mockRewriter) Channel() string { return "workbuddy" }
func (mockRewriter) Rewrite(ctx context.Context, body []byte, meta map[string]any) ([]byte, bool, error) {
	return body, false, nil
}

var (
	_ ProtocolBridgePlugin   = (*mockBridge)(nil)
	_ ProtocolTransformer    = mockTransformer{}
	_ ChannelRequestRewriter = mockRewriter{}
	_ StreamEventAdapter     = (*mockStreamAdapter)(nil)
)

// 扩展点 4：UpstreamTransportPlugin + Header/SendBoundary/Egress
type mockTransport struct{ mockPlugin }
type mockHeaderEmu struct{}

func (mockHeaderEmu) ResolveHeaders(ctx context.Context, req *EmulationRequest) (http.Header, error) {
	return http.Header{}, nil
}

type mockBoundary struct{}

func (mockBoundary) Name() string                                              { return "mock-boundary" }
func (mockBoundary) Apply(ctx context.Context, req *UpstreamSendRequest) error { return nil }

type mockEgress struct{}
type mockLease struct{ released bool }

func (mockEgress) Acquire(ctx context.Context, ident EgressIdentity) (EgressLease, error) {
	return &mockLease{}, nil
}
func (l *mockLease) Client() *http.Client { return &http.Client{} }
func (l *mockLease) Release()             { l.released = true }

var (
	_ UpstreamTransportPlugin = (*mockTransport)(nil)
	_ HeaderEmulationProvider = mockHeaderEmu{}
	_ UpstreamSendBoundary    = mockBoundary{}
	_ EgressNetworkProvider   = mockEgress{}
	_ EgressLease             = (*mockLease)(nil)
)

// 扩展点 5：RoutingPolicyPlugin + Filter/Scorer/Classifier
type mockRouting struct{ mockPlugin }
type mockFilter struct{}

func (mockFilter) Name() string { return "mock-filter" }
func (mockFilter) Filter(ctx context.Context, cand *RouteCandidate, env *ProxyRequestEnvelope) bool {
	return true
}

type mockScorer struct{}

func (mockScorer) Name() string { return "mock-scorer" }
func (mockScorer) Score(ctx context.Context, cand *RouteCandidate, env *ProxyRequestEnvelope) float64 {
	return 0
}

type mockClassifier struct{}

func (mockClassifier) Name() string { return "mock-classifier" }
func (mockClassifier) Classify(ctx context.Context, a *AttemptOutcome) CooldownAdvice {
	return CooldownAdvice{Class: ClassUnknown, ShouldFallback: !a.Canceled}
}

var (
	_ RoutingPolicyPlugin     = (*mockRouting)(nil)
	_ RouteCandidateFilter    = mockFilter{}
	_ RouteCandidateScorer    = mockScorer{}
	_ FallbackErrorClassifier = mockClassifier{}
)

// 扩展点 6：ProxyLifecycleHook（mockPlugin 内嵌 HookBase 即满足）
var _ ProxyLifecycleHook = (*mockPlugin)(nil)

// 扩展点 7：OAuthProviderPlugin + 可选能力
type mockOAuth struct{ mockPlugin }

func (m *mockOAuth) VendorKey() string          { return "mock-vendor" }
func (m *mockOAuth) AuthFlowKind() AuthFlowKind { return FlowDeviceCodePoll }
func (m *mockOAuth) DisplayName() string        { return "Mock" }
func (m *mockOAuth) Login(ctx context.Context, rt Runtime) (any, error) {
	return map[string]string{"url": "https://example.com"}, nil
}
func (m *mockOAuth) CompleteLogin(ctx context.Context, rt Runtime, state map[string]any) (any, error) {
	return state, nil
}
func (m *mockOAuth) Refresh(ctx context.Context, rt Runtime, account map[string]any) (map[string]any, error) {
	return account, nil
}
func (m *mockOAuth) FetchModels(ctx context.Context, rt Runtime, account map[string]any) ([]string, error) {
	return nil, nil
}
func (m *mockOAuth) FetchQuota(ctx context.Context, rt Runtime, account map[string]any) ([]QuotaWindow, error) {
	return nil, nil
}
func (m *mockOAuth) SelectDisablePercent(windows []QuotaWindow) float64 { return 0 }

type mockCooldown struct{ mockOAuth }

func (m *mockCooldown) CooldownUntil(ctx context.Context, rt Runtime, account map[string]any) (time.Time, bool) {
	return time.Time{}, false
}
func (m *mockCooldown) ApplyCooldown(ctx context.Context, rt Runtime, account map[string]any, until time.Time) error {
	return nil
}

var (
	_ OAuthProviderPlugin = (*mockOAuth)(nil)
	_ CooldownRecoverable = (*mockCooldown)(nil)
)

// 扩展点 8：SiteQuotaPlugin
type mockSiteQuota struct{ mockPlugin }

func (m *mockSiteQuota) ProviderKey() string { return "mock-quota" }
func (m *mockSiteQuota) SupportsSite(site map[string]any) bool {
	return site["baseUrl"] == "https://open.bigmodel.cn"
}
func (m *mockSiteQuota) QueryQuota(ctx context.Context, rt Runtime, key map[string]any) (any, error) {
	return nil, nil
}
func (m *mockSiteQuota) ParseCached(raw []byte) (any, error) { return nil, nil }

// SiteQuotaPlugin 定义于 sitequota.go
var _ SiteQuotaPlugin = (*mockSiteQuota)(nil)

// 扩展点 9：StorageBackendPlugin + SecretVaultPlugin
type mockStorage struct{ mockPlugin }
type mockBackend struct{}
type mockVault struct{}

func (mockBackend) DB() *sql.DB  { return nil }
func (mockBackend) Name() string { return "mock" }
func (mockBackend) Close() error { return nil }
func (mockVault) Encrypt(ctx context.Context, purpose string, pt []byte) ([]byte, error) {
	return pt, nil
}
func (mockVault) Decrypt(ctx context.Context, purpose string, ct []byte) ([]byte, error) {
	return ct, nil
}

var (
	_ StorageBackendPlugin = (*mockStorage)(nil)
	_ StorageBackend       = mockBackend{}
	_ SecretVault          = mockVault{}
)

// 扩展点 10：BackgroundJobPlugin（mockPlugin 即满足）
var _ BackgroundJobPlugin = (*mockPlugin)(nil)

// 扩展点 11：AdminModulePlugin
type mockAdmin struct{ mockPlugin }

var _ AdminModulePlugin = (*mockAdmin)(nil)

// 扩展点 12：GatewayToolPlugin + TelemetrySinkPlugin
type mockTool struct{ mockPlugin }

func (m *mockTool) ToolName() string    { return "mock_tool" }
func (m *mockTool) Description() string { return "mock" }
func (m *mockTool) InputSchema() []byte { return []byte(`{"type":"object"}`) }
func (m *mockTool) Execute(ctx context.Context, rt Runtime, args json.RawMessage) (ToolResult, error) {
	return ToolResult{Content: "ok"}, nil
}

type mockSink struct{ mockPlugin }

var (
	_ GatewayToolPlugin   = (*mockTool)(nil)
	_ TelemetrySinkPlugin = (*mockSink)(nil)
)

// 行为断言：Plugin.HasCapability / DependsOn
func TestManifestHelpers(t *testing.T) {
	m := PluginManifest{
		ID:           "a",
		Capabilities: []Capability{CapProxyHooks, CapAdminRoutes},
		Dependencies: []PluginDep{{ID: "b"}, {ID: "c", Optional: true}},
	}
	if !m.HasCapability(CapProxyHooks) || m.HasCapability(CapStorageRead) {
		t.Fatal("HasCapability 语义错误")
	}
	if !m.DependsOn("b") || m.DependsOn("z") {
		t.Fatal("DependsOn 语义错误")
	}
}
