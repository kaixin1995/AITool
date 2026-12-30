package inbound_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	"github.com/kaixin1995/AITool/go/plugins/proxy/inbound"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type lockedDeviceOAuth struct {
	lock      *oauthcore.KeyedLock
	accountID string
	mu        sync.Mutex
	token     string
	refreshes atomic.Int32
}

func (o *lockedDeviceOAuth) ResolveCredential(ctx context.Context, _ *metadata.RouteTarget) (*inbound.OAuthLease, error) {
	rel, err := o.lock.Acquire(ctx, "device-oauth:"+strings.ToLower(o.accountID))
	if err != nil {
		return nil, err
	}
	o.mu.Lock()
	tok := o.token
	o.mu.Unlock()
	return &inbound.OAuthLease{
		APIKey:  tok,
		Release: rel,
		RefreshToken: func(rctx context.Context, staleToken string) (string, bool, error) {
			// 与真实 DeviceOAuth Refresher 一致：刷新入口同样获取同一把 KeyedLock。
			// 若调用方在发网络请求前未释放 lease.Release，此处将必然自死锁。
			rrel, rerr := o.lock.Acquire(rctx, "device-oauth:"+strings.ToLower(o.accountID))
			if rerr != nil {
				return "", false, rerr
			}
			defer rrel()
			o.refreshes.Add(1)
			o.mu.Lock()
			if o.token == staleToken {
				o.token = "tok-refreshed"
			}
			next := o.token
			o.mu.Unlock()
			return next, false, nil
		},
	}, nil
}

type outcomeRecorderHook struct {
	pluginsdk.HookBase
	mu       sync.Mutex
	outcomes []*pluginsdk.RequestOutcome
}

func (h *outcomeRecorderHook) Name() string { return "outcome-recorder" }
func (h *outcomeRecorderHook) OnRequestFinished(_ context.Context, _ *pluginsdk.HookContext, out *pluginsdk.RequestOutcome) {
	h.mu.Lock()
	cp := *out
	h.outcomes = append(h.outcomes, &cp)
	h.mu.Unlock()
}

func newDeviceLockServer(t *testing.T, upstreamURL string, oauth *lockedDeviceOAuth, hooks []pluginsdk.ProxyLifecycleHook) (*httptest.Server, *inbound.Plugin, *sqlite.Backend, *metadata.RouteTarget) {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "devlock.db")
	backend, err := sqlite.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("sqlite.Open: %v", err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatalf("InitDB: %v", err)
	}
	nowStr := time.Now().UTC().Format("2006-01-02 15:04:05")
	keyHash := metadata.AccessKeyHash("sk-dev-client")
	_, err = backend.Writer().Exec(`
		INSERT INTO ProxyAccessKeys (Id, KeyName, PlainKey, AccessKeyHash, MaskedValue, IsEnabled, AllowedRouteNames)
		VALUES ('ak-dev', 'default', '', ?, 'sk-***ent', 1, '')
	`, keyHash)
	if err != nil {
		t.Fatalf("insert access key: %v", err)
	}
	_, err = backend.Writer().Exec(`
		INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES ('mod-oc', 'oc', 'OC', 'chat', '', '', 1, ?)
	`, nowStr)
	if err != nil {
		t.Fatalf("insert model: %v", err)
	}
	_, err = backend.Writer().Exec(`
		INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, SupportsOpenAi, SupportsAnthropic, SupportsResponses, IsEnabled, CreatedAt, ClientEmulation, ManagedSource)
		VALUES ('site-wb', 'WorkBuddy', ?, 'standard-root', 'stale-key', 'OpenAI', 1, 0, 0, 1, ?, '', 'device_oauth')
	`, upstreamURL, nowStr)
	if err != nil {
		t.Fatalf("insert site: %v", err)
	}
	_, err = backend.Writer().Exec(`
		INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES ('rule-wb-oc', 'oc', 'oc', 'Site', 'site-wb', 'oc', 1, 0, 0, 1, 'always', '')
	`)
	if err != nil {
		t.Fatalf("insert route: %v", err)
	}

	cache := metadata.NewCache(backend.Reader(), nil)
	circuits := proxycore.NewCircuitStore(2*time.Minute, 5)
	telemetry := proxycore.NewUsageLogWriter(backend.Writer(), nil)
	deps := inbound.Deps{
		Cache:       cache,
		Circuits:    circuits,
		Concurrency: proxycore.NewConcurrencyLimiter(),
		Forwarder:   proxycore.NewForwarder(),
		Telemetry:   telemetry,
		Reader:      backend.Reader(),
		Policy:      proxycore.NewCandidatePolicy(backend.Reader(), circuits, proxycore.NewSessionAffinity()),
		Converters:  composite.Registry(),
		OAuth:       oauth,
		PipelineHooks: func() []pluginsdk.ProxyLifecycleHook {
			return hooks
		},
	}
	r := chi.NewRouter()
	reg := &stubReg{r: r}
	plug := inbound.New(deps)
	if err := plug.Register(reg); err != nil {
		t.Fatalf("Register: %v", err)
	}
	reg.ApplyMounts()
	srv := httptest.NewServer(r)
	t.Cleanup(func() {
		srv.Close()
		telemetry.Close()
	})
	routes, err := cache.GetRouteTargets(context.Background(), "oc")
	if err != nil || len(routes) != 1 {
		t.Fatalf("GetRouteTargets: len=%d err=%v", len(routes), err)
	}
	return srv, plug, backend, routes[0]
}

