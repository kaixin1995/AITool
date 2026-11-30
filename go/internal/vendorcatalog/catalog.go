// Package vendorcatalog 模型厂商目录（对齐 .NET ModelVendorCatalogService）。
//
// 厂商配置以软件运行目录中的 model-vendor-catalog.json 为准（PascalCase、源码目录中的文件只作首次生成模板）。
// 规则匹配类型：exact（忽略大小写相等）/ regex / wildcard（* 通配，其余字符按字面量；默认）。
// 一条规则的 Pattern 可用英文/中文逗号分隔多个模式。按 Priority 升序、再按 Pattern 忽略大小写排序，
// 逐条匹配，命中即返回；规则引用了不存在的厂商则跳过；全部未命中 → 「未分类」（目录里没有则用内置兜底）。
//
// JSON 解码对齐 System.Text.Json：属性名不区分大小写、未知属性忽略、缺失属性取 C# 初始值
// （MatchType="wildcard"、列表为空）；非可空整数收到 null 即失败。
package vendorcatalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	// CatalogFileName 运行时厂商目录文件名。
	CatalogFileName = "model-vendor-catalog.json"
	// UncategorizedVendorName 未分类厂商名称。
	UncategorizedVendorName = "未分类"
	// DefaultHeaderBackground 厂商头部背景色缺省值。
	DefaultHeaderBackground = "#f8fafc"
)

// ErrInvalidJson 厂商目录 JSON 不合法（对齐 JsonException）。
var ErrInvalidJson = errors.New("vendorcatalog: 厂商目录 JSON 不合法")

// Definition 厂商定义。
type Definition struct {
	VendorName       string `json:"vendorName"`
	IconSvgBody      string `json:"iconSvgBody"`
	HeaderBackground string `json:"headerBackground"`
	SortOrder        int    `json:"sortOrder"`
}

// Rule 厂商匹配规则。
type Rule struct {
	VendorName string `json:"vendorName"`
	MatchType  string `json:"matchType"`
	Pattern    string `json:"pattern"`
	Priority   int    `json:"priority"`
}

// Catalog 厂商目录。
type Catalog struct {
	Vendors []Definition `json:"vendors"`
	Rules   []Rule       `json:"rules"`
}

// ---- 文件形态（PascalCase，对齐服务内部 JsonOptions）----

type definitionFile struct {
	VendorName       string `json:"VendorName"`
	IconSvgBody      string `json:"IconSvgBody"`
	HeaderBackground string `json:"HeaderBackground"`
	SortOrder        int    `json:"SortOrder"`
}

type ruleFile struct {
	VendorName string `json:"VendorName"`
	MatchType  string `json:"MatchType"`
	Pattern    string `json:"Pattern"`
	Priority   int    `json:"Priority"`
}

type catalogFile struct {
	Vendors []definitionFile `json:"Vendors"`
	Rules   []ruleFile       `json:"Rules"`
}

// MarshalFile 文件形态 JSON（PascalCase；indent 为缩进串，通常传 "  "）。
func MarshalFile(c Catalog, indent string) ([]byte, error) {
	f := catalogFile{Vendors: make([]definitionFile, 0, len(c.Vendors)), Rules: make([]ruleFile, 0, len(c.Rules))}
	for _, v := range c.Vendors {
		f.Vendors = append(f.Vendors, definitionFile{v.VendorName, v.IconSvgBody, v.HeaderBackground, v.SortOrder})
	}
	for _, r := range c.Rules {
		f.Rules = append(f.Rules, ruleFile{r.VendorName, r.MatchType, r.Pattern, r.Priority})
	}
	return json.MarshalIndent(f, "", indent)
}

// UnmarshalJSON 请求体/文件解码（System.Text.Json 语义）。JSON null 字面量 → ok=false。
func Decode(b []byte) (c Catalog, ok bool, err error) {
	// File.ReadAllText 会吞掉 UTF-8 BOM；.NET 写出的文件带 BOM。
	b = []byte(strings.TrimPrefix(string(b), "\uFEFF"))
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return c, false, fmt.Errorf("%w: %v", ErrInvalidJson, err)
	}
	if raw == nil {
		return c, false, nil
	}
	c = Catalog{Vendors: []Definition{}, Rules: []Rule{}}
	if v, found := lookupKey(raw, "vendors"); found && !isJSONNull(v) {
		var items []json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return c, false, fmt.Errorf("%w: vendors: %v", ErrInvalidJson, err)
		}
		for i, it := range items {
			var d Definition
			if err := d.UnmarshalJSON(it); err != nil {
				return c, false, fmt.Errorf("%w: vendors[%d]: %v", ErrInvalidJson, i, err)
			}
			c.Vendors = append(c.Vendors, d)
		}
	}
	if v, found := lookupKey(raw, "rules"); found && !isJSONNull(v) {
		var items []json.RawMessage
		if err := json.Unmarshal(v, &items); err != nil {
			return c, false, fmt.Errorf("%w: rules: %v", ErrInvalidJson, err)
		}
		for i, it := range items {
			var r Rule
			if err := r.UnmarshalJSON(it); err != nil {
				return c, false, fmt.Errorf("%w: rules[%d]: %v", ErrInvalidJson, i, err)
			}
			c.Rules = append(c.Rules, r)
		}
	}
	return c, true, nil
}

