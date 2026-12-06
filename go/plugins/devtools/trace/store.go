// Package trace 实现开发者调用实时追踪、并发快照与熔断控制面板插件（G9.2 devtools.trace）。
// 生产模式将完整请求/响应报文以 gzip JSON 落盘至 <appRoot>/cache/traces/，内存中仅保留极轻量的列表摘要，
// 显著降低长驻内存占用，并支持按条数、过期时间与总磁盘配额自动清理以防爆盘。
package trace

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MaxEntryCount      = 200               // 本地磁盘缓存放宽至保留最近 200 条
	MaxDisplayCount    = 100               // 管理后台列表最多展示最新前 100 条
	EntryRetention     = 2 * time.Hour     // 磁盘缓存放宽至保留 2 小时
	MaxStoredBodyChars = 4 * 1024 * 1024   // 放宽至 4 MiB（落盘 gzip 存储，不再常驻内存）
	MaxCacheDiskBytes  = 256 * 1024 * 1024 // traces 磁盘缓存硬上限 256 MiB，防爆盘
	bodyCompressMinLen = 2048
)

// TraceRequest 新增调用追踪请求输入。
type TraceRequest struct {
	RequestID      string
	Source         string
	UserAgent      string
	ClientIP       string
	ProtocolType   string
	RequestPath    string
	RequestModel   string
	RequestBody    string
	RequestHeaders map[string]string
}

// TraceAttempt 单次上游尝试详单（对齐 .NET DeveloperInvocationAttemptEntry）。
type TraceAttempt struct {
	AttemptID              string            `json:"attemptId"`
	TargetSiteID           string            `json:"targetSiteId"`
	TargetSiteName         string            `json:"targetSiteName"`
	AttemptedModel         string            `json:"attemptedModel"`
	ForwardingMode         string            `json:"forwardingMode"`
	UpstreamProtocolType   string            `json:"upstreamProtocolType"`
	Status                 string            `json:"status"`
	StatusCode             int               `json:"statusCode"`
	ErrorMessage           string            `json:"errorMessage"`
	PreparedRequestBody    string            `json:"preparedRequestBody"`
	PreparedRequestHeaders map[string]string `json:"preparedRequestHeaders"`
	ResponseBody           string            `json:"responseBody"`
	ResponseContentType    string            `json:"responseContentType"`
	IsStreaming            bool              `json:"isStreaming"`
	InputTokens            int64             `json:"inputTokens"`
	CachedTokens           int64             `json:"cachedTokens"`
	OutputTokens           int64             `json:"outputTokens"`
	TotalDurationMs        int64             `json:"totalDurationMs"`

	prepBodyGz []byte
	respBodyGz []byte
}

// TraceEntry 单次请求完整跟踪条目（本地缓存默认保留 2 小时 / 最多 200 条 / 256 MiB 磁盘上限，界面最多展示前 100 条）。
type TraceEntry struct {
	TraceID                string            `json:"traceId"`
	RequestID              string            `json:"requestId"`
	CreatedAt              time.Time         `json:"createdAt"`
	UpdatedAt              time.Time         `json:"updatedAt"`
	Source                 string            `json:"source"`
	UserAgent              string            `json:"userAgent"`
	ClientIP               string            `json:"clientIp"`
	ProtocolType           string            `json:"protocolType"`
	UpstreamProtocolType   string            `json:"upstreamProtocolType,omitempty"`
	RequestPath            string            `json:"requestPath"`
	RequestModel           string            `json:"requestModel"`
	RequestHeaders         map[string]string `json:"requestHeaders"`
	PreparedRequestHeaders map[string]string `json:"preparedRequestHeaders"`
	RequestBody            string            `json:"requestBody"`
	TargetSiteID           *string           `json:"targetSiteId"`
	TargetSiteName         string            `json:"targetSiteName"`
	AttemptedModel         string            `json:"attemptedModel"`
	Status                 string            `json:"status"`
	Stage                  string            `json:"stage,omitempty"`
	StageStartedAt         *time.Time        `json:"stageStartedAt,omitempty"`
	StatusCode             int               `json:"statusCode"`
	ErrorMessage           string            `json:"errorMessage"`
	ResponseBody           string            `json:"responseBody"`
	ResponseContentType    string            `json:"responseContentType"`
	IsStreaming            bool              `json:"isStreaming"`
	TotalDurationMs        int64             `json:"totalDurationMs"`
	InputTokens            int64             `json:"inputTokens"`
	CachedTokens           int64             `json:"cachedTokens"`
	OutputTokens           int64             `json:"outputTokens"`
	Attempts               []TraceAttempt    `json:"attempts"`

	reqBodyGz  []byte
	respBodyGz []byte
}

