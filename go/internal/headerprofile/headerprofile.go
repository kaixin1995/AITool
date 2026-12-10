// Package headerprofile 请求头模板方案本地文件目录
// （对齐 .NET AITool.Infrastructure/Proxy/HeaderProfileCatalogService.cs；
// 脱离数据库存储，直接读写 client-header-profiles.json）。
//
// 内置默认档案以 embed 嵌入（由 .NET HeaderProfileCatalogService.GetDefaultBuiltInProfiles()
// 真实输出导出，见 exporter 的 header-profile-defaults.json），避免两处手抄指纹不一致。
package headerprofile

import (
	"bytes"
	"crypto/rand"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/clientversion"
)

// CatalogFileName 目录文件名。
const CatalogFileName = "client-header-profiles.json"

// ForceStreamHeader 强制流式内部标记头（WorkBuddy 预设存量回填用；与转发器同名常量一致）。
const ForceStreamHeader = "X-AITool-Force-Stream"

//go:embed defaults.json
var defaultsJSON []byte

// Profile 请求头模板方案（JSON 字段 PascalCase，对齐 .NET 文件格式；
// 读取大小写不敏感，与 .NET PropertyNameCaseInsensitive=true 一致）。
type Profile struct {
	Id          string     `json:"Id"`
	Key         string     `json:"Key"`
	Name        string     `json:"Name"`
	Description *string    `json:"Description"`
	HeadersJson *string    `json:"HeadersJson"`
	IsBuiltIn   bool       `json:"IsBuiltIn"`
	IsEnabled   bool       `json:"IsEnabled"`
	SortOrder   int        `json:"SortOrder"`
	CreatedAt   time.Time  `json:"CreatedAt"`
	UpdatedAt   *time.Time `json:"UpdatedAt"`
}

// HeaderMap 解析 HeadersJson 为头字典。值非字符串视为非法（对齐 Dictionary<string,string>）。
func (p Profile) HeaderMap() (map[string]string, error) {
	if p.HeadersJson == nil || strings.TrimSpace(*p.HeadersJson) == "" {
		return nil, errors.New("headerprofile: HeadersJson 为空")
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(*p.HeadersJson), &m); err != nil {
		return nil, err
	}
	if m == nil {
		return nil, errors.New("headerprofile: HeadersJson 为 null")
	}
	return m, nil
}

// 内置档案 Key 常量（对齐 ClientEmulationConstants）。
const (
	KeyOpenCode           = "OpenCode"
	KeyClaudeCode         = "ClaudeCode"
	KeyClaudeCodeDesktop  = "ClaudeCodeDesktop"
	KeyCodexCli           = "CodexCli"
	KeyCodexVsCode        = "CodexVsCode"
	KeyZCode              = "ZCode"
	KeyAntigravity        = "Antigravity"
	KeyAntigravityDesktop = "AntigravityDesktop"
	KeyKimi               = "Kimi"
	KeyWorkBuddy          = "WorkBuddy"
	KeyWorkBuddyGlobal    = "WorkBuddyGlobal"
)

// legacyAntigravityCliUA CLI 旧版只带这一条 UA 时的已知默认值（用于精确升级，不碰用户编辑过的档案）。
const legacyAntigravityCliUA = "antigravity/cli/1.1.20 (aidev_client; os_type=windows; arch=amd64; cl=970154694; auth_method=consumer)"

// ErrCatalogUnreadable 目录文件损坏：保留原文件并拒绝覆盖。
var ErrCatalogUnreadable = errors.New("The header catalog could not be read; restore the file from a backup before editing.")

// fileLock 文件写入串行锁（包级：同进程多个 Catalog 实例共享同一文件）。
var fileLock sync.Mutex

// Catalog 请求头模板目录。
type Catalog struct {
	catalogPath  string // <BaseDir>/client-header-profiles.json
	templatePath string // <ContentRoot>/client-header-profiles.json（首启模板）
	// Now 时钟注入（测试）。
	Now func() time.Time

	mu        sync.Mutex
	cache     []Profile
	activeMap map[string]map[string]string
}

// NewCatalog 创建目录。catalogPath 为运行时文件；templatePath 为首次启动的模板来源
// （可为空 = 无模板，直接用内置默认初始化）。
func NewCatalog(catalogPath, templatePath string) *Catalog {
	return &Catalog{catalogPath: catalogPath, templatePath: templatePath, Now: time.Now}
}

