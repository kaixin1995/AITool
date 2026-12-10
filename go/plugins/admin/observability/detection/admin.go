package detection

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	AdminDetectionPrefix      = "/api/admin/detection"
	AdminDetectionTasksPrefix = "/api/admin/detection-tasks"
	taskQueueCapacity         = 8
)

// BackgroundTaskQueue 有界后台探测队列（容量 8，满时非阻塞拒绝并 429）。
type BackgroundTaskQueue struct {
	ch     chan func(context.Context)
	cancel context.CancelFunc
	wg     sync.WaitGroup
	logger *slog.Logger
}

func NewBackgroundTaskQueue(logger *slog.Logger) *BackgroundTaskQueue {
	if logger == nil {
		logger = slog.Default()
	}
	ctx, cancel := context.WithCancel(context.Background())
	q := &BackgroundTaskQueue{
		ch:     make(chan func(context.Context), taskQueueCapacity),
		cancel: cancel,
		logger: logger,
	}
	q.wg.Add(1)
	go func() {
		defer q.wg.Done()
		for {
			select {
			case <-ctx.Done():
				return
			case fn, ok := <-q.ch:
				if !ok {
					return
				}
				fn(ctx)
			}
		}
	}()
	return q
}

func (q *BackgroundTaskQueue) TryQueue(fn func(context.Context)) bool {
	if q == nil || fn == nil {
		return false
	}
	select {
	case q.ch <- fn:
		return true
	default:
		return false
	}
}

func (q *BackgroundTaskQueue) Close() {
	if q == nil {
		return
	}
	q.cancel()
	q.wg.Wait()
}

type probeProgress struct {
	mu                sync.Mutex
	TaskID            string
	Total             int
	Completed         int
	IsCompleted       bool
	AllResults        []ProbeResultItem
	LastReportedCount int
	CreatedAt         time.Time
	CompletedAt       *time.Time
}

func (p *probeProgress) addResult(item ProbeResultItem) {
	p.mu.Lock()
	p.AllResults = append(p.AllResults, item)
	p.Completed++
	p.mu.Unlock()
}

func (p *probeProgress) finish(at time.Time) {
	p.mu.Lock()
	p.IsCompleted = true
	p.CompletedAt = &at
	p.mu.Unlock()
}

func (p *probeProgress) snapshot() (total, completed int, done bool, newItems []ProbeResultItem) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.LastReportedCount < len(p.AllResults) {
		newItems = make([]ProbeResultItem, len(p.AllResults)-p.LastReportedCount)
		copy(newItems, p.AllResults[p.LastReportedCount:])
		p.LastReportedCount = len(p.AllResults)
	} else {
		newItems = []ProbeResultItem{}
	}
	return p.Total, p.Completed, p.IsCompleted, newItems
}

// AdminAPI 模型可用性检测与定时检测任务 API。
type AdminAPI struct {
	Writer    *sql.DB
	Reader    *sql.DB
	Probe     *ProbeService
	Scheduler *TaskScheduler
	Queue     *BackgroundTaskQueue
	Now       func() time.Time
	Logger    *slog.Logger

	progMu   sync.Mutex
	progress map[string]*probeProgress
}

func NewAdminAPI(writer, reader *sql.DB, probe *ProbeService, sched *TaskScheduler, queue *BackgroundTaskQueue, logger *slog.Logger) *AdminAPI {
	if logger == nil {
		logger = slog.Default()
	}
	return &AdminAPI{
		Writer:    writer,
		Reader:    reader,
		Probe:     probe,
		Scheduler: sched,
		Queue:     queue,
		Now:       func() time.Time { return time.Now().UTC() },
		Logger:    logger,
		progress:  map[string]*probeProgress{},
	}
}

func (a *AdminAPI) nowUTC() time.Time {
	if a.Now != nil {
		return a.Now().UTC()
	}
	return time.Now().UTC()
}

// MountDetection 注册 /api/admin/detection 路由。
func (a *AdminAPI) MountDetection(r chi.Router) {
	r.Get("/matrix", a.handleMatrix)
	r.Post("/probe/{mappingId}", a.handleProbeSingle)
	r.Post("/probe-model/{modelId}", a.handleProbeModel)
	r.Post("/probe-all", a.handleProbeAll)
	r.Get("/progress/{taskId}", a.handleProgress)
}

