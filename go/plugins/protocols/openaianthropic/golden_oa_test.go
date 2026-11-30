package openaianthropic

// G4.2 黄金回归：.NET 真实桥接器导出样本（dotnet-proto-oa.json OA 子集）
// 请求/响应/流式序列三形态语义比对（core.PrepareRequestBody 分发 + AdaptResponse + 流式状态机）。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

type oaFixture struct {
	Name      string                   `json:"name"`
	Kind      string                   `json:"kind"`
	Client    string                   `json:"client"`
	Target    string                   `json:"target"`
	Model     string                   `json:"model"`
	Streaming bool                     `json:"streaming"`
	InTokens  int64                    `json:"inTokens"`
	Cached    int64                    `json:"cachedTokens"`
	OutTokens int64                    `json:"outTokens"`
	Override  string                   `json:"overrideEffort"`
	BaseURL   string                   `json:"baseUrl"`
	Rules     []core.CompatibilityRule `json:"rules"`
	IsPass    bool                     `json:"isPassthrough"`
	Input     string                   `json:"input"`
	Output    string                   `json:"output"`
	Inputs    []string                 `json:"inputs"`
	Outputs   []string                 `json:"outputs"`
}

// jsonEqual 解析两段 JSON（UseNumber 保精度）→ 深度相等比较（消除编码歧义）。
// wantStr 为 .NET 输出（含 \uXXXX 双层转义），需先还原为单层。
func jsonEqual(t *testing.T, wantStr, gotStr string) bool {
	t.Helper()
	// 解除 fixture 序列化的双层转义：.NET ToJsonString 输出 \uXXXX（unicode escape），
	// JsonSerializer 存入 fixture 时转义反斜杠为 \\uXXXX，Go 解析 fixture 后得到
	// 字面 \\uXXXX（反斜杠+uXXXX）。需去除一层反斜杠还原为 \uXXXX 才能正确解码。
	fixEscaped := func(s string) string {
		var sb strings.Builder
		for i := 0; i < len(s); i++ {
			if i+1 < len(s) && s[i] == '\\' && s[i+1] == '\\' {
				sb.WriteByte('\\')
				i++ // 跳过第二个反斜杠
			} else {
				sb.WriteByte(s[i])
			}
		}
		return sb.String()
	}
	wantStr = fixEscaped(wantStr)
	gotStr = fixEscaped(gotStr)
	var want, got any
	dw := json.NewDecoder(strings.NewReader(wantStr))
	dw.UseNumber()
	dg := json.NewDecoder(strings.NewReader(gotStr))
	dg.UseNumber()
	if err := dw.Decode(&want); err != nil {
		return false
	}
	if err := dg.Decode(&got); err != nil {
		return false
	}
	stripVolatile(want)
	stripVolatile(got)
	return deepEqualNorm(want, got)
}

// stripVolatile 剥随机/易变字段（id 前缀随机、created/created_at 时间戳、model 差异）。
func stripVolatile(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if _, has := m["created"]; has {
		m["created"] = 0
	}
	if _, has := m["created_at"]; has {
		m["created_at"] = 0
	}
	if _, has := m["model"]; has {
		m["model"] = "<model>"
	}
	if id, ok := m["id"].(string); ok {
		if strings.HasPrefix(id, "msg_") || strings.HasPrefix(id, "chatcmpl-") ||
			strings.HasPrefix(id, "resp_") {
			m["id"] = "<id>"
		}
	}
	if v, ok := m["item_id"].(string); ok && v != "" {
		m["item_id"] = "<item_id>"
	}
	for k, child := range m {
		switch ct := child.(type) {
		case map[string]any:
			stripVolatile(ct)
		case []any:
			for i, item := range ct {
				stripVolatile(item)
				ct[i] = item
			}
			m[k] = ct
		}
	}
}

