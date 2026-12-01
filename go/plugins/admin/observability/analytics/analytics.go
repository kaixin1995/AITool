// Package analytics 实现多维可视化分析统计插件（G8.2）：SQLite 分批聚合、64 条 / 20s 缓存后台队列与 nearest-rank 百分位。
package analytics

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"math"
	"net/http"
	"sort"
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
	AdminRoutePrefix          = "/api/admin/analytics"
	analyticsLogBatchSize     = 1000
	maxBuckets                = 2000
	maxFallbackChainItems     = 20
	defaultSyncWaitBudget     = 120 * time.Millisecond
)

type queryParams struct {
	RangeType    string
	BucketType   string
	StartTime    *time.Time
	EndTime      *time.Time
	ProtocolType string
	ModelName    string
	Source       *string
	SiteID       *string
	AccessKeyID  *string
}

type bucketRange struct {
	Start time.Time
	End   time.Time
	Label string
}

type requestAggregate struct {
	RequestID         string
	FinalLog          domain.ProxyUsageLog
	HasFinal          bool
	FirstAttempt      domain.ProxyUsageLog
	HasFirst          bool
	MaxAttemptIndex   int
	FallbackTriggered bool
}

func (a *requestAggregate) add(log domain.ProxyUsageLog) {
	if !a.HasFinal || isPreferredFinal(log, a.FinalLog) {
		a.FinalLog = log
		a.HasFinal = true
	}
	if !a.HasFirst || isEarlierAttempt(log, a.FirstAttempt) {
		a.FirstAttempt = log
		a.HasFirst = true
	}
	if log.AttemptIndex > a.MaxAttemptIndex {
		a.MaxAttemptIndex = log.AttemptIndex
	}
	if log.FallbackTriggered {
		a.FallbackTriggered = true
	}
}

func isPreferredFinal(cand, cur domain.ProxyUsageLog) bool {
	if cand.IsFinalResult != cur.IsFinalResult {
		return cand.IsFinalResult
	}
	if cand.AttemptIndex != cur.AttemptIndex {
		return cand.AttemptIndex > cur.AttemptIndex
	}
	return cand.RequestedAt.Time.After(cur.RequestedAt.Time)
}

func isEarlierAttempt(cand, cur domain.ProxyUsageLog) bool {
	if cand.AttemptIndex != cur.AttemptIndex {
		return cand.AttemptIndex < cur.AttemptIndex
	}
	return cand.RequestedAt.Time.Before(cur.RequestedAt.Time)
}

