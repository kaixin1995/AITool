package headers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	AdminPrefix = "/api/admin/developer/header-profiles"
	PluginID    = "aitool.devtools.headers"
)

// AiCompleter 解耦 AI 助手一次性文本补全端口（由 proxywiring 基于默认 AI 目标实现）。
type AiCompleter func(ctx context.Context, prompt string) (content string, err error)

// HeaderResolver 求值请求头预设与变量占位符（由 proxywiring 适配 proxycore.ResolveHeaders）。
type HeaderResolver func(preset string, extra map[string]string, modelName, projectID string, isAntigravity bool) map[string]string

// Deps 请求头模板子插件依赖。
type Deps struct {
	Catalog                 *headerprofile.Catalog
	Metadata                *metadata.Cache
	ReleaseFeed             *ReleaseFeedService
	AiComplete              AiCompleter
	ResolveHeaders          HeaderResolver
	Logger                  *slog.Logger
	Now                     func() time.Time
	OperationLogPath        string        // 可选：查版操作与调用日志持久化路径（空表示仅内存保存）
	AutoUpgradePause        time.Duration // 定时自动升级相邻模板间的间隔（0 表示默认 2s，负值表示测试无间隔）
	StartupAutoUpgradeDelay time.Duration // 启动后首次异步自动升级延迟（0 表示默认 10s，负值表示禁用）
}

// HeaderProfilePayload 创建与更新入参（对齐 .NET HeaderProfilePayload）。
type HeaderProfilePayload struct {
	Key         string  `json:"key"`
	Name        string  `json:"name"`
	Description *string `json:"description"`
	HeadersJson *string `json:"headersJson"`
	IsEnabled   *bool   `json:"isEnabled"`
	SortOrder   int     `json:"sortOrder"`
}

// PreviewHeadersRequest 模板求值预览入参。
type PreviewHeadersRequest struct {
	EmulationPreset string  `json:"emulationPreset"`
	HeadersJson     *string `json:"headersJson"`
	ModelName       *string `json:"modelName"`
	ProjectID       *string `json:"projectId"`
	IsAntigravity   bool    `json:"isAntigravity"`
}

type AdminAPI struct {
	d       Deps
	tracker *VersionCheckTracker
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/", a.list)
	r.Post("/", a.create)
	r.Post("/reset-builtins", a.resetBuiltIns)
	r.Post("/preview", a.preview)
	r.Get("/ai-latest-version/logs", a.listVersionCheckLogs)
	r.Delete("/ai-latest-version/logs", a.clearVersionCheckLogs)
	r.Get("/ai-latest-version/tasks/{taskId}", a.getAiLatestVersionTask)
	r.Post("/ai-latest-version/tasks/{taskId}/cancel", a.cancelAiLatestVersionTask)
	r.Get("/{id}", a.get)
	r.Put("/{id}", a.update)
	r.Delete("/{id}", a.remove)
	r.Post("/{id}/ai-latest-version", a.aiLatestVersion)
	r.Post("/{id}/ai-latest-version/start", a.startAiLatestVersionTask)
}

func (a *AdminAPI) invalidateMetadata() {
	if a.d.Metadata != nil {
		a.d.Metadata.Invalidate()
	}
}

func (a *AdminAPI) requireDeveloperEnabled(w http.ResponseWriter, r *http.Request) bool {
	if a.d.Metadata == nil {
		return true
	}
	rt, err := a.d.Metadata.GetRuntimeSettings(r.Context())
	if err != nil || rt == nil {
		return true
	}
	if !rt.DeveloperFeaturesEnabled {
		w.WriteHeader(http.StatusNotFound)
		return false
	}
	return true
}

