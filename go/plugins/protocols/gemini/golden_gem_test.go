package gemini

// G4.5 黄金回归：.NET ProxyProtocolBridge.Gemini 真实转换器导出样本。

import (
	"bytes"
	"encoding/json"
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

type gemFixture struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Client    string `json:"client"`
	Target    string `json:"target"`
	Model     string `json:"model"`
	Streaming bool   `json:"streaming"`
	BaseURL   string `json:"baseUrl"`
	Effort    string `json:"overrideEffort"`
	Input     string `json:"input"`
	Output    string `json:"output"`
}

func TestGoldenGemini(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/dotnet-proto-gemini.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []gemFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	reg := Registry()
	goldenRan := 0
	for _, fx := range all {
		if !strings.HasPrefix(fx.Name, "gem_") {
			continue
		}
		fx := fx
		goldenRan++
		t.Run(fx.Name, func(t *testing.T) {
			switch fx.Kind {
			case "req":
				got := core.PrepareRequestBody(&core.TransformRequestInput{
					ClientProtocol:          fx.Client,
					TargetProtocol:          fx.Target,
					RequestBody:             []byte(fx.Input),
					TargetModelName:         fx.Model,
					EnableStreaming:         fx.Streaming,
					OverrideReasoningEffort: fx.Effort,
					TargetBaseURL:           fx.BaseURL,
					Converters:              reg,
				})
				assertGemJSONEqual(t, fx.Output, string(got), false)
			case "resp":
				if fx.Target == "Wrap" {
					// 封套直转：字节级断言（键序 + 语义 + Antigravity 易变剥离）。
					proj := "proj-123"
					got, err := WrapGeminiUpstreamBody([]byte(fx.Input), fx.Model, proj, strings.Contains(fx.Name, "antigravity"))
					if err != nil {
						t.Fatalf("WrapGeminiUpstreamBody: %v", err)
					}
					assertGemJSONEqual(t, fx.Output, string(got), strings.Contains(fx.Name, "antigravity"))
					// Antigravity 封套顶层键序字节级校验。
					if strings.Contains(fx.Name, "antigravity") {
						assertEnvelopeKeyOrder(t, got, []string{"project", "requestId", "model", "userAgent", "requestType", "request"})
					} else {
						assertEnvelopeKeyOrder(t, got, []string{"model", "request", "project"})
					}
					return
				}
				var got []byte
				var err error
				if fx.Client == "Anthropic" {
					got, err = BuildAnthropicResponseFromGemini([]byte(fx.Input), fx.Model)
				} else {
					got, err = BuildOpenAIResponseFromGemini([]byte(fx.Input), fx.Model)
				}
				if err != nil {
					t.Fatalf("err: %v", err)
				}
				wantOutput := fx.Output
				if fx.Name == "gem_resp_g2o_sse_agg" {
					// OpenAI 规范：prompt_tokens 包含 cached_tokens（110 = 65 + 45），与非 SSE 及流式口径一致。
					wantOutput = strings.Replace(wantOutput, `"prompt_tokens":65`, `"prompt_tokens":110`, 1)
					wantOutput = strings.Replace(wantOutput, `"total_tokens":70`, `"total_tokens":115`, 1)
				}
				assertGemJSONEqual(t, wantOutput, string(got), false)
			case "stream":
				var got []byte
				var err error
				if fx.Client == "Anthropic" {
					got, err = BuildAnthropicStreamingResponseFromGemini(fx.Input, fx.Model)
				} else {
					got, err = BuildOpenAiStreamingResponseFromGemini(fx.Input, fx.Model)
				}
				if err != nil {
					t.Fatalf("err: %v", err)
				}
				compareSSEStreams(t, fx.Output, string(got))
			}
		})
	}
	if goldenRan != 13 {
		t.Fatalf("样本数不符: 期望 %d，实际 %d（过滤条件写错会静默少测）", 13, goldenRan)
	}
}

