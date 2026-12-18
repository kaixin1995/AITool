package headers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/kaixin1995/AITool/go/internal/clientversion"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

const (
	maxRetainedVersionTasks = 50
	maxRetainedVersionLogs  = 100
	versionCheckTaskTimeout = 5 * time.Minute
)

// VersionCheckStep 描述查版过程中的单个阶段步骤与耗时。
type VersionCheckStep struct {
	Stage      string     `json:"stage"`
	Label      string     `json:"label"`
	Status     string     `json:"status"` // pending / running / succeeded / failed / skipped / canceled
	StartedAt  time.Time  `json:"startedAt"`
	FinishedAt *time.Time `json:"finishedAt,omitempty"`
	DurationMs int64      `json:"durationMs"`
	Detail     string     `json:"detail,omitempty"`
}

// VersionCheckLogEntry 查版操作与调用日志条目（支持内存与磁盘持久化）。
type VersionCheckLogEntry struct {
	ID             string               `json:"id"`
	TaskID         string               `json:"taskId,omitempty"`
	Trigger        string               `json:"trigger"` // manual / manual-sync / auto-startup / auto-daily / auto-fresh
	ProfileID      string               `json:"profileId"`
	ProfileKey     string               `json:"profileKey"`
	ProfileName    string               `json:"profileName"`
	Status         string               `json:"status"` // running / succeeded / failed / canceled
	StartedAt      time.Time            `json:"startedAt"`
	FinishedAt     *time.Time           `json:"finishedAt,omitempty"`
	DurationMs     int64                `json:"durationMs"`
	CurrentVersion string               `json:"currentVersion,omitempty"`
	LatestVersion  string               `json:"latestVersion,omitempty"`
	Changed        bool                 `json:"changed"`
	UpToDate       bool                 `json:"upToDate"`
	Summary        string               `json:"summary,omitempty"`
	Error          string               `json:"error,omitempty"`
	FeedDurationMs int64                `json:"feedDurationMs"`
	FeedCached     bool                 `json:"feedCached"`
	FeedSources    []ReleaseSourceProbe `json:"feedSources,omitempty"`
	AiDurationMs   int64                `json:"aiDurationMs"`
	AiAttempts     []AiCallAttemptTrace `json:"aiAttempts,omitempty"`
	Steps          []VersionCheckStep   `json:"steps,omitempty"`
}

// VersionCheckTaskSnapshot 异步查版任务的实时进度快照。
type VersionCheckTaskSnapshot struct {
	TaskID         string               `json:"taskId"`
	LogID          string               `json:"logId,omitempty"`
	ProfileID      string               `json:"profileId"`
	ProfileKey     string               `json:"profileKey"`
	ProfileName    string               `json:"profileName"`
	Status         string               `json:"status"` // running / succeeded / failed / canceled
	Percent        int                  `json:"percent"`
	Stage          string               `json:"stage"`
	StageLabel     string               `json:"stageLabel"`
	StageDetail    string               `json:"stageDetail,omitempty"`
	StartedAt      time.Time            `json:"startedAt"`
	UpdatedAt      time.Time            `json:"updatedAt"`
	FinishedAt     *time.Time           `json:"finishedAt,omitempty"`
	ElapsedMs      int64                `json:"elapsedMs"`
	FeedDurationMs int64                `json:"feedDurationMs"`
	FeedCached     bool                 `json:"feedCached"`
	FeedSources    []ReleaseSourceProbe `json:"feedSources,omitempty"`
	AiDurationMs   int64                `json:"aiDurationMs"`
	AiAttempts     []AiCallAttemptTrace `json:"aiAttempts,omitempty"`
	Steps          []VersionCheckStep   `json:"steps,omitempty"`
	Result         map[string]any       `json:"result,omitempty"`
	Error          string               `json:"error,omitempty"`
}

type managedVersionTask struct {
	snap   VersionCheckTaskSnapshot
	cancel context.CancelFunc
}

// VersionCheckTracker 管理查版异步任务进度与操作/调用历史日志。
type VersionCheckTracker struct {
	logPath   string
	logger    *slog.Logger
	nowFn     func() time.Time
	mu        sync.RWMutex
	persistMu sync.Mutex
	tasks     map[string]*managedVersionTask
	taskOrder []string
	logs      []VersionCheckLogEntry
}

func NewVersionCheckTracker(logPath string, logger *slog.Logger, nowFn func() time.Time) *VersionCheckTracker {
	tr := &VersionCheckTracker{
		logPath: strings.TrimSpace(logPath),
		logger:  logger,
		nowFn:   nowFn,
		tasks:   make(map[string]*managedVersionTask),
	}
	tr.loadLogsFromDisk()
	return tr
}

func (t *VersionCheckTracker) nowUTC() time.Time {
	if t != nil && t.nowFn != nil {
		return t.nowFn().UTC()
	}
	return time.Now().UTC()
}

func (t *VersionCheckTracker) log() *slog.Logger {
	if t != nil && t.logger != nil {
		return t.logger
	}
	return slog.Default()
}

func (t *VersionCheckTracker) loadLogsFromDisk() {
	if t.logPath == "" {
		return
	}
	raw, err := os.ReadFile(t.logPath)
	if err != nil || len(raw) == 0 {
		return
	}
	var loaded []VersionCheckLogEntry
	if json.Unmarshal(raw, &loaded) != nil {
		return
	}
	if len(loaded) > maxRetainedVersionLogs {
		loaded = loaded[:maxRetainedVersionLogs]
	}
	t.logs = loaded
}

