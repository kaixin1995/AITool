package core

// G4.1 黄金回归：.NET 8 真实转换器导出样本（dotnet-proto-core.json）→
// Go 语义比对（JSON 语义归一；随机值（guid/nanoid/timestamp）按存在性校验）。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type protoFixture struct {
	Name           string              `json:"name"`
	Client         string              `json:"client"`
	Target         string              `json:"target"`
	Model          string              `json:"model"`
	Streaming      bool                `json:"streaming"`
	OverrideEffort string              `json:"overrideEffort"`
	Rules          []CompatibilityRule `json:"rules"`
	BaseURL        string              `json:"baseUrl"`
	IsPassthrough  bool                `json:"isPassthrough"`
	Input          string              `json:"input"`
	Output         string              `json:"output"`
}

func loadProtoFixtures(t *testing.T) []protoFixture {
	t.Helper()
	data, err := os.ReadFile("../../../test/fixtures/dotnet-proto-core.json")
	if err != nil {
		t.Skipf("黄金夹具缺失: %v", err)
	}
	var out []protoFixture
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// canonicalJSON 语义归一（键序归一；UseNumber 保精度）。
func canonicalJSON(t *testing.T, s string) string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("样本非法 JSON: %v (%s)", err, s)
	}
	out, err := marshalCanon(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func marshalCanon(v any) ([]byte, error) {
	switch t := v.(type) {
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		// 排序
		for i := 1; i < len(keys); i++ {
			for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
				keys[j], keys[j-1] = keys[j-1], keys[j]
			}
		}
		var sb strings.Builder
		sb.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				sb.WriteByte(',')
			}
			kb, _ := json.Marshal(k)
			sb.Write(kb)
			sb.WriteByte(':')
			vb, err := marshalCanon(t[k])
			if err != nil {
				return nil, err
			}
			sb.Write(vb)
		}
		sb.WriteByte('}')
		return []byte(sb.String()), nil
	case []any:
		var sb strings.Builder
		sb.WriteByte('[')
		for i, item := range t {
			if i > 0 {
				sb.WriteByte(',')
			}
			vb, err := marshalCanon(item)
			if err != nil {
				return nil, err
			}
			sb.Write(vb)
		}
		sb.WriteByte(']')
		return []byte(sb.String()), nil
	case json.Number:
		return []byte(t.String()), nil
	default:
		return json.Marshal(v)
	}
}

// TestGoldenProtoCore 逐夹具回归（.NET 输出为权威）。
func TestGoldenProtoCore(t *testing.T) {
	for _, fx := range loadProtoFixtures(t) {
		t.Run(fx.Name, func(t *testing.T) {
			got := PrepareRequestBody(&TransformRequestInput{
				ClientProtocol:          fx.Client,
				TargetProtocol:          fx.Target,
				RequestBody:             []byte(fx.Input),
				TargetModelName:         fx.Model,
				EnableStreaming:         fx.Streaming,
				OverrideReasoningEffort: fx.OverrideEffort,
				TargetBaseURL:           fx.BaseURL,
				CompatibilityRules:      fx.Rules,
				IsPassthrough:           fx.IsPassthrough,
			})
			want := canonicalJSON(t, fx.Output)
			gotCanonical := canonicalJSON(t, string(got))
			if gotCanonical != want {
				t.Fatalf("语义不一致:\n  want = %s\n  got  = %s", want, gotCanonical)
			}
		})
	}
}

// 规则引擎路径剔除深探（a.b / a[].b / messages[] 双尝试）。
func TestStripPathDeep(t *testing.T) {
	input := `{"a":{"b":{"c":1},"keep":1},"messages":[{"role":"u","reasoning_content":"x"},{"role":"a","reasoning_content":"y"}],"top":2}`
	rules := []CompatibilityRule{{Op: "strip", Target: "reasoning_content", Scope: "all"}}
	out := ApplyCompatibilityProfile([]byte(input), rules, true)
	s := string(out)
	if strings.Contains(s, "reasoning_content") {
		t.Fatalf("messages[] reasoning_content 未剔除: %s", s)
	}
	if !strings.Contains(s, `"c":1`) || !strings.Contains(s, `"top":2`) {
		t.Fatalf("其余字段被误删: %s", s)
	}
	// 嵌套路径 a.b.c
	rules2 := []CompatibilityRule{{Op: "strip", Target: "a.b.c", Scope: "all"}}
	out2 := ApplyCompatibilityProfile([]byte(input), rules2, true)
	if strings.Contains(string(out2), `"c":1`) {
		t.Fatalf("嵌套路径未剔除: %s", out2)
	}
	if !strings.Contains(string(out2), `"keep":1`) {
		t.Fatal("兄弟字段应保留")
	}
}

