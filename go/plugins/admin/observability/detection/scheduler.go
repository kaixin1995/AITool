package detection

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/binary"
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
	MinIntervalSeconds   = 10
	schedulerTickPeriod  = 5 * time.Second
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

// ComputeJitteredDelay 计算带 ±20%（至少 ±3s）抖动的下次调度延迟，且不少于 10s。
func ComputeJitteredDelay(interval time.Duration) time.Duration {
	base := math.Max(float64(MinIntervalSeconds), interval.Seconds())
	jitter := math.Max(3.0, base*0.2)
	var b [4]byte
	_, _ = rand.Read(b[:])
	frac := float64(binary.LittleEndian.Uint32(b[:])) / float64(math.MaxUint32) // [0,1]
	offset := (frac*2 - 1) * jitter
	total := math.Max(float64(MinIntervalSeconds), base+offset)
	return time.Duration(total * float64(time.Second))
}

// TaskScheduler 秒级抖动定时检测调度器。
type TaskScheduler struct {
	Writer *sql.DB
	Reader *sql.DB
	Probe  *ProbeService
	Now    func() time.Time
	Logger *slog.Logger

	mu        sync.Mutex
	nextRunAt map[string]time.Time
}

// NewTaskScheduler 构造调度器。
func NewTaskScheduler(writer, reader *sql.DB, probe *ProbeService, logger *slog.Logger) *TaskScheduler {
	if logger == nil {
		logger = slog.Default()
	}
	return &TaskScheduler{
		Writer:    writer,
		Reader:    reader,
		Probe:     probe,
		Now:       func() time.Time { return time.Now().UTC() },
		Logger:    logger,
		nextRunAt: map[string]time.Time{},
	}
}

func (s *TaskScheduler) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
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
		alive[t.Id] = struct{}{}
		iv := t.IntervalSeconds
		if iv <= 0 {
			iv = 60
		}
		if iv < MinIntervalSeconds {
			iv = MinIntervalSeconds
		}
		interval := time.Duration(iv) * time.Second

		s.mu.Lock()
		due, ok := s.nextRunAt[t.Id]
		if !ok {
			// 首次发现时在首个间隔内随机错峰。
			var b [4]byte
			_, _ = rand.Read(b[:])
			frac := float64(binary.LittleEndian.Uint32(b[:])) / float64(math.MaxUint32)
			due = now.Add(time.Duration(frac * float64(interval)))
			s.nextRunAt[t.Id] = due
		}
		s.mu.Unlock()

		if now.Before(due) {
			continue
		}
		_ = s.ExecuteTask(context.WithoutCancel(ctx), t.Id)
		s.mu.Lock()
		s.nextRunAt[t.Id] = s.nowUTC().Add(ComputeJitteredDelay(interval))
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

// ExecuteTask 同步执行单个检测任务并写回 DetectionTaskExecutions（目标优先级：映射 > 模型 > 全部）。
func (s *TaskScheduler) ExecuteTask(ctx context.Context, taskID string) error {
	var task domain.DetectionTask
	found, err := storage.QueryFirst(ctx, s.Reader, &task, "LOWER(Id) = LOWER(?)", taskID)
	if err != nil || !found || !task.IsEnabled {
		return err
	}

	execID := newGUID()
	startedAt := s.nowUTC()
	if _, err := s.Writer.ExecContext(ctx,
		`INSERT INTO DetectionTaskExecutions(Id, DetectionTaskId, Status, Summary, StartedAt) VALUES(?,?,?,?,?)`,
		execID, task.Id, "running", "", domain.FormatDbTime(startedAt),
	); err != nil {
		return err
	}

	var mappings []domain.SiteModelMapping
	switch {
	case task.SiteModelMappingId != nil && strings.TrimSpace(*task.SiteModelMappingId) != "":
		err = storage.QueryAll(ctx, s.Reader, &mappings,
			"IsEnabled = 1 AND LOWER(Id) = LOWER(?) AND EXISTS (SELECT 1 FROM ModelLibraryItems ml WHERE LOWER(ml.Id) = LOWER(SiteModelMappings.ModelLibraryItemId) AND ml.IsEnabled = 1)",
			*task.SiteModelMappingId)
	case task.ModelLibraryItemId != nil && strings.TrimSpace(*task.ModelLibraryItemId) != "":
		err = storage.QueryAll(ctx, s.Reader, &mappings,
			"IsEnabled = 1 AND LOWER(ModelLibraryItemId) = LOWER(?) AND EXISTS (SELECT 1 FROM ModelLibraryItems ml WHERE LOWER(ml.Id) = LOWER(SiteModelMappings.ModelLibraryItemId) AND ml.IsEnabled = 1)",
			*task.ModelLibraryItemId)
	default:
		err = storage.QueryAll(ctx, s.Reader, &mappings,
			"IsEnabled = 1 AND EXISTS (SELECT 1 FROM ModelLibraryItems ml WHERE LOWER(ml.Id) = LOWER(SiteModelMappings.ModelLibraryItemId) AND ml.IsEnabled = 1)")
	}
	if err != nil {
		return err
	}

	var rt domain.SystemRuntimeSettings
	_, _ = storage.QueryFirst(ctx, s.Reader, &rt, "Id = 1")
	conc := rt.DetectionConcurrency
	if conc < 1 {
		conc = 1
	}

	var succ, fail int
	for i := 0; i < len(mappings); i += conc {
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
				results[idx] = s.Probe.ProbeMapping(ctx, mid, "detection-task")
			}(bi, m.Id)
		}
		wg.Wait()
		for _, r := range results {
			if r.Status == "success" {
				succ++
			} else {
				fail++
			}
		}
	}

	fin := s.nowUTC()
	summary := fmt.Sprintf("共检测 %d 个映射，成功 %d，失败 %d", len(mappings), succ, fail)
	_, err = s.Writer.ExecContext(ctx,
		`UPDATE DetectionTaskExecutions SET Status=?, Summary=?, FinishedAt=? WHERE Id=?`,
		"completed", summary, domain.FormatDbTime(fin), execID,
	)
	return err
}
