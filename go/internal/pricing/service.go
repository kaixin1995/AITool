package pricing

// ModelPricingService 逐函数移植（AITool.Infrastructure/Pricing/ModelPricingService.cs）。

import (
	"context"
	_ "embed"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/kaixin1995/AITool/go/internal/decimal"
)

// DefaultTemplate .NET 源码模板 model-pricing.json 的原样副本（218 条内置价格）。
// .NET 仅在 ContentRoot ≠ BaseDirectory 且模板存在时用它初始化运行时文件；Go 额外允许
// 通过 SetEmbeddedTemplate 在「模板文件缺失」时用它兜底（全新部署不至于空表）。
//
//go:embed model-pricing.default.json
var DefaultTemplate []byte

// UsageCost 一次用量消耗的成本计算结果（对齐 ModelUsageCost）。
type UsageCost struct {
	// CostUsd 成本（USD）；未匹配到价格时为 nil。
	CostUsd        *decimal.Decimal
	InputCostUsd   decimal.Decimal
	CachedCostUsd  decimal.Decimal
	OutputCostUsd  decimal.Decimal
	MatchedPriceId *string
	Entry          *PriceEntry
}

// snapshot 价格快照：条目按小写 ID 建索引；文件未变时读路径完全无锁。
type snapshot struct {
	catalog   Catalog
	lastWrite time.Time // 零值 = 文件不存在（.NET DateTime.MinValue）
	index     map[string]*PriceEntry
}

func newSnapshot(c Catalog, lastWrite time.Time) *snapshot {
	index := make(map[string]*PriceEntry, len(c.Models))
	for i := range c.Models {
		key := strings.ToLower(strings.TrimSpace(c.Models[i].Id))
		if _, exists := index[key]; !exists {
			index[key] = &c.Models[i]
		}
	}
	return &snapshot{catalog: c, lastWrite: lastWrite, index: index}
}

// Service 模型价格服务。
type Service struct {
	catalogPath  string
	templatePath string
	// embedded 模板文件缺失时的兜底模板（nil = 不兜底，与 .NET 行为一致）。
	embedded []byte
	logger   *slog.Logger

	ioMu     sync.Mutex
	snapshot atomic.Pointer[snapshot]
}

// New 创建服务。catalogPath 为运行时文件路径；templatePath 为源码模板路径（与运行时文件相同
// 则视为无模板，对齐 .NET 的路径相等判断）；logger 可为 nil。
func New(catalogPath, templatePath string, logger *slog.Logger) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{catalogPath: catalogPath, templatePath: templatePath, logger: logger}
	s.snapshot.Store(newSnapshot(emptyCatalog(), time.Time{}))
	return s
}

// NewDefault 以「运行目录」创建：运行时文件与模板都在 dir 下（等价 .NET 发布后的布局）。
func NewDefault(dir string, logger *slog.Logger) *Service {
	return New(filepath.Join(dir, CatalogFileName), filepath.Join(dir, CatalogFileName), logger)
}

// SetEmbeddedTemplate 设置模板文件缺失时的兜底模板（nil 关闭）。
func (s *Service) SetEmbeddedTemplate(data []byte) { s.embedded = data }

// CatalogPath 运行时文件路径。
func (s *Service) CatalogPath() string { return s.catalogPath }

func emptyCatalog() Catalog {
	return Catalog{UsdToCny: decimal.MustParse(DefaultUsdToCny), Models: []PriceEntry{}}
}

func (s *Service) warn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

// lastWrite 文件最后写入时间（UTC）；不存在/不可访问 → 零值。
func (s *Service) lastWrite() time.Time {
	info, err := os.Stat(s.catalogPath)
	if err != nil {
		return time.Time{}
	}
	return info.ModTime().UTC()
}

