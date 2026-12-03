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
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/clientversion"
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
	Catalog          *headerprofile.Catalog
	Metadata         *metadata.Cache
	ReleaseFeed      *ReleaseFeedService
	AiComplete       AiCompleter
	ResolveHeaders   HeaderResolver
	Logger           *slog.Logger
	Now              func() time.Time
	AutoUpgradePause time.Duration // 定时自动升级相邻模板间的间隔（0 表示默认 2s，负值表示测试无间隔）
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
	d Deps
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/", a.list)
	r.Get("/{id}", a.get)
	r.Post("/", a.create)
	r.Put("/{id}", a.update)
	r.Delete("/{id}", a.remove)
	r.Post("/reset-builtins", a.resetBuiltIns)
	r.Post("/preview", a.preview)
	r.Post("/{id}/ai-latest-version", a.aiLatestVersion)
}

func (a *AdminAPI) invalidateMetadata() {
	if a.d.Metadata != nil {
		a.d.Metadata.Invalidate()
	}
}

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

func (a *AdminAPI) resetBuiltIns(w http.ResponseWriter, _ *http.Request) {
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
	var in PreviewHeadersRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(&in); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}
	inputMap := map[string]string{}
	if in.HeadersJson != nil && strings.TrimSpace(*in.HeadersJson) != "" {
		if err := json.Unmarshal([]byte(*in.HeadersJson), &inputMap); err != nil {
			writeJSON(w, http.StatusBadRequest, domain.Failure("Headers JSON 解析失败: "+err.Error(), "json_parse_error"))
			return
		}
	}
	var tplOverrides map[string]string
	if in.EmulationPreset != "" && a.d.Catalog != nil {
		if prof, _ := a.d.Catalog.GetByKey(in.EmulationPreset); prof != nil && prof.IsEnabled && prof.HeadersJson != nil {
			_ = json.Unmarshal([]byte(*prof.HeadersJson), &tplOverrides)
		}
	}
	mergedExtra := map[string]string{}
	for k, v := range tplOverrides {
		mergedExtra[k] = v
	}
	for k, v := range inputMap {
		mergedExtra[k] = v
	}

	modelName := ""
	if in.ModelName != nil {
		modelName = *in.ModelName
	}
	projectID := ""
	if in.ProjectID != nil {
		projectID = *in.ProjectID
	}
	var resolved map[string]string
	if a.d.ResolveHeaders != nil {
		resolved = a.d.ResolveHeaders(in.EmulationPreset, mergedExtra, modelName, projectID, in.IsAntigravity)
	} else {
		resolved = make(map[string]string, len(mergedExtra))
		for k, v := range mergedExtra {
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
	if a.d.AiComplete == nil {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "AI 助手服务不可用"}))
		return
	}
	if prof.HeadersJson == nil || strings.TrimSpace(*prof.HeadersJson) == "" {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "该方案没有配置任何请求头，无法识别版本"}))
		return
	}
	hdrs, err := prof.HeaderMap()
	if err != nil || len(hdrs) == 0 {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "该方案没有配置任何请求头，无法识别版本"}))
		return
	}

	userAgent := findHeaderCI(hdrs, "User-Agent")
	if strings.TrimSpace(userAgent) == "" {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "该方案未配置 User-Agent 请求头，无法识别版本"}))
		return
	}
	curVer := clientversion.ExtractVersion(userAgent)
	if curVer == "" {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "无法从 User-Agent 中识别版本号：" + userAgent}))
		return
	}

	if strings.EqualFold(prof.Key, headerprofile.KeyClaudeCodeDesktop) {
		if !reClaudeCLIUA.MatchString(userAgent) {
			writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "该方案的 User-Agent 未包含可识别的 claude-cli 版本"}))
			return
		}
		if a.d.ReleaseFeed == nil {
			writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "版本来源查询不可用"}))
			return
		}
		sources := a.d.ReleaseFeed.LookupClaudeDesktop(r.Context())
		var cli, npm, desk *string
		for _, s := range sources {
			switch s.Key {
			case "cli":
				cli = s.Version
			case "npm":
				npm = s.Version
			case "desktop":
				desk = s.Version
			}
		}
		conflict := cli != nil && npm != nil && *cli != *npm
		var curDesk *string
		if d := strings.TrimSpace(findHeaderCI(hdrs, "Anthropic-Client-Version")); reStrictVer.MatchString(d) {
			curDesk = &d
		}
		var latestCLI *string
		if !conflict {
			if cli != nil {
				latestCLI = cli
			} else {
				latestCLI = npm
			}
		}
		var sumPtr *string
		if content, err := a.d.AiComplete(r.Context(), fmt.Sprintf("请简要归纳 Claude Desktop 最新版本差异，当前 CLI %s，npm=%v，desktop=%v。", curVer, ptrStr(npm), ptrStr(desk))); err == nil && content != "" {
			sumPtr = &content
		}
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
			"success":               true,
			"currentVersion":        curVer,
			"currentDesktopVersion": curDesk,
			"latestVersion":         latestCLI,
			"latestDesktopVersion":  desk,
			"cliConflict":           conflict,
			"sources":               sources,
			"summary":               sumPtr,
			"checkedAt":             time.Now().UTC(),
			"currentHeadersJson":    prof.HeadersJson,
			"note":                  "Desktop 来源为第三方，Windows 版本未核实；SDK、Node、Stainless 和 beta 不自动推算。",
		}))
		return
	}

	var feed ReleaseFeedResult
	if a.d.ReleaseFeed != nil {
		feed = a.d.ReleaseFeed.Lookup(r.Context(), prof.Key)
	}
	if !feed.Success && (strings.EqualFold(prof.Key, headerprofile.KeyAntigravityDesktop) || strings.EqualFold(prof.Key, headerprofile.KeyAntigravity)) {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "未能从 Antigravity 官方更新日志识别对应产品板块，请手动核实；不会使用 AI 记忆推算版本。"}))
		return
	}

	var prompt string
	if feed.Success {
		prompt = fmt.Sprintf("下面是从客户端「%s」（标识：%s）官方更新页提取的文本摘要（来自 %s）。\n%s\n\n当前 User-Agent：%s\n当前使用的版本：%s\n\n请只根据上面的摘要归纳：\n1. version 填该客户端已发布的最新版本（允许灰度版 [灰度中]、测试版、beta、alpha、rc、preview 等预发布版本；去掉 v / rust-v 等 tag 前缀，只留版本号本身，如 5.12.2 或 0.149.0-alpha.4；没有比当前版本更新的版本时，填当前版本号）。\n2. 只要摘要中存在比当前版本更新的版本（包括灰度版/测试版/预发布版），就应返回该最新版本并将 known 填 true；确实没有更新时 known 填 true 并填当前版本号。\n3. note 用一句话说明依据（来源、版本号与发布日期，若为灰度/测试版可注明）。摘要中完全找不到版本号时 known 填 false。\n4. 只输出一个 JSON 对象：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。不要输出其他任何文字或代码块围栏。",
			prof.Name, prof.Key, feed.SourceLabels, feed.Facts, userAgent, curVer)
	} else {
		prompt = fmt.Sprintf("请告诉我以下软件客户端当前官方最新发布的版本号（允许灰度版、测试版、beta、alpha、rc、preview 等已公开发布的版本）。\n\n客户端名称：%s（标识：%s）\n当前 User-Agent：%s\n当前使用的版本：%s\n\n要求：\n1. version 只填版本号本身（例如 1.2.3 或 1.2.3-beta.1，不要 v 前缀，不要整段 User-Agent）。\n2. 如果你确定该客户端的最新版本，known 填 true；不确定或不知道该客户端时 known 填 false，此时 version 可留空。\n3. 只输出一个 JSON 对象，格式：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。不要输出其他任何文字或代码块围栏。",
			prof.Name, prof.Key, userAgent, curVer)
	}
	aiText, aerr := a.d.AiComplete(r.Context(), prompt)
	if aerr != nil {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": aerr.Error()}))
		return
	}

	parsed := extractJSONBlock(aiText)
	var verInfo struct {
		Version any    `json:"version"`
		Known   any    `json:"known"`
		Note    string `json:"note"`
	}
	if json.Unmarshal([]byte(parsed), &verInfo) != nil {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{"success": false, "error": "AI 返回内容无法解析为版本信息，请重试或手动更新"}))
		return
	}
	known := parseBoolAny(verInfo.Known)
	rawVer := ""
	switch v := verInfo.Version.(type) {
	case string:
		rawVer = v
	case float64:
		rawVer = fmt.Sprintf("%g", v)
	}
	latest := normalizeVersionTag(rawVer)
	useVer := false
	if latest != "" {
		if feed.Success {
			useVer = strings.EqualFold(latest, curVer) || strings.Contains(strings.ToLower(feed.Facts), strings.ToLower(latest))
		} else {
			useVer = known
		}
	}
	var sourceNote *string
	if feed.Success {
		s := "数据来源：" + feed.SourceLabels
		sourceNote = &s
	}
	if !useVer || latest == "" {
		note := verInfo.Note
		if note == "" {
			note = "AI 表示无法确定该客户端的最新版本，请手动核实"
		}
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
			"success":             true,
			"upToDate":            true,
			"changed":             false,
			"currentVersion":      curVer,
			"latestVersion":       nil,
			"note":                note,
			"sourceNote":          sourceNote,
			"currentHeadersJson":  prof.HeadersJson,
			"proposedHeadersJson": prof.HeadersJson,
		}))
		return
	}

	upToDate := clientversion.CompareVersions(latest, curVer) <= 0
	proposedJSON := *prof.HeadersJson
	if !upToDate {
		updated := make(map[string]string, len(hdrs))
		for k, v := range hdrs {
			if strings.EqualFold(k, "User-Agent") {
				updated[k] = clientversion.ReplaceProductVersions(userAgent, curVer, latest)
			} else if strings.EqualFold(strings.TrimSpace(v), curVer) {
				updated[k] = latest
			} else {
				updated[k] = v
			}
		}
		if b, merr := json.MarshalIndent(updated, "", "  "); merr == nil {
			proposedJSON = string(b)
		}
	}
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"success":             true,
		"upToDate":            upToDate,
		"changed":             !upToDate,
		"currentVersion":      curVer,
		"latestVersion":       latest,
		"note":                verInfo.Note,
		"sourceNote":          sourceNote,
		"currentHeadersJson":  prof.HeadersJson,
		"proposedHeadersJson": proposedJSON,
	}))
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
	d          Deps
	admin      *AdminAPI
	autoMu     sync.Mutex
	autoCancel context.CancelFunc
	autoDone   chan struct{}
}

func NewPlugin(d Deps) *Plugin {
	if d.ReleaseFeed == nil {
		d.ReleaseFeed = NewReleaseFeedService(nil)
	}
	return &Plugin{d: d, admin: &AdminAPI{d: d}}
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
