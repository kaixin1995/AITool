package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// Options 内核构造参数。
type Options struct {
	Logger *slog.Logger
	// Guard /api 守卫；nil 时用占位守卫（全 401 白名单外）。
	Guard       GuardFunc
	StateStore  PluginStateStore
	OnReloadAll func(context.Context) error
}

// Kernel 微内核核心引擎。
type Kernel struct {
	opts            Options
	logger          *slog.Logger
	registry        *Registry
	bus             *ServiceBus
	events          *EventBus
	scheduler       *JobScheduler
	pipeline        PipelineHolder
	pipelineGen     atomic.Int64
	router          DynamicRouter
	guard           func(http.Handler) http.Handler
	stateStore      PluginStateStore
	persistedMu     sync.RWMutex
	persistedStates map[string]PersistedPluginState
	onReloadAll     func(context.Context) error
	stopOnce        sync.Once
	stopped         atomic.Bool
}

// New 构建内核并装配初始快照。
func New(opts Options) *Kernel {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	if opts.Guard == nil {
		opts.Guard = UnauthenticatedGuard(ApiAuthWhitelist())
	}
	k := &Kernel{
		opts:        opts,
		logger:      opts.Logger,
		registry:    newRegistry(),
		bus:         newServiceBus(),
		events:      newEventBus(opts.Logger),
		scheduler:   newJobScheduler(opts.Logger),
		guard:       opts.Guard,
		stateStore:  opts.StateStore,
		onReloadAll: opts.OnReloadAll,
	}
	if opts.StateStore != nil {
		if loaded, err := opts.StateStore.LoadAll(context.Background()); err != nil {
			k.logger.Warn("kernel: 加载插件持久化状态失败", "error", err)
		} else if loaded != nil {
			k.persistedStates = loaded
		}
	}
	k.rebuildPipelineAndRouter()
	k.scheduler.Start()
	return k
}

// SetOnReloadAll 注册全局热重载回调（用于声明式/外部扩展插件重扫）。
func (k *Kernel) SetOnReloadAll(fn func(context.Context) error) {
	k.persistedMu.Lock()
	defer k.persistedMu.Unlock()
	k.onReloadAll = fn
}

// AttachStateStore 挂载插件状态持久化仓库，并对已注册未激活插件补应用持久化状态。
func (k *Kernel) AttachStateStore(ctx context.Context, store PluginStateStore) error {
	if store == nil {
		return nil
	}
	loaded, err := store.LoadAll(ctx)
	k.persistedMu.Lock()
	k.stateStore = store
	if loaded != nil {
		k.persistedStates = loaded
	}
	k.persistedMu.Unlock()
	if err != nil {
		return err
	}
	for id, ps := range loaded {
		e, ok := k.registry.get(id)
		if !ok {
			continue
		}
		k.registry.mu.Lock()
		if len(ps.ConfigJSON) > 0 {
			e.config = append([]byte(nil), ps.ConfigJSON...)
		}
		if e.state == pluginsdk.StateValidated || e.state == pluginsdk.StateDisabled || e.state == pluginsdk.StateDiscovered {
			if ps.Enabled {
				e.state = pluginsdk.StateValidated
			} else {
				e.state = pluginsdk.StateDisabled
			}
		}
		k.registry.mu.Unlock()
	}
	return nil
}

// ---- 生命周期 ----

// Register 发现并登记插件（优先恢复 PluginStates 持久化启停与配置，否则取 manifest.DefaultEnabled）。
func (k *Kernel) Register(p pluginsdk.Plugin) error {
	m := p.Manifest()
	if err := k.registry.add(p); err != nil {
		return err
	}
	st := pluginsdk.StateDisabled
	if m.DefaultEnabled {
		st = pluginsdk.StateValidated // 默认启用：等待 Activate
	}
	var cfg []byte
	k.persistedMu.RLock()
	ps, hasPersisted := k.persistedStates[m.ID]
	k.persistedMu.RUnlock()
	if hasPersisted {
		if ps.Enabled {
			st = pluginsdk.StateValidated
		} else {
			st = pluginsdk.StateDisabled
		}
		if len(ps.ConfigJSON) > 0 {
			cfg = append([]byte(nil), ps.ConfigJSON...)
		}
	}
	k.registry.setStateAndConfig(m.ID, st, "", cfg)
	return nil
}