// MountTasks 注册 /api/admin/detection-tasks 路由。
func (a *AdminAPI) MountTasks(r chi.Router) {
	r.Get("/", a.handleListTasks)
	r.Post("/", a.handleCreateTask)
	r.Post("/{id}/toggle", a.handleToggleTask)
	r.Post("/{id}/execute", a.handleExecuteTask)
	r.Delete("/{id}", a.handleDeleteTask)
}

func (a *AdminAPI) handleMatrix(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cutoff := domain.FormatDbTime(a.nowUTC().AddDate(0, 0, -7))

	// 取近 7 天最终结果日志；注意不能按 site.IsEnabled 过滤（必须允许探测已禁用站点）。
	var recentLogs []domain.ProxyUsageLog
	if err := storage.QueryAll(ctx, a.Reader, &recentLogs, `IsFinalResult = 1 AND RequestedAt >= ?`, cutoff); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	type siteModel struct{ siteID, reqModel string }
	latestByKey := map[siteModel]domain.ProxyUsageLog{}
	for _, l := range recentLogs {
		k := siteModel{siteID: strings.ToLower(l.TargetSiteId), reqModel: l.RequestModel}
		if prev, ok := latestByKey[k]; !ok || l.RequestedAt.Time.After(prev.RequestedAt.Time) {
			latestByKey[k] = l
		}
	}

	var modelsList []domain.ModelLibraryItem
	if err := storage.QueryAll(ctx, a.Reader, &modelsList, "IsEnabled = 1"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	models := make(map[string]domain.ModelLibraryItem, len(modelsList))
	for _, m := range modelsList {
		models[strings.ToLower(m.Id)] = m
	}

	var sitesList []domain.Site
	if err := storage.QueryAll(ctx, a.Reader, &sitesList, "1=1"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	sites := make(map[string]domain.Site, len(sitesList))
	for _, s := range sitesList {
		sites[strings.ToLower(s.Id)] = s
	}

	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(ctx, a.Reader, &mappings, "IsEnabled = 1"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}

	type siteStatus struct {
		MappingID       string  `json:"mappingId"`
		SiteName        string  `json:"siteName"`
		SiteIsEnabled   bool    `json:"siteIsEnabled"`
		RemoteModelName string  `json:"remoteModelName"`
		LastStatus      string  `json:"lastStatus"`
		LastCheckedAt   *string `json:"lastCheckedAt"`
		LastDurationMs  *int    `json:"lastDurationMs"`
	}
	type modelGroup struct {
		ModelLibraryItemID string       `json:"modelLibraryItemId"`
		ModelName          string       `json:"modelName"`
		DisplayName        string       `json:"displayName"`
		Sites              []siteStatus `json:"sites"`
	}
	grouped := map[string]*modelGroup{}
	for _, m := range mappings {
		mod, okM := models[strings.ToLower(m.ModelLibraryItemId)]
		site, okS := sites[strings.ToLower(m.SiteId)]
		if !okM || !okS {
			continue
		}
		mg := grouped[strings.ToLower(mod.Id)]
		if mg == nil {
			mg = &modelGroup{
				ModelLibraryItemID: mod.Id,
				ModelName:          mod.ModelName,
				DisplayName:        mod.ModelName,
			}
			grouped[strings.ToLower(mod.Id)] = mg
		}
		status := m.LastStatus
		var checked *string
		var dur *int
		if lg, ok := latestByKey[siteModel{siteID: strings.ToLower(m.SiteId), reqModel: mod.ModelName}]; ok {
			status = lg.Status
			s := domain.FormatDbTimeJSON(lg.RequestedAt.Time)
			checked = &s
			d := lg.TotalDurationMs
			dur = &d
		}
		mg.Sites = append(mg.Sites, siteStatus{
			MappingID:       m.Id,
			SiteName:        site.Name,
			SiteIsEnabled:   site.IsEnabled,
			RemoteModelName: m.RemoteModelName,
			LastStatus:      status,
			LastCheckedAt:   checked,
			LastDurationMs:  dur,
		})
	}

	groups := make([]modelGroup, 0, len(grouped))
	for _, mg := range grouped {
		sort.Slice(mg.Sites, func(i, j int) bool { return mg.Sites[i].SiteName < mg.Sites[j].SiteName })
		groups = append(groups, *mg)
	}
	sort.Slice(groups, func(i, j int) bool { return groups[i].DisplayName < groups[j].DisplayName })

	type filterModel struct {
		ID          string `json:"id"`
		DisplayName string `json:"displayName"`
	}
	filters := make([]filterModel, 0, len(groups))
	for _, g := range groups {
		filters = append(filters, filterModel{ID: g.ModelLibraryItemID, DisplayName: g.DisplayName})
	}
	writeRawJSON(w, http.StatusOK, map[string]any{
		"modelGroups":  groups,
		"filterModels": filters,
	})
}

func (a *AdminAPI) handleProbeSingle(w http.ResponseWriter, r *http.Request) {
	mid, ok := mvcbind.ParseGuid(chi.URLParam(r, "mappingId"))
	if !ok {
		writeRawJSON(w, http.StatusNotFound, map[string]string{"message": "映射不存在"})
		return
	}
	res := a.Probe.ProbeMapping(r.Context(), mid, "detection-manual")
	if res.Status == "fail" && res.Error != nil && *res.Error == "映射不存在" {
		writeRawJSON(w, http.StatusNotFound, map[string]string{"message": "映射不存在"})
		return
	}
	writeRawJSON(w, http.StatusOK, res)
}

func (a *AdminAPI) handleProbeModel(w http.ResponseWriter, r *http.Request) {
	modelID, ok := mvcbind.ParseGuid(chi.URLParam(r, "modelId"))
	if !ok {
		writeRawJSON(w, http.StatusBadRequest, map[string]string{"message": "无效模型 ID"})
		return
	}
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), a.Reader, &mappings,
		"IsEnabled = 1 AND LOWER(ModelLibraryItemId) = LOWER(?) AND EXISTS (SELECT 1 FROM ModelLibraryItems ml WHERE LOWER(ml.Id) = LOWER(SiteModelMappings.ModelLibraryItemId) AND ml.IsEnabled = 1)",
		modelID); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	a.enqueueBatchProbe(w, mappings)
}