// rename/default 引擎。
func TestRenameAndDefault(t *testing.T) {
	input := `{"model":"m","max_tokens":10,"messages":[]}`
	rules := []CompatibilityRule{
		{Op: "rename", From: "max_tokens", To: "max_completion_tokens", Scope: "all"},
		{Op: "default", Key: "temperature", Value: "0.5", Scope: "all"},
		{Op: "default", Key: "stream", Value: "false", Scope: "all"},
	}
	out := string(ApplyCompatibilityProfile([]byte(input), rules, true))
	if !strings.Contains(out, `"max_completion_tokens":10`) || strings.Contains(out, `"max_tokens"`) {
		t.Fatalf("rename 异常: %s", out)
	}
	if !strings.Contains(out, `"temperature":0.5`) || !strings.Contains(out, `"stream":false`) {
		t.Fatalf("default 异常: %s", out)
	}
	// 已存在字段不覆盖
	out2 := string(ApplyCompatibilityProfile([]byte(`{"temperature":0.9}`), rules, true))
	if !strings.Contains(out2, `"temperature":0.9`) {
		t.Fatal("default 不应覆盖已有值")
	}
}

// keep_reasoning 判定（scope 语义）。
func TestHasKeepReasoning(t *testing.T) {
	if !HasKeepReasoning([]CompatibilityRule{{Op: "keep_reasoning", Scope: "all"}}) {
		t.Fatal("all 应生效")
	}
	if !HasKeepReasoning([]CompatibilityRule{{Op: "keep_reasoning", Scope: "bridge"}}) {
		t.Fatal("bridge 应生效")
	}
	if HasKeepReasoning([]CompatibilityRule{{Op: "keep_reasoning", Scope: "passthrough"}}) {
		t.Fatal("passthrough 不应生效")
	}
	if HasKeepReasoning(nil) {
		t.Fatal("空规则不应生效")
	}
}

// Anthropic reasoning budget 钳制（max_tokens-1）与不足拒绝。
func TestReasoningBudgetClamp(t *testing.T) {
	out := ApplyReasoningEffort([]byte(`{"max_tokens":2000}`), "high", "Anthropic")
	if !strings.Contains(string(out), `"budget_tokens":1999`) || !strings.Contains(string(out), `"effort":"high"`) {
		t.Fatalf("budget 钳制异常: %s", out)
	}
	// max_tokens <= 1024：原样返回（.NET 抛 ProtocolConversionException →
	// Go 约定返回原体由调用方判定；拒发语义在入站层兜底）
	out2 := ApplyReasoningEffort([]byte(`{"max_tokens":500}`), "high", "Anthropic")
	if strings.Contains(string(out2), "thinking") {
		t.Fatalf("max_tokens 不足应拒绝注入 thinking: %s", out2)
	}
}

