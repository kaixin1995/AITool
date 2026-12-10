package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
	"github.com/kaixin1995/AITool/go/plugins/devtools/dumps"
)

const (
	scopeSystemSettings     = "system_settings"
	scopeSite               = "site"
	scopeModel              = "model"
	scopeModelMapping       = "model_mapping"
	scopeCompatibilityRules = "compatibility_rules"

	maxConfigSnapshots       = 20
	maxApplyProposals        = 50
	maxBatchDumpFiles        = 20
	defaultRecentDumpsLimit  = 15
	maxPromptSnippetRunes    = 1600
	maxBatchPromptBodyRunes  = 600
	defaultSystemSettingsKey = "1"
)

// EventPublisher 最小化事件发布端口（由宿主 kernel.Events 适配）。
type EventPublisher interface {
	Publish(topic string, payload any)
}

// DumpProvider 最小化诊断抓包读取端口（*dumps.Service 天然满足）。
type DumpProvider interface {
	ListRecentDumps(limit int) []dumps.DiagnosticDumpItem
	ReadDumpContent(fileName string) (string, bool)
}

// TraceDiagSummary 调用调试列表批量体检摘要入参。
type TraceDiagSummary struct {
	RequestModel         string `json:"requestModel"`
	AttemptedModel       string `json:"attemptedModel"`
	TargetSiteName       string `json:"targetSiteName"`
	ClientProtocol       string `json:"clientProtocol"`
	UpstreamProtocolType string `json:"upstreamProtocolType"`
	ForwardingMode       string `json:"forwardingMode"`
	Status               string `json:"status"`
	StatusCode           int    `json:"statusCode"`
	TotalDurationMs      int64  `json:"totalDurationMs"`
	AttemptCount         int    `json:"attemptCount"`
	ErrorMessage         string `json:"errorMessage"`
}

// ConfigProposalItem AI 诊断生成的单条配置替换建议（含左右对比所需现值/建议值与优缺点）。
type ConfigProposalItem struct {
	ID              string   `json:"id"`
	TargetScope     string   `json:"targetScope"`
	TargetID        string   `json:"targetId"`
	TargetName      string   `json:"targetName"`
	FieldKey        string   `json:"fieldKey"`
	FieldLabel      string   `json:"fieldLabel"`
	CurrentValue    any      `json:"currentValue"`
	ProposedValue   any      `json:"proposedValue"`
	Severity        string   `json:"severity"`
	CurrentDrawback string   `json:"currentDrawback"`
	Pros            []string `json:"pros"`
	Cons            []string `json:"cons"`
}

// ApplyConfigProposalsRequest 一键替换所选配置请求体。
type ApplyConfigProposalsRequest struct {
	SourceSummary string               `json:"sourceSummary"`
	Items         []ConfigProposalItem `json:"items"`
}

// ConfigSnapshotChange 快照中记录的单字段修改前后状态。
type ConfigSnapshotChange struct {
	TargetScope      string  `json:"targetScope"`
	TargetID         string  `json:"targetId"`
	TargetName       string  `json:"targetName"`
	FieldKey         string  `json:"fieldKey"`
	FieldLabel       string  `json:"fieldLabel"`
	BeforeValue      any     `json:"beforeValue"`
	AfterValue       any     `json:"afterValue"`
	BeforeProfileID  *string `json:"beforeProfileId,omitempty"`
	CreatedProfileID *string `json:"createdProfileId,omitempty"`
}

// ConfigPatchSnapshot 配置一键替换快照（支持随时一键回退）。
type ConfigPatchSnapshot struct {
	SnapshotID string                 `json:"snapshotId"`
	CreatedAt  time.Time              `json:"createdAt"`
	Summary    string                 `json:"summary"`
	Changes    []ConfigSnapshotChange `json:"changes"`
	RevertedAt *time.Time             `json:"revertedAt,omitempty"`
}

// configSnapshotStore 线程安全的配置替换快照存储（内存环形 + 可选 JSON 文件持久化）。
type configSnapshotStore struct {
	mu        sync.Mutex
	path      string
	loaded    bool
	snapshots []ConfigPatchSnapshot
}

func newConfigSnapshotStore(path string) *configSnapshotStore {
	return &configSnapshotStore{path: strings.TrimSpace(path)}
}

func (s *configSnapshotStore) loadLocked() {
	if s.loaded {
		return
	}
	s.loaded = true
	if s.path == "" {
		return
	}
	data, err := os.ReadFile(s.path)
	if err != nil || len(data) == 0 {
		return
	}
	var list []ConfigPatchSnapshot
	if json.Unmarshal(data, &list) == nil {
		if len(list) > maxConfigSnapshots {
			list = list[:maxConfigSnapshots]
		}
		s.snapshots = list
	}
}

func (s *configSnapshotStore) persistLocked() {
	if s.path == "" {
		return
	}
	if dir := filepath.Dir(s.path); dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o700)
	}
	data, err := json.MarshalIndent(s.snapshots, "", "  ")
	if err != nil {
		return
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}

func (s *configSnapshotStore) List() []ConfigPatchSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	out := make([]ConfigPatchSnapshot, len(s.snapshots))
	copy(out, s.snapshots)
	return out
}

func (s *configSnapshotStore) Add(snap ConfigPatchSnapshot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	s.snapshots = append([]ConfigPatchSnapshot{snap}, s.snapshots...)
	if len(s.snapshots) > maxConfigSnapshots {
		s.snapshots = s.snapshots[:maxConfigSnapshots]
	}
	s.persistLocked()
}

func (s *configSnapshotStore) Get(id string) (ConfigPatchSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for _, snap := range s.snapshots {
		if strings.EqualFold(snap.SnapshotID, id) {
			return snap, true
		}
	}
	return ConfigPatchSnapshot{}, false
}

func (s *configSnapshotStore) MarkReverted(id string, at time.Time) (ConfigPatchSnapshot, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	for i := range s.snapshots {
		if strings.EqualFold(s.snapshots[i].SnapshotID, id) {
			t := at.UTC()
			s.snapshots[i].RevertedAt = &t
			s.persistLocked()
			return s.snapshots[i], true
		}
	}
	return ConfigPatchSnapshot{}, false
}

// fieldSpec 描述单个允许 AI 评估和替换的白名单配置项。
type fieldSpec struct {
	Scope string
	Key   string
	Label string
	Kind  string // int | bool | string | rules
	Min   int
	Max   int
	Enums []string
}

var systemSettingsFieldSpecs = map[string]fieldSpec{
	"proxyRequestTimeoutSeconds":       {Scope: scopeSystemSettings, Key: "proxyRequestTimeoutSeconds", Label: "代理请求总超时（秒）", Kind: "int", Min: 5, Max: 3600},
	"proxyStreamIdleTimeoutSeconds":    {Scope: scopeSystemSettings, Key: "proxyStreamIdleTimeoutSeconds", Label: "流式响应空闲超时（秒）", Kind: "int", Min: 0, Max: 86400},
	"proxyRetryCount":                  {Scope: scopeSystemSettings, Key: "proxyRetryCount", Label: "代理失败重试次数", Kind: "int", Min: 0, Max: 10},
	"rateLimitRetryCount":              {Scope: scopeSystemSettings, Key: "rateLimitRetryCount", Label: "429 限流重试次数", Kind: "int", Min: 0, Max: 10},
	"circuitBreakerFailureThreshold":   {Scope: scopeSystemSettings, Key: "circuitBreakerFailureThreshold", Label: "熔断连续失败阈值（次）", Kind: "int", Min: 1, Max: 100},
	"circuitBreakerRecoveryMinutes":    {Scope: scopeSystemSettings, Key: "circuitBreakerRecoveryMinutes", Label: "熔断冷却恢复时长（分钟）", Kind: "int", Min: 1, Max: 120},
	"concurrencyMode":                  {Scope: scopeSystemSettings, Key: "concurrencyMode", Label: "并发打满处理策略", Kind: "int", Min: 0, Max: 1},
	"concurrencyQueueTimeoutSeconds":   {Scope: scopeSystemSettings, Key: "concurrencyQueueTimeoutSeconds", Label: "并发排队等待超时（秒）", Kind: "int", Min: 5, Max: 3600},
	"routeQuotaOrderingEnabled":        {Scope: scopeSystemSettings, Key: "routeQuotaOrderingEnabled", Label: "按剩余额度优先排序路由", Kind: "bool"},
	"sessionAffinityEnabled":           {Scope: scopeSystemSettings, Key: "sessionAffinityEnabled", Label: "会话亲和性（保持同上游命中缓存）", Kind: "bool"},
	"tieredRouteCooldownEnabled":       {Scope: scopeSystemSettings, Key: "tieredRouteCooldownEnabled", Label: "阶梯式路由冷却退避", Kind: "bool"},
	"strictClientErrorFallbackEnabled": {Scope: scopeSystemSettings, Key: "strictClientErrorFallbackEnabled", Label: "4xx 客户端错误自动降级切换候选", Kind: "bool"},
	"streamHeadBufferEnabled":          {Scope: scopeSystemSettings, Key: "streamHeadBufferEnabled", Label: "流式首包缓冲（防半截报错无法切流）", Kind: "bool"},
	"responsesUnknownItemPolicy":       {Scope: scopeSystemSettings, Key: "responsesUnknownItemPolicy", Label: "Responses 未知条目处理策略", Kind: "string", Enums: []string{"warn", "reject"}},
}

var siteFieldSpecs = map[string]fieldSpec{
	"endpointPathMode":  {Scope: scopeSite, Key: "endpointPathMode", Label: "接口路径拼接模式", Kind: "string", Enums: []string{"standard-root", "versioned-base"}},
	"protocolType":      {Scope: scopeSite, Key: "protocolType", Label: "站点主协议类型", Kind: "string", Enums: []string{"OpenAI", "Anthropic", "Responses", "Gemini"}},
	"supportsOpenAi":    {Scope: scopeSite, Key: "supportsOpenAi", Label: "支持 OpenAI Chat 协议", Kind: "bool"},
	"supportsAnthropic": {Scope: scopeSite, Key: "supportsAnthropic", Label: "支持 Anthropic Messages 协议", Kind: "bool"},
	"supportsResponses": {Scope: scopeSite, Key: "supportsResponses", Label: "支持 OpenAI Responses 协议", Kind: "bool"},
	"clientEmulation":   {Scope: scopeSite, Key: "clientEmulation", Label: "站点级客户端请求头伪装预设", Kind: "string"},
	"extraHeadersJson":  {Scope: scopeSite, Key: "extraHeadersJson", Label: "站点级自定义附加请求头 JSON", Kind: "string"},
}

