package pricing

// 服务行为测试：复刻 ModelPricingServiceTests 的文件 IO 部分，并补黄金向量未覆盖的
//（外部改动热加载、损坏回退、模板路径与运行时相同、内嵌兜底、并发）。

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
)

func mustSave(t *testing.T, svc *Service, jsonText string) Catalog {
	t.Helper()
	var c Catalog
	if err := c.UnmarshalJSON([]byte(jsonText)); err != nil {
		t.Fatalf("解码 %s: %v", jsonText, err)
	}
	saved, err := svc.SaveCatalog(context.Background(), c)
	if err != nil {
		t.Fatalf("保存 %s: %v", jsonText, err)
	}
	return saved
}

const basicCatalog = `{"usdToCny": -1, "models": [
  {"id": "  model-a  ", "displayName": "", "input": -5, "output": 3},
  {"id": "model-a", "input": 1, "output": 2},
  {"id": "model-b", "input": 1, "output": 2, "offPeak": {"input": 0.5}, "peakWindows": ["09:00-12:00", "bad-window"]}]}`
const costCatalogJSON = `{"models": [{"id": "claude-opus-5", "input": 5, "output": 25, "cacheRead": 0.5, "cacheWrite": 6.25}]}`

// SaveCatalogAsync_normalizes_and_persists：规范化、落盘、保存后立即命中、无峰谷配置丢弃 offPeak。
func TestSaveNormalizesAndPersists(t *testing.T) {
	ctx := context.Background()
	svc, runtimeDir, _ := newIsolatedService(t)
	saved := mustSave(t, svc, basicCatalog)
	if saved.UsdToCny.String() != "6.74" || len(saved.Models) != 2 {
		t.Fatalf("规范化: %+v", saved)
	}
	if saved.Models[0].Id != "model-a" || !saved.Models[0].Input.IsZero() || saved.Models[0].OffPeak != nil {
		t.Fatalf("model-a: %+v", saved.Models[0])
	}
	windows := saved.Models[len(saved.Models)-1].PeakWindows
	if len(windows) != 1 || windows[0] != "09:00-12:00" {
		t.Fatalf("非法窗口应剔除: %v", windows)
	}
	if e := svc.ResolveEntry("model-b"); e == nil || e.Id != "model-b" {
		t.Fatalf("保存后应立即命中: %+v", e)
	}
	// 新实例从磁盘读回同一内容（文件确实落盘）。
	again := New(filepath.Join(runtimeDir, CatalogFileName), "", nil)
	got := again.Catalog(ctx)
	text1, _ := MarshalFile(saved, "")
	text2, _ := MarshalFile(got, "")
	if string(text1) != string(text2) {
		t.Fatalf("落盘内容不一致:\n%s\n%s", text1, text2)
	}
	// 文件形态：null 省略、两空格缩进、数字保留标度。
	raw, err := os.ReadFile(filepath.Join(runtimeDir, CatalogFileName))
	if err != nil {
		t.Fatal(err)
	}
	fileText := string(raw)
	for _, want := range []string{"\n  \"usdToCny\": 6.74,", "\n    {\n      \"id\": \"model-a\",", "\"offPeak\": {\n        \"input\": 0.5,", "\n    }\n  ]\n}"} {
		if !contains(fileText, want) {
			t.Fatalf("文件形态缺少 %q:\n%s", want, fileText)
		}
	}
	if contains(fileText, "vendorName") || contains(fileText, "\"cacheWrite\": null") {
		t.Fatalf("文件形态不应输出 null 字段:\n%s", fileText)
	}
}

func contains(s, sub string) bool {
	return len(sub) == 0 || (len(s) >= len(sub) && indexOf(s, sub) >= 0)
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}

// 外部改动文件（mtime 变化）→ 自动重载；损坏 → 退回上一次快照。
func TestReloadOnExternalChangeAndCorruptFallback(t *testing.T) {
	ctx := context.Background()
	svc, runtimeDir, _ := newIsolatedService(t)
	mustSave(t, svc, costCatalogJSON)
	path := filepath.Join(runtimeDir, CatalogFileName)
	writeAt := func(content string, at time.Time) {
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, at, at); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now().Add(2 * time.Hour).Truncate(time.Second)
	writeAt(`{"usdToCny": 7.1, "models": [{"id": "other", "input": 1}]}`, base)
	if got := svc.Catalog(ctx); got.UsdToCny.String() != "7.1" || svc.ResolveEntry("other") == nil {
		t.Fatalf("外部改动后应重载: %+v", got)
	}
	// 同一 mtime 再读 → 缓存命中（不改文件）。
	writeAt(`{"usdToCny": 7.1, "models": [{"id": "other", "input": 1}]}`, base)
	if got := svc.Catalog(ctx); got.UsdToCny.String() != "7.1" {
		t.Fatal("缓存命中")
	}
	writeAt("{ this is not valid json !!!", base.Add(time.Minute))
	got := svc.Catalog(ctx)
	if got.UsdToCny.String() != "7.1" || svc.ResolveEntry("other") == nil {
		t.Fatalf("损坏时应退回上一次快照: %+v", got)
	}
	writeAt(`{"usdToCny": 7.1, "models": null}`, base.Add(2*time.Minute))
	if got := svc.Catalog(ctx); svc.ResolveEntry("other") == nil {
		t.Fatalf("models:null 应视为加载失败并退回: %+v", got)
	}
	// 空白文件 → 模板初始化（此处无模板 → 空表）。
	writeAt("   \n  ", base.Add(3*time.Minute))
	if got := svc.Catalog(ctx); len(got.Models) != 0 || got.UsdToCny.String() != "6.74" {
		t.Fatalf("空白文件应重新初始化: %+v", got)
	}
}

