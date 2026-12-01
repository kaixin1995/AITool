package kernel

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"bytes"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

// ---- 测试用 mock 插件 ----

type testPlugin struct {
	id         string
	enabled    bool
	deps       []pluginsdk.PluginDep
	onRegister func(r pluginsdk.Registrar)
	started    atomic.Bool
	stopped    atomic.Bool
	reloaded   atomic.Int32
	startHook  func() error // Start 前回调（可注入失败）
}

func (p *testPlugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID: p.id, Name: p.id, Version: "0.1.0", Category: pluginsdk.CategoryFoundation,
		Dependencies: p.deps, DefaultEnabled: p.enabled,
	}
}
func (p *testPlugin) Register(r pluginsdk.Registrar) error {
	if p.onRegister != nil {
		p.onRegister(r)
	}
	return nil
}
func (p *testPlugin) Start(ctx context.Context, rt pluginsdk.Runtime) error {
	if p.startHook != nil {
		if err := p.startHook(); err != nil {
			return err
		}
	}
	p.started.Store(true)
	return nil
}
func (p *testPlugin) Reload(ctx context.Context, cfg json.RawMessage) error {
	p.reloaded.Add(1)
	return nil
}
func (p *testPlugin) Stop(ctx context.Context) error {
	p.stopped.Store(true)
	return nil
}

type flagHook struct {
	pluginsdk.HookBase
	name  string
	calls atomic.Int32
}

func (h *flagHook) Name() string { return h.name }
func (h *flagHook) OnRequestReceived(ctx context.Context, hc *pluginsdk.HookContext) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	h.calls.Add(1)
	return pluginsdk.DecisionContinue, nil
}

func newTestKernel(t *testing.T) *Kernel {
	t.Helper()
	k := New(Options{Logger: discardLogger(), Guard: PassthroughGuard()})
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	return k
}

// ---- DAG ----

func TestTopoSortOrdersDependenciesFirst(t *testing.T) {
	entries := []*pluginEntry{
		{manifest: pluginsdk.PluginManifest{ID: "app", Dependencies: []pluginsdk.PluginDep{{ID: "storage"}}}},
		{manifest: pluginsdk.PluginManifest{ID: "storage"}},
		{manifest: pluginsdk.PluginManifest{ID: "oauth", Dependencies: []pluginsdk.PluginDep{{ID: "storage"}, {ID: "app"}}}},
	}
	order, err := topoSort(entries)
	if err != nil {
		t.Fatalf("topoSort: %v", err)
	}
	pos := map[string]int{}
	for i, id := range order {
		pos[id] = i
	}
	if !(pos["storage"] < pos["app"] && pos["app"] < pos["oauth"]) {
		t.Fatalf("拓扑顺序错误: %v", order)
	}
}

func TestTopoSortRejectsCycle(t *testing.T) {
	entries := []*pluginEntry{
		{manifest: pluginsdk.PluginManifest{ID: "a", Dependencies: []pluginsdk.PluginDep{{ID: "b"}}}},
		{manifest: pluginsdk.PluginManifest{ID: "b", Dependencies: []pluginsdk.PluginDep{{ID: "a"}}}},
	}
	if _, err := topoSort(entries); err == nil {
		t.Fatal("循环依赖未被拒绝")
	}
}

func TestTopoSortMissingRequiredDep(t *testing.T) {
	entries := []*pluginEntry{
		{manifest: pluginsdk.PluginManifest{ID: "a", Dependencies: []pluginsdk.PluginDep{{ID: "ghost"}}}},
	}
	if _, err := topoSort(entries); err == nil {
		t.Fatal("必选依赖缺失未被拒绝")
	}
}

// ---- 激活/停用与热路径快照 ----