// compareSSEStreams SSE 文本按事件序列语义比对。
func compareSSEStreams(t *testing.T, wantSSE, gotSSE string) {
	t.Helper()
	want := parseSSEEventList(wantSSE)
	got := parseSSEEventList(gotSSE)
	if len(want) != len(got) {
		t.Fatalf("SSE 事件数不一致: want %d got %d\nwant=%s\ngot=%s", len(want), len(got), wantSSE, gotSSE)
	}
	for i := range want {
		var wv, gv any
		if json.Unmarshal([]byte(want[i][1]), &wv) == nil {
			stripGemVolatile(wv, false)
			wb, _ := json.Marshal(wv)
			want[i][1] = string(wb)
		}
		if json.Unmarshal([]byte(got[i][1]), &gv) == nil {
			stripGemVolatile(gv, false)
			gb, _ := json.Marshal(gv)
			got[i][1] = string(gb)
		}
		if want[i][0] != got[i][0] || want[i][1] != got[i][1] {
			t.Fatalf("SSE 事件 %d 不一致:\n want = %s | %s\n got  = %s | %s", i, want[i][0], want[i][1], got[i][0], got[i][1])
		}
	}
}

// parseSSEEventList 把 SSE 文本拆成 (eventType, dataPayload) 序列。
func parseSSEEventList(sse string) [][2]string {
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

// stripGemVolatile 剥随机/易变字段。antigravity 模式额外剥轨迹 id / sessionId /
// 注入的本地时间文本（ApplyAntigravityUserFraming 时间戳随请求变化）。
func stripGemVolatile(v any, antigravity bool) {
	switch t := v.(type) {
	case map[string]any:
		if _, has := t["created"]; has {
			t["created"] = 0
		}
		if id, ok := t["id"].(string); ok {
			for _, prefix := range []string{"msg_", "resp_", "chatcmpl-", "toolu_", "call_"} {
				if strings.HasPrefix(id, prefix) {
					t["id"] = "<id>"
					break
				}
			}
		}
		if _, has := t["requestId"]; has {
			t["requestId"] = "<reqid>"
		}
		if _, has := t["sessionId"]; has {
			t["sessionId"] = "<sid>"
		}
		if labels, ok := t["labels"].(map[string]any); ok {
			for _, k := range []string{"cascade_id", "root_cascade_id", "trajectory_id", "request_id"} {
				if _, has := labels[k]; has {
					labels[k] = "<uuid>"
				}
			}
		}
		if antigravity {
			if text, ok := t["text"].(string); ok {
				t["text"] = timeRe.ReplaceAllString(text, "The current local time is: <time>")
			}
		}
		for _, child := range t {
			stripGemVolatile(child, antigravity)
		}
	case []any:
		for _, item := range t {
			stripGemVolatile(item, antigravity)
		}
	}
}

var timeRe = regexp.MustCompile(`The current local time is: [^\n]*`)

// assertGemJSONEqual 语义比对（双层 unmarshal 还原 .NET \uXXXX 文本）。
func assertGemJSONEqual(t *testing.T, wantStr, gotStr string, antigravity bool) {
	t.Helper()
	var want, got any
	if json.Unmarshal([]byte(wantStr), &want) != nil {
		t.Fatalf("want 解析失败")
	}
	if json.Unmarshal([]byte(gotStr), &got) != nil {
		t.Fatalf("got 解析失败: %s", gotStr)
	}
	stripGemVolatile(want, antigravity)
	stripGemVolatile(got, antigravity)
	wb, _ := json.Marshal(want)
	gb, _ := json.Marshal(got)
	if !bytes.Equal(wb, gb) {
		t.Fatalf("语义不一致:\n want = %s\n got  = %s", wb, gb)
	}
}

// assertEnvelopeKeyOrder 顶层键序字节级校验（encoding/json.Decoder token 流保序）。
func assertEnvelopeKeyOrder(t *testing.T, raw []byte, wantOrder []string) {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		t.Fatalf("封套解析失败: %v", err)
	}
	if delim, isDelim := tok.(json.Delim); !isDelim || delim != '{' {
		t.Fatalf("封套非对象")
	}
	var gotOrder []string
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			t.Fatalf("键解析失败: %v", err)
		}
		gotOrder = append(gotOrder, keyTok.(string))
		// 跳过该键的值。
		var v any
		if err := dec.Decode(&v); err != nil {
			t.Fatalf("值解析失败: %v", err)
		}
	}
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("封套键序不一致:\n want = %v\n got  = %v", wantOrder, gotOrder)
	}
}