// Store 开发者实时调用追踪存储：
// 当配置 cacheDir 时，完整报文与头信息以 gzip JSON 落盘至 <cacheDir>/<traceId>.json.gz，
// 内存中仅维护极轻量摘要索引；未配置 cacheDir 时兼容纯内存压缩模式（供轻量单测使用）。
type Store struct {
	mu           sync.Mutex
	cacheDir     string
	maxDiskBytes int64
	logger       *slog.Logger
	entries      []*TraceEntry // 最新在头部；磁盘模式下仅保留无正文/无头的轻量元数据
	byID         map[string]*TraceEntry
	Now          func() time.Time
}

func NewStore() *Store {
	return &Store{
		byID:         make(map[string]*TraceEntry, MaxEntryCount),
		maxDiskBytes: MaxCacheDiskBytes,
		logger:       slog.Default(),
	}
}

// NewStoreWithDir 构建磁盘缓存驱动的调用追踪存储（cacheDir 推荐为 <appRoot>/cache/traces）。
func NewStoreWithDir(cacheDir string, logger *slog.Logger) *Store {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Store{
		cacheDir:     strings.TrimSpace(cacheDir),
		maxDiskBytes: MaxCacheDiskBytes,
		logger:       logger,
		byID:         make(map[string]*TraceEntry, MaxEntryCount),
	}
	if s.cacheDir != "" {
		if err := os.MkdirAll(s.cacheDir, 0o700); err != nil {
			s.logger.Error("trace: 创建调用追踪磁盘缓存目录失败，将回退内存模式", "dir", s.cacheDir, "error", err)
			s.cacheDir = ""
			return s
		}
		s.hydrateFromDisk()
	}
	return s
}

func (s *Store) SetMaxDiskBytesForTest(n int64) {
	s.mu.Lock()
	s.maxDiskBytes = n
	s.mu.Unlock()
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) log() *slog.Logger {
	if s.logger != nil {
		return s.logger
	}
	return slog.Default()
}

func (s *Store) traceFilePath(traceID string) string {
	id := strings.ToLower(strings.TrimSpace(traceID))
	if id == "" || strings.ContainsAny(id, `/\:*?"<>|`) || strings.Contains(id, "..") {
		return ""
	}
	return filepath.Join(s.cacheDir, id+".json.gz")
}

// metaOnly 剥离全部正文、压缩字节与请求头，仅保留列表页轮询所需的轻量摘要（约 250B/条）。
func metaOnly(full *TraceEntry) *TraceEntry {
	m := &TraceEntry{
		TraceID:              full.TraceID,
		RequestID:            full.RequestID,
		CreatedAt:            full.CreatedAt,
		UpdatedAt:            full.UpdatedAt,
		Source:               full.Source,
		ProtocolType:         full.ProtocolType,
		UpstreamProtocolType: full.UpstreamProtocolType,
		RequestPath:          full.RequestPath,
		RequestModel:         full.RequestModel,
		TargetSiteName:       full.TargetSiteName,
		AttemptedModel:       full.AttemptedModel,
		Status:               full.Status,
		Stage:                full.Stage,
		StatusCode:           full.StatusCode,
		ErrorMessage:         truncateShort(full.ErrorMessage, 256),
		IsStreaming:          full.IsStreaming,
		TotalDurationMs:      full.TotalDurationMs,
		InputTokens:          full.InputTokens,
		CachedTokens:         full.CachedTokens,
		OutputTokens:         full.OutputTokens,
	}
	if full.TargetSiteID != nil {
		sid := *full.TargetSiteID
		m.TargetSiteID = &sid
	}
	if full.StageStartedAt != nil {
		t := *full.StageStartedAt
		m.StageStartedAt = &t
	}
	if len(full.Attempts) > 0 {
		m.Attempts = make([]TraceAttempt, len(full.Attempts))
		for i, a := range full.Attempts {
			m.Attempts[i] = TraceAttempt{
				AttemptID: a.AttemptID,
				Status:    a.Status,
			}
		}
	} else {
		m.Attempts = []TraceAttempt{}
	}
	return m
}

func truncateShort(s string, maxBytes int) string {
	if maxBytes <= 0 || len(s) <= maxBytes {
		return s
	}
	return s[:maxBytes] + "..."
}

