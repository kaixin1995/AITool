package sitequota

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/zhipuquota"
)

const zhipuTeamPlanLabel = "GLM Coding Team"

// ZhipuProvider 智谱 GLM 编程套餐额度供应商（复用 internal/zhipuquota 解析器）。
type ZhipuProvider struct{}

func (p *ZhipuProvider) ProviderKey() string   { return "zhipu" }
func (p *ZhipuProvider) ProviderLabel() string { return "智谱 GLM" }

func (p *ZhipuProvider) MatchesSite(sc SiteContext) bool {
	return zhipuquota.MatchesBaseURL(sc.BaseURL)
}

func (p *ZhipuProvider) Query(ctx context.Context, sc SiteContext, apiKey string) QueryResult {
	base := strings.TrimRight(zhipuquota.ResolveQuotaBase(sc.BaseURL), "/")
	personal := sendZhipuRequest(ctx, sc, base+zhipuquota.QuotaPath, apiKey)
	if !personal.CredentialInvalid && !(personal.Success && len(personal.Windows) > 0) {
		for _, root := range zhipuTeamRoots(sc.BaseURL) {
			teamURL := strings.TrimRight(root, "/") + zhipuquota.QuotaPath + "?type=2"
			team := sendZhipuRequest(ctx, sc, teamURL, apiKey)
			if team.Success && len(team.Windows) > 0 {
				if team.Level == nil || strings.TrimSpace(*team.Level) == "" {
					lbl := zhipuTeamPlanLabel
					team.Level = &lbl
				}
				return team
			}
		}
	}
	return personal
}

func (p *ZhipuProvider) ParseCached(rawJSON string) *QueryResult {
	parsed := zhipuquota.Parse(rawJSON)
	if parsed == nil || len(parsed.Windows) == 0 {
		return nil
	}
	return &QueryResult{
		Success: true,
		Level:   parsed.Level,
		RawJSON: rawJSON,
		Windows: convertZhipuWindows(parsed.Windows),
	}
}

func zhipuTeamRoots(baseURL string) []string {
	own := zhipuquota.ResolveQuotaBase(baseURL)
	if u, err := url.Parse(own); err == nil && strings.HasSuffix(strings.ToLower(u.Hostname()), ".bigmodel.cn") {
		return []string{own, "https://bigmodel.cn"}
	}
	return []string{own}
}

func sendZhipuRequest(ctx context.Context, sc SiteContext, targetURL, apiKey string) QueryResult {
	client, release, err := acquireHTTPClient(ctx, sc)
	if err != nil {
		return QueryResult{Error: strPtr("网络策略解析失败：" + err.Error())}
	}
	if release != nil {
		defer release()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return QueryResult{Error: strPtr("网络错误：" + err.Error())}
	}
	// 智谱监控端点 Authorization 直接携带裸 Key，不加 Bearer 前缀。
	req.Header.Set("Authorization", strings.TrimSpace(apiKey))
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Accept-Language", "en-US,en")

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
	return parseZhipuBody(body)
}

func parseZhipuBody(body string) QueryResult {
	parsed := zhipuquota.Parse(body)
	if parsed == nil {
		return QueryResult{Error: strPtr("响应无法解析为额度数据")}
	}
	if parsed.Error != nil {
		refused := parsed.IsKeyRefusal()
		var msg string
		if refused {
			code := 0
			if parsed.ErrorCode != nil {
				code = *parsed.ErrorCode
			}
			msg = fmt.Sprintf("密钥被智谱拒绝（code %d）：%s", code, *parsed.Error)
		} else if parsed.ErrorCode != nil {
			msg = fmt.Sprintf("接口返回错误（code %d）：%s", *parsed.ErrorCode, *parsed.Error)
		} else {
			msg = "接口返回错误：" + *parsed.Error
		}
		return QueryResult{CredentialInvalid: refused, Error: &msg}
	}
	if len(parsed.Windows) == 0 {
		return QueryResult{Error: strPtr("响应中没有可用额度数据")}
	}
	return QueryResult{
		Success: true,
		Level:   parsed.Level,
		RawJSON: body,
		Windows: convertZhipuWindows(parsed.Windows),
	}
}

func convertZhipuWindows(wins []zhipuquota.Window) []Window {
	out := make([]Window, 0, len(wins))
	for _, w := range wins {
		var ru *string
		if w.ResetAt != nil {
			s := w.ResetAt.UTC().Format(time.RFC3339Nano)
			ru = &s
		}
		out = append(out, Window{
			ID:          w.ID,
			Label:       w.Label,
			UsedPercent: w.UsedPercent,
			ResetLabel:  w.ResetLabel,
			ResetAtUtc:  ru,
			IsAside:     w.IsAside,
		})
	}
	return out
}