func (a *AdminAPI) handleProbeAll(w http.ResponseWriter, r *http.Request) {
	var mappings []domain.SiteModelMapping
	if err := storage.QueryAll(r.Context(), a.Reader, &mappings,
		"IsEnabled = 1 AND EXISTS (SELECT 1 FROM ModelLibraryItems ml WHERE LOWER(ml.Id) = LOWER(SiteModelMappings.ModelLibraryItemId) AND ml.IsEnabled = 1)"); err != nil {
		mvcbind.WriteInternalError(w)
		return
	}
	a.enqueueBatchProbe(w, mappings)
}

func (a *AdminAPI) enqueueBatchProbe(w http.ResponseWriter, mappings []domain.SiteModelMapping) {
	a.purgeExpiredProgress()
	taskID := newGUID()[:8]
	prog := &probeProgress{
		TaskID:     taskID,
		Total:      len(mappings),
		AllResults: make([]ProbeResultItem, 0, len(mappings)),
		CreatedAt:  a.nowUTC(),
	}
	a.progMu.Lock()
	a.progress[taskID] = prog
	a.progMu.Unlock()

	if !a.Queue.TryQueue(func(ctx context.Context) {
		defer prog.finish(a.nowUTC())
		for _, m := range mappings {
			item := a.Probe.ProbeMapping(ctx, m.Id, "detection-manual")
			prog.addResult(item)
		}
	}) {
		a.progMu.Lock()
		delete(a.progress, taskID)
		a.progMu.Unlock()
		writeRawJSON(w, http.StatusTooManyRequests, map[string]string{"message": "后台探测任务较多，请稍后重试"})
		return
	}
	writeRawJSON(w, http.StatusOK, map[string]string{"taskId": taskID})
}

func (a *AdminAPI) handleProgress(w http.ResponseWriter, r *http.Request) {
	a.purgeExpiredProgress()
	taskID := chi.URLParam(r, "taskId")
	a.progMu.Lock()
	prog := a.progress[taskID]
	a.progMu.Unlock()
	if prog == nil {
		writeRawJSON(w, http.StatusNotFound, map[string]string{"message": "任务不存在"})
		return
	}
	total, completed, done, items := prog.snapshot()
	writeRawJSON(w, http.StatusOK, map[string]any{
		"taskId":      taskID,
		"total":       total,
		"completed":   completed,
		"isCompleted": done,
		"newResults":  items,
	})
}

