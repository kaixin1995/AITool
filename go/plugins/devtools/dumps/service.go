// Package dumps 实现失败抓包自动转储、10 分钟受控成功采样与按日配额清理插件（G9.2 devtools.dumps）。
package dumps

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	AdminPrefix         = "/api/admin/developer/invocations"
	PluginID            = "aitool.devtools.dumps"
	maxSamplesPerDayDir = 20
	maxRecentInMemory   = 60
	maxSamplingMinutes  = 10
	hookDumpsCtxKey     = "devtools.dumps.ctx"
)

// DiagnosticConfigDto 动态限制配置（1~50MB 正文、1~20MB 单轮、1~30天、10~500失败/日）。
type DiagnosticConfigDto struct {
	MaxBodyLengthMb    int `json:"maxBodyLengthMb"`
	MaxRoundResponseMb int `json:"maxRoundResponseMb"`
	RetentionDays      int `json:"retentionDays"`
	MaxFailuresPerDay  int `json:"maxFailuresPerDay"`
}

// DiagnosticSamplingStatus 成功对比采样状态（最长 10 分钟自动到期关闭）。
type DiagnosticSamplingStatus struct {
	Enabled            bool       `json:"enabled"`
	RemainingSeconds   int        `json:"remainingSeconds"`
	ExpiresAtUtc       *time.Time `json:"expiresAtUtc"`
	MaxDurationMinutes int        `json:"maxDurationMinutes"`
}

// DiagnosticDumpItem 转储条目元数据（对齐 .NET ProxyDiagnosticDumpItem）。
type DiagnosticDumpItem struct {
	FileName            string    `json:"fileName"`
	FilePath            string    `json:"filePath"`
	Category            string    `json:"category"` // failure | sample | unknown_item
	Timestamp           time.Time `json:"timestamp"`
	RouteName           string    `json:"routeName"`
	SiteName            string    `json:"siteName"`
	RequestModel        string    `json:"requestModel"`
	AttemptedModel      string    `json:"attemptedModel"`
	ClientProtocol      string    `json:"clientProtocol"`
	UpstreamProtocol    string    `json:"upstreamProtocol"`
	ForwardingMode      string    `json:"forwardingMode"`
	ForwardingModeLabel string    `json:"forwardingModeLabel,omitempty"`
	StatusCode          *int      `json:"statusCode"`
	Success             bool      `json:"success"`
	TotalDurationMs     int64     `json:"totalDurationMs"`
	ErrorSummary        string    `json:"errorSummary"`
	FileSizeBytes       int64     `json:"fileSizeBytes"`
}

// FormatForwardingMode 空值表示尚未决定转发方式（如网关校验拒绝），不得误标为兼容转换。
func FormatForwardingMode(forwardingMode string) string {
	switch strings.ToLower(strings.TrimSpace(forwardingMode)) {
	case "direct":
		return "直接透传 (direct)"
	case "bridge":
		return "兼容转换 (bridge)"
	default:
		return "未转发 (not forwarded)"
	}
}

// DiagnosticRecordInput 一次请求落盘所需诊断上下文。
type DiagnosticRecordInput struct {
	RequestID        string
	ClientProtocol   string
	UpstreamProtocol string
	RequestSource    string
	ClientIP         string
	UserAgent        string
	RequestPath      string
	RouteName        string
	SiteName         string
	TargetBaseURL    string
	RequestModel     string
	AttemptedModel   string
	ForwardingMode   string
	ClientHeaders    map[string]string
	RawRequestBody   string
	PreparedBody     string
	Success          bool
	StreamInterrupt  bool
	StatusCode       int
	ErrorMessage     string
	ResponseBody     string
	TotalDurationMs  int64
}

// Service 转储落盘与生命周期清理服务。
type Service struct {
	mu               sync.Mutex
	logsDir          string
	metadata         *metadata.Cache
	logger           *slog.Logger
	maxBodyLengthMb  int
	maxRoundRespMb   int
	retentionDays    int
	maxFailuresDay   int
	samplingExpires  *time.Time
	lastPruneAt      time.Time
	sampleSeqByRoute map[string]int
	recent           []DiagnosticDumpItem
	Now              func() time.Time
}