func (c *Catalog) UnmarshalJSON(b []byte) error {
	parsed, ok, err := Decode(b)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: 厂商目录不能为 null", ErrInvalidJson)
	}
	*c = parsed
	return nil
}

func decodeObject(b []byte, what string) (map[string]json.RawMessage, error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("%w: %s 不能为 null", ErrInvalidJson, what)
	}
	return raw, nil
}

func decodeString(raw map[string]json.RawMessage, key string, dst *string) error {
	v, ok := lookupKey(raw, key)
	if !ok || isJSONNull(v) {
		return nil
	}
	if err := json.Unmarshal(v, dst); err != nil {
		return fmt.Errorf("%s: %v", key, err)
	}
	return nil
}

func decodeInt(raw map[string]json.RawMessage, key string, dst *int) error {
	v, ok := lookupKey(raw, key)
	if !ok {
		return nil
	}
	if isJSONNull(v) {
		return fmt.Errorf("%s: %w", key, ErrInvalidJson)
	}
	if err := json.Unmarshal(v, dst); err != nil {
		return fmt.Errorf("%s: %v", key, err)
	}
	return nil
}

func (d *Definition) UnmarshalJSON(b []byte) error {
	raw, err := decodeObject(b, "厂商")
	if err != nil {
		return err
	}
	*d = Definition{}
	for _, f := range []struct {
		key string
		dst *string
	}{{"vendorName", &d.VendorName}, {"iconSvgBody", &d.IconSvgBody}, {"headerBackground", &d.HeaderBackground}} {
		if err := decodeString(raw, f.key, f.dst); err != nil {
			return err
		}
	}
	return decodeInt(raw, "sortOrder", &d.SortOrder)
}

func (r *Rule) UnmarshalJSON(b []byte) error {
	raw, err := decodeObject(b, "规则")
	if err != nil {
		return err
	}
	*r = Rule{MatchType: "wildcard"}
	for _, f := range []struct {
		key string
		dst *string
	}{{"vendorName", &r.VendorName}, {"matchType", &r.MatchType}, {"pattern", &r.Pattern}} {
		if err := decodeString(raw, f.key, f.dst); err != nil {
			return err
		}
	}
	return decodeInt(raw, "priority", &r.Priority)
}

// lookupKey 不区分大小写查找属性（精确匹配优先）。
func lookupKey(raw map[string]json.RawMessage, key string) (json.RawMessage, bool) {
	if v, ok := raw[key]; ok {
		return v, true
	}
	for k, v := range raw {
		if strings.EqualFold(k, key) {
			return v, true
		}
	}
	return nil, false
}

func isJSONNull(v json.RawMessage) bool { return string(v) == "null" }

// ---- 归一化 ----

var (
	svgRe      = regexp.MustCompile(`(?i)^<svg\b([^>]*)>([\s\S]*)</svg>$`)
	viewBoxRe  = regexp.MustCompile(`(?i)\bviewbox\s*=\s*(?:"([^"]*)"|'([^']*)')`)
	splitChars = "，,"
)

