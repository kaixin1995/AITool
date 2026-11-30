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
