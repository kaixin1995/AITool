package kimi

// Kimi 上游模型清单拉取（对齐 .NET KimiModelFetcher）：
// 基准目录恒为 DefaultModels（即使上游 /v1/models 缺项也保留）；上游返回的规范 ID 反查为公开名后归并。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// RemoteModel 上游模型条目（slug 与展示名，均为对外公开名）。
type RemoteModel struct {
	Slug        string
	DisplayName string
}

// ModelFetcher 模型清单拉取器。
type ModelFetcher struct {
	HTTP *http.Client
	// Logger 桩（nil = 不记）。
	Logger interface {
		Debug(msg string, args ...any)
	}
	// Timeout 单请求预算（0 = HTTP 客户端自身超时）。
	Timeout time.Duration
	// Endpoint 模型端点（空 = modelsURL；测试可替换）。
	Endpoint string
}

// Fetch 拉取模型清单。401 → oauthcore.ModelAccessTokenUnauthorized；其它失败回落默认目录。
func (f *ModelFetcher) Fetch(ctx context.Context, accessToken, deviceID string) ([]RemoteModel, error) {
	// 基准目录：与 CLIProxyAPI 对外展示一致的完整清单。
	var catalog []RemoteModel
	seen := map[string]bool{}
	for _, m := range DefaultModels {
		if !seen[m.Slug] {
			seen[m.Slug] = true
			catalog = append(catalog, RemoteModel{Slug: m.Slug, DisplayName: m.DisplayName})
		}
	}
	if strings.TrimSpace(accessToken) == "" {
		return catalog, nil
	}
	endpoint := f.Endpoint
	if endpoint == "" {
		endpoint = modelsURL
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return catalog, nil
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	request.Header.Set("User-Agent", ClientUserAgent)
	request.Header.Set("X-Msh-Platform", "kimi_cli")
	if strings.TrimSpace(deviceID) != "" {
		request.Header.Set("X-Msh-Device-Id", strings.TrimSpace(deviceID))
	}
	client := f.HTTP
	if client == nil {
		client = http.DefaultClient
	}
	if f.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.Timeout)
		defer cancel()
	}
	response, err := client.Do(request)
	if err != nil {
		if f.Logger != nil {
			f.Logger.Debug("Failed to fetch Kimi models from upstream /v1/models, fallback to default catalog", "error", err)
		}
		return catalog, nil
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusUnauthorized {
		_, _ = io.Copy(io.Discard, response.Body)
		return nil, oauthcore.ModelAccessTokenUnauthorized{}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		_, _ = io.Copy(io.Discard, response.Body)
		if f.Logger != nil {
			f.Logger.Debug("Failed to fetch Kimi models from upstream /v1/models, fallback to default catalog", "status", response.StatusCode)
		}
		return catalog, nil
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		return catalog, nil
	}
	var root struct {
		Data []struct {
			ID *string `json:"id"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &root) != nil {
		return catalog, nil
	}
	for _, item := range root.Data {
		// 上游返回的是规范 ID（如 k2.5、kimi-for-coding），反查为对外公开名后归并进目录。
		upstream := NormalizeUpstreamModel(deref(item.ID))
		if strings.TrimSpace(upstream) == "" {
			continue
		}
		publicName := PublicModelNameFromUpstream(upstream)
		if !seen[publicName] {
			seen[publicName] = true
			catalog = append(catalog, RemoteModel{Slug: publicName, DisplayName: publicName})
		}
	}
	return catalog, nil
}
