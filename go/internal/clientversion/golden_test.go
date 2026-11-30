package clientversion

// 黄金回归：.NET ClientVersionText 真实输出导出样本（dotnet-codexmodels.json 的 cvtext_* 子集）。

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

type cvFixture struct {
	Name   string          `json:"name"`
	Kind   string          `json:"kind"`
	Input  json.RawMessage `json:"input"`
	Output json.RawMessage `json:"output"`
}

func TestGoldenClientVersionText(t *testing.T) {
	data, err := os.ReadFile("../../test/fixtures/dotnet-codexmodels.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []cvFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, fx := range all {
		if !strings.HasPrefix(fx.Kind, "cvtext_") {
			continue
		}
		fx := fx
		ran++
		t.Run(fx.Name, func(t *testing.T) {
			switch fx.Kind {
			case "cvtext_extract":
				var text *string
				mustJSON(t, fx.Input, &text)
				var input string
				if text != nil {
					input = *text
				}
				assertEq(t, fx.Output, nullableString(ExtractVersion(input)))
			case "cvtext_replace":
				var in struct{ Text, Next string }
				mustJSON(t, fx.Input, &in)
				assertEq(t, fx.Output, ReplaceVersion(in.Text, in.Next))
			case "cvtext_replaceproduct":
				var in struct{ Text, Current, Next string }
				mustJSON(t, fx.Input, &in)
				assertEq(t, fx.Output, ReplaceProductVersions(in.Text, in.Current, in.Next))
			case "cvtext_compare":
				var in struct{ A, B string }
				mustJSON(t, fx.Input, &in)
				assertEq(t, fx.Output, CompareVersions(in.A, in.B))
			default:
				t.Fatalf("未知类型 %s", fx.Kind)
			}
		})
	}
	if ran == 0 {
		t.Fatal("未执行任何样本（夹具前缀不匹配？）")
	}
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func mustJSON(t *testing.T, raw json.RawMessage, dest any) {
	t.Helper()
	if err := json.Unmarshal(raw, dest); err != nil {
		t.Fatalf("输入解析失败: %v\n%s", err, raw)
	}
}

func assertEq(t *testing.T, wantRaw json.RawMessage, got any) {
	t.Helper()
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("got 序列化失败: %v", err)
	}
	var want, gotV any
	if json.Unmarshal(wantRaw, &want) != nil || json.Unmarshal(gotBytes, &gotV) != nil {
		t.Fatalf("解析失败: want=%s got=%s", wantRaw, gotBytes)
	}
	wb, _ := json.Marshal(want)
	if string(wb) != string(gotBytes) {
		t.Fatalf("语义不一致:\n want = %s\n got  = %s", wb, gotBytes)
	}
}
