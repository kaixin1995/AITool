// Package enhancements 实现网关增强与统一工具/MCP 插件（G9.1）：
// AccessKey 周期预算门控、SSE 安全保活、在飞流量统计、SearXNG 联网搜索、识图工具与无状态 MCP 服务。
package enhancements

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	vaultPurpose = "AITool.GatewayEnhancements.v1"
	maskValue    = "********"
)

// GatewayKeyBudget 单访问密钥的周期用量预算规则。
type GatewayKeyBudget struct {
	KeyID        string          `json:"keyId"`
	Period       string          `json:"period"` // day / week / month
	TokenLimit   int64           `json:"tokenLimit"`
	CostLimitUsd decimal.Decimal `json:"costLimitUsd"`
}

// GatewayMcpServer 受网关托管的远端 MCP 服务配置。
type GatewayMcpServer struct {
	Name          string   `json:"name"`
	URL           string   `json:"url"`
	APIKey        string   `json:"apiKey"`
	Enabled       bool     `json:"enabled"`
	AllowedKeyIDs []string `json:"allowedKeyIds"`
}

// GatewayEnhancementOptions 网关增强完整配置快照（与 .NET 1:1 字段对齐，并扩展网关透明自动识图桥接）。
type GatewayEnhancementOptions struct {
	Revision                  string             `json:"revision"`
	KeepAliveEnabled          bool               `json:"keepAliveEnabled"`
	KeepAliveSeconds          int                `json:"keepAliveSeconds"`
	LoopDetectionEnabled      bool               `json:"loopDetectionEnabled"`
	ExtendedHeadBufferEnabled bool               `json:"extendedHeadBufferEnabled"`
	MetricsRetentionDays      int                `json:"metricsRetentionDays"`
	Budgets                   []GatewayKeyBudget `json:"budgets"`
	SearchEndpoint            string             `json:"searchEndpoint"`
	SearchAPIKey              string             `json:"searchApiKey"`
	VisionBridgeEnabled       bool               `json:"visionBridgeEnabled"`
	VisionRoute               string             `json:"visionRoute"`
	VisionTargetRoutes        []string           `json:"visionTargetRoutes"`
	VisionPrompt              string             `json:"visionPrompt"`
	ToolAllowedKeyIDs         []string           `json:"toolAllowedKeyIds"`
	McpServers                []GatewayMcpServer `json:"mcpServers"`
}

func defaultOptions() GatewayEnhancementOptions {
	return GatewayEnhancementOptions{
		KeepAliveSeconds:     15,
		MetricsRetentionDays: 30,
		Budgets:              []GatewayKeyBudget{},
		VisionTargetRoutes:   []string{},
		ToolAllowedKeyIDs:    []string{},
		McpServers:           []GatewayMcpServer{},
	}
}

func (o GatewayEnhancementOptions) clone() GatewayEnhancementOptions {
	b, _ := json.Marshal(o)
	var cp GatewayEnhancementOptions
	_ = json.Unmarshal(b, &cp)
	return normalizeSlices(cp)
}

func (o GatewayEnhancementOptions) masked() GatewayEnhancementOptions {
	cp := o.clone()
	if len(cp.SearchAPIKey) > 0 {
		cp.SearchAPIKey = maskValue
	}
	for i := range cp.McpServers {
		if len(cp.McpServers[i].APIKey) > 0 {
			cp.McpServers[i].APIKey = maskValue
		}
	}
	return cp
}

var (
	errValidation = errors.New("validation_error")
	errRevision   = errors.New("revision_conflict")
)

// SettingsStore 原子持久化受 Vault 加密保护的 gateway-enhancements.json。
type SettingsStore struct {
	mu        sync.RWMutex
	writeMu   sync.Mutex
	path      string
	vault     pluginsdk.SecretVault
	current   GatewayEnhancementOptions
	loadError *string
}

func NewSettingsStore(path string, vault pluginsdk.SecretVault) *SettingsStore {
	s := &SettingsStore{
		path:    path,
		vault:   vault,
		current: defaultOptions(),
	}
	s.loadFromDisk()
	return s
}

func (s *SettingsStore) LoadError() *string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.loadError == nil {
		return nil
	}
	v := *s.loadError
	return &v
}

func (s *SettingsStore) Current() GatewayEnhancementOptions {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.current.clone()
}