// Service 分析统计服务。
type Service struct {
	Reader     *sql.DB
	Pricing    *pricing.Service
	Executor   *BackgroundExecutor
	Now        func() time.Time
	WaitBudget time.Duration // <=0 按默认（all=0, 其他=120ms；测试可设大）
	Logger     *slog.Logger
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Mount 注册 /api/admin/analytics 路由。
func (s *Service) Mount(r chi.Router) {
	r.Get("/options", s.handleOptions)
	r.Get("/dashboard", s.handleDashboard)
}

func (s *Service) handleOptions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	type siteOpt struct {
		SiteID   string `json:"siteId"`
		SiteName string `json:"siteName"`
	}
	type modelOpt struct {
		ModelName string `json:"modelName"`
	}
	type keyOpt struct {
		AccessKeyID    string `json:"accessKeyId"`
		AccessKeyLabel string `json:"accessKeyLabel"`
	}

	var sites []domain.Site
	if err := storage.QueryAll(ctx, s.Reader, &sites, "1=1 ORDER BY Name ASC"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	var models []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, s.Reader, &models, "IsEnabled = 1 ORDER BY ModelName ASC"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	var keys []domain.ProxyAccessKey
	if err := storage.QueryAll(ctx, s.Reader, &keys, "1=1 ORDER BY KeyName ASC"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}

	sOpts := make([]siteOpt, 0, len(sites))
	for _, x := range sites {
		sOpts = append(sOpts, siteOpt{SiteID: x.Id, SiteName: x.Name})
	}
	mOpts := make([]modelOpt, 0, len(models))
	for _, x := range models {
		mOpts = append(mOpts, modelOpt{ModelName: x.ModelName})
	}
	kOpts := make([]keyOpt, 0, len(keys))
	for _, x := range keys {
		kOpts = append(kOpts, keyOpt{AccessKeyID: x.Id, AccessKeyLabel: x.KeyName})
	}
	writeRawJSON(w, http.StatusOK, map[string]any{
		"sites":      sOpts,
		"models":     mOpts,
		"accessKeys": kOpts,
	})
}

func (s *Service) handleDashboard(w http.ResponseWriter, r *http.Request) {
	q := parseAnalyticsQuery(r)
	cacheKey := buildDashboardCacheKey(q)
	budget := s.resolveWaitBudget(q.RangeType)
	status, res, err := s.Executor.EnqueueOrGet(r.Context(), cacheKey, func(ctx context.Context) (any, error) {
		return s.buildDashboard(ctx, q)
	}, budget)
	if err != nil && status == StatusPending {
		mvcbind.WriteInternalError(w)
		return
	}
	switch status {
	case StatusReady:
		writeRawJSON(w, http.StatusOK, res)
	case StatusQueueFull:
		writeRawJSON(w, http.StatusTooManyRequests, map[string]any{
			"status":       "busy",
			"retryAfterMs": 2000,
			"message":      "统计队列繁忙，请稍后重试",
		})
	default:
		writeRawJSON(w, http.StatusAccepted, map[string]any{
			"status":       "pending",
			"retryAfterMs": 1200,
			"message":      "统计任务已进入后台队列",
		})
	}
}

func (s *Service) resolveWaitBudget(rangeType string) time.Duration {
	if s.WaitBudget > 0 {
		return s.WaitBudget
	}
	if strings.EqualFold(rangeType, "all") {
		return 0
	}
	return defaultSyncWaitBudget
}

func (s *Service) buildDashboard(ctx context.Context, q queryParams) (map[string]any, error) {
	siteNames, err := loadSiteNames(ctx, s.Reader)
	if err != nil {
		return nil, err
	}
	accessKeyNames, err := loadAccessKeyNames(ctx, s.Reader)
	if err != nil {
		return nil, err
	}
	now := s.now()
	startTime, endTime := resolveAnalyticsTimeRange(now, q.RangeType, q.StartTime, q.EndTime)
	if strings.EqualFold(q.RangeType, "all") {
		var earliest sql.NullString
		if qerr := s.Reader.QueryRowContext(ctx, `SELECT RequestedAt FROM ProxyUsageLogs ORDER BY RequestedAt ASC LIMIT 1`).Scan(&earliest); qerr == nil && earliest.Valid {
			if dt, perr := domain.ParseDbTime(earliest.String); perr == nil {
				startTime = dt.Time
			}
		}
	}
	bucketType := resolveBucketType(q.BucketType, q.RangeType, startTime, endTime)

	aggMap := map[string]*requestAggregate{}
	offset := 0
	for {
		var batch []domain.ProxyUsageLog
		if err := storage.QueryAll(ctx, s.Reader, &batch,
			`RequestedAt >= ? AND RequestedAt < ? ORDER BY RequestedAt ASC, Id ASC LIMIT ? OFFSET ?`,
			domain.FormatDbTime(startTime), domain.FormatDbTime(endTime), analyticsLogBatchSize, offset,
		); err != nil {
			return nil, err
		}
		if len(batch) == 0 {
			break
		}
		for _, log := range batch {
			key := strings.ToLower(log.RequestId)
			agg := aggMap[key]
			if agg == nil {
				agg = &requestAggregate{RequestID: log.RequestId}
				aggMap[key] = agg
			}
			agg.add(log)
		}
		offset += len(batch)
		if len(batch) < analyticsLogBatchSize {
			break
		}
	}

	var finalLogs []domain.ProxyUsageLog
	fallbackSet := map[string]struct{}{}
	var matchedAggs []*requestAggregate
	for _, agg := range aggMap {
		if !agg.HasFinal {
			continue
		}
		fl := agg.FinalLog
		if !matchesFilters(fl, q) {
			continue
		}
		finalLogs = append(finalLogs, fl)
		matchedAggs = append(matchedAggs, agg)
		if agg.FallbackTriggered || agg.MaxAttemptIndex > 1 {
			fallbackSet[strings.ToLower(agg.RequestID)] = struct{}{}
		}
	}

	buckets := buildBuckets(startTime, endTime, bucketType)
	bucketed := make([][]domain.ProxyUsageLog, len(buckets))
	for _, fl := range finalLogs {
		if idx := findBucketIndex(buckets, fl.RequestedAt.Time); idx >= 0 {
			bucketed[idx] = append(bucketed[idx], fl)
		}
	}

	if s.Pricing != nil {
		_ = s.Pricing.Catalog(ctx)
	}
	costs := make(map[string]pricing.UsageCost, len(finalLogs))
	for _, fl := range finalLogs {
		if s.Pricing != nil {
			costs[fl.Id] = s.Pricing.CalculateCostUsd(fl.AttemptedModel, fl.RequestedAt.Time, int64(fl.InputTokens), int64(fl.CachedTokens), int64(fl.OutputTokens))
		}
	}

	return map[string]any{
		"appliedFilter": map[string]any{
			"startTime":    startTime.UTC().Format(time.RFC3339Nano),
			"endTime":      endTime.UTC().Format(time.RFC3339Nano),
			"rangeType":    q.RangeType,
			"bucketType":   bucketType,
			"protocolType": q.ProtocolType,
			"modelName":    q.ModelName,
			"source":       q.Source,
			"siteId":       q.SiteID,
			"accessKeyId":  q.AccessKeyID,
		},
		"summary":                     buildSummary(finalLogs, len(fallbackSet), costs),
		"requestTrend":                buildRequestTrend(buckets, bucketed),
		"resultTrend":                 buildResultTrend(buckets, bucketed),
		"tokenTrend":                  buildTokenTrend(buckets, bucketed, costs),
		"durationTrend":               buildDurationTrend(buckets, bucketed),
		"fallbackTrend":               buildFallbackTrend(buckets, bucketed, fallbackSet),
		"siteDistribution":            buildSiteDistribution(finalLogs, siteNames, costs),
		"modelDistribution":           buildModelDistribution(finalLogs, costs),
		"modelCacheRatioDistribution": buildModelCacheRatio(finalLogs),
		"sourceBreakdown":             buildBreakdown(finalLogs, fallbackSet, costs, func(l domain.ProxyUsageLog) string { if strings.TrimSpace(l.Source) == "" { return "-" }; return strings.ToLower(strings.TrimSpace(l.Source)) }, resolveSourceLabel),
		"accessKeyBreakdown":          buildBreakdown(finalLogs, fallbackSet, costs, func(l domain.ProxyUsageLog) string { return strings.ToLower(l.AccessKeyId) }, func(k string) string { if v, ok := accessKeyNames[strings.ToLower(k)]; ok && strings.TrimSpace(v) != "" { return strings.TrimSpace(v) }; return "-" }),
		"protocolBreakdown":           buildBreakdown(finalLogs, fallbackSet, costs, func(l domain.ProxyUsageLog) string { return normalizeLabel(l.ProtocolType) }, func(k string) string { return k }),
		"failureReasonBreakdown":      buildFailureReasonBreakdown(finalLogs, fallbackSet, costs),
		"statusCodeBreakdown":         buildStatusCodeBreakdown(finalLogs, fallbackSet, costs),
		"fallbackChainDistribution":   buildFallbackChains(finalLogs, matchedAggs, fallbackSet, siteNames),
		"latencyPercentiles":          buildLatencyPercentiles(finalLogs),
	}, nil
}

func buildSummary(finalLogs []domain.ProxyUsageLog, fallbackCount int, costs map[string]pricing.UsageCost) map[string]any {
	total := len(finalLogs)
	var succ, fail int
	var inTok, cachedTok, outTok, totTok int64
	var sumDur, sumFirst int64
	totalCost := decimal.Zero
	for _, l := range finalLogs {
		if strings.EqualFold(l.Status, "success") {
			succ++
		} else {
			fail++
		}
		inTok += int64(l.InputTokens) + int64(l.CachedTokens)
		cachedTok += int64(l.CachedTokens)
		outTok += int64(l.OutputTokens)
		totTok += int64(l.TotalTokens)
		sumDur += int64(l.TotalDurationMs)
		sumFirst += int64(l.FirstTokenLatencyMs)
		if c, ok := costs[l.Id]; ok && c.CostUsd != nil {
			if sum, err := decimal.Add(totalCost, *c.CostUsd); err == nil {
				totalCost = sum
			}
		}
	}
	var sr, fr, avgDur, avgFirst float64
	if total > 0 {
		sr = roundF(float64(succ)*100/float64(total), 2)
		fr = roundF(float64(fail)*100/float64(total), 2)
		avgDur = roundF(float64(sumDur)/float64(total), 2)
		avgFirst = roundF(float64(sumFirst)/float64(total), 2)
	}
	return map[string]any{
		"totalRequests":              total,
		"successRequests":            succ,
		"failedRequests":             fail,
		"successRate":                sr,
		"failureRate":                fr,
		"totalInputTokens":           inTok,
		"totalCachedTokens":          cachedTok,
		"totalOutputTokens":          outTok,
		"totalTokens":                totTok,
		"totalCostUsd":               roundF(totalCost.Float64(), 6),
		"averageTotalDurationMs":     avgDur,
		"averageFirstTokenLatencyMs": avgFirst,
		"fallbackRequestCount":       fallbackCount,
	}
}

func buildRequestTrend(buckets []bucketRange, bucketed [][]domain.ProxyUsageLog) []map[string]any {
	out := make([]map[string]any, len(buckets))
	for i, b := range buckets {
		out[i] = map[string]any{"label": b.Label, "requestCount": len(bucketed[i])}
	}
	return out
}

func buildResultTrend(buckets []bucketRange, bucketed [][]domain.ProxyUsageLog) []map[string]any {
	out := make([]map[string]any, len(buckets))
	for i, b := range buckets {
		logs := bucketed[i]
		tot := len(logs)
		succ := 0
		for _, l := range logs {
			if strings.EqualFold(l.Status, "success") {
				succ++
			}
		}
		fail := tot - succ
		var sr, fr float64
		if tot > 0 {
			sr = roundF(float64(succ)*100/float64(tot), 2)
			fr = roundF(float64(fail)*100/float64(tot), 2)
		}
		out[i] = map[string]any{"label": b.Label, "successCount": succ, "failCount": fail, "successRate": sr, "failureRate": fr}
	}
	return out
}

func buildTokenTrend(buckets []bucketRange, bucketed [][]domain.ProxyUsageLog, costs map[string]pricing.UsageCost) []map[string]any {
	out := make([]map[string]any, len(buckets))
	for i, b := range buckets {
		var inT, caT, outT, totT int64
		tc, ic, cc, oc := decimal.Zero, decimal.Zero, decimal.Zero, decimal.Zero
		for _, l := range bucketed[i] {
			inT += int64(l.InputTokens)
			caT += int64(l.CachedTokens)
			outT += int64(l.OutputTokens)
			totT += int64(l.TotalTokens)
			if c, ok := costs[l.Id]; ok {
				if c.CostUsd != nil {
					if s, err := decimal.Add(tc, *c.CostUsd); err == nil {
						tc = s
					}
				}
				if s, err := decimal.Add(ic, c.InputCostUsd); err == nil {
					ic = s
				}
				if s, err := decimal.Add(cc, c.CachedCostUsd); err == nil {
					cc = s
				}
				if s, err := decimal.Add(oc, c.OutputCostUsd); err == nil {
					oc = s
				}
			}
		}
		out[i] = map[string]any{
			"label":         b.Label,
			"inputTokens":   inT,
			"cachedTokens":  caT,
			"outputTokens":  outT,
			"totalTokens":   totT,
			"costUsd":       roundF(tc.Float64(), 6),
			"inputCostUsd":  roundF(ic.Float64(), 6),
			"cachedCostUsd": roundF(cc.Float64(), 6),
			"outputCostUsd": roundF(oc.Float64(), 6),
		}
	}
	return out
}

func buildDurationTrend(buckets []bucketRange, bucketed [][]domain.ProxyUsageLog) []map[string]any {
	out := make([]map[string]any, len(buckets))
	for i, b := range buckets {
		logs := bucketed[i]
		var avgD, avgF float64
		if len(logs) > 0 {
			var sd, sf int64
			for _, l := range logs {
				sd += int64(l.TotalDurationMs)
				sf += int64(l.FirstTokenLatencyMs)
			}
			avgD = roundF(float64(sd)/float64(len(logs)), 2)
			avgF = roundF(float64(sf)/float64(len(logs)), 2)
		}
		out[i] = map[string]any{"label": b.Label, "averageTotalDurationMs": avgD, "averageFirstTokenLatencyMs": avgF}
	}
	return out
}

func buildFallbackTrend(buckets []bucketRange, bucketed [][]domain.ProxyUsageLog, fbSet map[string]struct{}) []map[string]any {
	out := make([]map[string]any, len(buckets))
	for i, b := range buckets {
		logs := bucketed[i]
		fb := 0
		for _, l := range logs {
			if _, ok := fbSet[strings.ToLower(l.RequestId)]; ok {
				fb++
			}
		}
		var rate float64
		if len(logs) > 0 {
			rate = roundF(float64(fb)*100/float64(len(logs)), 2)
		}
		out[i] = map[string]any{"label": b.Label, "fallbackCount": fb, "fallbackRate": rate}
	}
	return out
}

type distItem struct {
	Key        string
	Label      string
	Requests   int
	Success    int
	Failed     int
	TotalTok   int64
	InputTok   int64
	CachedTok  int64
	OutputTok  int64
	SumDur     int64
	TotalCost  decimal.Decimal
}

func buildDistribution(logs []domain.ProxyUsageLog, costs map[string]pricing.UsageCost, keyFn func(domain.ProxyUsageLog) string, labelFn func(string) string, limit int) []map[string]any {
	m := map[string]*distItem{}
	for _, l := range logs {
		k := keyFn(l)
		it := m[k]
		if it == nil {
			it = &distItem{Key: k, Label: labelFn(k), TotalCost: decimal.Zero}
			m[k] = it
		}
		it.Requests++
		if strings.EqualFold(l.Status, "success") {
			it.Success++
		} else {
			it.Failed++
		}
		it.TotalTok += int64(l.TotalTokens)
		it.InputTok += int64(l.InputTokens)
		it.CachedTok += int64(l.CachedTokens)
		it.OutputTok += int64(l.OutputTokens)
		it.SumDur += int64(l.TotalDurationMs)
		if c, ok := costs[l.Id]; ok && c.CostUsd != nil {
			if s, err := decimal.Add(it.TotalCost, *c.CostUsd); err == nil {
				it.TotalCost = s
			}
		}
	}
	list := make([]*distItem, 0, len(m))
	for _, it := range m {
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].Requests != list[j].Requests {
			return list[i].Requests > list[j].Requests
		}
		return strings.ToLower(list[i].Label) < strings.ToLower(list[j].Label)
	})
	if limit > 0 && len(list) > limit {
		list = list[:limit]
	}
	out := make([]map[string]any, 0, len(list))
	for _, it := range list {
		out = append(out, map[string]any{
			"key":                    it.Key,
			"label":                  it.Label,
			"requestCount":           it.Requests,
			"successCount":           it.Success,
			"failedCount":            it.Failed,
			"totalTokens":            it.TotalTok,
			"inputTokens":            it.InputTok,
			"cachedTokens":           it.CachedTok,
			"outputTokens":           it.OutputTok,
			"averageTotalDurationMs": roundF(float64(it.SumDur)/float64(it.Requests), 2),
			"totalCostUsd":           roundF(it.TotalCost.Float64(), 6),
		})
	}
	return out
}

