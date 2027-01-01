package detection

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const (
	MinIntervalSeconds  = 10
	MaxIntervalSeconds  = 7 * 86400 // 最长支持 7 天（覆盖 5 小时与周额度保活周期）
	MaxJitterSeconds    = 300.0     // 抖动上限 ±5 分钟，防止 4h45m 等长周期任务漂移过大错过刷新窗口
	schedulerTickPeriod = 5 * time.Second

	TargetModeAll      = "all"
	TargetModeMappings = "mappings"
	TargetModeModel    = "model"
)

var legacyCronRe = regexp.MustCompile(`^\*/(\d+)\s+\*\s+\*\s+\*\s+\*$`)

// ParseLegacyCronToSeconds 解析 */N * * * *（分钟步进）旧 Cron 表达式为秒数。
func ParseLegacyCronToSeconds(cronExpr string) (int, bool) {
	m := legacyCronRe.FindStringSubmatch(strings.TrimSpace(cronExpr))
	if len(m) != 2 {
		return 0, false
	}
	mins, err := strconv.Atoi(m[1])
	if err != nil || mins <= 0 {
		return 0, false
	}
	return mins * 60, true
}

// ComputeJitterSeconds 计算给定间隔（秒）对应的对称随机抖动幅度（秒）：±20%，下限 3 秒，上限 300 秒（5 分钟）。
func ComputeJitterSeconds(intervalSeconds int) int {
	base := math.Max(float64(MinIntervalSeconds), float64(intervalSeconds))
	jitter := math.Min(MaxJitterSeconds, math.Max(3.0, base*0.2))
	return int(math.Round(jitter))
}

// ComputeJitteredDelay 计算带 ±20%（至少 ±3s、最多 ±5 分钟）抖动的下次调度延迟，且不少于 10s。
func ComputeJitteredDelay(interval time.Duration) time.Duration {
	base := math.Max(float64(MinIntervalSeconds), interval.Seconds())
	jitter := math.Min(MaxJitterSeconds, math.Max(3.0, base*0.2))
	frac := cryptoUnitFloat()
	offset := (frac*2 - 1) * jitter
	total := math.Max(float64(MinIntervalSeconds), base+offset)
	return time.Duration(total * float64(time.Second))
}

func cryptoUnitFloat() float64 {
	var b [4]byte
	_, _ = rand.Read(b[:])
	return float64(binary.LittleEndian.Uint32(b[:])) / float64(math.MaxUint32) // [0,1]
}

// NormalizeMappingIDList 去重并保留顺序地归一化站点模型映射 ID 列表。
func NormalizeMappingIDList(raw []string) []string {
	out := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		v := strings.TrimSpace(item)
		if v == "" || v == emptyGUID {
			continue
		}
		k := strings.ToLower(v)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, v)
	}
	return out
}

// EncodeMappingIDsJSON 将映射 ID 列表序列化为入库 JSON 文本。
func EncodeMappingIDsJSON(ids []string) *string {
	b, err := json.Marshal(ids)
	if err != nil {
		return nil
	}
	s := string(b)
	return &s
}

// ResolveTaskTargetMode 解析检测任务的目标模式与显式绑定的映射 ID 列表。
// 优先级：SiteModelMappingIdsJson（多选/新版）> SiteModelMappingId（单选旧版）> ModelLibraryItemId（按模型旧版）> 全部。
func ResolveTaskTargetMode(task domain.DetectionTask) (mode string, mappingIDs []string) {
	if task.SiteModelMappingIdsJson != nil && strings.TrimSpace(*task.SiteModelMappingIdsJson) != "" {
		var parsed []string
		if err := json.Unmarshal([]byte(*task.SiteModelMappingIdsJson), &parsed); err == nil {
			return TargetModeMappings, NormalizeMappingIDList(parsed)
		}
	}
	if task.SiteModelMappingId != nil {
		v := strings.TrimSpace(*task.SiteModelMappingId)
		if v != "" && v != emptyGUID {
			return TargetModeMappings, []string{v}
		}
	}
	if task.ModelLibraryItemId != nil {
		v := strings.TrimSpace(*task.ModelLibraryItemId)
		if v != "" && v != emptyGUID {
			return TargetModeModel, nil
		}
	}
	return TargetModeAll, nil
}

func normalizeTaskInterval(iv int) time.Duration {
	if iv <= 0 {
		iv = 60
	}
	if iv < MinIntervalSeconds {
		iv = MinIntervalSeconds
	}
	if iv > MaxIntervalSeconds {
		iv = MaxIntervalSeconds
	}
	return time.Duration(iv) * time.Second
}