// DefaultBuiltInProfiles 内置默认档案（每次返回深拷贝，调用方可修改）。
func DefaultBuiltInProfiles() ([]Profile, error) {
	var list []Profile
	dec := json.NewDecoder(bytes.NewReader(defaultsJSON))
	if err := dec.Decode(&list); err != nil {
		return nil, fmt.Errorf("headerprofile: 内置默认档案损坏: %w", err)
	}
	if len(list) == 0 {
		return nil, errors.New("headerprofile: 内置默认档案为空")
	}
	return list, nil
}

// ---- 读 ----

// GetAll 全部方案（内置优先，再按 SortOrder、Key）。
func (c *Catalog) GetAll() ([]Profile, error) {
	list, err := c.loadOrInitialize()
	if err != nil {
		return nil, err
	}
	return sortedProfiles(list), nil
}

// GetById 按 Id 查找。
func (c *Catalog) GetById(id string) (*Profile, error) {
	list, err := c.loadOrInitialize()
	if err != nil {
		return nil, err
	}
	for i := range list {
		if strings.EqualFold(list[i].Id, id) {
			p := list[i]
			return &p, nil
		}
	}
	return nil, nil
}

// GetByKey 按 Key 查找（去空白，忽略大小写）。
func (c *Catalog) GetByKey(key string) (*Profile, error) {
	if strings.TrimSpace(key) == "" {
		return nil, nil
	}
	list, err := c.loadOrInitialize()
	if err != nil {
		return nil, err
	}
	for i := range list {
		if strings.EqualFold(list[i].Key, strings.TrimSpace(key)) {
			p := list[i]
			return &p, nil
		}
	}
	return nil, nil
}

// GetActiveHeaders 从热路径预解析缓存中按 Key（大小写不敏感）返回启用的请求头模板副本。
func (c *Catalog) GetActiveHeaders(key string) (map[string]string, bool) {
	norm := strings.ToLower(strings.TrimSpace(key))
	if norm == "" {
		return nil, false
	}
	if _, err := c.loadOrInitialize(); err != nil {
		return nil, false
	}
	c.mu.Lock()
	m := c.activeMap[norm]
	c.mu.Unlock()
	if len(m) == 0 {
		return nil, false
	}
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out, true
}

// GetActiveProfilesDictionary 启用且头非空的方案：Key → HeadersJson。
func (c *Catalog) GetActiveProfilesDictionary() (map[string]string, error) {
	list, err := c.loadOrInitialize()
	if err != nil {
		return nil, err
	}
	dict := map[string]string{}
	for _, p := range list {
		if p.IsEnabled && p.HeadersJson != nil && strings.TrimSpace(*p.HeadersJson) != "" {
			dict[strings.ToLower(p.Key)] = *p.HeadersJson
		}
	}
	return dict, nil
}

func sortedProfiles(list []Profile) []Profile {
	out := make([]Profile, len(list))
	copy(out, list)
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].IsBuiltIn != out[j].IsBuiltIn {
			return out[i].IsBuiltIn
		}
		if out[i].SortOrder != out[j].SortOrder {
			return out[i].SortOrder < out[j].SortOrder
		}
		return out[i].Key < out[j].Key
	})
	return out
}

// ---- 写 ----

// ErrDuplicateKey 方案标识重复。
type ErrDuplicateKey struct{ Key string }

func (e *ErrDuplicateKey) Error() string {
	return fmt.Sprintf("方案标识 Key '%s' 已存在", e.Key)
}

// ErrBuiltInUndeletable 内置预设不支持删除。
var ErrBuiltInUndeletable = errors.New("系统内置预设方案不支持删除，如不需要可将其停用")

// Create 新建方案（Key 忽略大小写唯一）。
func (c *Catalog) Create(profile Profile) (*Profile, error) {
	fileLock.Lock()
	defer fileLock.Unlock()
	list, err := c.loadInternal()
	if err != nil {
		return nil, err
	}
	key := strings.TrimSpace(profile.Key)
	for _, p := range list {
		if strings.EqualFold(p.Key, key) {
			return nil, &ErrDuplicateKey{Key: profile.Key}
		}
	}
	if profile.Id == "" || profile.Id == emptyGUID {
		profile.Id = newGUID()
	}
	profile.Key = key
	now := c.Now().UTC()
	profile.CreatedAt = now
	profile.UpdatedAt = nil
	list = append(list, profile)
	if err := c.saveInternal(list); err != nil {
		return nil, err
	}
	c.setCache(list)
	return &profile, nil
}