func (a *AdminAPI) purgeExpiredProgress() {
	now := a.nowUTC()
	completedCutoff := now.Add(-10 * time.Minute)
	staleCutoff := now.Add(-time.Hour)
	a.progMu.Lock()
	defer a.progMu.Unlock()
	for k, p := range a.progress {
		p.mu.Lock()
		expired := (p.IsCompleted && p.CompletedAt != nil && !p.CompletedAt.After(completedCutoff)) || (!p.IsCompleted && !p.CreatedAt.After(staleCutoff))
		p.mu.Unlock()
		if expired {
			delete(a.progress, k)
		}
	}
}

// ---- /api/admin/detection-tasks（ApiResponse 包装） ----

func (a *AdminAPI) handleListTasks(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	if a.Scheduler != nil {
		_ = a.Scheduler.MigrateLegacyCronTasks(ctx)
	}
	var mappings []domain.SiteModelMapping
	_ = storage.QueryAll(ctx, a.Reader, &mappings, "IsEnabled = 1")
	var sitesList []domain.Site
	_ = storage.QueryAll(ctx, a.Reader, &sitesList, "1=1")
	var modelsList []domain.ModelLibraryItem
	_ = storage.QueryAll(ctx, a.Reader, &modelsList, "IsEnabled = 1")

	sites := map[string]domain.Site{}
	for _, s := range sitesList {
		sites[strings.ToLower(s.Id)] = s
	}
	enabledModels := map[string]domain.ModelLibraryItem{}
	for _, m := range modelsList {
		enabledModels[strings.ToLower(m.Id)] = m
	}

	type targetOpt struct {
		MappingID          string `json:"mappingId"`
		SiteID             string `json:"siteId"`
		SiteName           string `json:"siteName"`
		SiteIsEnabled      bool   `json:"siteIsEnabled"`
		RemoteModelName    string `json:"remoteModelName"`
		ModelLibraryItemID string `json:"modelLibraryItemId"`
		ModelName          string `json:"modelName"`
	}
	avail := make([]targetOpt, 0)
	targetLookup := map[string]targetOpt{}
	for _, m := range mappings {
		s, okS := sites[strings.ToLower(m.SiteId)]
		mod, okM := enabledModels[strings.ToLower(m.ModelLibraryItemId)]
		if !okS || !okM {
			continue
		}
		opt := targetOpt{
			MappingID:          m.Id,
			SiteID:             m.SiteId,
			SiteName:           s.Name,
			SiteIsEnabled:      s.IsEnabled,
			RemoteModelName:    m.RemoteModelName,
			ModelLibraryItemID: m.ModelLibraryItemId,
			ModelName:          mod.ModelName,
		}
		avail = append(avail, opt)
		targetLookup[strings.ToLower(m.Id)] = opt
	}
	sort.Slice(avail, func(i, j int) bool {
		if avail[i].SiteName != avail[j].SiteName {
			return avail[i].SiteName < avail[j].SiteName
		}
		return avail[i].RemoteModelName < avail[j].RemoteModelName
	})

	var tasks []domain.DetectionTask
	if err := storage.QueryAll(ctx, a.Reader, &tasks, "1=1 ORDER BY IsEnabled DESC, Name ASC"); err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	var allModels []domain.ModelLibraryItem
	_ = storage.QueryAll(ctx, a.Reader, &allModels, "1=1")
	modelByID := map[string]domain.ModelLibraryItem{}
	for _, m := range allModels {
		modelByID[strings.ToLower(m.Id)] = m
	}

	var execs []domain.DetectionTaskExecution
	_ = storage.QueryAll(ctx, a.Reader, &execs, "1=1 ORDER BY StartedAt DESC")
	execsByTask := map[string][]domain.DetectionTaskExecution{}
	for _, e := range execs {
		tk := strings.ToLower(e.DetectionTaskId)
		if len(execsByTask[tk]) < 10 {
			execsByTask[tk] = append(execsByTask[tk], e)
		}
	}

	type execDTO struct {
		StartedAt  string  `json:"startedAt"`
		FinishedAt *string `json:"finishedAt"`
		Status     string  `json:"status"`
		Summary    string  `json:"summary"`
	}
	taskDTOs := make([]map[string]any, 0, len(tasks))
	for i := range tasks {
		t := tasks[i]
		dirty := false
		if t.SiteModelMappingId != nil {
			if _, ok := targetLookup[strings.ToLower(*t.SiteModelMappingId)]; !ok {
				t.SiteModelMappingId = nil
				dirty = true
			}
		}
		if t.ModelLibraryItemId != nil {
			if _, ok := modelByID[strings.ToLower(*t.ModelLibraryItemId)]; !ok {
				t.ModelLibraryItemId = nil
				dirty = true
			}
		}
		if dirty {
			_, _ = a.Writer.ExecContext(ctx, `UPDATE DetectionTasks SET SiteModelMappingId=?, ModelLibraryItemId=? WHERE Id=?`,
				nullPtr(t.SiteModelMappingId), nullPtr(t.ModelLibraryItemId), t.Id)
		}

		var modelName, siteName, remoteModelName *string
		var siteIsEnabled *bool
		if t.ModelLibraryItemId != nil {
			if mod, ok := modelByID[strings.ToLower(*t.ModelLibraryItemId)]; ok {
				n := mod.ModelName
				modelName = &n
			}
		}
		if t.SiteModelMappingId != nil {
			if tgt, ok := targetLookup[strings.ToLower(*t.SiteModelMappingId)]; ok {
				sn, rm := tgt.SiteName, tgt.RemoteModelName
				en := tgt.SiteIsEnabled
				siteName, remoteModelName, siteIsEnabled = &sn, &rm, &en
			}
		}
		hist := execsByTask[strings.ToLower(t.Id)]
		histDTO := make([]execDTO, 0, len(hist))
		var lastSum, lastStatus, lastStart *string
		var lastFin *string
		for hi, e := range hist {
			var finStr *string
			if e.FinishedAt != nil && !e.FinishedAt.Time.IsZero() {
				fs := domain.FormatDbTimeJSON(e.FinishedAt.Time)
				finStr = &fs
			}
			stStr := domain.FormatDbTimeJSON(e.StartedAt.Time)
			if hi == 0 {
				su, ss := e.Summary, e.Status
				lastSum, lastStatus, lastStart, lastFin = &su, &ss, &stStr, finStr
			}
			histDTO = append(histDTO, execDTO{StartedAt: stStr, FinishedAt: finStr, Status: e.Status, Summary: e.Summary})
		}
		iv := t.IntervalSeconds
		if iv <= 0 {
			iv = 60
		}
		taskDTOs = append(taskDTOs, map[string]any{
			"id":                      t.Id,
			"name":                    t.Name,
			"intervalSeconds":         iv,
			"isEnabled":               t.IsEnabled,
			"siteModelMappingId":      t.SiteModelMappingId,
			"siteName":                siteName,
			"siteIsEnabled":           siteIsEnabled,
			"remoteModelName":         remoteModelName,
			"modelLibraryItemId":      t.ModelLibraryItemId,
			"modelName":               modelName,
			"createdAt":               domain.FormatDbTimeJSON(t.CreatedAt.Time),
			"lastExecutionSummary":    lastSum,
			"lastExecutionStatus":     lastStatus,
			"lastExecutionStartedAt":  lastStart,
			"lastExecutionFinishedAt": lastFin,
			"executionHistory":        histDTO,
		})
	}
	writeAPIOK(w, map[string]any{"tasks": taskDTOs, "availableTargets": avail}, "")
}

