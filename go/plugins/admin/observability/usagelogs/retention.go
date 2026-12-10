package usagelogs

import (
	"context"
	"database/sql"
	"log/slog"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

const defaultPruneHourLocal = 3

// PruneResult 单次日志保留清理摘要。
type PruneResult struct {
	UsageLogPrunedCount int
}

// RetentionService 根据 SystemRuntimeSettings.UsageLogRetentionDays 清理过期代理日志。
type RetentionService struct {
	Writer *sql.DB
	Reader *sql.DB
	Now    func() time.Time
	Logger *slog.Logger
}

func (s *RetentionService) nowUTC() time.Time {
	if s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

// Prune 执行一次日志保留清理并回写 LastUsageLogPrunedAt / LastUsageLogPrunedCount。
func (s *RetentionService) Prune(ctx context.Context) (PruneResult, error) {
	var cfg domain.SystemRuntimeSettings
	found, err := storage.QueryFirst(ctx, s.Reader, &cfg, "Id = 1")
	if err != nil {
		return PruneResult{}, err
	}
	if !found {
		return PruneResult{}, nil
	}
	now := s.nowUTC()
	nowStr := domain.FormatDbTime(now)
	if !cfg.UsageLogAutoCleanupEnabled {
		_, err := s.Writer.ExecContext(ctx,
			`UPDATE SystemRuntimeSettings SET LastUsageLogPrunedAt=?, LastUsageLogPrunedCount=0 WHERE Id=1`,
			nowStr,
		)
		return PruneResult{UsageLogPrunedCount: 0}, err
	}

	days := cfg.UsageLogRetentionDays
	if days < 1 {
		days = 1
	}
	cutoff := domain.FormatDbTime(now.AddDate(0, 0, -days))
	const pruneBatchSize = 500
	pruned := 0
	for {
		if err := ctx.Err(); err != nil {
			return PruneResult{UsageLogPrunedCount: pruned}, err
		}
		res, err := s.Writer.ExecContext(ctx,
			`DELETE FROM ProxyUsageLogs WHERE rowid IN (SELECT rowid FROM ProxyUsageLogs WHERE RequestedAt < ? LIMIT ?)`,
			cutoff, pruneBatchSize,
		)
		if err != nil {
			return PruneResult{UsageLogPrunedCount: pruned}, err
		}
		n, _ := res.RowsAffected()
		if n <= 0 {
			break
		}
		pruned += int(n)
		if n < pruneBatchSize {
			break
		}
	}
	if _, err := s.Writer.ExecContext(ctx,
		`UPDATE SystemRuntimeSettings SET LastUsageLogPrunedAt=?, LastUsageLogPrunedCount=? WHERE Id=1`,
		nowStr, pruned,
	); err != nil {
		return PruneResult{UsageLogPrunedCount: pruned}, err
	}
	return PruneResult{UsageLogPrunedCount: pruned}, nil
}

// PruneScheduler 每日本地 03:00 自动清理调度器（每小时对表，重启恢复当天标记）。
type PruneScheduler struct {
	Service        *RetentionService
	NowLocal       func() time.Time
	Logger         *slog.Logger
	PruneHourLocal int

	mu          sync.Mutex
	seeded      bool
	lastDayKey  string // YYYY-MM-DD (本地日期)
}

func (s *PruneScheduler) nowLocal() time.Time {
	if s.NowLocal != nil {
		return s.NowLocal().Local()
	}
	return time.Now().Local()
}

// ShouldPrune 纯判定：当前本地小时已到清理窗口且当天（本地日期）尚未清理。
func ShouldPrune(nowLocal time.Time, lastPrunedLocalDay string, pruneHour int) bool {
	if pruneHour <= 0 {
		pruneHour = defaultPruneHourLocal
	}
	if nowLocal.Hour() < pruneHour {
		return false
	}
	return lastPrunedLocalDay != nowLocal.Format("2006-01-02")
}

// SeedFromDB 启动时从 LastUsageLogPrunedAt 恢复“今日已执行”状态。
func (s *PruneScheduler) SeedFromDB(ctx context.Context) {
	if s.Service == nil || s.Service.Reader == nil {
		return
	}
	var raw sql.NullString
	if err := s.Service.Reader.QueryRowContext(ctx, `SELECT LastUsageLogPrunedAt FROM SystemRuntimeSettings WHERE Id=1`).Scan(&raw); err != nil || !raw.Valid {
		return
	}
	if dt, err := domain.ParseDbStoredText(raw.String); err == nil {
		today := s.nowLocal().Format("2006-01-02")
		if dt.Time.Local().Format("2006-01-02") == today {
			s.mu.Lock()
			s.lastDayKey = today
			s.seeded = true
			s.mu.Unlock()
		}
	}
}

// Tick 单轮对表检查并在满足窗口条件时触发清理。
func (s *PruneScheduler) Tick(ctx context.Context) error {
	if s.Service == nil {
		return nil
	}
	s.mu.Lock()
	if !s.seeded {
		s.seeded = true
		s.mu.Unlock()
		s.SeedFromDB(ctx)
		s.mu.Lock()
	}
	trigger := s.nowLocal()
	hour := s.PruneHourLocal
	if hour <= 0 {
		hour = defaultPruneHourLocal
	}
	if !ShouldPrune(trigger, s.lastDayKey, hour) {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	res, err := s.Service.Prune(context.WithoutCancel(ctx))
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.lastDayKey = trigger.Format("2006-01-02")
	s.mu.Unlock()
	if s.Logger != nil {
		s.Logger.Info("日志保留清理完成", "deletedCount", res.UsageLogPrunedCount)
	}
	return nil
}