func (s *SettingsStore) loadFromDisk() {
	if strings.TrimSpace(s.path) == "" {
		return
	}
	raw, err := os.ReadFile(s.path)
	if err != nil {
		if os.IsNotExist(err) {
			return
		}
		msg := "网关增强配置无法读取，请恢复匹配的密钥圈或重新保存配置。"
		s.loadError = &msg
		s.current = defaultOptions()
		return
	}
	var plain []byte
	if s.vault != nil {
		cipher, berr := base64.StdEncoding.DecodeString(strings.TrimSpace(string(raw)))
		if berr != nil {
			msg := "网关增强配置无法读取，请恢复匹配的密钥圈或重新保存配置。"
			s.loadError = &msg
			s.current = defaultOptions()
			return
		}
		dec, derr := s.vault.Decrypt(context.Background(), vaultPurpose, cipher)
		if derr != nil {
			msg := "网关增强配置无法读取，请恢复匹配的密钥圈或重新保存配置。"
			s.loadError = &msg
			s.current = defaultOptions()
			return
		}
		plain = dec
	} else {
		plain = raw
	}
	var opts GatewayEnhancementOptions
	if uerr := json.Unmarshal(plain, &opts); uerr != nil {
		msg := "网关增强配置无法读取，请恢复匹配的密钥圈或重新保存配置。"
		s.loadError = &msg
		s.current = defaultOptions()
		return
	}
	opts = normalizeSlices(opts)
	if verr := ValidateOptions(&opts); verr != nil {
		msg := "网关增强配置无法读取，请恢复匹配的密钥圈或重新保存配置。"
		s.loadError = &msg
		s.current = defaultOptions()
		return
	}
	s.current = opts
}

func normalizeSlices(opts GatewayEnhancementOptions) GatewayEnhancementOptions {
	if opts.Budgets == nil {
		opts.Budgets = []GatewayKeyBudget{}
	}
	if opts.VisionTargetRoutes == nil {
		opts.VisionTargetRoutes = []string{}
	} else {
		seen := make(map[string]struct{}, len(opts.VisionTargetRoutes))
		cleaned := make([]string, 0, len(opts.VisionTargetRoutes))
		for _, r := range opts.VisionTargetRoutes {
			trimmed := strings.TrimSpace(r)
			if trimmed == "" {
				continue
			}
			key := strings.ToLower(trimmed)
			if _, ok := seen[key]; ok {
				continue
			}
			seen[key] = struct{}{}
			cleaned = append(cleaned, trimmed)
		}
		opts.VisionTargetRoutes = cleaned
	}
	opts.VisionRoute = strings.TrimSpace(opts.VisionRoute)
	opts.VisionPrompt = strings.TrimSpace(opts.VisionPrompt)
	if opts.ToolAllowedKeyIDs == nil {
		opts.ToolAllowedKeyIDs = []string{}
	}
	if opts.McpServers == nil {
		opts.McpServers = []GatewayMcpServer{}
	}
	for i := range opts.McpServers {
		if opts.McpServers[i].AllowedKeyIDs == nil {
			opts.McpServers[i].AllowedKeyIDs = []string{}
		}
	}
	return opts
}