var modelFieldSpecs = map[string]fieldSpec{
	"overrideReasoningEffort": {Scope: scopeModel, Key: "overrideReasoningEffort", Label: "模型级思考等级覆盖", Kind: "string"},
	"clientEmulation":         {Scope: scopeModel, Key: "clientEmulation", Label: "模型级客户端请求头伪装预设", Kind: "string"},
	"extraHeadersJson":        {Scope: scopeModel, Key: "extraHeadersJson", Label: "模型级自定义附加请求头 JSON", Kind: "string"},
}

var modelMappingFieldSpecs = map[string]fieldSpec{
	"maxConcurrency":          {Scope: scopeModelMapping, Key: "maxConcurrency", Label: "单映射最大并发上限", Kind: "int", Min: 0, Max: 1000},
	"overrideReasoningEffort": {Scope: scopeModelMapping, Key: "overrideReasoningEffort", Label: "映射级思考等级覆盖", Kind: "string"},
	"clientEmulation":         {Scope: scopeModelMapping, Key: "clientEmulation", Label: "映射级客户端请求头伪装预设", Kind: "string"},
	"extraHeadersJson":        {Scope: scopeModelMapping, Key: "extraHeadersJson", Label: "映射级自定义附加请求头 JSON", Kind: "string"},
}

var compatRulesFieldSpec = fieldSpec{
	Scope: scopeCompatibilityRules,
	Key:   "rules",
	Label: "协议兼容字段改写规则集",
	Kind:  "rules",
}

func lookupFieldSpec(scope, key string) (fieldSpec, bool) {
	switch scope {
	case scopeSystemSettings:
		sp, ok := systemSettingsFieldSpecs[key]
		return sp, ok
	case scopeSite:
		sp, ok := siteFieldSpecs[key]
		return sp, ok
	case scopeModel:
		sp, ok := modelFieldSpecs[key]
		return sp, ok
	case scopeModelMapping:
		sp, ok := modelMappingFieldSpecs[key]
		return sp, ok
	case scopeCompatibilityRules:
		if key == "" || key == "rules" {
			return compatRulesFieldSpec, true
		}
	}
	return fieldSpec{}, false
}

// diagResolvedContext 一次 AI 诊断关联的全部脱敏当前配置与样本摘要。
type diagResolvedContext struct {
	Mode          string
	Settings      *domain.SystemRuntimeSettings
	Sites         map[string]domain.Site              // lower(id) -> site
	SitesByName   map[string]domain.Site              // lower(name) -> site
	Models        map[string]domain.ModelLibraryItem  // lower(id) -> model
	ModelsByName  map[string]domain.ModelLibraryItem  // lower(modelName) -> model
	Mappings      map[string]domain.SiteModelMapping  // lower(id) -> mapping
	MappingsByKey map[string]domain.SiteModelMapping  // lower(siteId)+"|"+lower(remoteModel) -> mapping
	CompatRules   map[string][]TrialRule              // lower(modelId) -> current rules
	CompatNames   map[string]string                   // lower(modelId) -> profileName
	PrimarySite   *domain.Site
	PrimaryModel  *domain.ModelLibraryItem
	PrimaryMap    *domain.SiteModelMapping
	DumpSamples   []map[string]any
	TraceSamples  []TraceDiagSummary
	AnalyzedCount int
}

func (a *AdminAPI) collectDiagnosticContext(ctx context.Context, req AiDiagnoseRequest) *diagResolvedContext {
	dc := &diagResolvedContext{
		Mode:          strings.ToLower(strings.TrimSpace(req.Mode)),
		Sites:         map[string]domain.Site{},
		SitesByName:   map[string]domain.Site{},
		Models:        map[string]domain.ModelLibraryItem{},
		ModelsByName:  map[string]domain.ModelLibraryItem{},
		Mappings:      map[string]domain.SiteModelMapping{},
		MappingsByKey: map[string]domain.SiteModelMapping{},
		CompatRules:   map[string][]TrialRule{},
		CompatNames:   map[string]string{},
	}
	if dc.Mode != "batch" {
		if len(req.DumpFileNames) > 1 || req.IncludeRecentDumps || len(req.TraceSummaries) > 0 {
			dc.Mode = "batch"
		} else {
			dc.Mode = "single"
		}
	}

	siteIDHints := map[string]struct{}{}
	siteNameHints := map[string]struct{}{}
	modelNameHints := map[string]struct{}{}
	attemptedHints := map[string]struct{}{}

	addHint := func(m map[string]struct{}, v string) {
		if t := strings.TrimSpace(v); t != "" {
			m[t] = struct{}{}
		}
	}
	addHint(siteIDHints, req.TargetSiteID)
	addHint(siteNameHints, req.TargetSiteName)
	addHint(modelNameHints, req.RequestModel)
	addHint(attemptedHints, req.AttemptedModel)

	// 1. 读取抓包文件内容（单条或批量）
	fileNames := make([]string, 0, len(req.DumpFileNames))
	seenFiles := map[string]struct{}{}
	for _, fn := range req.DumpFileNames {
		t := strings.TrimSpace(fn)
		if t == "" {
			continue
		}
		if _, dup := seenFiles[t]; dup {
			continue
		}
		seenFiles[t] = struct{}{}
		fileNames = append(fileNames, t)
		if len(fileNames) >= maxBatchDumpFiles {
			break
		}
	}
	if len(fileNames) == 0 && req.IncludeRecentDumps && a.d.Dumps != nil {
		for _, item := range a.d.Dumps.ListRecentDumps(defaultRecentDumpsLimit) {
			if _, dup := seenFiles[item.FileName]; dup {
				continue
			}
			seenFiles[item.FileName] = struct{}{}
			fileNames = append(fileNames, item.FileName)
			if len(fileNames) >= maxBatchDumpFiles {
				break
			}
		}
	}

	if a.d.Dumps != nil && len(fileNames) > 0 {
		bodyCap := maxPromptSnippetRunes
		if len(fileNames) > 1 {
			bodyCap = maxBatchPromptBodyRunes
		}
		for _, fn := range fileNames {
			raw, ok := a.d.Dumps.ReadDumpContent(fn)
			if !ok || strings.TrimSpace(raw) == "" {
				continue
			}
			sample := summarizeDumpForPrompt(fn, raw, bodyCap)
			if sample == nil {
				continue
			}
			dc.DumpSamples = append(dc.DumpSamples, sample)
			if s, _ := sample["siteId"].(string); s != "" {
				addHint(siteIDHints, s)
			}
			if s, _ := sample["siteName"].(string); s != "" {
				addHint(siteNameHints, s)
			}
			if s, _ := sample["requestModel"].(string); s != "" {
				addHint(modelNameHints, s)
			}
			if s, _ := sample["attemptedModel"].(string); s != "" {
				addHint(attemptedHints, s)
			}
		}
	}

	// 2. 收集调用调试摘要（上限 20 条）
	for i, ts := range req.TraceSummaries {
		if i >= maxBatchDumpFiles {
			break
		}
		ts.ErrorMessage = truncateRunes(ts.ErrorMessage, 400)
		dc.TraceSamples = append(dc.TraceSamples, ts)
		addHint(siteNameHints, ts.TargetSiteName)
		addHint(modelNameHints, ts.RequestModel)
		addHint(attemptedHints, ts.AttemptedModel)
	}

	dc.AnalyzedCount = len(dc.DumpSamples) + len(dc.TraceSamples)
	if dc.AnalyzedCount == 0 {
		dc.AnalyzedCount = 1
	}

	if a.d.Reader == nil {
		return dc
	}

	// 3. 读取全局系统运行配置
	var rt domain.SystemRuntimeSettings
	if found, err := storage.QueryFirst(ctx, a.d.Reader, &rt, `Id = 1`); err == nil && found {
		rt.NormalizeDefaults()
		dc.Settings = &rt
	}

	// 4. 读取相关站点（严禁输出 ApiKey / EgressProxyUrl 等敏感信息）
	var allSites []domain.Site
	if err := storage.QueryAll(ctx, a.d.Reader, &allSites, `1=1`); err == nil {
		for _, s := range allSites {
			match := false
			for sid := range siteIDHints {
				if strings.EqualFold(s.Id, sid) {
					match = true
					break
				}
			}
			if !match {
				for sn := range siteNameHints {
					if strings.EqualFold(s.Name, sn) {
						match = true
						break
					}
				}
			}
			if match {
				dc.Sites[strings.ToLower(s.Id)] = s
				dc.SitesByName[strings.ToLower(s.Name)] = s
				if dc.PrimarySite == nil && ((req.TargetSiteID != "" && strings.EqualFold(s.Id, req.TargetSiteID)) ||
					(req.TargetSiteName != "" && strings.EqualFold(s.Name, req.TargetSiteName))) {
					cp := s
					dc.PrimarySite = &cp
				}
			}
		}
		if dc.PrimarySite == nil && len(dc.Sites) == 1 {
			for _, s := range dc.Sites {
				cp := s
				dc.PrimarySite = &cp
			}
		}
	}

	// 5. 读取相关模型库条目及其当前兼容规则集
	var allModels []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, a.d.Reader, &allModels, `1=1`); err == nil {
		profileCache := map[string]domain.CompatibilityProfile{}
		var allProfiles []domain.CompatibilityProfile
		if perr := storage.QueryAll(ctx, a.d.Reader, &allProfiles, `1=1`); perr == nil {
			for _, pf := range allProfiles {
				profileCache[strings.ToLower(pf.Id)] = pf
			}
		}
		for _, m := range allModels {
			match := false
			for mn := range modelNameHints {
				if strings.EqualFold(m.ModelName, mn) {
					match = true
					break
				}
			}
			if !match {
				continue
			}
			lmID := strings.ToLower(m.Id)
			dc.Models[lmID] = m
			dc.ModelsByName[strings.ToLower(m.ModelName)] = m
			dc.CompatRules[lmID] = []TrialRule{}
			if m.CompatibilityProfileId != nil && strings.TrimSpace(*m.CompatibilityProfileId) != "" {
				if pf, exists := profileCache[strings.ToLower(strings.TrimSpace(*m.CompatibilityProfileId))]; exists {
					dc.CompatNames[lmID] = pf.Name
					dc.CompatRules[lmID] = parseTrialRulesJSON(pf.RulesJson)
				}
			}
			if dc.PrimaryModel == nil && req.RequestModel != "" && strings.EqualFold(m.ModelName, req.RequestModel) {
				cp := m
				dc.PrimaryModel = &cp
			}
		}
		if dc.PrimaryModel == nil && len(dc.Models) == 1 {
			for _, m := range dc.Models {
				cp := m
				dc.PrimaryModel = &cp
			}
		}
	}

	// 6. 读取相关站点模型映射
	var allMappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, a.d.Reader, &allMappings, `1=1`); err == nil {
		for _, mp := range allMappings {
			_, siteMatched := dc.Sites[strings.ToLower(mp.SiteId)]
			_, modelMatched := dc.Models[strings.ToLower(mp.ModelLibraryItemId)]
			remoteMatched := false
			for am := range attemptedHints {
				if strings.EqualFold(mp.RemoteModelName, am) {
					remoteMatched = true
					break
				}
			}
			if !((siteMatched && (modelMatched || remoteMatched)) || (modelMatched && remoteMatched)) {
				continue
			}
			dc.Mappings[strings.ToLower(mp.Id)] = mp
			dc.MappingsByKey[strings.ToLower(mp.SiteId)+"|"+strings.ToLower(mp.RemoteModelName)] = mp
			if dc.PrimaryMap == nil && dc.PrimarySite != nil && strings.EqualFold(mp.SiteId, dc.PrimarySite.Id) {
				if (req.AttemptedModel != "" && strings.EqualFold(mp.RemoteModelName, req.AttemptedModel)) ||
					(dc.PrimaryModel != nil && strings.EqualFold(mp.ModelLibraryItemId, dc.PrimaryModel.Id)) {
					cp := mp
					dc.PrimaryMap = &cp
				}
			}
		}
		if dc.PrimaryMap == nil && len(dc.Mappings) == 1 {
			for _, mp := range dc.Mappings {
				cp := mp
				dc.PrimaryMap = &cp
			}
		}
	}

	return dc
}

