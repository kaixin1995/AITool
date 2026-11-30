// Package pricing 模型价格服务（对齐 .NET ModelPricingService / IModelPricingService）。
//
// 价格表存放在软件运行目录的 model-pricing.json（非数据库）：首次运行从模板生成、编辑保存后立即生效、
// 读取时按文件改动时间自动刷新缓存。计价基准恒为 USD（单价 / 百万 tokens）；UsdToCny 仅用于前端展示换算。
// 提供模型名归一化匹配（精确 → 去 namespace 前缀 → 去日期后缀 → 去 effort 后缀）与按用量的成本计算
// （峰谷条目按请求时间落在高峰窗口内外选取档位）。
//
// 金额一律 decimal（禁止 float64）。JSON 解码对齐 System.Text.Json：
// 属性名不区分大小写、未知属性忽略、非可空属性收到 null / 类型不匹配即整体失败、
// 缺失属性取 C# 属性初始值（UsdToCny=6.74、Models=[]、PeakTimeZoneOffsetMinutes=480）。
package pricing

import (
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/kaixin1995/AITool/go/internal/decimal"
)

const (
	// CatalogFileName 运行时价格表文件名。
	CatalogFileName = "model-pricing.json"
	// DefaultUsdToCny 汇率缺省值。
	DefaultUsdToCny = "6.74"
	// DefaultPeakTimeZoneOffsetMinutes 高峰时区缺省（北京时间）。
	DefaultPeakTimeZoneOffsetMinutes = 480
)

// ErrInvalidJson 价格表 JSON 不合法（对齐 JsonException；模型列表为 null 对应 .NET 的空引用）。
var ErrInvalidJson = errors.New("pricing: 价格表 JSON 不合法")

// OffPeakPricing 单个模型的低峰档价格（USD / 百万 tokens）。未配置 offPeak 的模型恒用基准价。
type OffPeakPricing struct {
	Input      decimal.Decimal  `json:"input"`
	Output     decimal.Decimal  `json:"output"`
	CacheRead  decimal.Decimal  `json:"cacheRead"`
	CacheWrite *decimal.Decimal `json:"cacheWrite"` // nil = null（默认与基准一致）
}

// PriceEntry 单个模型的价格条目。
type PriceEntry struct {
	Id                        string          `json:"id"`
	DisplayName               string          `json:"displayName"`
	VendorName                *string         `json:"vendorName"` // 仅 GET 时由服务端按厂商规则填充；保存时忽略
	Input                     decimal.Decimal `json:"input"`
	Output                    decimal.Decimal `json:"output"`
	CacheRead                 decimal.Decimal `json:"cacheRead"`
	CacheWrite                decimal.Decimal `json:"cacheWrite"`
	OffPeak                   *OffPeakPricing `json:"offPeak"`
	PeakWindows               []string        `json:"peakWindows"` // "HH:mm-HH:mm"，支持跨午夜
	PeakTimeZoneOffsetMinutes int             `json:"peakTimeZoneOffsetMinutes"`
}

// Catalog 模型价格表。
type Catalog struct {
	UsdToCny decimal.Decimal `json:"usdToCny"`
	Models   []PriceEntry    `json:"models"`
}

// API 形态（MVC 默认选项）：camelCase、null 显式输出（vendorName/offPeak/peakWindows 为 null 时输出 null）。

// ---- 文件形态：camelCase、null 省略、两空格缩进（.NET 服务内部 JsonOptions）----

type offPeakFile struct {
	Input      decimal.Decimal  `json:"input"`
	Output     decimal.Decimal  `json:"output"`
	CacheRead  decimal.Decimal  `json:"cacheRead"`
	CacheWrite *decimal.Decimal `json:"cacheWrite,omitempty"`
}

type entryFile struct {
	Id                        string          `json:"id"`
	DisplayName               string          `json:"displayName"`
	VendorName                *string         `json:"vendorName,omitempty"`
	Input                     decimal.Decimal `json:"input"`
	Output                    decimal.Decimal `json:"output"`
	CacheRead                 decimal.Decimal `json:"cacheRead"`
	CacheWrite                decimal.Decimal `json:"cacheWrite"`
	OffPeak                   *offPeakFile    `json:"offPeak,omitempty"`
	PeakWindows               []string        `json:"peakWindows,omitempty"`
	PeakTimeZoneOffsetMinutes int             `json:"peakTimeZoneOffsetMinutes"`
}