func buildSiteDistribution(logs []domain.ProxyUsageLog, sites map[string]string, costs map[string]pricing.UsageCost) []map[string]any {
	return buildDistribution(logs, costs, func(l domain.ProxyUsageLog) string { return strings.ToLower(l.TargetSiteId) }, func(k string) string {
		if v, ok := sites[strings.ToLower(k)]; ok {
			return normalizeLabel(v)
		}
		return "-"
	}, 0)
}

func buildModelDistribution(logs []domain.ProxyUsageLog, costs map[string]pricing.UsageCost) []map[string]any {
	return buildDistribution(logs, costs, func(l domain.ProxyUsageLog) string { return l.AttemptedModel }, normalizeLabel, 10)
}

func buildModelCacheRatio(logs []domain.ProxyUsageLog) []map[string]any {
	type item struct {
		label string
		in    int64
		ca    int64
		scope int64
		rate  float64
	}
	byModel := map[string]*item{}
	for _, l := range logs {
		if strings.TrimSpace(l.AttemptedModel) == "" {
			continue
		}
		it := byModel[l.AttemptedModel]
		if it == nil {
			it = &item{label: normalizeLabel(l.AttemptedModel)}
			byModel[l.AttemptedModel] = it
		}
		it.in += int64(l.InputTokens)
		it.ca += int64(l.CachedTokens)
	}
	list := make([]*item, 0, len(byModel))
	for _, it := range byModel {
		it.scope = it.in + it.ca
		if it.scope > 0 {
			it.rate = roundF(float64(it.ca)*100/float64(it.scope), 2)
		}
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].rate != list[j].rate {
			return list[i].rate > list[j].rate
		}
		if list[i].ca != list[j].ca {
			return list[i].ca > list[j].ca
		}
		return strings.ToLower(list[i].label) < strings.ToLower(list[j].label)
	})
	if len(list) > 10 {
		list = list[:10]
	}
	out := make([]map[string]any, len(list))
	for i, it := range list {
		out[i] = map[string]any{
			"label":           it.label,
			"inputTokens":     it.in,
			"cachedTokens":    it.ca,
			"totalInputScope": it.scope,
			"cacheHitRate":    it.rate,
		}
	}
	return out
}