func isManagedSite(s domain.Site) bool {
	return s.ManagedSource != nil && strings.TrimSpace(*s.ManagedSource) != ""
}

func summarizeDumpForPrompt(fileName, raw string, bodyCap int) map[string]any {
	var doc map[string]any
	if json.Unmarshal([]byte(raw), &doc) != nil || doc == nil {
		return nil
	}
	diag, _ := doc["diagnostic"].(map[string]any)
	if diag == nil {
		diag = doc
	}
	strOf := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	out := map[string]any{
		"fileName":         fileName,
		"category":         strOf(doc, "category"),
		"status":           strOf(doc, "status"),
		"siteId":           strOf(diag, "siteId", "targetSiteId"),
		"siteName":         strOf(diag, "siteName", "targetSiteName"),
		"requestModel":     strOf(diag, "requestModel", "routeName"),
		"attemptedModel":   strOf(diag, "attemptedModel"),
		"clientProtocol":   strOf(diag, "clientProtocol"),
		"upstreamProtocol": strOf(diag, "upstreamProtocol"),
		"forwardingMode":   strOf(diag, "forwardingMode", "forwardingModeRaw"),
		"httpStatusCode":   diag["httpStatusCode"],
		"totalDurationMs":  diag["totalDurationMs"],
		"firstTokenMs":     diag["firstTokenMs"],
		"isStreaming":      diag["isStreaming"],
		"errorMessage":     truncateRunes(strOf(diag, "errorMessage"), 500),
	}
	if ch, ok := doc["clientHeaders"].(map[string]any); ok && len(ch) > 0 {
		out["clientHeaders"] = redactHeaderMapAny(ch)
	}
	if ph, ok := doc["preparedHeaders"].(map[string]any); ok && len(ph) > 0 {
		out["preparedHeaders"] = redactHeaderMapAny(ph)
	}
	if reqBody := stringifyValueTruncated(doc["clientRequestBody"], bodyCap); reqBody != "" {
		out["clientRequestBody"] = reqBody
	}
	if prepBody := stringifyValueTruncated(doc["preparedRequestBody"], bodyCap); prepBody != "" {
		out["preparedRequestBody"] = prepBody
	}
	if upResp := stringifyValueTruncated(doc["upstreamResponseBody"], bodyCap); upResp != "" {
		out["upstreamResponseBody"] = upResp
	}
	return out
}

func redactHeaderMapAny(in map[string]any) map[string]string {
	out := make(map[string]string, len(in))
	for k, v := range in {
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "" {
			continue
		}
		if lk == "authorization" || lk == "proxy-authorization" || lk == "x-api-key" ||
			lk == "api-key" || lk == "cookie" || lk == "set-cookie" || strings.Contains(lk, "secret") || strings.Contains(lk, "token") {
			out[k] = "[REDACTED]"
			continue
		}
		out[k] = truncateRunes(fmt.Sprint(v), 160)
	}
	return out
}

func stringifyValueTruncated(v any, maxRunes int) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return truncateRunes(strings.TrimSpace(s), maxRunes)
	}
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return truncateRunes(string(b), maxRunes)
}

func truncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 || len(s) <= maxRunes {
		return s
	}
	n := 0
	for i := range s {
		if n == maxRunes {
			return s[:i] + "...(已截断)"
		}
		n++
	}
	return s
}

