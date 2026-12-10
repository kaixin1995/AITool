package pools

import (
	"context"
	"database/sql"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/internal/vendorcatalog"
)

const (
	// SourceKindOAuth 成员来源：OAuth 账号（及其隐藏站点）。
	SourceKindOAuth = "oauth"
	// SourceKindSite 成员来源：普通自建/中转站点。
	SourceKindSite = "site"

	// PriorityOAuthFirst OAuth 订阅号排主梯队（ModelPriority=0），中转站点排兜底梯队（ModelPriority=1）。
	PriorityOAuthFirst = "oauth_first"
	// PrioritySiteFirst 中转站点排主梯队（ModelPriority=0），OAuth 订阅号排兜底梯队（ModelPriority=1）。
	PrioritySiteFirst = "site_first"
	// PriorityEqual 平权混排（统一 ModelPriority=0）。
	PriorityEqual = "equal"

	poolOptionsStateID = "aitool.pools.options"
)

// VendorResolver 根据模型名称返回规范模型厂商名（例如 "OpenAI"、"Anthropic"、"Google"、"DeepSeek"）。
type VendorResolver func(modelName string) string

var (
	defaultResolverOnce sync.Once
	defaultResolverInst *vendorcatalog.Resolver
)

func defaultVendorResolver() VendorResolver {
	defaultResolverOnce.Do(func() {
		c, ok, err := vendorcatalog.Decode(vendorcatalog.DefaultTemplate)
		if err == nil && ok {
			if norm, nerr := vendorcatalog.Normalize(c, false); nerr == nil {
				defaultResolverInst = vendorcatalog.NewResolver(norm)
				return
			}
		}
		defaultResolverInst = vendorcatalog.NewResolver(vendorcatalog.Catalog{})
	})
	return func(modelName string) string {
		if defaultResolverInst == nil {
			return vendorcatalog.UncategorizedVendorName
		}
		def, err := defaultResolverInst.Resolve(modelName)
		if err != nil {
			return vendorcatalog.UncategorizedVendorName
		}
		return def.VendorName
	}
}

// NormalizePriorityMode 规范化混合号池调度优先级模式，非法/空值回退为 oauth_first。
func NormalizePriorityMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case PrioritySiteFirst:
		return PrioritySiteFirst
	case PriorityEqual:
		return PriorityEqual
	default:
		return PriorityOAuthFirst
	}
}

// extraSiteVendors 扩展纯中转站模型厂商（无对应独立 OAuth 表的常用大模型厂商）。
var extraSiteVendors = []VendorDescriptor{
	{VendorKey: "deepseek", Label: "DeepSeek"},
	{VendorKey: "qwen", Label: "阿里巴巴 (Qwen)"},
	{VendorKey: "mistral", Label: "Mistral"},
	{VendorKey: "meta", Label: "Meta (Llama)"},
	{VendorKey: "doubao", Label: "字节跳动 (豆包)"},
}

var extraSiteVendorLabels = map[string]string{
	"deepseek": "DeepSeek",
	"qwen":     "阿里巴巴 (Qwen)",
	"mistral":  "Mistral",
	"meta":     "Meta (Llama)",
	"doubao":   "字节跳动 (豆包)",
}

// ExtraSiteVendorDescriptors 返回支持的扩展中转站厂商描述列表副本。
func ExtraSiteVendorDescriptors() []VendorDescriptor {
	out := make([]VendorDescriptor, len(extraSiteVendors))
	copy(out, extraSiteVendors)
	return out
}

func resolveModelVendorName(resolve VendorResolver, modelName string) string {
	if resolve == nil {
		resolve = defaultVendorResolver()
	}
	return strings.TrimSpace(resolve(strings.TrimSpace(modelName)))
}

// modelMatchesPoolVendor 判断普通中转站点的某个模型是否归属于指定号池 vendorKey。
func modelMatchesPoolVendor(resolve VendorResolver, vendorKey, modelName string) bool {
	model := strings.TrimSpace(modelName)
	if model == "" {
		return false
	}
	lowerModel := strings.ToLower(model)
	vn := resolveModelVendorName(resolve, model)
	switch strings.ToLower(strings.TrimSpace(vendorKey)) {
	case "codex":
		return strings.EqualFold(vn, "OpenAI") || strings.Contains(lowerModel, "codex")
	case "antigravity":
		return strings.EqualFold(vn, "Google")
	case "claude":
		return strings.EqualFold(vn, "Anthropic")
	case "kimi":
		return vn == "月之暗面" || strings.HasPrefix(lowerModel, "kimi") || strings.HasPrefix(lowerModel, "moonshot")
	case "xai":
		return strings.EqualFold(vn, "xAI")
	case "minimax-cn", "minimax-global":
		return strings.EqualFold(vn, "MiniMax")
	case "zcode":
		return vn == "智谱" || strings.HasPrefix(lowerModel, "glm") || strings.HasPrefix(lowerModel, "charglm") || strings.HasPrefix(lowerModel, "codegeex")
	case "deepseek":
		return strings.EqualFold(vn, "DeepSeek")
	case "qwen":
		return vn == "阿里巴巴"
	case "mistral":
		return strings.EqualFold(vn, "Mistral")
	case "meta":
		return strings.EqualFold(vn, "Meta")
	case "doubao":
		return vn == "字节跳动"
	default:
		// 编辑器渠道型 DeviceOAuth（copilot/kiro/qoder/trae/workbuddy 等）不吸收普通中转站模型，避免重复归类。
		return false
	}
}