func (t *VersionCheckTracker) persistLogsAsync(snapshot []VersionCheckLogEntry) {
	if t.logPath == "" {
		return
	}
	t.persistMu.Lock()
	defer t.persistMu.Unlock()
	dir := filepath.Dir(t.logPath)
	if dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.log().Warn("查版操作日志创建目录失败", "path", t.logPath, "error", err)
			return
		}
	}
	b, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return
	}
	tmp := t.logPath + "." + uuid.NewString() + ".tmp"
	if err := os.WriteFile(tmp, b, 0o644); err != nil {
		t.log().Warn("查版操作日志写入临时文件失败", "path", tmp, "error", err)
		return
	}
	if err := os.Rename(tmp, t.logPath); err != nil {
		_ = os.WriteFile(t.logPath, b, 0o644)
		_ = os.Remove(tmp)
	}
}

// RecordLog 将一条完成的操作日志插入队首（最新在前）并按需落盘。
func (t *VersionCheckTracker) RecordLog(entry VersionCheckLogEntry) VersionCheckLogEntry {
	if t == nil {
		return entry
	}
	if strings.TrimSpace(entry.ID) == "" {
		entry.ID = uuid.NewString()
	}
	if entry.StartedAt.IsZero() {
		entry.StartedAt = t.nowUTC()
	}
	cloned := cloneLogEntry(entry)

	t.mu.Lock()
	replaced := false
	for i := range t.logs {
		if t.logs[i].ID == cloned.ID {
			t.logs[i] = cloned
			replaced = true
			break
		}
	}
	if !replaced {
		t.logs = append([]VersionCheckLogEntry{cloned}, t.logs...)
		if len(t.logs) > maxRetainedVersionLogs {
			t.logs = t.logs[:maxRetainedVersionLogs]
		}
	}
	toPersist := make([]VersionCheckLogEntry, len(t.logs))
	copy(toPersist, t.logs)
	t.mu.Unlock()

	t.persistLogsAsync(toPersist)
	return cloned
}

// ListLogs 按条件返回近期查版操作与调用日志（最新在前）。
func (t *VersionCheckTracker) ListLogs(profileID, status string, limit int) []VersionCheckLogEntry {
	if t == nil {
		return nil
	}
	if limit <= 0 || limit > maxRetainedVersionLogs {
		limit = 50
	}
	pid := strings.TrimSpace(profileID)
	st := strings.TrimSpace(status)

	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make([]VersionCheckLogEntry, 0, minInt(limit, len(t.logs)))
	for _, it := range t.logs {
		if pid != "" && !strings.EqualFold(it.ProfileID, pid) {
			continue
		}
		if st != "" && !strings.EqualFold(it.Status, st) {
			continue
		}
		out = append(out, cloneLogEntry(it))
		if len(out) >= limit {
			break
		}
	}
	return out
}

// ClearLogs 清空全部操作与调用日志。
func (t *VersionCheckTracker) ClearLogs() {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.logs = nil
	t.mu.Unlock()
	t.persistLogsAsync([]VersionCheckLogEntry{})
}

// CreateTask 注册一个新的实时进度任务并返回任务 ID 与初始快照。
func (t *VersionCheckTracker) CreateTask(prof headerprofile.Profile, cancel context.CancelFunc) VersionCheckTaskSnapshot {
	now := t.nowUTC()
	taskID := uuid.NewString()
	logID := uuid.NewString()
	snap := VersionCheckTaskSnapshot{
		TaskID:      taskID,
		LogID:       logID,
		ProfileID:   prof.Id,
		ProfileKey:  prof.Key,
		ProfileName: prof.Name,
		Status:      "running",
		Percent:     5,
		Stage:       "validate",
		StageLabel:  "校验模板与版本",
		StageDetail: "正在解析当前请求头模板与 User-Agent 版本号...",
		StartedAt:   now,
		UpdatedAt:   now,
	}
	t.mu.Lock()
	t.tasks[taskID] = &managedVersionTask{snap: snap, cancel: cancel}
	t.taskOrder = append(t.taskOrder, taskID)
	for len(t.taskOrder) > maxRetainedVersionTasks {
		oldID := t.taskOrder[0]
		t.taskOrder = t.taskOrder[1:]
		if old, ok := t.tasks[oldID]; ok && old.snap.Status != "running" {
			delete(t.tasks, oldID)
		}
	}
	t.mu.Unlock()
	return cloneTaskSnapshot(snap, now)
}

// UpdateTask 线程安全更新任务实时状态。
func (t *VersionCheckTracker) UpdateTask(taskID string, fn func(s *VersionCheckTaskSnapshot)) {
	if t == nil || taskID == "" {
		return
	}
	now := t.nowUTC()
	t.mu.Lock()
	if mt, ok := t.tasks[taskID]; ok {
		fn(&mt.snap)
		mt.snap.UpdatedAt = now
		if mt.snap.FinishedAt != nil {
			mt.snap.ElapsedMs = mt.snap.FinishedAt.Sub(mt.snap.StartedAt).Milliseconds()
		} else {
			mt.snap.ElapsedMs = now.Sub(mt.snap.StartedAt).Milliseconds()
		}
	}
	t.mu.Unlock()
}

// GetTask 返回指定任务的实时快照（若不存在返回 false）。
func (t *VersionCheckTracker) GetTask(taskID string) (VersionCheckTaskSnapshot, bool) {
	if t == nil || strings.TrimSpace(taskID) == "" {
		return VersionCheckTaskSnapshot{}, false
	}
	now := t.nowUTC()
	t.mu.RLock()
	mt, ok := t.tasks[taskID]
	if !ok {
		t.mu.RUnlock()
		return VersionCheckTaskSnapshot{}, false
	}
	snap := cloneTaskSnapshot(mt.snap, now)
	t.mu.RUnlock()
	return snap, true
}

// CancelTask 中止正在运行的任务并返回最新快照。
func (t *VersionCheckTracker) CancelTask(taskID string) (VersionCheckTaskSnapshot, bool) {
	if t == nil || strings.TrimSpace(taskID) == "" {
		return VersionCheckTaskSnapshot{}, false
	}
	now := t.nowUTC()
	var cancel context.CancelFunc
	var entry *VersionCheckLogEntry
	t.mu.Lock()
	mt, ok := t.tasks[taskID]
	if !ok {
		t.mu.Unlock()
		return VersionCheckTaskSnapshot{}, false
	}
	if mt.snap.Status == "running" {
		cancel = mt.cancel
		mt.snap.Status = "canceled"
		mt.snap.Stage = "done"
		mt.snap.StageLabel = "已中止查询"
		mt.snap.StageDetail = "用户手动中止了本次版本查询"
		mt.snap.Error = "用户手动中止了本次版本查询"
		mt.snap.FinishedAt = &now
		mt.snap.UpdatedAt = now
		mt.snap.ElapsedMs = now.Sub(mt.snap.StartedAt).Milliseconds()
		for i := range mt.snap.Steps {
			if mt.snap.Steps[i].Status == "running" {
				mt.snap.Steps[i].Status = "canceled"
				fin := now
				mt.snap.Steps[i].FinishedAt = &fin
				mt.snap.Steps[i].DurationMs = fin.Sub(mt.snap.Steps[i].StartedAt).Milliseconds()
				if mt.snap.Steps[i].Detail == "" {
					mt.snap.Steps[i].Detail = "用户手动中止"
				}
			}
		}
		e := snapshotToLogEntry(mt.snap, "manual")
		entry = &e
	}
	snap := cloneTaskSnapshot(mt.snap, now)
	t.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if entry != nil {
		t.RecordLog(*entry)
	}
	return snap, true
}

// CancelAllRunning 停机时取消全部残留后台任务。
func (t *VersionCheckTracker) CancelAllRunning() {
	if t == nil {
		return
	}
	var cancels []context.CancelFunc
	t.mu.Lock()
	for _, mt := range t.tasks {
		if mt.snap.Status == "running" && mt.cancel != nil {
			cancels = append(cancels, mt.cancel)
		}
	}
	t.mu.Unlock()
	for _, fn := range cancels {
		fn()
	}
}

func cloneTaskSnapshot(in VersionCheckTaskSnapshot, now time.Time) VersionCheckTaskSnapshot {
	out := in
	if out.FinishedAt != nil {
		fin := *out.FinishedAt
		out.FinishedAt = &fin
		out.ElapsedMs = fin.Sub(out.StartedAt).Milliseconds()
	} else {
		out.ElapsedMs = now.Sub(out.StartedAt).Milliseconds()
		if out.ElapsedMs < 0 {
			out.ElapsedMs = 0
		}
	}
	if len(in.FeedSources) > 0 {
		out.FeedSources = append([]ReleaseSourceProbe(nil), in.FeedSources...)
	}
	if len(in.AiAttempts) > 0 {
		out.AiAttempts = append([]AiCallAttemptTrace(nil), in.AiAttempts...)
	}
	if len(in.Steps) > 0 {
		out.Steps = make([]VersionCheckStep, len(in.Steps))
		for i, st := range in.Steps {
			out.Steps[i] = st
			if st.FinishedAt != nil {
				fin := *st.FinishedAt
				out.Steps[i].FinishedAt = &fin
			} else if st.Status == "running" {
				out.Steps[i].DurationMs = now.Sub(st.StartedAt).Milliseconds()
				if out.Steps[i].DurationMs < 0 {
					out.Steps[i].DurationMs = 0
				}
			}
		}
	}
	return out
}

func cloneLogEntry(in VersionCheckLogEntry) VersionCheckLogEntry {
	out := in
	if in.FinishedAt != nil {
		fin := *in.FinishedAt
		out.FinishedAt = &fin
	}
	if len(in.FeedSources) > 0 {
		out.FeedSources = append([]ReleaseSourceProbe(nil), in.FeedSources...)
	}
	if len(in.AiAttempts) > 0 {
		out.AiAttempts = append([]AiCallAttemptTrace(nil), in.AiAttempts...)
	}
	if len(in.Steps) > 0 {
		out.Steps = make([]VersionCheckStep, len(in.Steps))
		for i, st := range in.Steps {
			out.Steps[i] = st
			if st.FinishedAt != nil {
				fin := *st.FinishedAt
				out.Steps[i].FinishedAt = &fin
			}
		}
	}
	return out
}

func snapshotToLogEntry(s VersionCheckTaskSnapshot, trigger string) VersionCheckLogEntry {
	entry := VersionCheckLogEntry{
		ID:             s.LogID,
		TaskID:         s.TaskID,
		Trigger:        trigger,
		ProfileID:      s.ProfileID,
		ProfileKey:     s.ProfileKey,
		ProfileName:    s.ProfileName,
		Status:         s.Status,
		StartedAt:      s.StartedAt,
		FinishedAt:     s.FinishedAt,
		DurationMs:     s.ElapsedMs,
		Error:          s.Error,
		FeedDurationMs: s.FeedDurationMs,
		FeedCached:     s.FeedCached,
		FeedSources:    append([]ReleaseSourceProbe(nil), s.FeedSources...),
		AiDurationMs:   s.AiDurationMs,
		AiAttempts:     append([]AiCallAttemptTrace(nil), s.AiAttempts...),
		Steps:          append([]VersionCheckStep(nil), s.Steps...),
	}
	if s.Result != nil {
		if v, ok := s.Result["currentVersion"].(string); ok {
			entry.CurrentVersion = v
		}
		switch lv := s.Result["latestVersion"].(type) {
		case string:
			entry.LatestVersion = lv
		case *string:
			if lv != nil {
				entry.LatestVersion = *lv
			}
		}
		if b, ok := s.Result["changed"].(bool); ok {
			entry.Changed = b
		}
		if b, ok := s.Result["upToDate"].(bool); ok {
			entry.UpToDate = b
		}
		if v, ok := s.Result["note"].(string); ok && strings.TrimSpace(v) != "" {
			entry.Summary = v
		} else if v, ok := s.Result["summary"].(*string); ok && v != nil && strings.TrimSpace(*v) != "" {
			entry.Summary = *v
		}
	}
	if entry.Summary == "" && entry.Error != "" {
		entry.Summary = entry.Error
	}
	return entry
}