// Unregister 停用并从注册表移除插件（用于声明式/外部扩展插件热卸载）。
func (k *Kernel) Unregister(id string) error {
	if _, ok := k.registry.get(id); !ok {
		return nil
	}
	_ = k.Deactivate(id)
	k.registry.remove(id)
	k.rebuildPipelineAndRouter()
	return nil
}

// Activate 激活插件：校验依赖 → Register 收集贡献 → 重建快照/路由 → Start。
// Start 失败回滚贡献，状态置 Disabled。
func (k *Kernel) Activate(ctx context.Context, id string) error {
	e, ok := k.registry.get(id)
	if !ok {
		return fmt.Errorf("kernel: 插件不存在: %s", id)
	}
	if e.state == pluginsdk.StateActive {
		return nil
	}
	if err := k.activeDepsSatisfied(e.manifest); err != nil {
		k.registry.setState(id, pluginsdk.StateDisabled, err.Error())
		return err
	}

	reg := newRegistrar(id, k)
	if err := e.plugin.Register(reg); err != nil {
		k.registry.setState(id, pluginsdk.StateDisabled, err.Error())
		return fmt.Errorf("kernel: 插件 %s Register 失败: %w", id, err)
	}

	// 已激活插件的全局唯一资源（storage/vault）冲突在此暴露
	k.registry.mu.Lock()
	e.contributions = &reg.contribs
	k.registry.setStateInPlace(id, pluginsdk.StateRegistered, "")
	k.registry.mu.Unlock()

	// Start 前挂载事件订阅，保证插件启动期间即可收到事件
	attachEventSubscriptions(k, id)

	rt := &pluginRuntime{kernel: k, pluginID: id, logger: k.logger}
	e.runtime = rt
	if err := e.plugin.Start(ctx, rt); err != nil {
		// Start 失败：摘除贡献（不调用 Stop——插件未启动过，自行负责半初始化清理）
		k.cleanupContributions(id, false)
		k.registry.setState(id, pluginsdk.StateDisabled, err.Error())
		k.rebuildPipelineAndRouter()
		return fmt.Errorf("kernel: 插件 %s Start 失败: %w", id, err)
	}
	k.registry.mu.RLock()
	cfgCopy := append([]byte(nil), e.config...)
	k.registry.mu.RUnlock()
	if len(cfgCopy) > 0 && string(cfgCopy) != "null" {
		if reloadErr := e.plugin.Reload(ctx, cfgCopy); reloadErr != nil {
			k.cleanupContributions(id, true)
			k.registry.setState(id, pluginsdk.StateDisabled, reloadErr.Error())
			k.rebuildPipelineAndRouter()
			return fmt.Errorf("kernel: 插件 %s 应用持久化配置失败: %w", id, reloadErr)
		}
	}
	k.registry.setState(id, pluginsdk.StateActive, "")
	k.rebuildPipelineAndRouter()
	k.logger.Info("kernel: 插件已激活", "id", id, "version", e.manifest.Version)
	return nil
}

// Deactivate 停用插件：Stop → 摘除贡献 → 重建快照/路由。
func (k *Kernel) Deactivate(id string) error {
	e, ok := k.registry.get(id)
	if !ok {
		return fmt.Errorf("kernel: 插件不存在: %s", id)
	}
	if e.state != pluginsdk.StateActive && e.state != pluginsdk.StateRegistered {
		return nil
	}
	k.cleanupContributions(id, true)
	k.registry.setState(id, pluginsdk.StateDisabled, "")
	k.rebuildPipelineAndRouter()
	k.logger.Info("kernel: 插件已停用", "id", id)
	return nil
}

// cleanupContributions 摘除插件全部贡献；callStop 决定是否回调插件 Stop。
func (k *Kernel) cleanupContributions(id string, callStop bool) {
	k.registry.mu.Lock()
	e := k.registry.entries[id]
	var subs []func()
	if e != nil && e.contributions != nil {
		for _, s := range e.contributions.eventSubs {
			subs = append(subs, s.unsubs...)
		}
	}
	k.registry.mu.Unlock()
	for _, u := range subs {
		u()
	}
	k.bus.RemoveByOwner(id)
	k.scheduler.RemoveByPlugin(id)
	if callStop && e != nil && e.plugin != nil {
		stopCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		_ = e.plugin.Stop(stopCtx)
		cancel()
	}
}

