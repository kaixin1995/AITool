package trace

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	AdminPrefix = "/api/admin/developer/invocations"
	PluginID    = "aitool.devtools.trace"
	hookKeyID   = "devtools.trace.id"
)

// ConcurrencyEntry 并发占用解耦视图。
type ConcurrencyEntry struct {
	SiteID        string
	ConcurrencyKey string
	ModelName     string
	ActiveCount   int
	Max           int
	QueueCount    int
	LastSeenAt    time.Time
}

// CircuitStateView 熔断状态解耦视图。
type CircuitStateView struct {
	KeyBytes     [16]byte
	CircuitKey   string
	IsBlocked    bool
	BlockedUntil *time.Time
	FailureCount int
	SiteName     string
	SiteModel    string
}

// ConcurrencyReader 并发池观测端口（由 proxywiring 适配 proxy/core.ConcurrencyLimiter）。
type ConcurrencyReader interface {
	ListRecent() []ConcurrencyEntry
}

// CircuitManager 熔断读写端口（由 proxywiring 适配 proxy/core.CircuitStore）。
type CircuitManager interface {
	ListStates() []CircuitStateView
	ResetByKey(key [16]byte) bool
	ResetAll() int
}

// Deps trace 子插件依赖。
type Deps struct {
	Reader      *sql.DB
	Metadata    *metadata.Cache
	Concurrency ConcurrencyReader
	Circuits    CircuitManager
	Store       *Store
	CacheDir    string
	Logger      *slog.Logger
}

// AdminAPI 开发者调用追踪/初始化/并发/熔断端点。
type AdminAPI struct {
	d Deps
}

func (a *AdminAPI) Mount(r chi.Router) {
	r.Get("/init", a.getInit)
	r.Get("/list", a.getList)
	r.Get("/{traceId}", a.getDetail)
	r.Get("/concurrency", a.getConcurrency)
	r.Get("/circuit-breaker", a.getCircuitBreaker)
	r.Post("/circuit-breaker/{circuitKey}/reset", a.resetCircuitBreaker)
	r.Post("/circuit-breaker/reset-all", a.resetAllCircuitBreakers)
}

func (a *AdminAPI) readRuntimeSettings(ctx context.Context) (*domain.SystemRuntimeSettings, bool) {
	if a.d.Metadata != nil {
		if rt, err := a.d.Metadata.GetRuntimeSettings(ctx); err == nil && rt != nil {
			return rt, true
		}
	}
	return nil, false
}