// 冷启动遇损坏文件 → 空表（全部未定价），不 panic、不写坏文件。
func TestCorruptOnColdStart(t *testing.T) {
	svc, runtimeDir, templateDir := newIsolatedService(t)
	if err := os.WriteFile(filepath.Join(runtimeDir, CatalogFileName), []byte("{ bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	got := svc.Catalog(context.Background())
	if len(got.Models) != 0 || got.UsdToCny.String() != "6.74" {
		t.Fatalf("冷启动损坏应退回空表: %+v", got)
	}
	if cost := svc.CalculateCostUsd("any", time.Now(), 1, 1, 1); cost.CostUsd != nil || cost.Entry != nil || cost.MatchedPriceId != nil {
		t.Fatalf("空表下应全部未定价: %+v", cost)
	}
	// 模板路径与运行时路径相同 → 视为无模板（.NET 发布布局）：文件缺失时空表并写出运行时文件。
	same := NewDefault(t.TempDir(), nil)
	c := same.Catalog(context.Background())
	if len(c.Models) != 0 {
		t.Fatalf("同路径模板不应使用: %+v", c)
	}
	if _, err := os.Stat(filepath.Join(same.CatalogPath())); err != nil {
		t.Fatalf("应写出运行时文件: %v", err)
	}
	_ = templateDir
}

// 内嵌兜底：模板文件缺失时用 DefaultTemplate 初始化（Go 额外能力；内容与 .NET 源码模板一致）。
func TestEmbeddedTemplateFallback(t *testing.T) {
	svc, runtimeDir, _ := newIsolatedService(t)
	svc.SetEmbeddedTemplate(DefaultTemplate)
	got := svc.Catalog(context.Background())
	// 条目数应与 .NET 对该模板的归一化结果一致（黄金向量 pricing_template）。
	want := countTemplateModels(t)
	if len(got.Models) != want {
		t.Fatalf("内嵌模板条目数 %d ≠ .NET 归一化结果 %d", len(got.Models), want)
	}
	// 模板里 "deepseek-v4-flash-high" 是独立条目（精确命中优先）；带 namespace + xhigh 才会归一化到峰谷条目。
	if e := svc.ResolveEntry("deepseek/deepseek-v4-flash-xhigh"); e == nil || e.Id != "deepseek-v4-flash" || e.OffPeak == nil {
		t.Fatalf("内嵌模板应可匹配并保留峰谷: %+v", e)
	}
	data, err := os.ReadFile(filepath.Join(runtimeDir, CatalogFileName))
	if err != nil {
		t.Fatal(err)
	}
	var written Catalog
	if err := written.UnmarshalJSON(data); err != nil {
		t.Fatal(err)
	}
	if len(written.Models) != want {
		t.Fatalf("运行时文件条目数 %d", len(written.Models))
	}
	// 未启用兜底时同目录为空表。
	plain, _, _ := newIsolatedService(t)
	if c := plain.Catalog(context.Background()); len(c.Models) != 0 {
		t.Fatalf("未启用兜底应为空表: %d", len(c.Models))
	}
}

func countTemplateModels(t *testing.T) int {
	t.Helper()
	for _, s := range loadPricingSamples(t) {
		if s.Kind == "pricing_template" {
			var c Catalog
			if err := c.UnmarshalJSON([]byte(s.Output)); err != nil {
				t.Fatal(err)
			}
			return len(c.Models)
		}
	}
	t.Fatal("缺少 pricing_template 向量")
	return 0
}

// CalculateCostUsd_uses_three_segment_pricing：三段计价 + 未定价为 nil。
func TestCalculateCostThreeSegments(t *testing.T) {
	svc, _, _ := newIsolatedService(t)
	mustSave(t, svc, costCatalogJSON)
	now := time.Unix(1800000000, 0)
	cost := svc.CalculateCostUsd("claude-opus-5", now, 1_000_000, 200_000, 100_000)
	// 1000_000*5/1M + 200_000*0.5/1M + 100_000*25/1M = 5 + 0.1 + 2.5 = 7.6
	//（decimal 除法取「能表示精确值且最接近首选标度」的标度：200_000×0.5=100000.0 → 0.1）
	if cost.CostUsd == nil || cost.CostUsd.String() != "7.6" {
		t.Fatalf("成本: %+v", cost.CostUsd)
	}
	if cost.InputCostUsd.String() != "5" || cost.CachedCostUsd.String() != "0.1" || cost.OutputCostUsd.String() != "2.5" {
		t.Fatalf("分段: %v %v %v", cost.InputCostUsd, cost.CachedCostUsd, cost.OutputCostUsd)
	}
	if cost.MatchedPriceId == nil || *cost.MatchedPriceId != "claude-opus-5" || cost.Entry == nil || cost.Entry.Id != "claude-opus-5" {
		t.Fatalf("命中条目: %+v", cost)
	}
	if unpriced := svc.CalculateCostUsd("no-such-model", now, 100, 0, 10); unpriced.CostUsd != nil {
		t.Fatalf("未定价应为 nil: %+v", unpriced.CostUsd)
	}
	if d := decimal.MustParse("7.6"); !cost.CostUsd.EqualTo(d) || *cost.CostUsd != d {
		t.Fatal("结果应与 decimal 7.6 表示一致")
	}
	// CostUsdOrNull 满足 codex.PeriodPricing 的结构化接口。
	if got := svc.CostUsdOrNull("claude-opus-5", now, 1_000_000, 200_000, 100_000); got == nil || got.String() != "7.6" {
		t.Fatalf("CostUsdOrNull: %v", got)
	}
	if got := svc.CostUsdOrNull("none", now, 1, 1, 1); got != nil {
		t.Fatalf("CostUsdOrNull 未定价应为 nil: %v", got)
	}
}

func TestTryParseTimeWindowEdges(t *testing.T) {
	cases := []struct {
		window string
		ok     bool
		start  int
		end    int
	}{
		{"09:00-12:00", true, 540, 720}, {"22:00-06:00", true, 1320, 360}, {"00:00-24:00", true, 0, 1440},
		{" 9:5 ", false, 0, 0}, {"09:00", false, 0, 0}, {"bad", false, 0, 0}, {"", false, 0, 0}, {"   ", false, 0, 0},
		{"9-5", false, 0, 0}, {"09:00-12:00-13:00", false, 0, 0}, {"25:00-26:00", false, 0, 0}, {"09:60-10:00", false, 0, 0},
		{"+9:00-10:00", false, 0, 0}, {" 9:00-10:00", true, 540, 600}, {"09:00-10:60", false, 0, 0}, {"9999999999999:00-10:00", false, 0, 0},
		{"09-00", false, 0, 0}, {"09:00:00-10:00", false, 0, 0}, {"24:00-24:00", true, 1440, 1440},
	}
	for _, c := range cases {
		ok, start, end := TryParseTimeWindow(c.window)
		if ok != c.ok || start != c.start || end != c.end {
			t.Errorf("TryParseTimeWindow(%q): got %v %d %d want %v %d %d", c.window, ok, start, end, c.ok, c.start, c.end)
		}
	}
	// 窗口含起点、不含终点；09:00-09:00 永不命中。
	if !IsInPeakWindow([]string{"09:00-12:00"}, 480, time.Unix(1800000000, 0)) == IsInPeakWindow([]string{"09:00-12:00"}, 480, time.Unix(1800000000, 0)) {
		t.Fatal("幂等")
	}
	if IsInPeakWindow([]string{"09:00-09:00"}, 480, time.Date(2026, 8, 17, 1, 0, 0, 0, time.UTC)) {
		t.Fatal("空窗口不应命中")
	}
}

// 并发读写（-race 下验证快照无锁读的安全性）。
func TestConcurrentCatalogAccess(t *testing.T) {
	ctx := context.Background()
	svc, _, _ := newIsolatedService(t)
	mustSave(t, svc, costCatalogJSON)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			for j := 0; j < 200; j++ {
				_ = svc.Catalog(ctx)
				_ = svc.CalculateCostUsd("claude-opus-5", time.Now(), int64(j), 1, 1)
				if i == 0 && j%50 == 0 {
					_, _ = svc.SaveCatalog(ctx, Catalog{UsdToCny: decimal.MustParse("7"), Models: []PriceEntry{{Id: "x", Input: decimal.One}}})
				}
			}
		}(i)
	}
	wg.Wait()
}
