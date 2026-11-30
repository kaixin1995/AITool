package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// safeReadAll 有限读取。
func safeReadAll(r io.Reader, max int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, max+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > max {
		return nil, fmt.Errorf("payload exceeds %d bytes", max)
	}
	return data, nil
}

// pluginRuntime Runtime 门面的插件作用域实现。
type pluginRuntime struct {
	kernel   *Kernel
	pluginID string
	logger   *slog.Logger
}

func (p *pluginRuntime) Logger() *slog.Logger { return p.logger }

func (p *pluginRuntime) PluginConfig() json.RawMessage {
	e, ok := p.kernel.registry.get(p.pluginID)
	if !ok {
		return nil
	}
	return e.config
}

func (p *pluginRuntime) PublishEvent(topic string, payload any) {
	p.kernel.events.Publish(topic, payload)
}

func (p *pluginRuntime) SubscribeEvent(topics []string, handler pluginsdk.EventHandler) func() {
	return p.kernel.events.Subscribe(topics, handler)
}

func (p *pluginRuntime) Service(name string) (any, bool) { return p.kernel.bus.Resolve(name) }

func (p *pluginRuntime) ScheduleJob(spec pluginsdk.JobSpec) error {
	return p.kernel.scheduler.Add(p.pluginID, spec)
}

func (p *pluginRuntime) Storage() pluginsdk.StorageBackend  { return p.kernel.Storage() }
func (p *pluginRuntime) Vault() pluginsdk.SecretVault       { return p.kernel.Vault() }

// ---- Registrar 实现：Register 期间收集贡献 ----

type registrar struct {
	id        string
	kernel    *Kernel
	contribs  contributions
}

func newRegistrar(id string, k *Kernel) *registrar {
	return &registrar{id: id, kernel: k}
}

func (r *registrar) PluginID() string { return r.id }

func (r *registrar) AddHook(priority int, hook pluginsdk.ProxyLifecycleHook) {
	if hook == nil {
		return
	}
	r.contribs.hooks = append(r.contribs.hooks, prioritizedHook{priority: priority, hook: hook})
}

func (r *registrar) AddRouteFilter(f pluginsdk.RouteCandidateFilter) {
	if f != nil {
		r.contribs.filters = append(r.contribs.filters, f)
	}
}

func (r *registrar) AddRouteScorer(s pluginsdk.RouteCandidateScorer) {
	if s != nil {
		r.contribs.scorers = append(r.contribs.scorers, s)
	}
}

func (r *registrar) AddErrorClassifier(c pluginsdk.FallbackErrorClassifier) {
	if c != nil {
		r.contribs.classifiers = append(r.contribs.classifiers, c)
	}
}

func (r *registrar) AddTransformer(t pluginsdk.ProtocolTransformer) {
	if t != nil {
		r.contribs.transformers = append(r.contribs.transformers, t)
	}
}

func (r *registrar) AddChannelRewriter(w pluginsdk.ChannelRequestRewriter) {
	if w != nil {
		r.contribs.rewriters = append(r.contribs.rewriters, w)
	}
}

func (r *registrar) MountInbound(m pluginsdk.RouteMount) {
	if m.Mount != nil {
		r.contribs.inboundMounts = append(r.contribs.inboundMounts, m)
	}
}

func (r *registrar) MountAdmin(m pluginsdk.RouteMount) {
	if m.Mount != nil {
		r.contribs.adminMounts = append(r.contribs.adminMounts, m)
	}
}

func (r *registrar) AddGatewayTool(t pluginsdk.GatewayToolPlugin) {
	if t != nil {
		r.contribs.tools = append(r.contribs.tools, t)
	}
}

func (r *registrar) AddTelemetrySink(s pluginsdk.TelemetrySinkPlugin) {
	if s != nil {
		r.contribs.telemetrySinks = append(r.contribs.telemetrySinks, s)
	}
}

func (r *registrar) AddOAuthProvider(p pluginsdk.OAuthProviderPlugin) {
	if p != nil {
		r.contribs.oauthProviders = append(r.contribs.oauthProviders, p)
	}
}

func (r *registrar) AddSiteQuotaProvider(p pluginsdk.SiteQuotaPlugin) {
	if p != nil {
		r.contribs.quotaProviders = append(r.contribs.quotaProviders, p)
	}
}

func (r *registrar) ProvideStorage(b pluginsdk.StorageBackend) error {
	for _, id := range r.kernel.registry.ids() {
		e, _ := r.kernel.registry.get(id)
		if e != nil && e.contributions != nil && e.contributions.storage != nil {
			return fmt.Errorf("kernel: 存储后端已由插件 %s 提供", id)
		}
	}
	r.contribs.storage = b
	return nil
}

func (r *registrar) ProvideVault(v pluginsdk.SecretVault) error {
	for _, id := range r.kernel.registry.ids() {
		e, _ := r.kernel.registry.get(id)
		if e != nil && e.contributions != nil && e.contributions.vault != nil {
			return fmt.Errorf("kernel: 密钥库已由插件 %s 提供", id)
		}
	}
	r.contribs.vault = v
	return nil
}

func (r *registrar) ProvideService(name string, svc any) error {
	return r.kernel.bus.Provide(name, svc, r.id)
}

func (r *registrar) SubscribeEvent(topics []string, handler pluginsdk.EventHandler) {
	if len(topics) == 0 || handler == nil {
		return
	}
	r.contribs.eventSubs = append(r.contribs.eventSubs, &eventSubscription{topics: topics, handler: handler})
}

var _ pluginsdk.Registrar = (*registrar)(nil)

// Activate 补齐：事件订阅在贡献收集后立即生效（Start 前登记的订阅于激活时挂载）。
// 注意：订阅的挂载动作在 Activate 中执行（Start 之前），保证插件 Start 期间即可收到事件。
func attachEventSubscriptions(k *Kernel, id string) {
	e, ok := k.registry.get(id)
	if !ok || e.contributions == nil {
		return
	}
	for _, sub := range e.contributions.eventSubs {
		if len(sub.unsubs) == 0 {
			unsub := k.events.Subscribe(sub.topics, func(ctx context.Context, evt pluginsdk.Event) error {
				return SafeCall(ctx, k.logger, id+"/event:"+evt.Topic, 10*time.Second, func(ctx context.Context) error {
					return sub.handler(ctx, evt)
				})
			})
			sub.unsubs = append(sub.unsubs, unsub)
		}
	}
}
