// Package usagelogs 实现用量日志检索汇总（G8.1）、路由回退事件监控与每日 03:00 日志清理插件。
package usagelogs

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/decimal"
	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/pricing"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	AdminUsageLogsPrefix     = "/api/admin/usage-logs"
	AdminRouteFallbackPrefix = "/api/admin/route-fallback"

	costBatchSize     = 1000
	fallbackSampleCap = 5000
)

// ListItemDTO 对齐 .NET UsageLogListItemDto 与 frontend/src/api/usageLogs.ts。
type ListItemDTO struct {
	ID                  string   `json:"id"`
	RequestID           string   `json:"requestId"`
	ProtocolType        string   `json:"protocolType"`
	RequestModel        string   `json:"requestModel"`
	AttemptedModel      string   `json:"attemptedModel"`
	SiteModelName       string   `json:"siteModelName"`
	Status              string   `json:"status"`
	Source              string   `json:"source"`
	SiteName            string   `json:"siteName"`
	AccessKeyName       string   `json:"accessKeyName"`
	RetryCount          int      `json:"retryCount"`
	RateLimitRetries    int      `json:"rateLimitRetries"`
	AttemptIndex        int      `json:"attemptIndex"`
	IsFinalResult       bool     `json:"isFinalResult"`
	FallbackTriggered   bool     `json:"fallbackTriggered"`
	ErrorMessage        string   `json:"errorMessage"`
	InputTokens         int64    `json:"inputTokens"`
	CachedTokens        int64    `json:"cachedTokens"`
	OutputTokens        int64    `json:"outputTokens"`
	TotalTokens         int64    `json:"totalTokens"`
	CostUsd             *float64 `json:"costUsd"`
	IsStreaming         bool     `json:"isStreaming"`
	IsStreamInterrupted bool     `json:"isStreamInterrupted"`
	FirstTokenLatencyMs int      `json:"firstTokenLatencyMs"`
	StreamDurationMs    int      `json:"streamDurationMs"`
	TotalDurationMs     int      `json:"totalDurationMs"`
	ReasoningEffort     string   `json:"reasoningEffort"`
	RequestedAt         string   `json:"requestedAt"`
}

// AttemptDTO 对齐 .NET UsageLogAttemptDto。
type AttemptDTO struct {
	ID                  string `json:"id"`
	AttemptIndex        int    `json:"attemptIndex"`
	RateLimitRetries    int    `json:"rateLimitRetries"`
	AttemptedModel      string `json:"attemptedModel"`
	ForwardingMode      string `json:"forwardingMode"`
	SiteModelName       string `json:"siteModelName"`
	SiteName            string `json:"siteName"`
	AccessKeyName       string `json:"accessKeyName"`
	Status              string `json:"status"`
	IsFinalResult       bool   `json:"isFinalResult"`
	FallbackTriggered   bool   `json:"fallbackTriggered"`
	ErrorMessage        string `json:"errorMessage"`
	InputTokens         int64  `json:"inputTokens"`
	CachedTokens        int64  `json:"cachedTokens"`
	OutputTokens        int64  `json:"outputTokens"`
	TotalTokens         int64  `json:"totalTokens"`
	IsStreaming         bool   `json:"isStreaming"`
	IsStreamInterrupted bool   `json:"isStreamInterrupted"`
	FirstTokenLatencyMs int    `json:"firstTokenLatencyMs"`
	StreamDurationMs    int    `json:"streamDurationMs"`
	TotalDurationMs     int    `json:"totalDurationMs"`
	ReasoningEffort     string `json:"reasoningEffort"`
	RequestedAt         string `json:"requestedAt"`
}

// RequestDetailDTO 对齐 .NET UsageLogRequestDetailDto。
type RequestDetailDTO struct {
	RequestID       string       `json:"requestId"`
	RequestModel    string       `json:"requestModel"`
	RouteEntry      string       `json:"routeEntry"`
	ProtocolType    string       `json:"protocolType"`
	ForwardingMode  string       `json:"forwardingMode"`
	ReasoningEffort string       `json:"reasoningEffort"`
	Attempts        []AttemptDTO `json:"attempts"`
}

// SummaryDTO 对齐 .NET UsageLogSummaryDto。
type SummaryDTO struct {
	TotalRequests  int     `json:"totalRequests"`
	FailedRequests int     `json:"failedRequests"`
	SuccessRate    float64 `json:"successRate"`
	TotalTokens    int64   `json:"totalTokens"`
	TotalCostUsd   float64 `json:"totalCostUsd"`
	MaxDurationMs  int     `json:"maxDurationMs"`
}