// list 保持对已登录管理员始终开放（无 DeveloperFeaturesEnabled 门控），供模型管理等核心页面读取请求头预设列表。
func (a *AdminAPI) list(w http.ResponseWriter, r *http.Request) {
	list, err := a.d.Catalog.GetAll()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	views := make([]map[string]any, 0, len(list))
	for _, p := range list {
		views = append(views, toProfileView(p))
	}
	// 与 .NET HeaderProfilesApiController.List 一致返回裸数组。
	writeJSON(w, http.StatusOK, views)
}

func (a *AdminAPI) get(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if !mvcbind.IsValidGuid(id) {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	p, err := a.d.Catalog.GetById(id)
	if err != nil || p == nil {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](toProfileView(*p)))
}

func (a *AdminAPI) create(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	var in HeaderProfilePayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}
	key := strings.TrimSpace(in.Key)
	name := strings.TrimSpace(in.Name)
	if key == "" || name == "" {
		writeJSON(w, http.StatusBadRequest, domain.Failure("方案标识 Key 和名称不能为空", "invalid_input"))
		return
	}
	if existing, _ := a.d.Catalog.GetByKey(key); existing != nil {
		writeJSON(w, http.StatusConflict, domain.Failure(fmt.Sprintf("标识 Key '%s' 已存在，请更换", key), "duplicate_key"))
		return
	}
	if errMsg := validateHeadersJSON(in.HeadersJson); errMsg != "" {
		writeJSON(w, http.StatusBadRequest, domain.Failure("Headers JSON 格式错误: "+errMsg, "invalid_headers_json"))
		return
	}
	enabled := true
	if in.IsEnabled != nil {
		enabled = *in.IsEnabled
	}
	var desc, hdrs *string
	if in.Description != nil {
		s := strings.TrimSpace(*in.Description)
		desc = &s
	}
	if in.HeadersJson != nil && strings.TrimSpace(*in.HeadersJson) != "" {
		s := strings.TrimSpace(*in.HeadersJson)
		hdrs = &s
	}
	created, err := a.d.Catalog.Create(headerprofile.Profile{
		Key:         key,
		Name:        name,
		Description: desc,
		HeadersJson: hdrs,
		IsBuiltIn:   false,
		IsEnabled:   enabled,
		SortOrder:   in.SortOrder,
	})
	if err != nil {
		var dup *headerprofile.ErrDuplicateKey
		if errors.As(err, &dup) {
			writeJSON(w, http.StatusConflict, domain.Failure(err.Error(), "duplicate_key"))
			return
		}
		writeJSON(w, http.StatusBadRequest, domain.Failure(err.Error(), "invalid_input"))
		return
	}
	a.invalidateMetadata()
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]string{"id": created.Id, "key": created.Key}, "请求头方案已创建"))
}

func (a *AdminAPI) update(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if !mvcbind.IsValidGuid(id) {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	var in HeaderProfilePayload
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeJSON(w, http.StatusBadRequest, domain.Failure("方案名称不能为空", "invalid_input"))
		return
	}
	prof, err := a.d.Catalog.GetById(id)
	if err != nil || prof == nil {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	if errMsg := validateHeadersJSON(in.HeadersJson); errMsg != "" {
		writeJSON(w, http.StatusBadRequest, domain.Failure("Headers JSON 格式错误: "+errMsg, "invalid_headers_json"))
		return
	}

	var newKey string
	if !prof.IsBuiltIn && strings.TrimSpace(in.Key) != "" {
		candKey := strings.TrimSpace(in.Key)
		if !strings.EqualFold(candKey, prof.Key) {
			if dup, _ := a.d.Catalog.GetByKey(candKey); dup != nil && !strings.EqualFold(dup.Id, id) {
				writeJSON(w, http.StatusConflict, domain.Failure(fmt.Sprintf("标识 Key '%s' 已存在", candKey), "duplicate_key"))
				return
			}
			newKey = candKey
		}
	}

	_, err = a.d.Catalog.Update(id, func(target *headerprofile.Profile) {
		if newKey != "" {
			target.Key = newKey
		}
		target.Name = strings.TrimSpace(in.Name)
		if in.Description != nil {
			s := strings.TrimSpace(*in.Description)
			target.Description = &s
		} else {
			target.Description = nil
		}
		if in.HeadersJson != nil && strings.TrimSpace(*in.HeadersJson) != "" {
			s := strings.TrimSpace(*in.HeadersJson)
			target.HeadersJson = &s
		} else {
			target.HeadersJson = nil
		}
		if in.IsEnabled != nil {
			target.IsEnabled = *in.IsEnabled
		}
		target.SortOrder = in.SortOrder
	})
	if err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure(err.Error(), "update_failed"))
		return
	}
	a.invalidateMetadata()
	writeJSON(w, http.StatusOK, domain.OK[any](nil, "请求头方案已更新"))
}