func buildBreakdown(
	logs []domain.ProxyUsageLog,
	fbSet map[string]struct{},
	costs map[string]pricing.UsageCost,
	keyFn func(domain.ProxyUsageLog) string,
	labelFn func(string) string,
) []map[string]any {
	type bItem struct {
		key      string
		label    string
		req      int
		succ     int
		totTok   int64
		sumDur   int64
		cost     decimal.Decimal
		fbReqIDs map[string]struct{}
	}
	m := map[string]*bItem{}
	for _, l := range logs {
		k := keyFn(l)
		it := m[k]
		if it == nil {
			it = &bItem{key: k, label: labelFn(k), cost: decimal.Zero, fbReqIDs: map[string]struct{}{}}
			m[k] = it
		}
		it.req++
		if strings.EqualFold(l.Status, "success") {
			it.succ++
		}
		it.totTok += int64(l.TotalTokens)
		it.sumDur += int64(l.TotalDurationMs)
		if c, ok := costs[l.Id]; ok && c.CostUsd != nil {
			if s, err := decimal.Add(it.cost, *c.CostUsd); err == nil {
				it.cost = s
			}
		}
		rk := strings.ToLower(l.RequestId)
		if _, isFB := fbSet[rk]; isFB {
			it.fbReqIDs[rk] = struct{}{}
		}
	}
	list := make([]*bItem, 0, len(m))
	for _, it := range m {
		list = append(list, it)
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].req != list[j].req {
			return list[i].req > list[j].req
		}
		li, lj := strings.ToLower(list[i].label), strings.ToLower(list[j].label)
		if li != lj {
			return li < lj
		}
		return strings.ToLower(list[i].key) < strings.ToLower(list[j].key)
	})
	out := make([]map[string]any, len(list))
	for i, it := range list {
		out[i] = map[string]any{
			"key":                    it.key,
			"label":                  it.label,
			"requestCount":           it.req,
			"successCount":           it.succ,
			"failedCount":            it.req - it.succ,
			"successRate":            roundF(float64(it.succ)*100/float64(it.req), 2),
			"totalTokens":            it.totTok,
			"totalCostUsd":           roundF(it.cost.Float64(), 6),
			"averageTotalDurationMs": roundF(float64(it.sumDur)/float64(it.req), 2),
			"fallbackRequestCount":   len(it.fbReqIDs),
		}
	}
	return out
}