// TaskScheduler 秒级抖动定时检测调度器（支持长周期重启续期与并发防重入）。
type TaskScheduler struct {
	Writer *sql.DB
	Reader *sql.DB
	Probe  *ProbeService
	Now    func() time.Time
	Logger *slog.Logger

	mu          sync.Mutex
	nextRunAt   map[string]time.Time
	scheduleGen map[string]uint64
	running     map[string]bool
}

// NewTaskScheduler 构造调度器。
func NewTaskScheduler(writer, reader *sql.DB, probe *ProbeService, logger *slog.Logger) *TaskScheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &TaskScheduler{
		Writer:      writer,
		Reader:      reader,
		Probe:       probe,
		Now:         func() time.Time { return time.Now().UTC() },
		Logger:      logger,
		nextRunAt:   map[string]time.Time{},
		scheduleGen: map[string]uint64{},
		running:     map[string]bool{},
	}
}

func (s *TaskScheduler) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// ResetSchedule 清除指定任务的内存调度点并递增代次（任务编辑、启停切换或删除时调用，
// 防止在途执行结束后用旧间隔写回过期的 nextRunAt）。
func (s *TaskScheduler) ResetSchedule(taskID string) {
	if s == nil {
		return
	}
	key := strings.ToLower(strings.TrimSpace(taskID))
	s.mu.Lock()
	delete(s.nextRunAt, key)
	s.scheduleGen[key]++
	s.mu.Unlock()
}

// RecoverInterruptedExecutions 启动时将上次进程异常退出残留的 running 执行记录收敛为 failed。
func (s *TaskScheduler) RecoverInterruptedExecutions(ctx context.Context) error {
	if s == nil || s.Writer == nil {
		return nil
	}
	_, err := s.Writer.ExecContext(ctx,
		`UPDATE DetectionTaskExecutions SET Status=?, Summary=?, FinishedAt=? WHERE Status='running'`,
		"failed", "服务重启，上次执行已中断", domain.FormatDbTime(s.nowUTC()),
	)
	return err
}

// NextRunAt 返回启用任务的下次预计执行时间（未启用返回 nil）。
func (s *TaskScheduler) NextRunAt(ctx context.Context, task domain.DetectionTask) *time.Time {
	if s == nil || !task.IsEnabled {
		return nil
	}
	due := s.ensureNextRunAt(ctx, task, s.nowUTC())
	return &due
}

func (s *TaskScheduler) ensureNextRunAt(ctx context.Context, task domain.DetectionTask, now time.Time) time.Time {
	key := strings.ToLower(strings.TrimSpace(task.Id))
	s.mu.Lock()
	if due, ok := s.nextRunAt[key]; ok {
		s.mu.Unlock()
		return due
	}
	s.mu.Unlock()

	interval := normalizeTaskInterval(task.IntervalSeconds)
	due := s.computeInitialDue(ctx, task, now, interval)

	s.mu.Lock()
	if existing, ok := s.nextRunAt[key]; ok {
		s.mu.Unlock()
		return existing
	}
	s.nextRunAt[key] = due
	s.mu.Unlock()
	return due
}