func (a *AdminAPI) handleCreateTask(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name               string  `json:"name"`
		IntervalSeconds    int     `json:"intervalSeconds"`
		SiteModelMappingId *string `json:"siteModelMappingId"`
		ModelLibraryItemId *string `json:"modelLibraryItemId"`
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, &in) != nil {
		writeAPIFail(w, 400, "请求体格式错误", domain.ErrInvalidBody)
		return
	}
	if strings.TrimSpace(in.Name) == "" {
		writeAPIFail(w, 400, "任务名称不能为空", "invalid_input")
		return
	}
	iv := in.IntervalSeconds
	if iv <= 0 {
		iv = 60
	}
	if iv < 10 {
		iv = 10
	} else if iv > 86400 {
		iv = 86400
	}
	var mappingID *string
	if in.SiteModelMappingId != nil && strings.TrimSpace(*in.SiteModelMappingId) != "" && *in.SiteModelMappingId != emptyGUID {
		if g, ok := mvcbind.ParseGuid(*in.SiteModelMappingId); ok {
			mappingID = &g
		} else {
			mappingID = in.SiteModelMappingId
		}
		var cnt int
		_ = a.Reader.QueryRowContext(r.Context(), `SELECT COUNT(*) FROM SiteModelMappings WHERE LOWER(Id)=LOWER(?)`, *mappingID).Scan(&cnt)
		if cnt == 0 {
			writeAPIFail(w, 400, "绑定的站点模型映射不存在", "mapping_not_found")
			return
		}
	}
	var modelID *string
	if in.ModelLibraryItemId != nil && strings.TrimSpace(*in.ModelLibraryItemId) != "" && *in.ModelLibraryItemId != emptyGUID {
		if g, ok := mvcbind.ParseGuid(*in.ModelLibraryItemId); ok {
			modelID = &g
		} else {
			modelID = in.ModelLibraryItemId
		}
	}

	taskID := newGUID()
	nowStr := domain.FormatDbTime(a.nowUTC())
	if _, err := a.Writer.ExecContext(r.Context(),
		`INSERT INTO DetectionTasks(Id, Name, CronExpression, IntervalSeconds, SiteModelMappingId, IsEnabled, ModelLibraryItemId, CreatedAt) VALUES(?,?,?,?,?,1,?,?)`,
		taskID, strings.TrimSpace(in.Name), fmt.Sprintf("interval:%ds", iv), iv, nullPtr(mappingID), nullPtr(modelID), nowStr,
	); err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	writeAPIOK(w, map[string]string{"id": taskID}, fmt.Sprintf("任务 \"%s\" 创建成功，每 %d 秒执行一次", strings.TrimSpace(in.Name), iv))
}

