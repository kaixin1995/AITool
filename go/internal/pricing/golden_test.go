package pricing

// 黄金测试：以 .NET ModelPricingService 的行为向量为裁判（test/fixtures/dotnet-pricing.json）。
// 样本由 /tmp/proto-fixture 的 ExportPricing.cs 经公共 API（SaveCatalogAsync / ResolveEntry /
// CalculateCostUsd / GetCatalogAsync + 真实文件）生成，经 go/tools/split-fixtures.mjs 拆分。

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const pricingFixture = "../../test/fixtures/dotnet-pricing.json"

// pricingFixtureExpected 样本总数硬断言：新增向量后必须同步更新。
const pricingFixtureExpected = 1383

type pricingSample struct {
	Kind        string     `json:"kind"`
	Name        string     `json:"name"`
	Input       string     `json:"input"`
	Output      string     `json:"output"`
	Error       string     `json:"error"`
	Catalog     string     `json:"catalog"`
	Model       *string    `json:"model"`
	Id          *string    `json:"id"`
	DisplayName *string    `json:"displayName"`
	Time        *int       `json:"time"`
	Tokens      *int       `json:"tokens"`
	CostUsd     *string    `json:"costUsd"`
	InputCost   *string    `json:"inputCostUsd"`
	CachedCost  *string    `json:"cachedCostUsd"`
	OutputCost  *string    `json:"outputCostUsd"`
	Matched     *string    `json:"matchedPriceId"`
	EntryId     *string    `json:"entryId"`
	Times       []int64    `json:"times"`
	TokenSets   [][3]int64 `json:"tokenSets"`
	RuntimeFile *bool      `json:"runtimeFile"`
	RuntimeText *string    `json:"runtimeText"`
	Content     *string    `json:"content"`
}

func loadPricingSamples(t *testing.T) []pricingSample {
	t.Helper()
	raw, err := os.ReadFile(pricingFixture)
	if err != nil {
		t.Fatalf("读取夹具 %s: %v（路径深度写错会静默少测）", pricingFixture, err)
	}
	var samples []pricingSample
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	if len(samples) != pricingFixtureExpected {
		t.Fatalf("夹具样本数 %d ≠ 期望 %d", len(samples), pricingFixtureExpected)
	}
	return samples
}

// canon 规范化 JSON 文本：解析后按 2 空格缩进重排（数字字面量原样保留），消除 .NET 的 CRLF 与
// \uXXXX 转义差异，只比较结构、键序（map 无序）与数字字面量。
func canon(t *testing.T, text string) string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		t.Fatalf("规范化 JSON 失败: %v\n%s", err, text)
	}
	out, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func strPtrEq(a, b *string) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// newIsolatedService 运行时文件与模板目录都在临时目录下（互不相同），不启用内嵌兜底。