func buildSanitizedConfigSnapshot(dc *diagResolvedContext) map[string]any {
	snap := map[string]any{}
	if dc == nil {
		return snap
	}
	if dc.Settings != nil {
		snap[scopeSystemSettings] = map[string]any{
			"targetId":                         defaultSystemSettingsKey,
			"targetName":                       "全局代理设置",
			"proxyRequestTimeoutSeconds":       dc.Settings.ProxyRequestTimeoutSeconds,
			"proxyStreamIdleTimeoutSeconds":    dc.Settings.ProxyStreamIdleTimeoutSeconds,
			"proxyRetryCount":                  dc.Settings.ProxyRetryCount,
			"rateLimitRetryCount":              dc.Settings.RateLimitRetryCount,
			"circuitBreakerFailureThreshold":   dc.Settings.CircuitBreakerFailureThreshold,
			"circuitBreakerRecoveryMinutes":    dc.Settings.CircuitBreakerRecoveryMinutes,
			"concurrencyMode":                  dc.Settings.ConcurrencyMode,
			"concurrencyQueueTimeoutSeconds":   dc.Settings.ConcurrencyQueueTimeoutSeconds,
			"routeQuotaOrderingEnabled":        dc.Settings.RouteQuotaOrderingEnabled,
			"sessionAffinityEnabled":           dc.Settings.SessionAffinityEnabled,
			"tieredRouteCooldownEnabled":       dc.Settings.TieredRouteCooldownEnabled,
			"strictClientErrorFallbackEnabled": dc.Settings.StrictClientErrorFallbackEnabled,
			"streamHeadBufferEnabled":          dc.Settings.StreamHeadBufferEnabled,
			"responsesUnknownItemPolicy":       dc.Settings.EffectiveResponsesUnknownItemPolicy(),
		}
	}

	if len(dc.Sites) > 0 {
		sites := make([]map[string]any, 0, len(dc.Sites))
		for _, s := range dc.Sites {
			sites = append(sites, map[string]any{
				"targetId":          s.Id,
				"targetName":        "站点: " + s.Name,
				"editable":          !isManagedSite(s),
				"managedOAuthSite":  isManagedSite(s),
				"endpointPathMode":  s.EndpointPathMode,
				"protocolType":      metadata.ResolveSiteProtocolType(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
				"supportsOpenAi":    s.SupportsOpenAi,
				"supportsAnthropic": s.SupportsAnthropic,
				"supportsResponses": metadata.SupportsResponses(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType),
				"clientEmulation":   metadata.NormalizeEmulationPreservingCustom(s.ClientEmulation),
				"extraHeadersJson":  derefStr(s.ExtraHeadersJson),
			})
		}
		sort.Slice(sites, func(i, j int) bool {
			return fmt.Sprint(sites[i]["targetName"]) < fmt.Sprint(sites[j]["targetName"])
		})
		snap["sites"] = sites
	}

	if len(dc.Models) > 0 {
		models := make([]map[string]any, 0, len(dc.Models))
		for _, m := range dc.Models {
			lmID := strings.ToLower(m.Id)
			models = append(models, map[string]any{
				"targetId":                 m.Id,
				"targetName":               "模型: " + m.ModelName,
				"overrideReasoningEffort":  m.OverrideReasoningEffort,
				"clientEmulation":          metadata.NormalizeEmulationPreservingCustom(m.ClientEmulation),
				"extraHeadersJson":         derefStr(m.ExtraHeadersJson),
				"compatibilityProfileName": dc.CompatNames[lmID],
				"compatibilityRules":       dc.CompatRules[lmID],
			})
		}
		sort.Slice(models, func(i, j int) bool {
			return fmt.Sprint(models[i]["targetName"]) < fmt.Sprint(models[j]["targetName"])
		})
		snap["models"] = models
	}

	if len(dc.Mappings) > 0 {
		mappings := make([]map[string]any, 0, len(dc.Mappings))
		for _, mp := range dc.Mappings {
			siteLabel := mp.SiteId
			if s, ok := dc.Sites[strings.ToLower(mp.SiteId)]; ok {
				siteLabel = s.Name
			}
			mappings = append(mappings, map[string]any{
				"targetId":                mp.Id,
				"targetName":              fmt.Sprintf("映射: %s / %s", siteLabel, mp.RemoteModelName),
				"maxConcurrency":          mp.MaxConcurrency,
				"overrideReasoningEffort": derefStr(mp.OverrideReasoningEffort),
				"clientEmulation":         metadata.NormalizeEmulationPreservingCustom(mp.ClientEmulation),
				"extraHeadersJson":        derefStr(mp.ExtraHeadersJson),
			})
		}
		sort.Slice(mappings, func(i, j int) bool {
			return fmt.Sprint(mappings[i]["targetName"]) < fmt.Sprint(mappings[j]["targetName"])
		})
		snap["modelMappings"] = mappings
	}
	return snap
}

func buildConfigAdvisorPrompt(req AiDiagnoseRequest, dc *diagResolvedContext) string {
	cfgJSON, _ := json.Marshal(buildSanitizedConfigSnapshot(dc))
	var evidence map[string]any
	if dc != nil && dc.Mode == "batch" {
		evidence = map[string]any{
			"mode":           "batch",
			"dumpSamples":    dc.DumpSamples,
			"traceSummaries": dc.TraceSamples,
		}
	} else {
		evidence = map[string]any{
			"mode":                 "single",
			"clientProtocol":       req.ClientProtocol,
			"upstreamProtocolType": req.UpstreamProtocolType,
			"forwardingMode":       req.ForwardingMode,
			"requestPath":          req.RequestPath,
			"requestModel":         req.RequestModel,
			"attemptedModel":       req.AttemptedModel,
			"targetSiteName":       req.TargetSiteName,
			"statusCode":           req.StatusCode,
			"totalDurationMs":      req.TotalDurationMs,
			"isStreaming":          req.IsStreaming,
			"errorMessage":         truncateRunes(req.ErrorMessage, 1200),
			"originalRequestBody":  truncateRunes(req.OriginalRequestBody, maxPromptSnippetRunes),
			"preparedRequestBody":  truncateRunes(req.PreparedRequestBody, maxPromptSnippetRunes),
		}
		if dc != nil && len(dc.DumpSamples) > 0 {
			evidence["dumpSample"] = dc.DumpSamples[0]
		}
	}
	evJSON, _ := json.Marshal(evidence)

	// 必须保留 "分析代理请求失败原因" 子串以兼容存量单测契约。
	return fmt.Sprintf(`你是一位资深的 AI API 网关排障与性能调优专家。请分析代理请求失败原因与抓包/调用运行表现，并结合当前脱敏系统配置快照评估配置是否合理。

【重要约束】
1. 必须仅输出一个合法 JSON 对象（不要输出额外解释文字），格式如下：
{
  "summary": "一句到两句的核心诊断结论",
  "rootCause": "详细根因与当前配置短板分析",
  "suggestedAction": "总体排障与调优行动建议",
  "configHealthScore": 80,
  "rules": [],
  "configProposals": [
    {
      "targetScope": "system_settings | site | model | model_mapping | compatibility_rules",
      "targetId": "对应快照中的 targetId（全局为 \"1\"）",
      "fieldKey": "仅限下方白名单字段键名（compatibility_rules 固定为 \"rules\"）",
      "proposedValue": "建议替换的新值（严格匹配字段类型）",
      "severity": "critical | recommended | optional",
      "currentDrawback": "当前配置在此抓包/场景下的具体问题或短板",
      "pros": ["替换后的优点/预期收益 1", "优点 2"],
      "cons": ["替换后的缺点/潜在副作用或权衡代价（必须客观诚实填写，至少 1 条）"]
    }
  ]
}
2. 仅当确实有必要调整配置时才生成 configProposals；若当前配置已经合理，configProposals 返回空数组 []。
3. 允许建议的白名单字段：
   - system_settings: proxyRequestTimeoutSeconds(5-3600), proxyStreamIdleTimeoutSeconds(0-86400), proxyRetryCount(0-10), rateLimitRetryCount(0-10), circuitBreakerFailureThreshold(1-100), circuitBreakerRecoveryMinutes(1-120), concurrencyMode(0=打满跳过/1=排队等待), concurrencyQueueTimeoutSeconds(5-3600), routeQuotaOrderingEnabled(bool), sessionAffinityEnabled(bool), tieredRouteCooldownEnabled(bool), strictClientErrorFallbackEnabled(bool), streamHeadBufferEnabled(bool), responsesUnknownItemPolicy("warn"|"reject")
   - site（仅 editable=true 的自建站点允许修改，managedOAuthSite=true 禁止建议 site 级修改）: endpointPathMode("standard-root"|"versioned-base"), protocolType("OpenAI"|"Anthropic"|"Responses"|"Gemini"), supportsOpenAi(bool), supportsAnthropic(bool), supportsResponses(bool), clientEmulation(如 "None","ClaudeCode","CodexCli","OpenCode","Antigravity","Kimi","WorkBuddy"), extraHeadersJson(JSON对象字符串或空串)
   - model: overrideReasoningEffort("","none","minimal","low","medium","high","xhigh","max","ultra"), clientEmulation, extraHeadersJson
   - model_mapping: maxConcurrency(0-1000,0=不限), overrideReasoningEffort, clientEmulation, extraHeadersJson
   - compatibility_rules（绑定到模型，fieldKey="rules"）: proposedValue 为规则数组 [{"op":"strip|rename|default|keep_reasoning","target":"...","from":"...","to":"...","key":"...","value":"...","scope":"all|passthrough|bridge"}]

【当前系统与关联实体配置快照（已脱敏）】
%s

【抓包与调用诊断数据】
%s`, string(cfgJSON), string(evJSON))
}

func extractReasoningFromCompletion(raw []byte) string {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil {
		return ""
	}
	if choices, ok := root["choices"].([]any); ok && len(choices) > 0 {
		if m, ok := choices[0].(map[string]any); ok {
			if msg, ok := m["message"].(map[string]any); ok {
				for _, k := range []string{"reasoning_content", "reasoning", "thinking"} {
					if s, ok := msg[k].(string); ok && strings.TrimSpace(s) != "" {
						return s
					}
				}
			}
		}
	}
	if content, ok := root["content"].([]any); ok {
		var sb strings.Builder
		for _, part := range content {
			if pm, ok := part.(map[string]any); ok && pm["type"] == "thinking" {
				if txt, ok := pm["thinking"].(string); ok && txt != "" {
					sb.WriteString(txt)
				}
			}
		}
		if sb.Len() > 0 {
			return sb.String()
		}
	}
	return ""
}

func parseAndGroundAiDiagnosis(content string, dc *diagResolvedContext) map[string]any {
	out := map[string]any{
		"summary":         "",
		"rootCause":       "",
		"suggestedAction": "",
		"rules":           []any{},
		"configProposals": []ConfigProposalItem{},
	}
	if dc != nil {
		out["analyzedCount"] = dc.AnalyzedCount
	}
	m := extractJSONMap(stripMarkdownCodeFence(content))
	if m == nil {
		m = extractJSONMap(content)
	}
	if m == nil {
		out["summary"] = content
		return out
	}

	if v, ok := m["summary"].(string); ok {
		out["summary"] = v
	}
	if v, ok := m["rootCause"].(string); ok {
		out["rootCause"] = v
	}
	if v, ok := m["suggestedAction"].(string); ok {
		out["suggestedAction"] = v
	}
	if score, ok := toIntLoose(m["configHealthScore"]); ok {
		if score < 0 {
			score = 0
		}
		if score > 100 {
			score = 100
		}
		out["configHealthScore"] = score
	}

	rawRules := parseTrialRulesFromAny(m["rules"])
	if len(rawRules) > 0 {
		out["rules"] = rawRules
	}

	var grounded []ConfigProposalItem
	seenKey := map[string]struct{}{}
	hasCompatProposal := false

	if rawList, ok := m["configProposals"].([]any); ok {
		for _, item := range rawList {
			pm, ok := item.(map[string]any)
			if !ok {
				continue
			}
			prop, valid := groundProposalMap(pm, dc)
			if !valid {
				continue
			}
			dedupKey := strings.ToLower(prop.TargetScope + "|" + prop.TargetID + "|" + prop.FieldKey)
			if _, dup := seenKey[dedupKey]; dup {
				continue
			}
			seenKey[dedupKey] = struct{}{}
			if prop.TargetScope == scopeCompatibilityRules {
				hasCompatProposal = true
			}
			prop.ID = fmt.Sprintf("prop-%d", len(grounded)+1)
			grounded = append(grounded, prop)
		}
	}

	// 若 AI 仅在顶层 rules 返回了兼容规则且上下文定位到了具体模型，自动合并为一条 compatibility_rules 左右对比提案
	if !hasCompatProposal && len(rawRules) > 0 && dc != nil && dc.PrimaryModel != nil {
		existing := dc.CompatRules[strings.ToLower(dc.PrimaryModel.Id)]
		merged := mergeTrialRules(existing, rawRules)
		if !valuesEqualForField(compatRulesFieldSpec, existing, merged) {
			grounded = append(grounded, ConfigProposalItem{
				ID:              fmt.Sprintf("prop-%d", len(grounded)+1),
				TargetScope:     scopeCompatibilityRules,
				TargetID:        dc.PrimaryModel.Id,
				TargetName:      "模型: " + dc.PrimaryModel.ModelName,
				FieldKey:        compatRulesFieldSpec.Key,
				FieldLabel:      compatRulesFieldSpec.Label,
				CurrentValue:    existing,
				ProposedValue:   merged,
				Severity:        "critical",
				CurrentDrawback: "当前模型缺少针对上游不兼容参数的字段改写规则，导致请求直接被上游拒绝",
				Pros:            []string{"自动剥离/改写上游不支持的协议字段，提升请求成功率", "将为当前模型创建专属规则集并绑定，不影响其他模型"},
				Cons:            []string{"被剔除或改写的字段不会原样透传给上游，若客户端依赖对应扩展参数需留意行为变化"},
			})
		}
	}

	if grounded == nil {
		grounded = []ConfigProposalItem{}
	}
	out["configProposals"] = grounded
	return out
}

func stripMarkdownCodeFence(s string) string {
	trimmed := strings.TrimSpace(s)
	if strings.HasPrefix(trimmed, "```") {
		if idx := strings.IndexByte(trimmed, '\n'); idx >= 0 {
			trimmed = trimmed[idx+1:]
		}
		if end := strings.LastIndex(trimmed, "```"); end >= 0 {
			trimmed = trimmed[:end]
		}
	}
	return strings.TrimSpace(trimmed)
}

func groundProposalMap(pm map[string]any, dc *diagResolvedContext) (ConfigProposalItem, bool) {
	if dc == nil {
		return ConfigProposalItem{}, false
	}
	scope := strings.ToLower(strings.TrimSpace(fmt.Sprint(pm["targetScope"])))
	fieldKey := strings.TrimSpace(fmt.Sprint(pm["fieldKey"]))
	if scope == scopeCompatibilityRules && fieldKey == "" {
		fieldKey = "rules"
	}
	spec, ok := lookupFieldSpec(scope, fieldKey)
	if !ok {
		return ConfigProposalItem{}, false
	}

	targetIDRaw := strings.TrimSpace(strFromMap(pm, "targetId"))
	targetNameRaw := strings.TrimSpace(strFromMap(pm, "targetName"))

	var (
		resolvedID   string
		resolvedName string
		currentVal   any
	)

	switch scope {
	case scopeSystemSettings:
		if dc.Settings == nil {
			return ConfigProposalItem{}, false
		}
		resolvedID = defaultSystemSettingsKey
		resolvedName = "全局代理设置"
		currentVal = readSystemSettingField(dc.Settings, spec.Key)

	case scopeSite:
		site, found := resolveSiteFromContext(dc, targetIDRaw, targetNameRaw)
		if !found || isManagedSite(site) {
			return ConfigProposalItem{}, false
		}
		resolvedID = site.Id
		resolvedName = "站点: " + site.Name
		currentVal = readSiteField(site, spec.Key)

	case scopeModel:
		m, found := resolveModelFromContext(dc, targetIDRaw, targetNameRaw)
		if !found {
			return ConfigProposalItem{}, false
		}
		resolvedID = m.Id
		resolvedName = "模型: " + m.ModelName
		currentVal = readModelField(m, spec.Key)

	case scopeModelMapping:
		mp, found := resolveMappingFromContext(dc, targetIDRaw, targetNameRaw)
		if !found {
			return ConfigProposalItem{}, false
		}
		siteLabel := mp.SiteId
		if s, ok := dc.Sites[strings.ToLower(mp.SiteId)]; ok {
			siteLabel = s.Name
		}
		resolvedID = mp.Id
		resolvedName = fmt.Sprintf("映射: %s / %s", siteLabel, mp.RemoteModelName)
		currentVal = readMappingField(mp, spec.Key)

	case scopeCompatibilityRules:
		m, found := resolveModelFromContext(dc, targetIDRaw, targetNameRaw)
		if !found {
			return ConfigProposalItem{}, false
		}
		resolvedID = m.Id
		resolvedName = "模型: " + m.ModelName
		currentVal = dc.CompatRules[strings.ToLower(m.Id)]
		if currentVal == nil {
			currentVal = []TrialRule{}
		}
	default:
		return ConfigProposalItem{}, false
	}

	proposedVal, err := validateAndNormalizeFieldValue(spec, pm["proposedValue"])
	if err != nil {
		return ConfigProposalItem{}, false
	}
	if valuesEqualForField(spec, currentVal, proposedVal) {
		return ConfigProposalItem{}, false
	}

	severity := strings.ToLower(strings.TrimSpace(strFromMap(pm, "severity")))
	if severity != "critical" && severity != "recommended" && severity != "optional" {
		severity = "recommended"
	}

	drawback := strings.TrimSpace(strFromMap(pm, "currentDrawback"))
	if drawback == "" {
		drawback = "当前配置参数与实际抓包表现存在不匹配或优化空间"
	}
	pros := stringSliceFromAny(pm["pros"])
	if len(pros) == 0 {
		pros = []string{"预计可改善当前抓包中暴露的稳定性或兼容性问题"}
	}
	cons := stringSliceFromAny(pm["cons"])
	if len(cons) == 0 {
		cons = []string{"调整后建议结合实际业务请求再次观察，必要时可一键回退"}
	}

	return ConfigProposalItem{
		TargetScope:     scope,
		TargetID:        resolvedID,
		TargetName:      resolvedName,
		FieldKey:        spec.Key,
		FieldLabel:      spec.Label,
		CurrentValue:    currentVal,
		ProposedValue:   proposedVal,
		Severity:        severity,
		CurrentDrawback: drawback,
		Pros:            pros,
		Cons:            cons,
	}, true
}

func resolveSiteFromContext(dc *diagResolvedContext, targetID, targetName string) (domain.Site, bool) {
	if targetID != "" {
		if s, ok := dc.Sites[strings.ToLower(targetID)]; ok {
			return s, true
		}
	}
	if targetName != "" {
		cleaned := strings.TrimSpace(strings.TrimPrefix(targetName, "站点:"))
		if s, ok := dc.SitesByName[strings.ToLower(cleaned)]; ok {
			return s, true
		}
	}
	if dc.PrimarySite != nil {
		return *dc.PrimarySite, true
	}
	return domain.Site{}, false
}

func resolveModelFromContext(dc *diagResolvedContext, targetID, targetName string) (domain.ModelLibraryItem, bool) {
	if targetID != "" {
		if m, ok := dc.Models[strings.ToLower(targetID)]; ok {
			return m, true
		}
	}
	if targetName != "" {
		cleaned := strings.TrimSpace(strings.TrimPrefix(targetName, "模型:"))
		if m, ok := dc.ModelsByName[strings.ToLower(cleaned)]; ok {
			return m, true
		}
	}
	if dc.PrimaryModel != nil {
		return *dc.PrimaryModel, true
	}
	return domain.ModelLibraryItem{}, false
}

func resolveMappingFromContext(dc *diagResolvedContext, targetID, targetName string) (domain.SiteModelMapping, bool) {
	if targetID != "" {
		if mp, ok := dc.Mappings[strings.ToLower(targetID)]; ok {
			return mp, true
		}
	}
	if targetName != "" {
		cleaned := strings.TrimSpace(strings.TrimPrefix(targetName, "映射:"))
		for _, mp := range dc.Mappings {
			if strings.Contains(strings.ToLower(cleaned), strings.ToLower(mp.RemoteModelName)) {
				return mp, true
			}
		}
	}
	if dc.PrimaryMap != nil {
		return *dc.PrimaryMap, true
	}
	return domain.SiteModelMapping{}, false
}

func validateAndNormalizeFieldValue(spec fieldSpec, raw any) (any, error) {
	switch spec.Kind {
	case "int":
		v, ok := toIntLoose(raw)
		if !ok {
			return nil, fmt.Errorf("字段 %s 需要整数值", spec.Key)
		}
		if v < spec.Min {
			v = spec.Min
		}
		if v > spec.Max {
			v = spec.Max
		}
		return v, nil

	case "bool":
		v, ok := toBoolLoose(raw)
		if !ok {
			return nil, fmt.Errorf("字段 %s 需要布尔值", spec.Key)
		}
		return v, nil

	case "string":
		var s string
		if raw == nil {
			s = ""
		} else if str, ok := raw.(string); ok {
			s = strings.TrimSpace(str)
		} else if spec.Key == "extraHeadersJson" {
			b, err := json.Marshal(raw)
			if err != nil {
				return nil, fmt.Errorf("extraHeadersJson 格式非法")
			}
			s = strings.TrimSpace(string(b))
		} else {
			return nil, fmt.Errorf("字段 %s 需要字符串值", spec.Key)
		}
		if len(spec.Enums) > 0 {
			matched := ""
			for _, e := range spec.Enums {
				if strings.EqualFold(s, e) {
					matched = e
					break
				}
			}
			if matched == "" {
				return nil, fmt.Errorf("字段 %s 取值不在允许范围: %q", spec.Key, s)
			}
			return matched, nil
		}
		switch spec.Key {
		case "overrideReasoningEffort":
			norm, ok := domain.NormalizeAiReasoningEffort(s)
			if !ok {
				return nil, fmt.Errorf("无效思考等级: %q", s)
			}
			return norm, nil
		case "clientEmulation":
			if len(s) > 50 {
				return nil, errors.New("clientEmulation 长度不能超过 50")
			}
			for _, r := range s {
				if r < 0x20 || r == 0x7f {
					return nil, errors.New("clientEmulation 不能包含控制字符")
				}
			}
			return metadata.NormalizeEmulationPreservingCustom(s), nil
		case "extraHeadersJson":
			if s == "" || s == "{}" {
				return "", nil
			}
			if err := clientemulation.ValidateHeadersJSON(s); err != nil {
				return nil, fmt.Errorf("extraHeadersJson 校验失败: %w", err)
			}
			var obj map[string]string
			if err := json.Unmarshal([]byte(s), &obj); err != nil {
				return nil, fmt.Errorf("extraHeadersJson 解析失败: %w", err)
			}
			b, _ := json.Marshal(obj)
			return string(b), nil
		}
		return s, nil

	case "rules":
		rules := parseTrialRulesFromAny(raw)
		if rules == nil {
			rules = []TrialRule{}
		}
		return rules, nil
	}
	return nil, fmt.Errorf("不支持的字段类型: %s", spec.Kind)
}

func parseTrialRulesJSON(raw string) []TrialRule {
	if strings.TrimSpace(raw) == "" {
		return []TrialRule{}
	}
	var list []TrialRule
	if json.Unmarshal([]byte(raw), &list) != nil {
		return []TrialRule{}
	}
	return normalizeTrialRules(list)
}

func parseTrialRulesFromAny(raw any) []TrialRule {
	if raw == nil {
		return nil
	}
	if s, ok := raw.(string); ok {
		return parseTrialRulesJSON(s)
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var list []TrialRule
	if json.Unmarshal(b, &list) != nil {
		return nil
	}
	return normalizeTrialRules(list)
}

func normalizeTrialRules(in []TrialRule) []TrialRule {
	out := make([]TrialRule, 0, len(in))
	seen := map[string]struct{}{}
	for _, r := range in {
		op := strings.ToLower(strings.TrimSpace(r.Op))
		scope := strings.ToLower(strings.TrimSpace(r.Scope))
		if scope != "passthrough" && scope != "bridge" && scope != "all" {
			scope = "all"
		}
		nr := TrialRule{Op: op, Scope: scope}
		switch op {
		case "strip":
			nr.Target = strings.TrimSpace(r.Target)
			if nr.Target == "" {
				continue
			}
		case "rename":
			nr.From = strings.TrimSpace(r.From)
			nr.To = strings.TrimSpace(r.To)
			if nr.From == "" || nr.To == "" {
				continue
			}
		case "default":
			nr.Key = strings.TrimSpace(r.Key)
			nr.Value = strings.TrimSpace(r.Value)
			if nr.Key == "" {
				continue
			}
		case "keep_reasoning":
		default:
			continue
		}
		kb, _ := json.Marshal(nr)
		k := string(kb)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, nr)
	}
	return out
}

func mergeTrialRules(existing, incoming []TrialRule) []TrialRule {
	all := make([]TrialRule, 0, len(existing)+len(incoming))
	all = append(all, existing...)
	all = append(all, incoming...)
	return normalizeTrialRules(all)
}

func valuesEqualForField(spec fieldSpec, a, b any) bool {
	if spec.Kind == "rules" {
		ra := parseTrialRulesFromAny(a)
		rb := parseTrialRulesFromAny(b)
		ba, _ := json.Marshal(ra)
		bb, _ := json.Marshal(rb)
		return string(ba) == string(bb)
	}
	if spec.Key == "extraHeadersJson" {
		sa, _ := validateAndNormalizeFieldValue(spec, a)
		sb, _ := validateAndNormalizeFieldValue(spec, b)
		return fmt.Sprint(sa) == fmt.Sprint(sb)
	}
	return reflect.DeepEqual(a, b)
}

func readSystemSettingField(s *domain.SystemRuntimeSettings, key string) any {
	if s == nil {
		return nil
	}
	switch key {
	case "proxyRequestTimeoutSeconds":
		return s.ProxyRequestTimeoutSeconds
	case "proxyStreamIdleTimeoutSeconds":
		return s.ProxyStreamIdleTimeoutSeconds
	case "proxyRetryCount":
		return s.ProxyRetryCount
	case "rateLimitRetryCount":
		return s.RateLimitRetryCount
	case "circuitBreakerFailureThreshold":
		return s.CircuitBreakerFailureThreshold
	case "circuitBreakerRecoveryMinutes":
		return s.CircuitBreakerRecoveryMinutes
	case "concurrencyMode":
		return s.ConcurrencyMode
	case "concurrencyQueueTimeoutSeconds":
		return s.ConcurrencyQueueTimeoutSeconds
	case "routeQuotaOrderingEnabled":
		return s.RouteQuotaOrderingEnabled
	case "sessionAffinityEnabled":
		return s.SessionAffinityEnabled
	case "tieredRouteCooldownEnabled":
		return s.TieredRouteCooldownEnabled
	case "strictClientErrorFallbackEnabled":
		return s.StrictClientErrorFallbackEnabled
	case "streamHeadBufferEnabled":
		return s.StreamHeadBufferEnabled
	case "responsesUnknownItemPolicy":
		return s.EffectiveResponsesUnknownItemPolicy()
	}
	return nil
}

func writeSystemSettingField(s *domain.SystemRuntimeSettings, key string, val any) {
	switch key {
	case "proxyRequestTimeoutSeconds":
		s.ProxyRequestTimeoutSeconds = val.(int)
	case "proxyStreamIdleTimeoutSeconds":
		s.ProxyStreamIdleTimeoutSeconds = val.(int)
	case "proxyRetryCount":
		s.ProxyRetryCount = val.(int)
	case "rateLimitRetryCount":
		s.RateLimitRetryCount = val.(int)
	case "circuitBreakerFailureThreshold":
		s.CircuitBreakerFailureThreshold = val.(int)
	case "circuitBreakerRecoveryMinutes":
		s.CircuitBreakerRecoveryMinutes = val.(int)
	case "concurrencyMode":
		s.ConcurrencyMode = val.(int)
	case "concurrencyQueueTimeoutSeconds":
		s.ConcurrencyQueueTimeoutSeconds = val.(int)
	case "routeQuotaOrderingEnabled":
		s.RouteQuotaOrderingEnabled = val.(bool)
	case "sessionAffinityEnabled":
		s.SessionAffinityEnabled = val.(bool)
	case "tieredRouteCooldownEnabled":
		s.TieredRouteCooldownEnabled = val.(bool)
	case "strictClientErrorFallbackEnabled":
		s.StrictClientErrorFallbackEnabled = val.(bool)
	case "streamHeadBufferEnabled":
		s.StreamHeadBufferEnabled = val.(bool)
	case "responsesUnknownItemPolicy":
		v := val.(string)
		s.ResponsesUnknownItemPolicy = &v
	}
}

func readSiteField(s domain.Site, key string) any {
	switch key {
	case "endpointPathMode":
		return s.EndpointPathMode
	case "protocolType":
		return metadata.ResolveSiteProtocolType(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType)
	case "supportsOpenAi":
		return s.SupportsOpenAi
	case "supportsAnthropic":
		return s.SupportsAnthropic
	case "supportsResponses":
		return metadata.SupportsResponses(s.SupportsOpenAi, s.SupportsAnthropic, s.SupportsResponses, s.ProtocolType)
	case "clientEmulation":
		return metadata.NormalizeEmulationPreservingCustom(s.ClientEmulation)
	case "extraHeadersJson":
		return derefStr(s.ExtraHeadersJson)
	}
	return nil
}

func writeSiteField(s *domain.Site, key string, val any) {
	switch key {
	case "endpointPathMode":
		s.EndpointPathMode = val.(string)
	case "protocolType":
		s.ProtocolType = val.(string)
	case "supportsOpenAi":
		s.SupportsOpenAi = val.(bool)
	case "supportsAnthropic":
		s.SupportsAnthropic = val.(bool)
	case "supportsResponses":
		s.SupportsResponses = val.(bool)
	case "clientEmulation":
		s.ClientEmulation = metadata.NormalizeEmulationPreservingCustom(val.(string))
	case "extraHeadersJson":
		v := strings.TrimSpace(val.(string))
		if v == "" {
			s.ExtraHeadersJson = nil
		} else {
			s.ExtraHeadersJson = &v
		}
	}
}

func readModelField(m domain.ModelLibraryItem, key string) any {
	switch key {
	case "overrideReasoningEffort":
		return m.OverrideReasoningEffort
	case "clientEmulation":
		return metadata.NormalizeEmulationPreservingCustom(m.ClientEmulation)
	case "extraHeadersJson":
		return derefStr(m.ExtraHeadersJson)
	}
	return nil
}

func writeModelField(m *domain.ModelLibraryItem, key string, val any) {
	switch key {
	case "overrideReasoningEffort":
		m.OverrideReasoningEffort = val.(string)
	case "clientEmulation":
		m.ClientEmulation = metadata.NormalizeEmulationPreservingCustom(val.(string))
	case "extraHeadersJson":
		v := strings.TrimSpace(val.(string))
		if v == "" {
			m.ExtraHeadersJson = nil
		} else {
			m.ExtraHeadersJson = &v
		}
	}
}

func readMappingField(mp domain.SiteModelMapping, key string) any {
	switch key {
	case "maxConcurrency":
		return mp.MaxConcurrency
	case "overrideReasoningEffort":
		return derefStr(mp.OverrideReasoningEffort)
	case "clientEmulation":
		return metadata.NormalizeEmulationPreservingCustom(mp.ClientEmulation)
	case "extraHeadersJson":
		return derefStr(mp.ExtraHeadersJson)
	}
	return nil
}

func writeMappingField(mp *domain.SiteModelMapping, key string, val any) {
	switch key {
	case "maxConcurrency":
		mp.MaxConcurrency = val.(int)
	case "overrideReasoningEffort":
		v := strings.TrimSpace(val.(string))
		if v == "" {
			mp.OverrideReasoningEffort = nil
		} else {
			mp.OverrideReasoningEffort = &v
		}
	case "clientEmulation":
		mp.ClientEmulation = metadata.NormalizeEmulationPreservingCustom(val.(string))
	case "extraHeadersJson":
		v := strings.TrimSpace(val.(string))
		if v == "" {
			mp.ExtraHeadersJson = nil
		} else {
			mp.ExtraHeadersJson = &v
		}
	}
}

// ---- HTTP 处理器：一键应用、查看快照、一键回退 ----

func (a *AdminAPI) listAiConfigSnapshots(w http.ResponseWriter, r *http.Request) {
	if !a.aiAdvisorEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.snapshots == nil {
		writeJSON(w, http.StatusOK, domain.OK[any]([]ConfigPatchSnapshot{}))
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](a.snapshots.List()))
}

