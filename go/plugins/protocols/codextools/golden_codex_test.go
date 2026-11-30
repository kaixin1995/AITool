package codextools_test

// G4.6 黄金回归：.NET ProxyProtocolBridge.CodexTools 真实转换器导出样本。

import (
	"bytes"
	"encoding/json"
	"os"
	"strings"
	"testing"

	codextools "github.com/kaixin1995/AITool/go/plugins/protocols/codextools"
	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

type codexFixture struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Client    string `json:"client"`
	Target    string `json:"target"`
	Model     string `json:"model"`
	Streaming bool   `json:"streaming"`
	BaseURL   string `json:"baseUrl"`
	Input     string `json:"input"`
	Output    string `json:"output"`
}

func TestGoldenCodexTools(t *testing.T) {
	data, err := os.ReadFile("../../../test/fixtures/dotnet-proto-codex.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []codexFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	goldenRan := 0
	for _, fx := range all {
		if !strings.HasPrefix(fx.Name, "codex_") {
			continue
		}
		fx := fx
		goldenRan++
		t.Run(fx.Name, func(t *testing.T) {
			switch fx.Kind {
			case "req":
				got := core.PrepareRequestBody(&core.TransformRequestInput{
					ClientProtocol:  fx.Client,
					TargetProtocol:  fx.Target,
					RequestBody:     []byte(fx.Input),
					TargetModelName: fx.Model,
					EnableStreaming: fx.Streaming,
					TargetBaseURL:   fx.BaseURL,
				})
				assertCodexJSONEqual(t, fx.Output, string(got))
			case "compact_expand":
				got := codextools.ExpandLocalCompactions([]byte(fx.Input))
				assertCodexJSONEqual(t, fx.Output, string(got))
			case "compact_prepare":
				got, err := codextools.PreparePlainCompactSummaryRequest([]byte(fx.Input))
				if err != nil {
					t.Fatalf("PreparePlainCompactSummaryRequest: %v", err)
				}
				assertCodexJSONEqual(t, fx.Output, string(got))
			case "compact_local":
				got, err := codextools.BuildLocalCompactResponse([]byte(fx.Input))
				if err != nil {
					t.Fatalf("BuildLocalCompactResponse: %v", err)
				}
				if got == nil {
					t.Fatalf("期望产出压缩响应，得到 nil")
				}
				assertCodexJSONEqual(t, fx.Output, string(got))
			case "compact_build":
				got, err := codextools.BuildCompactResponse([]byte(fx.Input))
				if err != nil {
					t.Fatalf("BuildCompactResponse: %v", err)
				}
				if got == nil {
					t.Fatalf("期望产出压缩响应，得到 nil")
				}
				assertCodexJSONEqual(t, fx.Output, string(got))
			case "compact_sse":
				got, err := codextools.CompactResponseAsSse([]byte(fx.Input))
				if err != nil {
					t.Fatalf("CompactResponseAsSse: %v", err)
				}
				compareCodexSSE(t, fx.Output, string(got))
			}
		})
	}
	if goldenRan != 6 {
		t.Fatalf("样本数不符: 期望 %d，实际 %d（过滤条件写错会静默少测）", 6, goldenRan)
	}
}

// stripCodexVolatile 剥随机 id（resp_/cmp_/msg_/fc_/fco_/rs_/call_）与时间戳。
func stripCodexVolatile(v any) {
	switch t := v.(type) {
	case map[string]any:
		if _, has := t["created"]; has {
			t["created"] = 0
		}
		if _, has := t["created_at"]; has {
			t["created_at"] = 0
		}
		if id, ok := t["id"].(string); ok {
			for _, prefix := range []string{"resp_", "cmp_", "msg_", "fc_", "fco_", "rs_", "call_"} {
				if strings.HasPrefix(id, prefix) {
					t["id"] = "<id>"
					break
				}
			}
		}
		for _, child := range t {
			stripCodexVolatile(child)
		}
	case []any:
		for _, item := range t {
			stripCodexVolatile(item)
		}
	}
}

// assertCodexJSONEqual 语义比对（双层 unmarshal 还原 .NET \uXXXX 文本）。
func assertCodexJSONEqual(t *testing.T, wantStr, gotStr string) {
	t.Helper()
	var want, got any
	if json.Unmarshal([]byte(wantStr), &want) != nil {
		t.Fatalf("want 解析失败")
	}
	if json.Unmarshal([]byte(gotStr), &got) != nil {
		t.Fatalf("got 解析失败: %s", gotStr)
	}
	stripCodexVolatile(want)
	stripCodexVolatile(got)
	wb, _ := json.Marshal(want)
	gb, _ := json.Marshal(got)
	if !bytes.Equal(wb, gb) {
		t.Fatalf("语义不一致:\n want = %s\n got  = %s", wb, gb)
	}
}

// parseCodexSSEEvents SSE 文本 → (event, data) 序列。
func parseCodexSSEEvents(sse string) [][2]string {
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

// compareCodexSSE SSE 事件序列语义比对。
func compareCodexSSE(t *testing.T, wantSSE, gotSSE string) {
	t.Helper()
	want := parseCodexSSEEvents(wantSSE)
	got := parseCodexSSEEvents(gotSSE)
	if len(want) != len(got) {
		t.Fatalf("SSE 事件数不一致: want %d got %d\nwant=%s\ngot=%s", len(want), len(got), wantSSE, gotSSE)
	}
	for i := range want {
		var wv, gv any
		if json.Unmarshal([]byte(want[i][1]), &wv) == nil {
			stripCodexVolatile(wv)
			wb, _ := json.Marshal(wv)
			want[i][1] = string(wb)
		}
		if json.Unmarshal([]byte(got[i][1]), &gv) == nil {
			stripCodexVolatile(gv)
			gb, _ := json.Marshal(gv)
			got[i][1] = string(gb)
		}
		if want[i][0] != got[i][0] || want[i][1] != got[i][1] {
			t.Fatalf("SSE 事件 %d 不一致:\n want = %s | %s\n got  = %s | %s", i, want[i][0], want[i][1], got[i][0], got[i][1])
		}
	}
}
