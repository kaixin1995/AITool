package session_isolation

// G5.2 单元测试：派生器已知答案向量（独立实现交叉验证）+ 密钥自愈 + 捕获/应用语义。

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

// fixedKeySource 固定密钥（已知答案向量的密钥 = 32 字节 0xAB）。
type fixedKeySource struct{ key []byte }

func (f *fixedKeySource) ReadKey(context.Context) ([]byte, error) { return f.key, nil }

func fixedVectors(t *testing.T) *Deriver {
	t.Helper()
	key := make([]byte, 32)
	for i := range key {
		key[i] = 0xAB
	}
	return NewDeriver(&fixedKeySource{key: key})
}

// TestDeriverKnownAnswer 已知答案向量：node 独立实现计算（线格式交叉验证：
// 6 字段序 + 4 字节大端长度前缀 + 严格 UTF-8；GUID 混合端序 + 版本/变体位）。
func TestDeriverKnownAnswer(t *testing.T) {
	d := fixedVectors(t)
	ctx := context.Background()
	const (
		scope  = "test-scope"
		prov   = "codex"
		acc    = "33333333-3333-3333-3333-333333333333"
		domain = "session"
		seed   = "seed-1"
	)
	hex64, err := d.Derive(ctx, scope, prov, acc, domain, seed)
	if err != nil {
		t.Fatal(err)
	}
	if hex64 != "c79cea679a962469e70a279c879ba20517829c6d27dd93a774da6e9ce2c57714" {
		t.Fatalf("hex64 已知答案不符: %s", hex64)
	}
	int63, err := d.DerivePositiveInt63(ctx, scope, prov, acc, domain, seed)
	if err != nil {
		t.Fatal(err)
	}
	if int63 != "5160257003755807849" {
		t.Fatalf("int63 已知答案不符: %s", int63)
	}
	int64v, err := d.DeriveInt64(ctx, scope, prov, acc, domain, seed)
	if err != nil {
		t.Fatal(err)
	}
	if int64v != "-4063115033098967959" {
		t.Fatalf("int64 已知答案不符: %s", int64v)
	}
	uuid, err := d.DeriveUUID(ctx, scope, prov, acc, domain, seed)
	if err != nil {
		t.Fatal(err)
	}
	if uuid != "67ea9cc7-969a-6944-a70a-279c879ba205" {
		t.Fatalf("uuid 已知答案不符: %s", uuid)
	}
	// 派生确定性：同输入同输出。
	again, err := d.Derive(ctx, scope, prov, acc, domain, seed)
	if err != nil || again != hex64 {
		t.Fatal("派生必须确定性")
	}
	// 域隔离：不同 fieldDomain/账号/客户端 → 不同值。
	other, _ := d.Derive(ctx, scope, prov, acc, "conversation", seed)
	if other == hex64 {
		t.Fatal("域必须隔离")
	}
}

// TestDeriverValidation 输入校验（空白/GUID 空）。
func TestDeriverValidation(t *testing.T) {
	d := fixedVectors(t)
	ctx := context.Background()
	if _, err := d.Derive(ctx, " ", "codex", accIDTest, "session", "s"); err == nil {
		t.Fatal("空白 clientScope 必须拒绝")
	}
	if _, err := d.Derive(ctx, "s", "codex", "00000000-0000-0000-0000-000000000000", "session", "s"); err == nil {
		t.Fatal("空账号必须拒绝")
	}
	big := strings.Repeat("x", MaxFieldUTF8Bytes+1)
	if _, err := d.Derive(ctx, big, "codex", accIDTest, "session", "s"); err == nil {
		t.Fatal("超限字段必须拒绝")
	}
}

const accIDTest = "33333333-3333-3333-3333-333333333333"

// newKeyStoreTemp 临时库密钥存储。
func newKeyStoreTemp(t *testing.T) *KeyStore {
	t.Helper()
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "ks.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &KeyStore{Writer: backend.Writer(), Reader: backend.Reader()}
}

// TestKeyStoreSelfHealFresh 首次部署：读=轮换落库；再读稳定。
func TestKeyStoreSelfHealFresh(t *testing.T) {
	ks := newKeyStoreTemp(t)
	ctx := context.Background()
	key1, err := ks.ReadKey(ctx)
	if err != nil {
		t.Fatalf("首次读（自愈初始化）失败: %v", err)
	}
	if len(key1) != KeySizeBytes {
		t.Fatalf("密钥长度错误: %d", len(key1))
	}
	key2, err := ks.ReadKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if string(key1) != string(key2) {
		t.Fatal("再读必须稳定（不循环轮换）")
	}
	gen, err := ks.TryReadCurrentGeneration(ctx)
	if err != nil || gen == "" {
		t.Fatalf("代际读取失败: %v", err)
	}
	if gen != ComputeGeneration(key1) {
		t.Fatal("代际指纹不符")
	}
}