func TestActivateDeactivateUpdatesPipelineSnapshot(t *testing.T) {
	k := newTestKernel(t)
	hook := &flagHook{name: "h1"}
	p := &testPlugin{id: "p1", enabled: true, onRegister: func(r pluginsdk.Registrar) {
		r.AddHook(10, hook)
	}}
	if err := k.Register(p); err != nil {
		t.Fatal(err)
	}
	if len(k.Pipeline().Hooks) != 0 {
		t.Fatal("未激活插件不应进入快照")
	}
	ctx := context.Background()
	if err := k.Activate(ctx, "p1"); err != nil {
		t.Fatal(err)
	}
	if !p.started.Load() {
		t.Fatal("Start 未被调用")
	}
	if len(k.Pipeline().Hooks) != 1 {
		t.Fatalf("激活后钩子应进入快照, got %d", len(k.Pipeline().Hooks))
	}
	// 禁用：热路径立即摘除 + Stop 被调
	if err := k.Deactivate("p1"); err != nil {
		t.Fatal(err)
	}
	if !p.stopped.Load() {
		t.Fatal("Deactivate 未调用 Stop")
	}
	if len(k.Pipeline().Hooks) != 0 {
		t.Fatalf("停用后钩子应从快照摘除, got %d", len(k.Pipeline().Hooks))
	}
}

func TestActivateStartFailureRollsBack(t *testing.T) {
	k := newTestKernel(t)
	p := &testPlugin{id: "bad", enabled: true, startHook: func() error { return fmt.Errorf("boom") }}
	_ = k.Register(p)
	if err := k.Activate(context.Background(), "bad"); err == nil {
		t.Fatal("Start 失败应返回错误")
	}
	e, _ := k.registry.get("bad")
	if e.state != pluginsdk.StateDisabled {
		t.Fatalf("失败后状态应为 disabled, got %s", e.state)
	}
	if len(k.Pipeline().Hooks) != 0 {
		t.Fatal("失败插件贡献未回滚")
	}
	if p.stopped.Load() {
		t.Fatal("Start 失败不应调用 Stop（未启动过）")
	}
}

func TestDependencyMustBeActive(t *testing.T) {
	k := newTestKernel(t)
	child := &testPlugin{id: "child", enabled: true, deps: []pluginsdk.PluginDep{{ID: "parent"}}}
	parent := &testPlugin{id: "parent", enabled: true}
	_ = k.Register(parent)
	_ = k.Register(child)
	if err := k.Activate(context.Background(), "child"); err == nil {
		t.Fatal("依赖未激活时应拒绝激活")
	}
	if err := k.Activate(context.Background(), "parent"); err != nil {
		t.Fatal(err)
	}
	if err := k.Activate(context.Background(), "child"); err != nil {
		t.Fatalf("依赖激活后应成功: %v", err)
	}
}

func TestActivateAllTopological(t *testing.T) {
	k := newTestKernel(t)
	var mu sync.Mutex
	var order []string
	mk := func(id string, deps []pluginsdk.PluginDep) *testPlugin {
		return &testPlugin{id: id, enabled: true, deps: deps, onRegister: nil, startHook: func() error {
			mu.Lock()
			order = append(order, id)
			mu.Unlock()
			return nil
		}}
	}
	_ = k.Register(mk("core", nil))
	_ = k.Register(mk("mid", []pluginsdk.PluginDep{{ID: "core"}}))
	_ = k.Register(mk("top", []pluginsdk.PluginDep{{ID: "mid"}}))
	if err := k.ActivateAll(context.Background()); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if !(order[0] == "core" && order[1] == "mid" && order[2] == "top") {
		t.Fatalf("激活顺序不符合拓扑序: %v", order)
	}
}

// ---- ServiceBus ----

func TestServiceBusProvideResolveRemove(t *testing.T) {
	b := newServiceBus()
	if err := b.Provide("cache", 42, "p1"); err != nil {
		t.Fatal(err)
	}
	if err := b.Provide("cache", 43, "p2"); err == nil {
		t.Fatal("重复注册应报错")
	}
	v, ok := b.Resolve("cache")
	if !ok || v != 42 {
		t.Fatalf("Resolve: %v %v", v, ok)
	}
	b.RemoveByOwner("p1")
	if _, ok := b.Resolve("cache"); ok {
		t.Fatal("RemoveByOwner 未摘除")
	}
}

// ---- EventBus ----

