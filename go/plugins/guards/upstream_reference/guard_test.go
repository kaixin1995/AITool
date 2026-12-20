package upstream_reference

// G5.3 单元测试：请求解析形状 / 提交-解析生命周期 / 冲突墓碑 / 到期。

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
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

func TestCodexNamespacedFunctionCallOutput(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()

	// Codex 0.171 alpha namespace 工具：使用 name (+namespace) 关联，无 call_id。
	if res, err := g.ResolveRequest(ctx, "scope-a", `{"input":[{"type":"function_call_output","id":"fco_1","name":"codex_apps_open_page","namespace":"agent","output":"{\"page_id\":null}"}]}`); err != nil || res != nil {
		t.Fatalf("namespaced function_call_output 应放行: res=%+v err=%v", res, err)
	}
	// call_id 单独或与 namespace 混用仍放行。
	if res, err := g.ResolveRequest(ctx, "scope-a", `{"input":[{"type":"function_call_output","id":"fco_1","call_id":"call_1","output":"done"}]}`); err != nil || res != nil {
		t.Fatalf("call_id 单独形状应放行: err=%v", err)
	}
	if res, err := g.ResolveRequest(ctx, "scope-a", `{"input":[{"type":"function_call_output","id":"fco_1","call_id":"call_1","name":"exec","namespace":"agent","output":"done"}]}`); err != nil || res != nil {
		t.Fatalf("call_id + name/namespace 混合形状应放行: err=%v", err)
	}

	// 四类回归拒绝：无 output 载荷、无关联键、未知字段、非字符串 namespace。
	badCases := []string{
		`{"type":"function_call_output","id":"fco_1","name":"exec","namespace":"agent"}`,
		`{"type":"function_call_output","id":"fco_1","output":"done"}`,
		`{"type":"function_call_output","id":"fco_1","name":"exec","output":"done","unknown":"secret-value"}`,
		`{"type":"function_call_output","id":"fco_1","namespace":42,"output":"done"}`,
	}
	for _, item := range badCases {
		_, err := g.ResolveRequest(ctx, "scope-a", `{"input":[`+item+`]}`)
		var re *ReferenceError
		if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
			t.Fatalf("预期 invalid_reference_shape (%s), got %v", item, err)
		}
	}
}

