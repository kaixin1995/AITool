package vendorcatalog

// 规则匹配与解析（对齐 ModelVendorCatalogService.ResolveVendor / IsMatch / SplitPatterns）。

import (
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
)

func toUpperRune(r rune) rune { return unicode.ToUpper(r) }

// Resolver 针对某一目录实例预建「厂商字典 + 排序后的规则」（对齐 .NET 按 catalog 实例缓存的解析上下文）。
// 并发安全；目录被替换时应重新创建。
type Resolver struct {
	vendors  map[string]Definition
	fallback Definition
	rules    []compiledRule
}

type compiledRule struct {
	rule    Rule
	vendor  string // 规范化后的厂商查找键（小写）
	regexes []*regexp.Regexp
	// regexErr：regex 模式非法时的编译错误（.NET 在匹配时抛 ArgumentException；文件加载路径不校验）。
	regexErr error
	wild     []*regexp.Regexp
	exact    []string
	pieces   []string
}

// NewResolver 为目录创建解析器。传入的应是已归一化的目录（未归一化的按「先出现者优先」建字典）。
func NewResolver(c Catalog) *Resolver {
	r := &Resolver{vendors: map[string]Definition{}}
	for _, v := range c.Vendors {
		key := strings.ToLower(v.VendorName)
		if _, exists := r.vendors[key]; !exists {
			r.vendors[key] = v
		}
	}
	if v, ok := r.vendors[strings.ToLower(UncategorizedVendorName)]; ok {
		r.fallback = v
	} else {
		r.fallback = fallbackVendor()
	}
	ordered := make([]Rule, len(c.Rules))
	copy(ordered, c.Rules)
	sortRulesStable(ordered)
	for _, rule := range ordered {
		cr := compiledRule{rule: rule, vendor: strings.ToLower(rule.VendorName)}
		for _, piece := range SplitPatterns(rule.Pattern) {
			cr.pieces = append(cr.pieces, piece)
			switch normalizeMatchType(rule.MatchType) {
			case "exact":
				cr.exact = append(cr.exact, piece)
			case "regex":
				re, err := compileRegex(piece)
				if err != nil {
					if cr.regexErr == nil {
						cr.regexErr = err
					}
					cr.regexes = append(cr.regexes, nil)
				} else {
					cr.regexes = append(cr.regexes, re)
				}
			default:
				// 通配符翻译不会失败。
				cr.wild = append(cr.wild, mustCompile(wildcardRegexSource(piece)))
			}
		}
		r.rules = append(r.rules, cr)
	}
	return r
}

func sortRulesStable(rules []Rule) {
	sort.SliceStable(rules, func(i, j int) bool {
		if rules[i].Priority != rules[j].Priority {
			return rules[i].Priority < rules[j].Priority
		}
		return compareOrdinalIgnoreCase(rules[i].Pattern, rules[j].Pattern) < 0
	})
}

// Resolve 根据模型名称解析厂商：按 Priority、Pattern 顺序逐条匹配；规则引用了不存在的厂商则跳过；
// 全部未命中 → 「未分类」。regex 模式非法时返回错误（对齐 .NET 匹配时抛出的异常）。
func (r *Resolver) Resolve(modelName string) (Definition, error) {
	normalizedName := strings.TrimSpace(modelName)
	for i := range r.rules {
		cr := &r.rules[i]
		if _, ok := r.vendors[cr.vendor]; !ok {
			continue
		}
		matched, err := cr.match(normalizedName)
		if err != nil {
			return Definition{}, err
		}
		if matched {
			return r.vendors[cr.vendor], nil
		}
	}
	return r.fallback, nil
}

// ResolveVendor 便捷函数：针对目录解析一次厂商（内部按 .NET 规则排序后匹配）。
func ResolveVendor(c Catalog, modelName string) Definition {
	v, err := NewResolver(c).Resolve(modelName)
	if err != nil {
		// 与 .NET 一致：非法 regex 让请求失败，而不是静默归入「未分类」。
		panic("vendorcatalog: " + err.Error())
	}
	return v
}

func (cr *compiledRule) match(modelName string) (bool, error) {
	if modelName == "" || strings.TrimSpace(cr.rule.Pattern) == "" {
		return false, nil
	}
	if len(cr.pieces) == 0 {
		return false, nil
	}
	switch normalizeMatchType(cr.rule.MatchType) {
	case "exact":
		for _, piece := range cr.exact {
			if compareOrdinalIgnoreCase(modelName, piece) == 0 {
				return true, nil
			}
		}
	case "regex":
		for i, re := range cr.regexes {
			if re == nil {
				if cr.regexErr != nil {
					return false, fmt.Errorf("正则规则无效：%s，原因：%v", cr.pieces[i], cr.regexErr)
				}
				continue
			}
			if re.MatchString(modelName) {
				return true, nil
			}
		}
	default:
		for _, re := range cr.wild {
			if re.MatchString(modelName) {
				return true, nil
			}
		}
	}
	return false, nil
}

// compileRegex 编译 regex 类型模式（对齐 new Regex(pattern, IgnoreCase | CultureInvariant)）。
// 注：.NET 正则的回溯引用/环视等特性 RE2 不支持——这类模式在保存校验时会被 Go 拒绝（.NET 接受）。
func compileRegex(piece string) (*regexp.Regexp, error) {
	return regexp.Compile("(?i)" + piece)
}

// wildcardRegexSource 通配符模式 → 正则源（对齐 "^" + Regex.Escape(pattern).Replace("\\*", ".*") + "$"）：
// * → .*，其余字符按字面量。
func wildcardRegexSource(pattern string) string {
	var b strings.Builder
	b.WriteString("(?i)^")
	for _, r := range pattern {
		if r == '*' {
			b.WriteString(".*")
		} else {
			b.WriteString(regexp.QuoteMeta(string(r)))
		}
	}
	b.WriteString("$")
	return b.String()
}

func mustCompile(src string) *regexp.Regexp {
	re, err := regexp.Compile(src)
	if err != nil {
		panic("vendorcatalog: 通配符翻译产生非法正则: " + err.Error())
	}
	return re
}
