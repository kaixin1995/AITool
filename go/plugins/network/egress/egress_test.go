package egress

// G5.1 单元测试：传输池语义 / URL 规范化 / 凭据绑定 / 策略 CRUD / per-send 租约生命周期。

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func testVault(t *testing.T) SecretVault {
	t.Helper()
	return &mapVault{secrets: map[string][]byte{}}
}

// mapVault 内存假密钥库（purpose 绑定语义同真库）。
type mapVault struct {
	secrets map[string][]byte
}

func (v *mapVault) Encrypt(_ context.Context, purpose string, plaintext []byte) ([]byte, error) {
	key := purpose + "\x00" + string(plaintext)
	v.secrets[key] = bytes.Clone(plaintext)
	return []byte("enc:" + key), nil
}

func (v *mapVault) Decrypt(_ context.Context, purpose string, ciphertext []byte) ([]byte, error) {
	s := string(ciphertext)
	if !strings.HasPrefix(s, "enc:") {
		return nil, errors.New("bad ciphertext")
	}
	key := s[len("enc:"):]
	idx := strings.Index(key, "\x00")
	if idx < 0 || key[:idx] != purpose {
		return nil, errors.New("purpose mismatch")
	}
	return []byte(key[idx+1:]), nil
}

func newTestStore(t *testing.T) *PolicyStore {
	t.Helper()
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "test.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	secrets := NewSecretService(testVault(t))
	return &PolicyStore{
		Writer:  backend.Writer(),
		Reader:  backend.Reader(),
		Secrets: secrets,
		Now:     time.Now,
	}
}

func seedAccount(t *testing.T, s *PolicyStore, provider, id string) {
	t.Helper()
	table := accountTables[provider].table
	live := accountTables[provider].live
	if live != "1=1" {
		_, err := s.Writer.Exec("INSERT INTO "+table+" (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, IsDeleted, CreatedAt) VALUES (?, ?, 0, ?, 1, 0, 0, 0, 0, 0, ?)",
			id, provider+"-test", newGUID(), time.Now().UTC().Format(time.RFC3339Nano))
		if err != nil {
			t.Fatalf("seed account %s: %v", provider, err)
		}
		return
	}
	_, err := s.Writer.Exec("INSERT INTO "+table+" (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt) VALUES (?, ?, 0, ?, 1, 0, 0, 0, 0, ?)",
		id, provider+"-test", newGUID(), time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("seed account %s: %v", provider, err)
	}
}

func seedProxyProfile(t *testing.T, s *PolicyStore, id, key, proxyURL string, enabled bool) int64 {
	t.Helper()
	_, err := s.Writer.Exec(
		"INSERT INTO ProxyProfiles (Id, [Key], Name, ProxyUrl, Revision, IsEnabled, SortOrder, CreatedAt) VALUES (?,?,?,?,1,?,0,?)",
		id, key, key, proxyURL, enabled, time.Now().Format(time.RFC3339Nano))
	if err != nil {
		t.Fatalf("seed profile: %v", err)
	}
	return 1
}

func enableProxyProfiles(t *testing.T, s *PolicyStore) {
	t.Helper()
	_, err := s.Writer.Exec("UPDATE SystemRuntimeSettings SET DeveloperProxyProfilesEnabled=1, DeveloperFeaturesEnabled=1 WHERE Id=1")
	if err != nil {
		t.Fatalf("enable toggle: %v", err)
	}
}

// ---- 传输池 ----

func TestTransportPoolReuseAndReplace(t *testing.T) {
	pool, err := NewTransportPool(4)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Stop()
	ctx := context.Background()

	direct := DirectConfig()
	l1, err := pool.Acquire(ctx, direct, "scope1", "forward")
	if err != nil {
		t.Fatal(err)
	}
	l2, err := pool.Acquire(ctx, direct, "scope1", "forward")
	if err != nil {
		t.Fatal(err)
	}
	if l1.entry != l2.entry {
		t.Fatal("同键应复用同一条目")
	}
	// 同 scope+purpose 换 Legacy 配置 → 替换旧条目。
	l3, err := pool.Acquire(ctx, LegacyConfig(), "scope1", "forward")
	if err != nil {
		t.Fatal(err)
	}
	if l3.entry == l1.entry {
		t.Fatal("配置变更应替换条目")
	}
	l1.Release()
	l2.Release()
	l3.Release()
}