type validatedApplyItem struct {
	Spec     fieldSpec
	TargetID string
	Value    any
}

func (a *AdminAPI) applyAiConfigProposals(w http.ResponseWriter, r *http.Request) {
	if !a.aiAdvisorEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.d.Writer == nil || a.d.Reader == nil {
		writeJSON(w, http.StatusServiceUnavailable, domain.Failure("配置写入存储不可用", domain.ErrInternal))
		return
	}

	var req ApplyConfigProposalsRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 2*1024*1024)).Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请求体格式错误", domain.ErrInvalidBody))
		return
	}
	if len(req.Items) == 0 {
		writeJSON(w, http.StatusBadRequest, domain.Failure("请至少勾选一条配置建议", domain.ErrValidation))
		return
	}
	if len(req.Items) > maxApplyProposals {
		writeJSON(w, http.StatusBadRequest, domain.Failure("单次最多同时替换 50 项配置", domain.ErrValidation))
		return
	}

	// 1. 事务前先做全量白名单与合法性预校验
	validated := make([]validatedApplyItem, 0, len(req.Items))
	seen := map[string]struct{}{}
	for _, it := range req.Items {
		scope := strings.ToLower(strings.TrimSpace(it.TargetScope))
		key := strings.TrimSpace(it.FieldKey)
		if scope == scopeCompatibilityRules && key == "" {
			key = "rules"
		}
		spec, ok := lookupFieldSpec(scope, key)
		if !ok {
			writeJSON(w, http.StatusBadRequest, domain.Failure(fmt.Sprintf("不支持修改的配置项: %s.%s", scope, key), domain.ErrValidation))
			return
		}
		targetID := strings.TrimSpace(it.TargetID)
		if scope == scopeSystemSettings {
			targetID = defaultSystemSettingsKey
		} else if targetID == "" {
			writeJSON(w, http.StatusBadRequest, domain.Failure(fmt.Sprintf("配置项 %s.%s 缺少目标 targetId", scope, key), domain.ErrValidation))
			return
		}
		val, err := validateAndNormalizeFieldValue(spec, it.ProposedValue)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, domain.Failure(err.Error(), domain.ErrValidation))
			return
		}
		dedup := strings.ToLower(scope + "|" + targetID + "|" + spec.Key)
		if _, dup := seen[dedup]; dup {
			continue
		}
		seen[dedup] = struct{}{}
		validated = append(validated, validatedApplyItem{Spec: spec, TargetID: targetID, Value: val})
	}

	ctx := r.Context()
	tx, err := a.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var (
		changes         []ConfigSnapshotChange
		circuitUpdated  bool
		latestCircuitTh int
		latestCircuitRm int
		touchedDomains  = map[string]struct{}{}
	)

	// 2. 分组在单个写事务中精确局部更新，记录修改前原值
	var sysItems []validatedApplyItem
	siteGroups := map[string][]validatedApplyItem{}
	modelGroups := map[string][]validatedApplyItem{}
	mappingGroups := map[string][]validatedApplyItem{}
	compatItems := []validatedApplyItem{}

	for _, vi := range validated {
		switch vi.Spec.Scope {
		case scopeSystemSettings:
			sysItems = append(sysItems, vi)
		case scopeSite:
			k := strings.ToLower(vi.TargetID)
			siteGroups[k] = append(siteGroups[k], vi)
		case scopeModel:
			k := strings.ToLower(vi.TargetID)
			modelGroups[k] = append(modelGroups[k], vi)
		case scopeModelMapping:
			k := strings.ToLower(vi.TargetID)
			mappingGroups[k] = append(mappingGroups[k], vi)
		case scopeCompatibilityRules:
			compatItems = append(compatItems, vi)
		}
	}

	if len(sysItems) > 0 {
		var rt domain.SystemRuntimeSettings
		found, qerr := storage.QueryFirst(ctx, tx, &rt, `Id = 1`)
		if qerr != nil {
			writeJSON(w, http.StatusInternalServerError, domain.Failure(qerr.Error(), domain.ErrInternal))
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, domain.Failure("系统运行配置行不存在", domain.ErrNotFound))
			return
		}
		rt.NormalizeDefaults()
		sysChanged := false
		for _, vi := range sysItems {
			before := readSystemSettingField(&rt, vi.Spec.Key)
			if valuesEqualForField(vi.Spec, before, vi.Value) {
				continue
			}
			writeSystemSettingField(&rt, vi.Spec.Key, vi.Value)
			sysChanged = true
			if vi.Spec.Key == "circuitBreakerFailureThreshold" || vi.Spec.Key == "circuitBreakerRecoveryMinutes" {
				circuitUpdated = true
			}
			changes = append(changes, ConfigSnapshotChange{
				TargetScope: scopeSystemSettings,
				TargetID:    defaultSystemSettingsKey,
				TargetName:  "全局代理设置",
				FieldKey:    vi.Spec.Key,
				FieldLabel:  vi.Spec.Label,
				BeforeValue: before,
				AfterValue:  vi.Value,
			})
		}
		if sysChanged {
			if err := storage.Update(ctx, tx, &rt, `Id = 1`); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			latestCircuitTh = rt.CircuitBreakerFailureThreshold
			latestCircuitRm = rt.CircuitBreakerRecoveryMinutes
			touchedDomains["settings"] = struct{}{}
		}
	}

	for _, group := range siteGroups {
		var s domain.Site
		found, qerr := storage.QueryFirst(ctx, tx, &s, `LOWER(Id) = LOWER(?)`, group[0].TargetID)
		if qerr != nil {
			writeJSON(w, http.StatusInternalServerError, domain.Failure(qerr.Error(), domain.ErrInternal))
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, domain.Failure("目标站点不存在: "+group[0].TargetID, domain.ErrNotFound))
			return
		}
		if isManagedSite(s) {
			writeJSON(w, http.StatusBadRequest, domain.Failure("OAuth 托管站点禁止修改站点级配置: "+s.Name, "managed_site_protected"))
			return
		}
		siteChanged := false
		for _, vi := range group {
			before := readSiteField(s, vi.Spec.Key)
			if valuesEqualForField(vi.Spec, before, vi.Value) {
				continue
			}
			writeSiteField(&s, vi.Spec.Key, vi.Value)
			siteChanged = true
			changes = append(changes, ConfigSnapshotChange{
				TargetScope: scopeSite,
				TargetID:    s.Id,
				TargetName:  "站点: " + s.Name,
				FieldKey:    vi.Spec.Key,
				FieldLabel:  vi.Spec.Label,
				BeforeValue: before,
				AfterValue:  vi.Value,
			})
		}
		if siteChanged {
			if err := storage.Update(ctx, tx, &s, `LOWER(Id) = LOWER(?)`, s.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			touchedDomains["sites"] = struct{}{}
		}
	}

	for _, group := range modelGroups {
		var m domain.ModelLibraryItem
		found, qerr := storage.QueryFirst(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, group[0].TargetID)
		if qerr != nil {
			writeJSON(w, http.StatusInternalServerError, domain.Failure(qerr.Error(), domain.ErrInternal))
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, domain.Failure("目标模型不存在: "+group[0].TargetID, domain.ErrNotFound))
			return
		}
		modelChanged := false
		for _, vi := range group {
			before := readModelField(m, vi.Spec.Key)
			if valuesEqualForField(vi.Spec, before, vi.Value) {
				continue
			}
			writeModelField(&m, vi.Spec.Key, vi.Value)
			modelChanged = true
			changes = append(changes, ConfigSnapshotChange{
				TargetScope: scopeModel,
				TargetID:    m.Id,
				TargetName:  "模型: " + m.ModelName,
				FieldKey:    vi.Spec.Key,
				FieldLabel:  vi.Spec.Label,
				BeforeValue: before,
				AfterValue:  vi.Value,
			})
		}
		if modelChanged {
			if err := storage.Update(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			touchedDomains["models"] = struct{}{}
		}
	}

	for _, group := range mappingGroups {
		var mp domain.SiteModelMapping
		found, qerr := storage.QueryFirst(ctx, tx, &mp, `LOWER(Id) = LOWER(?)`, group[0].TargetID)
		if qerr != nil {
			writeJSON(w, http.StatusInternalServerError, domain.Failure(qerr.Error(), domain.ErrInternal))
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, domain.Failure("目标站点模型映射不存在: "+group[0].TargetID, domain.ErrNotFound))
			return
		}
		siteLabel := mp.SiteId
		var s domain.Site
		if sf, _ := storage.QueryFirst(ctx, tx, &s, `LOWER(Id) = LOWER(?)`, mp.SiteId); sf {
			siteLabel = s.Name
		}
		mpChanged := false
		for _, vi := range group {
			before := readMappingField(mp, vi.Spec.Key)
			if valuesEqualForField(vi.Spec, before, vi.Value) {
				continue
			}
			writeMappingField(&mp, vi.Spec.Key, vi.Value)
			mpChanged = true
			changes = append(changes, ConfigSnapshotChange{
				TargetScope: scopeModelMapping,
				TargetID:    mp.Id,
				TargetName:  fmt.Sprintf("映射: %s / %s", siteLabel, mp.RemoteModelName),
				FieldKey:    vi.Spec.Key,
				FieldLabel:  vi.Spec.Label,
				BeforeValue: before,
				AfterValue:  vi.Value,
			})
		}
		if mpChanged {
			if err := storage.Update(ctx, tx, &mp, `LOWER(Id) = LOWER(?)`, mp.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			touchedDomains["models"] = struct{}{}
		}
	}

	for _, vi := range compatItems {
		var m domain.ModelLibraryItem
		found, qerr := storage.QueryFirst(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, vi.TargetID)
		if qerr != nil {
			writeJSON(w, http.StatusInternalServerError, domain.Failure(qerr.Error(), domain.ErrInternal))
			return
		}
		if !found {
			writeJSON(w, http.StatusNotFound, domain.Failure("目标模型不存在: "+vi.TargetID, domain.ErrNotFound))
			return
		}
		var beforeProfileID *string
		beforeRules := []TrialRule{}
		if m.CompatibilityProfileId != nil && strings.TrimSpace(*m.CompatibilityProfileId) != "" {
			pid := strings.TrimSpace(*m.CompatibilityProfileId)
			beforeProfileID = &pid
			var pf domain.CompatibilityProfile
			if pfFound, _ := storage.QueryFirst(ctx, tx, &pf, `LOWER(Id) = LOWER(?)`, pid); pfFound {
				beforeRules = parseTrialRulesJSON(pf.RulesJson)
			}
		}
		afterRules := parseTrialRulesFromAny(vi.Value)
		if valuesEqualForField(compatRulesFieldSpec, beforeRules, afterRules) {
			continue
		}

		var createdProfileID *string
		if len(afterRules) == 0 {
			m.CompatibilityProfileId = nil
		} else {
			rulesJSONBytes, _ := json.Marshal(afterRules)
			newID := uuid.NewString()
			nowDb := domain.NowDbTime()
			pf := domain.CompatibilityProfile{
				Id:          newID,
				Name:        fmt.Sprintf("AI优化-%s-%s", m.ModelName, time.Now().Format("0102-150405")),
				Description: "由 AI 诊断配置优化自动生成并绑定（支持一键回退）",
				RulesJson:   string(rulesJSONBytes),
				IsEnabled:   true,
				CreatedAt:   nowDb,
				UpdatedAt:   nowDb,
			}
			if err := storage.Insert(ctx, tx, &pf); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			createdProfileID = &newID
			m.CompatibilityProfileId = &newID
		}
		if err := storage.Update(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
			writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
			return
		}
		changes = append(changes, ConfigSnapshotChange{
			TargetScope:      scopeCompatibilityRules,
			TargetID:         m.Id,
			TargetName:       "模型: " + m.ModelName,
			FieldKey:         compatRulesFieldSpec.Key,
			FieldLabel:       compatRulesFieldSpec.Label,
			BeforeValue:      beforeRules,
			AfterValue:       afterRules,
			BeforeProfileID:  beforeProfileID,
			CreatedProfileID: createdProfileID,
		})
		touchedDomains["models"] = struct{}{}
	}

	if len(changes) == 0 {
		writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
			"appliedCount": 0,
			"snapshot":     nil,
		}, "所选配置均与当前值一致，无需重复写入"))
		return
	}

	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	committed = true

	summary := strings.TrimSpace(req.SourceSummary)
	if summary == "" {
		summary = fmt.Sprintf("AI 诊断一键替换 %d 项配置", len(changes))
	}
	snap := ConfigPatchSnapshot{
		SnapshotID: uuid.NewString(),
		CreatedAt:  time.Now().UTC(),
		Summary:    summary,
		Changes:    changes,
	}
	if a.snapshots != nil {
		a.snapshots.Add(snap)
	}
	a.notifyConfigChanged(circuitUpdated, latestCircuitRm, latestCircuitTh, touchedDomains)

	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"appliedCount": len(changes),
		"snapshot":     snap,
	}, fmt.Sprintf("已成功替换 %d 项配置并热生效", len(changes))))
}