func (s *Store) writeDiskLocked(full *TraceEntry) error {
	if s.cacheDir == "" {
		return nil
	}
	p := s.traceFilePath(full.TraceID)
	if p == "" {
		return fmt.Errorf("非法 traceId: %q", full.TraceID)
	}
	if err := os.MkdirAll(s.cacheDir, 0o700); err != nil {
		s.log().Error("trace: 创建缓存目录失败", "traceId", full.TraceID, "dir", s.cacheDir, "error", err)
		return err
	}
	raw, err := json.Marshal(full)
	if err != nil {
		s.log().Error("trace: 序列化调用追踪失败", "traceId", full.TraceID, "requestId", full.RequestID, "error", err)
		return err
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return err
	}
	if _, err := gw.Write(raw); err != nil {
		_ = gw.Close()
		s.log().Error("trace: 压缩调用追踪失败", "traceId", full.TraceID, "error", err)
		return err
	}
	if err := gw.Close(); err != nil {
		s.log().Error("trace: 关闭压缩流失败", "traceId", full.TraceID, "error", err)
		return err
	}
	tmp := fmt.Sprintf("%s.%d.tmp", p, time.Now().UnixNano())
	if err := os.WriteFile(tmp, buf.Bytes(), 0o600); err != nil {
		s.log().Error("trace: 写入调用追踪缓存临时文件失败", "traceId", full.TraceID, "path", tmp, "error", err)
		return err
	}
	if err := os.Rename(tmp, p); err != nil {
		if werr := os.WriteFile(p, buf.Bytes(), 0o600); werr != nil {
			_ = os.Remove(tmp)
			s.log().Error("trace: 落盘调用追踪缓存失败", "traceId", full.TraceID, "path", p, "error", werr)
			return werr
		}
		_ = os.Remove(tmp)
	}
	return nil
}

func (s *Store) readDisk(traceID string) (*TraceEntry, bool) {
	if s.cacheDir == "" {
		return nil, false
	}
	p := s.traceFilePath(traceID)
	if p == "" {
		return nil, false
	}
	gzBytes, err := os.ReadFile(p)
	if err != nil {
		if !os.IsNotExist(err) {
			s.log().Warn("trace: 读取调用追踪缓存失败", "traceId", traceID, "path", p, "error", err)
		}
		return nil, false
	}
	gr, err := gzip.NewReader(bytes.NewReader(gzBytes))
	if err != nil {
		s.log().Warn("trace: 解压调用追踪缓存失败", "traceId", traceID, "path", p, "error", err)
		return nil, false
	}
	defer gr.Close()
	raw, err := io.ReadAll(gr)
	if err != nil {
		s.log().Warn("trace: 读取解压后调用追踪失败", "traceId", traceID, "path", p, "error", err)
		return nil, false
	}
	var entry TraceEntry
	if err := json.Unmarshal(raw, &entry); err != nil {
		s.log().Warn("trace: 解析调用追踪 JSON 失败", "traceId", traceID, "path", p, "error", err)
		return nil, false
	}
	if entry.Attempts == nil {
		entry.Attempts = []TraceAttempt{}
	}
	return &entry, true
}

func (s *Store) removeDiskFileLocked(traceID string) {
	if s.cacheDir == "" {
		return
	}
	if p := s.traceFilePath(traceID); p != "" {
		if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
			s.log().Warn("trace: 删除过期追踪缓存文件失败", "traceId", traceID, "path", p, "error", err)
		}
	}
}

func (s *Store) hydrateFromDisk() {
	entries, err := os.ReadDir(s.cacheDir)
	if err != nil {
		return
	}
	now := s.now()
	cutoff := now.Add(-EntryRetention)
	var metas []*TraceEntry
	for _, ent := range entries {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		if !strings.HasSuffix(name, ".json.gz") {
			if strings.HasSuffix(name, ".tmp") {
				_ = os.Remove(filepath.Join(s.cacheDir, name))
			}
			continue
		}
		tid := strings.TrimSuffix(name, ".json.gz")
		full, ok := s.readDisk(tid)
		if !ok || full.UpdatedAt.Before(cutoff) {
			_ = os.Remove(filepath.Join(s.cacheDir, name))
			continue
		}
		metas = append(metas, metaOnly(full))
	}
	sort.Slice(metas, func(i, j int) bool {
		return metas[i].CreatedAt.After(metas[j].CreatedAt)
	})
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, m := range metas {
		if i >= MaxEntryCount {
			s.removeDiskFileLocked(m.TraceID)
			continue
		}
		s.entries = append(s.entries, m)
		s.byID[strings.ToLower(m.TraceID)] = m
	}
	s.enforceDiskQuotaLocked()
}

