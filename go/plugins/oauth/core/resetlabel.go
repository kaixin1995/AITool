package oauthcore

import (
	"fmt"
	"strings"
	"time"
)

// FormatResetLabel 对齐 QuotaResetLabelFormatter.Format：剩余时间 → 「2天3小时后重置」。
// 各专用 OAuth 栈（Codex / Google / Kimi / xAI）的额度窗口共用。
func FormatResetLabel(remaining time.Duration) string {
	if remaining <= 0 {
		return "已重置"
	}
	// 对齐 .NET：floor(总分钟) 后至少 1。
	totalMinutes := remaining.Nanoseconds() / int64(time.Minute)
	if totalMinutes < 1 {
		totalMinutes = 1
	}
	months := totalMinutes / (30 * 24 * 60)
	totalMinutes %= 30 * 24 * 60
	weeks := totalMinutes / (7 * 24 * 60)
	totalMinutes %= 7 * 24 * 60
	days := totalMinutes / (24 * 60)
	totalMinutes %= 24 * 60
	hours := totalMinutes / 60
	minutes := totalMinutes % 60

	var parts []string
	add := func(n int64, unit string) {
		if n > 0 {
			parts = append(parts, fmt.Sprintf("%d%s", n, unit))
		}
	}
	add(months, "个月")
	add(weeks, "周")
	add(days, "天")
	add(hours, "小时")
	add(minutes, "分")
	if len(parts) == 0 {
		return "<1分钟后重置"
	}
	return strings.Join(parts, "") + "后重置"
}