func TestTransportPoolLRUEviction(t *testing.T) {
	pool, _ := NewTransportPool(2)
	defer pool.Stop()
	ctx := context.Background()
	a, _ := pool.Acquire(ctx, LegacyConfig(), "a", "p")
	b, _ := pool.Acquire(ctx, LegacyConfig(), "b", "p")
	a.Release()
	// 容量满：a 空闲且最旧 → 被逐出。
	c, err := pool.Acquire(ctx, LegacyConfig(), "c", "p")
	if err != nil {
		t.Fatalf("LRU 逐出失败: %v", err)
	}
	b.Release()
	c.Release()
	_ = c
}

func TestTransportPoolExhaustion(t *testing.T) {
	pool, _ := NewTransportPool(1)
	defer pool.Stop()
	ctx := context.Background()
	a, _ := pool.Acquire(ctx, LegacyConfig(), "a", "p")
	defer a.Release()
	if _, err := pool.Acquire(ctx, LegacyConfig(), "b", "p"); err == nil {
		t.Fatal("容量被活跃租约占满应拒绝")
	}
}

func TestTransportPoolValidateProxyEndpoint(t *testing.T) {
	pool, _ := NewTransportPool(2)
	defer pool.Stop()
	ctx := context.Background()
	bad := ResolvedConfiguration{
		Mode:            ModeProxyProfile,
		ProxyProfileID:  "11111111-1111-1111-1111-111111111111",
		ProfileRevision: 1,
		ProxyEndpoint:   mustParseURL(t, "http://user:pass@127.0.0.1:7890"),
	}
	if _, err := pool.Acquire(ctx, bad, "s", "p"); err == nil {
		t.Fatal("带 userinfo 的代理端点必须拒绝")
	}
}

// ---- URL 规范化 ----

func TestTryNormalizeProxyURL(t *testing.T) {
	cases := []struct {
		in        string
		wantErr   bool
		wantEP    string
		wantCreds bool
	}{
		{in: "http://127.0.0.1:7890", wantEP: "http://127.0.0.1:7890"},
		{in: "  socks5://127.0.0.1:10808  ", wantEP: "socks5://127.0.0.1:10808"},
		{in: "http://user:pa%40ss@1.2.3.4:8080", wantEP: "http://1.2.3.4:8080", wantCreds: true},
		{in: "http://user@1.2.3.4:8080", wantEP: "http://1.2.3.4:8080", wantCreds: true},
		{in: "http://user:p@ss@1.2.3.4:8080", wantErr: true},
		{in: "http://1.2.3.4:8080/path", wantErr: true},
		{in: "http://1.2.3.4:8080?q=1", wantErr: true},
		{in: "ftp://1.2.3.4:21", wantErr: true},
		{in: "http://1.2.3.4", wantErr: true},
		{in: "", wantErr: true},
	}
	for _, c := range cases {
		ep, creds, errMsg := TryNormalizeProxyURL(c.in)
		if c.wantErr {
			if errMsg == "" {
				t.Fatalf("%q 应失败", c.in)
			}
			continue
		}
		if errMsg != "" {
			t.Fatalf("%q 意外失败: %s", c.in, errMsg)
		}
		if ep != c.wantEP {
			t.Fatalf("%q 端点: got %s want %s", c.in, ep, c.wantEP)
		}
		if (creds != nil) != c.wantCreds {
			t.Fatalf("%q 凭据存在性不符", c.in)
		}
		if creds != nil && creds.UserName == "user" && c.in != "http://user@1.2.3.4:8080" && creds.Password != "pa@ss" {
			t.Fatalf("%q 百分号解码错误: %q", c.in, creds.Password)
		}
	}
}