func TestEventBusDeliverAndUnsubscribe(t *testing.T) {
	b := newEventBus(discardLogger())
	var got atomic.Int32
	unsub := b.Subscribe([]string{"t1"}, func(ctx context.Context, evt pluginsdk.Event) error {
		got.Add(1)
		return nil
	})
	b.Publish("t1", "x")
	b.Publish("t2", "y")
	waitFor(t, func() bool { return got.Load() == 1 })
	unsub()
	unsub() // 幂等
	b.Publish("t1", "z")
	time.Sleep(20 * time.Millisecond)
	if got.Load() != 1 {
		t.Fatalf("退订后仍收到事件: %d", got.Load())
	}
	b.Close()
}

func TestEventBusSlowConsumerDropsWithoutBlocking(t *testing.T) {
	b := newEventBus(discardLogger())
	block := make(chan struct{})
	release := make(chan struct{})
	b.Subscribe([]string{"slow"}, func(ctx context.Context, evt pluginsdk.Event) error {
		<-block
		return nil
	})
	for i := 0; i < eventQueueSize+50; i++ {
		b.Publish("slow", i) // 队列满必须丢弃而非阻塞
	}
	close(release)
	close(block)
	b.Close()
	if b.Dropped() == 0 {
		t.Fatal("溢出事件应被丢弃并计数")
	}
}

// ---- JobScheduler ----

func TestSchedulerIntervalJobAndPluginRemoval(t *testing.T) {
	k := newTestKernel(t)
	var runs atomic.Int32
	p := &testPlugin{id: "jobby", enabled: true, onRegister: nil}
	_ = k.Register(p)
	if err := k.Activate(context.Background(), "jobby"); err != nil {
		t.Fatal(err)
	}
	rt := &pluginRuntime{kernel: k, pluginID: "jobby", logger: k.logger}
	if err := rt.ScheduleJob(pluginsdk.JobSpec{
		ID: "tick", Kind: pluginsdk.JobInterval, Interval: 10 * time.Millisecond,
		Run: func(ctx context.Context) error { runs.Add(1); return nil },
	}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return runs.Load() >= 3 })
	k.scheduler.RemoveByPlugin("jobby")
	n := runs.Load()
	time.Sleep(50 * time.Millisecond)
	if runs.Load() != n {
		t.Fatalf("摘除后任务仍在运行: %d → %d", n, runs.Load())
	}
}

func TestSchedulerDuplicateJobRejected(t *testing.T) {
	s := newJobScheduler(discardLogger())
	t.Cleanup(s.Stop)
	spec := pluginsdk.JobSpec{ID: "x", Kind: pluginsdk.JobInterval, Interval: time.Second, Run: func(ctx context.Context) error { return nil }}
	if err := s.Add("p", spec); err != nil {
		t.Fatal(err)
	}
	if err := s.Add("p", spec); err == nil {
		t.Fatal("重复任务应报错")
	}
	if err := s.Add("p", pluginsdk.JobSpec{ID: "y", Kind: pluginsdk.JobCron, CronSpec: "bad cron", Run: func(ctx context.Context) error { return nil }}); err == nil {
		t.Fatal("非法 cron 应报错")
	}
	if err := s.Add("p", pluginsdk.JobSpec{ID: "z", Kind: pluginsdk.JobInterval, Interval: time.Millisecond, Run: func(ctx context.Context) error { return nil }}); err == nil {
		t.Fatal("低于下限间隔应报错")
	}
}

func TestSchedulerCronAndTriggerAndStatus(t *testing.T) {
	s := newJobScheduler(discardLogger())
	t.Cleanup(s.Stop)
	s.Start()
	var runs atomic.Int32
	if err := s.Add("p", pluginsdk.JobSpec{ID: "c", Kind: pluginsdk.JobCron, CronSpec: "0 3 * * *", Run: func(ctx context.Context) error {
		runs.Add(1)
		return nil
	}}); err != nil {
		t.Fatal(err)
	}
	if err := s.Trigger("p", "c"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, func() bool { return runs.Load() == 1 })
	list := s.StatusList()
	if len(list) != 1 || list[0].RunCount != 1 {
		t.Fatalf("状态观测异常: %+v", list)
	}
}