func NewService(logsDir string, meta *metadata.Cache, logger *slog.Logger) *Service {
	if strings.TrimSpace(logsDir) == "" {
		logsDir = "logs"
	}
	if logger == nil {
		logger = slog.Default()
	}
	return &Service{
		logsDir:          logsDir,
		metadata:         meta,
		logger:           logger,
		maxBodyLengthMb:  1,
		maxRoundRespMb:   1,
		retentionDays:    3,
		maxFailuresDay:   50,
		sampleSeqByRoute: make(map[string]int),
	}
}

func (s *Service) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) GetConfig() DiagnosticConfigDto {
	s.mu.Lock()
	defer s.mu.Unlock()
	return DiagnosticConfigDto{
		MaxBodyLengthMb:    s.maxBodyLengthMb,
		MaxRoundResponseMb: s.maxRoundRespMb,
		RetentionDays:      s.retentionDays,
		MaxFailuresPerDay:  s.maxFailuresDay,
	}
}

func (s *Service) UpdateConfig(in DiagnosticConfigDto) DiagnosticConfigDto {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxBodyLengthMb = clampInt(in.MaxBodyLengthMb, 1, 50)
	s.maxRoundRespMb = clampInt(in.MaxRoundResponseMb, 1, 20)
	s.retentionDays = clampInt(in.RetentionDays, 1, 30)
	s.maxFailuresDay = clampInt(in.MaxFailuresPerDay, 10, 500)
	return DiagnosticConfigDto{
		MaxBodyLengthMb:    s.maxBodyLengthMb,
		MaxRoundResponseMb: s.maxRoundRespMb,
		RetentionDays:      s.retentionDays,
		MaxFailuresPerDay:  s.maxFailuresDay,
	}
}

func (s *Service) MaxBodyLengthBytes() int    { return s.GetConfig().MaxBodyLengthMb * 1024 * 1024 }
func (s *Service) MaxRoundResponseBytes() int { return s.GetConfig().MaxRoundResponseMb * 1024 * 1024 }

func (s *Service) GetSamplingStatus() DiagnosticSamplingStatus {
	now := s.nowUTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.samplingExpires == nil || !now.Before(*s.samplingExpires) {
		s.samplingExpires = nil
		return DiagnosticSamplingStatus{Enabled: false, MaxDurationMinutes: maxSamplingMinutes}
	}
	rem := int(s.samplingExpires.Sub(now).Seconds() + 0.999)
	if rem < 0 {
		rem = 0
	}
	exp := *s.samplingExpires
	return DiagnosticSamplingStatus{
		Enabled:            true,
		RemainingSeconds:   rem,
		ExpiresAtUtc:       &exp,
		MaxDurationMinutes: maxSamplingMinutes,
	}
}

func (s *Service) EnableSampling(durationMinutes int) DiagnosticSamplingStatus {
	clamped := clampInt(durationMinutes, 1, maxSamplingMinutes)
	exp := s.nowUTC().Add(time.Duration(clamped) * time.Minute)
	s.mu.Lock()
	s.samplingExpires = &exp
	s.sampleSeqByRoute = make(map[string]int)
	s.mu.Unlock()
	return s.GetSamplingStatus()
}

func (s *Service) DisableSampling() DiagnosticSamplingStatus {
	s.mu.Lock()
	s.samplingExpires = nil
	s.sampleSeqByRoute = make(map[string]int)
	s.mu.Unlock()
	return s.GetSamplingStatus()
}

func (s *Service) isDumpEnabled(ctx context.Context) bool {
	if s.metadata == nil {
		return true
	}
	rt, err := s.metadata.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return false
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperFailureDumpEnabled
}