func TestValidateEgressProxyURL(t *testing.T) {
	if ok, _ := ValidateEgressProxyURL(""); !ok {
		t.Fatal("空 = 合法直连")
	}
	if ok, _ := ValidateEgressProxyURL("Direct"); !ok {
		t.Fatal("direct = 合法")
	}
	if ok, _ := ValidateEgressProxyURL("profile:11111111-1111-1111-1111-111111111111"); !ok {
		t.Fatal("profile 引用 = 合法")
	}
	if ok, _ := ValidateEgressProxyURL("profile:xxx"); ok {
		t.Fatal("坏 profile 引用应拒绝")
	}
	if ok, _ := ValidateEgressProxyURL("http://1.2.3.4:8080"); !ok {
		t.Fatal("合法 http URL")
	}
}

// ---- 凭据服务 ----

func TestSecretServicePurposeBinding(t *testing.T) {
	svc := NewSecretService(testVault(t))
	ctx := context.Background()
	pu, pp, err := svc.ProtectCredentials(ctx, "11111111-1111-1111-1111-111111111111",
		&ProxyCredentials{UserName: "u", Password: "p"})
	if err != nil {
		t.Fatal(err)
	}
	rowA := ProxyProfileRow{ID: "11111111-1111-1111-1111-111111111111", ProtectedUsername: &pu, ProtectedPassword: &pp}
	creds, err := svc.ReadCredentials(ctx, rowA)
	if err != nil || creds == nil || creds.UserName != "u" {
		t.Fatalf("同 profile 读取失败: %v", err)
	}
	// 跨行复用密文 → purpose 绑定解不开（Fail-Closed）。
	rowB := ProxyProfileRow{ID: "22222222-2222-2222-2222-222222222222", ProtectedUsername: &pu, ProtectedPassword: &pp}
	if _, err := svc.ReadCredentials(ctx, rowB); err == nil {
		t.Fatal("跨 profile 密文必须解不开")
	}
	// 半数据 Fail-Closed。
	rowHalf := ProxyProfileRow{ID: "11111111-1111-1111-1111-111111111111", ProtectedUsername: &pu}
	if _, err := svc.ReadCredentials(ctx, rowHalf); err == nil {
		t.Fatal("半凭据必须拒绝")
	}
}

// ---- 策略存储 ----

const accID = "33333333-3333-3333-3333-333333333333"
const profileID = "44444444-4444-4444-4444-444444444444"

func TestPolicyStoreSetGetDelete(t *testing.T) {
	s := newTestStore(t)
	seedAccount(t, s, "codex", accID)
	ctx := context.Background()

	// 无策略 = Legacy。
	state, err := s.GetState(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID})
	if err != nil {
		t.Fatal(err)
	}
	if state.Selection.Mode != ModeLegacy || state.Revision != nil {
		t.Fatalf("无策略应 Legacy: %+v", state.Selection)
	}

	// 直连设置 + 乐观 revision。
	selection := AccountNetworkSelection{Mode: ModeDirect}
	state, err = s.Set(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID}, selection, nil)
	if err != nil {
		t.Fatal(err)
	}
	if state.Selection.Mode != ModeDirect || state.Revision == nil {
		t.Fatalf("直连设置失败: %+v", state)
	}
	// 错误 revision → 冲突。
	badRev := "wrong"
	if _, err := s.Set(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID}, selection, &badRev); err == nil {
		t.Fatal("错误 revision 必须冲突")
	}
	// 删除后回 Legacy。
	if err := s.Delete(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID}, state.Revision); err != nil {
		t.Fatal(err)
	}
	state, err = s.GetState(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID})
	if err != nil {
		t.Fatal(err)
	}
	if state.Selection.Mode != ModeLegacy {
		t.Fatalf("删除后应回 Legacy: %+v", state.Selection)
	}
}

