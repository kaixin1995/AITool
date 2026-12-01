// Package health 实现模型健康监控看板（G8.3）：48 段时间线、孤儿监控清理与无歧义历史映射归因。
package health

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const AdminRoutePrefix = "/api/admin/model-health"

var rangeOptions = []map[string]string{
	{"value": "1d", "label": "近 1 天"},
	{"value": "7d", "label": "近 7 天"},
	{"value": "30d", "label": "近 30 天"},
}

// Service 模型健康监控服务。
type Service struct {
	Writer *sql.DB
	Reader *sql.DB
	Now    func() time.Time
}

func (s *Service) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Mount 注册 /api/admin/model-health 路由。
func (s *Service) Mount(r chi.Router) {
	r.Get("/", s.handleGetDashboard)
	r.Post("/{modelId}/monitor", s.handleAddMonitor)
	r.Delete("/{modelId}/monitor", s.handleRemoveMonitor)
}

func (s *Service) handleGetDashboard(w http.ResponseWriter, r *http.Request) {
	dash, err := s.loadDashboard(r.Context(), r.URL.Query().Get("range"))
	if err != nil {
		writeAPIFail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	writeAPIOK(w, dash, "")
}

func (s *Service) handleAddMonitor(w http.ResponseWriter, r *http.Request) {
	modelID, ok := mvcbind.ParseGuid(chi.URLParam(r, "modelId"))
	if !ok {
		writeAPIFail(w, http.StatusNotFound, "模型不存在", "model_not_found")
		return
	}
	ctx := r.Context()
	var cnt int
	if err := s.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM ModelHealthMonitors WHERE LOWER(ModelLibraryItemId)=LOWER(?)`, modelID).Scan(&cnt); err != nil {
		writeAPIFail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if cnt > 0 {
		writeAPIOK(w, "该模型已在监控列表中", "")
		return
	}
	var modCnt int
	if err := s.Reader.QueryRowContext(ctx, `SELECT COUNT(*) FROM ModelLibraryItems WHERE LOWER(Id)=LOWER(?)`, modelID).Scan(&modCnt); err != nil {
		writeAPIFail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	if modCnt == 0 {
		writeAPIFail(w, http.StatusNotFound, "模型不存在", "model_not_found")
		return
	}
	if _, err := s.Writer.ExecContext(ctx,
		`INSERT INTO ModelHealthMonitors(Id, ModelLibraryItemId, CreatedAt) VALUES(?,?,?)`,
		newGUID(), modelID, domain.FormatDbTime(s.nowUTC()),
	); err != nil {
		writeAPIFail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	writeAPIOK(w, "监控已添加", "")
}

func (s *Service) handleRemoveMonitor(w http.ResponseWriter, r *http.Request) {
	modelID, ok := mvcbind.ParseGuid(chi.URLParam(r, "modelId"))
	if !ok {
		writeAPIFail(w, http.StatusNotFound, "该模型未在监控列表中", "monitor_not_found")
		return
	}
	res, err := s.Writer.ExecContext(r.Context(), `DELETE FROM ModelHealthMonitors WHERE LOWER(ModelLibraryItemId)=LOWER(?)`, modelID)
	if err != nil {
		writeAPIFail(w, http.StatusInternalServerError, err.Error(), domain.ErrInternal)
		return
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		writeAPIFail(w, http.StatusNotFound, "该模型未在监控列表中", "monitor_not_found")
		return
	}
	writeAPIOK(w, "监控已移除", "")
}

func (s *Service) loadDashboard(ctx context.Context, rng string) (map[string]any, error) {
	var monitors []domain.ModelHealthMonitor
	if err := storage.QueryAll(ctx, s.Reader, &monitors, "1=1"); err != nil {
		return nil, err
	}
	var allModels []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, s.Reader, &allModels, "1=1 ORDER BY ModelName ASC"); err != nil {
		return nil, err
	}
	modelByID := make(map[string]domain.ModelLibraryItem, len(allModels))
	for _, m := range allModels {
		modelByID[strings.ToLower(m.Id)] = m
	}

	var kept []domain.ModelHealthMonitor
	monitoredSet := map[string]struct{}{}
	for _, mon := range monitors {
		key := strings.ToLower(mon.ModelLibraryItemId)
		if _, ok := modelByID[key]; !ok {
			_, _ = s.Writer.ExecContext(ctx, `DELETE FROM ModelHealthMonitors WHERE Id=?`, mon.Id)
			continue
		}
		if _, dup := monitoredSet[key]; !dup {
			monitoredSet[key] = struct{}{}
			kept = append(kept, mon)
		}
	}

	availableModels := make([]map[string]any, 0)
	for _, m := range allModels {
		if _, ok := monitoredSet[strings.ToLower(m.Id)]; !ok {
			availableModels = append(availableModels, map[string]any{
				"id":          m.Id,
				"modelName":   m.ModelName,
				"displayName": m.ModelName,
			})
		}
	}

	healthData := map[string]any{}
	if len(kept) == 0 {
		return map[string]any{
			"monitoredModels": []any{},
			"availableModels": availableModels,
			"healthData":      healthData,
			"rangeOptions":    rangeOptions,
		}, nil
	}

	var allMappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, s.Reader, &allMappings, "1=1"); err != nil {
		return nil, err
	}
	var allSites []domain.Site
	if err := storage.QueryAll(ctx, s.Reader, &allSites, "1=1"); err != nil {
		return nil, err
	}
	siteByID := make(map[string]domain.Site, len(allSites))
	for _, st := range allSites {
		siteByID[strings.ToLower(st.Id)] = st
	}
	var routeRules []domain.ProxyRouteRule
	_ = storage.QueryAll(ctx, s.Reader, &routeRules, "1=1")

	cutoff := resolveCutoff(s.nowUTC(), rng)
	var recentLogs []domain.ProxyUsageLog
	if err := storage.QueryAll(ctx, s.Reader, &recentLogs, "RequestedAt >= ?", domain.FormatDbTime(cutoff)); err != nil {
		return nil, err
	}

	// 按 ModelLibraryItem.ModelName 对齐排序，与 .NET MonitoredModels OrderBy(displayName) 一致。
	sort.Slice(kept, func(i, j int) bool {
		return modelByID[strings.ToLower(kept[i].ModelLibraryItemId)].ModelName <
			modelByID[strings.ToLower(kept[j].ModelLibraryItemId)].ModelName
	})

	summaries := make([]map[string]any, 0, len(kept))
	for _, mon := range kept {
		m := modelByID[strings.ToLower(mon.ModelLibraryItemId)]
		var modelMappings []domain.SiteModelMapping
		for _, mp := range allMappings {
			if strings.EqualFold(mp.ModelLibraryItemId, m.Id) {
				if _, ok := siteByID[strings.ToLower(mp.SiteId)]; ok {
					modelMappings = append(modelMappings, mp)
				}
			}
		}

		// 只纳入 RequestModel == m.ModelName 的日志，并严格做无歧义归因。
		type candKey struct{ siteID, name string }
		candidates := map[candKey]map[string]struct{}{}
		addCand := func(siteID, name, mappingID string) {
			if strings.TrimSpace(name) == "" {
				return
			}
			k := candKey{siteID: strings.ToLower(siteID), name: name}
			set := candidates[k]
			if set == nil {
				set = map[string]struct{}{}
				candidates[k] = set
			}
			set[mappingID] = struct{}{}
		}
		for _, mp := range modelMappings {
			addCand(mp.SiteId, mp.RemoteModelName, mp.Id)
			for _, rr := range routeRules {
				if rr.ExternalModelName == m.ModelName && strings.EqualFold(rr.SiteId, mp.SiteId) && rr.SiteModelName == mp.RemoteModelName {
					addCand(mp.SiteId, rr.UpstreamModelName, mp.Id)
				}
			}
		}

		resolveMapping := func(l domain.ProxyUsageLog) string {
			sid := strings.ToLower(l.TargetSiteId)
			if sid != "" && sid != "00000000-0000-0000-0000-000000000000" {
				set := candidates[candKey{siteID: sid, name: l.AttemptedModel}]
				if len(set) == 1 {
					for id := range set {
						return id
					}
				}
				return ""
			}
			var foundID string
			matches := map[string]struct{}{}
			for ck, set := range candidates {
				if ck.name == l.AttemptedModel {
					for id := range set {
						matches[id] = struct{}{}
						foundID = id
					}
				}
			}
			if len(matches) == 1 {
				return foundID
			}
			return ""
		}

		var modelLogs, unassigned []domain.ProxyUsageLog
		logsByMapping := map[string][]domain.ProxyUsageLog{}
		for _, l := range recentLogs {
			if l.RequestModel != m.ModelName {
				continue
			}
			modelLogs = append(modelLogs, l)
			if owner := resolveMapping(l); owner == "" {
				unassigned = append(unassigned, l)
			} else {
				logsByMapping[owner] = append(logsByMapping[owner], l)
			}
		}

		sort.Slice(modelMappings, func(i, j int) bool {
			return siteByID[strings.ToLower(modelMappings[i].SiteId)].Name <
				siteByID[strings.ToLower(modelMappings[j].SiteId)].Name
		})

		siteItems := make([]map[string]any, 0, len(modelMappings))
		var healthySites, unhealthySites, durSum, durCnt, healthSucc, healthFail int
		var latestChecked *time.Time
		for _, mp := range modelMappings {
			site := siteByID[strings.ToLower(mp.SiteId)]
			sLogs := logsByMapping[mp.Id]
			sort.Slice(sLogs, func(i, j int) bool { return sLogs[i].RequestedAt.Time.After(sLogs[j].RequestedAt.Time) })
			succ := 0
			for _, sl := range sLogs {
				if strings.EqualFold(sl.Status, "success") {
					succ++
				}
			}
			tot := len(sLogs)
			fail := tot - succ
			healthSucc += succ
			healthFail += fail

			lastStatus := mp.LastStatus
			var lastAtStr *string
			var lastDur *int
			if tot > 0 {
				lastStatus = sLogs[0].Status
				at := domain.FormatDbTimeJSON(sLogs[0].RequestedAt.Time)
				lastAtStr = &at
				d := sLogs[0].TotalDurationMs
				lastDur = &d
				durSum += d
				durCnt++
				if latestChecked == nil || sLogs[0].RequestedAt.Time.After(*latestChecked) {
					cp := sLogs[0].RequestedAt.Time
					latestChecked = &cp
				}
			}
			if strings.EqualFold(lastStatus, "success") {
				healthySites++
			} else if strings.EqualFold(lastStatus, "fail") {
				unhealthySites++
			}
			sr := 0.0
			if tot > 0 {
				sr = float64(succ) / float64(tot)
			}
			siteItems = append(siteItems, map[string]any{
				"siteName":          site.Name,
				"remoteModelName":   mp.RemoteModelName,
				"lastStatus":        lastStatus,
				"lastCheckedAt":     lastAtStr,
				"lastDurationMs":    lastDur,
				"successRate":       sr,
				"successCount":      succ,
				"failureCount":      fail,
				"totalRequestCount": tot,
				"timelineSegments":  buildTimelineSegments(sLogs),
			})
		}
		healthData[m.Id] = siteItems

		unassignedSucc := 0
		for _, ul := range unassigned {
			if strings.EqualFold(ul.Status, "success") {
				unassignedSucc++
			}
		}
		unassignedFail := len(unassigned) - unassignedSucc
		totSucc := healthSucc + unassignedSucc
		totFail := healthFail + unassignedFail
		totReq := totSucc + totFail
		avgSR := 0.0
		if totReq > 0 {
			avgSR = float64(totSucc) / float64(totReq)
		}
		var avgDur *int
		if durCnt > 0 {
			v := int(float64(durSum)/float64(durCnt) + 0.5)
			avgDur = &v
		}
		var latestAtStr *string
		if latestChecked != nil {
			s := domain.FormatDbTimeJSON(*latestChecked)
			latestAtStr = &s
		}
		summaries = append(summaries, map[string]any{
			"modelLibraryItemId": m.Id,
			"displayName":        m.ModelName,
			"siteCount":          len(siteItems),
			"healthySiteCount":   healthySites,
			"unhealthySiteCount": unhealthySites,
			"lastCheckedAt":      latestAtStr,
			"averageDurationMs":  avgDur,
			"successCount":       totSucc,
			"failureCount":       totFail,
			"totalRequestCount":  totReq,
			"averageSuccessRate": avgSR,
			"unassigned": map[string]any{
				"successCount":      unassignedSucc,
				"failureCount":      unassignedFail,
				"totalRequestCount": len(unassigned),
				"timelineSegments":  buildTimelineSegments(unassigned),
			},
			"timelineSegments": buildTimelineSegments(modelLogs),
		})
	}

	return map[string]any{
		"monitoredModels": summaries,
		"availableModels": availableModels,
		"healthData":      healthData,
		"rangeOptions":    rangeOptions,
	}, nil
}

func resolveCutoff(now time.Time, rng string) time.Time {
	switch strings.ToLower(strings.TrimSpace(rng)) {
	case "1d":
		return now.AddDate(0, 0, -1)
	case "30d":
		return now.AddDate(0, 0, -30)
	default:
		return now.AddDate(0, 0, -7)
	}
}

func buildTimelineSegments(logs []domain.ProxyUsageLog) []map[string]any {
	const segmentCount = 48
	if len(logs) == 0 {
		return []map[string]any{}
	}
	ordered := make([]domain.ProxyUsageLog, len(logs))
	copy(ordered, logs)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].RequestedAt.Time.Before(ordered[j].RequestedAt.Time)
	})
	startNS := ordered[0].RequestedAt.Time.UnixNano()
	endNS := ordered[len(ordered)-1].RequestedAt.Time.UnixNano()
	if startNS >= endNS {
		succ := 0
		for _, l := range ordered {
			if strings.EqualFold(l.Status, "success") {
				succ++
			}
		}
		st := "fail"
		if succ == len(ordered) {
			st = "success"
		}
		return []map[string]any{{
			"status":       st,
			"count":        len(ordered),
			"successCount": succ,
			"failureCount": len(ordered) - succ,
			"startAt":      domain.FormatDbTimeJSON(ordered[0].RequestedAt.Time),
			"endAt":        domain.FormatDbTimeJSON(ordered[len(ordered)-1].RequestedAt.Time),
		}}
	}

	bucketSize := (endNS - startNS) / segmentCount
	if bucketSize < 1 {
		bucketSize = 1
	}
	out := make([]map[string]any, 0, segmentCount)
	for i := 0; i < segmentCount; i++ {
		bStart := startNS + bucketSize*int64(i)
		bEnd := startNS + bucketSize*int64(i+1)
		if i == segmentCount-1 || bEnd > endNS {
			bEnd = endNS
		}
		var seg []domain.ProxyUsageLog
		for _, l := range ordered {
			ns := l.RequestedAt.Time.UnixNano()
			if i == segmentCount-1 {
				if ns >= bStart && ns <= bEnd {
					seg = append(seg, l)
				}
			} else if ns >= bStart && ns < bEnd {
				seg = append(seg, l)
			}
		}
		if len(seg) == 0 {
			continue
		}
		succ := 0
		for _, l := range seg {
			if strings.EqualFold(l.Status, "success") {
				succ++
			}
		}
		st := "fail"
		if succ == len(seg) {
			st = "success"
		}
		out = append(out, map[string]any{
			"status":       st,
			"count":        len(seg),
			"successCount": succ,
			"failureCount": len(seg) - succ,
			"startAt":      domain.FormatDbTimeJSON(seg[0].RequestedAt.Time),
			"endAt":        domain.FormatDbTimeJSON(seg[len(seg)-1].RequestedAt.Time),
		})
	}
	return out
}

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func writeRawJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeAPIOK(w http.ResponseWriter, data any, message string) {
	writeRawJSON(w, http.StatusOK, domain.OK(data, message))
}

func writeAPIFail(w http.ResponseWriter, status int, message, code string) {
	writeRawJSON(w, status, domain.Failure(message, code))
}