// ---- panic 隔离 ----

func TestSafeCallRecoversPanicAndTimesOut(t *testing.T) {
	err := SafeCall(context.Background(), discardLogger(), "panicky", time.Second, func(ctx context.Context) error {
		panic("kaboom")
	})
	if err == nil {
		t.Fatal("panic 未转为错误")
	}
	start := time.Now()
	_ = SafeCall(context.Background(), discardLogger(), "hang", 50*time.Millisecond, func(ctx context.Context) error {
		time.Sleep(2 * time.Second)
		return nil
	})
	if time.Since(start) > time.Second {
		t.Fatal("超时未生效")
	}
}

// ---- 动态路由 ----

func TestRouterRebuildAddsRemovesAdminMounts(t *testing.T) {
	k := newTestKernel(t)
	var hits atomic.Int32
	on := &testPlugin{id: "mod", enabled: true, onRegister: func(r pluginsdk.Registrar) {
		r.MountAdmin(pluginsdk.RouteMount{Pattern: "/api/admin/mod", Mount: func(r chi.Router) {
			r.Get("/ping", func(w http.ResponseWriter, req *http.Request) { hits.Add(1); w.WriteHeader(200) })
		}})
	}}
	_ = k.Register(on)
	if err := k.Activate(context.Background(), "mod"); err != nil {
		t.Fatal(err)
	}

	// 内核测试用透传守卫：激活后端点可达 200（401 语义由 web 层 parity 测试锁定）
	rec := httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/mod/ping", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("激活后端点应 200（透传守卫）, got %d", rec.Code)
	}
	if hits.Load() != 1 {
		t.Fatal("端点未被真正执行")
	}

	// 停用插件 → 路由整体消失（404 而非 200）
	if err := k.Deactivate("mod"); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/mod/ping", nil))
	if rec.Code != http.StatusNotFound {
		t.Fatalf("停用后路由应 404, got %d", rec.Code)
	}

	// /health 始终可用
	rec = httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("/health 应 200, got %d", rec.Code)
	}
}

// ---- 控制面 ----

func TestControlPlaneEnableDisableReloadConfig(t *testing.T) {
	k := newTestKernel(t)
	p := &testPlugin{id: "ctl", enabled: true}
	_ = k.Register(p)

	// list（透传守卫下经完整路由可达；401 语义在 parity 层用默认守卫锁定）
	rec := httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/plugins/", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("透传守卫下控制面应 200, got %d", rec.Code)
	}
	// 直接经控制面 router 测试
	rec = httptest.NewRecorder()
	k.controlPlaneRouter().ServeHTTP(rec, httptest.NewRequest("GET", "/", nil))
	var list struct {
		Success bool `json:"success"`
	}
	_ = json.Unmarshal(rec.Body.Bytes(), &list)
	if !list.Success {
		t.Fatal("list 应 success")
	}
	// enable
	rec = httptest.NewRecorder()
	k.controlPlaneRouter().ServeHTTP(rec, httptest.NewRequest("POST", "/ctl/enable", nil))
	if !p.started.Load() {
		t.Fatal("enable 未启动插件")
	}
	// config 写读 + reload
	rec = httptest.NewRecorder()
	req := httptest.NewRequest("PUT", "/ctl/config", nil)
	req.Body = ioNopCloser([]byte(`{"k":1}`))
	k.controlPlaneRouter().ServeHTTP(rec, req)
	if p.reloaded.Load() != 1 {
		t.Fatal("配置写入应触发 Reload")
	}
	rec = httptest.NewRecorder()
	k.controlPlaneRouter().ServeHTTP(rec, httptest.NewRequest("GET", "/ctl/config", nil))
	if rec.Code != 200 {
		t.Fatalf("get-config: %d", rec.Code)
	}
	// disable
	rec = httptest.NewRecorder()
	k.controlPlaneRouter().ServeHTTP(rec, httptest.NewRequest("POST", "/ctl/disable", nil))
	if !p.stopped.Load() {
		t.Fatal("disable 未停止插件")
	}
}