func (a *AdminAPI) remove(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if !mvcbind.IsValidGuid(id) {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	prof, err := a.d.Catalog.GetById(id)
	if err != nil || prof == nil {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	if prof.IsBuiltIn {
		writeJSON(w, http.StatusBadRequest, domain.Failure("系统内置预设方案禁止删除，您可以禁用或克隆它", "builtin_cannot_delete"))
		return
	}
	_, err = a.d.Catalog.Delete(id)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure(err.Error(), "builtin_cannot_delete"))
		return
	}
	a.invalidateMetadata()
	writeJSON(w, http.StatusOK, domain.OK[any](nil, "请求头方案已删除"))
}

func (a *AdminAPI) resetBuiltIns(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	list, err := a.d.Catalog.ResetBuiltIns()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	a.invalidateMetadata()
	views := make([]map[string]any, 0, len(list))
	for _, p := range list {
		views = append(views, toProfileView(p))
	}
	writeJSON(w, http.StatusOK, domain.OK[any](views, "系统内置预设已重置为官方默认值"))
}

func (a *AdminAPI) preview(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	var in PreviewHeadersRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}
	modelName := ""
	if in.ModelName != nil {
		modelName = *in.ModelName
	}
	projectID := ""
	if in.ProjectID != nil {
		projectID = *in.ProjectID
	}

	// 若调用方显式传入编辑器 headersJson，直接按该 JSON 求值预览，不再回并已保存或内置预设头，
	// 防止用户在编辑器中刚删除的内置头在预览结果中“复活”。
	if in.HeadersJson != nil && strings.TrimSpace(*in.HeadersJson) != "" {
		inputMap := map[string]string{}
		if err := json.Unmarshal([]byte(*in.HeadersJson), &inputMap); err != nil {
			writeJSON(w, http.StatusBadRequest, domain.Failure("Headers JSON 解析失败: "+err.Error(), "json_parse_error"))
			return
		}
		resolved := make(map[string]string, len(inputMap))
		for k, v := range inputMap {
			ev := clientemulation.EvaluatePlaceholders(v, modelName, projectID)
			if ev != "" {
				resolved[k] = ev
			}
		}
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
			"previewHeaders": resolved,
			"evaluatedCount": len(resolved),
		}))
		return
	}

	var tplOverrides map[string]string
	if in.EmulationPreset != "" && a.d.Catalog != nil {
		if prof, _ := a.d.Catalog.GetByKey(in.EmulationPreset); prof != nil && prof.IsEnabled && prof.HeadersJson != nil {
			_ = json.Unmarshal([]byte(*prof.HeadersJson), &tplOverrides)
		}
	}
	var resolved map[string]string
	if a.d.ResolveHeaders != nil {
		resolved = a.d.ResolveHeaders(in.EmulationPreset, tplOverrides, modelName, projectID, in.IsAntigravity)
	} else {
		resolved = make(map[string]string, len(tplOverrides))
		for k, v := range tplOverrides {
			ev := clientemulation.EvaluatePlaceholders(v, modelName, projectID)
			if ev != "" {
				resolved[k] = ev
			}
		}
	}
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"previewHeaders": resolved,
		"evaluatedCount": len(resolved),
	}))
}

