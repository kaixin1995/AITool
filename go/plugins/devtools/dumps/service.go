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
	RequestID            string
	TraceID              string
	ClientProtocol       string
	UpstreamProtocol     string
	RequestSource        string
	ClientIP             string
	UserAgent            string
	RequestPath          string
	RouteName            string
	TargetSiteID         string
	SiteName             string
	TargetBaseURL        string
	RequestModel         string
	AttemptedModel       string
	ForwardingMode       string
	ClientHeaders        map[string]string
	PreparedHeaders      map[string]string
	RawRequestBody       string
	PreparedBody         string
	Success              bool
	IsStreaming          bool
	StreamInterrupt      bool
	StatusCode           int
	ErrorMessage         string
	ResponseBody         string
	UpstreamResponseBody string
	ClientResponseBody   string
	TotalDurationMs      int64
	FirstTokenMs         int64
	InputTokens          int64
	CachedTokens         int64
	OutputTokens         int64
}

const maxStreamCaptureLimitChars = 128 * 1024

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
	hydratedFromDisk bool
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
	if err := os.MkdirAll(targetDir, 0o700); err != nil {
		return
	}

	maxBytes := s.MaxBodyLengthBytes()
	rawClientHeaders := copyDumpHeaders(in.ClientHeaders)
	preparedHeaders := copyDumpHeaders(in.PreparedHeaders)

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
	statusText := "success"
	if category == "failure" || !in.Success {
		statusText = "failed"
	}
	upstreamResp := in.UpstreamResponseBody
	if upstreamResp == "" {
		upstreamResp = in.ResponseBody
	}
	clientResp := in.ClientResponseBody
	if clientResp == "" {
		clientResp = in.ResponseBody
	}
	upstreamSource := "result-body-not-verified"
	if in.IsStreaming && upstreamResp != "" {
		upstreamSource = "pre-conversion-stream"
	}
	upstreamStreamTrunc := strings.Contains(upstreamResp, "流式响应捕获截断")
	clientStreamTrunc := strings.Contains(clientResp, "流式响应捕获截断")

	dumpDoc := map[string]any{
		"status":    statusText,
		"category":  category,
		"timestamp": now.Format(time.RFC3339Nano),
		"diagnostic": map[string]any{
			"requestId":           strings.ReplaceAll(in.RequestID, "-", ""),
			"traceId":             strings.ReplaceAll(in.TraceID, "-", ""),
			"source":              in.RequestSource,
			"clientIp":            in.ClientIP,
			"userAgent":           in.UserAgent,
			"requestPath":         in.RequestPath,
			"routeName":           in.RouteName,
			"siteId":              in.TargetSiteID,
			"siteName":            in.SiteName,
			"baseUrl":             in.TargetBaseURL,
			"requestModel":        in.RequestModel,
			"attemptedModel":      in.AttemptedModel,
			"clientProtocol":      in.ClientProtocol,
			"upstreamProtocol":    in.UpstreamProtocol,
			"forwardingMode":      modeLabel,
			"forwardingModeRaw":   in.ForwardingMode,
			"httpStatusCode":      in.StatusCode,
			"isStreaming":         in.IsStreaming,
			"isStreamInterrupted": in.StreamInterrupt,
			"totalDurationMs":     in.TotalDurationMs,
			"firstTokenLatencyMs": in.FirstTokenMs,
			"inputTokens":         in.InputTokens,
			"cachedTokens":        in.CachedTokens,
			"outputTokens":        in.OutputTokens,
			"errorMessage":        in.ErrorMessage,
		},
		"clientHeaders":        rawClientHeaders,
		"preparedHeaders":      preparedHeaders,
		"clientRequestBody":    tryParseJSONOrRaw(in.RawRequestBody, maxBytes),
		"preparedRequestBody":  tryParseJSONOrRaw(in.PreparedBody, maxBytes),
		"upstreamResponseBody": tryParseJSONOrRaw(upstreamResp, maxBytes),
		"captureInfo": map[string]any{
			"schemaVersion":                   2,
			"upstreamBodySource":              upstreamSource,
			"upstreamStreamCaptureLimitChars": maxStreamCaptureLimitChars,
			"clientStreamCaptureLimitChars":   maxStreamCaptureLimitChars,
			"clientStreamTruncated":           in.IsStreaming && clientStreamTrunc,
			"upstreamStreamTruncated":         in.IsStreaming && upstreamStreamTrunc,
			"dumpBodyLimitChars":              maxBytes,
			"clientRequestTruncated":          len(in.RawRequestBody) > maxBytes,
			"preparedRequestTruncated":        len(in.PreparedBody) > maxBytes,
			"upstreamBodyTruncatedByDump":     len(upstreamResp) > maxBytes,
			"clientBodyTruncatedByDump":       len(clientResp) > maxBytes,
			"streamRepresentation":            "decoded SSE lines; line endings normalized; not TCP/TLS packets",
			"headers":                         "full client and prepared headers captured for admin diagnostics; review before sharing",
			"clientResponseRepresentation":    "attempted writes; final delivery to client is not guaranteed",
		},
		"reproduction": map[string]any{
			"description":      "仅供辅助排查；请求可能截断，出站地址、请求头及凭证未完整记录，不能保证复现",
			"targetBaseUrl":    in.TargetBaseURL,
			"upstreamModel":    in.AttemptedModel,
			"upstreamProtocol": in.UpstreamProtocol,
		},
	}
	if clientResp != "" && (clientResp != upstreamResp || in.UpstreamResponseBody != "") {
		dumpDoc["clientResponseBody"] = tryParseJSONOrRaw(clientResp, maxBytes)
	}
	if dumpType != "" {
		dumpDoc["dumpType"] = dumpType
	}
	b, err := json.MarshalIndent(dumpDoc, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(fullPath, b, 0o600); err != nil {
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
	if !s.hydratedFromDisk {
		s.hydrateFromDiskLocked()
		s.hydratedFromDisk = true
	}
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

// hydrateFromDiskLocked 在服务重启后从 logsDir 回填最近保留期内的抓包清单。
func (s *Service) hydrateFromDiskLocked() {
	if _, err := os.Stat(s.logsDir); err != nil {
		return
	}
	existing := make(map[string]struct{}, len(s.recent))
	for _, it := range s.recent {
		existing[it.FileName] = struct{}{}
	}
	var diskItems []DiagnosticDumpItem
	_ = filepath.WalkDir(s.logsDir, func(path string, d os.DirEntry, err error) error {
		if err != nil || d == nil || d.IsDir() || !strings.HasSuffix(strings.ToLower(d.Name()), ".json") {
			return nil
		}
		if _, dup := existing[d.Name()]; dup {
			return nil
		}
		parent := filepath.Base(filepath.Dir(path))
		cat := ""
		switch parent {
		case "failures":
			cat = "failure"
		case "samples":
			cat = "sample"
		case "unknown-items":
			cat = "unknown_item"
		default:
			return nil
		}
		info, serr := d.Info()
		if serr != nil {
			return nil
		}
		raw, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		var doc map[string]any
		if json.Unmarshal(raw, &doc) != nil || doc == nil {
			return nil
		}
		diskItems = append(diskItems, extractDumpItemFromDoc(d.Name(), path, cat, info.Size(), info.ModTime().UTC(), doc))
		return nil
	})
	if len(diskItems) == 0 {
		return
	}
	s.recent = append(s.recent, diskItems...)
	sort.Slice(s.recent, func(i, j int) bool {
		return s.recent[i].Timestamp.After(s.recent[j].Timestamp)
	})
	if len(s.recent) > maxRecentInMemory {
		s.recent = s.recent[:maxRecentInMemory]
	}
}

func extractDumpItemFromDoc(fileName, fullPath, fallbackCat string, size int64, fallbackTime time.Time, doc map[string]any) DiagnosticDumpItem {
	strOf := func(m map[string]any, keys ...string) string {
		for _, k := range keys {
			if v, ok := m[k].(string); ok && v != "" {
				return v
			}
		}
		return ""
	}
	intOf := func(m map[string]any, keys ...string) int64 {
		for _, k := range keys {
			switch v := m[k].(type) {
			case float64:
				return int64(v)
			case int:
				return int64(v)
			case int64:
				return v
			}
		}
		return 0
	}

	meta := doc
	if d, ok := doc["diagnostic"].(map[string]any); ok && d != nil {
		meta = d
	}
	ts := fallbackTime
	if rawTs, ok := doc["timestamp"].(string); ok && rawTs != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, rawTs); err == nil {
			ts = parsed.UTC()
		}
	}
	cat := strOf(doc, "category")
	if cat == "" {
		cat = fallbackCat
	}
	fm := strOf(meta, "forwardingModeRaw", "forwardingMode")
	if strings.Contains(strings.ToLower(fm), "direct") {
		fm = "direct"
	} else if strings.Contains(strings.ToLower(fm), "bridge") {
		fm = "bridge"
	} else if strings.Contains(fm, "未转发") {
		fm = ""
	}
	sc := int(intOf(meta, "httpStatusCode", "statusCode"))
	var scPtr *int
	if sc > 0 {
		scPtr = &sc
	}
	success := cat != "failure"
	if b, ok := doc["success"].(bool); ok {
		success = b
	} else if st, ok := doc["status"].(string); ok && st != "" {
		success = strings.EqualFold(st, "success")
	}
	errSum := strOf(meta, "errorMessage")
	if len(errSum) > 200 {
		errSum = errSum[:200]
	}
	return DiagnosticDumpItem{
		FileName:            fileName,
		FilePath:            fullPath,
		Category:            cat,
		Timestamp:           ts,
		RouteName:           strOf(meta, "routeName", "requestModel"),
		SiteName:            strOf(meta, "siteName"),
		RequestModel:        strOf(meta, "requestModel"),
		AttemptedModel:      strOf(meta, "attemptedModel"),
		ClientProtocol:      strOf(meta, "clientProtocol"),
		UpstreamProtocol:    strOf(meta, "upstreamProtocol"),
		ForwardingMode:      fm,
		ForwardingModeLabel: FormatForwardingMode(fm),
		StatusCode:          scPtr,
		Success:             success,
		TotalDurationMs:     intOf(meta, "totalDurationMs"),
		ErrorSummary:        errSum,
		FileSizeBytes:       size,
	}
}

