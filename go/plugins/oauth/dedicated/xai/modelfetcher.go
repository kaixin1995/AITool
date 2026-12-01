package xai

// xAI 上游模型清单拉取（对齐 .NET XaiModelFetcher）：基准目录恒为 DefaultModels，上游 /v1/models 归并。

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// RemoteModel 上游模型条目。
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
	// Endpoint 模型端点（空 = ApiBaseURL()/models；测试可替换）。
	Endpoint string
}

// Fetch 拉取模型清单。401 → oauthcore.ModelAccessTokenUnauthorized；其余失败回落默认目录。
func (f *ModelFetcher) Fetch(ctx context.Context, accessToken string) ([]RemoteModel, error) {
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
		endpoint = ApiBaseURL + "/models"
	}
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return catalog, nil
	}
	request.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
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
			f.Logger.Debug("Failed to fetch xAI models from upstream /v1/models, fallback to default catalog", "error", err)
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
		if item.ID != nil && strings.TrimSpace(*item.ID) != "" && !seen[*item.ID] {
			seen[*item.ID] = true
			catalog = append(catalog, RemoteModel{Slug: *item.ID, DisplayName: *item.ID})
		}
	}
	return catalog, nil
}