// Record 根据成功/失败态和采样窗口将诊断报文落盘。
func (s *Service) Record(in DiagnosticRecordInput) {
	now := s.nowUTC()
	s.maybePeriodicPrune(now)
	if !s.isDumpEnabled(context.Background()) {
		return
	}

	isFail := !in.Success || in.StreamInterrupt || in.StatusCode >= 400
	if !isFail {
		st := s.GetSamplingStatus()
		if !st.Enabled {
			return
		}
		s.mu.Lock()
		routeKey := strings.ToLower(in.RouteName + "|" + in.SiteName + "|" + in.AttemptedModel)
		s.sampleSeqByRoute[routeKey]++
		cnt := s.sampleSeqByRoute[routeKey]
		s.mu.Unlock()
		if cnt > maxSamplesPerDayDir {
			return
		}
	}

	category := "sample"
	subDir := "samples"
	limitPerDay := maxSamplesPerDayDir
	if isFail {
		category = "failure"
		subDir = "failures"
		limitPerDay = s.GetConfig().MaxFailuresPerDay
	}
	s.writeDump(now, category, subDir, "", limitPerDay, in)
}

// RecordUnknownItemAllowed 记录 Responses 未知条目家族放行遥测（策略=warn），写入 unknown-items/ 供下一版补白名单。
// 复用失败转储的开关门控与按日限额策略；绝不记录错误类使用日志。
func (s *Service) RecordUnknownItemAllowed(in DiagnosticRecordInput) {
	now := s.nowUTC()
	s.maybePeriodicPrune(now)
	if !s.isDumpEnabled(context.Background()) {
		return
	}
	in.Success = true
	if in.StatusCode == 0 {
		in.StatusCode = http.StatusOK
	}
	s.writeDump(now, "unknown_item", "unknown-items", "unknown_item_allowed", s.GetConfig().MaxFailuresPerDay, in)
}