// ActivateAll 按拓扑顺序激活全部默认启用/已标记启用的插件。
func (k *Kernel) ActivateAll(ctx context.Context) error {
	order, err := topoSort(k.registry.list())
	if err != nil {
		return err
	}
	for _, id := range order {
		e, _ := k.registry.get(id)
		if e == nil {
			continue
		}
		switch e.state {
		case pluginsdk.StateValidated, pluginsdk.StateDisabled:
			// Validated=默认启用；Disabled 且无持久化状态时也尝试激活默认启用者。
			// 持久化 PluginStates 接入后：Disabled=显式停用不激活。
			if e.state == pluginsdk.StateValidated {
				if err := k.Activate(ctx, id); err != nil {
					k.logger.Error("kernel: 激活插件失败", "id", id, "error", err)
				}
			}
		}
	}
	return nil
}

// Shutdown 优雅停机：逆序 Stop 全部插件 → 停调度器 → 关事件总线。
func (k *Kernel) Shutdown(ctx context.Context) {
	k.stopOnce.Do(func() {
		k.stopped.Store(true)
		ids := k.registry.ids()
		for i := len(ids) - 1; i >= 0; i-- {
			e, ok := k.registry.get(ids[i])
			if !ok || e.state != pluginsdk.StateActive {
				continue
			}
			_ = k.Deactivate(ids[i])
		}
		k.scheduler.Stop()
		k.events.Close()
		k.logger.Info("kernel: 已优雅停机")
	})
}

// ---- 访问器 ----

func (k *Kernel) Pipeline() *CompiledPipeline { return k.pipeline.Load() }
func (k *Kernel) Router() chi.Router          { return k.router.Load() }
func (k *Kernel) Events() *EventBus           { return k.events }
func (k *Kernel) Services() *ServiceBus       { return k.bus }
func (k *Kernel) Scheduler() *JobScheduler    { return k.scheduler }
func (k *Kernel) Logger() *slog.Logger        { return k.logger }
func (k *Kernel) Storage() pluginsdk.StorageBackend {
	for _, id := range k.registry.ids() {
		e, _ := k.registry.get(id)
		if e != nil && e.state == pluginsdk.StateActive && e.contributions != nil && e.contributions.storage != nil {
			return e.contributions.storage
		}
	}
	return nil
}

func (k *Kernel) Vault() pluginsdk.SecretVault {
	for _, id := range k.registry.ids() {
		e, _ := k.registry.get(id)
		if e != nil && e.state == pluginsdk.StateActive && e.contributions != nil && e.contributions.vault != nil {
			return e.contributions.vault
		}
	}
	return nil
}

// RegisterService 控制面/宿主直接注册内核级服务（如元数据缓存）。
func (k *Kernel) RegisterService(name string, svc any, owner string) error {
	return k.bus.Provide(name, svc, owner)
}

// PublishEvent 转发事件发布。
func (k *Kernel) PublishEvent(topic string, payload any) { k.events.Publish(topic, payload) }

// ---- 控制面（/api/admin/plugins/*） ----

func (k *Kernel) controlPlaneRouter() http.Handler {
	r := chi.NewRouter()
	r.Get("/", k.handlePluginList)
	r.Post("/reload", k.handleReloadAll)
	r.Post("/{id}/enable", func(w http.ResponseWriter, req *http.Request) { k.handleAction(w, req, actEnable) })
	r.Post("/{id}/disable", func(w http.ResponseWriter, req *http.Request) { k.handleAction(w, req, actDisable) })
	r.Post("/{id}/reload", func(w http.ResponseWriter, req *http.Request) { k.handleAction(w, req, actReload) })
	r.Get("/{id}/config", k.handleGetConfig)
	r.Put("/{id}/config", k.handleSetConfig)
	return r
}

type cpAction int