// ---- 并发压测：快照热切换 vs 读（-race 验证） ----

func TestConcurrentPipelineSwapAndRead(t *testing.T) {
	k := newTestKernel(t)
	p := &testPlugin{id: "flap", enabled: true, onRegister: func(r pluginsdk.Registrar) {
		r.AddHook(1, &flagHook{name: "flap-hook"})
	}}
	_ = k.Register(p)
	ctx := context.Background()
	_ = k.Activate(ctx, "flap")

	stop := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
					_ = k.Pipeline() // 热路径读
				}
			}
		}()
	}
	for i := 0; i < 20; i++ {
		if i%2 == 0 {
			_ = k.Deactivate("flap")
		} else {
			_ = k.Activate(ctx, "flap")
		}
	}
	close(stop)
	wg.Wait()
	_ = k.Deactivate("flap")
}

// ---- 工具 ----

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(2 * time.Millisecond)
	}
	t.Fatal("waitFor 超时")
}

type nopCloser struct{ io.Reader }

func (n *nopCloser) Close() error { return nil }

func ioNopCloser(b []byte) *nopCloser { return &nopCloser{Reader: newBytesReader(b)} }

func discardLogger() *slog.Logger { return slog.New(discardHandler{}) }

type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }

func newBytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// 默认占位守卫语义（对齐 .NET：未认证 /api/admin/* 一律 401，先于 404；
// 未知管理路径也不得绕过守卫）。
func TestDefaultStubGuardBlocksAdminNamespace(t *testing.T) {
	k := New(Options{Logger: discardLogger()}) // 默认守卫
	t.Cleanup(func() { k.Shutdown(context.Background()) })
	rec := httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/plugins", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("默认守卫应 401, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/ghost/unknown", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("未知管理路径也应 401（守卫先于 404）, got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	k.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/health", nil))
	if rec.Code != 200 {
		t.Fatalf("/health 应 200, got %d", rec.Code)
	}
}

type memStateStore struct {
	mu    sync.Mutex
	items map[string]PersistedPluginState
}

func (m *memStateStore) LoadAll(context.Context) (map[string]PersistedPluginState, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make(map[string]PersistedPluginState, len(m.items))
	for k, v := range m.items {
		out[k] = v
	}
	return out, nil
}

func (m *memStateStore) Save(_ context.Context, id string, enabled bool, cfg json.RawMessage) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.items == nil {
		m.items = make(map[string]PersistedPluginState)
	}
	m.items[id] = PersistedPluginState{ID: id, Enabled: enabled, ConfigJSON: append([]byte(nil), cfg...)}
	return nil
}