// Update 按 Id 更新；目标不存在返回 (nil, nil)。
func (c *Catalog) Update(id string, update func(*Profile)) (*Profile, error) {
	fileLock.Lock()
	defer fileLock.Unlock()
	list, err := c.loadInternal()
	if err != nil {
		return nil, err
	}
	var target *Profile
	for i := range list {
		if strings.EqualFold(list[i].Id, id) {
			target = &list[i]
			break
		}
	}
	if target == nil {
		return nil, nil
	}
	update(target)
	now := c.Now().UTC()
	target.UpdatedAt = &now
	if err := c.saveInternal(list); err != nil {
		return nil, err
	}
	c.setCache(list)
	p := *target
	return &p, nil
}

// Delete 按 Id 删除；不存在返回 false；内置预设拒绝删除。
func (c *Catalog) Delete(id string) (bool, error) {
	fileLock.Lock()
	defer fileLock.Unlock()
	list, err := c.loadInternal()
	if err != nil {
		return false, err
	}
	idx := -1
	for i := range list {
		if strings.EqualFold(list[i].Id, id) {
			idx = i
			break
		}
	}
	if idx < 0 {
		return false, nil
	}
	if list[idx].IsBuiltIn {
		return false, ErrBuiltInUndeletable
	}
	list = append(list[:idx], list[idx+1:]...)
	if err := c.saveInternal(list); err != nil {
		return false, err
	}
	c.setCache(list)
	return true, nil
}

// ResetBuiltIns 用默认内置方案替换现有内置方案，保留用户自定义方案；返回排序后的全量。
func (c *Catalog) ResetBuiltIns() ([]Profile, error) {
	fileLock.Lock()
	defer fileLock.Unlock()
	list, err := c.loadInternal()
	if err != nil {
		return nil, err
	}
	defaults, err := DefaultBuiltInProfiles()
	if err != nil {
		return nil, err
	}
	var customs []Profile
	for _, p := range list {
		if !p.IsBuiltIn {
			customs = append(customs, p)
		}
	}
	merged := append(defaults, customs...)
	if err := c.saveInternal(merged); err != nil {
		return nil, err
	}
	c.setCache(merged)
	return sortedProfiles(merged), nil
}

// ---- 加载 / 保存 ----

// loadOrInitialize 取内存缓存，首次访问时加载并初始化。
func (c *Catalog) loadOrInitialize() ([]Profile, error) {
	c.mu.Lock()
	cached := c.cache
	c.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	fileLock.Lock()
	defer fileLock.Unlock()
	c.mu.Lock()
	cached = c.cache
	c.mu.Unlock()
	if cached != nil {
		return cached, nil
	}
	list, err := c.loadInternal()
	if err != nil {
		return nil, err
	}
	c.setCache(list)
	return list, nil
}

// loadInternal 读取文件（不信任缓存）；文件不存在时用内置默认初始化。
// 损坏文件绝不静默覆盖（ErrCatalogUnreadable）。
func (c *Catalog) loadInternal() ([]Profile, error) {
	target := ""
	if fileExists(c.catalogPath) {
		target = c.catalogPath
	} else if c.templatePath != "" && fileExists(c.templatePath) {
		target = c.templatePath
	}
	if target != "" {
		raw, err := os.ReadFile(target)
		if err != nil {
			return nil, fmt.Errorf("%w (read %s)", ErrCatalogUnreadable, target)
		}
		if len(strings.TrimSpace(string(raw))) > 0 {
			var list []Profile
			if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
				// 确保全部内置预设均存在（新版本新增预设时自动补齐，并清理由旧版本下线的预设）；
				// 若读取的是已存在的运行时文件且发生变更则立即落盘，仅从只读模板加载时不写运行时文件。
				var changed bool
				list, changed = ensureBuiltInDefaultsTracked(list)
				if changed && target == c.catalogPath {
					_ = c.saveInternal(list)
				}
				return list, nil
			}
		}
		return nil, fmt.Errorf("%w (empty or invalid: %s)", ErrCatalogUnreadable, target)
	}

	defaults, err := DefaultBuiltInProfiles()
	if err != nil {
		return nil, err
	}
	if err := c.saveInternal(defaults); err != nil {
		// 并发初始化竞争（另一实例抢先写出文件）：尝试直接读取现成配置。
		if raw, rerr := os.ReadFile(c.catalogPath); rerr == nil {
			var list []Profile
			if json.Unmarshal(raw, &list) == nil && len(list) > 0 {
				list = ensureBuiltInDefaults(list)
				return list, nil
			}
		}
		return nil, err
	}
	return defaults, nil
}