type catalogFile struct {
	UsdToCny decimal.Decimal `json:"usdToCny"`
	Models   []entryFile     `json:"models"`
}

// MarshalFile 文件形态 JSON（对齐 .NET JsonSerializer.Serialize(catalog, JsonOptions)：
// camelCase、null 省略；indent 为缩进串，通常传 "  "）。
func MarshalFile(c Catalog, indent string) ([]byte, error) {
	f := catalogFile{UsdToCny: c.UsdToCny, Models: make([]entryFile, 0, len(c.Models))}
	for _, m := range c.Models {
		e := entryFile{
			Id: m.Id, DisplayName: m.DisplayName, VendorName: m.VendorName,
			Input: m.Input, Output: m.Output, CacheRead: m.CacheRead, CacheWrite: m.CacheWrite,
			PeakWindows: m.PeakWindows, PeakTimeZoneOffsetMinutes: m.PeakTimeZoneOffsetMinutes,
		}
		if m.OffPeak != nil {
			e.OffPeak = &offPeakFile{Input: m.OffPeak.Input, Output: m.OffPeak.Output, CacheRead: m.OffPeak.CacheRead, CacheWrite: m.OffPeak.CacheWrite}
		}
		f.Models = append(f.Models, e)
	}
	return json.MarshalIndent(f, "", indent)
}

// UnmarshalJSON API 请求体解码（System.Text.Json 语义）。JSON null 字面量 → 错误。
func (c *Catalog) UnmarshalJSON(b []byte) error {
	parsed, ok, err := DecodeCatalog(b)
	if err != nil {
		return err
	}
	if !ok {
		return fmt.Errorf("%w: 价格表不能为 null", ErrInvalidJson)
	}
	*c = parsed
	return nil
}

// DecodeCatalog 解码价格表 JSON（文件与请求体共用）。ok=false 表示 JSON null 字面量
// （.NET 反序列化得到 null 引用：保存路径报空引用、加载路径回退模板）。
func DecodeCatalog(b []byte) (c Catalog, ok bool, err error) {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return c, false, fmt.Errorf("%w: %v", ErrInvalidJson, err)
	}
	if raw == nil {
		return c, false, nil
	}
	c.UsdToCny = decimal.MustParse(DefaultUsdToCny)
	c.Models = []PriceEntry{}
	for _, key := range []string{"usdToCny", "models"} {
		v, found := lookupKey(raw, key)
		if !found {
			continue
		}
		if key == "usdToCny" {
			if err := c.UsdToCny.UnmarshalJSON(v); err != nil {
				return c, false, fmt.Errorf("%w: usdToCny: %v", ErrInvalidJson, err)
			}
			continue
		}
		if isJSONNull(v) {
			// .NET：显式 null 覆盖属性初始值 [] → 归一化时抛 NullReferenceException。
			c.Models = nil
			continue
		}
		var entries []json.RawMessage
		if err := json.Unmarshal(v, &entries); err != nil {
			return c, false, fmt.Errorf("%w: models: %v", ErrInvalidJson, err)
		}
		c.Models = make([]PriceEntry, 0, len(entries))
		for i, e := range entries {
			var entry PriceEntry
			if err := json.Unmarshal(e, &entry); err != nil {
				return c, false, fmt.Errorf("%w: models[%d]: %v", ErrInvalidJson, i, err)
			}
			c.Models = append(c.Models, entry)
		}
	}
	return c, true, nil
}