// computeInitialDue 根据调度模式计算初始下一次触发点：
// - daily / cron：严格按配置时钟向未来排期；
// - interval：基于最近一次历史执行时间恢复调度节拍，避免服务重启打断 4h45m 等长周期保活节律。
func (s *TaskScheduler) computeInitialDue(ctx context.Context, task domain.DetectionTask, now time.Time, interval time.Duration) time.Time {
	cfg := ParseScheduleConfig(task.ScheduleConfigJson)
	if cfg.ScheduleMode == ScheduleModeDaily || cfg.ScheduleMode == ScheduleModeCron {
		if next, err := ComputeNextScheduledRun(cfg, task.IntervalSeconds, now, true); err == nil {
			return next
		}
		return now.Add(interval)
	}

	if s.Reader != nil {
		var lastStarted sql.NullString
		err := s.Reader.QueryRowContext(ctx,
			`SELECT StartedAt FROM DetectionTaskExecutions WHERE LOWER(DetectionTaskId) = LOWER(?) ORDER BY StartedAt DESC LIMIT 1`,
			task.Id,
		).Scan(&lastStarted)
		if err == nil && lastStarted.Valid && strings.TrimSpace(lastStarted.String) != "" {
			if parsed, perr := domain.ParseDbStoredText(lastStarted.String); perr == nil {
				if candidate, cerr := ComputeNextScheduledRun(cfg, task.IntervalSeconds, parsed.Time.UTC(), true); cerr == nil {
					if candidate.After(now) {
						return candidate
					}
					// 已超期且当前处于生效时段内：在 5~30 秒内错峰补执行；若不在生效时段内则推至下次开窗
					if !isInActiveWindow(now, cfg.ActiveWindowStart, cfg.ActiveWindowEnd) {
						return nextActiveWindowStart(now, cfg.ActiveWindowStart, cfg.ActiveWindowEnd).UTC()
					}
					staggerMax := math.Min(30.0, interval.Seconds())
					delay := 5.0 + cryptoUnitFloat()*math.Max(0, staggerMax-5.0)
					return now.Add(time.Duration(delay * float64(time.Second)))
				}
			}
		}
	}

	// 从未执行过的新任务：
	// - 短周期（≤10 分钟）沿用在首个间隔内随机错峰（并尊重生效时段）；
	// - 长周期（>10 分钟，如 4h45m 额度保活）按创建时间 + 配置周期排期。
	if interval <= 10*time.Minute && cfg.JitterMode != JitterModeOff {
		cand := now.Add(time.Duration(cryptoUnitFloat() * float64(interval)))
		if !isInActiveWindow(cand, cfg.ActiveWindowStart, cfg.ActiveWindowEnd) {
			return nextActiveWindowStart(cand, cfg.ActiveWindowStart, cfg.ActiveWindowEnd).UTC()
		}
		return cand
	}
	if !task.CreatedAt.Time.IsZero() {
		if candidate, cerr := ComputeNextScheduledRun(cfg, task.IntervalSeconds, task.CreatedAt.Time.UTC(), true); cerr == nil {
			if candidate.After(now) {
				return candidate
			}
			if !isInActiveWindow(now, cfg.ActiveWindowStart, cfg.ActiveWindowEnd) {
				return nextActiveWindowStart(now, cfg.ActiveWindowStart, cfg.ActiveWindowEnd).UTC()
			}
			staggerMax := math.Min(30.0, interval.Seconds())
			delay := 5.0 + cryptoUnitFloat()*math.Max(0, staggerMax-5.0)
			return now.Add(time.Duration(delay * float64(time.Second)))
		}
	}
	if next, err := ComputeNextScheduledRun(cfg, task.IntervalSeconds, now, true); err == nil {
		return next
	}
	return now.Add(ComputeJitteredDelay(interval))
}

// MigrateLegacyCronTasks 将 IntervalSeconds <= 0 的旧 Cron 检测任务幂等迁移为秒级间隔。
func (s *TaskScheduler) MigrateLegacyCronTasks(ctx context.Context) error {
	var tasks []domain.DetectionTask
	if err := storage.QueryAll(ctx, s.Reader, &tasks, "IntervalSeconds <= 0"); err != nil {
		return err
	}
	for _, t := range tasks {
		sec, ok := ParseLegacyCronToSeconds(t.CronExpression)
		if !ok {
			sec = 60
		}
		_, _ = s.Writer.ExecContext(ctx, `UPDATE DetectionTasks SET IntervalSeconds=? WHERE Id=?`, sec, t.Id)
	}
	return nil
}

// Tick 单轮 5 秒扫描并同步触发到点的启用任务。
func (s *TaskScheduler) Tick(ctx context.Context) error {
	var tasks []domain.DetectionTask
	if err := storage.QueryAll(ctx, s.Reader, &tasks, "IsEnabled = 1"); err != nil {
		return err
	}
	now := s.nowUTC()
	alive := make(map[string]struct{}, len(tasks))
	for _, t := range tasks {
		key := strings.ToLower(strings.TrimSpace(t.Id))
		alive[key] = struct{}{}
		interval := normalizeTaskInterval(t.IntervalSeconds)
		due := s.ensureNextRunAt(ctx, t, now)
		if now.Before(due) {
			continue
		}
		s.mu.Lock()
		gen := s.scheduleGen[key]
		s.mu.Unlock()

		_ = s.executeTaskInternal(context.WithoutCancel(ctx), t.Id, true)

		cfg := ParseScheduleConfig(t.ScheduleConfigJson)
		after := s.nowUTC()
		if due.After(after) {
			after = due
		}
		nextDue, nerr := ComputeNextScheduledRun(cfg, t.IntervalSeconds, after, true)
		if nerr != nil {
			nextDue = s.nowUTC().Add(ComputeJitteredDelay(interval))
		}

		s.mu.Lock()
		// 仅在执行期间未被编辑/禁用/删除（代次未变）时按本轮策略排下一次；否则交由下轮按最新配置重算。
		if s.scheduleGen[key] == gen {
			s.nextRunAt[key] = nextDue
		}
		s.mu.Unlock()
	}
	s.mu.Lock()
	for id := range s.nextRunAt {
		if _, ok := alive[id]; !ok {
			delete(s.nextRunAt, id)
		}
	}
	s.mu.Unlock()
	return nil
}

