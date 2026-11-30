package vendorcatalog

// 服务与解析器的非向量行为测试：非法 regex 的错误传播、通配符字面量转义、内嵌兜底、解码边界、并发。

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestResolverInvalidRegexPropagates(t *testing.T) {
	// 文件加载路径不校验规则：非法 regex 到匹配时才报错（对齐 .NET Regex 构造异常）。
	c, ok, err := Decode([]byte(`{"vendors":[{"vendorName":"A"}],"rules":[{"vendorName":"A","matchType":"regex","pattern":"(unclosed"}]}`))
	if err != nil || !ok {
		t.Fatalf("%v", err)
	}
	n, err := Normalize(c, false)
	if err != nil {
		t.Fatalf("加载路径不应校验 regex: %v", err)
	}
	r := NewResolver(n)
	if _, err := r.Resolve("anything"); err == nil || !strings.HasPrefix(err.Error(), "正则规则无效：(unclosed，原因：") {
		t.Fatalf("匹配时应报非法 regex: %v", err)
	}
	// 空模型名：.NET IsMatch 对空白模型名直接 false（不触碰 regex）。
	if v, err := r.Resolve("  "); err != nil || v.VendorName != UncategorizedVendorName {
		t.Fatalf("空白模型名应直接未分类: %+v %v", v, err)
	}
	if _, err := Normalize(c, true); err == nil || !strings.HasPrefix(err.Error(), "正则规则无效：(unclosed，原因：") {
		t.Fatalf("保存路径应校验 regex: %v", err)
	}
}

func TestWildcardLiteralEscaping(t *testing.T) {
	c, _, _ := Decode([]byte(`{"vendors":[{"vendorName":"A"},{"vendorName":"B"}],"rules":[
		{"vendorName":"A","pattern":"a.b*c+d?(e)|[f]{g}^h$i#j,k+l"},
		{"vendorName":"B","pattern":"*","priority":1}]}`))
	n, err := Normalize(c, true)
	if err != nil {
		t.Fatal(err)
	}
	r := NewResolver(n)
	cases := map[string]string{
		"a.bXc+d?(e)|[f]{g}^h$i#j": "A", "a.b*c+d?(e)|[f]{g}^h$i#j": "A", "k+l": "A", "K+L": "A",
		"aabXc+d?(e)|[f]{g}^h$i#j": "B", "kxl": "B", "x": "B", "k+l extra": "B",
	}
	for model, want := range cases {
		v, err := r.Resolve(model)
		if err != nil || v.VendorName != want {
			t.Errorf("Resolve(%q): got %q %v want %q", model, v.VendorName, err, want)
		}
	}
	// 空白模型名：.NET IsMatch 对空白模型名直接 false，不匹配任何规则（含 *）→ 未分类。
	if v, _ := r.Resolve(""); v.VendorName != UncategorizedVendorName {
		t.Fatalf("空白模型名不匹配任何规则（含 *）: %q", v.VendorName)
	}
}

func TestEmbeddedTemplateAndDecode(t *testing.T) {
	svc := NewDefault(t.TempDir())
	c, err := svc.GetOrCreate(context.Background())
	if err != nil || len(c.Vendors) != 1 {
		t.Fatalf("无模板无兜底应仅含未分类: %+v %v", c, err)
	}
	svc = NewDefault(t.TempDir())
	svc.SetEmbeddedTemplate(DefaultTemplate)
	c, err = svc.GetOrCreate(context.Background())
	if err != nil || len(c.Vendors) != 39 || len(c.Rules) != 38 {
		t.Fatalf("内嵌模板: vendors=%d rules=%d %v", len(c.Vendors), len(c.Rules), err)
	}
	// 厂商匹配不做 namespace 剥离：z-ai/glm-5.2 在默认目录下归「未分类」（.NET 同）。
	if v, err := NewResolver(c).Resolve("glm-5.2"); err != nil || v.VendorName != "智谱" {
		t.Fatalf("默认目录应解析 GLM: %+v %v", v, err)
	}
	if v, err := NewResolver(c).Resolve("z-ai/glm-5.2"); err != nil || v.VendorName != UncategorizedVendorName {
		t.Fatalf("带 namespace 的模型名不做剥离: %+v %v", v, err)
	}
	data, err := os.ReadFile(filepath.Join(svc.CatalogPath()))
	if err != nil {
		t.Fatal(err)
	}
	// Go 写出的文件不带 BOM（.NET 写出的带）；两边的读取都兼容 BOM 与否。
	if strings.HasPrefix(string(data), "\uFEFF") || !strings.Contains(string(data), `"VendorName"`) {
		t.Fatalf("运行时文件形态异常: %.80s", data)
	}
	// 解码：BOM 剥离、PascalCase、非可空整数 null 报错、JSON null 字面量、大小写重复键精确优先。
	bom := append([]byte("\uFEFF"), []byte(`{"Vendors":[{"VendorName":"A","SortOrder":3}],"Rules":[{"VendorName":"A"}]}`)...)
	c2, ok, err := Decode(bom)
	if err != nil || !ok || len(c2.Vendors) != 1 || c2.Vendors[0].SortOrder != 3 || c2.Rules[0].MatchType != "wildcard" {
		t.Fatalf("BOM/PascalCase 解码: %+v %v", c2, err)
	}
	if _, ok, err := Decode([]byte(`null`)); err != nil || ok {
		t.Fatalf("null 字面量应 ok=false: %v %v", ok, err)
	}
	for _, bad := range []string{
		`{"vendors":[{"vendorName":"A","sortOrder":null}]}`,
		`{"vendors":[{"vendorName":"A","sortOrder":"3"}]}`,
		`{"rules":[{"priority":1.5}]}`,
		`{"vendors":{}}`,
		`{`, `[1]`,
	} {
		if _, _, err := Decode([]byte(bad)); !errors.Is(err, ErrInvalidJson) {
			t.Errorf("Decode(%s) 应为 ErrInvalidJson: %v", bad, err)
		}
	}
	// null 字符串与 null 列表合法。
	c3, ok, err := Decode([]byte(`{"vendors":null,"rules":[{"vendorName":null,"pattern":"x*"}]}`))
	if err != nil || !ok || c3.Vendors == nil || c3.Rules == nil || c3.Rules[0].VendorName != "" {
		t.Fatalf("null 字段: %+v %v", c3, err)
	}
	// 空模式拆分。
	if p := SplitPatterns(" a, ，b ,,c "); len(p) != 3 || p[0] != "a" || p[2] != "c" {
		t.Fatalf("SplitPatterns: %v", p)
	}
	if p := SplitPatterns("  "); p != nil {
		t.Fatalf("SplitPatterns 空白: %v", p)
	}
}

func TestResolveVendorPanicsOnInvalidRegex(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Fatal("非法 regex 应 panic（由上层恢复为 500，对齐 .NET 未处理异常）")
		}
	}()
	ResolveVendor(Catalog{Vendors: []Definition{{VendorName: "A"}}, Rules: []Rule{{VendorName: "A", MatchType: "regex", Pattern: "["}}}, "x")
}

func TestResolverConcurrent(t *testing.T) {
	svc := NewDefault(t.TempDir())
	svc.SetEmbeddedTemplate(DefaultTemplate)
	c, err := svc.GetOrCreate(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	r := NewResolver(c)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 300; j++ {
				if _, err := r.Resolve("gpt-4o"); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
}
