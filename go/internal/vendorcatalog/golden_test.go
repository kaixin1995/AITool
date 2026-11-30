package vendorcatalog

// 黄金测试：以 .NET ModelVendorCatalogService 的行为向量为裁判（test/fixtures/dotnet-vendor.json）。
// 样本由 /tmp/proto-fixture 的 ExportVendorCatalog.cs 经公共 API（SaveAsync / ResolveVendor / GetOrCreateAsync
// + 真实文件）生成，经 go/tools/split-fixtures.mjs 拆分。

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const vendorFixture = "../../test/fixtures/dotnet-vendor.json"

// vendorFixtureExpected 样本总数硬断言：新增向量后必须同步更新。
const vendorFixtureExpected = 115

type vendorSample struct {
	Kind       string  `json:"kind"`
	Name       string  `json:"name"`
	Input      string  `json:"input"`
	Output     string  `json:"output"`
	Error      string  `json:"error"`
	FileText   *string `json:"fileText"`
	FileExists *bool   `json:"fileExists"`
	Content    *string `json:"content"`
	Catalog    string  `json:"catalog"`
	Model      *string `json:"model"`
	Vendor     *string `json:"vendor"`
	Icon       *string `json:"icon"`
	Header     *string `json:"header"`
	Sort       *int    `json:"sort"`
}

func loadVendorSamples(t *testing.T) []vendorSample {
	t.Helper()
	raw, err := os.ReadFile(vendorFixture)
	if err != nil {
		t.Fatalf("读取夹具 %s: %v（路径深度写错会静默少测）", vendorFixture, err)
	}
	var samples []vendorSample
	if err := json.Unmarshal(raw, &samples); err != nil {
		t.Fatal(err)
	}
	if len(samples) != vendorFixtureExpected {
		t.Fatalf("夹具样本数 %d ≠ 期望 %d", len(samples), vendorFixtureExpected)
	}
	return samples
}

// canon 规范化 JSON 文本：去 BOM、解析后按 2 空格缩进重排，消除 .NET 的 CRLF / \uXXXX / BOM 差异。
func canon(t *testing.T, text string) string {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(strings.TrimPrefix(text, "\uFEFF")))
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