func (a *AdminAPI) handleToggleTask(w http.ResponseWriter, r *http.Request) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeAPIFail(w, 404, "任务不存在", "task_not_found")
		return
	}
	var task domain.DetectionTask
	found, err := storage.QueryFirst(r.Context(), a.Reader, &task, "LOWER(Id) = LOWER(?)", id)
	if err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		writeAPIFail(w, 404, "任务不存在", "task_not_found")
		return
	}
	next := !task.IsEnabled
	val := 0
	label := "禁用"
	if next {
		val = 1
		label = "启用"
	}
	if _, err := a.Writer.ExecContext(r.Context(), `UPDATE DetectionTasks SET IsEnabled=? WHERE Id=?`, val, task.Id); err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	writeAPIOK(w, map[string]bool{"isEnabled": next}, "任务已"+label)
}

func (a *AdminAPI) handleExecuteTask(w http.ResponseWriter, r *http.Request) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeAPIFail(w, 404, "任务不存在", "task_not_found")
		return
	}
	var task domain.DetectionTask
	found, err := storage.QueryFirst(r.Context(), a.Reader, &task, "LOWER(Id) = LOWER(?)", id)
	if err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		writeAPIFail(w, 404, "任务不存在", "task_not_found")
		return
	}
	if a.Scheduler != nil {
		if err := a.Scheduler.ExecuteTask(r.Context(), task.Id); err != nil {
			writeAPIFail(w, 200, "执行失败："+err.Error(), "execute_failed")
			return
		}
	}
	writeAPIOK(w, nil, "任务已触发执行")
}

func (a *AdminAPI) handleDeleteTask(w http.ResponseWriter, r *http.Request) {
	id, ok := mvcbind.ParseGuid(chi.URLParam(r, "id"))
	if !ok {
		writeAPIFail(w, 404, "任务不存在", "task_not_found")
		return
	}
	var task domain.DetectionTask
	found, err := storage.QueryFirst(r.Context(), a.Reader, &task, "LOWER(Id) = LOWER(?)", id)
	if err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	if !found {
		writeAPIFail(w, 404, "任务不存在", "task_not_found")
		return
	}
	_, _ = a.Writer.ExecContext(r.Context(), `DELETE FROM DetectionTaskExecutions WHERE DetectionTaskId=?`, task.Id)
	if _, err := a.Writer.ExecContext(r.Context(), `DELETE FROM DetectionTasks WHERE Id=?`, task.Id); err != nil {
		writeAPIFail(w, 500, err.Error(), domain.ErrInternal)
		return
	}
	writeAPIOK(w, nil, "任务已删除")
}

func nullPtr(p *string) any {
	if p == nil || strings.TrimSpace(*p) == "" {
		return nil
	}
	return *p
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