// AddRequest 登记一条新进入的代理调用（返回 TraceID）。
func (s *Store) AddRequest(req TraceRequest) string {
	now := s.now()
	id := newGUID()
	cappedReq := CapBody(req.RequestBody)
	redactedHdrs := RedactHeaders(req.RequestHeaders)

	full := &TraceEntry{
		TraceID:                id,
		RequestID:              req.RequestID,
		CreatedAt:              now,
		UpdatedAt:              now,
		Source:                 req.Source,
		UserAgent:              req.UserAgent,
		ClientIP:               req.ClientIP,
		ProtocolType:           req.ProtocolType,
		RequestPath:            req.RequestPath,
		RequestModel:           req.RequestModel,
		RequestBody:            cappedReq,
		RequestHeaders:         redactedHdrs,
		PreparedRequestHeaders: map[string]string{},
		Status:                 "pending",
		Stage:                  "received",
		StageStartedAt:         &now,
		Attempts:               []TraceAttempt{},
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)

	var memEntry *TraceEntry
	if s.cacheDir != "" {
		if err := s.writeDiskLocked(full); err == nil {
			memEntry = metaOnly(full)
		} else {
			// 落盘失败兜底：仍压缩保存在内存以防丢追踪，同时上面已记录详细错误日志
			full.RequestBody, full.reqBodyGz = packBody(full.RequestBody)
			memEntry = full
		}
	} else {
		full.RequestBody, full.reqBodyGz = packBody(full.RequestBody)
		memEntry = full
	}

	s.entries = append([]*TraceEntry{memEntry}, s.entries...)
	s.byID[id] = memEntry
	s.trimLocked()
	s.enforceDiskQuotaLocked()
	return id
}

// RecordPrepared 在转发给上游前补充准备后的请求体/头与目标站点归属。
func (s *Store) RecordPrepared(traceID, siteID, siteName, attemptedModel, upstreamProto string, _ string, prepHeaders http.Header) {
	if traceID == "" {
		return
	}
	now := s.now()
	flat := map[string]string{}
	for k, vs := range prepHeaders {
		if len(vs) > 0 {
			flat[k] = strings.Join(vs, ", ")
		}
	}
	redacted := RedactHeaders(flat)

	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	key := strings.ToLower(traceID)
	e, ok := s.byID[key]
	if !ok {
		return
	}
	if s.cacheDir != "" {
		if full, dok := s.readDisk(traceID); dok {
			full.TargetSiteID = &siteID
			full.TargetSiteName = siteName
			full.AttemptedModel = attemptedModel
			full.UpstreamProtocolType = upstreamProto
			full.PreparedRequestHeaders = redacted
			full.Stage = "forwarding"
			full.StageStartedAt = &now
			full.UpdatedAt = now
			_ = s.writeDiskLocked(full)
			s.replaceMetaLocked(key, metaOnly(full))
			return
		}
	}
	e.TargetSiteID = &siteID
	e.TargetSiteName = siteName
	e.AttemptedModel = attemptedModel
	e.UpstreamProtocolType = upstreamProto
	e.PreparedRequestHeaders = redacted
	e.Stage = "forwarding"
	e.StageStartedAt = &now
	e.UpdatedAt = now
}

