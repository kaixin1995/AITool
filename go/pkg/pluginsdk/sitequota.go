package pluginsdk

import "context"

// SiteQuotaPlugin 扩展点 8：普通 API 站点余额/套餐查询插件（Sites + SiteKeys 维度，
// 与 OAuth 账号配额无关）。内置 zhipu / deepseek / custom_expr，并可无缝接通
// Tier 2 声明式配置新增任意中转面板查询规则。
type SiteQuotaPlugin interface {
	Plugin
	ProviderKey() string // zhipu / deepseek / custom-expr
	// SupportsSite 是否支持该站点（按 BaseUrl 域名匹配等启发式）。
	SupportsSite(site map[string]any) bool
	// QueryQuota 查询余额/套餐（key 为 SiteKey 行 map），返回可 JSON 序列化的窗口列表。
	QueryQuota(ctx context.Context, rt Runtime, key map[string]any) (any, error)
	// ParseCached 解析落库缓存 raw JSON（站点页纯缓存总览用，不发起网络）。
	ParseCached(raw []byte) (any, error)
}
