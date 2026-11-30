package upstream_reference

// G5.3 单元测试：请求解析形状 / 提交-解析生命周期 / 冲突墓碑 / 到期。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func digestOf(id string) string {
	sum := sha256.Sum256([]byte(id))
	return hex.EncodeToString(sum[:])
}

func newGuard(t *testing.T) (*Guard, *OwnerStore) {
	t.Helper()
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "ref.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	store, err := NewOwnerStore(backend.Writer(), backend.Reader(), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return NewGuard(store), store
}

func testCtx() Context {
	ns := Namespace("responses", "https://api.openai.com")
	return Context{
		ClientScope:       "scope-1",
		Owner:             OwnerIdentity{ProviderKey: "codex", AccountID: "33333333-3333-3333-3333-333333333333"},
		UpstreamNamespace: ns,
	}
}

func TestResolveRequestShapes(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()

	// previous_response_id 单引用（存储无此引用 → unknown_reference）。
	_, err := g.ResolveRequest(ctx, "scope-1", `{"model":"m","previous_response_id":"resp_abc"}`)
	var re *ReferenceError
	if !errAs(err, &re) || re.Code != "unknown_reference" {
		t.Fatalf("未知引用应 unknown_reference: %v", err)
	}
	// 无引用 → 限制为 nil。
	res, err := g.ResolveRequest(ctx, "scope-1", `{"model":"m","input":"你好"}`)
	if err != nil || res != nil {
		t.Fatalf("无引用应 nil 限制: %v", err)
	}
	// item_reference 根级拒绝。
	_, err = g.ResolveRequest(ctx, "scope-1", `{"item_reference":{"id":"x"}}`)
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
		t.Fatalf("根级 item_reference 应拒绝: %v", err)
	}
	// 无 type 有 id 的对象视为引用（不可绕过归属）。
	_, err = g.ResolveRequest(ctx, "scope-1", `{"input":[{"id":"item_1"}]}`)
	if !errAs(err, &re) || re.Code != "unknown_reference" {
		t.Fatalf("无 type id 应视为引用: %v", err)
	}
	// 显式内联 message（id+payload 齐全）→ 无引用，透传。
	inline := `{"input":[{"type":"message","id":"msg_1","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`
	res, err = g.ResolveRequest(ctx, "scope-1", inline)
	if err != nil || res != nil {
		t.Fatalf("显式内联项应透传: %v", err)
	}
	// id-only 假装内联（缺 payload）→ 拒绝。
	bad := `{"input":[{"type":"message","id":"msg_1"}]}`
	_, err = g.ResolveRequest(ctx, "scope-1", bad)
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
		t.Fatalf("缺 payload 内联应拒绝: %v", err)
	}
	// 嵌套 previous_response_id 拒绝。
	nested := `{"input":[{"type":"function_call_output","id":"o1","call_id":"c1","output":{"previous_response_id":"x"}}]}`
	_, err = g.ResolveRequest(ctx, "scope-1", nested)
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
		t.Fatalf("嵌套引用应拒绝: %v", err)
	}
	// 重复键拒绝。
	dup := `{"model":"m","model":"m2"}`
	_, err = g.ResolveRequest(ctx, "scope-1", dup)
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
		t.Fatalf("重复键应拒绝: %v", err)
	}
	// additional_tools 的 tools 键内 conversation 参数名豁免。
	toolSchema := `{"input":[{"type":"additional_tools","id":"t1","role":"system","tools":[{"type":"function","name":"f","parameters":{"type":"object","properties":{"conversation":{"type":"string"}}}}]}]}`
	if _, err = g.ResolveRequest(ctx, "scope-1", toolSchema); err != nil {
		t.Fatalf("工具 schema 参数名豁免失败: %v", err)
	}
	// 非豁免位置的 conversation 键拒绝。
	nestedConv := `{"input":[{"type":"function_call_output","id":"o1","call_id":"c1","output":{"conversation":"x"}}]}`
	if _, err = g.ResolveRequest(ctx, "scope-1", nestedConv); err == nil {
		t.Fatal("非豁免嵌套 conversation 应拒绝")
	}
}

func TestCommitResolveLifecycle(t *testing.T) {
	g, store := newGuard(t)
	ctx := context.Background()
	ownerCtx := testCtx()

	// 提交响应 + 输出项引用（原生）。
	output := `{"id":"resp_1","object":"response","output":[{"type":"message","id":"msg_9","role":"assistant","content":[{"type":"output_text","text":"hi"}]}]}`
	if err := g.CommitOutput(ctx, ownerCtx, output, true); err != nil {
		t.Fatalf("提交失败: %v", err)
	}
	// 解析命中 → 限制返回。
	res, err := g.ResolveRequest(ctx, "scope-1", `{"previous_response_id":"resp_1","input":[{"id":"msg_9"}]}`)
	if err != nil {
		t.Fatalf("解析失败: %v", err)
	}
	if res == nil || res.OwnerProviderKey != "codex" || res.OwnerAccountID != "33333333-3333-3333-3333-333333333333" {
		t.Fatalf("限制错误: %+v", res)
	}
	// 同 owner 重提交不续期（到期时间不变）。
	var expires1 int64
	if err := store.Reader.QueryRow("SELECT ExpiresAtUtcTicks FROM UpstreamReferenceOwners WHERE LookupDigest=?", digestOf("resp_1")).Scan(&expires1); err != nil {
		t.Fatal(err)
	}
	time.Sleep(20 * time.Millisecond)
	if err := g.CommitOutput(ctx, ownerCtx, output, true); err != nil {
		t.Fatal(err)
	}
	var expires2 int64
	_ = store.Reader.QueryRow("SELECT ExpiresAtUtcTicks FROM UpstreamReferenceOwners WHERE LookupDigest=?", digestOf("resp_1")).Scan(&expires2)
	if expires1 != expires2 {
		t.Fatal("同 owner 提交不得续期")
	}

	// 不同 owner 提交同引用 → 墓碑 + 冲突。
	other := ownerCtx
	other.Owner = OwnerIdentity{ProviderKey: "kimi", AccountID: "55555555-5555-5555-5555-555555555555"}
	if err := g.CommitOutput(ctx, other, output, true); err == nil {
		t.Fatal("异 owner 提交必须冲突")
	}
	// 原 owner 再解析 → 冲突（墓碑粘滞）。
	_, err = g.ResolveRequest(ctx, "scope-1", `{"previous_response_id":"resp_1"}`)
	var re *ReferenceError
	if !errAs(err, &re) || re.Code != "reference_conflict" {
		t.Fatalf("墓碑后解析应冲突: %v", err)
	}
}