type queryFilter struct {
	Page         int
	PageSize     int
	RangeType    string
	StartTime    *time.Time
	EndTime      *time.Time
	SiteID       string
	AccessKeyID  string
	Source       string
	Status       string
	ModelKeyword string
	IsStreaming  *bool
}

// UsageLogsService 用量日志查询服务。
type UsageLogsService struct {
	Reader  *sql.DB
	Pricing *pricing.Service
	Now     func() time.Time
	Logger  *slog.Logger
}

func (s *UsageLogsService) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Mount 注册用量日志路由（/api/admin/usage-logs）。
func (s *UsageLogsService) Mount(r chi.Router) {
	r.Get("/filters", s.handleFilters)
	r.Get("/list", s.handleList)
	r.Get("/request-detail/{requestId}", s.handleRequestDetail)
	r.Get("/summary", s.handleSummary)
}

func (s *UsageLogsService) handleFilters(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type opt struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	var sites []domain.Site
	if err := storage.QueryAll(ctx, s.Reader, &sites, "1=1 ORDER BY Name ASC"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	var keys []domain.ProxyAccessKey
	if err := storage.QueryAll(ctx, s.Reader, &keys, "1=1 ORDER BY KeyName ASC"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	siteOpts := make([]opt, 0, len(sites))
	for _, x := range sites {
		siteOpts = append(siteOpts, opt{ID: x.Id, Name: x.Name})
	}
	keyOpts := make([]opt, 0, len(keys))
	for _, x := range keys {
		keyOpts = append(keyOpts, opt{ID: x.Id, Name: x.KeyName})
	}
	writeRawJSON(w, http.StatusOK, map[string]any{
		"sites":      siteOpts,
		"accessKeys": keyOpts,
	})
}

func (s *UsageLogsService) handleList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := parseUsageLogQuery(r)
	start, end := resolveTimeRange(s.now(), q.RangeType, q.StartTime, q.EndTime)
	where, args := buildWhere(q, start, end)

	var totalCount int
	if err := s.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM ProxyUsageLogs WHERE `+where, args...).Scan(&totalCount); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	totalPages := 0
	if totalCount > 0 {
		totalPages = (totalCount + q.PageSize - 1) / q.PageSize
	}
	page := 1
	if totalPages > 0 {
		page = q.Page
		if page < 1 {
			page = 1
		}
		if page > totalPages {
			page = totalPages
		}
	}

	sites, _ := loadSiteNames(ctx, s.Reader)
	accessKeys, _ := loadAccessKeyNames(ctx, s.Reader)
	siteModelMap, _ := loadSiteModelNameMap(ctx, s.Reader)
	if s.Pricing != nil {
		_ = s.Pricing.Catalog(ctx)
	}

	var rows []domain.ProxyUsageLog
	offset := (page - 1) * q.PageSize
	queryArgs := append(append([]any{}, args...), q.PageSize, offset)
	if err := storage.QueryAll(ctx, s.Reader, &rows, where+` ORDER BY RequestedAt DESC LIMIT ? OFFSET ?`, queryArgs...); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}

	items := make([]ListItemDTO, 0, len(rows))
	for _, row := range rows {
		var cost *float64
		if s.Pricing != nil {
			res := s.Pricing.CalculateCostUsd(row.AttemptedModel, row.RequestedAt.Time, int64(row.InputTokens), int64(row.CachedTokens), int64(row.OutputTokens))
			if res.CostUsd != nil {
				v := roundFloat(res.CostUsd.Float64(), 6)
				cost = &v
			}
		}
		items = append(items, ListItemDTO{
			ID:                  row.Id,
			RequestID:           row.RequestId,
			ProtocolType:        row.ProtocolType,
			RequestModel:        row.RequestModel,
			AttemptedModel:      row.AttemptedModel,
			SiteModelName:       resolveSiteModelName(siteModelMap, row.TargetSiteId, row.AttemptedModel),
			Status:              row.Status,
			Source:              row.Source,
			SiteName:            lookupOrDash(sites, row.TargetSiteId),
			AccessKeyName:       lookupOrDash(accessKeys, row.AccessKeyId),
			RetryCount:          row.RetryCount,
			RateLimitRetries:    row.RateLimitRetries,
			AttemptIndex:        row.AttemptIndex,
			IsFinalResult:       row.IsFinalResult,
			FallbackTriggered:   row.FallbackTriggered,
			ErrorMessage:        row.ErrorMessage,
			InputTokens:         int64(row.InputTokens),
			CachedTokens:        int64(row.CachedTokens),
			OutputTokens:        int64(row.OutputTokens),
			TotalTokens:         int64(row.TotalTokens),
			CostUsd:             cost,
			IsStreaming:         row.IsStreaming,
			IsStreamInterrupted: row.IsStreamInterrupted,
			FirstTokenLatencyMs: row.FirstTokenLatencyMs,
			StreamDurationMs:    row.StreamDurationMs,
			TotalDurationMs:     row.TotalDurationMs,
			ReasoningEffort:     row.ReasoningEffort,
			RequestedAt:         domain.FormatDbTimeJSON(row.RequestedAt.Time),
		})
	}
	writeRawJSON(w, http.StatusOK, map[string]any{
		"page":       page,
		"pageSize":   q.PageSize,
		"totalCount": totalCount,
		"totalPages": totalPages,
		"items":      items,
	})
}

func (s *UsageLogsService) handleRequestDetail(w http.ResponseWriter, r *http.Request) {
	reqID, ok := mvcbind.ParseGuid(chi.URLParam(r, "requestId"))
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	ctx := r.Context()
	var logs []domain.ProxyUsageLog
	if err := storage.QueryAll(ctx, s.Reader, &logs, `LOWER(RequestId) = LOWER(?) ORDER BY AttemptIndex ASC, RequestedAt ASC`, reqID); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	if len(logs) == 0 {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	sites, _ := loadSiteNames(ctx, s.Reader)
	accessKeys, _ := loadAccessKeyNames(ctx, s.Reader)
	siteModelMap, _ := loadSiteModelNameMap(ctx, s.Reader)

	fwdMode := ""
	effort := ""
	attempts := make([]AttemptDTO, 0, len(logs))
	for _, x := range logs {
		fm := derefStr(x.ForwardingMode)
		if fwdMode == "" && strings.TrimSpace(fm) != "" {
			fwdMode = fm
		}
		if effort == "" && strings.TrimSpace(x.ReasoningEffort) != "" {
			effort = x.ReasoningEffort
		}
		attempts = append(attempts, AttemptDTO{
			ID:                  x.Id,
			AttemptIndex:        x.AttemptIndex,
			RateLimitRetries:    x.RateLimitRetries,
			AttemptedModel:      x.AttemptedModel,
			ForwardingMode:      fm,
			SiteModelName:       resolveSiteModelName(siteModelMap, x.TargetSiteId, x.AttemptedModel),
			SiteName:            lookupOrDash(sites, x.TargetSiteId),
			AccessKeyName:       lookupOrDash(accessKeys, x.AccessKeyId),
			Status:              x.Status,
			IsFinalResult:       x.IsFinalResult,
			FallbackTriggered:   x.FallbackTriggered,
			ErrorMessage:        x.ErrorMessage,
			InputTokens:         int64(x.InputTokens),
			CachedTokens:        int64(x.CachedTokens),
			OutputTokens:        int64(x.OutputTokens),
			TotalTokens:         int64(x.TotalTokens),
			IsStreaming:         x.IsStreaming,
			IsStreamInterrupted: x.IsStreamInterrupted,
			FirstTokenLatencyMs: x.FirstTokenLatencyMs,
			StreamDurationMs:    x.StreamDurationMs,
			TotalDurationMs:     x.TotalDurationMs,
			ReasoningEffort:     x.ReasoningEffort,
			RequestedAt:         domain.FormatDbTimeJSON(x.RequestedAt.Time),
		})
	}
	writeRawJSON(w, http.StatusOK, RequestDetailDTO{
		RequestID:       reqID,
		RequestModel:    logs[0].RequestModel,
		RouteEntry:      logs[0].RequestModel,
		ProtocolType:    logs[0].ProtocolType,
		ForwardingMode:  fwdMode,
		ReasoningEffort: effort,
		Attempts:        attempts,
	})
}

func (s *UsageLogsService) handleSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	q := parseUsageLogQuery(r)
	start, end := resolveTimeRange(s.now(), q.RangeType, q.StartTime, q.EndTime)
	where, args := buildWhere(q, start, end)

	var totalCount, successReq, failedReq int
	var totalTokens int64
	var maxDuration int
	err := s.Reader.QueryRowContext(ctx,
		`SELECT COUNT(*),
		        COALESCE(SUM(CASE WHEN LOWER(Status)='success' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN LOWER(Status)='fail' THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(TotalTokens), 0),
		        COALESCE(MAX(TotalDurationMs), 0)
		 FROM ProxyUsageLogs WHERE `+where, args...,
	).Scan(&totalCount, &successReq, &failedReq, &totalTokens, &maxDuration)
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	var successRate float64
	if totalCount > 0 {
		successRate = math.Round(float64(successReq)*10000.0/float64(totalCount)) / 100.0
	}

	totalCost := decimal.Zero
	if totalCount > 0 && s.Pricing != nil {
		_ = s.Pricing.Catalog(ctx)
		offset := 0
		for {
			bArgs := append(append([]any{}, args...), costBatchSize, offset)
			rows, qerr := s.Reader.QueryContext(ctx,
				`SELECT AttemptedModel, RequestedAt, InputTokens, CachedTokens, OutputTokens
				 FROM ProxyUsageLogs WHERE `+where+` ORDER BY RequestedAt ASC, Id ASC LIMIT ? OFFSET ?`,
				bArgs...,
			)
			if qerr != nil {
				mvcbind.WriteInternalError(w)
				return
			}
			n := 0
			for rows.Next() {
				var model, reqAtStr string
				var inTok, cachTok, outTok int64
				if err := rows.Scan(&model, &reqAtStr, &inTok, &cachTok, &outTok); err == nil {
					if dt, perr := domain.ParseDbStoredText(reqAtStr); perr == nil {
						c := s.Pricing.CalculateCostUsd(model, dt.Time, inTok, cachTok, outTok)
						if c.CostUsd != nil {
							if sum, aerr := decimal.Add(totalCost, *c.CostUsd); aerr == nil {
								totalCost = sum
							}
						}
					}
				}
				n++
			}
			_ = rows.Close()
			if n < costBatchSize {
				break
			}
			offset += n
		}
	}
	writeRawJSON(w, http.StatusOK, SummaryDTO{
		TotalRequests:  totalCount,
		FailedRequests: failedReq,
		SuccessRate:    successRate,
		TotalTokens:    totalTokens,
		TotalCostUsd:   roundFloat(totalCost.Float64(), 6),
		MaxDurationMs:  maxDuration,
	})
}

func parseUsageLogQuery(r *http.Request) queryFilter {
	q := r.URL.Query()
	page, _ := strconv.Atoi(q.Get("page"))
	if page < 1 {
		page = 1
	}
	pageSize, _ := strconv.Atoi(q.Get("pageSize"))
	if pageSize <= 0 {
		pageSize = 20
	}
	if pageSize > 100 {
		pageSize = 100
	}
	rt := strings.TrimSpace(q.Get("rangeType"))
	if rt == "" {
		rt = "day"
	}
	f := queryFilter{
		Page:         page,
		PageSize:     pageSize,
		RangeType:    strings.ToLower(rt),
		StartTime:    parseTimeOpt(q.Get("startTime")),
		EndTime:      parseTimeOpt(q.Get("endTime")),
		Source:       strings.TrimSpace(q.Get("source")),
		Status:       strings.TrimSpace(q.Get("status")),
		ModelKeyword: strings.TrimSpace(q.Get("modelKeyword")),
	}
	if sid := strings.TrimSpace(q.Get("siteId")); sid != "" {
		if g, ok := mvcbind.ParseGuid(sid); ok {
			f.SiteID = g
		} else {
			f.SiteID = sid
		}
	}
	if ak := strings.TrimSpace(q.Get("accessKeyId")); ak != "" {
		if g, ok := mvcbind.ParseGuid(ak); ok {
			f.AccessKeyID = g
		} else {
			f.AccessKeyID = ak
		}
	}
	if isStr := strings.TrimSpace(q.Get("isStreaming")); isStr != "" {
		if b, err := strconv.ParseBool(isStr); err == nil {
			f.IsStreaming = &b
		}
	}
	return f
}

func resolveTimeRange(now time.Time, rangeType string, startOpt, endOpt *time.Time) (time.Time, time.Time) {
	loc := now.Local()
	startOfToday := time.Date(loc.Year(), loc.Month(), loc.Day(), 0, 0, 0, 0, loc.Location())
	endOfToday := startOfToday.AddDate(0, 0, 1)
	if rangeType == "custom" {
		s := startOfToday
		if startOpt != nil {
			s = *startOpt
		}
		e := loc
		if endOpt != nil {
			e = *endOpt
		}
		if !e.After(s) {
			e = s.AddDate(0, 0, 1)
		}
		return s, e
	}
	daysFromMonday := (7 + int(loc.Weekday()) - int(time.Monday)) % 7
	switch rangeType {
	case "week":
		return startOfToday.AddDate(0, 0, -daysFromMonday), endOfToday
	case "month":
		return time.Date(loc.Year(), loc.Month(), 1, 0, 0, 0, 0, loc.Location()), endOfToday
	case "all":
		return time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), endOfToday.AddDate(10, 0, 0)
	default:
		return startOfToday, endOfToday
	}
}

func buildWhere(q queryFilter, start, end time.Time) (string, []any) {
	conds := []string{`RequestedAt >= ?`, `RequestedAt < ?`}
	args := []any{domain.FormatDbTime(start), domain.FormatDbTime(end)}
	if q.SiteID != "" {
		conds = append(conds, `LOWER(TargetSiteId) = LOWER(?)`)
		args = append(args, q.SiteID)
	}
	if q.AccessKeyID != "" {
		conds = append(conds, `LOWER(AccessKeyId) = LOWER(?)`)
		args = append(args, q.AccessKeyID)
	}
	if q.Source != "" {
		conds = append(conds, `Source = ?`)
		args = append(args, q.Source)
	}
	if q.Status != "" {
		conds = append(conds, `Status = ?`)
		args = append(args, q.Status)
	}
	if q.IsStreaming != nil {
		val := 0
		if *q.IsStreaming {
			val = 1
		}
		conds = append(conds, `IsStreaming = ?`)
		args = append(args, val)
	}
	if q.ModelKeyword != "" {
		kw := "%" + strings.ToLower(q.ModelKeyword) + "%"
		conds = append(conds, `(LOWER(AttemptedModel) LIKE ? OR LOWER(RequestModel) LIKE ?)`)
		args = append(args, kw, kw)
	}
	return strings.Join(conds, " AND "), args
}

func parseTimeOpt(raw string) *time.Time {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if dt, err := domain.ParseDbTime(raw); err == nil {
		t := dt.Time
		return &t
	}
	return nil
}

func loadSiteNames(ctx context.Context, r *sql.DB) (map[string]string, error) {
	rows, err := r.QueryContext(ctx, `SELECT Id, Name FROM Sites`)
	if err != nil {
		return map[string]string{}, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[strings.ToLower(id)] = name
		}
	}
	return out, rows.Err()
}

func loadAccessKeyNames(ctx context.Context, r *sql.DB) (map[string]string, error) {
	rows, err := r.QueryContext(ctx, `SELECT Id, KeyName FROM ProxyAccessKeys`)
	if err != nil {
		return map[string]string{}, err
	}
	defer rows.Close()
	out := map[string]string{}
	for rows.Next() {
		var id, name string
		if rows.Scan(&id, &name) == nil {
			out[strings.ToLower(id)] = name
		}
	}
	return out, rows.Err()
}

type siteModelKey struct {
	siteID        string
	upstreamModel string
}

func loadSiteModelNameMap(ctx context.Context, r *sql.DB) (map[siteModelKey]string, error) {
	rows, err := r.QueryContext(ctx, `SELECT SiteId, UpstreamModelName, SiteModelName FROM ProxyRouteRules ORDER BY Priority ASC`)
	if err != nil {
		return map[siteModelKey]string{}, err
	}
	defer rows.Close()
	out := map[siteModelKey]string{}
	for rows.Next() {
		var sid, um, sm string
		if rows.Scan(&sid, &um, &sm) == nil {
			k := siteModelKey{siteID: strings.ToLower(sid), upstreamModel: um}
			if _, exists := out[k]; !exists {
				out[k] = sm
			}
		}
	}
	return out, rows.Err()
}

func resolveSiteModelName(m map[siteModelKey]string, siteID, attemptedModel string) string {
	return m[siteModelKey{siteID: strings.ToLower(siteID), upstreamModel: attemptedModel}]
}

func lookupOrDash(m map[string]string, key string) string {
	if v, ok := m[strings.ToLower(key)]; ok && v != "" {
		return v
	}
	return "-"
}

func derefStr(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

func roundFloat(v float64, decimals int) float64 {
	pow := math.Pow(10, float64(decimals))
	return math.Round(v*pow) / pow
}

func writeRawJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