func newIsolatedService(t *testing.T) (svc *Service, runtimeDir, templateDir string) {
	t.Helper()
	root := t.TempDir()
	runtimeDir = filepath.Join(root, "runtime")
	templateDir = filepath.Join(root, "template")
	if err := os.MkdirAll(runtimeDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(templateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	return New(filepath.Join(runtimeDir, CatalogFileName), filepath.Join(templateDir, CatalogFileName), nil), runtimeDir, templateDir
}

func TestPricingGolden(t *testing.T) {
	samples := loadPricingSamples(t)
	ctx := context.Background()
	ran := map[string]int{}
	inputs := map[string]string{}
	for _, s := range samples {
		if s.Kind == "pricing_normalize" {
			inputs[s.Name] = s.Input
		}
	}
	var costTimes []int64
	var tokenSets [][3]int64
	var costCatalog Catalog
	haveCost := false
	snapshots := map[string]Catalog{}

	t.Run("normalize", func(t *testing.T) {
		for _, s := range samples {
			if s.Kind != "pricing_normalize" {
				continue
			}
			ran[s.Kind]++
			svc, _, _ := newIsolatedService(t)
			decoded, ok, derr := DecodeCatalog([]byte(s.Input))
			var got Catalog
			var err error
			if derr == nil && ok {
				got, err = svc.SaveCatalog(ctx, decoded)
			} else {
				err = derr
			}
			// 导出器把失败写成 output = "error:<异常类型>: <消息>"。
			if failed, kind, ok := strings.Cut(s.Output, "error:"); ok && failed == "" {
				_ = failed
				if err == nil {
					t.Fatalf("%s: 应失败（%s）", s.Name, s.Output)
				}
				if !errors.Is(err, ErrInvalidJson) {
					t.Fatalf("%s: 错误类别 %v", s.Name, err)
				}
				if exception, _, _ := strings.Cut(kind, ":"); (exception == "JsonException") == errors.Is(err, errModelsNull) {
					// JsonException ↔ 解码失败；NullReferenceException ↔ models 为 null。
					t.Fatalf("%s: 异常类型 %q 与 %v 不对应", s.Name, exception, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", s.Name, err)
			}
			text, err := MarshalFile(got, "  ")
			if err != nil {
				t.Fatal(err)
			}
			if canon(t, string(text)) != canon(t, s.Output) {
				t.Fatalf("%s: 归一化结果不一致\n got %s\nwant %s", s.Name, text, s.Output)
			}
			snapshots[s.Name] = got
		}
	})

	t.Run("resolve", func(t *testing.T) {
		svc, _, _ := newIsolatedService(t)
		for _, s := range samples {
			if s.Kind != "pricing_resolve" {
				continue
			}
			ran[s.Kind]++
			c, okc := snapshots[s.Catalog]
			if !okc {
				t.Fatalf("目录 %s 未加载", s.Catalog)
			}
			svc.SetSnapshot(c)
			var name string
			if s.Model != nil {
				name = *s.Model
			}
			e := svc.ResolveEntry(name)
			var gotId, gotDisplay *string
			if e != nil {
				id, display := e.Id, e.DisplayName
				gotId, gotDisplay = &id, &display
			}
			if !strPtrEq(gotId, s.Id) || !strPtrEq(gotDisplay, s.DisplayName) {
				t.Fatalf("%s ResolveEntry(%q): got %v/%v want %v/%v", s.Catalog, name, gotId, gotDisplay, s.Id, s.DisplayName)
			}
		}
	})

	for _, s := range samples {
		if s.Kind == "pricing_cost_times" {
			costTimes, tokenSets = s.Times, s.TokenSets
		}
	}
	if c, ok := snapshots["cost_catalog"]; ok {
		costCatalog, haveCost = c, true
	}
	if !haveCost || costTimes == nil {
		t.Fatal("缺少 cost_catalog 或 pricing_cost_times")
	}

	t.Run("cost", func(t *testing.T) {
		svc, _, _ := newIsolatedService(t)
		svc.SetSnapshot(costCatalog)
		for _, s := range samples {
			if s.Kind != "pricing_cost" {
				continue
			}
			ran[s.Kind]++
			ts := tokenSets[*s.Tokens]
			model := ""
			if s.Model != nil {
				model = *s.Model
			}
			cost := svc.CalculateCostUsd(model, time.Unix(costTimes[*s.Time], 0).UTC(), ts[0], ts[1], ts[2])
			var gotCost *string
			if cost.CostUsd != nil {
				v := cost.CostUsd.String()
				gotCost = &v
			}
			if !strPtrEq(gotCost, s.CostUsd) || cost.InputCostUsd.String() != *s.InputCost ||
				cost.CachedCostUsd.String() != *s.CachedCost || cost.OutputCostUsd.String() != *s.OutputCost ||
				!strPtrEq(cost.MatchedPriceId, s.Matched) || (cost.Entry == nil) != (s.EntryId == nil) ||
				(cost.Entry != nil && cost.Entry.Id != *s.EntryId) {
				t.Fatalf("cost(%q t=%d tok=%d): got %v %s/%s/%s %v want %v %s/%s/%s %v", model, *s.Time, *s.Tokens,
					gotCost, cost.InputCostUsd, cost.CachedCostUsd, cost.OutputCostUsd, cost.MatchedPriceId,
					s.CostUsd, *s.InputCost, *s.CachedCost, *s.OutputCost, s.Matched)
			}
		}
	})

	t.Run("template", func(t *testing.T) {
		for _, s := range samples {
			if s.Kind != "pricing_template" {
				continue
			}
			ran[s.Kind]++
			svc, runtimeDir, templateDir := newIsolatedService(t)
			if err := os.WriteFile(filepath.Join(templateDir, CatalogFileName), []byte(s.Input), 0o644); err != nil {
				t.Fatal(err)
			}
			got := svc.Catalog(ctx)
			text, _ := MarshalFile(got, "  ")
			if canon(t, string(text)) != canon(t, s.Output) {
				t.Fatalf("模板初始化结果不一致\n got %s\nwant %s", text, s.Output)
			}
			data, err := os.ReadFile(filepath.Join(runtimeDir, CatalogFileName))
			if err != nil || !*s.RuntimeFile {
				t.Fatalf("运行时文件应已生成: %v", err)
			}
			// 与 .NET 写出的运行时文件逐结构比对（字段序、标度、空值省略）。
			if canon(t, string(data)) != canon(t, *s.RuntimeText) {
				t.Fatalf("运行时文件与 .NET 不一致\n got %s\nwant %s", data, *s.RuntimeText)
			}
		}
	})

	t.Run("load", func(t *testing.T) {
		svc, runtimeDir, templateDir := newIsolatedService(t)
		var tpl pricingSample
		for _, s := range samples {
			if s.Kind == "pricing_template" {
				tpl = s
			}
		}
		// 与导出器相同的起点：模板目录有真实模板，快照 = 模板目录（pricing_template 步骤）。
		if err := os.WriteFile(filepath.Join(templateDir, CatalogFileName), []byte(tpl.Input), 0o644); err != nil {
			t.Fatal(err)
		}
		svc.Catalog(ctx)
		base := time.Now().Add(time.Hour)
		for i, s := range samples {
			if s.Kind != "pricing_load" {
				continue
			}
			ran[s.Kind]++
			runtimePath := filepath.Join(runtimeDir, CatalogFileName)
			switch {
			case s.Content != nil:
				if err := os.WriteFile(runtimePath, []byte(*s.Content), 0o644); err != nil {
					t.Fatal(err)
				}
				// mtime 必须变化才会重载：显式设置为互不相同的时间。
				mtime := base.Add(time.Duration(i) * time.Minute)
				if err := os.Chtimes(runtimePath, mtime, mtime); err != nil {
					t.Fatal(err)
				}
			case s.Name == "load_missing_no_template":
				os.Remove(runtimePath)
				os.RemoveAll(templateDir)
			}
			got := svc.Catalog(ctx)
			text, _ := MarshalFile(got, "  ")
			if canon(t, string(text)) != canon(t, s.Output) {
				t.Fatalf("%s: 加载结果不一致\n got %s\nwant %s", s.Name, text, s.Output)
			}
		}
	})

	want := map[string]int{}
	for _, s := range samples {
		want[s.Kind]++
	}
	for kind, n := range want {
		if kind == "pricing_cost_times" {
			continue
		}
		if ran[kind] != n {
			t.Fatalf("%s 实跑 %d ≠ 样本 %d", kind, ran[kind], n)
		}
	}
	t.Logf("实跑分布: %v", ran)
}
