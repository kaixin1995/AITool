package a2r

// G4.4 黄金回归：.NET BridgeAnthropicResponses 真实转换器导出样本。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type a2rFixture struct {
	Name      string `json:"name"`
	Kind      string `json:"kind"`
	Client    string `json:"client"`
	Target    string `json:"target"`
	Model     string `json:"model"`
	Streaming bool   `json:"streaming"`
	InTokens  int64  `json:"inTokens"`
	Cached    int64  `json:"cachedTokens"`
	OutTokens int64  `json:"outTokens"`
	Input     string `json:"input"`
	Output    string `json:"output"`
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
	for _, fx := range all {
		name := fx.Name
		isA2R := strings.Contains(name, "a2resp") || strings.Contains(name, "resp2a")
		if !isA2R {
			continue
		}
		fx := fx
		t.Run(name, func(t *testing.T) {
			var got []byte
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
