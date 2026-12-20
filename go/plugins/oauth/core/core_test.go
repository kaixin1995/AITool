package oauthcore

// G6.1 单元测试：解析 Fail-Closed / 快照失效 / 状态写入资格条件 / 单飞刷新门。

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"

	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type oauthFixture struct {
	writer *sql.DB
	reader *sql.DB
}

func newOAuthFixture(t *testing.T) *oauthFixture {
	t.Helper()
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "oauth.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &oauthFixture{writer: backend.Writer(), reader: backend.Reader()}
}

func (f *oauthFixture) seedManagedSite(t *testing.T) {
	t.Helper()
	_, err := f.writer.ExecContext(context.Background(), `INSERT INTO Sites
		(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt, ManagedSource)
		VALUES (?, 'managed', 'https://api.managed.test/v1', 'auto', 'sk-site', 'openai', 'none', 1, 1, 0, 0, ?, 'codex')`,
		oauthSiteID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("seed managed site: %v", err)
	}
}

func (f *oauthFixture) seedCodexAccount(t *testing.T) {
	t.Helper()
	// datetime 列按生产写法落本地时钟文本（domain.FormatDbTime），而非带 Z 的 RFC3339：
	// 后者恰好等于驱动读回的呈现格式，会让「拿读回文本做比较」的错误实现蒙混过关。
	_, err := f.writer.ExecContext(context.Background(), `INSERT INTO CodexAccounts
		(Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, AccessToken, RefreshToken, LastRefreshAt, CreatedAt)
		VALUES (?, 'test', 0, ?, 1, 0, 0, 0, 0, 'tok-a', 'ref-a', ?, ?)`,
		oauthAccID, oauthSiteID, domain.FormatDbTime(time.Now()), domain.FormatDbTime(time.Now()))
	if err != nil {
		t.Fatalf("seed codex account: %v", err)
	}
}

func (f *oauthFixture) queryInt(t *testing.T, query string, args ...any) int {
	t.Helper()
	var v int
	if err := f.reader.QueryRowContext(context.Background(), query, args...).Scan(&v); err != nil {
		t.Fatalf("query %s: %v", query, err)
	}
	return v
}

const (
	oauthSiteID = "66666666-6666-6666-6666-666666666666"
	oauthAccID  = "77777777-7777-7777-7777-777777777777"
)

func TestResolverManagedFlow(t *testing.T) {
	f := newOAuthFixture(t)
	resolver := &Resolver{Reader: f.reader, DeviceLock: &KeyedLock{}}
	ctx := context.Background()
	f.seedManagedSite(t)
	f.seedCodexAccount(t)

	// 托管站点 + 匹配账号 → 租约带站点密钥与快照。
	lease, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID:        oauthSiteID,
		TargetAPIKey:  "sk-site",
		TargetBaseURL: "https://api.managed.test/v1",
		ManagedSource: "codex",
		Account:       &AccountRef{ProviderKey: "codex", AccountID: oauthAccID},
	})
	if err != nil {
		t.Fatalf("托管解析失败: %v", err)
	}
	if lease.Device || lease.APIKey != "sk-site" || lease.Snapshot == nil || lease.Snapshot.AccessToken != "tok-a" {
		t.Fatalf("租约内容错误: %+v", lease)
	}

	// 地址不一致 → 拒绝。
	if _, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID: oauthSiteID, TargetBaseURL: "https://evil.test/v1", ManagedSource: "codex",
		Account: &AccountRef{ProviderKey: "codex", AccountID: oauthAccID},
	}); !errors.Is(err, BlockedError{}) {
		t.Fatalf("地址不一致应拒绝: %v", err)
	}
	// ManagedSource 不一致 → 拒绝。
	if _, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID: oauthSiteID, TargetBaseURL: "https://api.managed.test/v1", ManagedSource: "google",
		Account: &AccountRef{ProviderKey: "google", AccountID: oauthAccID},
	}); !errors.Is(err, BlockedError{}) {
		t.Fatalf("来源不一致应拒绝: %v", err)
	}
	// 普通站点密钥直发（无托管、无账号）。
	lease, err = resolver.Resolve(ctx, ForwardRequestInput{
		TargetAPIKey: "sk-plain", TargetBaseURL: "https://x.test/v1", AllowNonSiteTarget: true,
	})
	if err != nil || lease.Snapshot != nil || lease.APIKey != "sk-plain" {
		t.Fatalf("非站点直发失败: %v", err)
	}
	// 非站点但带账号 → 拒绝。
	if _, err := resolver.Resolve(ctx, ForwardRequestInput{
		TargetAPIKey: "sk", TargetBaseURL: "https://x.test/v1", AllowNonSiteTarget: true,
		Account: &AccountRef{ProviderKey: "codex", AccountID: oauthAccID},
	}); !errors.Is(err, BlockedError{}) {
		t.Fatal("非站点带账号必须拒绝")
	}
}

