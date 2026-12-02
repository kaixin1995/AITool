package a2r

// G4.4 黄金回归：.NET BridgeAnthropicResponses 真实转换器导出样本。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type a2rFixture struct {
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

func TestGoldenA2R(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/dotnet-proto-a2r.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []a2rFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	goldenRan := 0
	for _, fx := range all {
		name := fx.Name
		isA2R := strings.Contains(name, "a2resp") || strings.Contains(name, "resp2a")
		if !isA2R {
			continue
		}
		fx := fx
		goldenRan++
		t.Run(name, func(t *testing.T) {
			var got []byte
			var gotEvents []string
			var err error
			switch fx.Kind {
			case "req":
				if strings.EqualFold(fx.Client, "Anthropic") {
					got, err = AnthropicToResponses([]byte(fx.Input), fx.Model, fx.Streaming)
				} else {
					got, err = ResponsesToAnthropic([]byte(fx.Input), fx.Model, fx.Streaming)
				}
			case "resp":
				if strings.EqualFold(fx.Client, "Responses") && strings.EqualFold(fx.Target, "Anthropic") {
					// 上游 Anthropic → 客户端 Responses（请求体用于工具定义表）
					got, err = ConvertAnthropicResponseToResponses([]byte(fx.Input), nil, fx.Model)
				} else {
					// 上游 Responses → 客户端 Anthropic
					got, err = ConvertResponsesResponseToAnthropic([]byte(fx.Input), fx.Model, fx.InTokens, fx.Cached, fx.OutTokens, nil)
				}
			case "stream":
				// 聚合式整流转换（非流式请求 SSE 回写场景）
				if strings.EqualFold(fx.Client, "Anthropic") {
					gotEvents = []string{BuildResponsesStreamFromAnthropic(fx.Input)}
				} else {
					gotEvents = []string{BuildAnthropicStreamFromResponses(fx.Input, fx.Model, fx.InTokens, fx.Cached, fx.OutTokens, nil)}
				}
				compareSSE(t, fx.Output, gotEvents[0])
				return
			case "stream_events":
				// 逐事件直转回放（对齐控制器：首个非空输出前补 message_start，末尾补收尾）
				state := NewResponsesToAnthropicStreamState()
				state.Model = fx.Model
				for _, ev := range fx.Inputs {
					idx := strings.Index(ev, "\n")
					if idx < 0 {
						continue
					}
					evName := strings.TrimSpace(strings.TrimPrefix(ev[:idx], "event: "))
					evData := ev[idx+1:]
					if strings.EqualFold(strings.TrimSpace(evData), "[DONE]") {
						continue
					}
					converted := ConvertResponsesSseEventToAnthropic(evName, evData, state)
					if converted == "" {
						continue
					}
					if len(gotEvents) == 0 {
						gotEvents = append(gotEvents, state.StreamStart(fx.Model))
					}
					gotEvents = append(gotEvents, converted)
				}
				gotEvents = append(gotEvents, state.Complete())
				compareSSEChunks(t, fx.Outputs, gotEvents)
				return
			}
			if err != nil {
				t.Fatalf("err: %v", err)
			}
			// .NET 空输出 = 转换失败约定（Go 侧回退透传），跳过比对。
			if strings.TrimSpace(fx.Output) == "" {
				if len(got) > 0 {
					t.Fatalf(".NET 空输出约定下 Go 不应产出结果: %s", got)
				}
				t.Skip(".NET 返回空（转换失败约定）")
			}
			// 语义比对（双层解 unmarshal 自动还原 .NET \uXXXX 转义文本）。
			var want, gotV any
			if json.Unmarshal([]byte(fx.Output), &want) != nil {
				t.Fatalf("want 解析失败")
			}
			if json.Unmarshal(got, &gotV) != nil {
				t.Fatalf("got 解析失败: %s", got)
			}
			stripA2R(want)
			stripA2R(gotV)
			if !deepEqA2R(want, gotV) {
				wb, _ := json.Marshal(want)
				gb, _ := json.Marshal(gotV)
				t.Fatalf("语义不一致:\n want = %s\n got  = %s", wb, gb)
			}
		})
	}
	if goldenRan != 11 {
		t.Fatalf("样本数不符: 期望 %d，实际 %d（过滤条件写错会静默少测）", 11, goldenRan)
	}
}

// stripA2R 剥随机/易变字段（msg_/resp_/fc_/rs_ 前缀 id 与 created_at 时间戳）。
func stripA2R(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		if arr, isArr := v.([]any); isArr {
			for i, item := range arr {
				stripA2R(item)
				arr[i] = item
			}
		}
		return
	}
	if _, has := m["created_at"]; has {
		m["created_at"] = 0
	}
	if id, ok := m["id"].(string); ok {
		for _, prefix := range []string{"msg_", "resp_", "fc_", "rs_"} {
			if strings.HasPrefix(id, prefix) {
				m["id"] = "<id>"
				break
			}
		}
	}
	for _, child := range m {
		stripA2R(child)
	}
}