func (s *Service) writeDump(now time.Time, category, subDir, dumpType string, limitPerDay int, in DiagnosticRecordInput) {
	dayDir := now.Local().Format("2006-01-02")
	targetDir := filepath.Join(s.logsDir, dayDir, subDir)
	if err := os.MkdirAll(targetDir, 0o755); err != nil {
		return
	}

	maxBytes := s.MaxBodyLengthBytes()
	safeHeaders := make(map[string]string, len(in.ClientHeaders))
	for k, v := range in.ClientHeaders {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if isDumpAllowedHeader(k) {
			safeHeaders[k] = v
		} else {
			safeHeaders[k] = "[REDACTED]"
		}
	}

	shortID := strings.ReplaceAll(in.RequestID, "-", "")
	if len(shortID) > 8 {
		shortID = shortID[:8]
	}
	if shortID == "" {
		shortID = fmt.Sprintf("%d", now.UnixNano()%1000000)
	}
	fileName := fmt.Sprintf("%s_%s_%s.json", now.Format("150405"), category, shortID)
	fullPath := filepath.Join(targetDir, fileName)

	modeLabel := FormatForwardingMode(in.ForwardingMode)
	dumpDoc := map[string]any{
		"requestId":           in.RequestID,
		"category":            category,
		"timestamp":           now,
		"routeName":           in.RouteName,
		"siteName":            in.SiteName,
		"targetBaseUrl":       in.TargetBaseURL,
		"requestModel":        in.RequestModel,
		"attemptedModel":      in.AttemptedModel,
		"clientProtocol":      in.ClientProtocol,
		"upstreamProtocol":    in.UpstreamProtocol,
		"forwardingMode":      in.ForwardingMode,
		"forwardingModeLabel": modeLabel,
		"statusCode":          in.StatusCode,
		"success":             in.Success,
		"totalDurationMs":     in.TotalDurationMs,
		"errorMessage":        in.ErrorMessage,
		"clientHeaders":       safeHeaders,
		"rawRequestBody":      truncateBytes(in.RawRequestBody, maxBytes),
		"preparedBody":        truncateBytes(in.PreparedBody, maxBytes),
		"responseBody":        truncateBytes(in.ResponseBody, maxBytes),
	}
	if dumpType != "" {
		dumpDoc["dumpType"] = dumpType
	}
	b, err := json.MarshalIndent(dumpDoc, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(fullPath, b, 0o644); err != nil {
		return
	}
	pruneExcessFiles(targetDir, limitPerDay)

	var scPtr *int
	if in.StatusCode > 0 {
		sc := in.StatusCode
		scPtr = &sc
	}
	errSum := in.ErrorMessage
	if len(errSum) > 200 {
		errSum = errSum[:200]
	}
	item := DiagnosticDumpItem{
		FileName:            fileName,
		FilePath:            fullPath,
		Category:            category,
		Timestamp:           now,
		RouteName:           in.RouteName,
		SiteName:            in.SiteName,
		RequestModel:        in.RequestModel,
		AttemptedModel:      in.AttemptedModel,
		ClientProtocol:      in.ClientProtocol,
		UpstreamProtocol:    in.UpstreamProtocol,
		ForwardingMode:      in.ForwardingMode,
		ForwardingModeLabel: modeLabel,
		StatusCode:          scPtr,
		Success:             in.Success,
		TotalDurationMs:     in.TotalDurationMs,
		ErrorSummary:        errSum,
		FileSizeBytes:       int64(len(b)),
	}

	s.mu.Lock()
	s.recent = append([]DiagnosticDumpItem{item}, s.recent...)
	if len(s.recent) > maxRecentInMemory {
		s.recent = s.recent[:maxRecentInMemory]
	}
	s.mu.Unlock()
}

func (s *Service) ListRecentDumps(limit int) []DiagnosticDumpItem {
	if limit <= 0 {
		limit = 50
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.recent) == 0 {
		return []DiagnosticDumpItem{}
	}
	n := limit
	if n > len(s.recent) {
		n = len(s.recent)
	}
	out := make([]DiagnosticDumpItem, n)
	copy(out, s.recent[:n])
	return out
}

// ReadDumpContent 读取指定转储文件（防路径穿越、通配符与绝对路径注入）。
func (s *Service) ReadDumpContent(fileName string) (string, bool) {
	if strings.TrimSpace(fileName) == "" ||
		strings.ContainsAny(fileName, `/\:*?"<>|`) ||
		strings.Contains(fileName, "..") ||
		filepath.Base(fileName) != fileName {
		return "", false
	}
	if _, err := os.Stat(s.logsDir); err != nil {
		return "", false
	}
	var found string
	_ = filepath.WalkDir(s.logsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() {
			return nil
		}
		if d.Name() == fileName {
			found = path
			return filepath.SkipAll
		}
		return nil
	})
	if found == "" {
		return "", false
	}
	b, err := os.ReadFile(found)
	if err != nil {
		return "", false
	}
	return string(b), true
}

func (s *Service) maybePeriodicPrune(now time.Time) {
	s.mu.Lock()
	due := now.Sub(s.lastPruneAt) >= time.Hour
	if due {
		s.lastPruneAt = now
	}
	s.mu.Unlock()
	if due {
		days := s.GetConfig().RetentionDays
		s.PruneOldDumps(&days)
	}
}