// poolVendorKeyForModel 将普通中转站模型名映射到标准池 vendorKey；无法归类时返回空串。
func poolVendorKeyForModel(resolve VendorResolver, modelName string, preferMiniMaxGlobal bool) string {
	model := strings.TrimSpace(modelName)
	if model == "" {
		return ""
	}
	lowerModel := strings.ToLower(model)
	vn := resolveModelVendorName(resolve, model)
	switch {
	case strings.EqualFold(vn, "OpenAI") || strings.Contains(lowerModel, "codex"):
		return "codex"
	case strings.EqualFold(vn, "Anthropic"):
		return "claude"
	case strings.EqualFold(vn, "Google"):
		return "antigravity"
	case vn == "月之暗面" || strings.HasPrefix(lowerModel, "kimi") || strings.HasPrefix(lowerModel, "moonshot"):
		return "kimi"
	case strings.EqualFold(vn, "xAI"):
		return "xai"
	case strings.EqualFold(vn, "DeepSeek"):
		return "deepseek"
	case vn == "阿里巴巴":
		return "qwen"
	case vn == "智谱" || strings.HasPrefix(lowerModel, "glm") || strings.HasPrefix(lowerModel, "charglm") || strings.HasPrefix(lowerModel, "codegeex"):
		return "zcode"
	case strings.EqualFold(vn, "MiniMax"):
		if preferMiniMaxGlobal {
			return "minimax-global"
		}
		return "minimax-cn"
	case strings.EqualFold(vn, "Mistral"):
		return "mistral"
	case strings.EqualFold(vn, "Meta"):
		return "meta"
	case vn == "字节跳动":
		return "doubao"
	default:
		return ""
	}
}

// isPlainRelaySite 判断站点是否为普通自建/中转站点（非 OAuth 托管隐藏站点）。
func isPlainRelaySite(site domain.Site) bool {
	return site.ManagedSource == nil || strings.TrimSpace(*site.ManagedSource) == ""
}

func formatRelaySiteDisplayName(siteName string) string {
	name := strings.TrimSpace(siteName)
	if name == "" {
		return "[中转站]"
	}
	return name + " [中转站]"
}

type poolOptionsDoc struct {
	PriorityModes map[string]string `json:"priorityModes"`
}

func loadPoolPriorityModes(ctx context.Context, q storage.DBTX) map[string]string {
	out := map[string]string{}
	if q == nil {
		return out
	}
	var raw sql.NullString
	err := q.QueryRowContext(ctx, `SELECT ConfigJson FROM PluginStates WHERE Id = ?`, poolOptionsStateID).Scan(&raw)
	if err != nil || !raw.Valid || strings.TrimSpace(raw.String) == "" {
		return out
	}
	var doc poolOptionsDoc
	if json.Unmarshal([]byte(raw.String), &doc) != nil || doc.PriorityModes == nil {
		return out
	}
	for k, v := range doc.PriorityModes {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk != "" {
			out[lk] = NormalizePriorityMode(v)
		}
	}
	return out
}

func loadPoolPriorityMode(ctx context.Context, q storage.DBTX, poolID string) string {
	modes := loadPoolPriorityModes(ctx, q)
	if mode, ok := modes[strings.ToLower(strings.TrimSpace(poolID))]; ok {
		return NormalizePriorityMode(mode)
	}
	return PriorityOAuthFirst
}

func savePoolPriorityModeTx(ctx context.Context, tx *sql.Tx, poolID, mode string, now time.Time) error {
	if tx == nil || strings.TrimSpace(poolID) == "" {
		return nil
	}
	modes := loadPoolPriorityModes(ctx, tx)
	modes[strings.ToLower(strings.TrimSpace(poolID))] = NormalizePriorityMode(mode)
	return writePoolOptionsTx(ctx, tx, modes, now)
}

func deletePoolPriorityModeTx(ctx context.Context, tx *sql.Tx, poolID string, now time.Time) error {
	if tx == nil || strings.TrimSpace(poolID) == "" {
		return nil
	}
	modes := loadPoolPriorityModes(ctx, tx)
	key := strings.ToLower(strings.TrimSpace(poolID))
	if _, ok := modes[key]; !ok {
		return nil
	}
	delete(modes, key)
	return writePoolOptionsTx(ctx, tx, modes, now)
}

func writePoolOptionsTx(ctx context.Context, tx *sql.Tx, modes map[string]string, now time.Time) error {
	b, err := json.Marshal(poolOptionsDoc{PriorityModes: modes})
	if err != nil {
		return err
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO PluginStates (Id, Enabled, ConfigJson, UpdatedAt)
		VALUES (?, 1, ?, ?)
		ON CONFLICT(Id) DO UPDATE SET ConfigJson = excluded.ConfigJson, UpdatedAt = excluded.UpdatedAt`,
		poolOptionsStateID, string(b), domain.FormatDbTime(now.UTC()))
	return err
}