func (f *oauthFixture) resolveCodexLease(t *testing.T) *CredentialLease {
	t.Helper()
	resolver := &Resolver{Reader: f.reader}
	lease, err := resolver.Resolve(context.Background(), ForwardRequestInput{
		SiteID:        oauthSiteID,
		TargetAPIKey:  "sk-site",
		TargetBaseURL: "https://api.managed.test/v1",
		ManagedSource: "codex",
		Account:       &AccountRef{ProviderKey: "codex", AccountID: oauthAccID},
	})
	if err != nil {
		t.Fatalf("托管解析失败: %v", err)
	}
	return lease
}

// TestInvalidationSnapshotConditional 真实流程：解析拿快照 → 发送 → 401 → 用发送时快照失效。
// 核心安全语义：仅否定实际发送的那份凭据——令牌已被刷新替换时，旧快照不得禁用新凭据。
func TestInvalidationSnapshotConditional(t *testing.T) {
	f := newOAuthFixture(t)
	invalidator := &InvalidationService{Writer: f.writer}
	ctx := context.Background()
	f.seedManagedSite(t)
	f.seedCodexAccount(t)

	lease := f.resolveCodexLease(t)
	snapshot := lease.Snapshot
	if snapshot == nil || snapshot.AccessToken != "tok-a" || snapshot.RefreshToken == nil || *snapshot.RefreshToken != "ref-a" ||
		snapshot.LastRefreshAtKey == nil || snapshot.LastRefreshAt == nil {
		t.Fatalf("快照内容错误: %+v", snapshot)
	}

	// 令牌不匹配（sentToken ≠ 快照）→ 不失效。
	if err := invalidator.Invalidate(ctx, "wrong-token", snapshot); err != nil {
		t.Fatal(err)
	}
	if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND IsEnabled=0", oauthAccID); v != 0 {
		t.Fatal("令牌不匹配不得失效")
	}

	// 发送后令牌被后台刷新替换 → 旧快照的 401 不得禁用新凭据（条件写全快照匹配）。
	if _, err := f.writer.ExecContext(ctx,
		"UPDATE CodexAccounts SET AccessToken='tok-b', LastRefreshAt=? WHERE Id=?",
		domain.FormatDbTime(time.Now().Add(time.Minute)), oauthAccID); err != nil {
		t.Fatal(err)
	}
	if err := invalidator.Invalidate(ctx, "tok-a", snapshot); err != nil {
		t.Fatal(err)
	}
	if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND IsEnabled=1 AND RequiresReauth=0", oauthAccID); v != 1 {
		t.Fatal("旧快照不得禁用已刷新的新凭据")
	}
	if v := f.queryInt(t, "SELECT COUNT(1) FROM Sites WHERE Id=? AND IsEnabled=1", oauthSiteID); v != 1 {
		t.Fatal("旧快照不得禁用站点")
	}

	// 用新快照重新解析 → 发送 → 401 → 正确失效 + 站点禁用。
	current := f.resolveCodexLease(t)
	if current.Snapshot.AccessToken != "tok-b" {
		t.Fatalf("重解析应拿到新令牌: %+v", current.Snapshot)
	}
	if err := invalidator.Invalidate(ctx, "tok-b", current.Snapshot); err != nil {
		t.Fatal(err)
	}
	if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND IsEnabled=0 AND RequiresReauth=1", oauthAccID); v != 1 {
		t.Fatal("账号应失效")
	}
	if v := f.queryInt(t, "SELECT COUNT(1) FROM Sites WHERE Id=? AND IsEnabled=0", oauthSiteID); v != 1 {
		t.Fatal("站点应禁用")
	}
	// 同快照重复失效 → 幂等（条件已不匹配，0 行受影响，无副作用）。
	if err := invalidator.Invalidate(ctx, "tok-b", current.Snapshot); err != nil {
		t.Fatal(err)
	}
	// nil 快照 / 未知 provider → 无操作。
	if err := invalidator.Invalidate(ctx, "tok-b", nil); err != nil {
		t.Fatal(err)
	}
	if err := invalidator.Invalidate(ctx, "tok-b", &CredentialSnapshot{Provider: "nope", AccessToken: "tok-b"}); err != nil {
		t.Fatal(err)
	}
}