func (s *Service) PruneOldDumps(retentionDays *int) int {
	days := s.GetConfig().RetentionDays
	if retentionDays != nil {
		days = clampInt(*retentionDays, 1, 30)
	}
	cutoff := s.nowUTC().Local().AddDate(0, 0, -days)
	cutoffDay := time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.Local)
	entries, err := os.ReadDir(s.logsDir)
	if err != nil {
		return 0
	}
	deleted := 0
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		dt, perr := time.ParseInLocation("2006-01-02", ent.Name(), time.Local)
		if perr != nil {
			continue
		}
		dayPath := filepath.Join(s.logsDir, ent.Name())
		if dt.Before(cutoffDay) {
			for _, sub := range []string{"failures", "samples", "unknown-items"} {
				sp := filepath.Join(dayPath, sub)
				if files, err := filepath.Glob(filepath.Join(sp, "*.json")); err == nil {
					deleted += len(files)
				}
				_ = os.RemoveAll(sp)
			}
			if rem, err := os.ReadDir(dayPath); err == nil && len(rem) == 0 {
				_ = os.Remove(dayPath)
			}
		} else {
			deleted += pruneExcessFiles(filepath.Join(dayPath, "failures"), s.GetConfig().MaxFailuresPerDay)
			deleted += pruneExcessFiles(filepath.Join(dayPath, "samples"), maxSamplesPerDayDir)
			deleted += pruneExcessFiles(filepath.Join(dayPath, "unknown-items"), s.GetConfig().MaxFailuresPerDay)
		}
	}
	return deleted
}

func (s *Service) ClearAllDumps() int {
	entries, err := os.ReadDir(s.logsDir)
	if err != nil {
		return 0
	}
	deleted := 0
	for _, ent := range entries {
		if !ent.IsDir() {
			continue
		}
		if _, perr := time.ParseInLocation("2006-01-02", ent.Name(), time.Local); perr != nil {
			continue
		}
		dayPath := filepath.Join(s.logsDir, ent.Name())
		for _, sub := range []string{"failures", "samples", "unknown-items"} {
			sp := filepath.Join(dayPath, sub)
			if files, err := filepath.Glob(filepath.Join(sp, "*.json")); err == nil {
				deleted += len(files)
			}
			_ = os.RemoveAll(sp)
		}
		if rem, err := os.ReadDir(dayPath); err == nil && len(rem) == 0 {
			_ = os.Remove(dayPath)
		}
	}
	s.mu.Lock()
	s.recent = nil
	s.mu.Unlock()
	return deleted
}

func pruneExcessFiles(dir string, limit int) int {
	if limit <= 0 {
		return 0
	}
	files, err := filepath.Glob(filepath.Join(dir, "*.json"))
	if err != nil || len(files) <= limit {
		return 0
	}
	type fi struct {
		path string
		mod  time.Time
	}
	list := make([]fi, 0, len(files))
	for _, p := range files {
		if info, err := os.Stat(p); err == nil {
			list = append(list, fi{path: p, mod: info.ModTime()})
		}
	}
	sort.Slice(list, func(i, j int) bool { return list[i].mod.Before(list[j].mod) })
	excess := len(list) - limit
	deleted := 0
	for i := 0; i < excess; i++ {
		if os.Remove(list[i].path) == nil {
			deleted++
		}
	}
	return deleted
}

func truncateBytes(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + fmt.Sprintf("\n... [诊断转储截断：超过 %d 字节上限]", maxBytes)
}

func clampInt(v, minV, maxV int) int {
	if v < minV {
		return minV
	}
	if v > maxV {
		return maxV
	}
	return v
}

// DumpHook 挂入 CompiledPipeline，捕捉失败请求或采样窗口内成功请求。
type DumpHook struct {
	pluginsdk.HookBase
	Svc *Service
}

func (h *DumpHook) Name() string { return PluginID }

func (h *DumpHook) OnRequestReceived(_ context.Context, hc *pluginsdk.HookContext) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if hc == nil || hc.Envelope == nil {
		return pluginsdk.DecisionContinue, nil
	}
	hdrs := map[string]string{}
	for k, vs := range hc.Envelope.Headers {
		if len(vs) > 0 {
			hdrs[k] = strings.Join(vs, ", ")
		}
	}
	reqPath := strings.TrimSpace(hc.Envelope.RequestPath)
	if reqPath == "" {
		reqPath = "/v1"
	}
	hc.Values[hookDumpsCtxKey] = &DiagnosticRecordInput{
		RequestID:      hc.RequestID,
		ClientProtocol: string(hc.Envelope.ClientProtocol),
		RequestSource:  hc.Envelope.Source,
		ClientIP:       hc.Envelope.RemoteAddr,
		UserAgent:      hc.Envelope.Headers.Get("User-Agent"),
		RequestPath:    reqPath,
		RouteName:      hc.Envelope.Model,
		RequestModel:   hc.Envelope.Model,
		ClientHeaders:  hdrs,
		RawRequestBody: string(hc.Envelope.RawBody),
	}
	return pluginsdk.DecisionContinue, nil
}