// versionCheckRunner 统一驱动同步/异步查版的步骤汇报与日志留档。
type versionCheckRunner struct {
	tracker *VersionCheckTracker
	taskID  string
	logID   string
	trigger string
	prof    headerprofile.Profile

	mu             sync.Mutex
	startedAt      time.Time
	steps          []VersionCheckStep
	feedDurationMs int64
	feedCached     bool
	feedSources    []ReleaseSourceProbe
	aiDurationMs   int64
	aiAttempts     []AiCallAttemptTrace
}

func newVersionCheckRunner(tracker *VersionCheckTracker, taskID, logID, trigger string, prof headerprofile.Profile) *versionCheckRunner {
	now := time.Now().UTC()
	if tracker != nil {
		now = tracker.nowUTC()
	}
	if logID == "" {
		logID = uuid.NewString()
	}
	return &versionCheckRunner{
		tracker:   tracker,
		taskID:    taskID,
		logID:     logID,
		trigger:   trigger,
		prof:      prof,
		startedAt: now,
	}
}

func (r *versionCheckRunner) nowUTC() time.Time {
	if r.tracker != nil {
		return r.tracker.nowUTC()
	}
	return time.Now().UTC()
}

func (r *versionCheckRunner) startStep(stage, label, detail string, percent int) int {
	now := r.nowUTC()
	r.mu.Lock()
	r.steps = append(r.steps, VersionCheckStep{
		Stage:     stage,
		Label:     label,
		Status:    "running",
		StartedAt: now,
		Detail:    detail,
	})
	idx := len(r.steps) - 1
	stepsCopy := append([]VersionCheckStep(nil), r.steps...)
	r.mu.Unlock()

	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		if s.Status != "running" {
			return
		}
		s.Percent = percent
		s.Stage = stage
		s.StageLabel = label
		s.StageDetail = detail
		s.Steps = stepsCopy
	})
	return idx
}

func (r *versionCheckRunner) updateStepDetail(idx int, detail string, percent int) {
	r.mu.Lock()
	if idx >= 0 && idx < len(r.steps) {
		r.steps[idx].Detail = detail
	}
	stepsCopy := append([]VersionCheckStep(nil), r.steps...)
	r.mu.Unlock()

	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		if s.Status != "running" {
			return
		}
		if percent > s.Percent {
			s.Percent = percent
		}
		s.StageDetail = detail
		s.Steps = stepsCopy
	})
}

func (r *versionCheckRunner) finishStep(idx int, status, detail string, percent int) {
	now := r.nowUTC()
	r.mu.Lock()
	if idx >= 0 && idx < len(r.steps) {
		r.steps[idx].Status = status
		fin := now
		r.steps[idx].FinishedAt = &fin
		r.steps[idx].DurationMs = fin.Sub(r.steps[idx].StartedAt).Milliseconds()
		if detail != "" {
			r.steps[idx].Detail = detail
		}
	}
	stepsCopy := append([]VersionCheckStep(nil), r.steps...)
	r.mu.Unlock()

	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		if s.Status != "running" {
			return
		}
		if percent > s.Percent {
			s.Percent = percent
		}
		if detail != "" {
			s.StageDetail = detail
		}
		s.Steps = stepsCopy
	})
}

func (r *versionCheckRunner) setFeedInfo(durationMs int64, cached bool, probes []ReleaseSourceProbe) {
	r.mu.Lock()
	r.feedDurationMs = durationMs
	r.feedCached = cached
	r.feedSources = append([]ReleaseSourceProbe(nil), probes...)
	probesCopy := append([]ReleaseSourceProbe(nil), r.feedSources...)
	r.mu.Unlock()

	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		s.FeedDurationMs = durationMs
		s.FeedCached = cached
		s.FeedSources = probesCopy
	})
}

func (r *versionCheckRunner) onAiAttempt(stepIdx int, ev AiCallAttemptTrace) {
	r.mu.Lock()
	replaced := false
	for i := range r.aiAttempts {
		if r.aiAttempts[i].AttemptIndex == ev.AttemptIndex {
			r.aiAttempts[i] = ev
			replaced = true
			break
		}
	}
	if !replaced {
		r.aiAttempts = append(r.aiAttempts, ev)
	}
	attemptsCopy := append([]AiCallAttemptTrace(nil), r.aiAttempts...)
	r.mu.Unlock()

	effortText := ev.ReasoningEffort
	if effortText == "" {
		effortText = "默认"
	}
	candInfo := ""
	if ev.CandidateTotal > 1 {
		candInfo = fmt.Sprintf("（候选 %d/%d）", ev.CandidateIndex, ev.CandidateTotal)
	}
	detail := ""
	pct := 55
	if ev.Status == "running" {
		detail = fmt.Sprintf("正在调用 %s / %s%s，思考等级：%s...", safeLabel(ev.SiteName, "默认站点"), safeLabel(ev.ModelName, "默认模型"), candInfo, effortText)
		if ev.CandidateTotal > 0 {
			pct = 50 + (ev.CandidateIndex*25)/(ev.CandidateTotal+1)
		}
	} else if ev.Status == "success" {
		detail = fmt.Sprintf("已收到 %s / %s 响应（HTTP %d，耗时 %dms，输入 %d / 输出 %d tokens）",
			safeLabel(ev.SiteName, "默认站点"), safeLabel(ev.ModelName, "默认模型"), ev.HttpStatus, ev.DurationMs, ev.InputTokens, ev.OutputTokens)
		pct = 82
	} else {
		detail = fmt.Sprintf("%s / %s 调用失败%s（HTTP %d，耗时 %dms）：%s",
			safeLabel(ev.SiteName, "默认站点"), safeLabel(ev.ModelName, "默认模型"), candInfo, ev.HttpStatus, ev.DurationMs, truncateRunes(ev.Error, 120))
		if ev.CandidateTotal > 0 {
			pct = 55 + (ev.CandidateIndex*25)/(ev.CandidateTotal+1)
		}
	}

	r.updateStepDetail(stepIdx, detail, pct)
	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		s.AiAttempts = attemptsCopy
	})
}