// UnmarshalJSON 条目解码：非可空数值收到 null 即失败；id/displayName/vendorName 可为 null。
func (p *PriceEntry) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if raw == nil {
		return fmt.Errorf("%w: 价格条目不能为 null", ErrInvalidJson)
	}
	*p = PriceEntry{PeakTimeZoneOffsetMinutes: DefaultPeakTimeZoneOffsetMinutes}
	decodeDecimal := func(key string, dst *decimal.Decimal) error {
		v, ok := lookupKey(raw, key)
		if !ok {
			return nil
		}
		if err := dst.UnmarshalJSON(v); err != nil {
			return fmt.Errorf("%s: %v", key, err)
		}
		return nil
	}
	if v, ok := lookupKey(raw, "id"); ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &p.Id); err != nil {
			return fmt.Errorf("id: %v", err)
		}
	}
	if v, ok := lookupKey(raw, "displayName"); ok && !isJSONNull(v) {
		if err := json.Unmarshal(v, &p.DisplayName); err != nil {
			return fmt.Errorf("displayName: %v", err)
		}
	}
	if v, ok := lookupKey(raw, "vendorName"); ok && !isJSONNull(v) {
		var s string
		if err := json.Unmarshal(v, &s); err != nil {
			return fmt.Errorf("vendorName: %v", err)
		}
		p.VendorName = &s
	}
	for _, f := range []struct {
		key string
		dst *decimal.Decimal
	}{{"input", &p.Input}, {"output", &p.Output}, {"cacheRead", &p.CacheRead}, {"cacheWrite", &p.CacheWrite}} {
		if err := decodeDecimal(f.key, f.dst); err != nil {
			return err
		}
	}
	if v, ok := lookupKey(raw, "offPeak"); ok && !isJSONNull(v) {
		var op OffPeakPricing
		if err := json.Unmarshal(v, &op); err != nil {
			return fmt.Errorf("offPeak: %v", err)
		}
		p.OffPeak = &op
	}
	if v, ok := lookupKey(raw, "peakWindows"); ok && !isJSONNull(v) {
		var ws []string
		if err := json.Unmarshal(v, &ws); err != nil {
			return fmt.Errorf("peakWindows: %v", err)
		}
		p.PeakWindows = ws
	}
	if v, ok := lookupKey(raw, "peakTimeZoneOffsetMinutes"); ok {
		if isJSONNull(v) {
			return fmt.Errorf("peakTimeZoneOffsetMinutes: %w", ErrInvalidJson)
		}
		if err := json.Unmarshal(v, &p.PeakTimeZoneOffsetMinutes); err != nil {
			return fmt.Errorf("peakTimeZoneOffsetMinutes: %v", err)
		}
	}
	return nil
}

// UnmarshalJSON 低峰档解码：input/output/cacheRead 非可空；cacheWrite 可为 null。
func (o *OffPeakPricing) UnmarshalJSON(b []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(b, &raw); err != nil {
		return err
	}
	if raw == nil {
		return fmt.Errorf("%w: offPeak 不能为 null", ErrInvalidJson)
	}
	for _, f := range []struct {
		key string
		dst *decimal.Decimal
	}{{"input", &o.Input}, {"output", &o.Output}, {"cacheRead", &o.CacheRead}} {
		v, ok := lookupKey(raw, f.key)
		if !ok {
			continue
		}
		if err := f.dst.UnmarshalJSON(v); err != nil {
			return fmt.Errorf("offPeak.%s: %v", f.key, err)
		}
	}
	if v, ok := lookupKey(raw, "cacheWrite"); ok && !isJSONNull(v) {
		var d decimal.Decimal
		if err := d.UnmarshalJSON(v); err != nil {
			return fmt.Errorf("offPeak.cacheWrite: %v", err)
		}
		o.CacheWrite = &d
	}
	return nil
}

// lookupKey 不区分大小写查找属性（System.Text.Json PropertyNameCaseInsensitive；精确匹配优先）。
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
	// \p{Nd}：.NET 正则的 \d 匹配全部 Unicode 十进制数字（非仅 ASCII）。
	dateSuffixRe   = regexp.MustCompile(`-\p{Nd}{8}$`)
	effortSuffixRe = regexp.MustCompile(`(?i)-(low|medium|high|xhigh|minimal)$`)
)

var (
	minUsdToCny = decimal.MustParse("0.01")
	maxUsdToCny = decimal.MustParse("100")
)