func TestKernelPersistenceReloadMetadataAndHotToggle(t *testing.T) {
	ctx := context.Background()
	store := &memStateStore{}
	var reloadAllCalls atomic.Int32

	makeKernel := func() (*Kernel, *testPlugin, *testPlugin) {
		k := New(Options{
			Logger:      discardLogger(),
			Guard:       PassthroughGuard(),
			StateStore:  store,
			OnReloadAll: func(context.Context) error { reloadAllCalls.Add(1); return nil },
		})
		base := &testPlugin{
			id:      "ext.base",
			enabled: true,
			onRegister: func(r pluginsdk.Registrar) {
				r.AddHook(10, &flagHook{name: "base.hook"})
				r.MountAdmin(pluginsdk.RouteMount{
					Pattern: "/api/admin/ext-base",
					Mount: func(ar chi.Router) {
						ar.Get("/ping", func(w http.ResponseWriter, req *http.Request) {
							_, _ = w.Write([]byte("pong"))
						})
					},
				})
			},
		}
		dep := &testPlugin{
			id:      "ext.child",
			enabled: true,
			deps:    []pluginsdk.PluginDep{{ID: "ext.base"}},
		}
		if err := k.Register(base); err != nil {
			t.Fatalf("Register base: %v", err)
		}
		if err := k.Register(dep); err != nil {
			t.Fatalf("Register dep: %v", err)
		}
		if err := k.ActivateAll(ctx); err != nil {
			t.Fatalf("ActivateAll: %v", err)
		}
		return k, base, dep
	}

	k1, base1, _ := makeKernel()
	defer k1.Shutdown(ctx)

	// Verify ExtensionPoints + Dependents + Source in GET /api/admin/plugins
	rec := httptest.NewRecorder()
	k1.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/plugins", nil))
	if rec.Code != 200 {
		t.Fatalf("GET /api/admin/plugins code=%d", rec.Code)
	}
	var listResp struct {
		Success bool                   `json:"success"`
		Data    []pluginsdk.PluginInfo `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("decode plugins list: %v", err)
	}
	var baseInfo *pluginsdk.PluginInfo
	for i := range listResp.Data {
		if listResp.Data[i].ID == "ext.base" {
			baseInfo = &listResp.Data[i]
		}
	}
	if baseInfo == nil || baseInfo.Source != "builtin" || len(baseInfo.Dependents) != 1 || baseInfo.Dependents[0] != "ext.child" {
		t.Fatalf("unexpected baseInfo: %+v", baseInfo)
	}
	if len(baseInfo.ExtensionPoints) < 2 {
		t.Fatalf("expected extensionPoints (hooks + adminRoutes), got %+v", baseInfo.ExtensionPoints)
	}

	// Verify mounted route 200 & hook present
	rec = httptest.NewRecorder()
	k1.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/ext-base/ping", nil))
	if rec.Code != 200 {
		t.Fatalf("expected 200 before disable, got %d", rec.Code)
	}
	if len(k1.Pipeline().Hooks) != 1 {
		t.Fatalf("expected 1 hook before disable, got %d", len(k1.Pipeline().Hooks))
	}

	// Verify POST /api/admin/plugins/reload
	rec = httptest.NewRecorder()
	k1.Router().ServeHTTP(rec, httptest.NewRequest("POST", "/api/admin/plugins/reload", nil))
	if rec.Code != 200 || reloadAllCalls.Load() != 1 || base1.reloaded.Load() != 1 {
		t.Fatalf("reload all failed: code=%d allCalls=%d baseReload=%d", rec.Code, reloadAllCalls.Load(), base1.reloaded.Load())
	}

	// Persist config then hot-disable -> route 404 + empty hooks
	rec = httptest.NewRecorder()
	k1.Router().ServeHTTP(rec, httptest.NewRequest("PUT", "/api/admin/plugins/ext.base/config", newBytesReader([]byte(`{"mode":"strict"}`))))
	if rec.Code != 200 {
		t.Fatalf("PUT config code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	k1.Router().ServeHTTP(rec, httptest.NewRequest("POST", "/api/admin/plugins/ext.base/disable", nil))
	if rec.Code != 200 {
		t.Fatalf("disable code=%d", rec.Code)
	}
	rec = httptest.NewRecorder()
	k1.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/ext-base/ping", nil))
	if rec.Code != 404 {
		t.Fatalf("expected 404 after disable, got %d", rec.Code)
	}
	if len(k1.Pipeline().Hooks) != 0 {
		t.Fatalf("expected 0 hooks after disable, got %d", len(k1.Pipeline().Hooks))
	}

	// Simulate restart with same StateStore -> ext.base stays Disabled and config preserved!
	k2, _, _ := makeKernel()
	defer k2.Shutdown(ctx)
	e2, ok := k2.registry.get("ext.base")
	if !ok || e2.state != pluginsdk.StateDisabled || string(e2.config) != `{"mode":"strict"}` {
		t.Fatalf("restart state not preserved: ok=%v state=%s cfg=%s", ok, e2.state, string(e2.config))
	}
	rec = httptest.NewRecorder()
	k2.Router().ServeHTTP(rec, httptest.NewRequest("GET", "/api/admin/ext-base/ping", nil))
	if rec.Code != 404 {
		t.Fatalf("disabled route should stay 404 on restart, got %d", rec.Code)
	}
}