func (r *versionCheckRunner) setAiDuration(ms int64) {
	r.mu.Lock()
	r.aiDurationMs = ms
	r.mu.Unlock()
	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		s.AiDurationMs = ms
	})
}

func (r *versionCheckRunner) syncTask(fn func(s *VersionCheckTaskSnapshot)) {
	if r.tracker != nil && r.taskID != "" {
		r.tracker.UpdateTask(r.taskID, fn)
	}
}

func (r *versionCheckRunner) finalize(ctx context.Context, result map[string]any, errMsg string) map[string]any {
	now := r.nowUTC()
	elapsed := now.Sub(r.startedAt).Milliseconds()
	if elapsed < 0 {
		elapsed = 0
	}

	status := "succeeded"
	if errors.Is(ctx.Err(), context.Canceled) {
		status = "canceled"
		if errMsg == "" {
			errMsg = "用户手动中止了本次版本查询"
		}
	} else if errMsg != "" {
		status = "failed"
	} else if result != nil {
		if ok, exists := result["success"].(bool); exists && !ok {
			status = "failed"
			if e, _ := result["error"].(string); e != "" {
				errMsg = e
			}
		}
	}

	if result == nil {
		result = map[string]any{
			"success": false,
			"error":   errMsg,
		}
	}
	result["logId"] = r.logID
	result["durationMs"] = elapsed

	r.mu.Lock()
	// 兜底把未关闭的步骤按终态收敛
	for i := range r.steps {
		if r.steps[i].Status == "running" {
			fin := now
			r.steps[i].FinishedAt = &fin
			r.steps[i].DurationMs = fin.Sub(r.steps[i].StartedAt).Milliseconds()
			if status == "canceled" {
				r.steps[i].Status = "canceled"
			} else if status == "failed" {
				r.steps[i].Status = "failed"
				if errMsg != "" {
					r.steps[i].Detail = errMsg
				}
			} else {
				r.steps[i].Status = "succeeded"
			}
		}
	}
	stepsCopy := append([]VersionCheckStep(nil), r.steps...)
	feedSourcesCopy := append([]ReleaseSourceProbe(nil), r.feedSources...)
	aiAttemptsCopy := append([]AiCallAttemptTrace(nil), r.aiAttempts...)
	feedDur := r.feedDurationMs
	feedCached := r.feedCached
	aiDur := r.aiDurationMs
	r.mu.Unlock()

	finCopy := now
	stageLabel := "查询完成"
	stageDetail := "已完成版本检查与对比"
	if status == "failed" {
		stageLabel = "查询失败"
		stageDetail = errMsg
	} else if status == "canceled" {
		stageLabel = "已中止查询"
		stageDetail = errMsg
	} else if note, _ := result["note"].(string); note != "" {
		stageDetail = note
	}

	alreadyCanceled := false
	if r.tracker != nil && r.taskID != "" {
		if snap, ok := r.tracker.GetTask(r.taskID); ok && snap.Status == "canceled" {
			alreadyCanceled = true
		}
	}

	if r.tracker != nil && !alreadyCanceled {
		entry := VersionCheckLogEntry{
			ID:             r.logID,
			TaskID:         r.taskID,
			Trigger:        r.trigger,
			ProfileID:      r.prof.Id,
			ProfileKey:     r.prof.Key,
			ProfileName:    r.prof.Name,
			Status:         status,
			StartedAt:      r.startedAt,
			FinishedAt:     &finCopy,
			DurationMs:     elapsed,
			Error:          errMsg,
			FeedDurationMs: feedDur,
			FeedCached:     feedCached,
			FeedSources:    feedSourcesCopy,
			AiDurationMs:   aiDur,
			AiAttempts:     aiAttemptsCopy,
			Steps:          stepsCopy,
		}
		if v, ok := result["currentVersion"].(string); ok {
			entry.CurrentVersion = v
		}
		switch lv := result["latestVersion"].(type) {
		case string:
			entry.LatestVersion = lv
		case *string:
			if lv != nil {
				entry.LatestVersion = *lv
			}
		}
		if b, ok := result["changed"].(bool); ok {
			entry.Changed = b
		}
		if b, ok := result["upToDate"].(bool); ok {
			entry.UpToDate = b
		}
		if v, ok := result["note"].(string); ok && strings.TrimSpace(v) != "" {
			entry.Summary = v
		} else if v, ok := result["summary"].(*string); ok && v != nil && strings.TrimSpace(*v) != "" {
			entry.Summary = *v
		} else if errMsg != "" {
			entry.Summary = errMsg
		}
		r.tracker.RecordLog(entry)
	}

	// 先完成日志落盘再将任务置为终态，确保外部轮询观察到终态时日志已可读可持久化。
	r.syncTask(func(s *VersionCheckTaskSnapshot) {
		// 若此前已被 CancelTask 标记为 canceled，保持 canceled 终态不被覆盖。
		if s.Status == "canceled" {
			return
		}
		s.Status = status
		s.Percent = 100
		s.Stage = "done"
		s.StageLabel = stageLabel
		s.StageDetail = stageDetail
		s.FinishedAt = &finCopy
		s.ElapsedMs = elapsed
		s.FeedDurationMs = feedDur
		s.FeedCached = feedCached
		s.FeedSources = feedSourcesCopy
		s.AiDurationMs = aiDur
		s.AiAttempts = aiAttemptsCopy
		s.Steps = stepsCopy
		s.Result = result
		s.Error = errMsg
	})

	return result
}