func TestNormalizeResponsesBodyStripsItemTransientMetadata(t *testing.T) {
	raw := `{
		"model": "gpt-6.2-sol",
		"metadata": {"client": "deepseek-harness", "session": "s-top"},
		"input": [
			{"role": "developer", "content": "sys"},
			{
				"type": "reasoning",
				"id": "rs_1",
				"summary": [],
				"content": [],
				"encrypted_content": "enc_1",
				"internal_chat_message_metadata_passthrough": {"turn_id": "t1"},
				"metadata": {"turn_id": "t1"}
			},
			{
				"type": "message",
				"id": "msg_1",
				"role": "assistant",
				"content": [{"type": "output_text", "text": "metadata inside text stays"}],
				"metadata": {"drop_me": true}
			},
			{
				"type": "function_call",
				"id": "fc_1",
				"call_id": "call_1",
				"name": "tool_a",
				"arguments": "{\"metadata\":{\"keep\":\"arg\"}}",
				"internal_chat_message_metadata_passthrough": {"drop": 1}
			},
			{
				"type": "function_call_output",
				"call_id": "call_1",
				"output": "{\"metadata\":\"keep_output\"}",
				"metadata": {"drop_output_meta": true}
			}
		],
		"tools": [
			{
				"type": "function",
				"name": "tool_a",
				"parameters": {
					"type": "object",
					"properties": {"metadata": {"type": "object"}}
				}
			}
		]
	}`

	// 1. 标准 OpenAI Responses 上游（isCodex=false）：
	// 仅删除 input[] 条目上的残留元数据，必须保留顶层 root["metadata"] 及 content/arguments/output/tools 内部结构。
	stdOut := NormalizeResponsesBody([]byte(raw), false, false)
	var stdRoot map[string]any
	if err := json.Unmarshal(stdOut, &stdRoot); err != nil {
		t.Fatalf("stdOut invalid json: %v", err)
	}
	topMeta, ok := stdRoot["metadata"].(map[string]any)
	if !ok || topMeta["client"] != "deepseek-harness" || topMeta["session"] != "s-top" {
		t.Fatalf("请求顶层 metadata 不得被删除: %+v", stdRoot["metadata"])
	}
	if store, ok := stdRoot["store"].(bool); !ok || store {
		t.Fatalf("应兜底 store=false, got %#v", stdRoot["store"])
	}
	items, ok := stdRoot["input"].([]any)
	if !ok || len(items) != 5 {
		t.Fatalf("input 长度异常: %+v", stdRoot["input"])
	}
	for idx, node := range items {
		obj := node.(map[string]any)
		if _, has := obj["metadata"]; has {
			t.Fatalf("input[%d] 条目级 metadata 未被剥离: %+v", idx, obj)
		}
		if _, has := obj["internal_chat_message_metadata_passthrough"]; has {
			t.Fatalf("input[%d] 条目级 internal_chat_message_metadata_passthrough 未被剥离: %+v", idx, obj)
		}
	}
	// 验证 content / arguments / output / tools 内部未被误改。
	if items[1].(map[string]any)["encrypted_content"] != "enc_1" {
		t.Fatalf("reasoning encrypted_content 应保留: %+v", items[1])
	}
	if items[3].(map[string]any)["arguments"] != `{"metadata":{"keep":"arg"}}` {
		t.Fatalf("function_call arguments 内部结构不得被改动: %+v", items[3])
	}
	if items[4].(map[string]any)["output"] != `{"metadata":"keep_output"}` {
		t.Fatalf("function_call_output output 内部结构不得被改动: %+v", items[4])
	}
	tools := stdRoot["tools"].([]any)
	toolProps := tools[0].(map[string]any)["parameters"].(map[string]any)["properties"].(map[string]any)
	if _, has := toolProps["metadata"]; !has {
		t.Fatalf("tools schema 内部名为 metadata 的属性不得被改动: %+v", toolProps)
	}

	// 2. Codex 上游（isCodex=true）：条目级残留元数据与 Codex 不支持的顶层 metadata 均被清理。
	codexOut := NormalizeResponsesBody([]byte(raw), true, false)
	var codexRoot map[string]any
	if err := json.Unmarshal(codexOut, &codexRoot); err != nil {
		t.Fatalf("codexOut invalid json: %v", err)
	}
	if _, has := codexRoot["metadata"]; has {
		t.Fatalf("Codex 顶层 metadata 应被移除")
	}
	for idx, node := range codexRoot["input"].([]any) {
		obj := node.(map[string]any)
		if _, has := obj["metadata"]; has {
			t.Fatalf("Codex input[%d] metadata 未剥离: %+v", idx, obj)
		}
		if _, has := obj["internal_chat_message_metadata_passthrough"]; has {
			t.Fatalf("Codex input[%d] passthrough 未剥离: %+v", idx, obj)
		}
	}

	// 3. 字符串 input 安全兼容不报错。
	strOut := NormalizeResponsesBody([]byte(`{"model":"m","metadata":{"k":"v"},"input":"hello"}`), false, false)
	var strRoot map[string]any
	if err := json.Unmarshal(strOut, &strRoot); err != nil {
		t.Fatalf("strOut invalid json: %v", err)
	}
	if strRoot["input"] != "hello" || strRoot["metadata"].(map[string]any)["k"] != "v" {
		t.Fatalf("字符串 input 与顶层 metadata 应完好保留: %+v", strRoot)
	}

	// 4. input[] 条目级可选 null 字段应在转发前省略，非 null 字段完整保留。
	nullRaw := `{
		"model": "gpt-6.2-sol",
		"input": [
			{
				"type": "reasoning",
				"id": null,
				"status": null,
				"encrypted_content": "enc_keep",
				"summary": [{"type": "summary_text", "text": "ok"}],
				"internal_chat_message_metadata_passthrough": {"k": 1},
				"metadata": {"m": 2}
			},
			{
				"type": "message",
				"id": "msg_keep",
				"role": "assistant",
				"status": "completed",
				"phase": null,
				"channel": null,
				"end_turn": null,
				"content": [{"type": "output_text", "text": "hi"}]
			},
			{
				"type": "function_call",
				"id": null,
				"call_id": "call_1",
				"name": "get_ping_status",
				"arguments": "{}",
				"namespace": null,
				"status": null
			}
		]
	}`
	nullOut := NormalizeResponsesBody([]byte(nullRaw), false, false)
	var nullRoot map[string]any
	if err := json.Unmarshal(nullOut, &nullRoot); err != nil {
		t.Fatalf("nullOut invalid json: %v", err)
	}
	nullItems := nullRoot["input"].([]any)
	r0 := nullItems[0].(map[string]any)
	for _, k := range []string{"id", "status", "metadata", "internal_chat_message_metadata_passthrough"} {
		if _, has := r0[k]; has {
			t.Fatalf("reasoning 可选 null/残留键 %q 应被省略: %+v", k, r0)
		}
	}
	if r0["encrypted_content"] != "enc_keep" {
		t.Fatalf("reasoning 非 null encrypted_content 应保留: %+v", r0)
	}
	r1 := nullItems[1].(map[string]any)
	if r1["id"] != "msg_keep" || r1["status"] != "completed" {
		t.Fatalf("message 非 null id/status 应保留: %+v", r1)
	}
	for _, k := range []string{"phase", "channel", "end_turn"} {
		if _, has := r1[k]; has {
			t.Fatalf("message 可选 null 键 %q 应被省略: %+v", k, r1)
		}
	}
	r2 := nullItems[2].(map[string]any)
	for _, k := range []string{"id", "namespace", "status"} {
		if _, has := r2[k]; has {
			t.Fatalf("function_call 可选 null 键 %q 应被省略: %+v", k, r2)
		}
	}
}
