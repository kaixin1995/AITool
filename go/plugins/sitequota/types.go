// Package sitequota 提供站点套餐额度与余额查询插件族（智谱 GLM / DeepSeek / 自定义表达式），
// 纯手动模式：总览读 SiteKeys 缓存，点击刷新时按站点串行、全局限 8 并发实查并落库。
package sitequota

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"
)

// ClientResolver 为站点与密钥构造受出口网络策略约束的 HTTP 客户端（nil = 使用默认客户端）。
type ClientResolver func(ctx context.Context, siteID, siteKeyID, baseURL, egressProxyURL string) (*http.Client, func(), error)

// Window 站点套餐额度窗口（对齐 SiteQuotaWindow）。
type Window struct {
	ID         string   `json:"id"`
	Label      string   `json:"label"`
	UsedPercent float64 `json:"usedPercent"`
	ResetLabel *string  `json:"resetLabel"`
	ResetAtUtc *string  `json:"resetAtUtc"`
	IsAside    bool     `json:"isAside"`
}

// BalanceInfo 站点账户余额明细（对齐 SiteQuotaBalanceInfo）。
type BalanceInfo struct {
	Currency        string   `json:"currency"`
	TotalBalance    float64  `json:"totalBalance"`
	GrantedBalance  *float64 `json:"grantedBalance"`
	ToppedUpBalance *float64 `json:"toppedUpBalance"`
}

// QueryResult 单次额度查询或缓存解析结果。
type QueryResult struct {
	Success           bool
	Error             *string
	CredentialInvalid bool
	Level             *string
	RawJSON           string
	Windows           []Window
	Balances          []BalanceInfo
}

// BalanceConfig 自定义余额查询配置（解析 Sites.QuotaBalanceJson）。
type BalanceConfig struct {
	URL        string `json:"url"`
	Method     string `json:"method"`
	Expression string `json:"expression"`
	Currency   string `json:"currency"`
}

// ParseBalanceConfig 解析站点自定义余额 JSON（缺失或无效 url 返回 nil）。
func ParseBalanceConfig(raw *string) *BalanceConfig {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	var obj map[string]any
	if json.Unmarshal([]byte(*raw), &obj) != nil || obj == nil {
		return nil
	}
	rawURL, _ := obj["url"].(string)
	rawURL = strings.TrimSpace(rawURL)
	if rawURL == "" {
		return nil
	}
	method, _ := obj["method"].(string)
	method = strings.ToUpper(strings.TrimSpace(method))
	if method != "GET" && method != "POST" {
		method = "GET"
	}
	expr, _ := obj["expression"].(string)
	currency, _ := obj["currency"].(string)
	currency = strings.TrimSpace(currency)
	if currency == "" {
		currency = "USD"
	}
	return &BalanceConfig{
		URL:        rawURL,
		Method:     method,
		Expression: strings.TrimSpace(expr),
		Currency:   currency,
	}
}

// SiteContext 额度查询的站点上下文。
type SiteContext struct {
	SiteID         string
	SiteKeyID      string
	BaseURL        string
	Balance        *BalanceConfig
	EgressProxyURL string
	ResolveClient  ClientResolver
	DefaultHTTP    *http.Client
}

// Provider 站点额度/余额查询供应商扩展契约。
type Provider interface {
	ProviderKey() string
	ProviderLabel() string
	MatchesSite(ctx SiteContext) bool
	Query(ctx context.Context, site SiteContext, apiKey string) QueryResult
	ParseCached(rawJSON string) *QueryResult
}

// KeyDTO 前端 SiteQuotaKey 响应结构。
type KeyDTO struct {
	KeyID          string        `json:"keyId"`
	KeyValueMasked string        `json:"keyValueMasked"`
	Remark         *string       `json:"remark"`
	Priority       int           `json:"priority"`
	IsEnabled      bool          `json:"isEnabled"`
	Status         string        `json:"status"`
	Level          *string       `json:"level"`
	Error          *string       `json:"error"`
	CheckedAtUtc   *time.Time    `json:"checkedAtUtc"`
	Windows        []Window      `json:"windows"`
	Balances       []BalanceInfo `json:"balances"`
}

// SiteDTO 前端 SiteQuotaSite 响应结构。
type SiteDTO struct {
	SiteID        string   `json:"siteId"`
	SiteName      string   `json:"siteName"`
	BaseURL       string   `json:"baseUrl"`
	ProviderKey   string   `json:"providerKey"`
	ProviderLabel string   `json:"providerLabel"`
	Keys          []KeyDTO `json:"keys"`
}

// MaskAPIKey 与 .NET SiteQuotaService.MaskApiKey 一致：前4+***+后4（<=8 返回 ***）。
func MaskAPIKey(apiKey string) string {
	if apiKey == "" {
		return ""
	}
	if len(apiKey) <= 8 {
		return "***"
	}
	return apiKey[:4] + "***" + apiKey[len(apiKey)-4:]
}

func acquireHTTPClient(ctx context.Context, sc SiteContext) (*http.Client, func(), error) {
	if sc.ResolveClient != nil {
		return sc.ResolveClient(ctx, sc.SiteID, sc.SiteKeyID, sc.BaseURL, sc.EgressProxyURL)
	}
	if sc.DefaultHTTP != nil {
		return sc.DefaultHTTP, nil, nil
	}
	return &http.Client{Timeout: 20 * time.Second}, nil, nil
}

func truncateText(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

func strPtr(s string) *string { return &s }