// executeVersionCheck 执行完整的 AI 查最新版管线（同步端点与异步进度任务共享同一份逻辑）。
func (a *AdminAPI) executeVersionCheck(ctx context.Context, prof headerprofile.Profile, taskID, logID, trigger string) map[string]any {
	runner := newVersionCheckRunner(a.tracker, taskID, logID, trigger, prof)

	// 阶段 1：校验方案与提取当前版本
	s1 := runner.startStep("validate", "校验请求头模板", "正在检查 AI 助手配置与 User-Agent 版本号...", 10)
	if a.d.AiComplete == nil {
		runner.finishStep(s1, "failed", "AI 助手服务不可用", 100)
		return runner.finalize(ctx, nil, "AI 助手服务不可用")
	}
	if prof.HeadersJson == nil || strings.TrimSpace(*prof.HeadersJson) == "" {
		runner.finishStep(s1, "failed", "该方案没有配置任何请求头，无法识别版本", 100)
		return runner.finalize(ctx, nil, "该方案没有配置任何请求头，无法识别版本")
	}
	hdrs, err := prof.HeaderMap()
	if err != nil || len(hdrs) == 0 {
		runner.finishStep(s1, "failed", "该方案没有配置任何请求头，无法识别版本", 100)
		return runner.finalize(ctx, nil, "该方案没有配置任何请求头，无法识别版本")
	}
	userAgent := findHeaderCI(hdrs, "User-Agent")
	if strings.TrimSpace(userAgent) == "" {
		runner.finishStep(s1, "failed", "该方案未配置 User-Agent 请求头，无法识别版本", 100)
		return runner.finalize(ctx, nil, "该方案未配置 User-Agent 请求头，无法识别版本")
	}
	curVer := clientversion.ExtractVersion(userAgent)
	if curVer == "" {
		errMsg := "无法从 User-Agent 中识别版本号：" + userAgent
		runner.finishStep(s1, "failed", errMsg, 100)
		return runner.finalize(ctx, nil, errMsg)
	}
	runner.finishStep(s1, "succeeded", fmt.Sprintf("识别当前版本：%s（User-Agent: %s）", curVer, truncateRunes(userAgent, 80)), 18)

	if ctx.Err() != nil {
		return runner.finalize(ctx, nil, summarizeNetworkErr(ctx.Err()))
	}

	// 特殊分支：Claude Code Desktop（多源探测 + AI 摘要）
	if strings.EqualFold(prof.Key, headerprofile.KeyClaudeCodeDesktop) {
		return a.executeClaudeDesktopVersionCheck(ctx, prof, hdrs, userAgent, curVer, runner)
	}

	// 阶段 2：并发抓取官方发布源
	s2 := runner.startStep("fetch_feeds", "抓取官方发布源", fmt.Sprintf("正在并行探测「%s」对应的官方发布源...", prof.Name), 25)
	var feed ReleaseFeedResult
	if a.d.ReleaseFeed != nil {
		feed = a.d.ReleaseFeed.Lookup(ctx, prof.Key)
		runner.setFeedInfo(feed.DurationMs, feed.Cached, feed.Probes)
	}
	if ctx.Err() != nil {
		runner.finishStep(s2, "canceled", "官方发布源抓取被中止", 45)
		return runner.finalize(ctx, nil, summarizeNetworkErr(ctx.Err()))
	}
	if feed.Success {
		cacheTag := ""
		if feed.Cached {
			cacheTag = "（命中 30 分钟本地缓存）"
		}
		runner.finishStep(s2, "succeeded", fmt.Sprintf("已获取官方发布源：%s%s，耗时 %dms", feed.SourceLabels, cacheTag, feed.DurationMs), 45)
	} else if len(feed.Probes) > 0 {
		runner.finishStep(s2, "failed", fmt.Sprintf("已探测 %d 个官方源但均未提取到有效版本摘要（耗时 %dms）", len(feed.Probes), feed.DurationMs), 45)
	} else {
		runner.finishStep(s2, "skipped", "该模板未配置内置官方发布源，将直接交由 AI 助手分析", 45)
	}

	if !feed.Success && (strings.EqualFold(prof.Key, headerprofile.KeyAntigravityDesktop) || strings.EqualFold(prof.Key, headerprofile.KeyAntigravity)) {
		return runner.finalize(ctx, nil, "未能从 Antigravity 官方更新日志识别对应产品板块，请手动核实；不会使用 AI 记忆推算版本。")
	}

	// 阶段 3：调用 AI 助手归纳最新版本
	s3 := runner.startStep("ai_analyze", "调用 AI 助手分析", "正在准备提示词并请求默认 AI 站点/模型...", 50)
	var prompt string
	if feed.Success {
		prompt = fmt.Sprintf("下面是从客户端「%s」（标识：%s）官方更新页提取的文本摘要（来自 %s）。\n%s\n\n当前 User-Agent：%s\n当前使用的版本：%s\n\n请只根据上面的摘要归纳：\n1. version 填该客户端已发布的最新版本（允许灰度版 [灰度中]、测试版、beta、alpha、rc、preview 等预发布版本；去掉 v / rust-v 等 tag 前缀，只留版本号本身，如 5.12.2 或 0.149.0-alpha.4；没有比当前版本更新的版本时，填当前版本号）。\n2. 只要摘要中存在比当前版本更新的版本（包括灰度版/测试版/预发布版），就应返回该最新版本并将 known 填 true；确实没有更新时 known 填 true 并填当前版本号。\n3. note 用一句话说明依据（来源、版本号与发布日期，若为灰度/测试版可注明）。摘要中完全找不到版本号时 known 填 false。\n4. 只输出一个 JSON 对象：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。不要输出其他任何文字或代码块围栏。",
			prof.Name, prof.Key, feed.SourceLabels, feed.Facts, userAgent, curVer)
	} else {
		prompt = fmt.Sprintf("请告诉我以下软件客户端当前官方最新发布的版本号（允许灰度版、测试版、beta、alpha、rc、preview 等已公开发布的版本）。\n\n客户端名称：%s（标识：%s）\n当前 User-Agent：%s\n当前使用的版本：%s\n\n要求：\n1. version 只填版本号本身（例如 1.2.3 或 1.2.3-beta.1，不要 v 前缀，不要整段 User-Agent）。\n2. 如果你确定该客户端的最新版本，known 填 true；不确定或不知道该客户端时 known 填 false，此时 version 可留空。\n3. 只输出一个 JSON 对象，格式：{\"version\":\"x.y.z\",\"known\":true,\"note\":\"一句话说明\"}。不要输出其他任何文字或代码块围栏。",
			prof.Name, prof.Key, userAgent, curVer)
	}

	aiCtx := WithAiCallPurpose(ctx, "header-version-check:"+prof.Key)
	aiCtx = WithAiCallObserver(aiCtx, func(ev AiCallAttemptTrace) {
		runner.onAiAttempt(s3, ev)
	})
	aiStarted := time.Now()
	aiText, aerr := a.d.AiComplete(aiCtx, prompt)
	aiDur := time.Since(aiStarted).Milliseconds()
	runner.setAiDuration(aiDur)

	if ctx.Err() != nil {
		runner.finishStep(s3, "canceled", fmt.Sprintf("AI 助手调用已中止（已等待 %dms）", aiDur), 85)
		return runner.finalize(ctx, nil, summarizeNetworkErr(ctx.Err()))
	}
	if aerr != nil {
		runner.finishStep(s3, "failed", fmt.Sprintf("AI 调用失败（耗时 %dms）：%s", aiDur, aerr.Error()), 85)
		return runner.finalize(ctx, nil, aerr.Error())
	}
	runner.finishStep(s3, "succeeded", fmt.Sprintf("AI 助手已返回结果（耗时 %dms）", aiDur), 85)

	// 阶段 4：解析 JSON、版本对比与生成建议请求头
	s4 := runner.startStep("parse_diff", "解析版本与生成对比", "正在提取 AI 返回的 JSON 并对比当前版本号...", 90)
	parsed := extractJSONBlock(aiText)
	var verInfo struct {
		Version any    `json:"version"`
		Known   any    `json:"known"`
		Note    string `json:"note"`
	}
	if json.Unmarshal([]byte(parsed), &verInfo) != nil {
		runner.finishStep(s4, "failed", "AI 返回内容无法解析为合法 JSON 版本对象", 100)
		return runner.finalize(ctx, nil, "AI 返回内容无法解析为版本信息，请重试或手动更新")
	}
	known := parseBoolAny(verInfo.Known)
	rawVer := ""
	switch v := verInfo.Version.(type) {
	case string:
		rawVer = v
	case float64:
		rawVer = fmt.Sprintf("%g", v)
	}
	latest := normalizeVersionTag(rawVer)
	useVer := false
	if latest != "" {
		if feed.Success {
			useVer = strings.EqualFold(latest, curVer) || strings.Contains(strings.ToLower(feed.Facts), strings.ToLower(latest))
		} else {
			useVer = known
		}
	}
	var sourceNote *string
	if feed.Success {
		s := "数据来源：" + feed.SourceLabels
		sourceNote = &s
	}
	if !useVer || latest == "" {
		note := verInfo.Note
		if note == "" {
			note = "AI 表示无法确定该客户端的最新版本，请手动核实"
		}
		runner.finishStep(s4, "succeeded", "AI 无法确认更高版本，保留当前版本 "+curVer, 100)
		return runner.finalize(ctx, map[string]any{
			"success":             true,
			"upToDate":            true,
			"changed":             false,
			"currentVersion":      curVer,
			"latestVersion":       nil,
			"note":                note,
			"sourceNote":          sourceNote,
			"currentHeadersJson":  prof.HeadersJson,
			"proposedHeadersJson": prof.HeadersJson,
		}, "")
	}

	upToDate := clientversion.CompareVersions(latest, curVer) <= 0
	proposedJSON := *prof.HeadersJson
	if !upToDate {
		updated := make(map[string]string, len(hdrs))
		for k, v := range hdrs {
			if strings.EqualFold(k, "User-Agent") {
				updated[k] = clientversion.ReplaceProductVersions(userAgent, curVer, latest)
			} else if strings.EqualFold(strings.TrimSpace(v), curVer) {
				updated[k] = latest
			} else {
				updated[k] = v
			}
		}
		if b, merr := json.MarshalIndent(updated, "", "  "); merr == nil {
			proposedJSON = string(b)
		}
	}
	if upToDate {
		runner.finishStep(s4, "succeeded", fmt.Sprintf("当前版本 %s 已是最新（检测版本 %s）", curVer, latest), 100)
	} else {
		runner.finishStep(s4, "succeeded", fmt.Sprintf("发现新版本：%s → %s，已生成请求头差异对比", curVer, latest), 100)
	}
	return runner.finalize(ctx, map[string]any{
		"success":             true,
		"upToDate":            upToDate,
		"changed":             !upToDate,
		"currentVersion":      curVer,
		"latestVersion":       latest,
		"note":                verInfo.Note,
		"sourceNote":          sourceNote,
		"currentHeadersJson":  prof.HeadersJson,
		"proposedHeadersJson": proposedJSON,
	}, "")
}

