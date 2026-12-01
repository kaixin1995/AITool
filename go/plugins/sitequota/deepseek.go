package sitequota

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

const deepSeekBalancePath = "https://api.deepseek.com/user/balance"

// DeepSeekProvider DeepSeek 官方余额查询供应商（GET /user/balance）。
type DeepSeekProvider struct {
	// Endpoint 覆盖默认端点（测试注入）。
	Endpoint string
}

func (p *DeepSeekProvider) ProviderKey() string   { return "deepseek" }
func (p *DeepSeekProvider) ProviderLabel() string { return "DeepSeek" }

func (p *DeepSeekProvider) MatchesSite(sc SiteContext) bool {
	u, err := url.Parse(strings.TrimSpace(sc.BaseURL))
	if err != nil || u.Hostname() == "" {
		return false
	}
	h := strings.ToLower(u.Hostname())
	return h == "deepseek.com" || strings.HasSuffix(h, ".deepseek.com")
}

func (p *DeepSeekProvider) Query(ctx context.Context, sc SiteContext, apiKey string) QueryResult {
	client, release, err := acquireHTTPClient(ctx, sc)
	if err != nil {
		return QueryResult{Error: strPtr("网络策略解析失败：" + err.Error())}
	}
	if release != nil {
		defer release()
	}
	endpoint := p.Endpoint
	if endpoint == "" {
		endpoint = deepSeekBalancePath
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(apiKey))
	resp, err := client.Do(req)
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	defer resp.Body.Close()
	bodyBytes, err := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	body := string(bodyBytes)

	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return QueryResult{
			CredentialInvalid: true,
			Error:             strPtr(fmt.Sprintf("认证失败（HTTP %d），请检查密钥", resp.StatusCode)),
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return QueryResult{Error: strPtr(fmt.Sprintf("上游返回 %d：%s", resp.StatusCode, truncateText(body, 200)))}
	}
	return parseDeepSeekBody(body)
}

func (p *DeepSeekProvider) ParseCached(rawJSON string) *QueryResult {
	balances, errMsg := ParseDeepSeekBalance(rawJSON)
	if errMsg != "" || len(balances) == 0 {
		return nil
	}
	return &QueryResult{
		Success:  true,
		RawJSON:  rawJSON,
		Balances: balances,
	}
}

// ParseDeepSeekBalance 解析 DeepSeek /user/balance 报文（兼容字符串与数字数值）。
func ParseDeepSeekBalance(rawJSON string) ([]BalanceInfo, string) {
	if strings.TrimSpace(rawJSON) == "" {
		return nil, "响应为空"
	}
	var root map[string]any
	if json.Unmarshal([]byte(rawJSON), &root) != nil || root == nil {
		return nil, "响应无法解析为余额数据"
	}
	arr, ok := root["balance_infos"].([]any)
	if !ok {
		return nil, "响应无法解析为余额数据"
	}
	out := make([]BalanceInfo, 0, len(arr))
	for _, item := range arr {
		m, _ := item.(map[string]any)
		if m == nil {
			continue
		}
		curr, _ := m["currency"].(string)
		total, okTotal := readAnyFloat(m["total_balance"])
		if strings.TrimSpace(curr) == "" || !okTotal {
			continue
		}
		var granted, topped *float64
		if v, ok := readAnyFloat(m["granted_balance"]); ok {
			granted = &v
		}
		if v, ok := readAnyFloat(m["topped_up_balance"]); ok {
			topped = &v
		}
		out = append(out, BalanceInfo{
			Currency:        curr,
			TotalBalance:    total,
			GrantedBalance:  granted,
			ToppedUpBalance: topped,
		})
	}
	return out, ""
}

func parseDeepSeekBody(body string) QueryResult {
	balances, errMsg := ParseDeepSeekBalance(body)
	if errMsg != "" {
		return QueryResult{Error: &errMsg}
	}
	if len(balances) == 0 {
		return QueryResult{Error: strPtr("暂无余额数据")}
	}
	return QueryResult{
		Success:  true,
		RawJSON:  body,
		Balances: balances,
	}
}

func readAnyFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	default:
		return 0, false
	}
}