// TestInvalidationNullRefreshToken RefreshToken 列 NULL 时快照保留 NULL 语义（IS NULL 匹配）。
func TestInvalidationNullRefreshToken(t *testing.T) {
	f := newOAuthFixture(t)
	ctx := context.Background()
	f.seedManagedSite(t)
	f.seedCodexAccount(t)
	if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET RefreshToken=NULL WHERE Id=?", oauthAccID); err != nil {
		t.Fatal(err)
	}
	lease := f.resolveCodexLease(t)
	if lease.Snapshot.RefreshToken != nil {
		t.Fatalf("NULL RefreshToken 应保留为 nil: %v", *lease.Snapshot.RefreshToken)
	}
	invalidator := &InvalidationService{Writer: f.writer}
	if err := invalidator.Invalidate(ctx, "tok-a", lease.Snapshot); err != nil {
		t.Fatal(err)
	}
	if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND RequiresReauth=1", oauthAccID); v != 1 {
		t.Fatal("NULL RefreshToken 快照应能失效")
	}
}

func TestKeyedLockSingleFlight(t *testing.T) {
	lock := &KeyedLock{}
	ctx := context.Background()
	var inFlight atomic.Int32
	var maxInFlight int32
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			release, err := lock.Acquire(ctx, "device-oauth:acc")
			if err != nil {
				return
			}
			cur := inFlight.Add(1)
			for {
				old := atomic.LoadInt32(&maxInFlight)
				if cur <= old || atomic.CompareAndSwapInt32(&maxInFlight, old, cur) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			inFlight.Add(-1)
			release()
		}()
	}
	wg.Wait()
	if maxInFlight != 1 {
		t.Fatalf("同键必须串行: max=%d", maxInFlight)
	}
	// 不同键并行。
	releaseA, _ := lock.Acquire(ctx, "device-oauth:a")
	releaseB, err := lock.Acquire(ctx, "device-oauth:b")
	if err != nil {
		t.Fatal(err)
	}
	releaseA()
	releaseB()
}

func TestStateWriterEligibility(t *testing.T) {
	f := newOAuthFixture(t)
	writer := &StateWriter{Writer: f.writer, Reader: f.reader}
	ctx := context.Background()
	f.seedManagedSite(t)
	f.seedCodexAccount(t)

	// 配额禁用：资格满足 → 改启用态 + 站点禁用。
	changed, err := writer.Change(ctx, "codex", oauthAccID, false, "")
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("配额禁用应生效")
	}
	if v := f.queryInt(t, "SELECT IsEnabled FROM CodexAccounts WHERE Id=?", oauthAccID); v != 0 {
		t.Fatal("账号应禁用")
	}
	if v := f.queryInt(t, "SELECT IsEnabled FROM Sites WHERE Id=?", oauthSiteID); v != 0 {
		t.Fatal("站点应禁用")
	}
	// RequiresReauth=1 → 资格不满足 → 拒绝。
	if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET RequiresReauth=1 WHERE Id=?", oauthAccID); err != nil {
		t.Fatal(err)
	}
	changed, err = writer.Change(ctx, "codex", oauthAccID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("RequiresReauth 账号不得被配额启用")
	}
	// 全局特性开关关 → 配额启用拒绝。
	if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET RequiresReauth=0 WHERE Id=?", oauthAccID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(ctx, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=0 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	changed, err = writer.Change(ctx, "codex", oauthAccID, true, "")
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("全局开关关不得启用")
	}
	// 特性恢复启用（DisabledByFeatureToggle=1 才有资格）。
	if _, err := f.writer.ExecContext(ctx, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	changed, err = writer.Enable(ctx, "codex", oauthAccID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("非特性禁用账号不得走特性恢复资格")
	}
	if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET DisabledByFeatureToggle=1, IsEnabled=0 WHERE Id=?", oauthAccID); err != nil {
		t.Fatal(err)
	}
	changed, err = writer.Enable(ctx, "codex", oauthAccID, true, true)
	if err != nil {
		t.Fatal(err)
	}
	if !changed {
		t.Fatal("特性禁用账号应可恢复")
	}
	if v := f.queryInt(t, "SELECT IsEnabled FROM CodexAccounts WHERE Id=?", oauthAccID); v != 1 {
		t.Fatal("恢复后应启用")
	}
}