// ExecuteTask 同步执行单个已启用检测任务并写回 DetectionTaskExecutions。
func (s *TaskScheduler) ExecuteTask(ctx context.Context, taskID string) error {
	return s.executeTaskInternal(ctx, taskID, true)
}

// ExecuteTaskNow 手动立即执行单个检测任务（允许测试已禁用任务；若任务处于启用态则顺便重置下一次定时排期）。
func (s *TaskScheduler) ExecuteTaskNow(ctx context.Context, taskID string) error {
	return s.executeTaskInternal(ctx, taskID, false)
}

func (s *TaskScheduler) executeTaskInternal(ctx context.Context, taskID string, requireEnabled bool) error {
	var task domain.DetectionTask
	found, err := storage.QueryFirst(ctx, s.Reader, &task, "LOWER(Id) = LOWER(?)", taskID)
	if err != nil || !found {
		return err
	}
	if requireEnabled && !task.IsEnabled {
		return nil
	}

	key := strings.ToLower(strings.TrimSpace(task.Id))
	s.mu.Lock()
	if s.running[key] {
		s.mu.Unlock()
		return errors.New("该任务正在执行中，请稍候")
	}
	s.running[key] = true
	gen := s.scheduleGen[key]
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.running, key)
		s.mu.Unlock()
	}()

	writeCtx := context.WithoutCancel(ctx)
	execID := newGUID()
	startedAt := s.nowUTC()
	if _, err := s.Writer.ExecContext(writeCtx,
		`INSERT INTO DetectionTaskExecutions(Id, DetectionTaskId, Status, Summary, StartedAt) VALUES(?,?,?,?,?)`,
		execID, task.Id, "running", "", domain.FormatDbTime(startedAt),
	); err != nil {
		return err
	}

	mode, mappingIDs := ResolveTaskTargetMode(task)
	mappings, err := s.loadTaskMappings(ctx, mode, mappingIDs, task.ModelLibraryItemId)
	if err != nil {
		fin := s.nowUTC()
		_, _ = s.Writer.ExecContext(writeCtx,
			`UPDATE DetectionTaskExecutions SET Status=?, Summary=?, FinishedAt=? WHERE Id=?`,
			"failed", "加载检测目标失败："+err.Error(), domain.FormatDbTime(fin), execID,
		)
		return err
	}

	cfg := ParseScheduleConfig(task.ScheduleConfigJson)
	probeOpts := ProbeOptions{
		CustomPrompt:    cfg.CustomPrompt,
		MaxOutputTokens: cfg.MaxOutputTokens,
		SkipDisabled:    true,
	}

	var rt domain.SystemRuntimeSettings
	_, _ = storage.QueryFirst(ctx, s.Reader, &rt, "Id = 1")
	conc := rt.DetectionConcurrency
	if cfg.Concurrency > 0 {
		conc = cfg.Concurrency
	}
	if cfg.StaggerDelaySeconds > 0 && cfg.Concurrency == 0 {
		// 开启站点间错峰延迟且未显式指定高并发时，按顺序逐个错峰请求。
		conc = 1
	}
	if conc < 1 {
		conc = 1
	}

	var succ, fail, skipped int
	var failedTargets []string
	var skippedTargets []string
	for i := 0; i < len(mappings); i += conc {
		if i > 0 && cfg.StaggerDelaySeconds > 0 {
			timer := time.NewTimer(time.Duration(cfg.StaggerDelaySeconds) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
			}
		}
		end := i + conc
		if end > len(mappings) {
			end = len(mappings)
		}
		batch := mappings[i:end]
		results := make([]ProbeResultItem, len(batch))
		var wg sync.WaitGroup
		for bi, m := range batch {
			wg.Add(1)
			go func(idx int, mid string) {
				defer wg.Done()
				results[idx] = s.Probe.ProbeMappingWithOptions(ctx, mid, "detection-task", probeOpts)
			}(bi, m.Id)
		}
		wg.Wait()
		for _, r := range results {
			label := strings.TrimSpace(r.SiteName + "/" + r.RemoteModelName)
			if label == "/" || label == "" {
				label = r.MappingID
			}
			switch r.Status {
			case "success":
				succ++
			case "skipped":
				skipped++
				if len(skippedTargets) < 3 {
					skippedTargets = append(skippedTargets, label)
				}
			default:
				fail++
				if len(failedTargets) < 3 {
					failedTargets = append(failedTargets, label)
				}
			}
		}
	}

	fin := s.nowUTC()
	var summary string
	switch {
	case mode == TargetModeMappings && len(mappings) == 0:
		summary = "共检测 0 个映射，成功 0，失败 0（绑定的站点模型已失效或已删除）"
	default:
		base := fmt.Sprintf("共检测 %d 个映射，成功 %d，失败 %d", len(mappings), succ, fail)
		if skipped > 0 {
			skipDetail := "已禁用"
			if len(skippedTargets) > 0 {
				extra := strings.Join(skippedTargets, "、")
				if skipped > len(skippedTargets) {
					extra += fmt.Sprintf(" 等 %d 项", skipped)
				}
				skipDetail += "：" + extra
			}
			base += fmt.Sprintf("，跳过 %d（%s）", skipped, skipDetail)
		}
		if fail > 0 && len(failedTargets) > 0 {
			extra := strings.Join(failedTargets, "、")
			if fail > len(failedTargets) {
				extra += fmt.Sprintf(" 等 %d 项", fail)
			}
			base += fmt.Sprintf("（失败：%s）", extra)
		}
		summary = base
	}

	_, err = s.Writer.ExecContext(writeCtx,
		`UPDATE DetectionTaskExecutions SET Status=?, Summary=?, FinishedAt=? WHERE Id=?`,
		"completed", summary, domain.FormatDbTime(fin), execID,
	)

	// 手动触发启用中的间隔任务后同步顺延下次定时触发点（定点/Cron 模式保持原时钟点不变）。
	if !requireEnabled && task.IsEnabled && cfg.ScheduleMode == ScheduleModeInterval {
		nextDue, nerr := ComputeNextScheduledRun(cfg, task.IntervalSeconds, s.nowUTC(), true)
		if nerr != nil {
			nextDue = s.nowUTC().Add(ComputeJitteredDelay(normalizeTaskInterval(task.IntervalSeconds)))
		}
		s.mu.Lock()
		if s.scheduleGen[key] == gen {
			s.nextRunAt[key] = nextDue
		}
		s.mu.Unlock()
	}
	return err
}