// Normalize 规范化厂商目录：厂商按名称（忽略大小写）去重保留首条、图标 SVG 归一化、背景色缺省、
// 按排序号与名称排序、缺「未分类」则补兜底；规则剔除空模式、匹配类型归一、按优先级与模式排序。
// validateRuleReferences=true 时（保存路径）校验规则引用的厂商存在、regex 模式合法。
func Normalize(c Catalog, validateRuleReferences bool) (Catalog, error) {
	vendors := make([]Definition, 0, len(c.Vendors))
	index := map[string]int{}
	for _, v := range c.Vendors {
		if strings.TrimSpace(v.VendorName) == "" {
			continue
		}
		name := strings.TrimSpace(v.VendorName)
		if _, dup := index[strings.ToLower(name)]; dup {
			continue
		}
		index[strings.ToLower(name)] = len(vendors)
		header := strings.TrimSpace(v.HeaderBackground)
		if header == "" {
			header = DefaultHeaderBackground
		}
		vendors = append(vendors, Definition{
			VendorName:       name,
			IconSvgBody:      normalizeIconSvgBody(v.IconSvgBody),
			HeaderBackground: header,
			SortOrder:        v.SortOrder,
		})
	}
	sort.SliceStable(vendors, func(i, j int) bool {
		if vendors[i].SortOrder != vendors[j].SortOrder {
			return vendors[i].SortOrder < vendors[j].SortOrder
		}
		return compareOrdinalIgnoreCase(vendors[i].VendorName, vendors[j].VendorName) < 0
	})
	if _, ok := index[strings.ToLower(UncategorizedVendorName)]; !ok {
		vendors = append(vendors, fallbackVendor())
	}

	rules := make([]Rule, 0, len(c.Rules))
	for _, r := range c.Rules {
		if strings.TrimSpace(r.Pattern) == "" {
			continue
		}
		rules = append(rules, Rule{
			VendorName: strings.TrimSpace(r.VendorName),
			MatchType:  normalizeMatchType(r.MatchType),
			Pattern:    strings.TrimSpace(r.Pattern),
			Priority:   r.Priority,
		})
	}
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].Priority != rules[j].Priority {
			return rules[i].Priority < rules[j].Priority
		}
		return compareOrdinalIgnoreCase(rules[i].Pattern, rules[j].Pattern) < 0
	})

	if validateRuleReferences {
		for _, r := range rules {
			if _, ok := index[strings.ToLower(r.VendorName)]; !ok {
				return Catalog{}, fmt.Errorf("匹配规则引用了不存在的厂商：%s", r.VendorName)
			}
		}
		for _, r := range rules {
			if r.MatchType != "regex" {
				continue
			}
			for _, piece := range SplitPatterns(r.Pattern) {
				if _, err := compileRegex(piece); err != nil {
					return Catalog{}, fmt.Errorf("正则规则无效：%s，原因：%v", piece, err)
				}
			}
		}
	}
	return Catalog{Vendors: vendors, Rules: rules}, nil
}

func fallbackVendor() Definition {
	return Definition{VendorName: UncategorizedVendorName, HeaderBackground: DefaultHeaderBackground, SortOrder: 999}
}

func normalizeMatchType(matchType string) string {
	switch strings.ToLower(strings.TrimSpace(matchType)) {
	case "exact":
		return "exact"
	case "regex":
		return "regex"
	default:
		return "wildcard"
	}
}

// normalizeIconSvgBody 规范化图标 SVG 内容：完整 <svg …>…</svg> 只保留 viewBox 与内容；
// 没有 viewBox 则只保留内容；其它形态原样（去首尾空白）返回。
func normalizeIconSvgBody(iconSvgBody string) string {
	normalized := strings.TrimSpace(iconSvgBody)
	if normalized == "" {
		return ""
	}
	m := svgRe.FindStringSubmatch(normalized)
	if m == nil {
		return normalized
	}
	body := strings.TrimSpace(m[2])
	attrs := m[1]
	vm := viewBoxRe.FindStringSubmatch(attrs)
	if vm == nil {
		return body
	}
	viewBox := strings.TrimSpace(vm[1] + vm[2])
	if viewBox == "" {
		return body
	}
	return `<svg viewBox="` + viewBox + `">` + body + `</svg>`
}

// SplitPatterns 拆分多条匹配模式（英文/中文逗号分隔，去空白、去空项）。
func SplitPatterns(pattern string) []string {
	var out []string
	for _, piece := range strings.FieldsFunc(pattern, func(r rune) bool { return strings.ContainsRune(splitChars, r) }) {
		piece = strings.TrimSpace(piece)
		if piece != "" {
			out = append(out, piece)
		}
	}
	return out
}

// compareOrdinalIgnoreCase 对齐 string.Compare(…, StringComparison.OrdinalIgnoreCase)：逐码点比较大写形式。
func compareOrdinalIgnoreCase(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		ra, wa := utf8.DecodeRuneInString(a)
		rb, wb := utf8.DecodeRuneInString(b)
		if ra != rb {
			ua, ub := toUpperRune(ra), toUpperRune(rb)
			if ua != ub {
				if ua < ub {
					return -1
				}
				return 1
			}
		}
		a, b = a[wa:], b[wb:]
	}
	switch {
	case len(a) > 0:
		return 1
	case len(b) > 0:
		return -1
	}
	return 0
}