const (
	actEnable cpAction = iota
	actDisable
	actReload
)

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func extractExtensionPoints(c *contributions) []string {
	if c == nil {
		return nil
	}
	var pts []string
	if len(c.hooks) > 0 {
		pts = append(pts, "hooks")
	}
	if len(c.filters) > 0 {
		pts = append(pts, "routeFilters")
	}
	if len(c.scorers) > 0 {
		pts = append(pts, "routeScorers")
	}
	if len(c.classifiers) > 0 {
		pts = append(pts, "fallbackClassifiers")
	}
	if len(c.transformers) > 0 {
		pts = append(pts, "protocolTransformers")
	}
	if len(c.rewriters) > 0 {
		pts = append(pts, "requestRewriters")
	}
	if len(c.inboundMounts) > 0 {
		pts = append(pts, "inboundRoutes")
	}
	if len(c.adminMounts) > 0 {
		pts = append(pts, "adminRoutes")
	}
	if len(c.tools) > 0 {
		pts = append(pts, "tools")
	}
	if len(c.telemetrySinks) > 0 {
		pts = append(pts, "telemetrySinks")
	}
	if len(c.quotaProviders) > 0 {
		pts = append(pts, "siteQuotaProviders")
	}
	if len(c.oauthProviders) > 0 {
		pts = append(pts, "oauthProviders")
	}
	if c.storage != nil {
		pts = append(pts, "storage")
	}
	if c.vault != nil {
		pts = append(pts, "vault")
	}
	if len(c.services) > 0 {
		pts = append(pts, "services")
	}
	if len(c.eventSubs) > 0 {
		pts = append(pts, "eventSubscriptions")
	}
	if len(c.jobs) > 0 {
		pts = append(pts, "scheduledJobs")
	}
	return pts
}

func (k *Kernel) persistState(ctx context.Context, id string, enabled bool) {
	k.persistedMu.RLock()
	store := k.stateStore
	k.persistedMu.RUnlock()
	var cfgCopy []byte
	k.registry.mu.RLock()
	if e, ok := k.registry.entries[id]; ok && len(e.config) > 0 {
		cfgCopy = append([]byte(nil), e.config...)
	}
	k.registry.mu.RUnlock()

	k.persistedMu.Lock()
	if k.persistedStates == nil {
		k.persistedStates = make(map[string]PersistedPluginState)
	}
	k.persistedStates[id] = PersistedPluginState{ID: id, Enabled: enabled, ConfigJSON: cfgCopy}
	k.persistedMu.Unlock()

	if store != nil {
		if err := store.Save(ctx, id, enabled, json.RawMessage(cfgCopy)); err != nil {
			k.logger.Warn("kernel: 持久化插件状态失败", "id", id, "error", err)
		}
	}
}

func (k *Kernel) handlePluginList(w http.ResponseWriter, r *http.Request) {
	entries := k.registry.list()
	dependentsMap := make(map[string][]string)
	for _, e := range entries {
		for _, d := range e.manifest.Dependencies {
			dependentsMap[d.ID] = append(dependentsMap[d.ID], e.manifest.ID)
		}
	}
	infos := make([]pluginsdk.PluginInfo, 0, len(entries))
	k.registry.mu.RLock()
	for _, e := range entries {
		deps := make([]string, 0, len(e.manifest.Dependencies))
		for _, d := range e.manifest.Dependencies {
			deps = append(deps, d.ID)
		}
		src := e.manifest.Source
		if src == "" {
			src = "builtin"
		}
		var cfgCopy json.RawMessage
		if len(e.config) > 0 {
			cfgCopy = append([]byte(nil), e.config...)
		}
		infos = append(infos, pluginsdk.PluginInfo{
			ID: e.manifest.ID, Name: e.manifest.Name, Version: e.manifest.Version,
			Category: e.manifest.Category, Source: src, State: e.state,
			Capabilities: e.manifest.Capabilities, Dependencies: deps,
			Dependents:      append([]string(nil), dependentsMap[e.manifest.ID]...),
			ExtensionPoints: extractExtensionPoints(e.contributions),
			DefaultEnabled:  e.manifest.DefaultEnabled,
			Config:          cfgCopy,
			Error:           e.lastError,
		})
	}
	k.registry.mu.RUnlock()
	writeJSON(w, http.StatusOK, apiResponse{Success: true, Data: infos, Message: "", ErrorCode: ""})
}