func (a *AdminAPI) traceEnabled(ctx context.Context) bool {
	if a.d.Metadata == nil {
		return true
	}
	rt, ok := a.readRuntimeSettings(ctx)
	if !ok {
		return false
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperTraceEnabled
}

func (a *AdminAPI) devEnabled(ctx context.Context) (*domain.SystemRuntimeSettings, bool) {
	if a.d.Metadata == nil {
		return &domain.SystemRuntimeSettings{DeveloperFeaturesEnabled: true, DeveloperTraceEnabled: true}, true
	}
	rt, ok := a.readRuntimeSettings(ctx)
	if !ok {
		return nil, false
	}
	return rt, rt.DeveloperFeaturesEnabled
}

func (a *AdminAPI) getInit(w http.ResponseWriter, r *http.Request) {
	rt, ok := a.devEnabled(r.Context())
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	entries := a.d.Store.ListMeta()
	if len(entries) > MaxDisplayCount {
		entries = entries[:MaxDisplayCount]
	}
	failed, pending := countSummary(entries)

	var models []metadata.DeveloperDebugModel
	if a.d.Metadata != nil {
		models, _ = a.d.Metadata.GetDeveloperDebugModels(r.Context())
	}
	if models == nil {
		models = []metadata.DeveloperDebugModel{}
	}
	var defOpenAI, defAnthro string
	for _, m := range models {
		if defOpenAI == "" && m.CanUseOpenAI {
			defOpenAI = m.ModelName
		}
		if defAnthro == "" && m.CanUseAnthropic {
			defAnthro = m.ModelName
		}
	}
	scheme := "http"
	if r.TLS != nil || strings.EqualFold(r.Header.Get("X-Forwarded-Proto"), "https") {
		scheme = "https"
	}

	writeOK(w, map[string]any{
		"totalCount":            len(entries),
		"failedCount":           failed,
		"pendingCount":          pending,
		"defaultBaseUrl":        scheme + "://" + r.Host,
		"models":                models,
		"defaultOpenAiModel":    defOpenAI,
		"defaultAnthropicModel": defAnthro,
		"tabs": map[string]bool{
			"invocations":         rt.DeveloperTraceEnabled,
			"diagnosticDumps":     rt.DeveloperFailureDumpEnabled,
			"simulator":           rt.DeveloperSimulatorEnabled,
			"protocolDiagnostics": rt.DeveloperProtocolDiagnosticsEnabled,
			"sqlMigrations":       rt.DeveloperSqlMigrationsEnabled,
			"proxyProfiles":       rt.DeveloperProxyProfilesEnabled,
		},
	}, "")
}

func (a *AdminAPI) getList(w http.ResponseWriter, r *http.Request) {
	if !a.traceEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	page, _ := strconv.Atoi(r.URL.Query().Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(r.URL.Query().Get("pageSize"))
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}

	entries := a.d.Store.ListMeta()
	if len(entries) > MaxDisplayCount {
		entries = entries[:MaxDisplayCount]
	}
	failedCount, pendingCount := countSummary(entries)
	totalPages := 0
	if len(entries) > 0 {
		totalPages = (len(entries) + pageSize - 1) / pageSize
	}
	currentPage := 1
	if totalPages > 0 {
		currentPage = page
		if currentPage > totalPages {
			currentPage = totalPages
		}
	}
	start := (currentPage - 1) * pageSize
	end := start + pageSize
	if start > len(entries) {
		start = len(entries)
	}
	if end > len(entries) {
		end = len(entries)
	}

	type summaryItem struct {
		TraceID             string     `json:"traceId"`
		CreatedAt           time.Time  `json:"createdAt"`
		Source              string     `json:"source"`
		ProtocolType        string     `json:"protocolType"`
		RequestPath         string     `json:"requestPath"`
		RequestModel        string     `json:"requestModel"`
		TargetSiteID        *string    `json:"targetSiteId"`
		TargetSiteName      string     `json:"targetSiteName"`
		AttemptedModel      string     `json:"attemptedModel"`
		Status              string     `json:"status"`
		Stage               string     `json:"stage,omitempty"`
		StageStartedAt      *time.Time `json:"stageStartedAt,omitempty"`
		StatusCode          int        `json:"statusCode"`
		TotalDurationMs     int64      `json:"totalDurationMs"`
		AttemptCount        int        `json:"attemptCount"`
		SuccessAttemptCount int        `json:"successAttemptCount"`
		FailedAttemptCount  int        `json:"failedAttemptCount"`
		PendingAttemptCount int        `json:"pendingAttemptCount"`
	}
	items := make([]summaryItem, 0, end-start)
	for _, e := range entries[start:end] {
		proto := e.ProtocolType
		if proto == "" {
			proto = e.UpstreamProtocolType
		}
		var sucA, failA, pendA int
		for _, att := range e.Attempts {
			if att.Status == "success" {
				sucA++
			} else if att.Status == "pending" {
				pendA++
			} else {
				failA++
			}
		}
		items = append(items, summaryItem{
			TraceID:             e.TraceID,
			CreatedAt:           e.CreatedAt,
			Source:              e.Source,
			ProtocolType:        proto,
			RequestPath:         e.RequestPath,
			RequestModel:        e.RequestModel,
			TargetSiteID:        e.TargetSiteID,
			TargetSiteName:      e.TargetSiteName,
			AttemptedModel:      e.AttemptedModel,
			Status:              e.Status,
			Stage:               e.Stage,
			StageStartedAt:      e.StageStartedAt,
			StatusCode:          e.StatusCode,
			TotalDurationMs:     e.TotalDurationMs,
			AttemptCount:        len(e.Attempts),
			SuccessAttemptCount: sucA,
			FailedAttemptCount:  failA,
			PendingAttemptCount: pendA,
		})
	}
	writeOK(w, map[string]any{
		"page":         currentPage,
		"pageSize":     pageSize,
		"totalPages":   totalPages,
		"totalCount":   len(entries),
		"failedCount":  failedCount,
		"pendingCount": pendingCount,
		"entries":      items,
	}, "")
}

func (a *AdminAPI) getDetail(w http.ResponseWriter, r *http.Request) {
	if !a.traceEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	id := chi.URLParam(r, "traceId")
	if !mvcbind.IsValidGuid(id) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	entry, ok := a.d.Store.Get(id)
	if !ok {
		writeFail(w, http.StatusNotFound, "调用记录不存在或已过期", "trace_not_found")
		return
	}
	summarize := strings.EqualFold(r.URL.Query().Get("summarize"), "true")
	proto := entry.ProtocolType
	if proto == "" {
		proto = entry.UpstreamProtocolType
	}
	reqBody := entry.RequestBody
	respBody := entry.ResponseBody
	if summarize {
		reqBody = SummarizeBody(reqBody)
		respBody = SummarizeBody(respBody)
	}
	attempts := make([]TraceAttempt, 0, len(entry.Attempts))
	for _, att := range entry.Attempts {
		if summarize {
			att.PreparedRequestBody = SummarizeBody(att.PreparedRequestBody)
			att.ResponseBody = SummarizeBody(att.ResponseBody)
		}
		attempts = append(attempts, att)
	}
	writeOK(w, map[string]any{
		"traceId":                entry.TraceID,
		"requestId":              entry.RequestID,
		"createdAt":              entry.CreatedAt,
		"updatedAt":              entry.UpdatedAt,
		"source":                 entry.Source,
		"userAgent":              entry.UserAgent,
		"clientIp":               entry.ClientIP,
		"protocolType":           proto,
		"requestPath":            entry.RequestPath,
		"requestModel":           entry.RequestModel,
		"requestHeaders":         RedactHeaders(entry.RequestHeaders),
		"preparedRequestHeaders": RedactHeaders(entry.PreparedRequestHeaders),
		"requestBody":            reqBody,
		"targetSiteId":           entry.TargetSiteID,
		"targetSiteName":         entry.TargetSiteName,
		"attemptedModel":         entry.AttemptedModel,
		"status":                 entry.Status,
		"stage":                  entry.Stage,
		"stageStartedAt":         entry.StageStartedAt,
		"statusCode":             entry.StatusCode,
		"errorMessage":           entry.ErrorMessage,
		"responseBody":           respBody,
		"responseContentType":    entry.ResponseContentType,
		"isStreaming":            entry.IsStreaming,
		"totalDurationMs":        entry.TotalDurationMs,
		"inputTokens":            entry.InputTokens,
		"cachedTokens":           entry.CachedTokens,
		"outputTokens":           entry.OutputTokens,
		"attempts":               attempts,
	}, "")
}

func (a *AdminAPI) getConcurrency(w http.ResponseWriter, r *http.Request) {
	if !a.traceEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.d.Concurrency == nil {
		writeOK(w, map[string]any{"refreshedAt": time.Now(), "items": []any{}}, "")
		return
	}
	snaps := a.d.Concurrency.ListRecent()
	if len(snaps) == 0 {
		writeOK(w, map[string]any{"refreshedAt": time.Now(), "items": []any{}}, "")
		return
	}

	siteNames := map[string]string{}
	if a.d.Reader != nil {
		if rows, err := a.d.Reader.QueryContext(r.Context(), `SELECT Id, Name FROM Sites WHERE IsEnabled = 1`); err == nil {
			for rows.Next() {
				var id, name string
				if rows.Scan(&id, &name) == nil {
					siteNames[strings.ToLower(id)] = name
				}
			}
			_ = rows.Close()
		}
	}

	type view struct {
		SiteID         string    `json:"siteId"`
		ConcurrencyKey string    `json:"concurrencyKey"`
		ModelName      string    `json:"modelName"`
		SiteName       string    `json:"siteName"`
		ActiveCount    int       `json:"activeCount"`
		MaxConcurrency *int      `json:"maxConcurrency"`
		QueueCount     int       `json:"queueCount"`
		LastSeenAt     time.Time `json:"lastSeenAt"`
	}
	items := make([]view, 0, len(snaps))
	for _, s := range snaps {
		sn := siteNames[strings.ToLower(s.SiteID)]
		if sn == "" {
			sn = "-"
		}
		var maxPtr *int
		if s.Max > 0 {
			v := s.Max
			maxPtr = &v
		}
		items = append(items, view{
			SiteID:         s.SiteID,
			ConcurrencyKey: s.ConcurrencyKey,
			ModelName:      s.ModelName,
			SiteName:       sn,
			ActiveCount:    s.ActiveCount,
			MaxConcurrency: maxPtr,
			QueueCount:     s.QueueCount,
			LastSeenAt:     s.LastSeenAt,
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		if (items[i].QueueCount > 0) != (items[j].QueueCount > 0) {
			return items[i].QueueCount > 0
		}
		if items[i].QueueCount != items[j].QueueCount {
			return items[i].QueueCount > items[j].QueueCount
		}
		if aName, bName := strings.ToLower(items[i].SiteName), strings.ToLower(items[j].SiteName); aName != bName {
			return aName < bName
		}
		return strings.ToLower(items[i].ModelName) < strings.ToLower(items[j].ModelName)
	})
	writeOK(w, map[string]any{"refreshedAt": time.Now(), "items": items}, "")
}

func (a *AdminAPI) getCircuitBreaker(w http.ResponseWriter, r *http.Request) {
	if !a.traceEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if a.d.Circuits == nil {
		writeOK(w, map[string]any{"routes": []any{}}, "")
		return
	}
	states := a.d.Circuits.ListStates()
	if len(states) == 0 {
		writeOK(w, map[string]any{"routes": []any{}}, "")
		return
	}

	targetByKey := map[[16]byte]*metadata.RouteTarget{}
	if a.d.Metadata != nil {
		targets, _ := a.d.Metadata.GetAllRouteTargets(r.Context())
		for _, t := range targets {
			if _, exists := targetByKey[t.CircuitKey]; !exists {
				targetByKey[t.CircuitKey] = t
			}
		}
	}

	now := time.Now()
	routes := make([]map[string]any, 0, len(states))
	for _, st := range states {
		var remSec *int
		if st.BlockedUntil != nil && st.BlockedUntil.After(now) {
			secs := int(st.BlockedUntil.Sub(now).Seconds() + 0.999)
			if secs < 0 {
				secs = 0
			}
			remSec = &secs
		}
		if tgt, ok := targetByKey[st.KeyBytes]; ok {
			var keyIDPtr *string
			if tgt.SiteKeyId != "" {
				v := tgt.SiteKeyId
				keyIDPtr = &v
			}
			routes = append(routes, map[string]any{
				"routeId":           tgt.RouteId,
				"circuitKey":        st.CircuitKey,
				"entryName":         tgt.ExternalModelName,
				"upstreamModelName": tgt.UpstreamModelName,
				"siteName":          tgt.SiteName,
				"siteKeyId":         keyIDPtr,
				"isBlocked":         st.IsBlocked,
				"failureCount":      st.FailureCount,
				"blockedUntil":      st.BlockedUntil,
				"remainingSeconds":  remSec,
			})
			continue
		}
		entryName := st.SiteModel
		if entryName == "" {
			entryName = "(候选已移除)"
		}
		routes = append(routes, map[string]any{
			"routeId":           "00000000-0000-0000-0000-000000000000",
			"circuitKey":        st.CircuitKey,
			"entryName":         entryName,
			"upstreamModelName": "",
			"siteName":          st.SiteName,
			"siteKeyId":         nil,
			"isBlocked":         st.IsBlocked,
			"failureCount":      st.FailureCount,
			"blockedUntil":      st.BlockedUntil,
			"remainingSeconds":  remSec,
		})
	}
	writeOK(w, map[string]any{"routes": routes}, "")
}

func (a *AdminAPI) resetCircuitBreaker(w http.ResponseWriter, r *http.Request) {
	if !a.traceEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	ck := strings.TrimSpace(chi.URLParam(r, "circuitKey"))
	if a.d.Circuits == nil || ck == "" {
		writeOK(w, map[string]any{"circuitKey": ck, "reset": false}, "该路由未被熔断")
		return
	}
	for _, st := range a.d.Circuits.ListStates() {
		if strings.EqualFold(st.CircuitKey, ck) {
			removed := a.d.Circuits.ResetByKey(st.KeyBytes)
			msg := "该路由未被熔断"
			if removed {
				msg = "已解除熔断"
			}
			writeOK(w, map[string]any{"circuitKey": ck, "reset": removed}, msg)
			return
		}
	}
	writeOK(w, map[string]any{"circuitKey": ck, "reset": false}, "该路由未被熔断")
}

func (a *AdminAPI) resetAllCircuitBreakers(w http.ResponseWriter, r *http.Request) {
	if !a.traceEnabled(r.Context()) {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	cnt := 0
	if a.d.Circuits != nil {
		cnt = a.d.Circuits.ResetAll()
	}
	writeOK(w, map[string]any{"resetCount": cnt}, fmt.Sprintf("已解除 %d 条路由的熔断", cnt))
}

func countSummary(entries []TraceEntry) (failed, pending int) {
	for _, e := range entries {
		isFail := e.Status != "success" && e.Status != "pending"
		isPend := e.Status == "pending"
		for _, att := range e.Attempts {
			if att.Status != "success" && att.Status != "pending" {
				isFail = true
			}
			if att.Status == "pending" {
				isPend = true
			}
		}
		if isFail {
			failed++
		}
		if isPend {
			pending++
		}
	}
	return failed, pending
}

// TraceHook 实现 pluginsdk.ProxyLifecycleHook，接入 CompiledPipeline 热路径。
type TraceHook struct {
	pluginsdk.HookBase
	Store    *Store
	Metadata *metadata.Cache
}

const hookKeyAttemptID = "devtools.trace.attempt_id"

func (h *TraceHook) Name() string { return PluginID }

func (h *TraceHook) enabled(ctx context.Context) bool {
	if h.Metadata == nil {
		return true
	}
	rt, err := h.Metadata.GetRuntimeSettings(ctx)
	if err != nil || rt == nil {
		return false
	}
	return rt.DeveloperFeaturesEnabled && rt.DeveloperTraceEnabled
}

func (h *TraceHook) OnRequestReceived(ctx context.Context, hc *pluginsdk.HookContext) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if h.Store == nil || hc == nil || hc.Envelope == nil || !h.enabled(ctx) {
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
	id := h.Store.AddRequest(TraceRequest{
		RequestID:      hc.RequestID,
		Source:         hc.Envelope.Source,
		UserAgent:      hc.Envelope.Headers.Get("User-Agent"),
		ClientIP:       hc.Envelope.RemoteAddr,
		ProtocolType:   string(hc.Envelope.ClientProtocol),
		RequestPath:    reqPath,
		RequestModel:   hc.Envelope.Model,
		RequestBody:    string(hc.Envelope.RawBody),
		RequestHeaders: hdrs,
	})
	hc.Values[hookKeyID] = id
	return pluginsdk.DecisionContinue, nil
}

func (h *TraceHook) BeforeUpstreamSend(_ context.Context, hc *pluginsdk.HookContext, req *pluginsdk.UpstreamSendRequest) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if h.Store == nil || hc == nil || req == nil {
		return pluginsdk.DecisionContinue, nil
	}
	if id, _ := hc.Values[hookKeyID].(string); id != "" {
		siteID, _ := req.Values["targetSiteId"].(string)
		siteName, _ := req.Values["targetSiteName"].(string)
		modelName, _ := req.Values["attemptedModel"].(string)
		upProto, _ := req.Values["upstreamProtocol"].(string)
		fwdMode, _ := req.Values["forwardingMode"].(string)
		flatHdrs := map[string]string{}
		for k, vs := range req.Header {
			if len(vs) > 0 {
				flatHdrs[k] = strings.Join(vs, ", ")
			}
		}
		attID := h.Store.BeginAttempt(id, TraceAttempt{
			TargetSiteID:           siteID,
			TargetSiteName:         siteName,
			AttemptedModel:         modelName,
			ForwardingMode:         fwdMode,
			UpstreamProtocolType:   upProto,
			Status:                 "pending",
			PreparedRequestBody:    string(req.Body),
			PreparedRequestHeaders: flatHdrs,
		})
		hc.Values[hookKeyAttemptID] = attID
	}
	return pluginsdk.DecisionContinue, nil
}

func (h *TraceHook) OnUpstreamResponseHead(_ context.Context, hc *pluginsdk.HookContext, _ int, _ http.Header) (pluginsdk.HookDecision, *pluginsdk.GatewayError) {
	if h.Store == nil || hc == nil {
		return pluginsdk.DecisionContinue, nil
	}
	id, _ := hc.Values[hookKeyID].(string)
	if id == "" {
		return pluginsdk.DecisionContinue, nil
	}
	if raw, ok := hc.Values["devtools.trace.attempt"].(map[string]any); ok && raw != nil {
		str := func(k string) string { v, _ := raw[k].(string); return v }
		i64 := func(k string) int64 {
			switch v := raw[k].(type) {
			case int64:
				return v
			case int:
				return int64(v)
			}
			return 0
		}
		i32 := func(k string) int {
			switch v := raw[k].(type) {
			case int:
				return v
			case int64:
				return int(v)
			}
			return 0
		}
		bVal := func(k string) bool { v, _ := raw[k].(bool); return v }
		hdrs, _ := raw["preparedRequestHeaders"].(map[string]string)
		attID, _ := hc.Values[hookKeyAttemptID].(string)
		delete(hc.Values, hookKeyAttemptID)
		h.Store.CompleteAttempt(id, attID, TraceAttempt{
			AttemptID:              attID,
			TargetSiteID:           str("targetSiteId"),
			TargetSiteName:         str("targetSiteName"),
			AttemptedModel:         str("attemptedModel"),
			ForwardingMode:         str("forwardingMode"),
			UpstreamProtocolType:   str("upstreamProtocolType"),
			Status:                 str("status"),
			StatusCode:             i32("statusCode"),
			ErrorMessage:           str("errorMessage"),
			PreparedRequestBody:    str("preparedRequestBody"),
			PreparedRequestHeaders: hdrs,
			ResponseBody:           str("responseBody"),
			ResponseContentType:    str("responseContentType"),
			IsStreaming:            bVal("isStreaming"),
			InputTokens:            i64("inputTokens"),
			CachedTokens:           i64("cachedTokens"),
			OutputTokens:           i64("outputTokens"),
			TotalDurationMs:        i64("totalDurationMs"),
		})
	}
	return pluginsdk.DecisionContinue, nil
}

func (h *TraceHook) OnRequestFinished(_ context.Context, hc *pluginsdk.HookContext, out *pluginsdk.RequestOutcome) {
	if h.Store == nil || hc == nil || out == nil {
		return
	}
	id, _ := hc.Values[hookKeyID].(string)
	if id == "" {
		return
	}
	status := "failed"
	if out.Success {
		status = "success"
	} else if out.Canceled {
		status = "canceled"
	}
	respBody, _ := hc.Values["devtools.final_response_body"].(string)
	contentType, _ := hc.Values["devtools.content_type"].(string)
	if contentType == "" {
		contentType = "application/json"
	}
	isStreaming, _ := hc.Values["devtools.is_streaming"].(bool)
	h.Store.CompleteRequest(id, status, out.StatusCode, out.ErrorMessage, respBody, contentType, isStreaming, out.DurationMs, out.InputTokens, out.CachedTokens, out.OutputTokens)
}

func writeOK(w http.ResponseWriter, data any, msg string) {
	if msg == "" {
		writeJSON(w, http.StatusOK, domain.OK[any](data))
		return
	}
	writeJSON(w, http.StatusOK, domain.OK[any](data, msg))
}

func writeFail(w http.ResponseWriter, status int, msg, code string) {
	writeJSON(w, status, domain.Failure(msg, code))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