// ReadDumpContent 仅允许读取抓包子目录（failures / samples / unknown-items）下的 .json 转储文件（防路径穿越与越权读取普通日志）。
// 对早期 Go 版本写入的扁平旧格式自动适配为 .NET 标准嵌套结构，确保前端抽屉正常展示。
func (s *Service) ReadDumpContent(fileName string) (string, bool) {
	if strings.TrimSpace(fileName) == "" ||
		strings.ContainsAny(fileName, `/\:*?"<>|`) ||
		strings.Contains(fileName, "..") ||
		filepath.Base(fileName) != fileName ||
		!strings.HasSuffix(strings.ToLower(fileName), ".json") {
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
		parent := filepath.Base(filepath.Dir(path))
		if parent != "failures" && parent != "samples" && parent != "unknown-items" {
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
	return normalizeDumpContentForUI(b, s.MaxBodyLengthBytes()), true
}

func normalizeDumpContentForUI(raw []byte, maxBytes int) string {
	var doc map[string]any
	if json.Unmarshal(raw, &doc) != nil || doc == nil {
		return string(raw)
	}
	if _, hasDiag := doc["diagnostic"]; hasDiag {
		return string(raw)
	}
	// 兼容早期扁平格式（rawRequestBody / preparedBody / responseBody / top-level statusCode）
	strOf := func(k string) string { v, _ := doc[k].(string); return v }
	diag := map[string]any{
		"requestId":        strOf("requestId"),
		"routeName":        strOf("routeName"),
		"siteName":         strOf("siteName"),
		"baseUrl":          strOf("targetBaseUrl"),
		"requestModel":     strOf("requestModel"),
		"attemptedModel":   strOf("attemptedModel"),
		"clientProtocol":   strOf("clientProtocol"),
		"upstreamProtocol": strOf("upstreamProtocol"),
		"forwardingMode":   strOf("forwardingModeLabel"),
		"httpStatusCode":   doc["statusCode"],
		"totalDurationMs":  doc["totalDurationMs"],
		"clientIp":         strOf("clientIp"),
		"errorMessage":     strOf("errorMessage"),
	}
	normalized := map[string]any{
		"status":               "failed",
		"category":             strOf("category"),
		"timestamp":            doc["timestamp"],
		"diagnostic":           diag,
		"clientHeaders":        doc["clientHeaders"],
		"clientRequestBody":    tryParseJSONOrRaw(strOf("rawRequestBody"), maxBytes),
		"preparedRequestBody":  tryParseJSONOrRaw(strOf("preparedBody"), maxBytes),
		"upstreamResponseBody": tryParseJSONOrRaw(strOf("responseBody"), maxBytes),
	}
	if ok, _ := doc["success"].(bool); ok {
		normalized["status"] = "success"
	}
	if dt := strOf("dumpType"); dt != "" {
		normalized["dumpType"] = dt
	}
	out, err := json.MarshalIndent(normalized, "", "  ")
	if err != nil {
		return string(raw)
	}
	return string(out)
}

func tryParseJSONOrRaw(body string, maxBytes int) any {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	if maxBytes > 0 && len(body) > maxBytes {
		return truncateBytes(body, maxBytes)
	}
	trimmed := strings.TrimSpace(body)
	if strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[") {
		var parsed any
		if json.Unmarshal([]byte(trimmed), &parsed) == nil && parsed != nil {
			return parsed
		}
	}
	return body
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
		if len(req.Header) > 0 {
			flatPrep := make(map[string]string, len(req.Header))
			for k, vs := range req.Header {
				if len(vs) > 0 {
					flatPrep[k] = strings.Join(vs, ", ")
				}
			}
			rec.PreparedHeaders = flatPrep
		}
		if v, ok := hc.Values["devtools.trace.id"].(string); ok && v != "" {
			rec.TraceID = v
		}
		if v, ok := req.Values["targetSiteId"].(string); ok {
			rec.TargetSiteID = v
		}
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
		if v, ok := req.Values["forwardingMode"].(string); ok && v != "" {
			rec.ForwardingMode = v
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
			if upResp, _ := raw["responseBody"].(string); upResp != "" {
				rec.UpstreamResponseBody = upResp
			}
			if isStr, ok := raw["isStreaming"].(bool); ok {
				rec.IsStreaming = isStr
			}
			if v, ok := raw["inputTokens"].(int64); ok {
				rec.InputTokens = v
			}
			if v, ok := raw["cachedTokens"].(int64); ok {
				rec.CachedTokens = v
			}
			if v, ok := raw["outputTokens"].(int64); ok {
				rec.OutputTokens = v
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
	if v, ok := hc.Values["devtools.trace.id"].(string); ok && v != "" && rec.TraceID == "" {
		rec.TraceID = v
	}
	if body, ok := hc.Values["devtools.final_response_body"].(string); ok && body != "" {
		rec.ResponseBody = body
		rec.ClientResponseBody = body
	}
	if isStr, ok := hc.Values["devtools.is_streaming"].(bool); ok {
		rec.IsStreaming = isStr
	}
	rec.Success = out.Success
	rec.StatusCode = out.StatusCode
	rec.ErrorMessage = out.ErrorMessage
	rec.TotalDurationMs = out.DurationMs
	rec.FirstTokenMs = out.FirstTokenMs
	if out.InputTokens > 0 {
		rec.InputTokens = out.InputTokens
	}
	if out.CachedTokens > 0 {
		rec.CachedTokens = out.CachedTokens
	}
	if out.OutputTokens > 0 {
		rec.OutputTokens = out.OutputTokens
	}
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
		return false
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

func copyDumpHeaders(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers))
	for k, v := range headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		lk := strings.ToLower(strings.TrimSpace(k))
		if lk == "authorization" || lk == "proxy-authorization" || lk == "x-api-key" ||
			lk == "x-goog-api-key" || lk == "cookie" || lk == "set-cookie" ||
			strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "password") || strings.Contains(lk, "api-key") || strings.Contains(lk, "apikey") {
			out[k] = "[REDACTED]"
			continue
		}
		out[k] = v
	}
	return out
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
	_ = p.svc.ListRecentDumps(maxRecentInMemory)
	return nil
}
func (p *Plugin) Reload(context.Context, json.RawMessage) error { return nil }
func (p *Plugin) Stop(context.Context) error                    { return nil }

var _ pluginsdk.Plugin = (*Plugin)(nil)