func (f *oauthFixture) seedDeviceSite(t *testing.T) {
	t.Helper()
	_, err := f.writer.ExecContext(context.Background(), `INSERT INTO Sites
		(Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt, ManagedSource)
		VALUES (?, 'device-site', 'https://device.test/v1', 'auto', 'stale-site-key', 'openai', 'none', 1, 1, 0, 0, ?, 'device_oauth')`,
		oauthSiteID, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("seed device site: %v", err)
	}
}

func (f *oauthFixture) seedDeviceAccount(t *testing.T, id, accessToken string) {
	t.Helper()
	now := time.Now().UTC().Format(time.RFC3339Nano)
	if accessToken == "" {
		// 空令牌按列 NULL 写入（database/sql 把 Go nil 绑定为 SQL NULL）。
		if _, err := f.writer.ExecContext(context.Background(), `INSERT INTO DeviceOAuthAccounts
			(Id, VendorKey, DisplayName, IsDisplayNameCustom, RequiresReauth, LinkedSiteId, IsEnabled, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt, AccessToken, RefreshToken, LastRefreshAt)
			VALUES (?, 'qoder', 'dev', 0, 0, ?, 1, 0, 0, 0, ?, ?, NULL, 'dev-ref', ?)`,
			id, oauthSiteID, now, now, now); err != nil {
			t.Fatalf("seed device account: %v", err)
		}
		return
	}
	if _, err := f.writer.ExecContext(context.Background(), `INSERT INTO DeviceOAuthAccounts
		(Id, VendorKey, DisplayName, IsDisplayNameCustom, RequiresReauth, LinkedSiteId, IsEnabled, ManuallyDisabled, DisabledByFeatureToggle, IsDeleted, CreatedAt, UpdatedAt, AccessToken, RefreshToken, LastRefreshAt)
		VALUES (?, 'qoder', 'dev', 0, 0, ?, 1, 0, 0, 0, ?, ?, ?, 'dev-ref', ?)`,
		id, oauthSiteID, now, now, accessToken, now); err != nil {
		t.Fatalf("seed device account: %v", err)
	}
}

// TestResolverDeviceOAuthPath device-oauth 路径：Device=true、APIKey=账号令牌（非站点密钥）、
// VendorKey 透出；第四块 ExpectedCount 的 device-oauth 分支（6 参数序）实证。
func TestResolverDeviceOAuthPath(t *testing.T) {
	f := newOAuthFixture(t)
	resolver := &Resolver{Reader: f.reader, DeviceLock: &KeyedLock{}}
	ctx := context.Background()
	f.seedDeviceSite(t)
	f.seedDeviceAccount(t, oauthAccID, "dev-tok-a")

	lease, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID:        oauthSiteID,
		TargetAPIKey:  "stale-site-key",
		TargetBaseURL: "https://device.test/v1",
		ManagedSource: "device_oauth",
		Account:       &AccountRef{ProviderKey: "device-oauth", AccountID: oauthAccID},
	})
	if err != nil {
		t.Fatalf("device 解析失败: %v", err)
	}
	if !lease.Device || lease.APIKey != "dev-tok-a" || lease.DeviceVendor != "qoder" {
		t.Fatalf("device 租约错误: %+v", lease)
	}
	if lease.Snapshot == nil || lease.Snapshot.Provider != "device-oauth" || lease.Snapshot.AccessToken != "dev-tok-a" {
		t.Fatalf("device 快照错误: %+v", lease.Snapshot)
	}
	if lease.Release != nil {
		lease.Release()
	}
	// provider 与 ManagedSource 不符（codex 账号打 device 站点）→ 拒绝。
	if _, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID: oauthSiteID, TargetBaseURL: "https://device.test/v1", ManagedSource: "device_oauth",
		Account: &AccountRef{ProviderKey: "codex", AccountID: oauthAccID},
	}); !errors.Is(err, BlockedError{}) {
		t.Fatalf("provider 不符应拒绝: %v", err)
	}

	// 多 owner（同站点两个账号）→ OwnerCount != 1 → 拒绝（归属必须唯一）。
	f.seedDeviceAccount(t, "88888888-8888-8888-8888-888888888888", "dev-tok-b")
	if _, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID: oauthSiteID, TargetBaseURL: "https://device.test/v1", ManagedSource: "device_oauth",
		Account: &AccountRef{ProviderKey: "device-oauth", AccountID: oauthAccID},
	}); !errors.Is(err, BlockedError{}) {
		t.Fatalf("多 owner 应拒绝: %v", err)
	}
	if _, err := f.writer.ExecContext(ctx, "DELETE FROM DeviceOAuthAccounts WHERE Id=?", "88888888-8888-8888-8888-888888888888"); err != nil {
		t.Fatal(err)
	}

	// device 账号令牌为空 → 拒绝（Fail-Closed，不回退站点密钥）。
	if _, err := f.writer.ExecContext(ctx, "UPDATE DeviceOAuthAccounts SET AccessToken=NULL WHERE Id=?", oauthAccID); err != nil {
		t.Fatal(err)
	}
	if _, err := resolver.Resolve(ctx, ForwardRequestInput{
		SiteID: oauthSiteID, TargetBaseURL: "https://device.test/v1", ManagedSource: "device_oauth",
		Account: &AccountRef{ProviderKey: "device-oauth", AccountID: oauthAccID},
	}); !errors.Is(err, BlockedError{}) {
		t.Fatalf("空令牌应拒绝: %v", err)
	}
}