// TestKeyStoreRotateOnDamage 损伤自愈：篡改密文 → 轮换；标记指纹不符 → 轮换。
func TestKeyStoreRotateOnDamage(t *testing.T) {
	ks := newKeyStoreTemp(t)
	ctx := context.Background()
	key1, err := ks.ReadKey(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// 篡改 ProtectedKey（标记指纹不再匹配）。
	if _, err := ks.Writer.Exec("UPDATE SessionIsolationKeys SET ProtectedKey=? WHERE Id=1",
		"AAAA"+keyStoreStoredKey(t, ks)); err != nil {
		t.Fatal(err)
	}
	key2, err := ks.ReadKey(ctx)
	if err != nil {
		t.Fatalf("损伤自愈失败: %v", err)
	}
	if string(key1) == string(key2) {
		t.Fatal("损伤后必须轮换（新密钥）")
	}
	// 轮换后稳定。
	key3, err := ks.ReadKey(ctx)
	if err != nil || string(key2) != string(key3) {
		t.Fatal("轮换后必须稳定")
	}
}

func keyStoreStoredKey(t *testing.T, ks *KeyStore) string {
	t.Helper()
	var stored string
	if err := ks.Reader.QueryRow("SELECT ProtectedKey FROM SessionIsolationKeys WHERE Id=1").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	return stored
}

// TestCaptureSeeds 种子捕获优先级（body > 头 > 回退）。
func TestCaptureSeeds(t *testing.T) {
	ctx := Capture("scope", map[string]string{
		"Session-Id": "hdr-session",
		"Thread-Id":  "hdr-thread",
	}, `{"prompt_cache_key":"body-session"}`, "")
	if ctx.SessionSeed != "body-session" {
		t.Fatalf("body 种子应优先: %s", ctx.SessionSeed)
	}
	if ctx.ThreadSeed != "hdr-thread" {
		t.Fatalf("thread 头捕获失败: %s", ctx.ThreadSeed)
	}
	ctx2 := Capture("scope", map[string]string{"X-Claude-Code-Session-Id": "claude-hdr"}, "{}", "")
	if ctx2.SessionSeed != "claude-hdr" {
		t.Fatalf("Claude Code 头捕获失败: %s", ctx2.SessionSeed)
	}
	// legacy user_id 内嵌会话。
	ctx3 := Capture("scope", map[string]string{},
		`{"metadata":{"user_id":"user_abc_session_embedded-session"}}`, "")
	if ctx3.SessionSeed != "embedded-session" {
		t.Fatalf("legacy user_id 会话提取失败: %s", ctx3.SessionSeed)
	}
	// 全空 → 回退随机（非空）。
	ctx4 := Capture("scope", map[string]string{}, "{}", "")
	if ctx4.SessionSeed == "" {
		t.Fatal("回退种子必须非空")
	}
}

// TestApplyHeaderRewriting 头改写语义（Responses 主动生成 / WorkBuddy 豁免 / 结构化元数据）。
func TestApplyHeaderRewriting(t *testing.T) {
	ks := newKeyStoreTemp(t)
	svc := &Service{Deriver: NewDeriver(ks)}
	account := &AccountIdentity{ProviderKey: "codex", AccountID: accIDTest}
	ctx := Capture("scope", map[string]string{"Session-Id": "old"}, `{"prompt_cache_key":"pc"}`, "fallback")
	merged := map[string]string{"Session-Id": "old", "X-Session-Affinity": "old-aff", "User-Agent": "keep-me"}
	result, err := svc.Apply(context.Background(), ctx, account, "Responses", false, `{"model":"m","prompt_cache_key":"pc"}`, merged)
	if err != nil {
		t.Fatal(err)
	}
	if result.ForwardHeaders["Session-Id"] == "old" || result.ForwardHeaders["Session-Id"] == "" {
		t.Fatalf("Session-Id 应被派生改写: %s", result.ForwardHeaders["Session-Id"])
	}
	if result.ForwardHeaders["X-Session-Affinity"] == "old-aff" {
		t.Fatal("X-Session-Affinity 应被改写")
	}
	if result.ForwardHeaders["User-Agent"] != "keep-me" {
		t.Fatal("User-Agent 必须保持原样")
	}
	var body map[string]any
	if err := jsonUnmarshalInto(result.PreparedRequestBody, &body); err != nil {
		t.Fatal(err)
	}
	if body["prompt_cache_key"] != result.ForwardHeaders["Session-Id"] {
		t.Fatal("prompt_cache_key 应与 Session-Id 一致")
	}
	// 无账号 → 原样透传。
	passthrough, err := svc.Apply(context.Background(), ctx, nil, "OpenAI", false, `{"a":1}`, merged)
	if err != nil || passthrough.PreparedRequestBody != `{"a":1}` {
		t.Fatalf("无账号应透传: %v", err)
	}
}

// TestAntigravityEnvelope Antigravity 封套派生（sessionId int64 + 轨迹 UUID + labels 九键）。
func TestAntigravityEnvelope(t *testing.T) {
	ks := newKeyStoreTemp(t)
	svc := &Service{Deriver: NewDeriver(ks)}
	account := &AccountIdentity{ProviderKey: "google", AccountID: accIDTest}
	ctx := Capture("scope", map[string]string{}, "{}", "seed-x")
	body := `{"model":"gemini-3.7-flash","request":{"contents":[{"role":"user","parts":[{"text":"a"}]},{"role":"user","parts":[{"text":"b"}]}]}}`
	result, err := svc.Apply(context.Background(), ctx, account, "Gemini", true, body, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	var envelope struct {
		RequestID   string `json:"requestId"`
		UserAgent   string `json:"userAgent"`
		RequestType string `json:"requestType"`
		Request     struct {
			SessionID string            `json:"sessionId"`
			Labels    map[string]string `json:"labels"`
		} `json:"request"`
	}
	if err := jsonUnmarshalInto(result.PreparedRequestBody, &envelope); err != nil {
		t.Fatal(err)
	}
	if envelope.UserAgent != "antigravity" || envelope.RequestType != "agent" {
		t.Fatalf("封套字段错误: %+v", envelope)
	}
	if !strings.Contains(envelope.RequestID, "agent/") {
		t.Fatalf("requestId 形态错误: %s", envelope.RequestID)
	}
	labels := envelope.Request.Labels
	if labels == nil || labels["cascade_id"] == "" || labels["trajectory_id"] != labels["cascade_id"] ||
		labels["used_claude"] != "false" || labels["used_non_gemini_model"] != "false" {
		t.Fatalf("labels 九键错误: %+v", labels)
	}
	// 两轮用户轮 → last_step_index=1。
	if labels["last_step_index"] != "1" {
		t.Fatalf("步号错误: %s", labels["last_step_index"])
	}
	// 同种子重放 → 轨迹稳定（会话稳定 UUID 语义）。
	replay, err := svc.Apply(context.Background(), ctx, account, "Gemini", true, body, map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	var replayEnvelope struct {
		Request struct {
			Labels map[string]string `json:"labels"`
		} `json:"request"`
	}
	_ = jsonUnmarshalInto(replay.PreparedRequestBody, &replayEnvelope)
	if replayEnvelope.Request.Labels["trajectory_id"] != labels["trajectory_id"] {
		t.Fatal("轨迹必须随会话稳定")
	}
}

// TestScopeAffinity 亲和哈希确定性。
func TestScopeAffinity(t *testing.T) {
	a := ScopeAffinity("scope", "conv-1")
	b := ScopeAffinity("scope", "conv-1")
	c := ScopeAffinity("scope", "conv-2")
	if a == "" || a != b || a == c {
		t.Fatal("亲和哈希语义错误")
	}
	if ScopeAffinity("scope", "") != "" {
		t.Fatal("空会话键应返回空")
	}
}

// TestReferenceOwnerDerivation 引用归属派生（确定性 + 托管直通 + 动态头拒绝）。
func TestReferenceOwnerDerivation(t *testing.T) {
	ks := newKeyStoreTemp(t)
	svc := &Service{Deriver: NewDeriver(ks)}
	managed := &AccountIdentity{ProviderKey: "codex", AccountID: accIDTest}
	// 托管账号直通。
	derived, err := svc.DeriveReferenceOwner(context.Background(), managed, strPtrT("site-1"), nil, "cred", nil)
	if err != nil || derived.Owner != *managed || derived.KeyGeneration != "" {
		t.Fatalf("托管账号应直通: %+v %v", derived, err)
	}
	siteID := "site-1"
	credHeaders := map[string]string{"X-Api-Key": "vault-token", "User-Agent": "ignored"}
	d1, err := svc.DeriveReferenceOwner(context.Background(), nil, &siteID, nil, "cred", credHeaders)
	if err != nil {
		t.Fatal(err)
	}
	d2, err := svc.DeriveReferenceOwner(context.Background(), nil, &siteID, nil, "cred", credHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if d1.Owner.ProviderKey != "site" || d1.Owner.AccountID == "" || d1.Owner != d2.Owner {
		t.Fatalf("派生归属必须确定: %+v vs %+v", d1, d2)
	}
	// 凭据变化 → 归属变化。
	d3, err := svc.DeriveReferenceOwner(context.Background(), nil, &siteID, nil, "rotated", credHeaders)
	if err != nil || d3.Owner == d1.Owner {
		t.Fatal("凭据轮换必须改变归属")
	}
	// 动态模板头拒绝（非已知模板名的值含 ${…} 视为凭据类动态头）。
	_, err = svc.DeriveReferenceOwner(context.Background(), nil, &siteID, nil, "cred",
		map[string]string{"X-Custom-Selector": "${dynamic}"})
	if err == nil || !strings.Contains(err.Error(), "invalid_reference_context") {
		t.Fatalf("动态模板头必须拒绝: %v", err)
	}
}

func strPtrT(s string) *string { return &s }

func jsonUnmarshalInto(data string, dest any) error {
	return json.Unmarshal([]byte(data), dest)
}