func (h *DumpHook) BeforeUpstreamSend(_ context.Context, hc *pluginsdk.HookContext, req *pluginsdk.UpstreamSendRequest) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if hc == nil || req == nil {
		return pluginsdk.DecisionContinue, nil
	}
	if rec, ok := hc.Values[hookDumpsCtxKey].(*DiagnosticRecordInput); ok && rec != nil {
		rec.PreparedBody = string(req.Body)
		if v, ok := req.Values["targetSiteName"].(string); ok {
			rec.SiteName = v
		}
		if v, ok := req.Values["targetBaseUrl"].(string); ok {
			rec.TargetBaseURL = v
		}
		if v, ok := req.Values["attemptedModel"].(string); ok {
			rec.AttemptedModel = v
		}
		if v, ok := req.Values["upstreamProtocol"].(string); ok {
			rec.UpstreamProtocol = v
		}
	}
	return pluginsdk.DecisionContinue, nil
}

func (h *DumpHook) OnUpstreamResponseHead(_ context.Context, hc *pluginsdk.HookContext, _ int, _ http.Header) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if hc == nil {
		return pluginsdk.DecisionContinue, nil
	}
	if rec, ok := hc.Values[hookDumpsCtxKey].(*DiagnosticRecordInput); ok && rec != nil {
		if raw, ok := hc.Values["devtools.trace.attempt"].(map[string]any); ok && raw != nil {
			if fm, _ := raw["forwardingMode"].(string); fm != "" {
				rec.ForwardingMode = fm
			}
		}
	}
	return pluginsdk.DecisionContinue, nil
}

func (h *DumpHook) OnRequestFinished(_ context.Context, hc *pluginsdk.HookContext, out *pluginsdk.RequestOutcome) {
	if h.Svc == nil || hc == nil || out == nil {
		return
	}
	rec, ok := hc.Values[hookDumpsCtxKey].(*DiagnosticRecordInput)
	if !ok || rec == nil {
		return
	}
	if body, ok := hc.Values["devtools.final_response_body"].(string); ok && body != "" {
		rec.ResponseBody = body
	}
	rec.Success = out.Success
	rec.StatusCode = out.StatusCode
	rec.ErrorMessage = out.ErrorMessage
	rec.TotalDurationMs = out.DurationMs
	h.Svc.Record(*rec)
}

// AdminAPI 诊断转储管理路由。
type AdminAPI struct {
	svc  *Service
	meta *metadata.Cache
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/diagnostic-sampling", a.getSampling)
	r.Post("/diagnostic-sampling/enable", a.enableSampling)
	r.Post("/diagnostic-sampling/disable", a.disableSampling)
	r.Get("/diagnostic-config", a.getConfig)
	r.Post("/diagnostic-config", a.updateConfig)
	r.Get("/diagnostic-dumps", a.listDumps)
	r.Get("/diagnostic-dumps/{fileName}", a.getDump)
	r.Delete("/diagnostic-dumps", a.clearDumps)
}

func (a *AdminAPI) enabled(ctx context.Context) bool {
	if a.meta == nil {
		return true
	}
	rt, err := a.meta.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return true
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperFailureDumpEnabled
}

func (a *AdminAPI) getSampling(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](a.svc.GetSamplingStatus()))
}

func (a *AdminAPI) enableSampling(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	mins, err := strconv.Atoi(r.URL.Query().Get("durationMinutes"))
	if err != nil || mins <= 0 {
		mins = 10
	}
	st := a.svc.EnableSampling(mins)
	writeJSON(w, http.StatusOK, domain.OK[any](st, fmt.Sprintf("成功请求抓包采样已开启，将在 %d 分钟后自动关闭", mins)))
}