// TestDeviceOAuthConcurrentRequestsDoNotSerialize 验证并发请求在发起上游 I/O 前已释放 DeviceLock，
// 两个慢上游请求必须能够同时进入上游而不互相串行阻塞。
func TestDeviceOAuthConcurrentRequestsDoNotSerialize(t *testing.T) {
	var entered atomic.Int32
	bothIn := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if entered.Add(1) == 2 {
			close(bothIn)
		}
		select {
		case <-bothIn:
		case <-time.After(3 * time.Second):
			http.Error(w, "serialized deadlock", http.StatusGatewayTimeout)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok","choices":[{"message":{"role":"assistant","content":"hi"}}]}`))
	}))
	defer upstream.Close()

	oauth := &lockedDeviceOAuth{lock: &oauthcore.KeyedLock{}, accountID: "wb-acc-1", token: "tok-1"}
	srv, _, _, _ := newDeviceLockServer(t, upstream.URL, oauth, nil)

	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req, _ := http.NewRequest(http.MethodPost, srv.URL+"/v1/chat/completions",
				bytes.NewBufferString(`{"model":"oc","messages":[{"role":"user","content":"ping"}]}`))
			req.Header.Set("Authorization", "Bearer sk-dev-client")
			req.Header.Set("Content-Type", "application/json")
			resp, err := (&http.Client{Timeout: 5 * time.Second}).Do(req)
			if err != nil {
				errs <- err
				return
			}
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				errs <- context.DeadlineExceeded
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatalf("concurrent device-oauth request failed (likely serialized behind DeviceLock): %v", err)
	}
}

