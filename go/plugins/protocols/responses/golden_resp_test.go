package responses

// G4.3 黄金回归：.NET Responses.cs 真实转换器导出样本（dotnet-proto-resp.json）。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type respFixture struct {
	Name      string   `json:"name"`
	Kind      string   `json:"kind"`
	Client    string   `json:"client"`
	Target    string   `json:"target"`
	Model     string   `json:"model"`
	Streaming bool     `json:"streaming"`
	InTokens  int64    `json:"inTokens"`
	Cached    int64    `json:"cachedTokens"`
	OutTokens int64    `json:"outTokens"`
	Input     string   `json:"input"`
	Output    string   `json:"output"`
	Inputs    []string `json:"inputs"`
	Outputs   []string `json:"outputs"`
}

func TestGoldenResponses(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/dotnet-proto-resp.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []respFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	for _, fx := range all {
		name := fx.Name
		isResp := strings.Contains(name, "c2r") || strings.Contains(name, "r2c") ||
			strings.Contains(name, "resp_c2r") || strings.Contains(name, "resp_r2c") ||
			name == "stream_c2r_sequence" || name == "stream_r2c_agg"
		if !isResp {
			continue
		}
		fx := fx
		t.Run(name, func(t *testing.T) {
			switch fx.Kind {
			case "req":
				var got []byte
				var err error
				if strings.EqualFold(fx.Client, "OpenAI") {
					got, err = ConvertChatRequestToResponses([]byte(fx.Input), fx.Model, fx.Streaming)
				} else {
					got, err = ConvertResponsesRequestToChat([]byte(fx.Input), fx.Model, fx.Streaming, false)
				}
				if err != nil {
					t.Fatalf("err: %v", err)
				}
				jsonAssertEqual(t, fx.Output, string(got))
			case "resp":
				if strings.TrimSpace(fx.Output) == "" {
					t.Skip(".NET 返回空（requestBody=null 转换失败约定）")
				}
				var got []byte
				var err error
				if strings.EqualFold(fx.Client, "Responses") && strings.EqualFold(fx.Target, "OpenAI") {
					// 上游 OpenAI → 客户端 Responses
					got, err = ConvertChatResponseToResponses([]byte(fx.Input), nil)
				} else {
					// 上游 Responses → 客户端 OpenAI
					got, err = ConvertResponsesResponseToChat([]byte(fx.Input), fx.Model, fx.InTokens, fx.Cached, fx.OutTokens)
				}
				if err != nil {
					t.Fatalf("err: %v", err)
				}
				jsonAssertEqual(t, fx.Output, string(got))
			case "stream":
				// Chat chunks → Responses events
				st := NewChatToResponsesState()
				st.Model = fx.Model
				var gotEvents []string
				for _, ch := range fx.Inputs {
					if ev := st.ConvertChunk(ch); ev != "" {
						gotEvents = append(gotEvents, ev)
					}
				}
				if ev := st.FlushChatResponsesCompletion(); ev != "" {
					gotEvents = append(gotEvents, ev)
				}
				if len(fx.Outputs) != len(gotEvents) {
					t.Fatalf("事件数不一致: want %d got %d", len(fx.Outputs), len(gotEvents))
				}
				gotAll := strings.Join(gotEvents, "")
				wantAll := strings.Join(fx.Outputs, "")
				compareStreamEvents(t, wantAll, gotAll)
			case "resp_stream_agg":
				// Responses SSE 聚合 → Chat chunks 聚合（G4.3 后续实现）
				t.Skip("流式聚合待 G4.3 后续实现")
			}
		})
	}
}

func stripVolatileStr(s string) string {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil {
		return s
	}
	stripVol(v)
	b, _ := json.Marshal(v)
	return string(b)
}

func stripVol(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		return
	}
	if _, has := m["created_at"]; has {
		m["created_at"] = 0
	}
	if _, has := m["created"]; has {
		m["created"] = 0
	}
	if id, ok := m["id"].(string); ok {
		if len(id) > 4 && (id[:4] == "msg_" || id[:5] == "resp_" || id[:9] == "chatcmpl-") {
			m["id"] = "<id>"
		}
	}
	if itemID, ok := m["item_id"].(string); ok {
		if itemID != "" {
			m["item_id"] = "<item_id>"
		}
	}
	for k, child := range m {
		stripVol(child)
		if arr, isArray := child.([]any); isArray {
			for i, item := range arr {
				stripVol(item)
				arr[i] = item
			}
			m[k] = arr
		}
	}
}

func jsonAssertEqual(t *testing.T, wantStr, gotStr string) {
	t.Helper()
	var want, got any
	if err := json.Unmarshal([]byte(wantStr), &want); err != nil {
		t.Fatalf("want 解析失败: %v", err)
	}
	if err := json.Unmarshal([]byte(gotStr), &got); err != nil {
		t.Fatalf("got 解析失败: %v\nwant=%s\ngot=%s", err, wantStr, gotStr)
	}
	stripVol(want)
	stripVol(got)
	if !deepEq(want, got) {
		wb, _ := json.Marshal(want)
		gb, _ := json.Marshal(got)
		t.Fatalf("语义不一致:\n want = %s\n got  = %s", wb, gb)
	}
}

func jsonEqualStr(t *testing.T, a, b string) bool {
	t.Helper()
	var va, vb any
	if json.Unmarshal([]byte(a), &va) != nil || json.Unmarshal([]byte(b), &vb) != nil {
		return a == b
	}
	stripVol(va)
	stripVol(vb)
	return deepEq(va, vb)
}

func deepEq(a, b any) bool {
	am, aOk := a.(map[string]any)
	bm, bOk := b.(map[string]any)
	if aOk && bOk {
		if len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			bv, ok := bm[k]
			if !ok || !deepEq(v, bv) {
				return false
			}
		}
		return true
	}
	as, aIsArr := a.([]any)
	bs, bIsArr := b.([]any)
	if aIsArr && bIsArr {
		if len(as) != len(bs) {
			return false
		}
		for i := range as {
			if !deepEq(as[i], bs[i]) {
				return false
			}
		}
		return true
	}
	an, aIsN := a.(json.Number)
	bn, bIsN := b.(json.Number)
	if aIsN && bIsN {
		return an.String() == bn.String()
	}
	return a == b
}

// ConvertResponsesStreamingToChat Go 占位（G4.3 流式聚合方向）。
func ConvertResponsesStreamingToChat(body []byte, model string, in, cached, out int64) ([]byte, error) {
	// Phase 4 后续迭代：逐 SSE 事件解析→Chat chunk 聚合
	return nil, errNotImpl
}

var errNotImpl = errNotImplemented{}

type errNotImplemented struct{}

func (errNotImplemented) Error() string { return "responses: 流式聚合待实现" }


func normalizeModel(s string) {
	var v any
	if json.Unmarshal([]byte(s), &v) != nil { return }
	norm(v)
}
func norm(v any) {
	m, ok := v.(map[string]any)
	if !ok { return }
	if _, has := m["model"]; has { m["model"] = "<model>" }
	for _, c := range m { norm(c) }
}