func TestUnknownFamilyPolicyWarnAndSecurityLocks(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()

	// 1. warn 放行并收集消毒家族标签
	res, err := g.ResolveRequestDetailed(ctx, "scope-a",
		`{"input":[{"type":"function_call_output_v3","id":"fco-new-1","name":"browser_open","namespace":"agent","output":"ok"}]}`,
		PolicyWarn)
	if err != nil || res.Restriction != nil || len(res.UnknownFamilies) != 1 {
		t.Fatalf("warn 策略应放行并收集家族: res=%+v err=%v", res, err)
	}
	fam := res.UnknownFamilies[0]
	if fam.Type != "function_call_output_v3" || !slices.Equal(fam.Fields, []string{"id", "name", "namespace", "output", "type"}) {
		t.Fatalf("未知家族标签不匹配: %+v", fam)
	}

	// 2. 他方账本已拥有的 id 即使 warn 策略也硬拒
	ownerB := testCtx()
	ownerB.ClientScope = "scope-b"
	if err := g.CommitOutput(ctx, ownerB, `{"output":[{"id":"victim-item"}]}`, true); err != nil {
		t.Fatal(err)
	}
	_, err = g.ResolveRequestDetailed(ctx, "scope-a",
		`{"input":[{"type":"function_call_output_v3","id":"victim-item","output":"ok"}]}`, PolicyWarn)
	var re *ReferenceError
	if !errAs(err, &re) || re.Code != "reference_owner_mismatch" || !strings.Contains(re.Diagnostic, "unknown_family_foreign_id") || strings.Contains(re.Diagnostic, "victim-item") {
		t.Fatalf("跨 scope 冒充 id 应硬拒且不泄漏原值: %v", err)
	}

	// 3. 不在账本或本 scope 自有的 id 在 warn 下放行
	ownerA := testCtx()
	ownerA.ClientScope = "scope-a"
	if err := g.CommitOutput(ctx, ownerA, `{"output":[{"id":"mine-1"}]}`, true); err != nil {
		t.Fatal(err)
	}
	if r1, err := g.ResolveRequestDetailed(ctx, "scope-a", `{"input":[{"type":"widget_call","id":"pre-deploy-1","output":"ok"}]}`, PolicyWarn); err != nil || len(r1.UnknownFamilies) != 1 {
		t.Fatalf("账本未命中应在 warn 放行: %+v %v", r1, err)
	}
	if r2, err := g.ResolveRequestDetailed(ctx, "scope-a", `{"input":[{"type":"widget_call","id":"mine-1","output":"ok"}]}`, PolicyWarn); err != nil || len(r2.UnknownFamilies) != 1 {
		t.Fatalf("本 scope 自有应在 warn 放行: %+v %v", r2, err)
	}

	// 4. reject 策略维持旧行为 (invalid_reference_shape)
	_, err = g.ResolveRequestDetailed(ctx, "scope-a", `{"input":[{"type":"function_call_output_v3","id":"fco-1","output":"ok"}]}`, PolicyReject)
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" || !strings.Contains(re.Diagnostic, "input[0]") || strings.Contains(re.Diagnostic, "fco-1") {
		t.Fatalf("reject 应拒绝且脱敏: %v", err)
	}

	// 5. 安全面回归锁：已知家族缺载荷在 warn/reject 下均拒绝
	for _, pol := range []UnknownItemPolicy{PolicyWarn, PolicyReject} {
		for _, payload := range []string{
			`{"input":[{"type":"reasoning","id":"rs-smuggle"}]}`,
			`{"input":[{"type":"function_call","id":"fc-smuggle"}]}`,
		} {
			_, err = g.ResolveRequestDetailed(ctx, "scope-a", payload, pol)
			if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
				t.Fatalf("已知家族缺载荷在策略 %d 下必须拒绝 (%s): %v", pol, payload, err)
			}
		}
	}

	// 6. 标签字符集消毒，值绝不进入遥测
	res, err = g.ResolveRequestDetailed(ctx, "scope-a",
		`{"input":[{"type":"Evil Type/Name!","id":"x","weird field":"secret-value","another_one":42}]}`, PolicyWarn)
	if err != nil || len(res.UnknownFamilies) != 1 {
		t.Fatalf("非法标签应降级为 unknown 放行: %+v %v", res, err)
	}
	rawFam, _ := json.Marshal(res.UnknownFamilies[0])
	if res.UnknownFamilies[0].Type != "unknown" || !slices.Contains(res.UnknownFamilies[0].Fields, "unknown") ||
		strings.Contains(string(rawFam), "secret-value") || strings.Contains(string(rawFam), "Evil") || strings.Contains(string(rawFam), "weird field") {
		t.Fatalf("消毒失败或泄漏敏感值: %s", string(rawFam))
	}

	// 7. 真实 Codex 混合历史 golden：warn 放行，reject 拦截
	mixed := `{"input":[
		{"type":"additional_tools","id":"at_1","role":"developer","tools":[{"type":"namespace","name":"functions","tools":[]}]},
		{"type":"message","id":"msg_1","role":"user","content":[{"type":"input_text","text":"hi"}]},
		{"type":"reasoning","id":"rs_1","summary":[{"type":"summary_text","text":"hmm"}],"encrypted_content":"opaque"},
		{"type":"custom_tool_call","id":"ct_1","call_id":"call_1","name":"exec","input":"1+1"},
		{"type":"custom_tool_call_output","id":"cto_1","call_id":"call_1","output":"2"},
		{"type":"function_call_output","id":"fco_1","name":"codex_apps_open_page","namespace":"agent","output":"{\"page_id\":null}"},
		{"type":"future_thing","id":"ft_1","payload":"anything"}
	]}`
	res, err = g.ResolveRequestDetailed(ctx, "scope-a", mixed, PolicyWarn)
	if err != nil || res.Restriction != nil || len(res.UnknownFamilies) != 1 || res.UnknownFamilies[0].Type != "future_thing" {
		t.Fatalf("Codex 混合历史 warn 失败: %+v err=%v", res, err)
	}
	_, err = g.ResolveRequest(ctx, "scope-a", mixed)
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
		t.Fatalf("Codex 混合历史在默认 ResolveRequest(Reject) 下应拒绝: %v", err)
	}
}