func TestExpiryAndSynthetic(t *testing.T) {
	backend, err := sqlite.Open(filepath.Join(t.TempDir(), "exp.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	_ = backend.InitializeDatabase(context.Background())
	shortTTL := 50 * time.Millisecond
	store, err := NewOwnerStore(backend.Writer(), backend.Reader(), &shortTTL, nil)
	if err != nil {
		t.Fatal(err)
	}
	g := NewGuard(store)
	ctx := context.Background()
	ownerCtx := testCtx()

	if err := g.CommitOutput(ctx, ownerCtx, `{"id":"resp_exp"}`, true); err != nil {
		t.Fatal(err)
	}
	// 到期后解析 → unknown_reference。
	time.Sleep(80 * time.Millisecond)
	_, err = g.ResolveRequest(ctx, "scope-1", `{"previous_response_id":"resp_exp"}`)
	var re *ReferenceError
	if !errAs(err, &re) || re.Code != "unknown_reference" {
		t.Fatalf("过期应 unknown_reference: %v", err)
	}

	// 合成引用（native=false）→ 提交成功但解析为 replay_required。
	if err := g.CommitOutput(ctx, ownerCtx, `{"id":"resp_synth"}`, false); err != nil {
		t.Fatal(err)
	}
	_, err = g.ResolveRequest(ctx, "scope-1", `{"previous_response_id":"resp_synth"}`)
	if !errAs(err, &re) || re.Code != "reference_replay_required" {
		t.Fatalf("合成引用应 replay_required: %v", err)
	}
}

func TestOutputCommitShapes(t *testing.T) {
	g, store := newGuard(t)
	ctx := context.Background()
	ownerCtx := testCtx()

	// 生命周期事件（response.created）扁平根收集。
	if err := g.CommitOutput(ctx, ownerCtx, `{"type":"response.created","id":"resp_ev","output":[]}`, true); err != nil {
		t.Fatalf("生命周期提交失败: %v", err)
	}
	// output_item.done 事件 → item 引用 + 压缩引用（native）。
	item := `{"type":"response.output_item.done","item":{"type":"compaction","id":"cmp_1","encrypted_content":"opaque-blob"}}`
	if err := g.CommitOutput(ctx, ownerCtx, item, true); err != nil {
		t.Fatalf("输出项提交失败: %v", err)
	}
	// 压缩 opaque 内容入库；自有容器前缀豁免（不提交）。
	localCompact := `{"type":"response.output_item.done","item":{"type":"compaction","id":"cmp_2","encrypted_content":"aitool-compact-v1:QUJD"}}`
	if err := g.CommitOutput(ctx, ownerCtx, localCompact, true); err != nil {
		t.Fatal(err)
	}
	var count int
	_ = store.Reader.QueryRow("SELECT COUNT(1) FROM UpstreamReferenceOwners WHERE Kind=?", KindCompaction).Scan(&count)
	if count != 1 {
		t.Fatalf("自有容器压缩应豁免: %d", count)
	}
	// delta 事件（非生命周期）不收集关联 id。
	delta := `{"type":"response.output_text.delta","id":"evt-corr","delta":"x"}`
	if err := g.CommitOutput(ctx, ownerCtx, delta, true); err != nil {
		t.Fatal(err)
	}
	// 代际校验：提交带代际、当前代际不同 → 冲突。
	fakeGen := "deadbeef"
	genCtx := ownerCtx
	genCtx.OwnerKeyGeneration = &fakeGen
	if err := g.CommitOutput(ctx, genCtx, `{"id":"resp_gen"}`, true); err == nil {
		t.Fatal("代际不匹配必须冲突")
	}
	// 非规范命名空间拒绝。
	badNS := ownerCtx
	badNS.UpstreamNamespace = "responses"
	if err := g.CommitOutput(ctx, badNS, `{"id":"resp_ns"}`, true); err == nil {
		t.Fatal("非规范命名空间必须拒绝")
	}
	// 约束回验：约束与 owner 不一致拒绝。
	mismatch := ownerCtx
	mismatch.Restriction = &Restriction{OwnerProviderKey: "kimi", OwnerAccountID: "x", UpstreamNamespace: ownerCtx.UpstreamNamespace}
	if err := g.CommitOutput(ctx, mismatch, `{"id":"resp_mm"}`, true); err == nil {
		t.Fatal("约束不一致必须拒绝")
	}
}

func errAs(err error, target **ReferenceError) bool {
	if e, ok := err.(*ReferenceError); ok {
		*target = e
		return true
	}
	return false
}