func deepEqA2R(a, b any) bool {
	am, aOk := a.(map[string]any)
	bm, bOk := b.(map[string]any)
	if aOk && bOk {
		if len(am) != len(bm) {
			return false
		}
		for k, v := range am {
			bv, ok := bm[k]
			if !ok || !deepEqA2R(v, bv) {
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
			if !deepEqA2R(as[i], bs[i]) {
				return false
			}
		}
		return true
	}
	return a == b
}

// parseSSEEvents 把 SSE 文本拆成 (eventType, dataPayload) 序列。
func parseSSEEvents(sse string) [][2]string {
	var events [][2]string
	var curEvent, data strings.Builder
	flush := func() {
		if data.Len() == 0 {
			curEvent.Reset()
			return
		}
		events = append(events, [2]string{curEvent.String(), data.String()})
		curEvent.Reset()
		data.Reset()
	}
	for _, line := range strings.Split(sse, "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case strings.HasPrefix(line, "event:"):
			curEvent.WriteString(strings.TrimSpace(strings.TrimPrefix(line, "event:")))
		case strings.HasPrefix(line, "data:"):
			data.WriteString(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		case line == "":
			flush()
		}
	}
	flush()
	return events
}

// stripSSEVolatile 剥随机/易变字段（id 前缀、created_at、item_id、toolu_ 随机 id）。
func stripSSEVolatile(v any) {
	switch t := v.(type) {
	case map[string]any:
		if _, has := t["created_at"]; has {
			t["created_at"] = 0
		}
		if id, ok := t["id"].(string); ok {
			for _, prefix := range []string{"msg_", "resp_", "fc_", "rs_", "toolu_", "call_"} {
				if strings.HasPrefix(id, prefix) {
					t["id"] = "<id>"
					break
				}
			}
		}
		if itemID, ok := t["item_id"].(string); ok && itemID != "" {
			t["item_id"] = "<item_id>"
		}
		if msg, ok := t["message"].(map[string]any); ok {
			if _, has := msg["id"]; has {
				msg["id"] = "<id>"
			}
		}
		for _, child := range t {
			stripSSEVolatile(child)
		}
	case []any:
		for _, item := range t {
			stripSSEVolatile(item)
		}
	}
}

// normalizeEvent 返回规范化后的 (eventType, dataJSON)。
func normalizeEvent(ev [2]string) [2]string {
	var v any
	if json.Unmarshal([]byte(ev[1]), &v) != nil {
		return ev
	}
	stripSSEVolatile(v)
	b, _ := json.Marshal(v)
	return [2]string{ev[0], string(b)}
}

// compareSSE 整段 SSE 文本按事件序列语义比对。
func compareSSE(t *testing.T, wantSSE, gotSSE string) {
	t.Helper()
	want := parseSSEEvents(wantSSE)
	got := parseSSEEvents(gotSSE)
	if len(want) != len(got) {
		t.Fatalf("SSE 事件数不一致: want %d got %d\nwant=%s\ngot=%s", len(want), len(got), wantSSE, gotSSE)
	}
	for i := range want {
		wn, gn := normalizeEvent(want[i]), normalizeEvent(got[i])
		if wn != gn {
			t.Fatalf("SSE 事件 %d 不一致:\n want = %s | %s\n got  = %s | %s", i, wn[0], wn[1], gn[0], gn[1])
		}
	}
}

// compareSSEChunks 逐 chunk（每 chunk 可含多事件）比对：拼接后按事件序列比对。
func compareSSEChunks(t *testing.T, wantChunks, gotChunks []string) {
	t.Helper()
	if len(wantChunks) != len(gotChunks) {
		t.Fatalf("chunk 数不一致: want %d got %d\nwant=%q\ngot=%q", len(wantChunks), len(gotChunks), wantChunks, gotChunks)
	}
	for i := range wantChunks {
		compareSSE(t, wantChunks[i], gotChunks[i])
	}
}

func TestA2RToolNameForwardMapAndOutputItemDoneWithoutAdded(t *testing.T) {
	longName := "mcp__very_long_server_namespace_prefix_for_testing__execute_specialized_operation_v2"
	req := `{"model":"gpt-5","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"` + longName + `","input_schema":{"type":"object"}}]}`
	out, err := AnthropicToResponses([]byte(req), "gpt-5", true)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(out), longName) {
		t.Fatalf("expected >64-char tool name shortened via forward map, got: %s", string(out))
	}

	// custom_tool_call with string input must NOT be double JSON-quoted.
	respReq := `{"model":"claude","input":[{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"hello world"}]}`
	anthOut, err := ResponsesToAnthropic([]byte(respReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(anthOut), `"input":{"input":"hello world"}`) {
		t.Fatalf("custom_tool_call string input should not be double-quoted: %s", string(anthOut))
	}

	// response.output_item.done without prior output_item.added must emit start + input_json_delta + stop.
	st := NewResponsesToAnthropicStreamState()
	_ = st.StreamStart("claude")
	ev := ConvertResponsesSseEventToAnthropic("response.output_item.done",
		`{"type":"response.output_item.done","output_index":0,"item":{"type":"function_call","call_id":"call_d1","name":"calc","arguments":"{\"n\":42}"}}`, st)
	if !strings.Contains(ev, "content_block_start") || !strings.Contains(ev, "input_json_delta") || !strings.Contains(ev, "content_block_stop") {
		t.Fatalf("expected start+delta+stop on done-without-added: %s", ev)
	}
}
