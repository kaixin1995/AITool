package inspection

import (
	"fmt"
	"time"
)

// TryReuseQuota 判断历史额度快照是否可安全复用（满足全部 6 条才返回 true）。
func TryReuseQuota(existing *QuotaSnapshot, lastRefreshedAt *time.Time, hasRecentUsage bool, maxCacheHours int, nowUTC time.Time) (bool, string) {
	if existing == nil || !existing.Success {
		return false, "无可用历史额度缓存"
	}
	if len(existing.Windows) == 0 {
		return false, "历史额度窗口为空"
	}
	hasReset := false
	for _, w := range existing.Windows {
		if w.ResetAtUtc != nil {
			hasReset = true
			if !w.ResetAtUtc.After(nowUTC) {
				return false, fmt.Sprintf("额度窗口 %s 已到重置时间", w.Label)
			}
		}
	}
	if !hasReset {
		return false, "历史额度缺少重置时间"
	}
	if lastRefreshedAt == nil {
		return false, "无上次刷新时间记录"
	}
	ageHours := nowUTC.Sub(*lastRefreshedAt).Hours()
	if ageHours >= float64(maxCacheHours) {
		return false, fmt.Sprintf("缓存已超过 %d 小时最大刷新间隔", maxCacheHours)
	}
	if hasRecentUsage {
		return false, "上次额度刷新后存在新的调用记录"
	}
	return true, "上次刷新后无新调用，且未到额度重置时间"
}
