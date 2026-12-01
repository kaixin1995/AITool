package proxycore

// G3.5 遥测批写（对齐 .NET ProxyUsageLogBatchWriter）：有界队列 4096
//（满阻塞写者——背压不丢行）/批量 100 条或 800ms 刷盘/停机排空。

import (
	"context"
	"database/sql"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

// 批写常量（对齐 .NET）。
const (
	TelemetryQueueSize  = 4096
	TelemetryBatchSize  = 100
	TelemetryFlushEvery = 800 * time.Millisecond
)

// UsageLogWriter 异步用量日志批写器。
type UsageLogWriter struct {
	mu       sync.Mutex
	ch       chan *domain.ProxyUsageLog
	writer   *sql.DB
	logger   *slog.Logger
	cancel   context.CancelFunc
	wg       sync.WaitGroup
	dropped  int64
	closed   bool
	siteSeen func(siteID string, at time.Time) // SiteUsageTracker 钩子（可选）
}

// NewUsageLogWriter 构建并启动刷盘循环。
func NewUsageLogWriter(writer *sql.DB, logger *slog.Logger) *UsageLogWriter {
	if logger == nil {
		logger = discardLoggerCore()
	}
	w := &UsageLogWriter{ch: make(chan *domain.ProxyUsageLog, TelemetryQueueSize), writer: writer, logger: logger}
	ctx, cancel := context.WithCancel(context.Background())
	w.cancel = cancel
	w.wg.Add(1)
	go w.loop(ctx)
	return w
}

// SetSiteUsageHook 挂站点最近使用时间钩子。
func (w *UsageLogWriter) SetSiteUsageHook(fn func(siteID string, at time.Time)) {
	w.siteSeen = fn
}

// Enqueue 入队（背压阻塞；停机后返回 false——对齐 .NET ChannelClosed 语义）。
func (w *UsageLogWriter) Enqueue(entry *domain.ProxyUsageLog) bool {
	if entry == nil {
		return false
	}
	if w.siteSeen != nil {
		w.siteSeen(entry.TargetSiteId, entry.RequestedAt.Time)
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		w.dropped++
		return false
	}
	w.mu.Unlock()
	defer func() { w.recoverEnqueue() }()
	w.ch <- entry
	return true
}

func (w *UsageLogWriter) recoverEnqueue() {
	if r := recover(); r != nil {
		w.mu.Lock()
		w.dropped++
		w.mu.Unlock()
	}
}

// Dropped 丢弃计数（观测）。
func (w *UsageLogWriter) Dropped() int64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.dropped
}

// loop 刷盘循环：批量 100 或 800ms；停机排空。
func (w *UsageLogWriter) loop(ctx context.Context) {
	defer w.wg.Done()
	batch := make([]*domain.ProxyUsageLog, 0, TelemetryBatchSize)
	flushWith := func(ctx context.Context) {
		if len(batch) == 0 {
			return
		}
		if err := w.flushBatch(ctx, batch); err != nil {
			w.logger.Warn("telemetry: 用量日志刷盘失败", "count", len(batch), "error", err)
		}
		batch = batch[:0]
	}
	ticker := time.NewTicker(TelemetryFlushEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			// 排空通道剩余（用分离取消信号的 ctx 写库——cancelled ctx 会让最终 flush 静默失败）
			detached := context.WithoutCancel(ctx)
			for {
				select {
				case e := <-w.ch:
					batch = append(batch, e)
					if len(batch) >= TelemetryBatchSize {
						flushWith(detached)
					}
				default:
					flushWith(detached)
					return
				}
			}
		case e := <-w.ch:
			batch = append(batch, e)
			if len(batch) >= TelemetryBatchSize {
				flushWith(ctx)
			}
		case <-ticker.C:
			flushWith(ctx)
		}
	}
}

// flushBatch 批量插入（dbutil Insert 逐行；SQLite 事务包裹提速）。
func (w *UsageLogWriter) flushBatch(ctx context.Context, batch []*domain.ProxyUsageLog) error {
	tx, err := w.writer.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, e := range batch {
		args := insertArgsFor(e)
		if _, err := tx.ExecContext(ctx, `INSERT INTO ProxyUsageLogs
 (Id, SessionDigest, ParentSessionDigest, RequestId, AccessKeyId, ProtocolType, ForwardingMode,
  RequestModel, AttemptedModel, TargetSiteId, Status, Source, RetryCount, RateLimitRetries,
  AttemptIndex, IsFinalResult, FallbackTriggered, ErrorMessage, HttpStatusCode, ErrorCategory,
  InputTokens, CachedTokens, OutputTokens, TotalTokens, IsStreaming, IsStreamInterrupted,
  FirstTokenLatencyMs, StreamDurationMs, TotalDurationMs, ReasoningEffort, RequestedAt)
 VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`, args...); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// insertArgsFor 实体 → 列参（与 storage.Insert 同序；批写热路径手写免反射）。
func insertArgsFor(e *domain.ProxyUsageLog) []any {
	nullableStr := func(s *string) any {
		if s == nil {
			return nil
		}
		return *s
	}
	var httpStatus any
	if e.HttpStatusCode != nil {
		httpStatus = *e.HttpStatusCode
	}
	var errCat any
	if e.ErrorCategory != nil {
		errCat = *e.ErrorCategory
	}
	return []any{e.Id, nullableStr(e.SessionDigest), nullableStr(e.ParentSessionDigest),
		e.RequestId, e.AccessKeyId, e.ProtocolType, nullableStr(e.ForwardingMode),
		e.RequestModel, e.AttemptedModel, e.TargetSiteId, e.Status, e.Source,
		e.RetryCount, e.RateLimitRetries, e.AttemptIndex, e.IsFinalResult, e.FallbackTriggered,
		e.ErrorMessage, httpStatus, errCat,
		e.InputTokens, e.CachedTokens, e.OutputTokens, e.TotalTokens, e.IsStreaming, e.IsStreamInterrupted,
		e.FirstTokenLatencyMs, e.StreamDurationMs, e.TotalDurationMs, e.ReasoningEffort, e.RequestedAt}
}

// Close 优雅停机：关闭队列 + 等待排空。
func (w *UsageLogWriter) Close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	w.mu.Unlock()
	w.cancel()
	w.wg.Wait()
}

// SanitizeSource 来源归一（对齐 .NET ResolveRequestSource 白名单）。
func SanitizeSource(source string) string {
	switch strings.ToLower(strings.TrimSpace(source)) {
	case "claude-code", "codex", "open-code", "zcode", "deepseek-harness", "chat", "detection-task", "detection-manual":
		return strings.ToLower(strings.TrimSpace(source))
	default:
		return "proxy"
	}
}

func discardLoggerCore() *slog.Logger { return slog.New(discardCoreHandler{}) }

type discardCoreHandler struct{}

func (discardCoreHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardCoreHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardCoreHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardCoreHandler) WithGroup(string) slog.Handler           { return d }