// BeginAttempt 登记一条进行中（pending）的上游尝试（返回 AttemptID），便于界面实时展示等待态。
func (s *Store) BeginAttempt(traceID string, att TraceAttempt) string {
	if traceID == "" {
		return ""
	}
	now := s.now()
	att.PreparedRequestBody = CapBody(att.PreparedRequestBody)
	att.ResponseBody = CapBody(att.ResponseBody)
	att.PreparedRequestHeaders = RedactHeaders(att.PreparedRequestHeaders)
	if att.Status == "" {
		att.Status = "pending"
	}
	if att.AttemptID == "" {
		att.AttemptID = newGUID()
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	key := strings.ToLower(traceID)
	e, ok := s.byID[key]
	if !ok {
		return ""
	}
	if s.cacheDir != "" {
		if full, dok := s.readDisk(traceID); dok {
			full.Attempts = append(full.Attempts, att)
			sid := att.TargetSiteID
			full.TargetSiteID = &sid
			full.TargetSiteName = att.TargetSiteName
			full.AttemptedModel = att.AttemptedModel
			full.UpstreamProtocolType = att.UpstreamProtocolType
			full.PreparedRequestHeaders = att.PreparedRequestHeaders
			full.Stage = "forwarding"
			full.StageStartedAt = &now
			full.Status = "pending"
			full.UpdatedAt = now
			_ = s.writeDiskLocked(full)
			s.replaceMetaLocked(key, metaOnly(full))
			return att.AttemptID
		}
	}
	att.PreparedRequestBody, att.prepBodyGz = packBody(att.PreparedRequestBody)
	att.ResponseBody, att.respBodyGz = packBody(att.ResponseBody)
	e.Attempts = append(e.Attempts, att)
	sid := att.TargetSiteID
	e.TargetSiteID = &sid
	e.TargetSiteName = att.TargetSiteName
	e.AttemptedModel = att.AttemptedModel
	e.UpstreamProtocolType = att.UpstreamProtocolType
	e.PreparedRequestHeaders = att.PreparedRequestHeaders
	e.Stage = "forwarding"
	e.StageStartedAt = &now
	e.Status = "pending"
	e.UpdatedAt = now
	return att.AttemptID
}

// CompleteAttempt 回写进行中的尝试终态；若 attemptID 未命中则降级追加为新尝试记录。
func (s *Store) CompleteAttempt(traceID, attemptID string, att TraceAttempt) {
	if traceID == "" {
		return
	}
	now := s.now()
	att.PreparedRequestBody = CapBody(att.PreparedRequestBody)
	att.ResponseBody = CapBody(att.ResponseBody)
	att.PreparedRequestHeaders = RedactHeaders(att.PreparedRequestHeaders)
	if att.AttemptID == "" {
		if attemptID != "" {
			att.AttemptID = attemptID
		} else {
			att.AttemptID = newGUID()
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	key := strings.ToLower(traceID)
	e, ok := s.byID[key]
	if !ok {
		return
	}
	if s.cacheDir != "" {
		if full, dok := s.readDisk(traceID); dok {
			replaced := false
			if attemptID != "" {
				for i := len(full.Attempts) - 1; i >= 0; i-- {
					if strings.EqualFold(full.Attempts[i].AttemptID, attemptID) {
						if att.PreparedRequestBody == "" {
							att.PreparedRequestBody = full.Attempts[i].PreparedRequestBody
						}
						if len(att.PreparedRequestHeaders) == 0 {
							att.PreparedRequestHeaders = full.Attempts[i].PreparedRequestHeaders
						}
						full.Attempts[i] = att
						replaced = true
						break
					}
				}
			}
			if !replaced {
				full.Attempts = append(full.Attempts, att)
			}
			sid := att.TargetSiteID
			full.TargetSiteID = &sid
			full.TargetSiteName = att.TargetSiteName
			full.AttemptedModel = att.AttemptedModel
			full.UpstreamProtocolType = att.UpstreamProtocolType
			full.PreparedRequestHeaders = att.PreparedRequestHeaders
			full.UpdatedAt = now
			_ = s.writeDiskLocked(full)
			s.replaceMetaLocked(key, metaOnly(full))
			s.enforceDiskQuotaLocked()
			return
		}
	}

	att.PreparedRequestBody, att.prepBodyGz = packBody(att.PreparedRequestBody)
	att.ResponseBody, att.respBodyGz = packBody(att.ResponseBody)
	replaced := false
	if attemptID != "" {
		for i := len(e.Attempts) - 1; i >= 0; i-- {
			if strings.EqualFold(e.Attempts[i].AttemptID, attemptID) {
				if att.PreparedRequestBody == "" && len(att.prepBodyGz) == 0 {
					att.PreparedRequestBody = e.Attempts[i].PreparedRequestBody
					att.prepBodyGz = e.Attempts[i].prepBodyGz
				}
				if len(att.PreparedRequestHeaders) == 0 {
					att.PreparedRequestHeaders = e.Attempts[i].PreparedRequestHeaders
				}
				e.Attempts[i] = att
				replaced = true
				break
			}
		}
	}
	if !replaced {
		e.Attempts = append(e.Attempts, att)
	}
	sid := att.TargetSiteID
	e.TargetSiteID = &sid
	e.TargetSiteName = att.TargetSiteName
	e.AttemptedModel = att.AttemptedModel
	e.UpstreamProtocolType = att.UpstreamProtocolType
	e.PreparedRequestHeaders = att.PreparedRequestHeaders
	e.UpdatedAt = now
}

// RecordAttempt 追加单次上游尝试记录并更新追踪总览字段。
func (s *Store) RecordAttempt(traceID string, att TraceAttempt) {
	s.CompleteAttempt(traceID, "", att)
}

// CompleteRequest 将追踪条目标记为最终完成态（success / failed / canceled）。
func (s *Store) CompleteRequest(traceID, status string, statusCode int, errMsg, respBody, contentType string, isStreaming bool, durationMs, inTok, cachedTok, outTok int64) {
	if traceID == "" {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	key := strings.ToLower(traceID)
	e, ok := s.byID[key]
	if !ok {
		return
	}
	if s.cacheDir != "" {
		if full, dok := s.readDisk(traceID); dok {
			full.Status = status
			full.Stage = "completed"
			full.StageStartedAt = &now
			full.StatusCode = statusCode
			full.ErrorMessage = errMsg
			if respBody == "" && len(full.Attempts) > 0 {
				full.ResponseBody = full.Attempts[len(full.Attempts)-1].ResponseBody
			} else {
				full.ResponseBody = CapBody(respBody)
			}
			if contentType != "" {
				full.ResponseContentType = contentType
			} else if full.ResponseContentType == "" {
				full.ResponseContentType = "application/json"
			}
			full.IsStreaming = isStreaming
			full.TotalDurationMs = durationMs
			full.InputTokens = inTok
			full.CachedTokens = cachedTok
			full.OutputTokens = outTok
			full.UpdatedAt = now
			_ = s.writeDiskLocked(full)
			s.replaceMetaLocked(key, metaOnly(full))
			s.enforceDiskQuotaLocked()
			if status == "failed" {
				s.log().Warn("trace: 调用追踪记录到失败请求",
					"traceId", full.TraceID,
					"requestId", full.RequestID,
					"model", full.RequestModel,
					"site", full.TargetSiteName,
					"statusCode", statusCode,
					"durationMs", durationMs,
					"attempts", len(full.Attempts),
					"error", truncateShort(errMsg, 300),
					"cacheFile", s.traceFilePath(full.TraceID))
			}
			return
		}
	}

	e.Status = status
	e.Stage = "completed"
	e.StageStartedAt = &now
	e.StatusCode = statusCode
	e.ErrorMessage = errMsg
	if respBody == "" && len(e.Attempts) > 0 {
		last := e.Attempts[len(e.Attempts)-1]
		if last.ResponseBody != "" || len(last.respBodyGz) > 0 {
			e.ResponseBody = last.ResponseBody
			e.respBodyGz = last.respBodyGz
		} else {
			e.ResponseBody = ""
			e.respBodyGz = nil
		}
	} else {
		e.ResponseBody, e.respBodyGz = packBody(CapBody(respBody))
	}
	if contentType != "" {
		e.ResponseContentType = contentType
	} else if e.ResponseContentType == "" {
		e.ResponseContentType = "application/json"
	}
	e.IsStreaming = isStreaming
	e.TotalDurationMs = durationMs
	e.InputTokens = inTok
	e.CachedTokens = cachedTok
	e.OutputTokens = outTok
	e.UpdatedAt = now
}

func (s *Store) replaceMetaLocked(key string, updated *TraceEntry) {
	s.byID[key] = updated
	for i, cur := range s.entries {
		if strings.EqualFold(cur.TraceID, updated.TraceID) {
			s.entries[i] = updated
			return
		}
	}
}

// SafeGatewayRejectionLabel 对齐 .NET TraceGatewayRejectionAsync 安全标签白名单，
// 将未知代码归类为 "reference_rejected"，防止不受信外部错误字符串污染追踪摘要。
func SafeGatewayRejectionLabel(category string) string {
	switch category {
	case "invalid_compaction", "invalid_reference_shape", "invalid_reference_context",
		"unknown_reference", "reference_conflict", "reference_replay_required",
		"reference_owner_mismatch", "reference_store_unavailable",
		"unsupported_item_type_for_conversion":
		return category
	default:
		return "reference_rejected"
	}
}

// RecordGatewayRejection 登记一条网关前置校验拒绝记录（未进入任何上游路由尝试）。
func (s *Store) RecordGatewayRejection(req TraceRequest, statusCode int, category, diagnostic string) string {
	id := s.AddRequest(req)
	label := SafeGatewayRejectionLabel(category)
	msg := label
	if strings.TrimSpace(diagnostic) != "" {
		msg = label + ": " + diagnostic
	}
	s.CompleteRequest(id, "failed", statusCode, msg, "", "application/json", false, 0, 0, 0, 0)
	return id
}

// List 返回全部活跃（未过期）调用追踪条目完整快照（最新在前；磁盘模式按需读盘）。
func (s *Store) List() []TraceEntry {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	out := make([]TraceEntry, 0, len(s.entries))
	for _, e := range s.entries {
		if s.cacheDir != "" {
			if full, ok := s.readDisk(e.TraceID); ok {
				out = append(out, *full)
				continue
			}
		}
		out = append(out, cloneEntry(e, true))
	}
	return out
}

// ListMeta 返回轻量列表快照（不读盘、不解压正文，供追踪列表页高频轮询零内存/IO开销）。
func (s *Store) ListMeta() []TraceEntry {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	out := make([]TraceEntry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, cloneEntry(e, false))
	}
	return out
}

// PurgeExpired 主动清理超时过期条目与孤儿磁盘缓存文件（供后台定时任务及空闲内存回收钩子调用）。
func (s *Store) PurgeExpired() {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	s.purgeOrphanDiskFilesLocked(now)
	s.enforceDiskQuotaLocked()
}

// Get 按 TraceID 查找完整详情（磁盘模式下直接按需读盘解压，不常驻内存）。
func (s *Store) Get(traceID string) (*TraceEntry, bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	e, ok := s.byID[strings.ToLower(strings.TrimSpace(traceID))]
	if !ok {
		return nil, false
	}
	if s.cacheDir != "" {
		if full, dok := s.readDisk(e.TraceID); dok {
			return full, true
		}
	}
	cp := cloneEntry(e, true)
	return &cp, true
}

func (s *Store) purgeExpiredLocked(now time.Time) {
	cutoff := now.Add(-EntryRetention)
	kept := s.entries[:0]
	for _, e := range s.entries {
		if e.UpdatedAt.Before(cutoff) {
			delete(s.byID, strings.ToLower(e.TraceID))
			s.removeDiskFileLocked(e.TraceID)
			continue
		}
		kept = append(kept, e)
	}
	clear(s.entries[len(kept):])
	s.entries = kept
}

func (s *Store) trimLocked() {
	for len(s.entries) > MaxEntryCount {
		idx := len(s.entries) - 1
		last := s.entries[idx]
		delete(s.byID, strings.ToLower(last.TraceID))
		s.removeDiskFileLocked(last.TraceID)
		s.entries[idx] = nil
		s.entries = s.entries[:idx]
	}
}

func (s *Store) purgeOrphanDiskFilesLocked(now time.Time) {
	if s.cacheDir == "" {
		return
	}
	ents, err := os.ReadDir(s.cacheDir)
	if err != nil {
		return
	}
	cutoff := now.Add(-EntryRetention)
	for _, ent := range ents {
		if ent.IsDir() {
			continue
		}
		name := ent.Name()
		fullPath := filepath.Join(s.cacheDir, name)
		if strings.HasSuffix(name, ".tmp") {
			if info, serr := ent.Info(); serr == nil && info.ModTime().Before(now.Add(-5*time.Minute)) {
				_ = os.Remove(fullPath)
			}
			continue
		}
		if !strings.HasSuffix(name, ".json.gz") {
			continue
		}
		tid := strings.ToLower(strings.TrimSuffix(name, ".json.gz"))
		if _, tracked := s.byID[tid]; !tracked {
			if info, serr := ent.Info(); serr == nil && info.ModTime().Before(cutoff) {
				_ = os.Remove(fullPath)
			}
		}
	}
}

func (s *Store) enforceDiskQuotaLocked() {
	if s.cacheDir == "" || s.maxDiskBytes <= 0 {
		return
	}
	ents, err := os.ReadDir(s.cacheDir)
	if err != nil {
		return
	}
	type diskFile struct {
		path    string
		traceID string
		size    int64
		mod     time.Time
	}
	var files []diskFile
	var total int64
	for _, ent := range ents {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json.gz") {
			continue
		}
		info, serr := ent.Info()
		if serr != nil {
			continue
		}
		sz := info.Size()
		total += sz
		files = append(files, diskFile{
			path:    filepath.Join(s.cacheDir, ent.Name()),
			traceID: strings.ToLower(strings.TrimSuffix(ent.Name(), ".json.gz")),
			size:    sz,
			mod:     info.ModTime(),
		})
	}
	if total <= s.maxDiskBytes {
		return
	}
	sort.Slice(files, func(i, j int) bool { return files[i].mod.Before(files[j].mod) })
	evicted := 0
	for _, f := range files {
		if total <= s.maxDiskBytes {
			break
		}
		if err := os.Remove(f.path); err == nil {
			total -= f.size
			evicted++
			delete(s.byID, f.traceID)
			for i := 0; i < len(s.entries); i++ {
				if strings.EqualFold(s.entries[i].TraceID, f.traceID) {
					s.entries = append(s.entries[:i], s.entries[i+1:]...)
					break
				}
			}
		}
	}
	if evicted > 0 {
		s.log().Info("trace: 磁盘缓存超过配额已自动清理最旧追踪记录",
			"evicted", evicted, "remainingBytes", total, "quotaBytes", s.maxDiskBytes)
	}
}

func cloneEntry(e *TraceEntry, unpackBodies bool) TraceEntry {
	cp := *e
	cp.reqBodyGz = nil
	cp.respBodyGz = nil
	if unpackBodies {
		cp.RequestBody = unpackBody(e.RequestBody, e.reqBodyGz)
		cp.ResponseBody = unpackBody(e.ResponseBody, e.respBodyGz)
	}
	if e.Attempts != nil {
		cp.Attempts = make([]TraceAttempt, len(e.Attempts))
		for i, att := range e.Attempts {
			attCopy := att
			attCopy.prepBodyGz = nil
			attCopy.respBodyGz = nil
			if unpackBodies {
				attCopy.PreparedRequestBody = unpackBody(att.PreparedRequestBody, att.prepBodyGz)
				attCopy.ResponseBody = unpackBody(att.ResponseBody, att.respBodyGz)
			}
			cp.Attempts[i] = attCopy
		}
	}
	return cp
}

func packBody(s string) (string, []byte) {
	if len(s) < bodyCompressMinLen {
		return s, nil
	}
	var buf bytes.Buffer
	gw, err := gzip.NewWriterLevel(&buf, gzip.BestSpeed)
	if err != nil {
		return s, nil
	}
	if _, err := io.WriteString(gw, s); err != nil {
		_ = gw.Close()
		return s, nil
	}
	if err := gw.Close(); err != nil {
		return s, nil
	}
	if buf.Len() >= len(s) {
		return s, nil
	}
	return "", buf.Bytes()
}

func unpackBody(plain string, gz []byte) string {
	if len(gz) == 0 {
		return plain
	}
	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		return plain
	}
	defer gr.Close()
	raw, err := io.ReadAll(gr)
	if err != nil {
		return plain
	}
	return string(raw)
}

// RedactHeaders 拷贝请求头并对敏感鉴权/凭据头脱敏，防止 AccessKey、上游 API Key 或 OAuth Token 泄露。
func RedactHeaders(headers map[string]string) map[string]string {
	copied := make(map[string]string, len(headers))
	for k, v := range headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		if isSensitiveHeaderName(k) {
			copied[k] = "[REDACTED]"
			continue
		}
		copied[k] = v
	}
	return copied
}