func (a *AdminAPI) executeClaudeDesktopVersionCheck(
	ctx context.Context,
	prof headerprofile.Profile,
	hdrs map[string]string,
	userAgent, curVer string,
	runner *versionCheckRunner,
) map[string]any {
	if !reClaudeCLIUA.MatchString(userAgent) {
		return runner.finalize(ctx, nil, "该方案的 User-Agent 未包含可识别的 claude-cli 版本")
	}
	if a.d.ReleaseFeed == nil {
		return runner.finalize(ctx, nil, "版本来源查询不可用")
	}

	s2 := runner.startStep("fetch_feeds", "抓取 Claude 多源发布信息", "正在并行探测 Claude Code 官方更新日志、npm 与 Desktop 发布页...", 25)
	feedStart := time.Now()
	sources := a.d.ReleaseFeed.LookupClaudeDesktop(ctx)
	feedDur := time.Since(feedStart).Milliseconds()
	probes := make([]ReleaseSourceProbe, 0, len(sources))
	okCount := 0
	for _, src := range sources {
		pr := ReleaseSourceProbe{
			Key:        src.Key,
			Label:      src.Label,
			URL:        src.URL,
			HttpStatus: src.HttpStatus,
			DurationMs: src.DurationMs,
		}
		if src.Version != nil && *src.Version != "" {
			pr.Status = "ok"
			pr.ParsedInfo = *src.Version
			okCount++
		} else {
			pr.Status = "failed"
			if src.Error != nil {
				pr.Error = *src.Error
			}
		}
		probes = append(probes, pr)
	}
	runner.setFeedInfo(feedDur, false, probes)
	if ctx.Err() != nil {
		runner.finishStep(s2, "canceled", "多源探测已中止", 50)
		return runner.finalize(ctx, nil, summarizeNetworkErr(ctx.Err()))
	}
	runner.finishStep(s2, "succeeded", fmt.Sprintf("完成 %d/%d 个发布源探测（耗时 %dms）", okCount, len(sources), feedDur), 50)

	var cli, npm, desk *string
	for _, s := range sources {
		switch s.Key {
		case "cli":
			cli = s.Version
		case "npm":
			npm = s.Version
		case "desktop":
			desk = s.Version
		}
	}
	conflict := cli != nil && npm != nil && *cli != *npm
	var curDesk *string
	if d := strings.TrimSpace(findHeaderCI(hdrs, "Anthropic-Client-Version")); reStrictVer.MatchString(d) {
		curDesk = &d
	}
	var latestCLI *string
	if !conflict {
		if cli != nil {
			latestCLI = cli
		} else {
			latestCLI = npm
		}
	}

	s3 := runner.startStep("ai_analyze", "调用 AI 助手归纳差异", "正在调用默认 AI 站点/模型归纳 Claude Desktop 版本变化...", 55)
	aiCtx := WithAiCallPurpose(ctx, "header-version-check:"+prof.Key)
	aiCtx = WithAiCallObserver(aiCtx, func(ev AiCallAttemptTrace) {
		runner.onAiAttempt(s3, ev)
	})
	aiStarted := time.Now()
	var sumPtr *string
	content, aiErr := a.d.AiComplete(aiCtx, fmt.Sprintf("请简要归纳 Claude Desktop 最新版本差异，当前 CLI %s，npm=%v，desktop=%v。", curVer, ptrStr(npm), ptrStr(desk)))
	aiDur := time.Since(aiStarted).Milliseconds()
	runner.setAiDuration(aiDur)
	if ctx.Err() != nil {
		runner.finishStep(s3, "canceled", fmt.Sprintf("AI 归纳已中止（已等待 %dms）", aiDur), 90)
		return runner.finalize(ctx, nil, summarizeNetworkErr(ctx.Err()))
	}
	if aiErr == nil && strings.TrimSpace(content) != "" {
		sumPtr = &content
		runner.finishStep(s3, "succeeded", fmt.Sprintf("AI 归纳完成（耗时 %dms）", aiDur), 92)
	} else if aiErr != nil {
		// Claude Desktop 分支允许 AI 摘要降级失败而仍返回多源版本比对结果，但在步骤里如实暴露错误原因便于排查。
		runner.finishStep(s3, "failed", fmt.Sprintf("AI 摘要生成失败（已降级仅展示多源版本，耗时 %dms）：%s", aiDur, aiErr.Error()), 92)
	} else {
		runner.finishStep(s3, "skipped", fmt.Sprintf("AI 返回空摘要（耗时 %dms）", aiDur), 92)
	}

	changed := (latestCLI != nil && clientversion.CompareVersions(*latestCLI, curVer) > 0) ||
		(desk != nil && curDesk != nil && clientversion.CompareVersions(*desk, *curDesk) > 0)

	return runner.finalize(ctx, map[string]any{
		"success":               true,
		"upToDate":              !changed,
		"changed":               changed,
		"currentVersion":        curVer,
		"currentDesktopVersion": curDesk,
		"latestVersion":         latestCLI,
		"latestDesktopVersion":  desk,
		"cliConflict":           conflict,
		"sources":               sources,
		"summary":               sumPtr,
		"checkedAt":             time.Now().UTC(),
		"currentHeadersJson":    prof.HeadersJson,
		"note":                  "Desktop 来源为第三方，Windows 版本未核实；SDK、Node、Stainless 和 beta 不自动推算。",
	}, "")
}

func safeLabel(v, fallback string) string {
	if strings.TrimSpace(v) != "" {
		return v
	}
	return fallback
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