func TestPolicyStoreResolveProxyProfile(t *testing.T) {
	s := newTestStore(t)
	seedAccount(t, s, "codex", accID)
	enableProxyProfiles(t, s)
	seedProxyProfile(t, s, profileID, "clash-main", "http://127.0.0.1:7890", true)
	ctx := context.Background()

	// 账号策略绑定方案 → 解析出端点。
	pid := profileID
	_, err := s.Set(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID},
		AccountNetworkSelection{Mode: ModeProxyProfile, ProxyProfileID: &pid}, nil)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := s.ResolveForAccount(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeProxyProfile || cfg.ProxyEndpoint == nil || cfg.ProxyEndpoint.Hostname() != "127.0.0.1" {
		t.Fatalf("代理方案解析错误: %+v", cfg)
	}

	// 停用方案 → 拒绝。
	if _, err := s.Writer.Exec("UPDATE ProxyProfiles SET IsEnabled=0 WHERE Id=?", profileID); err != nil {
		t.Fatal(err)
	}
	_, err = s.ResolveForAccount(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID})
	var pe *PolicyError
	if !errors.As(err, &pe) || pe.Code != "proxy_profile_disabled" {
		t.Fatalf("停用方案应 proxy_profile_disabled: %v", err)
	}

	// 全局开关关 → proxy_profiles_disabled。
	_, _ = s.Writer.Exec("UPDATE ProxyProfiles SET IsEnabled=1 WHERE Id=?", profileID)
	_, _ = s.Writer.Exec("UPDATE SystemRuntimeSettings SET DeveloperProxyProfilesEnabled=0 WHERE Id=1")
	_, err = s.ResolveForAccount(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID})
	if !errors.As(err, &pe) || pe.Code != "proxy_profiles_disabled" {
		t.Fatalf("开关关应 proxy_profiles_disabled: %v", err)
	}
}

func TestPolicyStoreAccountRequired(t *testing.T) {
	s := newTestStore(t)
	ctx := context.Background()
	// 账号不存在 → account_not_found。
	_, err := s.Set(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID},
		AccountNetworkSelection{Mode: ModeDirect}, nil)
	var pe *PolicyError
	if !errors.As(err, &pe) || pe.Code != "account_not_found" {
		t.Fatalf("缺账号应 account_not_found: %v", err)
	}
	// 非法 provider。
	_, err = s.Set(ctx, AccountIdentity{ProviderKey: "evil", AccountID: accID},
		AccountNetworkSelection{Mode: ModeDirect}, nil)
	if !errors.As(err, &pe) || pe.Code != "invalid_account_identity" {
		t.Fatalf("非法 provider 应 invalid_account_identity: %v", err)
	}
}

// ---- 工厂 RoundTripper ----

func TestFactoryRoundTripperLeaseLifecycle(t *testing.T) {
	s := newTestStore(t)
	seedAccount(t, s, "codex", accID)
	enableProxyProfiles(t, s)
	ctx := context.Background()

	// 上游回声服务。
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("pong"))
	}))
	defer upstream.Close()

	pool, _ := NewTransportPool(4)
	t.Cleanup(pool.Stop)
	factory := &ClientFactory{Resolver: s, Transport: pool}
	client := &http.Client{Transport: factory.NewRoundTripper(
		AccountIdentity{ProviderKey: "codex", AccountID: accID}, "test")}

	// Legacy 直连 → 请求应到达上游。
	resp, err := client.Get(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 16)
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) != "pong" {
		t.Fatalf("上游回声不符: %s", buf[:n])
	}
	resp.Body.Close()

	// 账号绑定 Direct 后仍可用（Fail-Closed 路径不回退）。
	_, err = s.Set(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID},
		AccountNetworkSelection{Mode: ModeDirect}, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = client.Get(upstream.URL)
	if err != nil {
		t.Fatalf("Direct 直连失败: %v", err)
	}
	resp.Body.Close()

	// 绑定停用方案 → 发送失败（不回退 Legacy 直连）。
	pid := profileID
	seedProxyProfile(t, s, profileID, "dead", "http://127.0.0.1:1", true)
	_, err = s.Set(ctx, AccountIdentity{ProviderKey: "codex", AccountID: accID},
		AccountNetworkSelection{Mode: ModeProxyProfile, ProxyProfileID: &pid}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// 绑定成功后再停用方案 → 发送必须失败（Fail-Closed 不回退直连）。
	if _, err := s.Writer.Exec("UPDATE ProxyProfiles SET IsEnabled=0 WHERE Id=?", profileID); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Get(upstream.URL); err == nil {
		t.Fatal("停用方案必须发送失败（Fail-Closed）")
	}
}

