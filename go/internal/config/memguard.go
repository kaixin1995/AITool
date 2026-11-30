package config

import (
	"context"
	"log/slog"
	"runtime/debug"
	"time"

	"github.com/kaixin1995/AITool/go/internal/metrics"
)

// ApplyMemoryGuard 启动即应用 GOMEMLIMIT / GOGC（对齐 .NET runtimeconfig GC 硬上限语义）。
func ApplyMemoryGuard(s *Settings, logger *slog.Logger) {
	if v := s.NativeMemory.GCMemoryLimitBytes; v > 0 {
		debug.SetMemoryLimit(v)
		logger.Info("memguard: GOMEMLIMIT 已设置", "bytes", v)
	}
	if v := s.NativeMemory.GOGC; v > 0 {
		debug.SetGCPercent(v)
		logger.Info("memguard: GOGC 已设置", "gogc", v)
	}
}

// StartIdleReleaser 在飞数 0 且静默达阈值时调用 debug.FreeOSMemory() 归还空闲堆页
// （纯 Go 跨平台，替代 .NET 的 LOH 压缩 + Linux malloc_trim 组合）。
func StartIdleReleaser(ctx context.Context, s *Settings, gauge *metrics.Gauge, logger *slog.Logger) context.CancelFunc {
	idleSec := s.NativeMemory.FreeOSMemoryIdleSeconds
	if idleSec <= 0 {
		return func() {}
	}
	idle := time.Duration(idleSec) * time.Second
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-cctx.Done():
				return
			case now := <-t.C:
				if gauge.Count() == 0 && time.Duration(gauge.IdleMillis(now.UnixMilli()))*time.Millisecond >= idle {
					debug.FreeOSMemory()
					logger.Info("memguard: 空闲归还内存完成", "idle_seconds", idleSec)
				}
			}
		}
	}()
	return cancel
}