// saveInternal 原子写（临时文件 + 重命名），目录不存在则创建。
func (c *Catalog) saveInternal(list []Profile) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(list); err != nil {
		return fmt.Errorf("headerprofile: 序列化失败: %w", err)
	}
	if dir := filepath.Dir(c.catalogPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("headerprofile: 创建目录失败: %w", err)
		}
	}
	tempPath := c.catalogPath + "." + newGUIDN() + ".tmp"
	if err := os.WriteFile(tempPath, buf.Bytes(), 0o644); err != nil {
		return fmt.Errorf("headerprofile: 写入临时文件失败: %w", err)
	}
	if err := os.Rename(tempPath, c.catalogPath); err != nil {
		// 重命名失败（如 Windows 上目标被占用）回退为直接覆盖写。
		_ = os.WriteFile(c.catalogPath, buf.Bytes(), 0o644)
		_ = os.Remove(tempPath)
	}
	return nil
}

func (c *Catalog) setCache(list []Profile) {
	active := make(map[string]map[string]string, len(list))
	for _, p := range list {
		if !p.IsEnabled || p.HeadersJson == nil || strings.TrimSpace(*p.HeadersJson) == "" {
			continue
		}
		var parsed map[string]string
		if json.Unmarshal([]byte(*p.HeadersJson), &parsed) == nil && len(parsed) > 0 {
			active[strings.ToLower(strings.TrimSpace(p.Key))] = parsed
		}
	}
	c.mu.Lock()
	c.cache = list
	c.activeMap = active
	c.mu.Unlock()
}

func fileExists(path string) bool {
	st, err := os.Stat(path)
	return err == nil && !st.IsDir()
}

// ensureBuiltInDefaults 对齐 .NET EnsureBuiltInDefaults：
//   - 清理已下线的内置预设死条目（仅清内置项；用户自定义同名 Key 不受影响）
//   - 缺失的默认内置预设自动补齐
//   - 已存在的内置预设同步名称/排序/描述；头仅在「用户未修改过」时升级
//     （以旧版本特征值为标记，避免覆盖用户编辑）
//
// 注意：补齐会 append（可能重分配底层数组），调用方必须使用返回值。
func ensureBuiltInDefaults(list []Profile) []Profile {
	out, _ := ensureBuiltInDefaultsTracked(list)
	return out
}

