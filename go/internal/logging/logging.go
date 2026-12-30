// Package logging slog 控制台 + 按日滚动文件双通道日志。
package logging

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/natefinch/lumberjack.v2"
)

// multiHandler 同时分发到多个 handler。
type multiHandler []slog.Handler

func (m multiHandler) Enabled(ctx context.Context, l slog.Level) bool {
	for _, h := range m {
		if h.Enabled(ctx, l) {
			return true
		}
	}
	return false
}
func (m multiHandler) Handle(ctx context.Context, r slog.Record) error {
	for _, h := range m {
		if h.Enabled(ctx, r.Level) {
			_ = h.Handle(ctx, r.Clone())
		}
	}
	return nil
}
func (m multiHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithAttrs(attrs)
	}
	return out
}
func (m multiHandler) WithGroup(name string) slog.Handler {
	out := make(multiHandler, len(m))
	for i, h := range m {
		out[i] = h.WithGroup(name)
	}
	return out
}

// New 构建日志：控制台 Text（人类可读）+ 文件 JSON（按大小滚动，20 MB/文件，保留 14 份 / 14 天）。
func New(dir, level string) *slog.Logger {
	logger, _ := NewWithCloser(dir, level)
	return logger
}

// NewWithCloser 构建日志并返回关闭底层滚动文件句柄的清理函数。
func NewWithCloser(dir, level string) (*slog.Logger, func() error) {
	lv := parseLevel(level)
	console := slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: lv})

	if err := os.MkdirAll(dir, 0o755); err == nil {
		lj := &lumberjack.Logger{
			Filename:   filepath.Join(dir, "aitool.log"),
			MaxSize:    20,
			MaxBackups: 14,
			MaxAge:     14,
			Compress:   true,
			LocalTime:  true,
		}
		file := slog.NewJSONHandler(lj, &slog.HandlerOptions{Level: lv})
		return slog.New(multiHandler{console, file}), lj.Close
	}
	return slog.New(console), func() error { return nil }
}

func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}

// Discard 供测试使用。
func Discard() *slog.Logger {
	return slog.New(discardHandler{})
}

type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }
