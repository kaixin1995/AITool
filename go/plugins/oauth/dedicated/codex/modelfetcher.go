package codex

// Codex 上游模型目录拉取 + 客户端版本解析
//（对齐 .NET AITool.Infrastructure/Codex/CodexModelFetcher.cs / CodexClientVersionResolver.cs）。
// 请求格式移植自 CPA cmd/fetch_codex_models/main.go。
// client_version 与 User-Agent 由 VersionResolver 统一解析（请求头模板库 CodexCli 档案优先，
// 配置兜底），与转发链路版本保持一致。

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientversion"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

// modelsEndpoint wham 模型目录端点（生产常量；测试可替换）。
var modelsEndpoint = "https://chatgpt.com/backend-api/codex/models"

// ErrModelAccessTokenUnauthorized 模型目录请求对账号 access token 本身返回了 HTTP 401
// （对齐 ModelAccessTokenUnauthorizedException；供凭据恢复链识别）。
var ErrModelAccessTokenUnauthorized = errors.New("上游模型目录返回 HTTP 401，账号凭证被拒绝")

// RemoteModel 上游模型条目。
type RemoteModel struct {
	Slug        string
	DisplayName string
}

// VersionInfo 客户端版本信息。
type VersionInfo struct {
	// ClientVersion 客户端版本号（如 0.174.0），用于 models 等端点的 client_version 参数。
	ClientVersion string
	// UserAgent 完整 User-Agent 串（含同版本号）。
	UserAgent string
	// Originator 请求来源客户端标识（优先取请求头模板 CodexCli 档案的 Originator，缺省为 Codex Desktop）。
	Originator string
	// Source 来源说明：profile:CodexCli（请求头模板库）或 fallback（配置兜底）。
	Source string
}

// VersionResolver 解析当前应使用的客户端版本与 User-Agent。模板库读取失败时返回配置兜底，不抛异常。
type VersionResolver interface {
	Resolve(ctx context.Context) (VersionInfo, error)
}

// HeaderProfileSource 请求头模板目录读取面（*headerprofile.Catalog 满足）。
type HeaderProfileSource interface {
	GetByKey(key string) (*headerprofile.Profile, error)
}

// codexCliProfileKey 请求头模板库中 Codex Desktop 官方客户端档案的 Key。
const codexCliProfileKey = "CodexCli"

// DefaultClientVersion 配置缺省的伪装 Codex 客户端版本号
// （需不低于上游新模型的 minimal_client_version 门槛，如 gpt-6.2-* 要求 0.166.0+）。
const DefaultClientVersion = "0.174.0"

// defaultOriginator 缺省的 Codex Originator 标识。
const defaultOriginator = "Codex Desktop"

// fallbackUserAgentTemplate 兜底 User-Agent 模板（版本号取配置）。
const fallbackUserAgentTemplate = "Codex Desktop/%s (Windows 10.0.19045; x86_64) unknown (Codex Desktop; 26.818.61809)"

// ClientVersionResolver 从请求头模板库 CodexCli 档案解析客户端版本，档案不可用时回落配置。
type ClientVersionResolver struct {
	// Profiles 请求头模板目录（nil = 直接走兜底）。
	Profiles HeaderProfileSource
	// ClientVersion 配置兜底版本（空白 = DefaultClientVersion）。
	ClientVersion string
}

var _ VersionResolver = (*ClientVersionResolver)(nil)

// Resolve 解析客户端版本与 User-Agent。
func (r *ClientVersionResolver) Resolve(ctx context.Context) (VersionInfo, error) {
	fallbackVersion := DefaultClientVersion
	if strings.TrimSpace(r.ClientVersion) != "" {
		fallbackVersion = strings.TrimSpace(r.ClientVersion)
	}
	// 模板库是用户可编辑的本地数据，坏数据不应影响拉模型/查额度：静默回落。
	if info, ok := r.resolveFromProfile(ctx, fallbackVersion); ok {
		return info, nil
	}
	return VersionInfo{
		ClientVersion: fallbackVersion,
		UserAgent:     fmt.Sprintf(fallbackUserAgentTemplate, fallbackVersion),
		Originator:    defaultOriginator,
		Source:        "fallback",
	}, nil
}

func (r *ClientVersionResolver) resolveFromProfile(ctx context.Context, _ string) (VersionInfo, bool) {
	if r.Profiles == nil {
		return VersionInfo{}, false
	}
	profile, err := r.Profiles.GetByKey(codexCliProfileKey)
	if err != nil || profile == nil || !profile.IsEnabled || profile.HeadersJson == nil ||
		strings.TrimSpace(*profile.HeadersJson) == "" {
		return VersionInfo{}, false
	}
	headers, err := profile.HeaderMap()
	if err != nil || len(headers) == 0 {
		return VersionInfo{}, false
	}
	// 键名精确匹配（对齐 Dictionary<string,string> 的 ordinal 比较器）。
	userAgent := headers["User-Agent"]
	if strings.TrimSpace(userAgent) == "" {
		return VersionInfo{}, false
	}
	version := clientversion.ExtractVersion(userAgent)
	if version == "" {
		return VersionInfo{}, false
	}
	originator := resolveOriginatorHeader(headers)
	return VersionInfo{
		ClientVersion: version,
		UserAgent:     strings.TrimSpace(userAgent),
		Originator:    originator,
		Source:        "profile:" + profile.Key,
	}, true
}

