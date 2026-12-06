// Package trace 实现开发者调用实时追踪、并发快照与熔断控制面板插件（G9.2 devtools.trace）。
package trace

import (
	"bytes"
	"compress/gzip"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	MaxEntryCount      = 40
	EntryRetention     = 20 * time.Minute
	MaxStoredBodyChars = 128 * 1024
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

// TraceEntry 单次请求完整跟踪条目（保留 20 分钟/最多 40 条）。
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

// Store 开发者实时调用追踪存储（有界 LRU + TTL + 完整请求头保留 + 128K 截断）。
type Store struct {
	mu      sync.Mutex
	entries []*TraceEntry // 最新在头部
	byID    map[string]*TraceEntry
	Now     func() time.Time
}

func NewStore() *Store {
	return &Store{
		byID: make(map[string]*TraceEntry, MaxEntryCount),
	}
}

func (s *Store) now() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// AddRequest 登记一条新进入的代理调用（返回 TraceID）。
func (s *Store) AddRequest(req TraceRequest) string {
	now := s.now()
	id := newGUID()
	reqPlain, reqGz := packBody(CapBody(req.RequestBody))
	entry := &TraceEntry{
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
		RequestBody:            reqPlain,
		reqBodyGz:              reqGz,
		RequestHeaders:         RedactHeaders(req.RequestHeaders),
		PreparedRequestHeaders: map[string]string{},
		Status:                 "pending",
		Stage:                  "received",
		StageStartedAt:         &now,
		Attempts:               []TraceAttempt{},
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	s.entries = append([]*TraceEntry{entry}, s.entries...)
	s.byID[id] = entry
	s.trimLocked()
	return id
}

// RecordPrepared 在转发给上游前补充准备后的请求体/头与目标站点归属。
func (s *Store) RecordPrepared(traceID, siteID, siteName, attemptedModel, upstreamProto string, prepBody string, prepHeaders http.Header) {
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
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	e, ok := s.byID[strings.ToLower(traceID)]
	if !ok {
		return
	}
	e.TargetSiteID = &siteID
	e.TargetSiteName = siteName
	e.AttemptedModel = attemptedModel
	e.UpstreamProtocolType = upstreamProto
	e.PreparedRequestHeaders = RedactHeaders(flat)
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
	att.PreparedRequestBody, att.prepBodyGz = packBody(CapBody(att.PreparedRequestBody))
	att.ResponseBody, att.respBodyGz = packBody(CapBody(att.ResponseBody))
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
	e, ok := s.byID[strings.ToLower(traceID)]
	if !ok {
		return ""
	}
	e.Attempts = append(e.Attempts, att)
	e.TargetSiteID = &att.TargetSiteID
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
	att.PreparedRequestBody, att.prepBodyGz = packBody(CapBody(att.PreparedRequestBody))
	att.ResponseBody, att.respBodyGz = packBody(CapBody(att.ResponseBody))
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
	e, ok := s.byID[strings.ToLower(traceID)]
	if !ok {
		return
	}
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
	e.TargetSiteID = &att.TargetSiteID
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
	e, ok := s.byID[strings.ToLower(traceID)]
	if !ok {
		return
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

// List 返回全部活跃（未过期）调用追踪条目快照（最新在前，正文已透明解压）。
func (s *Store) List() []TraceEntry {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	out := make([]TraceEntry, 0, len(s.entries))
	for _, e := range s.entries {
		out = append(out, cloneEntry(e, true))
	}
	return out
}

// ListMeta 返回轻量列表快照（不解压大报文体，供追踪列表页高频轮询零解压开销）。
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

// PurgeExpired 主动清理超时过期条目（供空闲内存回收钩子调用）。
func (s *Store) PurgeExpired() {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
}

// Get 按 TraceID 查找详情（正文已透明解压）。
func (s *Store) Get(traceID string) (*TraceEntry, bool) {
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.purgeExpiredLocked(now)
	e, ok := s.byID[strings.ToLower(strings.TrimSpace(traceID))]
	if !ok {
		return nil, false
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
		s.entries[idx] = nil
		s.entries = s.entries[:idx]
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

// CapBody 截断超出 128K 的报文并附带完整截断说明（对齐 .NET CapBody）。
func CapBody(body string) string {
	n := utf8.RuneCountInString(body)
	if n <= MaxStoredBodyChars {
		return body
	}
	runes := []rune(body)
	return string(runes[:MaxStoredBodyChars]) + "\n... [跟踪存储截断：原始 " + intToString(n) + " 字符，保留 " + intToString(MaxStoredBodyChars) + "；可检查诊断 dump（也可能截断或未保存）]"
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
		runes := []rune(x)
		if len(runes) <= 200 {
			return x
		}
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