// Normalize 规范化价格表：ID 去重（保留首条）、负价归零、峰谷字段校验、汇率范围钳制、按 ID 排序。
// models 为 nil（JSON 显式 null）时返回错误（对齐 .NET 的 NullReferenceException）。
func Normalize(c Catalog) (Catalog, error) {
	if c.Models == nil {
		return Catalog{}, errModelsNull
	}
	usd := c.UsdToCny
	switch {
	case !usd.GreaterThan(decimal.Zero):
		usd = decimal.MustParse(DefaultUsdToCny)
	case usd.LessThan(minUsdToCny):
		usd = minUsdToCny
	case usd.GreaterThan(maxUsdToCny):
		usd = maxUsdToCny
	}
	out := Catalog{UsdToCny: usd, Models: make([]PriceEntry, 0, len(c.Models))}
	seen := map[string]bool{}
	for _, model := range c.Models {
		id := strings.TrimSpace(model.Id)
		if id == "" {
			continue
		}
		key := strings.ToLower(id)
		if seen[key] {
			continue
		}
		seen[key] = true
		display := strings.TrimSpace(model.DisplayName)
		if display == "" {
			display = id
		}
		entry := PriceEntry{
			Id:                        id,
			DisplayName:               display,
			Input:                     nonNegative(model.Input),
			Output:                    nonNegative(model.Output),
			CacheRead:                 nonNegative(model.CacheRead),
			CacheWrite:                nonNegative(model.CacheWrite),
			PeakTimeZoneOffsetMinutes: model.PeakTimeZoneOffsetMinutes,
		}
		// 峰谷配置只有同时具备低峰价和至少一个合法窗口时才生效。
		var windows []string
		for _, w := range model.PeakWindows {
			if ok, _, _ := TryParseTimeWindow(w); ok {
				windows = append(windows, strings.TrimSpace(w))
			}
		}
		if model.OffPeak != nil && len(windows) > 0 {
			op := &OffPeakPricing{
				Input:     nonNegative(model.OffPeak.Input),
				Output:    nonNegative(model.OffPeak.Output),
				CacheRead: nonNegative(model.OffPeak.CacheRead),
			}
			if model.OffPeak.CacheWrite != nil {
				cw := nonNegative(*model.OffPeak.CacheWrite)
				op.CacheWrite = &cw
			}
			entry.OffPeak = op
			entry.PeakWindows = windows
			if entry.PeakTimeZoneOffsetMinutes < -14*60 || entry.PeakTimeZoneOffsetMinutes > 14*60 {
				entry.PeakTimeZoneOffsetMinutes = DefaultPeakTimeZoneOffsetMinutes
			}
		}
		out.Models = append(out.Models, entry)
	}
	sort.SliceStable(out.Models, func(i, j int) bool {
		return compareOrdinalIgnoreCase(out.Models[i].Id, out.Models[j].Id) < 0
	})
	return out, nil
}

func nonNegative(v decimal.Decimal) decimal.Decimal {
	if v.IsNegative() {
		return decimal.Zero
	}
	return v
}

// compareOrdinalIgnoreCase 对齐 string.Compare(…, StringComparison.OrdinalIgnoreCase)：
// 逐 UTF-16 码元比较其大写形式。Go 字符串按 UTF-8 码点遍历；BMP 之外的字符
// （代理对）在 .NET 中按两个码元比较，这里按码点比较——模型 ID 实际不会出现这种字符。
func compareOrdinalIgnoreCase(a, b string) int {
	for len(a) > 0 && len(b) > 0 {
		ra, wa := utf8.DecodeRuneInString(a)
		rb, wb := utf8.DecodeRuneInString(b)
		ua, ub := unicode.ToUpper(ra), unicode.ToUpper(rb)
		if ua != ub {
			if ua < ub {
				return -1
			}
			return 1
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

// errModelsNull models 为 JSON null（.NET 归一化时抛 NullReferenceException）；是 ErrInvalidJson 的子类。
var errModelsNull = fmt.Errorf("%w: models 不能为 null", ErrInvalidJson)