func buildFailureReasonBreakdown(logs []domain.ProxyUsageLog, fbSet map[string]struct{}, costs map[string]pricing.UsageCost) []map[string]any {
	var failed []domain.ProxyUsageLog
	for _, l := range logs {
		if !strings.EqualFold(l.Status, "success") {
			failed = append(failed, l)
		}
	}
	return buildBreakdown(failed, fbSet, costs, func(l domain.ProxyUsageLog) string {
		if l.ErrorCategory != nil && strings.TrimSpace(*l.ErrorCategory) != "" {
			return *l.ErrorCategory
		}
		if cat := ClassifyError(l.Status, l.HttpStatusCode, l.ErrorMessage, l.IsStreamInterrupted); cat != "" {
			return cat
		}
		return "other"
	}, resolveFailureCategoryLabel)
}

func buildStatusCodeBreakdown(logs []domain.ProxyUsageLog, fbSet map[string]struct{}, costs map[string]pricing.UsageCost) []map[string]any {
	var failed []domain.ProxyUsageLog
	for _, l := range logs {
		if !strings.EqualFold(l.Status, "success") {
			failed = append(failed, l)
		}
	}
	return buildBreakdown(failed, fbSet, costs, func(l domain.ProxyUsageLog) string {
		if l.HttpStatusCode == nil || *l.HttpStatusCode == 0 {
			return "no-response"
		}
		return strconvFormatInt(int64(*l.HttpStatusCode))
	}, func(k string) string {
		if k == "no-response" {
			return "无响应"
		}
		return k
	})
}