func isSensitiveHeaderName(name string) bool {
	lk := strings.ToLower(strings.TrimSpace(name))
	switch lk {
	case "authorization", "proxy-authorization", "x-api-key", "x-goog-api-key",
		"cookie", "set-cookie", "x-auth-token", "api-key", "x-access-token":
		return true
	}
	return strings.Contains(lk, "secret") || strings.Contains(lk, "token") || strings.Contains(lk, "password") || strings.Contains(lk, "apikey") || strings.Contains(lk, "api-key")
}

// CapBody 按字符数无额外 []rune 分配地截断超出 MaxStoredBodyChars（4 MiB）的报文并附带截断说明。
func CapBody(body string) string {
	if len(body) <= MaxStoredBodyChars {
		// 字节数已 <= 上限，字符数必然 <= 上限（零扫描零分配快速路径）
		return body
	}
	runeCount := 0
	cutByteIdx := -1
	for i := range body {
		if runeCount == MaxStoredBodyChars {
			cutByteIdx = i
		}
		runeCount++
	}
	if cutByteIdx < 0 || runeCount <= MaxStoredBodyChars {
		return body
	}
	return body[:cutByteIdx] + "\n... [跟踪存储截断：原始 " + intToString(runeCount) + " 字符，保留 " + intToString(MaxStoredBodyChars) + "；可检查诊断 dump（也可能截断或未保存）]"
}