func resolveOriginatorHeader(headers map[string]string) string {
	if v := strings.TrimSpace(headers["Originator"]); v != "" {
		return v
	}
	for k, v := range headers {
		if strings.EqualFold(k, "Originator") {
			if trimmed := strings.TrimSpace(v); trimmed != "" {
				return trimmed
			}
		}
	}
	return defaultOriginator
}

// ---- 模型目录拉取 ----

// ModelFetcher 动态拉取 Codex 上游模型目录。
type ModelFetcher struct {
	HTTP     *http.Client
	Versions VersionResolver
	// Endpoint 模型端点（空 = modelsEndpoint；测试可替换）。
	Endpoint string
	// Timeout 单请求预算（0 = 30s）。
	Timeout time.Duration
}

// NewModelFetcher 创建拉取器。
func NewModelFetcher(httpClient *http.Client, versions VersionResolver) *ModelFetcher {
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &ModelFetcher{HTTP: httpClient, Versions: versions, Timeout: 30 * time.Second}
}

// Fetch 拉取模型列表。401 返回 ErrModelAccessTokenUnauthorized；非 2xx / 非 JSON 返回错误。
func (f *ModelFetcher) Fetch(ctx context.Context, accessToken, accountID string) ([]RemoteModel, error) {
	var version VersionInfo
	if f.Versions != nil {
		var err error
		version, err = f.Versions.Resolve(ctx)
		if err != nil {
			return nil, err
		}
	}
	endpoint := f.Endpoint
	if endpoint == "" {
		endpoint = modelsEndpoint
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?client_version="+escapeDataString(version.ClientVersion), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+accessToken)
	originator := strings.TrimSpace(version.Originator)
	if originator == "" {
		originator = defaultOriginator
	}
	req.Header.Set("Originator", originator)
	if version.UserAgent != "" {
		req.Header.Set("User-Agent", version.UserAgent)
	}
	if accountID != "" {
		req.Header.Set("Chatgpt-Account-Id", accountID)
	}
	if f.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, f.Timeout)
		defer cancel()
		req = req.WithContext(ctx)
	}
	resp, err := f.HTTP.Do(req)
	if err != nil {
		return nil, fmt.Errorf("codex models: 请求失败: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusUnauthorized {
		return nil, ErrModelAccessTokenUnauthorized
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, fmt.Errorf("codex models: 上游返回 HTTP %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return nil, fmt.Errorf("codex models: 读取响应失败: %w", err)
	}
	return parseModelsResponse(string(body))
}

// parseModelsResponse 解析模型列表。上游响应顶层可能是数组、{ models: [...] } 或 { data: [...] }，
// 逐种尝试；都不是则返回空列表。
func parseModelsResponse(body string) ([]RemoteModel, error) {
	dec := json.NewDecoder(strings.NewReader(body))
	dec.UseNumber()
	var root any
	if err := dec.Decode(&root); err != nil {
		return nil, fmt.Errorf("codex models: 响应非 JSON: %w", err)
	}
	var arrayEl []any
	switch t := root.(type) {
	case []any:
		arrayEl = t
	case map[string]any:
		if m, ok := t["models"].([]any); ok {
			arrayEl = m
		} else if d, ok := t["data"].([]any); ok {
			arrayEl = d
		}
	}
	if arrayEl == nil {
		return []RemoteModel{}, nil
	}
	list := []RemoteModel{}
	for _, item := range arrayEl {
		itemObj, ok := item.(map[string]any)
		if !ok {
			continue
		}
		// Codex 当前通常返回 slug/display_name；兼容部分版本返回的 id/name 字段，
		// 避免上游字段变更后整批模型被静默过滤。
		// 对齐 .NET `ReadString(...) ?? ...`：空串不触发回退，仅 null（非字符串/缺失）回退。
		slug := coalesceString(
			readString(itemObj, "slug"), readString(itemObj, "id"),
			readString(itemObj, "model"), readString(itemObj, "name"))
		if slug == nil || strings.TrimSpace(*slug) == "" {
			continue
		}
		display := coalesceString(
			readString(itemObj, "display_name"), readString(itemObj, "displayName"),
			readString(itemObj, "name"))
		if display == nil {
			display = slug
		}
		list = append(list, RemoteModel{Slug: *slug, DisplayName: *display})
	}
	return list, nil
}

// readString 属性存在且为字符串才返回（否则 nil）。
func readString(item map[string]any, name string) *string {
	s, ok := item[name].(string)
	if !ok {
		return nil
	}
	return &s
}

func coalesceString(values ...*string) *string {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

// escapeDataString 对齐 Uri.EscapeDataString：RFC 3986 unreserved 之外全部百分号编码
// （空格 → %20，非 Go QueryEscape 的 '+'）。
func escapeDataString(s string) string {
	var sb strings.Builder
	for _, b := range []byte(s) {
		if (b >= 'A' && b <= 'Z') || (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9') ||
			b == '-' || b == '_' || b == '.' || b == '~' {
			sb.WriteByte(b)
		} else {
			fmt.Fprintf(&sb, "%%%02X", b)
		}
	}
	return sb.String()
}