func strPtrEqual(a, b *string) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func ensureBuiltInDefaultsTracked(list []Profile) ([]Profile, bool) {
	changed := false
	// GeminiCLI 接入方式已移除。
	kept := list[:0]
	for _, p := range list {
		if p.IsBuiltIn && strings.EqualFold(p.Key, "GeminiCli") {
			changed = true
			continue
		}
		kept = append(kept, p)
	}
	list = kept

	defaults, err := DefaultBuiltInProfiles()
	if err != nil {
		return list, changed
	}
	for _, def := range defaults {
		var existing *Profile
		for i := range list {
			if strings.EqualFold(list[i].Key, def.Key) {
				existing = &list[i]
				break
			}
		}
		if existing == nil {
			list = append(list, def)
			changed = true
			continue
		}
		if !existing.IsBuiltIn {
			continue
		}
		// 同步内置预设的名称、排序与描述。
		if existing.Name != def.Name {
			existing.Name = def.Name
			changed = true
		}
		if !strPtrEqual(existing.Description, def.Description) {
			existing.Description = def.Description
			changed = true
		}
		if existing.SortOrder != def.SortOrder {
			existing.SortOrder = def.SortOrder
			changed = true
		}

		prevHeaders := existing.HeadersJson
		switch {
		case strings.EqualFold(existing.Key, KeyAntigravity):
			// CLI's old release had only a UA. Upgrade only that exact known default
			// or an untouched built-in profile whose version lags behind the embedded default;
			// 通用旧版子串启发式不得覆盖用户编辑过的 CLI 档案。
			if existing.HeadersJson == nil || strings.TrimSpace(*existing.HeadersJson) == "" ||
				(existing.UpdatedAt == nil && isLegacyAntigravityCliDefault(*existing.HeadersJson)) ||
				shouldAutoUpgradeUntouchedBuiltIn(existing, def) {
				existing.HeadersJson = def.HeadersJson
			}
		case strings.EqualFold(existing.Key, KeyAntigravityDesktop):
			// Desktop 同样可由用户编辑；头为空或未手动编辑且版本落后内置默认值时同步最新。
			if existing.HeadersJson == nil || strings.TrimSpace(*existing.HeadersJson) == "" ||
				shouldAutoUpgradeUntouchedBuiltIn(existing, def) {
				existing.HeadersJson = def.HeadersJson
			}
		default:
			// 内置请求头升级且用户未修改过 → 同步最新：
			// 1) 空头或命中历史旧版本特征标记；
			// 2) 未被用户手动编辑（UpdatedAt == nil）且当前 UA 版本低于新内置默认值。
			if existing.HeadersJson == nil || strings.TrimSpace(*existing.HeadersJson) == "" ||
				containsAny(*existing.HeadersJson,
					"codex_cli_rs", "opencode/1.15.0", "antigravity/1.10.4", "x-goog-api-client",
					"claude-cli/2.1.161", "Codex Desktop/0.149.0") ||
				shouldAutoUpgradeUntouchedBuiltIn(existing, def) {
				existing.HeadersJson = def.HeadersJson
			}
		}
		if !strPtrEqual(prevHeaders, existing.HeadersJson) {
			changed = true
		}

		// WorkBuddy 内置预设存量回填：补齐缺失的强制流式、Accept 与 X-Stainless-Timeout，保留用户已编辑的其他头。
		if strings.EqualFold(existing.Key, KeyWorkBuddy) || strings.EqualFold(existing.Key, KeyWorkBuddyGlobal) {
			if ensureBuiltInHeaderPresent(existing, ForceStreamHeader, "true") {
				changed = true
			}
			if ensureBuiltInHeaderPresent(existing, "Accept", "application/json") {
				changed = true
			}
			if ensureBuiltInHeaderPresent(existing, "X-Stainless-Timeout", "1200") {
				changed = true
			}
		}
		// ClaudeCodeDesktop 内置预设存量回填：补齐缺失的 beta flags，保留用户自定义 token 与显式空值。
		if strings.EqualFold(existing.Key, KeyClaudeCodeDesktop) {
			if defMap, merr := def.HeaderMap(); merr == nil {
				if defBeta := strings.TrimSpace(defMap["Anthropic-Beta"]); defBeta != "" {
					if ensureBuiltInBetaFlagsPresent(existing, "Anthropic-Beta", strings.Split(defBeta, ",")...) {
						changed = true
					}
				}
			}
		}
	}
	return list, changed
}