// ---- 转发解析 ----

func TestResolveForwardPrecedence(t *testing.T) {
	s := newTestStore(t)
	seedAccount(t, s, "codex", accID)
	enableProxyProfiles(t, s)
	seedProxyProfile(t, s, profileID, "clash", "http://127.0.0.1:7890", true)
	ctx := context.Background()
	account := AccountIdentity{ProviderKey: "codex", AccountID: accID}

	// 1) 账号 Direct 优先于站点选择器。
	if _, err := s.Set(ctx, account, AccountNetworkSelection{Mode: ModeDirect}, nil); err != nil {
		t.Fatal(err)
	}
	res, err := s.ResolveForward(ctx, ForwardRequestInput{
		AccountIdentity: &account, EgressProxyURL: "http://ignored:1",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Configuration.Mode != ModeDirect {
		t.Fatalf("账号策略应优先: %+v", res.Configuration)
	}

	// 2) 账号回 Legacy → 站点 None → Direct。
	if err := s.Delete(ctx, account, nil); err != nil {
		t.Fatal(err)
	}
	res, err = s.ResolveForward(ctx, ForwardRequestInput{AccountIdentity: &account, EgressProxyURL: "None"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Configuration.Mode != ModeDirect {
		t.Fatalf("站点 None 应 Direct: %+v", res.Configuration)
	}

	// 3) 站点 profile: 引用 → 账号解析链。
	res, err = s.ResolveForward(ctx, ForwardRequestInput{
		AccountIdentity: &account, EgressProxyURL: "profile:" + profileID,
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Configuration.Mode != ModeProxyProfile || res.Configuration.ProxyEndpoint == nil {
		t.Fatalf("profile 引用应解析方案: %+v", res.Configuration)
	}

	// 4) legacy Key 大小写不敏感。
	res, err = s.ResolveForward(ctx, ForwardRequestInput{AccountIdentity: &account, EgressProxyURL: "CLASH"})
	if err != nil {
		t.Fatal(err)
	}
	if res.Configuration.Mode != ModeProxyProfile {
		t.Fatalf("legacy Key 应命中方案: %+v", res.Configuration)
	}

	// 5) legacy 完整 URL → 指纹身份 + 凭据。
	res, err = s.ResolveForward(ctx, ForwardRequestInput{
		AccountIdentity: &account, EgressProxyURL: "http://u:p@1.2.3.4:8080",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Configuration.Mode != ModeProxyProfile || res.Configuration.ProxyProfileID == "" ||
		res.Configuration.Credentials == nil || res.Configuration.Credentials.UserName != "u" {
		t.Fatalf("legacy URL 应指纹身份+凭据: %+v", res.Configuration)
	}

	// 6) 无账号 + 无选择器 + 开关开 → OrdinaryLegacy。
	res, err = s.ResolveForward(ctx, ForwardRequestInput{})
	if err != nil {
		t.Fatal(err)
	}
	if res.Configuration.Mode != ModeLegacy || !res.OrdinaryLegacy || res.IsolationKey != "ordinary-forward" {
		t.Fatalf("普通默认应 OrdinaryLegacy: %+v", res)
	}

	// 7) 身份冲突拒绝。
	other := AccountIdentity{ProviderKey: "codex", AccountID: "55555555-5555-5555-5555-555555555555"}
	_, err = s.ResolveForward(ctx, ForwardRequestInput{
		AccountIdentity: &account,
		NetworkContext:  &NetworkOperationContext{Account: &other, IsolationKey: "x"},
	})
	var pe *PolicyError
	if !errors.As(err, &pe) || pe.Code != "account_network_identity_conflict" {
		t.Fatalf("身份冲突应拒绝: %v", err)
	}
}

func mustParseURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	u, err := urlParseAbsolute(raw)
	if err != nil {
		t.Fatal(err)
	}
	return u
}

// SetInTx / DeleteInTx（对齐 SetInTransactionAsync / DeleteInTransactionAsync）：
// 在调用方的事务内写入/删除，不管理事务生命周期；校验与独立事务路径一致。
func TestPolicyStoreInTx(t *testing.T) {
	s := newTestStore(t)
	seedAccount(t, s, "codex", accID)
	ctx := context.Background()
	identity := AccountIdentity{ProviderKey: "codex", AccountID: accID}

	// 事务内写入：提交前对其它连接不可见，提交后可见。
	tx, err := s.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	state, err := s.SetInTx(ctx, tx, identity, AccountNetworkSelection{Mode: ModeDirect}, nil, nil)
	if err != nil || state.Selection.Mode != ModeDirect || state.Revision == nil {
		t.Fatalf("SetInTx: %+v %v", state, err)
	}
	if before, _ := s.GetState(ctx, identity); before.Selection.Mode != ModeLegacy {
		t.Fatalf("提交前不应可见: %+v", before.Selection)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if after, _ := s.GetState(ctx, identity); after.Selection.Mode != ModeDirect {
		t.Fatalf("提交后应可见: %+v", after.Selection)
	}

	// 事务内删除后回滚：策略保留。
	tx, err = s.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteInTx(ctx, tx, identity, nil); err != nil {
		t.Fatal(err)
	}
	_ = tx.Rollback()
	if kept, _ := s.GetState(ctx, identity); kept.Selection.Mode != ModeDirect {
		t.Fatalf("回滚后策略应保留: %+v", kept.Selection)
	}

	// 校验：账号不存在 / 非法选择 / 非法身份 / revision 冲突，均不写入。
	tx, err = s.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		name string
		call func() error
	}{
		{"账号不存在", func() error {
			_, e := s.SetInTx(ctx, tx, AccountIdentity{ProviderKey: "codex", AccountID: "11111111-1111-1111-1111-111111111111"}, AccountNetworkSelection{Mode: ModeDirect}, nil, nil)
			return e
		}},
		{"非法选择", func() error {
			_, e := s.SetInTx(ctx, tx, identity, AccountNetworkSelection{Mode: 9}, nil, nil)
			return e
		}},
		{"代理方案缺 Id", func() error {
			_, e := s.SetInTx(ctx, tx, identity, AccountNetworkSelection{Mode: ModeProxyProfile}, nil, nil)
			return e
		}},
		{"非法身份", func() error {
			_, e := s.SetInTx(ctx, tx, AccountIdentity{ProviderKey: "nope", AccountID: accID}, AccountNetworkSelection{Mode: ModeDirect}, nil, nil)
			return e
		}},
		{"revision 冲突", func() error {
			current, _ := s.GetState(ctx, identity)
			wrong := "stale-" + *current.Revision
			_, e := s.SetInTx(ctx, tx, identity, AccountNetworkSelection{Mode: ModeLegacy}, &wrong, nil)
			return e
		}},
		{"删除账号不存在", func() error {
			return s.DeleteInTx(ctx, tx, AccountIdentity{ProviderKey: "codex", AccountID: "11111111-1111-1111-1111-111111111111"}, nil)
		}},
		{"删除 revision 冲突", func() error { return s.DeleteInTx(ctx, tx, identity, ptrStr("stale")) }},
	}
	for _, c := range cases {
		if err := c.call(); err == nil {
			t.Errorf("%s 应报错", c.name)
		} else {
			var pe *PolicyError
			if !errors.As(err, &pe) {
				t.Errorf("%s 应为 PolicyError: %v", c.name, err)
			}
		}
	}
	_ = tx.Rollback()
	if kept, _ := s.GetState(ctx, identity); kept.Selection.Mode != ModeDirect {
		t.Fatalf("失败路径不得改写策略: %+v", kept.Selection)
	}

	// 事务内删除并提交：回到 Legacy。
	tx, err = s.Writer.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteInTx(ctx, tx, identity, nil); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if gone, _ := s.GetState(ctx, identity); gone.Selection.Mode != ModeLegacy {
		t.Fatalf("提交后应回 Legacy: %+v", gone.Selection)
	}
}

func ptrStr(s string) *string { return &s }

func TestTransportPoolSocks5Credentials(t *testing.T) {
	pool, err := NewTransportPool(4)
	if err != nil {
		t.Fatal(err)
	}
	ep, _ := url.Parse("socks5://127.0.0.1:10808")
	cfg := ResolvedConfiguration{
		Mode:            ModeProxyProfile,
		ProxyProfileID:  "44444444-4444-4444-4444-444444444444",
		ProfileRevision: 1,
		ProxyEndpoint:   ep,
		Credentials:     &ProxyCredentials{UserName: "alice", Password: "secret"},
	}
	client := pool.createClient(cfg)
	tr, ok := client.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		t.Fatalf("expected *http.Transport with Proxy")
	}
	dummyReq, _ := http.NewRequest(http.MethodGet, "https://example.com", nil)
	gotURL, err := tr.Proxy(dummyReq)
	if err != nil || gotURL == nil || gotURL.User == nil {
		t.Fatalf("expected socks5 proxy URL with userinfo, got %v err=%v", gotURL, err)
	}
	pw, ok := gotURL.User.Password()
	if gotURL.User.Username() != "alice" || !ok || pw != "secret" {
		t.Fatalf("unexpected socks5 credentials: %v", gotURL.User)
	}
}

func TestPolicyBatchCamelCaseAndFeatureToggle(t *testing.T) {
	s := newTestStore(t)
	seedAccount(t, s, "codex", accID)
	enableProxyProfiles(t, s)
	if _, err := s.Writer.Exec("UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	p, err := New(s, s.Secrets, 4)
	if err != nil {
		t.Fatal(err)
	}
	r := chi.NewRouter()
	r.Route("/api/admin/oauth/network-policies", p.mountNetworkPolicies)

	// 1. batch 返回 camelCase 字段 success / errorCode / error。
	reqBody := `{"accounts":[{"providerKey":"codex","accountId":"` + accID + `"},{"providerKey":"codex","accountId":"99999999-9999-9999-9999-999999999999"}],"networkSelection":{"mode":1}}`
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/admin/oauth/network-policies/batch", strings.NewReader(reqBody)))
	if rec.Code != 200 {
		t.Fatalf("batch status=%d body=%s", rec.Code, rec.Body.String())
	}
	var parsed struct {
		Success bool `json:"success"`
		Data    struct {
			Succeeded int              `json:"succeeded"`
			Failed    int              `json:"failed"`
			Results   []map[string]any `json:"results"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.Data.Succeeded != 1 || parsed.Data.Failed != 1 || len(parsed.Data.Results) != 2 {
		t.Fatalf("unexpected batch counts: %+v", parsed.Data)
	}
	if v, ok := parsed.Data.Results[0]["success"].(bool); !ok || !v {
		t.Fatalf("expected camelCase success=true, got %+v", parsed.Data.Results[0])
	}
	if v, ok := parsed.Data.Results[1]["success"].(bool); !ok || v {
		t.Fatalf("expected camelCase success=false, got %+v", parsed.Data.Results[1])
	}
	if _, hasError := parsed.Data.Results[1]["error"]; !hasError {
		t.Fatalf("expected camelCase error field: %+v", parsed.Data.Results[1])
	}

	// 2. OAuth 功能总开关关闭时一律 404。
	if _, err := s.Writer.Exec("UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=0 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	rec404 := httptest.NewRecorder()
	r.ServeHTTP(rec404, httptest.NewRequest(http.MethodGet, "/api/admin/oauth/network-policies/capabilities", nil))
	if rec404.Code != http.StatusNotFound {
		t.Fatalf("expected 404 when oauth disabled, got %d body=%s", rec404.Code, rec404.Body.String())
	}
}