func (s *TaskScheduler) loadTaskMappings(ctx context.Context, mode string, mappingIDs []string, modelID *string) ([]domain.SiteModelMapping, error) {
	switch mode {
	case TargetModeMappings:
		if len(mappingIDs) == 0 {
			return nil, nil
		}
		placeholders := make([]string, len(mappingIDs))
		args := make([]any, len(mappingIDs))
		for i, id := range mappingIDs {
			placeholders[i] = "LOWER(?)"
			args[i] = id
		}
		var rows []domain.SiteModelMapping
		if err := storage.QueryAll(ctx, s.Reader, &rows,
			fmt.Sprintf("LOWER(Id) IN (%s)", strings.Join(placeholders, ",")), args...); err != nil {
			return nil, err
		}
		byLower := make(map[string]domain.SiteModelMapping, len(rows))
		for _, m := range rows {
			byLower[strings.ToLower(m.Id)] = m
		}
		ordered := make([]domain.SiteModelMapping, 0, len(rows))
		for _, id := range mappingIDs {
			if m, ok := byLower[strings.ToLower(id)]; ok {
				ordered = append(ordered, m)
			}
		}
		return ordered, nil
	case TargetModeModel:
		if modelID == nil || strings.TrimSpace(*modelID) == "" {
			return nil, nil
		}
		var rows []domain.SiteModelMapping
		err := storage.QueryAll(ctx, s.Reader, &rows, "LOWER(ModelLibraryItemId) = LOWER(?)", *modelID)
		return rows, err
	default:
		var rows []domain.SiteModelMapping
		err := storage.QueryAll(ctx, s.Reader, &rows, "1=1")
		return rows, err
	}
}