func TestInlinePassthroughMetadataAndTwoLayerCompatibility(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()

	// 1. 第一层：deepseek-harness 真实双 reasoning + message + function_call 携带
	// metadata 与 internal_chat_message_metadata_passthrough（含 null 值）：
	// PolicyWarn 与 PolicyReject 均应作为标准合法内联项零告警通过。
	dshPayload := `{"model":"gpt-6.2-sol","store":false,"stream":true,"metadata":{"turn":"2"},"input":[
		{"role":"developer","content":"system prompt"},
		{"role":"user","content":[{"type":"input_text","text":"hello"}]},
		{
			"type":"reasoning",
			"id":"rs_0d01dadb5e62a258016b1bff64f74487d282b4d6f9fe6a8c1f",
			"content":[],
			"summary":[],
			"encrypted_content":"gAAAAABrG_9x_enc1",
			"internal_chat_message_metadata_passthrough":{"turn_id":"2663ab02-3a02-4d10-83f3-64dc1764b72b"},
			"metadata":{"turn_id":"2663ab02-3a02-4d10-83f3-64dc1764b72b"}
		},
		{
			"type":"reasoning",
			"id":"rs_0d01dadb5e62a258016b1bff71777087d28aa5ca8315ff0f8a",
			"content":[],
			"summary":[],
			"encrypted_content":"gAAAAABrG_9z_enc2",
			"internal_chat_message_metadata_passthrough":null,
			"metadata":{"turn_id":"2663ab02-3a02-4d10-83f3-64dc1764b72b"}
		},
		{
			"type":"message",
			"id":"msg_1",
			"role":"assistant",
			"phase":"commentary",
			"status":"completed",
			"content":[{"type":"output_text","text":"ok"}],
			"metadata":{"source":"dsh"},
			"internal_chat_message_metadata_passthrough":{"trace":"t1"}
		},
		{
			"type":"function_call",
			"id":"fc_1",
			"call_id":"call_1",
			"name":"botteam_submit",
			"arguments":"{}",
			"metadata":{"step":1}
		},
		{
			"type":"function_call_output",
			"id":"fco_1",
			"call_id":"call_1",
			"output":"done",
			"metadata":null
		}
	]}`
	for _, pol := range []UnknownItemPolicy{PolicyWarn, PolicyReject} {
		res, err := g.ResolveRequestDetailed(ctx, "scope-a", dshPayload, pol)
		if err != nil {
			t.Fatalf("第一层内联透传元数据在策略 %d 下应零告警通过: err=%v", pol, err)
		}
		if res.Restriction != nil || len(res.UnknownFamilies) != 0 {
			t.Fatalf("第一层内联透传元数据在策略 %d 下不应产生未知家族告警: %+v", pol, res)
		}
	}

	// 2. 第一层安全锁：非对象值、嵌套引用、item_reference / 无 type 纯 {id} 均严格拒绝。
	invalidMetaCases := []struct {
		name    string
		payload string
	}{
		{"metadata-string", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"metadata":"bad"}]}`},
		{"metadata-number", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"metadata":123}]}`},
		{"metadata-array", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"metadata":["a"]}]}`},
		{"metadata-bool", `{"input":[{"type":"message","id":"m1","role":"user","content":"hi","metadata":true}]}`},
		{"passthrough-string", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"internal_chat_message_metadata_passthrough":"bad"}]}`},
		{"passthrough-array", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"internal_chat_message_metadata_passthrough":[1,2]}]}`},
		{"nested-prev-id-in-metadata", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"metadata":{"previous_response_id":"resp_evil"}}]}`},
		{"nested-conv-in-passthrough", `{"input":[{"type":"reasoning","id":"rs_1","summary":[],"internal_chat_message_metadata_passthrough":{"nested":{"conversation":"conv_evil"}}}]}`},
		{"nested-item-ref-in-metadata", `{"input":[{"type":"message","id":"m1","role":"user","content":"hi","metadata":{"ref":{"type":"item_reference","id":"item_evil"}}}]}`},
		{"item-reference-with-metadata", `{"input":[{"type":"item_reference","id":"item_1","metadata":{"a":1}}]}`},
		{"typeless-id-with-metadata", `{"input":[{"id":"item_1","metadata":{"a":1}}]}`},
	}
	for _, tc := range invalidMetaCases {
		for _, pol := range []UnknownItemPolicy{PolicyWarn, PolicyReject} {
			_, err := g.ResolveRequestDetailed(ctx, "scope-a", tc.payload, pol)
			var re *ReferenceError
			if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
				t.Fatalf("安全锁用例 %s 在策略 %d 下必须返回 invalid_reference_shape, got %v", tc.name, pol, err)
			}
		}
	}

	// 3. 第二层：已知家族携带未来未知扩展字段。
	// 3a. 核心载荷齐全 + 未知扩展字段：Reject 严拒，Warn 放行且 KnownType=true（值绝不泄漏）。
	extKnown := `{"input":[{"type":"reasoning","id":"rs_ext_1","summary":[],"encrypted_content":"enc","future_vendor_hint":"secret-token-xyz"}]}`
	_, err := g.ResolveRequestDetailed(ctx, "scope-a", extKnown, PolicyReject)
	var re *ReferenceError
	if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
		t.Fatalf("PolicyReject 下已知家族未知扩展字段必须拒绝: %v", err)
	}
	resWarn, err := g.ResolveRequestDetailed(ctx, "scope-a", extKnown, PolicyWarn)
	if err != nil || resWarn.Restriction != nil || len(resWarn.UnknownFamilies) != 1 {
		t.Fatalf("PolicyWarn 下已知家族未知扩展字段应优雅放行并记录遥测: res=%+v err=%v", resWarn, err)
	}
	fam := resWarn.UnknownFamilies[0]
	if !fam.KnownType || fam.Type != "reasoning" || !slices.Contains(fam.Fields, "future_vendor_hint") {
		t.Fatalf("KnownType 或字段集合不匹配: %+v", fam)
	}
	rawFam, _ := json.Marshal(fam)
	if strings.Contains(string(rawFam), "secret-token-xyz") {
		t.Fatalf("遥测不得泄漏客户端字段值: %s", string(rawFam))
	}

	// 3b. 已知家族未知扩展字段命中他方 scope 账本 id 时，即使 PolicyWarn 也硬拒 reference_owner_mismatch。
	ownerB := testCtx()
	ownerB.ClientScope = "scope-b"
	if err := g.CommitOutput(ctx, ownerB, `{"output":[{"id":"victim-rs-1"}]}`, true); err != nil {
		t.Fatal(err)
	}
	_, err = g.ResolveRequestDetailed(ctx, "scope-a",
		`{"input":[{"type":"reasoning","id":"victim-rs-1","summary":[],"future_ext":"v1"}]}`, PolicyWarn)
	if !errAs(err, &re) || re.Code != "reference_owner_mismatch" || !strings.Contains(re.Diagnostic, "unknown_family_foreign_id") || strings.Contains(re.Diagnostic, "victim-rs-1") {
		t.Fatalf("已知家族未知扩展字段携带他方 id 必须硬拒且不泄漏 id: %v", err)
	}

	// 3c. 已知家族缺核心必需载荷（即使附带合法 metadata 或未知扩展字段），Reject/Warn 均闭失败。
	smuggleCases := []string{
		`{"input":[{"type":"reasoning","id":"rs-smuggle","metadata":{"turn_id":"t1"}}]}`,
		`{"input":[{"type":"reasoning","id":"rs-smuggle","future_ext":"v1"}]}`,
		`{"input":[{"type":"message","id":"msg-smuggle","future_ext":"v1"}]}`,
		`{"input":[{"type":"function_call","id":"fc-smuggle","metadata":{"a":1}}]}`,
	}
	for _, payload := range smuggleCases {
		for _, pol := range []UnknownItemPolicy{PolicyWarn, PolicyReject} {
			_, err := g.ResolveRequestDetailed(ctx, "scope-a", payload, pol)
			if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
				t.Fatalf("缺载荷引用走私在策略 %d 下必须闭失败 (%s): got %v", pol, payload, err)
			}
		}
	}

	// 3d. 真正未知家族在 PolicyWarn 下 KnownType 必须为 false。
	resUnk, err := g.ResolveRequestDetailed(ctx, "scope-a",
		`{"input":[{"type":"totally_new_item_v4","id":"tn_1","payload":"ok"}]}`, PolicyWarn)
	if err != nil || len(resUnk.UnknownFamilies) != 1 || resUnk.UnknownFamilies[0].Type != "totally_new_item_v4" || resUnk.UnknownFamilies[0].KnownType {
		t.Fatalf("真正未知家族 KnownType 应为 false: res=%+v err=%v", resUnk, err)
	}
}