func (a *AdminAPI) disableSampling(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](a.svc.DisableSampling(), "已关闭成功请求抓包采样"))
}

func (a *AdminAPI) getConfig(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](a.svc.GetConfig()))
}

func (a *AdminAPI) updateConfig(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var cfg DiagnosticConfigDto
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&cfg); err != nil {
		writeJSON(w, http.StatusBadRequest, domain.Failure("配置格式无效", "invalid_body"))
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](a.svc.UpdateConfig(cfg), "诊断限制参数已更新并即时生效"))
}

func (a *AdminAPI) listDumps(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit <= 0 {
		limit = 50
	}
	writeJSON(w, http.StatusOK, domain.OK[any](a.svc.ListRecentDumps(limit)))
}

func (a *AdminAPI) getDump(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	fn := chi.URLParam(r, "fileName")
	content, ok := a.svc.ReadDumpContent(fn)
	if !ok {
		writeJSON(w, http.StatusNotFound, domain.Failure("未找到该诊断转储文件或已被自动清理", "dump_not_found"))
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, content)
}

func (a *AdminAPI) clearDumps(w http.ResponseWriter, r *http.Request) {
	if !a.enabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var deleted int
	if rawDays := r.URL.Query().Get("retentionDays"); rawDays != "" {
		if d, err := strconv.Atoi(rawDays); err == nil {
			deleted = a.svc.PruneOldDumps(&d)
		}
	} else {
		deleted = a.svc.ClearAllDumps()
	}
	writeJSON(w, http.StatusOK, domain.OK[any](map[string]int{"deletedCount": deleted}, fmt.Sprintf("已清理 %d 个诊断转储文件", deleted)))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Deps 诊断转储子插件依赖。
type Deps struct {
	LogsDir  string
	Metadata *metadata.Cache
	Logger   *slog.Logger
}

// Plugin 诊断转储子插件。
type Plugin struct {
	svc   *Service
	hook  *DumpHook
	admin *AdminAPI
}

func NewPlugin(d Deps) *Plugin {
	svc := NewService(d.LogsDir, d.Metadata, d.Logger)
	return &Plugin{
		svc:   svc,
		hook:  &DumpHook{Svc: svc},
		admin: &AdminAPI{svc: svc, meta: d.Metadata},
	}
}

func isDumpAllowedHeader(name string) bool {
	return strings.EqualFold(name, "User-Agent") ||
		strings.EqualFold(name, "Content-Type") ||
		strings.EqualFold(name, "Accept") ||
		strings.EqualFold(name, "anthropic-version")
}

func (p *Plugin) Service() *Service { return p.svc }
func (p *Plugin) Admin() *AdminAPI  { return p.admin }

func (p *Plugin) Manifest() pluginsdk.PluginManifest {
	return pluginsdk.PluginManifest{
		ID:       PluginID,
		Name:     "失败诊断转储与成功采样",
		Version:  "1.0.0",
		Category: pluginsdk.CategoryDevTools,
		Capabilities: []pluginsdk.Capability{
			pluginsdk.CapStorageRead,
			pluginsdk.CapAdminRoutes,
			pluginsdk.CapProxyHooks,
		},
		DefaultEnabled: true,
		Description:    "失败请求自动落盘脱敏转储、10 分钟临时成功采样及按日配额清理。",
	}
}

func (p *Plugin) Register(reg pluginsdk.Registrar) error {
	reg.AddHook(30, p.hook)
	reg.MountAdmin(pluginsdk.RouteMount{Pattern: AdminPrefix, Mount: p.admin.Mount})
	return nil
}

func (p *Plugin) Start(ctx context.Context, _ pluginsdk.Runtime) error {
	p.svc.PruneOldDumps(nil)
	return nil
}
func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