var (
	reClaudeCLIUA = regexp.MustCompile(`(?i)^claude-cli/\d+\.\d+\.\d+(?:\s|$)`)
	reStrictVer   = regexp.MustCompile(`^\d+\.\d+\.\d+$`)
)

func (a *AdminAPI) aiLatestVersion(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if !mvcbind.IsValidGuid(id) {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	prof, err := a.d.Catalog.GetById(id)
	if err != nil || prof == nil {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	res := a.executeVersionCheck(r.Context(), *prof, "", "", "manual-sync")
	writeJSON(w, http.StatusOK, domain.OK[any](res))
}

func (a *AdminAPI) startAiLatestVersionTask(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	id := chi.URLParam(r, "id")
	if !mvcbind.IsValidGuid(id) {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	prof, err := a.d.Catalog.GetById(id)
	if err != nil || prof == nil {
		writeJSON(w, http.StatusNotFound, domain.Failure("请求头方案不存在", "profile_not_found"))
		return
	}
	if a.tracker == nil {
		a.tracker = NewVersionCheckTracker(a.d.OperationLogPath, a.d.Logger, a.d.Now)
	}
	taskCtx, cancel := context.WithTimeout(context.Background(), versionCheckTaskTimeout)
	snap := a.tracker.CreateTask(*prof, cancel)
	profCopy := *prof
	go func() {
		defer cancel()
		a.executeVersionCheck(taskCtx, profCopy, snap.TaskID, snap.LogID, "manual")
	}()
	writeJSON(w, http.StatusOK, domain.OK[any](snap))
}

func (a *AdminAPI) getAiLatestVersionTask(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	taskID := chi.URLParam(r, "taskId")
	snap, ok := a.tracker.GetTask(taskID)
	if !ok {
		writeJSON(w, http.StatusNotFound, domain.Failure("查询任务不存在或已过期", "task_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](snap))
}

func (a *AdminAPI) cancelAiLatestVersionTask(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	taskID := chi.URLParam(r, "taskId")
	snap, ok := a.tracker.CancelTask(taskID)
	if !ok {
		writeJSON(w, http.StatusNotFound, domain.Failure("查询任务不存在或已过期", "task_not_found"))
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](snap, "已中止版本查询"))
}

func (a *AdminAPI) listVersionCheckLogs(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	q := r.URL.Query()
	profileID := q.Get("profileId")
	status := q.Get("status")
	limit := 50
	if raw := strings.TrimSpace(q.Get("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	items := a.tracker.ListLogs(profileID, status, limit)
	if items == nil {
		items = []VersionCheckLogEntry{}
	}
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"items": items,
		"total": len(items),
	}))
}

func (a *AdminAPI) clearVersionCheckLogs(w http.ResponseWriter, r *http.Request) {
	if !a.requireDeveloperEnabled(w, r) {
		return
	}
	a.tracker.ClearLogs()
	writeJSON(w, http.StatusOK, domain.OK[any](nil, "查版操作与调用日志已清空"))
}

func validateHeadersJSON(raw *string) string {
	if raw == nil {
		return ""
	}
	if err := clientemulation.ValidateHeadersJSON(*raw); err != nil {
		return err.Error()
	}
	return ""
}

func toProfileView(p headerprofile.Profile) map[string]any {
	return map[string]any{
		"id":          p.Id,
		"key":         p.Key,
		"name":        p.Name,
		"description": p.Description,
		"headersJson": p.HeadersJson,
		"isBuiltIn":   p.IsBuiltIn,
		"isEnabled":   p.IsEnabled,
		"sortOrder":   p.SortOrder,
		"createdAt":   p.CreatedAt,
		"updatedAt":   p.UpdatedAt,
	}
}

func findHeaderCI(hdrs map[string]string, target string) string {
	for k, v := range hdrs {
		if strings.EqualFold(k, target) {
			return v
		}
	}
	return ""
}

func parseBoolAny(v any) bool {
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return strings.EqualFold(strings.TrimSpace(x), "true")
	default:
		return false
	}
}

func ptrStr(p *string) string {
	if p == nil {
		return "不可用"
	}
	return *p
}

func normalizeVersionTag(raw string) string {
	s := strings.TrimSpace(raw)
	for _, prefix := range []string{"rust-v", "rust-V", "v", "V"} {
		if strings.HasPrefix(s, prefix) {
			s = strings.TrimSpace(s[len(prefix):])
			break
		}
	}
	return s
}

func extractJSONBlock(raw string) string {
	// 扫描所有成对平衡的 JSON 对象，优先返回合法 JSON 且包含 "version" 的块，避免 AI 附带思考/注释中的额外花括号干扰解析。
	var fallback string
	inStr := false
	escaped := false
	depth := 0
	start := -1
	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if inStr {
			if escaped {
				escaped = false
				continue
			}
			if ch == '\\' {
				escaped = true
			} else if ch == '"' {
				inStr = false
			}
			continue
		}
		if ch == '"' {
			inStr = true
			continue
		}
		if ch == '{' {
			if depth == 0 {
				start = i
			}
			depth++
		} else if ch == '}' && depth > 0 {
			depth--
			if depth == 0 && start >= 0 {
				cand := raw[start : i+1]
				var obj map[string]any
				if json.Unmarshal([]byte(cand), &obj) == nil {
					if _, hasVer := obj["version"]; hasVer {
						return cand
					}
					if fallback == "" {
						fallback = cand
					}
				}
				start = -1
			}
		}
	}
	if fallback != "" {
		return fallback
	}
	s := strings.IndexByte(raw, '{')
	e := strings.LastIndexByte(raw, '}')
	if s >= 0 && e > s {
		return raw[s : e+1]
	}
	return raw
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Plugin 请求头模板子插件。
type Plugin struct {
	d                  Deps
	tracker            *VersionCheckTracker
	admin              *AdminAPI
	autoMu             sync.Mutex
	autoCancel         context.CancelFunc
	autoDone           chan struct{}
	freshMu            sync.Mutex
	freshCooldownUntil map[string]time.Time
}

func NewPlugin(d Deps) *Plugin {
	if d.ReleaseFeed == nil {
		d.ReleaseFeed = NewReleaseFeedService(nil)
	}
	tracker := NewVersionCheckTracker(d.OperationLogPath, d.Logger, d.Now)
	return &Plugin{
		d:                  d,
		tracker:            tracker,
		admin:              &AdminAPI{d: d, tracker: tracker},
		freshCooldownUntil: make(map[string]time.Time),
	}
}

func (p *Plugin) Admin() *AdminAPI { return p.admin }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "客户端请求头模板档案",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryDevTools,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapNetworkOutbound,
		},
		DefaultEnabled: true,
		Description:    "内置与自定义客户端指纹库、模板占位符求值预览、发布源版本探测及每日凌晨自动升级。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminPrefix, Mount: p.admin.Mount})
	return nil
}

func (p *Plugin) Start(ctx context.Context, _ pluginsdk.Runtime) error {
	p.autoMu.Lock()
	defer p.autoMu.Unlock()
	if p.autoCancel != nil {
		return nil
	}
	loopCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	p.autoCancel = cancel
	p.autoDone = done
	go p.runDailyAutoUpgradeLoop(loopCtx, done)
	return nil
}

func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }

func (p *Plugin) Stop(ctx context.Context) error {
	if p.tracker != nil {
		p.tracker.CancelAllRunning()
	}
	p.autoMu.Lock()
	cancel := p.autoCancel
	done := p.autoDone
	p.autoCancel = nil
	p.autoDone = nil
	p.autoMu.Unlock()
	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
		}
	}
	return nil
}

var _ pluginsdk.Plugin = (*Plugin)(nil)