func containsAny(s string, markers ...string) bool {
	for _, m := range markers {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func isLegacyAntigravityCliDefault(headersJSON string) bool {
	var p Profile
	h := headersJSON
	p.HeadersJson = &h
	m, err := p.HeaderMap()
	if err != nil || len(m) != 1 {
		return false
	}
	return m["User-Agent"] == legacyAntigravityCliUA
}

// shouldAutoUpgradeUntouchedBuiltIn 判断未手动编辑过的内置档案是否版本落后于最新内嵌默认值。
// 约束：仅当 IsBuiltIn && UpdatedAt == nil、两端均能从 User-Agent 提取出相同产品前缀的版本号、
// 且默认版本严格高于现存版本时才返回 true，绝不覆盖用户手动编辑过的档案或自定义 UA。
func shouldAutoUpgradeUntouchedBuiltIn(existing *Profile, def Profile) bool {
	if existing == nil || !existing.IsBuiltIn || existing.UpdatedAt != nil {
		return false
	}
	curMap, err := existing.HeaderMap()
	if err != nil {
		return false
	}
	defMap, err := def.HeaderMap()
	if err != nil {
		return false
	}
	curUA := findHeaderValueCI(curMap, "User-Agent")
	defUA := findHeaderValueCI(defMap, "User-Agent")
	curVer := clientversion.ExtractVersion(curUA)
	defVer := clientversion.ExtractVersion(defUA)
	if curVer == "" || defVer == "" {
		return false
	}
	curPrefix := strings.TrimSpace(uaProductPrefix(curUA, curVer))
	defPrefix := strings.TrimSpace(uaProductPrefix(defUA, defVer))
	if curPrefix == "" || !strings.EqualFold(curPrefix, defPrefix) {
		return false
	}
	return clientversion.CompareVersions(defVer, curVer) > 0
}

func findHeaderValueCI(headers map[string]string, name string) string {
	if v, ok := headers[name]; ok {
		return v
	}
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return ""
}

func uaProductPrefix(ua, ver string) string {
	idx := strings.Index(ua, ver)
	if idx <= 0 {
		return ""
	}
	return ua[:idx]
}

// ensureBuiltInHeaderPresent 为内置方案的 HeadersJson 补充缺失的头键值对。
// 仅在键不存在时追加；键已存在（含显式空值）、HeadersJson 为空、非法 JSON 均不改并返回 false。
func ensureBuiltInHeaderPresent(profile *Profile, name, value string) bool {
	if profile == nil || strings.TrimSpace(name) == "" || profile.HeadersJson == nil ||
		strings.TrimSpace(*profile.HeadersJson) == "" {
		return false
	}
	var headers map[string]string
	if err := json.Unmarshal([]byte(*profile.HeadersJson), &headers); err != nil || headers == nil {
		return false
	}
	for key := range headers {
		if strings.EqualFold(key, name) {
			return false
		}
	}
	// 保留原始键大小写；新键用规范写法。
	merged := make(map[string]string, len(headers)+1)
	for key, val := range headers {
		merged[key] = val
	}
	merged[name] = value
	raw, err := marshalIndent(merged)
	if err != nil {
		return false
	}
	s := string(raw)
	profile.HeadersJson = &s
	return true
}

// ensureBuiltInBetaFlagsPresent 为内置方案的 Anthropic-Beta 增量补全缺失的 beta flags：
// - 键不存在时按 defaultKey 写入完整默认 flags；
// - 键已存在但值为空白（用户显式置空）时不改并返回 false；
// - 键已存在且非空时保留原有顺序与自定义 token，仅追加缺失的 requiredFlags（大小写不敏感去重）。
func ensureBuiltInBetaFlagsPresent(profile *Profile, defaultKey string, requiredFlags ...string) bool {
	if profile == nil || strings.TrimSpace(defaultKey) == "" || profile.HeadersJson == nil ||
		strings.TrimSpace(*profile.HeadersJson) == "" {
		return false
	}
	var cleanFlags []string
	cleanSeen := make(map[string]struct{}, len(requiredFlags))
	for _, f := range requiredFlags {
		tok := strings.TrimSpace(f)
		if tok == "" {
			continue
		}
		lk := strings.ToLower(tok)
		if _, dup := cleanSeen[lk]; dup {
			continue
		}
		cleanSeen[lk] = struct{}{}
		cleanFlags = append(cleanFlags, tok)
	}
	if len(cleanFlags) == 0 {
		return false
	}

	var headers map[string]string
	if err := json.Unmarshal([]byte(*profile.HeadersJson), &headers); err != nil || headers == nil {
		return false
	}
	actualKey := ""
	for key := range headers {
		if strings.EqualFold(key, defaultKey) {
			actualKey = key
			break
		}
	}
	if actualKey == "" {
		return ensureBuiltInHeaderPresent(profile, defaultKey, strings.Join(cleanFlags, ","))
	}
	existingVal := strings.TrimSpace(headers[actualKey])
	if existingVal == "" {
		// 用户显式将 Anthropic-Beta 置空时尊重不回填。
		return false
	}

	var mergedTokens []string
	seen := make(map[string]struct{})
	for _, part := range strings.Split(existingVal, ",") {
		tok := strings.TrimSpace(part)
		if tok == "" {
			continue
		}
		lk := strings.ToLower(tok)
		if _, dup := seen[lk]; dup {
			continue
		}
		seen[lk] = struct{}{}
		mergedTokens = append(mergedTokens, tok)
	}
	added := false
	for _, flag := range cleanFlags {
		lk := strings.ToLower(flag)
		if _, exists := seen[lk]; exists {
			continue
		}
		seen[lk] = struct{}{}
		mergedTokens = append(mergedTokens, flag)
		added = true
	}
	if !added {
		return false
	}

	merged := make(map[string]string, len(headers))
	for key, val := range headers {
		merged[key] = val
	}
	merged[actualKey] = strings.Join(mergedTokens, ",")
	raw, err := marshalIndent(merged)
	if err != nil {
		return false
	}
	s := string(raw)
	profile.HeadersJson = &s
	return true
}

func marshalIndent(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetIndent("", "  ")
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

// ---- 小工具 ----

const emptyGUID = "00000000-0000-0000-0000-000000000000"

// newGUID 随机 GUID（D 格式，小写；RFC 4122 v4 位）。
func newGUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func newGUIDN() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