// Catalog 获取价格表（文件变动时自动重新加载；不存在时从模板初始化）。
// 读取/解析失败不抛出：退回当前快照（冷启动时为空表，即全部未定价），只记告警。
func (s *Service) Catalog(ctx context.Context) Catalog {
	if err := ctx.Err(); err != nil {
		return s.snapshot.Load().catalog
	}
	last := s.lastWrite()
	snap := s.snapshot.Load()
	// 缓存命中：文件存在且未变动。
	if !last.IsZero() && last.Equal(snap.lastWrite) {
		return snap.catalog
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if err := ctx.Err(); err != nil {
		return s.snapshot.Load().catalog
	}
	snap = s.snapshot.Load()
	last = s.lastWrite()
	if !last.IsZero() && last.Equal(snap.lastWrite) {
		return snap.catalog
	}
	catalog, err := s.loadOrCreate(ctx)
	if err != nil {
		s.warn("模型价格表加载失败，退回缓存快照", "path", s.catalogPath, "error", err)
		return snap.catalog
	}
	s.snapshot.Store(newSnapshot(catalog, last))
	return catalog
}

// SaveCatalog 保存价格表：规范化 → 原子写入（临时文件再替换）→ 立即刷新缓存；返回规范化后的目录。
func (s *Service) SaveCatalog(ctx context.Context, catalog Catalog) (Catalog, error) {
	normalized, err := Normalize(catalog)
	if err != nil {
		return Catalog{}, err
	}
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	if err := ctx.Err(); err != nil {
		return Catalog{}, err
	}
	if err := writeFileAtomic(s.catalogPath, s.catalogPath+".tmp", normalized); err != nil {
		return Catalog{}, err
	}
	s.snapshot.Store(newSnapshot(normalized, s.lastWrite()))
	return normalized, nil
}

// SetSnapshot 直接注入价格快照（绕过文件 IO；对齐 .NET 的测试钩子）。
func (s *Service) SetSnapshot(catalog Catalog) {
	s.snapshot.Store(newSnapshot(catalog, time.Time{}))
}

func writeFileAtomic(path, tmp string, c Catalog) error {
	data, err := MarshalFile(c, "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// loadOrCreate 文件存在且非空 → 解析并规范化；否则从模板初始化并写回运行时文件（写失败仅告警）。
func (s *Service) loadOrCreate(ctx context.Context) (Catalog, error) {
	data, err := os.ReadFile(s.catalogPath)
	exists := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		exists = false
	}
	if exists && !isBlank(data) {
		c, ok, derr := DecodeCatalog(data)
		if derr != nil {
			return Catalog{}, derr
		}
		if ok {
			return Normalize(c)
		}
	}
	initialized, err := s.initFromTemplate()
	if err != nil {
		return Catalog{}, err
	}
	if err := writeFileAtomic(s.catalogPath, s.catalogPath+".tmp", initialized); err != nil {
		s.warn("写入模型价格表初始文件失败", "path", s.catalogPath, "error", err)
	}
	return initialized, nil
}

// initFromTemplate 模板路径与运行时文件不同且模板存在 → 用模板；否则空表（或内嵌兜底模板）。
func (s *Service) initFromTemplate() (Catalog, error) {
	runtime, _ := filepath.Abs(s.catalogPath)
	template, _ := filepath.Abs(s.templatePath)
	useFile := !strings.EqualFold(runtime, template) && s.templatePath != ""
	if useFile {
		if data, err := os.ReadFile(s.templatePath); err == nil && !isBlank(data) {
			return decodeTemplate(data, s.templatePath)
		}
	}
	if s.embedded != nil && !isBlank(s.embedded) {
		return decodeTemplate(s.embedded, "embedded:model-pricing.default.json")
	}
	return emptyCatalog(), nil
}

func decodeTemplate(data []byte, source string) (Catalog, error) {
	c, ok, err := DecodeCatalog(data)
	if err != nil {
		return Catalog{}, fmt.Errorf("模板 %s: %w", source, err)
	}
	if !ok {
		return emptyCatalog(), nil
	}
	n, err := Normalize(c)
	if err != nil {
		return Catalog{}, fmt.Errorf("模板 %s: %w", source, err)
	}
	return n, nil
}

// isBlank .NET string.IsNullOrWhiteSpace：全部为 Unicode 空白即视为空。
func isBlank(data []byte) bool {
	return strings.TrimSpace(string(data)) == ""
}

// ---- 匹配与计价 ----

const namespaceSep = "/"

// ResolveEntry 按模型名解析价格条目：精确命中 → 去 namespace 前缀 → 去日期后缀 → 去 effort 后缀逐级重试。
// 每步成功剥离后从当前形态继续（覆盖 z-ai/glm-5.2-high 这类组合形态）。空白 / 未定价 → nil。
func (s *Service) ResolveEntry(modelName string) *PriceEntry {
	if strings.TrimSpace(modelName) == "" {
		return nil
	}
	index := s.snapshot.Load().index
	if len(index) == 0 {
		return nil
	}
	work := strings.TrimSpace(modelName)
	for _, step := range []func(string) (string, bool){stripNamespace, stripDateSuffix, stripEffortSuffix} {
		if entry, ok := index[strings.ToLower(work)]; ok {
			return entry
		}
		if stripped, changed := step(work); changed {
			work = stripped
		}
	}
	if entry, ok := index[strings.ToLower(work)]; ok {
		return entry
	}
	return nil
}

// stripNamespace 去掉 namespace 前缀（z-ai/glm-5.2 → glm-5.2；含多个 / 取最后段）。
func stripNamespace(modelName string) (string, bool) {
	i := strings.LastIndex(modelName, namespaceSep)
	if i >= 0 && i < len(modelName)-1 {
		return modelName[i+1:], true
	}
	return modelName, false
}

// stripDateSuffix 去掉日期后缀（-20260206）。
func stripDateSuffix(modelName string) (string, bool) {
	stripped := dateSuffixRe.ReplaceAllString(modelName, "")
	return stripped, stripped != "" && stripped != modelName
}

// stripEffortSuffix 去掉思考等级后缀（-high 等）。
func stripEffortSuffix(modelName string) (string, bool) {
	stripped := effortSuffixRe.ReplaceAllString(modelName, "")
	return stripped, stripped != "" && stripped != modelName
}

// CalculateCostUsd 计算一次用量的成本（USD）。峰谷条目按请求时间落在高峰窗口内外选取档位。
// modelName 通常为 AttemptedModel；cachedTokens 为读写合并桶，按缓存读单价计
// （绝大多数模型缓存写价为 0；Claude 系列的写价会因此被低估，属已知近似）。
// 未匹配到价格：CostUsd 为 nil（不计 0 成本，便于前端区分）。金额溢出时同样返回零值结果。
func (s *Service) CalculateCostUsd(modelName string, requestedAt time.Time, inputTokens, cachedTokens, outputTokens int64) UsageCost {
	entry := s.ResolveEntry(modelName)
	if entry == nil {
		return UsageCost{}
	}
	inputPrice, outputPrice, cacheReadPrice := selectTier(entry, requestedAt)
	// tokens × 单价 / 1_000_000（decimal 乘除，保留标度）。
	costOf := func(tokens int64, price decimal.Decimal) (decimal.Decimal, bool) {
		product, err := decimal.Mul(decimal.FromInt64(tokens), price)
		if err != nil {
			return decimal.Zero, false
		}
		quotient, err := decimal.Div(product, million)
		return quotient, err == nil
	}
	inputCost, ok1 := costOf(inputTokens, inputPrice)
	cachedCost, ok2 := costOf(cachedTokens, cacheReadPrice)
	outputCost, ok3 := costOf(outputTokens, outputPrice)
	if !ok1 || !ok2 || !ok3 {
		return UsageCost{}
	}
	inputCached, err := decimal.Add(inputCost, cachedCost)
	if err != nil {
		return UsageCost{}
	}
	total, err := decimal.Add(inputCached, outputCost)
	if err != nil {
		return UsageCost{}
	}
	return UsageCost{
		CostUsd:        &total,
		InputCostUsd:   inputCost,
		CachedCostUsd:  cachedCost,
		OutputCostUsd:  outputCost,
		MatchedPriceId: &entry.Id,
		Entry:          entry,
	}
}

var million = decimal.MustParse("1000000")

// selectTier 依据请求时间选择峰/谷档价格。
func selectTier(entry *PriceEntry, requestedAt time.Time) (decimal.Decimal, decimal.Decimal, decimal.Decimal) {
	if entry.OffPeak == nil || len(entry.PeakWindows) == 0 {
		return entry.Input, entry.Output, entry.CacheRead
	}
	if IsInPeakWindow(entry.PeakWindows, entry.PeakTimeZoneOffsetMinutes, requestedAt) {
		return entry.Input, entry.Output, entry.CacheRead
	}
	return entry.OffPeak.Input, entry.OffPeak.Output, entry.OffPeak.CacheRead
}

// IsInPeakWindow 判断请求时间（换算到高峰时区）是否落在任一高峰窗口内；窗口支持跨午夜（如 "22:00-06:00"）。
func IsInPeakWindow(peakWindows []string, timeZoneOffsetMinutes int, requestedAt time.Time) bool {
	// 对齐 C#：(int)(unixSeconds / 60 + offset) % 1440 —— 整除向零截断，取余可为负。
	localMinutes := int((requestedAt.Unix()/60 + int64(timeZoneOffsetMinutes)) % (24 * 60))
	if localMinutes < 0 {
		localMinutes += 24 * 60
	}
	for _, window := range peakWindows {
		ok, startMinutes, endMinutes := TryParseTimeWindow(window)
		if !ok {
			continue
		}
		if startMinutes <= endMinutes {
			if localMinutes >= startMinutes && localMinutes < endMinutes {
				return true
			}
		} else if localMinutes >= startMinutes || localMinutes < endMinutes {
			// 跨午夜窗口。
			return true
		}
	}
	return false
}

// TryParseTimeWindow 解析 "HH:mm-HH:mm" 时间窗口，返回起止分钟数（含起点、不含终点）。
func TryParseTimeWindow(window string) (ok bool, startMinutes, endMinutes int) {
	if strings.TrimSpace(window) == "" {
		return false, 0, 0
	}
	parts := strings.Split(window, "-")
	if len(parts) != 2 {
		return false, 0, 0
	}
	start, ok1 := tryParseTimeOfDay(strings.TrimSpace(parts[0]))
	end, ok2 := tryParseTimeOfDay(strings.TrimSpace(parts[1]))
	if !ok1 || !ok2 {
		return false, 0, 0
	}
	return true, start, end
}

// tryParseTimeOfDay 解析 "HH:mm"（int.TryParse(NumberStyles.None)：仅数字、不允许符号与空白；小时 0..24、分钟 0..59）。
func tryParseTimeOfDay(text string) (int, bool) {
	parts := strings.Split(text, ":")
	if len(parts) != 2 {
		return 0, false
	}
	hour, ok1 := parseDigitsInt32(parts[0])
	minute, ok2 := parseDigitsInt32(parts[1])
	if !ok1 || !ok2 || hour < 0 || hour > 24 || minute < 0 || minute > 59 {
		return 0, false
	}
	return hour*60 + minute, true
}

// parseDigitsInt32 纯数字文本 → int32（溢出失败）。
func parseDigitsInt32(text string) (int, bool) {
	if text == "" {
		return 0, false
	}
	for i := 0; i < len(text); i++ {
		if text[i] < '0' || text[i] > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseUint(text, 10, 31)
	return int(n), err == nil
}

// CostUsdOrNull 成本（USD）；未定价为 nil。方法签名刻意与 codex.PeriodPricing 结构化一致，
// 使 *Service 无需导入即可作为额度周期聚合的定价来源。
func (s *Service) CostUsdOrNull(modelName string, requestedAt time.Time, inputTokens, cachedTokens, outputTokens int64) *decimal.Decimal {
	return s.CalculateCostUsd(modelName, requestedAt, inputTokens, cachedTokens, outputTokens).CostUsd
}