// TestDeviceOAuth401RefreshDoesNotDeadlock 验证上游 401 触发 RefreshToken 重入同一把 KeyedLock 时不会自死锁。
func TestDeviceOAuth401RefreshDoesNotDeadlock(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer tok-stale" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"token expired"}`))
			return
		}
		if r.Header.Get("Authorization") != "Bearer tok-refreshed" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"ok-after-refresh","choices":[{"message":{"role":"assistant","content":"ok"}}]}`))
	}))
	defer upstream.Close()

	oauth := &lockedDeviceOAuth{lock: &oauthcore.KeyedLock{}, accountID: "wb-acc-401", token: "tok-stale"}
	srv, plug, _, cand := newDeviceLockServer(t, upstream.URL, oauth, nil)

	// 1) 主代理入站路径：401 → 刷新 → 重试 200，不得死锁。
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
		bytes.NewBufferString(`{"model":"oc","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer sk-dev-client")
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("401 refresh request failed/deadlocked: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 after 401 refresh, got %d", resp.StatusCode)
	}
	if oauth.refreshes.Load() != 1 {
		t.Fatalf("expected 1 token refresh, got %d", oauth.refreshes.Load())
	}

	// 2) ForwardTarget 单目标路径：重置回 tok-stale，同样不得自死锁。
	oauth.mu.Lock()
	oauth.token = "tok-stale"
	oauth.mu.Unlock()
	res := plug.ForwardTarget(ctx, inbound.TargetExecInput{
		ClientProtocol: "OpenAI",
		ActualProtocol: "OpenAI",
		Candidate:      cand,
		RawBody:        []byte(`{"model":"oc","messages":[{"role":"user","content":"probe"}]}`),
		TimeoutSeconds: 5,
	})
	if res.Forward == nil || !res.Forward.Success || res.Forward.StatusCode != http.StatusOK {
		t.Fatalf("ForwardTarget 401 refresh failed/deadlocked: %+v", res.Forward)
	}
}

// TestResolveCredentialCancelClassifiedAsCanceledNot502 验证等锁期间客户端取消被记为 Canceled，
// 而非 502 forward_credential_invalid。
func TestResolveCredentialCancelClassifiedAsCanceledNot502(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer upstream.Close()

	lock := &oauthcore.KeyedLock{}
	oauth := &lockedDeviceOAuth{lock: lock, accountID: "wb-acc-cancel", token: "tok-1"}
	recHook := &outcomeRecorderHook{}
	srv, plug, backend, cand := newDeviceLockServer(t, upstream.URL, oauth, []pluginsdk.ProxyLifecycleHook{recHook})

	// 外部先占住设备锁（模拟后台正在刷新该账号）
	holdRelease, err := lock.Acquire(context.Background(), "device-oauth:wb-acc-cancel")
	if err != nil {
		t.Fatal(err)
	}
	defer holdRelease()

	// 1) 入站代理请求在等锁期间取消
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Millisecond)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
		bytes.NewBufferString(`{"model":"oc","messages":[{"role":"user","content":"cancel me"}]}`))
	req.Header.Set("Authorization", "Bearer sk-dev-client")
	req.Header.Set("Content-Type", "application/json")
	_, _ = http.DefaultClient.Do(req)

	// 等待 hook 记录完成
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		recHook.mu.Lock()
		n := len(recHook.outcomes)
		recHook.mu.Unlock()
		if n > 0 {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	recHook.mu.Lock()
	if len(recHook.outcomes) != 1 {
		recHook.mu.Unlock()
		t.Fatalf("expected 1 recorded outcome, got %d", len(recHook.outcomes))
	}
	out := recHook.outcomes[0]
	recHook.mu.Unlock()
	if !out.Canceled || out.StatusCode == http.StatusBadGateway || strings.Contains(out.ErrorMessage, "forward_credential_invalid") {
		b, _ := json.Marshal(out)
		t.Fatalf("expected canceled outcome without 502/forward_credential_invalid, got %s", string(b))
	}

	// 2) ForwardTarget 路径同样应返回 IsCanceled=true，而非 502 forward_credential_invalid
	ctx2, cancel2 := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel2()
	res := plug.ForwardTarget(ctx2, inbound.TargetExecInput{
		ClientProtocol: "OpenAI",
		ActualProtocol: "OpenAI",
		Candidate:      cand,
		RawBody:        []byte(`{"model":"oc","messages":[{"role":"user","content":"cancel target"}]}`),
		TimeoutSeconds: 5,
	})
	if res.Forward == nil || !res.Forward.IsCanceled || res.Forward.StatusCode == http.StatusBadGateway || strings.Contains(res.Forward.ErrorMessage, "forward_credential_invalid") {
		t.Fatalf("ForwardTarget expected canceled result, got %+v", res.Forward)
	}
	_ = backend
}