// deepEqualNorm 规范化数字后深度比较。
func deepEqualNorm(a, b any) bool {
	na, aIsNum := a.(json.Number)
	nb, bIsNum := b.(json.Number)
	if aIsNum && bIsNum {
		fa, e1 := na.Float64()
		fb, e2 := nb.Float64()
		if e1 == nil && e2 == nil {
			return fa == fb
		}
		return na == nb
	}
	am, aOk := a.(map[string]any)
	bm, bOk := b.(map[string]any)
	if aOk && bOk {
		if len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			bv, ok := bm[k]
			if !ok || !deepEqualNorm(v, bv) {
				return false
			}
		}
		return true
	}
	as, aIsS := a.([]any)
	bs, bIsS := b.([]any)
	if aIsS && bIsS {
		if len(as) != len(bs) {
			return false
		}
		for i := range as {
			if !deepEqualNorm(as[i], bs[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}

func TestGoldenOA(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/dotnet-proto-oa.json")
	if err != nil {
		t.Skipf("黄金夹具缺失: %v", err)
	}
	var all []oaFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	reg := Registry()
	goldenRan := 0
	for _, fx := range all {
		name := fx.Name
		isOA := strings.Contains(name, "o2a") || strings.Contains(name, "a2o") ||
			name == "resp_o2a_nonstream" || name == "resp_a2o_nonstream" ||
			name == "stream_o2a_sequence"
		if !isOA {
			continue
		}
		fx := fx
		goldenRan++
		t.Run(name, func(t *testing.T) {
			switch fx.Kind {
			case "req":
				got := core.PrepareRequestBody(&core.TransformRequestInput{
					ClientProtocol:     fx.Client,
					TargetProtocol:     fx.Target,
					RequestBody:        []byte(fx.Input),
					TargetModelName:    fx.Model,
					EnableStreaming:    fx.Streaming,
					TargetBaseURL:      fx.BaseURL,
					CompatibilityRules: fx.Rules,
					IsPassthrough:      fx.IsPass,
					Converters:         reg,
				})
				if !jsonEqual(t, fx.Output, string(got)) {
					t.Fatalf("请求语义不一致:\n want = %s\n got  = %s", fx.Output, string(got))
				}
			case "resp":
				got, err := reg.AdaptResponse(fx.Client, fx.Target, []byte(fx.Input), fx.Streaming,
					fx.Model, fx.InTokens, fx.Cached, fx.OutTokens, nil)
				if err != nil {
					t.Fatalf("AdaptResponse: %v", err)
				}
				if !jsonEqual(t, fx.Output, string(got)) {
					t.Fatalf("响应语义不一致:\n want = %s\n got  = %s", fx.Output, string(got))
				}
			case "stream":
				st := NewStreamState()
				var gotEvents []string
				if ev := st.BuildStreamStart(fx.Model); ev != "" {
					gotEvents = append(gotEvents, ev)
				}
				for _, ch := range fx.Inputs {
					if ev := st.ConvertChunk(ch); ev != "" {
						gotEvents = append(gotEvents, ev)
					}
				}
				if ev := st.Complete(); ev != "" {
					gotEvents = append(gotEvents, ev)
				}
				compareEventSequences(t, fx.Outputs, gotEvents)
			}
		})
	}
	if goldenRan != 13 {
		t.Fatalf("样本数不符: 期望 %d，实际 %d（过滤条件写错会静默少测）", 13, goldenRan)
	}
}

// compareEventSequences 事件逐条比对：event 类型 + data 语义（剥随机 id）。
func compareEventSequences(t *testing.T, want, got []string) {
	t.Helper()
	strip := func(ev string) (string, string) {
		lines := strings.Split(strings.TrimRight(ev, "\n"), "\n")
		var eventType, data string
		for _, l := range lines {
			if strings.HasPrefix(l, "event: ") {
				eventType = strings.TrimPrefix(l, "event: ")
			} else if strings.HasPrefix(l, "data: ") {
				data = strings.TrimPrefix(l, "data: ")
			}
		}
		var v any
		if json.Unmarshal([]byte(data), &v) == nil {
			stripIDs(v)
			b, _ := json.Marshal(v)
			data = string(b)
		}
		return eventType, data
	}
	if len(want) != len(got) {
		t.Fatalf("事件数不一致: want %d got %d\nwant=%v\ngot=%v", len(want), len(got), want, got)
	}
	for i := range want {
		we, wd := strip(want[i])
		ge, gd := strip(got[i])
		if we != ge || wd != gd {
			t.Fatalf("事件 %d 不一致:\n want = %s %s\n got  = %s %s", i, we, wd, ge, gd)
		}
	}
}

// stripIDs 剥随机标识（message_start.id / content_block_start.tool_use.id / tool_calls.id）。
func stripIDs(v any) {
	switch t := v.(type) {
	case map[string]any:
		if _, ok := t["created"]; ok {
			t["created"] = 0
		}
		if id, ok := t["id"].(string); ok {
			if strings.Contains(id, "chatcmpl-") || strings.HasPrefix(id, "msg_") {
				t["id"] = "<id>"
			}
		}
	}
	switch t := v.(type) {
	case map[string]any:
		if id, ok := t["id"].(string); ok {
			if strings.HasPrefix(id, "msg_") || strings.HasPrefix(id, "toolu_") ||
				strings.HasPrefix(id, "call_") || strings.HasPrefix(id, "chatcmpl") {
				t["id"] = "<id>"
			}
		}
		if msg, ok := t["message"].(map[string]any); ok {
			if _, has := msg["id"]; has {
				msg["id"] = "<id>"
			}
		}
		if cb, ok := t["content_block"].(map[string]any); ok {
			if _, has := cb["id"]; has {
				cb["id"] = "<id>"
			}
		}
		if delta, ok := t["delta"].(map[string]any); ok {
			_ = delta
		}
		for _, child := range t {
			stripIDs(child)
		}
	case []any:
		for _, item := range t {
			stripIDs(item)
		}
	}
}