func buildFallbackChains(finalLogs []domain.ProxyUsageLog, aggs []*requestAggregate, fbSet map[string]struct{}, sites map[string]string) []map[string]any {
	finalByID := map[string]domain.ProxyUsageLog{}
	for _, l := range finalLogs {
		finalByID[strings.ToLower(l.RequestId)] = l
	}
	type pair struct{ first, final string }
	type stat struct {
		firstLabel string
		finalLabel string
		req        int
		succ       int
		sumAtt     int
	}
	grouped := map[pair]*stat{}
	for _, agg := range aggs {
		rk := strings.ToLower(agg.RequestID)
		if _, ok := fbSet[rk]; !ok || !agg.HasFirst {
			continue
		}
		p := pair{first: strings.ToLower(agg.FirstAttempt.TargetSiteId), final: strings.ToLower(agg.FinalLog.TargetSiteId)}
		st := grouped[p]
		if st == nil {
			fl := sites[p.first]
			if fl == "" {
				fl = "-"
			}
			nl := sites[p.final]
			if nl == "" {
				nl = "-"
			}
			st = &stat{firstLabel: normalizeLabel(fl), finalLabel: normalizeLabel(nl)}
			grouped[p] = st
		}
		st.req++
		if strings.EqualFold(finalByID[rk].Status, "success") {
			st.succ++
		}
		att := agg.MaxAttemptIndex
		if att < 1 {
			att = 1
		}
		st.sumAtt += att
	}
	type entry struct {
		p pair
		s *stat
	}
	list := make([]entry, 0, len(grouped))
	for p, st := range grouped {
		list = append(list, entry{p, st})
	}
	sort.Slice(list, func(i, j int) bool {
		if list[i].s.req != list[j].s.req {
			return list[i].s.req > list[j].s.req
		}
		if strings.ToLower(list[i].s.firstLabel) != strings.ToLower(list[j].s.firstLabel) {
			return strings.ToLower(list[i].s.firstLabel) < strings.ToLower(list[j].s.firstLabel)
		}
		return strings.ToLower(list[i].s.finalLabel) < strings.ToLower(list[j].s.finalLabel)
	})
	if len(list) > maxFallbackChainItems {
		list = list[:maxFallbackChainItems]
	}
	out := make([]map[string]any, len(list))
	for i, item := range list {
		out[i] = map[string]any{
			"firstSiteKey":        item.p.first,
			"firstSiteLabel":      item.s.firstLabel,
			"finalSiteKey":        item.p.final,
			"finalSiteLabel":      item.s.finalLabel,
			"requestCount":        item.s.req,
			"successCount":        item.s.succ,
			"successRate":         roundF(float64(item.s.succ)*100/float64(item.s.req), 2),
			"averageAttemptCount": roundF(float64(item.s.sumAtt)/float64(item.s.req), 2),
		}
	}
	return out
}