func (k *Kernel) handleReloadAll(w http.ResponseWriter, r *http.Request) {
	var firstErr error
	for _, e := range k.registry.list() {
		k.registry.mu.RLock()
		active := e.state == pluginsdk.StateActive
		cfgCopy := append([]byte(nil), e.config...)
		k.registry.mu.RUnlock()
		if active {
			if err := e.plugin.Reload(r.Context(), cfgCopy); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	k.persistedMu.RLock()
	cb := k.onReloadAll
	k.persistedMu.RUnlock()
	if cb != nil {
		if err := cb(r.Context()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	k.rebuildPipelineAndRouter()
	if firstErr != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Success: false, Message: firstErr.Error(), ErrorCode: "plugin_reload_failed"})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{Success: true, Message: "ok", ErrorCode: ""})
}

func (k *Kernel) handleAction(w http.ResponseWriter, r *http.Request, act cpAction) {
	id := chi.URLParam(r, "id")
	var err error
	switch act {
	case actEnable:
		err = k.Activate(r.Context(), id)
		if err == nil {
			k.persistState(r.Context(), id, true)
		}
	case actDisable:
		err = k.Deactivate(id)
		if err == nil {
			k.persistState(r.Context(), id, false)
		}
	case actReload:
		e, ok := k.registry.get(id)
		k.registry.mu.RLock()
		active := ok && e.state == pluginsdk.StateActive
		var cfgCopy []byte
		if ok {
			cfgCopy = append([]byte(nil), e.config...)
		}
		k.registry.mu.RUnlock()
		if !active {
			writeJSON(w, http.StatusNotFound, apiResponse{Success: false, Message: "插件不存在或未激活", ErrorCode: "plugin_not_active"})
			return
		}
		err = e.plugin.Reload(r.Context(), cfgCopy)
	}
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Success: false, Message: err.Error(), ErrorCode: "plugin_action_failed"})
		return
	}
	writeJSON(w, http.StatusOK, apiResponse{Success: true, Message: "ok", ErrorCode: ""})
}

func (k *Kernel) handleGetConfig(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	e, ok := k.registry.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, apiResponse{Success: false, Message: "插件不存在", ErrorCode: "plugin_not_found"})
		return
	}
	k.registry.mu.RLock()
	var cfg json.RawMessage
	if len(e.config) > 0 {
		cfg = append([]byte(nil), e.config...)
	} else {
		cfg = json.RawMessage("null")
	}
	k.registry.mu.RUnlock()
	writeJSON(w, http.StatusOK, apiResponse{Success: true, Data: cfg, Message: "", ErrorCode: ""})
}

func (k *Kernel) handleSetConfig(w http.ResponseWriter, r *http.Request) {
	id := chi.URLParam(r, "id")
	e, ok := k.registry.get(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, apiResponse{Success: false, Message: "插件不存在", ErrorCode: "plugin_not_found"})
		return
	}
	body, err := readAllLimited(r, 1<<20)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, apiResponse{Success: false, Message: "读取配置失败", ErrorCode: "invalid_body"})
		return
	}
	if !json.Valid(body) {
		writeJSON(w, http.StatusBadRequest, apiResponse{Success: false, Message: "配置不是合法 JSON", ErrorCode: "invalid_body"})
		return
	}
	k.registry.mu.Lock()
	e.config = append([]byte(nil), body...)
	active := e.state == pluginsdk.StateActive
	k.registry.mu.Unlock()
	if active {
		if err := e.plugin.Reload(r.Context(), body); err != nil {
			writeJSON(w, http.StatusBadRequest, apiResponse{Success: false, Message: err.Error(), ErrorCode: "plugin_reload_failed"})
			return
		}
	}
	k.persistState(r.Context(), id, active)
	writeJSON(w, http.StatusOK, apiResponse{Success: true, Message: "ok", ErrorCode: ""})
}

func readAllLimited(r *http.Request, max int64) ([]byte, error) {
	defer func() { _ = r.Body.Close() }()
	return safeReadAll(r.Body, max)
}

// ---- 统一响应信封（对齐 .NET 四键 ApiResponse<T>；G1.1 迁入 internal/domain） ----

type apiResponse struct {
	Success   bool   `json:"success"`
	Data      any    `json:"data"`
	Message   string `json:"message"`
	ErrorCode string `json:"errorCode"`
}

// ---- 时间小工具 ----

func nowUTC() time.Time { return time.Now().UTC() }
func nowPtr() *time.Time {
	t := time.Now()
	return &t
}