// ValidateOptions 按规则校验配置合法性。
func ValidateOptions(opts *GatewayEnhancementOptions) error {
	if opts == nil || opts.Budgets == nil || opts.McpServers == nil || opts.ToolAllowedKeyIDs == nil || opts.VisionTargetRoutes == nil {
		return errors.New("配置字段不能为 null。")
	}
	if opts.KeepAliveSeconds < 5 || opts.KeepAliveSeconds > 60 || opts.MetricsRetentionDays < 1 || opts.MetricsRetentionDays > 365 {
		return errors.New("保活间隔应为 5–60 秒，保留天数应为 1–365。")
	}
	if len(opts.Budgets) > 256 || len(opts.McpServers) > 32 || len(opts.ToolAllowedKeyIDs) > 256 || len(opts.VisionTargetRoutes) > 256 {
		return errors.New("最多配置 256 项预算、256 个自动识图目标路由和 256 个工具访问密钥。")
	}
	if len([]rune(opts.VisionPrompt)) > 2000 {
		return errors.New("自定义识图提示词不能超过 2000 个字符。")
	}
	if opts.VisionBridgeEnabled {
		if opts.VisionRoute == "" {
			return errors.New("启用自动识图时，请指定识图模型路由。")
		}
		for _, target := range opts.VisionTargetRoutes {
			if strings.EqualFold(target, opts.VisionRoute) {
				return errors.New("识图模型路由不能同时出现在需要补全识图的目标模型列表中。")
			}
		}
	}
	seenBudget := make(map[string]struct{}, len(opts.Budgets))
	for _, b := range opts.Budgets {
		if !isNonZeroGUID(b.KeyID) || b.TokenLimit < 0 || b.CostLimitUsd.Float64() < 0 {
			return errors.New("预算配置无效或重复。")
		}
		if b.Period != "day" && b.Period != "week" && b.Period != "month" {
			return errors.New("预算配置无效或重复。")
		}
		key := strings.ToLower(b.KeyID) + "|" + b.Period
		if _, dup := seenBudget[key]; dup {
			return errors.New("预算配置无效或重复。")
		}
		seenBudget[key] = struct{}{}
	}
	seenMCP := make(map[string]struct{}, len(opts.McpServers))
	for _, srv := range opts.McpServers {
		if srv.AllowedKeyIDs == nil {
			return errors.New("配置字段不能为 null。")
		}
		if strings.TrimSpace(srv.Name) == "" || len(srv.Name) > 64 || !isValidMCPName(srv.Name) {
			return errors.New("MCP 名称仅允许字母、数字和下划线且不能重复。")
		}
		if strings.Contains(srv.Name, "__") {
			return errors.New("MCP 服务名不能包含连续下划线。")
		}
		if _, dup := seenMCP[srv.Name]; dup {
			return errors.New("MCP 名称仅允许字母、数字和下划线且不能重复。")
		}
		seenMCP[srv.Name] = struct{}{}
		if len(srv.URL) == 0 {
			return errors.New("MCP 服务地址不能为空。")
		}
		if !isValidHTTPURL(srv.URL) {
			return errors.New("服务地址必须是 HTTP 或 HTTPS，不能携带用户信息或片段。")
		}
	}
	if len(opts.SearchEndpoint) > 0 && !isValidHTTPURL(opts.SearchEndpoint) {
		return errors.New("服务地址必须是 HTTP 或 HTTPS，不能携带用户信息或片段。")
	}
	return nil
}

// Save 乐观锁保存并加密写盘，返回含新 Revision 的快照副本。
func (s *SettingsStore) Save(ctx context.Context, opts GatewayEnhancementOptions, expectedRevision *string) (GatewayEnhancementOptions, error) {
	opts = normalizeSlices(opts)
	if err := ValidateOptions(&opts); err != nil {
		return GatewayEnhancementOptions{}, &codedError{kind: errValidation, msg: err.Error()}
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()

	s.mu.RLock()
	curRev := s.current.Revision
	s.mu.RUnlock()
	if expectedRevision != nil && *expectedRevision != curRev {
		return GatewayEnhancementOptions{}, &codedError{kind: errRevision, msg: "配置已被其他页面修改，请刷新后重试。"}
	}

	opts.Revision = newRevisionHex()
	plain, err := json.Marshal(opts)
	if err != nil {
		return GatewayEnhancementOptions{}, err
	}
	if strings.TrimSpace(s.path) != "" {
		if dir := filepath.Dir(s.path); dir != "" && dir != "." {
			_ = os.MkdirAll(dir, 0o755)
		}
		payload := plain
		if s.vault != nil {
			cipher, cerr := s.vault.Encrypt(ctx, vaultPurpose, plain)
			if cerr != nil {
				return GatewayEnhancementOptions{}, cerr
			}
			payload = []byte(base64.StdEncoding.EncodeToString(cipher))
		}
		tmpPath := s.path + ".tmp"
		if werr := os.WriteFile(tmpPath, payload, 0o600); werr != nil {
			return GatewayEnhancementOptions{}, werr
		}
		if rerr := os.Rename(tmpPath, s.path); rerr != nil {
			_ = os.Remove(tmpPath)
			return GatewayEnhancementOptions{}, rerr
		}
	}

	s.mu.Lock()
	s.current = opts.clone()
	s.loadError = nil
	s.mu.Unlock()
	return opts.clone(), nil
}

type codedError struct {
	kind error
	msg  string
}

func (e *codedError) Error() string { return e.msg }
func (e *codedError) Unwrap() error { return e.kind }

func isValidMCPName(s string) bool {
	for _, r := range s {
		if !((r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_') {
			return false
		}
	}
	return true
}

func isValidHTTPURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	if u.User != nil || u.Fragment != "" {
		return false
	}
	return u.Host != ""
}

func isNonZeroGUID(s string) bool {
	trimmed := strings.TrimSpace(s)
	return trimmed != "" && trimmed != "00000000-0000-0000-0000-000000000000"
}

func newRevisionHex() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}