func buildLatencyPercentiles(logs []domain.ProxyUsageLog) map[string]any {
	durs := make([]float64, len(logs))
	firsts := make([]float64, len(logs))
	for i, l := range logs {
		durs[i] = float64(l.TotalDurationMs)
		firsts[i] = float64(l.FirstTokenLatencyMs)
	}
	return map[string]any{
		"totalDuration":     CalculatePercentiles(durs),
		"firstTokenLatency": CalculatePercentiles(firsts),
	}
}

func parseAnalyticsQuery(r *http.Request) queryParams {
	q := r.URL.Query()
	rt := strings.TrimSpace(q.Get("rangeType"))
	if rt == "" {
		rt = "week"
	}
	bt := strings.TrimSpace(q.Get("bucketType"))
	if bt == "" {
		bt = "auto"
	}
	pt := strings.TrimSpace(q.Get("protocolType"))
	if pt == "" {
		pt = "all"
	}
	mn := strings.TrimSpace(q.Get("modelName"))
	if mn == "" {
		mn = "all"
	}
	var srcPtr, sidPtr, akPtr *string
	if s := strings.TrimSpace(q.Get("source")); s != "" {
		low := strings.ToLower(s)
		srcPtr = &low
	}
	if s := strings.TrimSpace(q.Get("siteId")); s != "" {
		if g, ok := mvcbind.ParseGuid(s); ok {
			sidPtr = &g
		} else {
			sidPtr = &s
		}
	}
	if s := strings.TrimSpace(q.Get("accessKeyId")); s != "" {
		if g, ok := mvcbind.ParseGuid(s); ok {
			akPtr = &g
		} else {
			akPtr = &s
		}
	}
	return queryParams{
		RangeType:    rt,
		BucketType:   bt,
		StartTime:    parseTimePtr(q.Get("startTime")),
		EndTime:      parseTimePtr(q.Get("endTime")),
		ProtocolType: pt,
		ModelName:    mn,
		Source:       srcPtr,
		SiteID:       sidPtr,
		AccessKeyID:  akPtr,
	}
}