// SummarizeBody 保留 JSON 结构仅收缩超过 200 字符的长字符串（非 JSON 原样返回）。
func SummarizeBody(body string) string {
	if strings.TrimSpace(body) == "" {
		return ""
	}
	var root any
	if json.Unmarshal([]byte(body), &root) != nil {
		return body
	}
	root = summarizeAny(root)
	b, err := json.MarshalIndent(root, "", "  ")
	if err != nil {
		return body
	}
	return string(b)
}

func summarizeAny(v any) any {
	switch x := v.(type) {
	case string:
		if len(x) <= 200 {
			return x
		}
		n := utf8.RuneCountInString(x)
		if n <= 200 {
			return x
		}
		runes := []rune(x)
		return string(runes[:100]) + "…(省略" + intToString(len(runes)-120) + "字符)" + string(runes[len(runes)-20:])
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = summarizeAny(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, item := range x {
			out[i] = summarizeAny(item)
		}
		return out
	default:
		return v
	}
}

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	hx := hex.EncodeToString(b[:])
	return hx[0:8] + "-" + hx[8:12] + "-" + hx[12:16] + "-" + hx[16:20] + "-" + hx[20:32]
}

func intToString(v int) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var buf [20]byte
	i := len(buf)
	for v > 0 {
		i--
		buf[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