func TestInlineOptionalNullFieldsAndNullableOutputCommit(t *testing.T) {
	g, _ := newGuard(t)
	ctx := context.Background()

	// 1. 已知内联条目携带可选 null 字段（phase/channel/status/end_turn/namespace/id=null）
	// 以及 reasoning.summary 携带扩展非引用字段时，PolicyWarn/PolicyReject 均零告警放行。
	nullablePayload := `{"model":"gpt-6.2-sol","store":false,"input":[
		{"type":"message","id":"msg_n1","role":"assistant","phase":null,"channel":null,"status":null,"end_turn":null,"content":[{"type":"output_text","text":"ok"}]},
		{"type":"reasoning","id":"rs_n1","status":null,"summary":[{"type":"summary_text","text":"step","annotations":[]}],"content":null,"encrypted_content":"enc_abc"},
		{"type":"function_call","id":null,"call_id":"call_1","name":"tool_a","namespace":null,"arguments":"{}","status":null},
		{"type":"function_call_output","id":"fco_n1","call_id":"call_1","name":null,"namespace":null,"output":"ok","status":null}
	]}`
	for _, pol := range []UnknownItemPolicy{PolicyWarn, PolicyReject} {
		res, err := g.ResolveRequestDetailed(ctx, "scope-a", nullablePayload, pol)
		if err != nil || res.Restriction != nil || len(res.UnknownFamilies) != 0 {
			t.Fatalf("可选 null 字段在策略 %d 下应零告警通过: res=%+v err=%v", pol, res, err)
		}
	}

	// 2. 安全锁回归：无 type 的 {"id": null} 与 summary 内嵌套 previous_response_id 仍必须被拒。
	for _, bad := range []string{
		`{"input":[{"id":null}]}`,
		`{"input":[{"type":"reasoning","id":"rs_bad","summary":[{"type":"summary_text","text":"x","previous_response_id":"resp_evil"}]}]}`,
		`{"input":[{"type":"function_call_output","id":"fco_bad","call_id":null,"name":null,"output":"ok"}]}`,
	} {
		_, err := g.ResolveRequestDetailed(ctx, "scope-a", bad, PolicyWarn)
		var re *ReferenceError
		if !errAs(err, &re) || re.Code != "invalid_reference_shape" {
			t.Fatalf("安全锁回归用例必须返回 invalid_reference_shape (%s), got %v", bad, err)
		}
	}

	// 3. 输出侧 CommitOutput 遇到上游返回 null/空 id 时安全跳过，不得炸断 200 SSE 流。
	ownerCtx := testCtx()
	for _, outEv := range []string{
		`{"type":"response.output_item.added","item":{"type":"message","id":null,"role":"assistant","content":[]}}`,
		`{"type":"response.output_item.done","item":{"type":"function_call","id":"","call_id":"c1","name":"f","arguments":"{}"}}`,
		`{"type":"response.completed","response":{"id":null,"status":"completed","output":[{"type":"message","id":null,"role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}}`,
	} {
		if err := g.CommitOutput(ctx, ownerCtx, outEv, true); err != nil {
			t.Fatalf("CommitOutput 对 null/空 id 应宽容跳过 (%s): %v", outEv, err)
		}
	}
}