// fakeRefreshProvider 可编排的假刷新实现。
type fakeRefreshProvider struct {
	key   string
	token string
	err   error
	calls int
	on    CallHook
}

type CallHook func()

func (p *fakeRefreshProvider) ProviderKey() string { return p.key }
func (p *fakeRefreshProvider) RefreshForAccount(_ context.Context, _, _ string) (string, error) {
	p.calls++
	if p.on != nil {
		p.on()
	}
	return p.token, p.err
}

func newRefetch(f *oauthFixture, provider RefreshProvider) *ModelRefetch {
	return &ModelRefetch{
		Writer: f.writer, Reader: f.reader,
		Invalidator: &InvalidationService{Writer: f.writer},
		Providers:   map[string]RefreshProvider{provider.ProviderKey(): provider},
	}
}

// TestModelRefetchRecovery 恢复链四路径：401→刷新→重拉成功 / 刷新拒绝→失效 /
// 再 401→失效新快照 / 无 RefreshToken→直接失效。
func TestModelRefetchRecovery(t *testing.T) {
	ctx := context.Background()
	unauthorized := ModelAccessTokenUnauthorized{}

	t.Run("刷新后重拉成功", func(t *testing.T) {
		f := newOAuthFixture(t)
		f.seedManagedSite(t)
		f.seedCodexAccount(t)
		snapshot := f.resolveCodexLease(t).Snapshot
		// 刷新 = 库里令牌换新（模拟 provider 落库），重拉读新快照。
		provider := &fakeRefreshProvider{key: "codex", token: "tok-new"}
		provider.on = func() {
			if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET AccessToken='tok-new', RefreshToken='ref-new' WHERE Id=?", oauthAccID); err != nil {
				t.Fatal(err)
			}
		}
		refetch := newRefetch(f, provider)
		calls := 0
		result, err := refetch.FetchWithRecovery(ctx, snapshot, func(_ context.Context, token string) (any, error) {
			calls++
			if token == "tok-a" {
				return nil, unauthorized
			}
			return "models:" + token, nil
		}, false)
		if err != nil || result != "models:tok-new" || calls != 2 || provider.calls != 1 {
			t.Fatalf("刷新重拉失败: result=%v err=%v calls=%d refresh=%d", result, err, calls, provider.calls)
		}
		if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND IsEnabled=1 AND RequiresReauth=0", oauthAccID); v != 1 {
			t.Fatal("成功路径不得失效账号")
		}
	})

	t.Run("刷新被拒绝→失效", func(t *testing.T) {
		f := newOAuthFixture(t)
		f.seedManagedSite(t)
		f.seedCodexAccount(t)
		snapshot := f.resolveCodexLease(t).Snapshot
		provider := &fakeRefreshProvider{key: "codex", err: &RefreshRefusedError{Reason: "invalid_grant"}}
		refetch := newRefetch(f, provider)
		_, err := refetch.FetchWithRecovery(ctx, snapshot, func(context.Context, string) (any, error) {
			return nil, unauthorized
		}, false)
		if !errors.Is(err, unauthorized) {
			t.Fatalf("应返回未授权: %v", err)
		}
		if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND RequiresReauth=1", oauthAccID); v != 1 {
			t.Fatal("刷新拒绝应失效账号")
		}
	})

	t.Run("刷新后重拉仍401→失效新快照", func(t *testing.T) {
		f := newOAuthFixture(t)
		f.seedManagedSite(t)
		f.seedCodexAccount(t)
		snapshot := f.resolveCodexLease(t).Snapshot
		provider := &fakeRefreshProvider{key: "codex", token: "tok-new"}
		provider.on = func() {
			if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET AccessToken='tok-new' WHERE Id=?", oauthAccID); err != nil {
				t.Fatal(err)
			}
		}
		refetch := newRefetch(f, provider)
		_, err := refetch.FetchWithRecovery(ctx, snapshot, func(context.Context, string) (any, error) {
			return nil, unauthorized
		}, false)
		if !errors.Is(err, unauthorized) {
			t.Fatalf("应返回未授权: %v", err)
		}
		// 失效的是新令牌（库内已是 tok-new，全快照匹配 → RequiresReauth=1）。
		if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND AccessToken='tok-new' AND RequiresReauth=1", oauthAccID); v != 1 {
			t.Fatal("二次 401 应失效新快照")
		}
	})

	t.Run("无RefreshToken→直接失效不刷新", func(t *testing.T) {
		f := newOAuthFixture(t)
		f.seedManagedSite(t)
		f.seedCodexAccount(t)
		if _, err := f.writer.ExecContext(ctx, "UPDATE CodexAccounts SET RefreshToken=NULL WHERE Id=?", oauthAccID); err != nil {
			t.Fatal(err)
		}
		snapshot := f.resolveCodexLease(t).Snapshot
		provider := &fakeRefreshProvider{key: "codex", token: "tok-new"}
		refetch := newRefetch(f, provider)
		_, err := refetch.FetchWithRecovery(ctx, snapshot, func(context.Context, string) (any, error) {
			return nil, unauthorized
		}, false)
		if !errors.Is(err, unauthorized) || provider.calls != 0 {
			t.Fatalf("无刷新令牌不得刷新: err=%v calls=%d", err, provider.calls)
		}
		if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND RequiresReauth=1", oauthAccID); v != 1 {
			t.Fatal("无刷新令牌应直接失效")
		}
	})

	t.Run("非401错误原样透传不失效", func(t *testing.T) {
		f := newOAuthFixture(t)
		f.seedManagedSite(t)
		f.seedCodexAccount(t)
		snapshot := f.resolveCodexLease(t).Snapshot
		refetch := newRefetch(f, &fakeRefreshProvider{key: "codex"})
		boom := errors.New("upstream 503")
		if _, err := refetch.FetchWithRecovery(ctx, snapshot, func(context.Context, string) (any, error) {
			return nil, boom
		}, false); !errors.Is(err, boom) {
			t.Fatalf("非 401 应原样透传: %v", err)
		}
		if v := f.queryInt(t, "SELECT COUNT(1) FROM CodexAccounts WHERE Id=? AND RequiresReauth=1", oauthAccID); v != 0 {
			t.Fatal("非 401 不得失效账号")
		}
	})
}