func parseTimePtr(raw string) *time.Time {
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

func buildDashboardCacheKey(q queryParams) string {
	st, et := "-", "-"
	if q.StartTime != nil {
		st = q.StartTime.UTC().Format(time.RFC3339Nano)
	}
	if q.EndTime != nil {
		et = q.EndTime.UTC().Format(time.RFC3339Nano)
	}
	src, sid, ak := "-", "-", "-"
	if q.Source != nil {
		src = *q.Source
	}
	if q.SiteID != nil {
		sid = *q.SiteID
	}
	if q.AccessKeyID != nil {
		ak = *q.AccessKeyID
	}
	return strings.Join([]string{q.RangeType, q.BucketType, st, et, q.ProtocolType, q.ModelName, src, sid, ak}, "|")
}

func matchesFilters(l domain.ProxyUsageLog, q queryParams) bool {
	if !strings.EqualFold(q.ProtocolType, "all") && l.ProtocolType != q.ProtocolType {
		return false
	}
	if !strings.EqualFold(q.ModelName, "all") && l.AttemptedModel != q.ModelName {
		return false
	}
	if q.Source != nil && !strings.EqualFold(l.Source, *q.Source) {
		return false
	}
	if q.SiteID != nil && !strings.EqualFold(l.TargetSiteId, *q.SiteID) {
		return false
	}
	if q.AccessKeyID != nil && !strings.EqualFold(l.AccessKeyId, *q.AccessKeyID) {
		return false
	}
	return true
}

func resolveAnalyticsTimeRange(now time.Time, rangeType string, startOpt, endOpt *time.Time) (time.Time, time.Time) {
	loc := now.Local()
	startDay := time.Date(loc.Year(), loc.Month(), loc.Day(), 0, 0, 0, 0, loc.Location())
	endToday := startDay.AddDate(0, 0, 1)
	norm := strings.ToLower(strings.TrimSpace(rangeType))
	if norm == "custom" {
		s := startDay
		if startOpt != nil {
			s = *startOpt
		}
		e := loc
		if endOpt != nil {
			e = endOpt.Add(time.Minute)
		}
		if !e.After(s) {
			e = s.Add(time.Minute)
		}
		return s, e
	}
	daysFromMonday := (7 + int(loc.Weekday()) - int(time.Monday)) % 7
	switch norm {
	case "day":
		return startDay, endToday
	case "month":
		return time.Date(loc.Year(), loc.Month(), 1, 0, 0, 0, 0, loc.Location()), endToday
	case "all":
		return time.Date(1970, 1, 1, 0, 0, 0, 0, time.UTC), loc
	default:
		return startDay.AddDate(0, 0, -daysFromMonday), endToday
	}
}

func resolveBucketType(bucketType, rangeType string, start, end time.Time) string {
	norm := strings.ToLower(strings.TrimSpace(bucketType))
	switch norm {
	case "hour", "day", "week", "month":
		return norm
	}
	rt := strings.ToLower(strings.TrimSpace(rangeType))
	switch rt {
	case "day":
		return "hour"
	case "month":
		return "week"
	case "all":
		if end.Sub(start).Hours() > 120*24 {
			return "month"
		}
		return "week"
	case "custom":
		if end.Sub(start) <= 24*time.Hour {
			return "hour"
		}
		return "day"
	default:
		return "day"
	}
}

func buildBuckets(start, end time.Time, bucketType string) []bucketRange {
	alignStart := func(v time.Time) time.Time {
		loc := v.Local()
		switch bucketType {
		case "hour":
			return time.Date(loc.Year(), loc.Month(), loc.Day(), loc.Hour(), 0, 0, 0, loc.Location())
		case "week":
			days := (7 + int(loc.Weekday()) - int(time.Monday)) % 7
			return time.Date(loc.Year(), loc.Month(), loc.Day(), 0, 0, 0, 0, loc.Location()).AddDate(0, 0, -days)
		case "month":
			return time.Date(loc.Year(), loc.Month(), 1, 0, 0, 0, 0, loc.Location())
		default:
			return time.Date(loc.Year(), loc.Month(), loc.Day(), 0, 0, 0, 0, loc.Location())
		}
	}
	addBucket := func(v time.Time) time.Time {
		switch bucketType {
		case "hour":
			return v.Add(time.Hour)
		case "week":
			return v.AddDate(0, 0, 7)
		case "month":
			return v.AddDate(0, 1, 0)
		default:
			return v.AddDate(0, 0, 1)
		}
	}
	formatLabel := func(s, e time.Time) string {
		sl := s.Local()
		switch bucketType {
		case "hour":
			return sl.Format("2006-01-02 15") + ":00"
		case "week":
			return sl.Format("2006-01-02") + " ~ " + e.Local().AddDate(0, 0, -1).Format("01-02")
		case "month":
			return sl.Format("2006-01")
		default:
			return sl.Format("2006-01-02")
		}
	}

	var out []bucketRange
	cursor := alignStart(start)
	if cursor.Before(start) {
		cursor = start
	}
	for cursor.Before(end) {
		next := addBucket(cursor)
		out = append(out, bucketRange{Start: cursor, End: next, Label: formatLabel(cursor, next)})
		cursor = next
	}
	if len(out) > maxBuckets {
		out = out[len(out)-maxBuckets:]
	}
	if len(out) == 0 {
		next := addBucket(alignStart(start))
		out = append(out, bucketRange{Start: start, End: next, Label: formatLabel(start, next)})
	}
	return out
}

func findBucketIndex(buckets []bucketRange, at time.Time) int {
	lo, hi := 0, len(buckets)-1
	for lo <= hi {
		mid := lo + (hi-lo)/2
		b := buckets[mid]
		if at.Before(b.Start) {
			hi = mid - 1
		} else if !at.Before(b.End) {
			lo = mid + 1
		} else {
			return mid
		}
	}
	return -1
}

func resolveFailureCategoryLabel(k string) string {
	switch k {
	case "authentication":
		return "认证失败"
	case "rate-limit":
		return "频率限制"
	case "timeout":
		return "超时"
	case "stream-interrupted":
		return "流中断"
	case "model-not-found":
		return "模型不存在"
	case "upstream-reference-not-found":
		return "上游引用不存在或已过期"
	case "upstream-error":
		return "上游错误"
	case "network-error":
		return "网络错误"
	default:
		return "其他"
	}
}

func resolveSourceLabel(k string) string {
	switch k {
	case "proxy":
		return "代理"
	case "chat":
		return "对话测试"
	case "claude-code":
		return "Claude Code"
	case "codex":
		return "Codex"
	case "open-code":
		return "Open Code"
	case "zcode":
		return "ZCode"
	case "deepseek-harness":
		return "DeepSeek Harness"
	case "detection-manual":
		return "手动检测"
	case "detection-task":
		return "定时检测"
	default:
		return normalizeLabel(k)
	}
}

func normalizeLabel(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "-"
	}
	return s
}

func roundF(v float64, decimals int) float64 {
	p := math.Pow(10, float64(decimals))
	return math.Round(v*p) / p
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

func writeRawJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
