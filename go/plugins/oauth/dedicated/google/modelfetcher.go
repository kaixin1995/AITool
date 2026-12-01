package google

// Google 上游模型清单拉取（对齐 .NET GoogleModelFetcher；端点与解析对齐 gcli2api
// src/api/antigravity.py fetch_available_models）：v1internal:fetchAvailableModels，含常用别名补齐。

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// RemoteModel 上游模型条目（slug 与展示名）。
type RemoteModel struct {
	Slug        string
	DisplayName string
}

// HTTPStatusError 上游非 2xx（保留状态码：403 等驱动自动禁用；响应体仅作诊断）。
type HTTPStatusError struct {
	StatusCode int
	Body       string
}

func (e *HTTPStatusError) Error() string {
	return fmt.Sprintf("fetchAvailableModels returned %d: %s", e.StatusCode, e.Body)
}

// ModelFetcher 模型清单拉取器。
type ModelFetcher struct {
	HTTP *http.Client
	// Profiles 请求头模板目录（nil = 默认 CLI 档案）。
	Profiles HeaderProfileSource
	// Endpoint 端点（空 = BaseURL()/v1internal:fetchAvailableModels；测试可替换）。
	Endpoint string
	// Timeout 单请求预算（0 = HTTP 客户端自身超时；否则按客户端 Timeout 对齐 .NET 的 requestBudget）。
	Timeout time.Duration
}

// Fetch 拉取可用模型：401 → oauthcore.ModelAccessTokenUnauthorized；非 2xx → *HTTPStatusError。
func (f *ModelFetcher) Fetch(ctx context.Context, accountKind, accessToken string) ([]RemoteModel, error) {
	endpoint := f.Endpoint
	if endpoint == "" {
		endpoint = BaseURL() + "/v1internal:fetchAvailableModels"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader("{}"))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	if err := (&DesktopHeaders{Profiles: f.Profiles}).Apply(req); err != nil {
		return nil, err
	}
	httpClient := f.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	resp = DecodeResponse(resp)
	if resp.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil, oauthcore.ModelAccessTokenUnauthorized{}
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return nil, err
		}
		// Error body is best-effort diagnostic info; only caller cancellation (ctx) should abort.
		// Internal timeouts must not swallow the status code (e.g. 403 drives auto-disabling).
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Retain the diagnostic body when available, but preserve the actual status even if the body cannot be read.
		return nil, &HTTPStatusError{StatusCode: resp.StatusCode, Body: string(body)}
	}
	models, err := ParseModelsResponse(string(body))
	if err != nil {
		return nil, err
	}
	return models, nil
}

// ParseModelsResponse 解析 fetchAvailableModels 响应并补齐常用别名与变体。
func ParseModelsResponse(body string) ([]RemoteModel, error) {
	root, err := parseOrderedJSON(body)
	if err != nil {
		return nil, err
	}
	modelsElement, ok := root.get("models")
	if !ok || modelsElement == nil || modelsElement.kind != 'o' {
		return []RemoteModel{}, nil
	}
	var models []RemoteModel
	for _, prop := range modelsElement.members {
		models = append(models, RemoteModel{Slug: prop.key, DisplayName: prop.key})
	}
	has := func(name string) bool {
		_, ok := modelsElement.get(name)
		return ok
	}
	add := func(name string) {
		models = append(models, RemoteModel{Slug: name, DisplayName: name})
	}
	// Antigravity 常用别名与变体补齐（对齐 gcli2api 与 ProxyProtocolBridge）：
	// 1. 存在 claude-sonnet-4-6 时补充其 thinking 变体
	if has("claude-sonnet-4-6") && !has("claude-sonnet-4-6-thinking") {
		add("claude-sonnet-4-6-thinking")
	}
	// 2. 存在 gemini-3.7-flash-tiered 时补充常用的 high / medium / low / 基础别名
	if has("gemini-3.7-flash-tiered") {
		for _, alias := range []string{"gemini-3.7-flash-high", "gemini-3.7-flash-medium", "gemini-3.7-flash-low", "gemini-3.7-flash"} {
			if !has(alias) {
				add(alias)
			}
		}
	}
	// 3. 存在 gemini-pro-agent 时补充 gemini-3.1-pro-high 别名
	if has("gemini-pro-agent") && !has("gemini-3.1-pro-high") {
		add("gemini-3.1-pro-high")
	}
	return models, nil
}