// TestKeyedLockWaiterCancel 等待者取消不得让锁悬挂：其余等待者仍须依次拿到锁。
func TestKeyedLockWaiterCancel(t *testing.T) {
	lock := &KeyedLock{}
	release, err := lock.Acquire(context.Background(), "k")
	if err != nil {
		t.Fatal(err)
	}
	cancelCtx, cancel := context.WithCancel(context.Background())
	acquired := make(chan string, 2)
	go func() {
		r, err := lock.Acquire(cancelCtx, "k")
		if err == nil {
			acquired <- "first"
			r()
		}
	}()
	go func() {
		r, err := lock.Acquire(context.Background(), "k")
		if err == nil {
			acquired <- "second"
			r()
		}
	}()
	// 取消第一个等待者，再释放持锁者：锁必须流转到第二个等待者。
	time.Sleep(10 * time.Millisecond)
	cancel()
	release()
	select {
	case got := <-acquired:
		if got != "second" {
			t.Fatalf("应流转到未取消的等待者: %s", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("锁悬挂：取消的等待者吞掉了所有权")
	}
	// 锁已清空：新获取立即成功。
	r, err := lock.Acquire(context.Background(), "k")
	if err != nil {
		t.Fatalf("锁条目未回收: %v", err)
	}
	r()
}
