package usagelogs

import (
	"context"
	"database/sql"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const emptyGUID = "00000000-0000-0000-0000-000000000000"

// RouteFallbackEventDTO 对齐 .NET RouteFallbackEventDto。
type RouteFallbackEventDTO struct {
	RequestID         string `json:"requestId"`
	RequestModel      string `json:"requestModel"`
	FromSiteID        string `json:"fromSiteId"`
	FromSiteName      string `json:"fromSiteName"`
	FromSiteModelName string `json:"fromSiteModelName"`
	ToSiteID          string `json:"toSiteId"`
	ToSiteName        string `json:"toSiteName"`
	ToSiteModelName   string `json:"toSiteModelName"`
	Reason            string `json:"reason"`
	OccurredAt        string `json:"occurredAt"`
}

// RouteFallbackSummaryDTO 对齐 .NET RouteFallbackSummaryDto。
type RouteFallbackSummaryDTO struct {
	TotalCount       int     `json:"totalCount"`
	UniqueFromSites  int     `json:"uniqueFromSites"`
	UniqueToSites    int     `json:"uniqueToSites"`
	LatestOccurredAt *string `json:"latestOccurredAt"`
}

// RouteFallbackService 路由回退事件分析服务。
type RouteFallbackService struct {
	Reader *sql.DB
}

// Mount 注册路由回退端点（/api/admin/route-fallback）。
func (s *RouteFallbackService) Mount(r chi.Router) {
	r.Get("/list", s.handleList)
	r.Get("/summary", s.handleSummary)
}

func (s *RouteFallbackService) handleList(w http.ResponseWriter, r *http.Request) {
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
	modelKW := strings.TrimSpace(q.Get("modelKeyword"))
	reasonKW := strings.TrimSpace(q.Get("reasonKeyword"))

	events, truncated, oldest, err := s.buildEvents(r.Context())
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	filtered := filterFallbackEvents(events, modelKW, reasonKW)
	totalCount := len(filtered)
	totalPages := 0
	if totalCount > 0 {
		totalPages = (totalCount + pageSize - 1) / pageSize
		if page > totalPages {
			page = totalPages
		}
	} else {
		page = 1
	}
	start := (page - 1) * pageSize
	end := start + pageSize
	if start > totalCount {
		start = totalCount
	}
	if end > totalCount {
		end = totalCount
	}
	writeRawJSON(w, http.StatusOK, map[string]any{
		"page":                    page,
		"pageSize":                pageSize,
		"totalCount":              totalCount,
		"totalPages":              totalPages,
		"items":                   filtered[start:end],
		"summary":                 buildFallbackSummary(filtered),
		"sampleLogLimit":          fallbackSampleCap,
		"isTruncated":             truncated,
		"sampleOldestRequestedAt": oldest,
	})
}

func (s *RouteFallbackService) handleSummary(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	events, _, _, err := s.buildEvents(r.Context())
	if err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	filtered := filterFallbackEvents(events, strings.TrimSpace(q.Get("modelKeyword")), strings.TrimSpace(q.Get("reasonKeyword")))
	writeRawJSON(w, http.StatusOK, buildFallbackSummary(filtered))
}

func (s *RouteFallbackService) buildEvents(ctx context.Context) (events []RouteFallbackEventDTO, truncated bool, oldest *string, err error) {
	sites, err := loadSiteNames(ctx, s.Reader)
	if err != nil {
		return nil, false, nil, err
	}
	var logs []domain.ProxyUsageLog
	if err := storage.QueryAll(ctx, s.Reader, &logs, `1=1 ORDER BY RequestedAt DESC LIMIT ?`, fallbackSampleCap); err != nil {
		return nil, false, nil, err
	}
	truncated = len(logs) >= fallbackSampleCap
	if len(logs) > 0 {
		s := domain.FormatDbTimeJSON(logs[len(logs)-1].RequestedAt.Time)
		oldest = &s
	}

	grouped := map[string][]domain.ProxyUsageLog{}
	for _, l := range logs {
		k := strings.ToLower(l.RequestId)
		grouped[k] = append(grouped[k], l)
	}
	events = make([]RouteFallbackEventDTO, 0)
	for _, grp := range grouped {
		if len(grp) < 2 {
			continue
		}
		sort.SliceStable(grp, func(i, j int) bool {
			if grp[i].AttemptIndex != grp[j].AttemptIndex {
				return grp[i].AttemptIndex < grp[j].AttemptIndex
			}
			return grp[i].RequestedAt.Time.Before(grp[j].RequestedAt.Time)
		})
		for i := 0; i < len(grp)-1; i++ {
			from := grp[i]
			to := grp[i+1]
			if !from.FallbackTriggered && !strings.EqualFold(from.Status, "fail") &&
				strings.EqualFold(from.TargetSiteId, to.TargetSiteId) && from.AttemptedModel == to.AttemptedModel {
				continue
			}
			reason := strings.TrimSpace(from.ErrorMessage)
			if reason == "" {
				reason = "上游调用失败，已切换到下一候选站点"
			}
			events = append(events, RouteFallbackEventDTO{
				RequestID:         from.RequestId,
				RequestModel:      from.RequestModel,
				FromSiteID:        from.TargetSiteId,
				FromSiteName:      lookupOrDash(sites, from.TargetSiteId),
				FromSiteModelName: from.AttemptedModel,
				ToSiteID:          to.TargetSiteId,
				ToSiteName:        lookupOrDash(sites, to.TargetSiteId),
				ToSiteModelName:   to.AttemptedModel,
				Reason:            reason,
				OccurredAt:        domain.FormatDbTimeJSON(to.RequestedAt.Time),
			})
		}
	}
	sort.SliceStable(events, func(i, j int) bool {
		ti, _ := domain.ParseDbTime(events[i].OccurredAt)
		tj, _ := domain.ParseDbTime(events[j].OccurredAt)
		return ti.Time.After(tj.Time)
	})
	return events, truncated, oldest, nil
}

func filterFallbackEvents(events []RouteFallbackEventDTO, modelKW, reasonKW string) []RouteFallbackEventDTO {
	out := make([]RouteFallbackEventDTO, 0, len(events))
	ml := strings.ToLower(modelKW)
	rl := strings.ToLower(reasonKW)
	for _, ev := range events {
		if ml != "" && !strings.Contains(strings.ToLower(ev.RequestModel), ml) &&
			!strings.Contains(strings.ToLower(ev.FromSiteModelName), ml) &&
			!strings.Contains(strings.ToLower(ev.ToSiteModelName), ml) {
			continue
		}
		if rl != "" && !strings.Contains(strings.ToLower(ev.Reason), rl) {
			continue
		}
		out = append(out, ev)
	}
	return out
}

func buildFallbackSummary(events []RouteFallbackEventDTO) RouteFallbackSummaryDTO {
	fromSet := map[string]struct{}{}
	toSet := map[string]struct{}{}
	for _, ev := range events {
		if ev.FromSiteID != "" && ev.FromSiteID != emptyGUID {
			fromSet[strings.ToLower(ev.FromSiteID)] = struct{}{}
		}
		if ev.ToSiteID != "" && ev.ToSiteID != emptyGUID {
			toSet[strings.ToLower(ev.ToSiteID)] = struct{}{}
		}
	}
	var latest *string
	if len(events) > 0 {
		s := events[0].OccurredAt
		latest = &s
	}
	return RouteFallbackSummaryDTO{
		TotalCount:       len(events),
		UniqueFromSites:  len(fromSet),
		UniqueToSites:    len(toSet),
		LatestOccurredAt: latest,
	}
}