func (a *AdminAPI) revertAiConfigSnapshot(w http.ResponseWriter, r *http.Request) {
	if !a.aiAdvisorEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.d.Writer == nil || a.snapshots == nil {
		writeJSON(w, http.StatusServiceUnavailable, domain.Failure("配置快照回退服务不可用", domain.ErrInternal))
		return
	}
	snapID := strings.TrimSpace(chi.URLParam(r, "snapshotId"))
	snap, found := a.snapshots.Get(snapID)
	if !found {
		writeJSON(w, http.StatusNotFound, domain.Failure("未找到指定的配置快照", domain.ErrNotFound))
		return
	}
	if snap.RevertedAt != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("该配置快照已回退过，不能重复回退", "snapshot_already_reverted"))
		return
	}

	ctx := r.Context()
	tx, err := a.d.Writer.BeginTx(ctx, nil)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()

	var (
		circuitUpdated  bool
		latestCircuitTh int
		latestCircuitRm int
		touchedDomains  = map[string]struct{}{}
	)

	var sysChanges []ConfigSnapshotChange
	siteGroups := map[string][]ConfigSnapshotChange{}
	modelGroups := map[string][]ConfigSnapshotChange{}
	mappingGroups := map[string][]ConfigSnapshotChange{}
	var compatChanges []ConfigSnapshotChange

	for _, ch := range snap.Changes {
		switch ch.TargetScope {
		case scopeSystemSettings:
			sysChanges = append(sysChanges, ch)
		case scopeSite:
			k := strings.ToLower(ch.TargetID)
			siteGroups[k] = append(siteGroups[k], ch)
		case scopeModel:
			k := strings.ToLower(ch.TargetID)
			modelGroups[k] = append(modelGroups[k], ch)
		case scopeModelMapping:
			k := strings.ToLower(ch.TargetID)
			mappingGroups[k] = append(mappingGroups[k], ch)
		case scopeCompatibilityRules:
			compatChanges = append(compatChanges, ch)
		}
	}

	if len(sysChanges) > 0 {
		var rt domain.SystemRuntimeSettings
		if okRow, qerr := storage.QueryFirst(ctx, tx, &rt, `Id = 1`); qerr == nil && okRow {
			rt.NormalizeDefaults()
			for _, ch := range sysChanges {
				spec, ok := lookupFieldSpec(scopeSystemSettings, ch.FieldKey)
				if !ok {
					continue
				}
				val, verr := validateAndNormalizeFieldValue(spec, ch.BeforeValue)
				if verr != nil {
					continue
				}
				writeSystemSettingField(&rt, spec.Key, val)
				if spec.Key == "circuitBreakerFailureThreshold" || spec.Key == "circuitBreakerRecoveryMinutes" {
					circuitUpdated = true
				}
			}
			if err := storage.Update(ctx, tx, &rt, `Id = 1`); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			latestCircuitTh = rt.CircuitBreakerFailureThreshold
			latestCircuitRm = rt.CircuitBreakerRecoveryMinutes
			touchedDomains["settings"] = struct{}{}
		}
	}

	for _, group := range siteGroups {
		var s domain.Site
		if okRow, qerr := storage.QueryFirst(ctx, tx, &s, `LOWER(Id) = LOWER(?)`, group[0].TargetID); qerr == nil && okRow && !isManagedSite(s) {
			for _, ch := range group {
				spec, ok := lookupFieldSpec(scopeSite, ch.FieldKey)
				if !ok {
					continue
				}
				val, verr := validateAndNormalizeFieldValue(spec, ch.BeforeValue)
				if verr != nil {
					continue
				}
				writeSiteField(&s, spec.Key, val)
			}
			if err := storage.Update(ctx, tx, &s, `LOWER(Id) = LOWER(?)`, s.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			touchedDomains["sites"] = struct{}{}
		}
	}

	for _, group := range modelGroups {
		var m domain.ModelLibraryItem
		if okRow, qerr := storage.QueryFirst(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, group[0].TargetID); qerr == nil && okRow {
			for _, ch := range group {
				spec, ok := lookupFieldSpec(scopeModel, ch.FieldKey)
				if !ok {
					continue
				}
				val, verr := validateAndNormalizeFieldValue(spec, ch.BeforeValue)
				if verr != nil {
					continue
				}
				writeModelField(&m, spec.Key, val)
			}
			if err := storage.Update(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			touchedDomains["models"] = struct{}{}
		}
	}

	for _, group := range mappingGroups {
		var mp domain.SiteModelMapping
		if okRow, qerr := storage.QueryFirst(ctx, tx, &mp, `LOWER(Id) = LOWER(?)`, group[0].TargetID); qerr == nil && okRow {
			for _, ch := range group {
				spec, ok := lookupFieldSpec(scopeModelMapping, ch.FieldKey)
				if !ok {
					continue
				}
				val, verr := validateAndNormalizeFieldValue(spec, ch.BeforeValue)
				if verr != nil {
					continue
				}
				writeMappingField(&mp, spec.Key, val)
			}
			if err := storage.Update(ctx, tx, &mp, `LOWER(Id) = LOWER(?)`, mp.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			touchedDomains["models"] = struct{}{}
		}
	}

	for _, ch := range compatChanges {
		var m domain.ModelLibraryItem
		if okRow, qerr := storage.QueryFirst(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, ch.TargetID); qerr == nil && okRow {
			if ch.BeforeProfileID != nil && strings.TrimSpace(*ch.BeforeProfileID) != "" {
				pid := strings.TrimSpace(*ch.BeforeProfileID)
				m.CompatibilityProfileId = &pid
			} else {
				m.CompatibilityProfileId = nil
			}
			if err := storage.Update(ctx, tx, &m, `LOWER(Id) = LOWER(?)`, m.Id); err != nil {
				writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
				return
			}
			// 若本次新建的专属规则集已无任何模型引用，自动清理
			if ch.CreatedProfileID != nil && strings.TrimSpace(*ch.CreatedProfileID) != "" {
				cid := strings.TrimSpace(*ch.CreatedProfileID)
				var refCount int
				if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ModelLibraryItems WHERE LOWER(CompatibilityProfileId) = LOWER(?)`, cid).Scan(&refCount); err == nil && refCount == 0 {
					_, _ = storage.Delete(ctx, tx, &domain.CompatibilityProfile{}, `LOWER(Id) = LOWER(?)`, cid)
				}
			}
			touchedDomains["models"] = struct{}{}
		}
	}

	if err := tx.Commit(); err != nil {
		writeJSON(w, http.StatusInternalServerError, domain.Failure(err.Error(), domain.ErrInternal))
		return
	}
	committed = true

	updatedSnap, _ := a.snapshots.MarkReverted(snap.SnapshotID, time.Now().UTC())
	a.notifyConfigChanged(circuitUpdated, latestCircuitRm, latestCircuitTh, touchedDomains)

	writeJSON(w, http.StatusOK, domain.OK[any](map[string]any{
		"snapshot": updatedSnap,
	}, "已成功回退到替换前配置并热生效"))
}

func (a *AdminAPI) notifyConfigChanged(circuitUpdated bool, recoveryMinutes, failureThreshold int, domainsMap map[string]struct{}) {
	if circuitUpdated && a.d.UpdateCircuitOptions != nil {
		a.d.UpdateCircuitOptions(time.Duration(recoveryMinutes)*time.Minute, failureThreshold)
	}
	if a.d.Metadata != nil {
		a.d.Metadata.Invalidate()
	}
	if a.d.Bus != nil {
		domains := make([]string, 0, len(domainsMap))
		for d := range domainsMap {
			domains = append(domains, d)
		}
		if len(domains) == 0 {
			domains = []string{"settings"}
		}
		sort.Strings(domains)
		a.d.Bus.Publish("metadata.changed", pluginsdk.MetadataChangedEvent{Domains: domains})
	}
}

// ---- 辅助类型转换 ----

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func strFromMap(m map[string]any, key string) string {
	if v, ok := m[key].(string); ok {
		return v
	}
	return ""
}

func stringSliceFromAny(v any) []string {
	switch arr := v.(type) {
	case []string:
		out := make([]string, 0, len(arr))
		for _, s := range arr {
			if t := strings.TrimSpace(s); t != "" {
				out = append(out, t)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(arr))
		for _, item := range arr {
			if s, ok := item.(string); ok {
				if t := strings.TrimSpace(s); t != "" {
					out = append(out, t)
				}
			}
		}
		return out
	case string:
		if t := strings.TrimSpace(arr); t != "" {
			return []string{t}
		}
	}
	return nil
}

func toIntLoose(raw any) (int, bool) {
	switch v := raw.(type) {
	case int:
		return v, true
	case int64:
		return int(v), true
	case float64:
		return int(v), true
	case json.Number:
		if n, err := v.Int64(); err == nil {
			return int(n), true
		}
	case string:
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n, true
		}
	}
	return 0, false
}

func toBoolLoose(raw any) (bool, bool) {
	switch v := raw.(type) {
	case bool:
		return v, true
	case string:
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "true", "1", "yes", "on":
			return true, true
		case "false", "0", "no", "off":
			return false, true
		}
	case float64:
		if v == 1 {
			return true, true
		}
		if v == 0 {
			return false, true
		}
	case int:
		if v == 1 {
			return true, true
		}
		if v == 0 {
			return false, true
		}
	}
	return false, false
}