func apiJSON(t *testing.T, c Catalog) string {
	t.Helper()
	out, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func newVendorService(t *testing.T, withTemplate bool, template string) (svc *Service, runtimeDir string) {
	t.Helper()
	root := t.TempDir()
	runtimeDir = filepath.Join(root, "runtime")
	templateDir := filepath.Join(root, "template")
	for _, d := range []string{runtimeDir, templateDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if withTemplate {
		if err := os.WriteFile(filepath.Join(templateDir, CatalogFileName), []byte(template), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return New(filepath.Join(runtimeDir, CatalogFileName), filepath.Join(templateDir, CatalogFileName)), runtimeDir
}

func TestVendorGolden(t *testing.T) {
	samples := loadVendorSamples(t)
	ctx := context.Background()
	inputs := map[string]string{}
	catalogs := map[string]Catalog{}
	for _, s := range samples {
		if s.Kind == "vendor_normalize" {
			inputs[s.Name] = s.Input
		}
	}
	realTemplate := inputs["vendor_real_template"]
	ran := map[string]int{}

	t.Run("normalize", func(t *testing.T) {
		for _, s := range samples {
			if s.Kind != "vendor_normalize" {
				continue
			}
			ran[s.Kind]++
			svc, runtimeDir := newVendorService(t, false, "")
			c, ok, err := Decode([]byte(s.Input))
			if err != nil || !ok {
				t.Fatalf("%s: 输入解码: ok=%v %v", s.Name, ok, err)
			}
			saved, err := svc.Save(ctx, c)
			if s.Error != "" {
				if err == nil {
					t.Fatalf("%s: 应失败（%s）", s.Name, s.Error)
				}
				assertVendorError(t, s.Name, s.Error, err)
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", s.Name, err)
			}
			if canon(t, apiJSON(t, saved)) != canon(t, s.Output) {
				t.Fatalf("%s: 归一化结果不一致\n got %s\nwant %s", s.Name, apiJSON(t, saved), s.Output)
			}
			data, rerr := os.ReadFile(filepath.Join(runtimeDir, CatalogFileName))
			if rerr != nil || s.FileText == nil {
				t.Fatalf("%s: 运行时文件: %v", s.Name, rerr)
			}
			if canon(t, string(data)) != canon(t, *s.FileText) {
				t.Fatalf("%s: 文件形态与 .NET 不一致\n got %s\nwant %s", s.Name, data, *s.FileText)
			}
			// 文件形态为 PascalCase。
			if !strings.Contains(string(data), `"VendorName"`) || strings.Contains(string(data), `"vendorName"`) {
				t.Fatalf("%s: 文件形态应为 PascalCase:\n%s", s.Name, data)
			}
			catalogs[s.Name] = saved
		}
	})

	// 匹配用目录：vendor_resolve_catalog 经文件加载路径（不校验引用）；vendor_real_template 即归一化模板。
	for _, name := range []string{"vendor_resolve_catalog", "vendor_real_template"} {
		c, ok, err := Decode([]byte(inputs[name]))
		if err != nil || !ok {
			t.Fatalf("%s: %v", name, err)
		}
		n, err := Normalize(c, false)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		catalogs[name] = n
	}

	t.Run("resolve", func(t *testing.T) {
		resolvers := map[string]*Resolver{}
		for _, s := range samples {
			if s.Kind != "vendor_resolve" {
				continue
			}
			ran[s.Kind]++
			r, ok := resolvers[s.Catalog]
			if !ok {
				r = NewResolver(catalogs[s.Catalog])
				resolvers[s.Catalog] = r
			}
			model := ""
			if s.Model != nil {
				model = *s.Model
			}
			v, err := r.Resolve(model)
			if err != nil {
				t.Fatalf("%s Resolve(%q): %v", s.Catalog, model, err)
			}
			if v.VendorName != *s.Vendor || v.IconSvgBody != *s.Icon || v.HeaderBackground != *s.Header || v.SortOrder != *s.Sort {
				t.Fatalf("%s Resolve(%q): got %q %q %q %d want %q %q %q %d", s.Catalog, model,
					v.VendorName, v.IconSvgBody, v.HeaderBackground, v.SortOrder, *s.Vendor, *s.Icon, *s.Header, *s.Sort)
			}
		}
	})

	t.Run("getorcreate", func(t *testing.T) {
		for _, s := range samples {
			if s.Kind != "vendor_getorcreate" {
				continue
			}
			ran[s.Kind]++
			withTemplate := strings.HasSuffix(s.Name, "_with_template")
			svc, runtimeDir := newVendorService(t, withTemplate, realTemplate)
			runtimePath := filepath.Join(runtimeDir, CatalogFileName)
			if s.Content != nil {
				if err := os.WriteFile(runtimePath, []byte(*s.Content), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			c, err := svc.GetOrCreate(ctx)
			if s.Error != "" {
				if err == nil {
					t.Fatalf("%s: 应失败（%s）", s.Name, s.Error)
				}
				if !errors.Is(err, ErrInvalidJson) {
					t.Fatalf("%s: 错误类别 %v", s.Name, err)
				}
				continue
			}
			if err != nil {
				t.Fatalf("%s: %v", s.Name, err)
			}
			if canon(t, apiJSON(t, c)) != canon(t, s.Output) {
				t.Fatalf("%s: 加载结果不一致\n got %s\nwant %s", s.Name, apiJSON(t, c), s.Output)
			}
			_, statErr := os.Stat(runtimePath)
			if (statErr == nil) != *s.FileExists {
				t.Fatalf("%s: 文件存在性 got %v want %v", s.Name, statErr == nil, *s.FileExists)
			}
			if s.FileText != nil {
				data, rerr := os.ReadFile(runtimePath)
				if rerr != nil {
					t.Fatal(rerr)
				}
				if canon(t, string(data)) != canon(t, *s.FileText) {
					t.Fatalf("%s: 写回文件与 .NET 不一致\n got %s\nwant %s", s.Name, data, *s.FileText)
				}
			}
		}
	})

	// 各类实跑数硬断言（防过滤条件写错静默少测）。
	for kind, want := range map[string]int{"vendor_normalize": 15, "vendor_resolve": 88, "vendor_getorcreate": 12} {
		if ran[kind] != want {
			t.Fatalf("%s 实跑 %d ≠ 期望 %d（%v）", kind, ran[kind], want, ran)
		}
	}
	t.Logf("实跑分布: %v", ran)
}

// assertVendorError .NET 异常消息对照：引用不存在的厂商逐字一致；regex 无效消息只比对到「原因：」
// （.NET 的正则错误文案与 Go 不同）。
func assertVendorError(t *testing.T, name, want string, err error) {
	t.Helper()
	_, msg, _ := strings.Cut(want, ": ")
	if strings.HasPrefix(msg, "正则规则无效：") {
		prefix, _, _ := strings.Cut(msg, "，原因：")
		if !strings.HasPrefix(err.Error(), prefix+"，原因：") {
			t.Fatalf("%s: got %q want 前缀 %q", name, err.Error(), prefix+"，原因：")
		}
		return
	}
	if err.Error() != msg {
		t.Fatalf("%s: got %q want %q", name, err.Error(), msg)
	}
}
