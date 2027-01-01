package detection

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	cronlib "github.com/robfig/cron/v3"
)

const (
	ScheduleModeInterval = "interval"
	ScheduleModeDaily    = "daily"
	ScheduleModeCron     = "cron"

	JitterModeAuto   = "auto"
	JitterModeOff    = "off"
	JitterModeCustom = "custom"

	MaxCustomJitterSeconds = 1800 // 自定义抖动上限 ±30 分钟
	MaxStaggerDelaySeconds = 60
	MaxTaskConcurrency     = 10
	MaxCustomPromptRunes   = 500
	MaxCustomOutputTokens  = 256
)

var detectionCronParser = cronlib.NewParser(
	cronlib.Minute | cronlib.Hour | cronlib.Dom | cronlib.Month | cronlib.Dow | cronlib.Descriptor,
)

// TaskScheduleConfig 定时巡检任务的高自由度调度与执行策略（存储于 DetectionTasks.ScheduleConfigJson）。
type TaskScheduleConfig struct {
	ScheduleMode string   `json:"scheduleMode"` // interval | daily | cron
	DailyTimes   []string `json:"dailyTimes,omitempty"`
	Weekdays     []int    `json:"weekdays,omitempty"` // 0=周日, 1=周一..6=周六; 空=每天
	CronExpr     string   `json:"cronExpr,omitempty"`

	JitterMode    string `json:"jitterMode"`              // auto | off | custom
	JitterSeconds int    `json:"jitterSeconds,omitempty"` // custom 模式下有效（0..1800）

	ActiveWindowStart string `json:"activeWindowStart,omitempty"` // "HH:MM"
	ActiveWindowEnd   string `json:"activeWindowEnd,omitempty"`   // "HH:MM"

	StaggerDelaySeconds int    `json:"staggerDelaySeconds,omitempty"` // 0..60
	Concurrency         int    `json:"concurrency,omitempty"`         // 0=全局, 1..10
	CustomPrompt        string `json:"customPrompt,omitempty"`
	MaxOutputTokens     int    `json:"maxOutputTokens,omitempty"` // 0=默认64, 1..256
}

// DefaultScheduleConfig 返回兼容旧任务的默认配置。
func DefaultScheduleConfig() TaskScheduleConfig {
	return TaskScheduleConfig{
		ScheduleMode: ScheduleModeInterval,
		JitterMode:   JitterModeAuto,
	}
}

// ParseScheduleConfig 从数据库 JSON 反序列化调度配置（空或损坏时安全回退默认）。
func ParseScheduleConfig(raw *string) TaskScheduleConfig {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return DefaultScheduleConfig()
	}
	var cfg TaskScheduleConfig
	if err := json.Unmarshal([]byte(*raw), &cfg); err != nil {
		return DefaultScheduleConfig()
	}
	norm, err := NormalizeAndValidateScheduleConfig(cfg)
	if err != nil {
		return DefaultScheduleConfig()
	}
	return norm
}

// EncodeScheduleConfigJSON 将非默认配置序列化为 JSON（若全为旧默认配置可仍明确写入以便前端读取一致结构）。
func EncodeScheduleConfigJSON(cfg TaskScheduleConfig) *string {
	b, err := json.Marshal(cfg)
	if err != nil {
		return nil
	}
	s := string(b)
	return &s
}

// NormalizeAndValidateScheduleConfig 归一化并校验高自由度调度配置。
func NormalizeAndValidateScheduleConfig(in TaskScheduleConfig) (TaskScheduleConfig, error) {
	out := TaskScheduleConfig{}

	mode := strings.ToLower(strings.TrimSpace(in.ScheduleMode))
	switch mode {
	case "", ScheduleModeInterval:
		out.ScheduleMode = ScheduleModeInterval
	case ScheduleModeDaily:
		out.ScheduleMode = ScheduleModeDaily
	case ScheduleModeCron:
		out.ScheduleMode = ScheduleModeCron
	default:
		return out, fmt.Errorf("不支持的调度模式：%s", in.ScheduleMode)
	}

	// 1. 按调度模式校验具体参数
	switch out.ScheduleMode {
	case ScheduleModeDaily:
		times, err := normalizeHHMMList(in.DailyTimes)
		if err != nil {
			return out, err
		}
		if len(times) == 0 {
			return out, errors.New("每日定时模式至少需要设置 1 个执行时间点（如 07:30）")
		}
		if len(times) > 24 {
			return out, errors.New("每日定时时间点最多设置 24 个")
		}
		out.DailyTimes = times
		weekdays, err := normalizeWeekdays(in.Weekdays)
		if err != nil {
			return out, err
		}
		out.Weekdays = weekdays
	case ScheduleModeCron:
		expr := strings.TrimSpace(in.CronExpr)
		if expr == "" {
			return out, errors.New("Cron 模式必须填写 5 段标准 Cron 表达式（如 45 */4 * * *）")
		}
		if _, err := detectionCronParser.Parse(expr); err != nil {
			return out, fmt.Errorf("Cron 表达式格式无效：%v", err)
		}
		out.CronExpr = expr
	}

	// 2. 抖动策略
	jMode := strings.ToLower(strings.TrimSpace(in.JitterMode))
	switch jMode {
	case "":
		if out.ScheduleMode == ScheduleModeInterval {
			out.JitterMode = JitterModeAuto
		} else {
			out.JitterMode = JitterModeOff
		}
	case JitterModeAuto, JitterModeOff, JitterModeCustom:
		out.JitterMode = jMode
	default:
		return out, fmt.Errorf("不支持的抖动模式：%s", in.JitterMode)
	}
	if out.JitterMode == JitterModeCustom {
		js := in.JitterSeconds
		if js < 0 {
			js = 0
		} else if js > MaxCustomJitterSeconds {
			js = MaxCustomJitterSeconds
		}
		out.JitterSeconds = js
		if js == 0 {
			out.JitterMode = JitterModeOff
		}
	}

	// 3. 可选生效时段
	ws := strings.TrimSpace(in.ActiveWindowStart)
	we := strings.TrimSpace(in.ActiveWindowEnd)
	if (ws != "" && we == "") || (ws == "" && we != "") {
		return out, errors.New("生效时间段必须同时填写开始时间与结束时间（或同时留空表示全天生效）")
	}
	if ws != "" && we != "" {
		ns, err := normalizeHHMM(ws)
		if err != nil {
			return out, fmt.Errorf("生效开始时间格式无效（应为 HH:MM）：%s", ws)
		}
		ne, err := normalizeHHMM(we)
		if err != nil {
			return out, fmt.Errorf("生效结束时间格式无效（应为 HH:MM）：%s", we)
		}
		if ns != ne {
			out.ActiveWindowStart = ns
			out.ActiveWindowEnd = ne
		}
	}

	// 4. 高级执行参数
	stagger := in.StaggerDelaySeconds
	if stagger < 0 {
		stagger = 0
	} else if stagger > MaxStaggerDelaySeconds {
		stagger = MaxStaggerDelaySeconds
	}
	out.StaggerDelaySeconds = stagger

	conc := in.Concurrency
	if conc < 0 {
		conc = 0
	} else if conc > MaxTaskConcurrency {
		conc = MaxTaskConcurrency
	}
	out.Concurrency = conc

	prompt := strings.TrimSpace(in.CustomPrompt)
	if len([]rune(prompt)) > MaxCustomPromptRunes {
		return out, fmt.Errorf("自定义提示词不能超过 %d 个字符", MaxCustomPromptRunes)
	}
	out.CustomPrompt = prompt

	maxTok := in.MaxOutputTokens
	if maxTok < 0 {
		maxTok = 0
	} else if maxTok > MaxCustomOutputTokens {
		maxTok = MaxCustomOutputTokens
	}
	out.MaxOutputTokens = maxTok

	return out, nil
}

// EffectiveJitterSeconds 返回某任务当前生效的抖动秒数上限（0 表示关闭抖动）。
func EffectiveJitterSeconds(cfg TaskScheduleConfig, intervalSeconds int) int {
	switch cfg.JitterMode {
	case JitterModeOff:
		return 0
	case JitterModeCustom:
		if cfg.JitterSeconds <= 0 {
			return 0
		}
		if cfg.ScheduleMode == ScheduleModeInterval {
			maxAllowed := int(math.Max(0, float64(intervalSeconds)/2.0-1))
			if maxAllowed > 0 && cfg.JitterSeconds > maxAllowed {
				return maxAllowed
			}
		}
		return cfg.JitterSeconds
	default:
		if cfg.ScheduleMode != ScheduleModeInterval {
			return 0
		}
		return ComputeJitterSeconds(intervalSeconds)
	}
}

// ScheduleSummaryText 生成用于 CronExpression 展示/存储的紧凑可读摘要。
func ScheduleSummaryText(cfg TaskScheduleConfig, intervalSeconds int) string {
	switch cfg.ScheduleMode {
	case ScheduleModeDaily:
		return "daily:" + strings.Join(cfg.DailyTimes, ",")
	case ScheduleModeCron:
		return cfg.CronExpr
	default:
		return fmt.Sprintf("interval:%ds", intervalSeconds)
	}
}

// ComputeNextScheduledRun 根据调度模式、生效时段与可选随机抖动计算下一次触发时刻（返回 UTC 时刻）。
func ComputeNextScheduledRun(cfg TaskScheduleConfig, intervalSeconds int, after time.Time, applyJitter bool) (time.Time, error) {
	afterLocal := after.In(time.Local)
	jitterSec := 0
	if applyJitter {
		jitterSec = EffectiveJitterSeconds(cfg, intervalSeconds)
	}

	switch cfg.ScheduleMode {
	case ScheduleModeDaily:
		base, err := nextDailyTime(cfg.DailyTimes, cfg.Weekdays, cfg.ActiveWindowStart, cfg.ActiveWindowEnd, afterLocal)
		if err != nil {
			return time.Time{}, err
		}
		if jitterSec > 0 {
			// 定点任务使用非负正向偏移 [0, jitterSec]，避免提前触发导致跨点重复执行。
			offset := time.Duration(cryptoUnitFloat()*float64(jitterSec)) * time.Second
			base = clampIntoActiveWindow(base.Add(offset), cfg.ActiveWindowStart, cfg.ActiveWindowEnd, base)
		}
		return base.UTC(), nil

	case ScheduleModeCron:
		sched, err := detectionCronParser.Parse(cfg.CronExpr)
		if err != nil {
			return time.Time{}, err
		}
		cur := afterLocal
		var matched time.Time
		for i := 0; i < 600; i++ {
			next := sched.Next(cur)
			if next.IsZero() {
				return time.Time{}, errors.New("Cron 表达式未来无有效触发时间")
			}
			if isInActiveWindow(next, cfg.ActiveWindowStart, cfg.ActiveWindowEnd) {
				matched = next
				break
			}
			cur = next
		}
		if matched.IsZero() {
			return time.Time{}, errors.New("Cron 表达式在生效时段内未找到未来触发时间")
		}
		if jitterSec > 0 {
			offset := time.Duration(cryptoUnitFloat()*float64(jitterSec)) * time.Second
			matched = clampIntoActiveWindow(matched.Add(offset), cfg.ActiveWindowStart, cfg.ActiveWindowEnd, matched)
		}
		return matched.UTC(), nil

	default:
		interval := normalizeTaskInterval(intervalSeconds)
		var delay time.Duration
		if jitterSec > 0 {
			base := math.Max(float64(MinIntervalSeconds), interval.Seconds())
			offset := (cryptoUnitFloat()*2 - 1) * float64(jitterSec)
			total := math.Max(float64(MinIntervalSeconds), base+offset)
			delay = time.Duration(total * float64(time.Second))
		} else {
			delay = interval
		}
		candidate := afterLocal.Add(delay)
		if !isInActiveWindow(candidate, cfg.ActiveWindowStart, cfg.ActiveWindowEnd) {
			candidate = nextActiveWindowStart(candidate, cfg.ActiveWindowStart, cfg.ActiveWindowEnd)
			if jitterSec > 0 {
				offset := time.Duration(cryptoUnitFloat()*math.Min(float64(jitterSec), 180.0)) * time.Second
				candidate = clampIntoActiveWindow(candidate.Add(offset), cfg.ActiveWindowStart, cfg.ActiveWindowEnd, candidate)
			}
		}
		return candidate.UTC(), nil
	}
}

// PreviewNextRuns 计算未来 N 次基础预计触发时间（不含随机噪声，用于配置界面实时预览）。
func PreviewNextRuns(cfg TaskScheduleConfig, intervalSeconds int, from time.Time, count int) ([]time.Time, error) {
	if count <= 0 {
		count = 3
	}
	if count > 10 {
		count = 10
	}
	out := make([]time.Time, 0, count)
	cursor := from
	for i := 0; i < count; i++ {
		next, err := ComputeNextScheduledRun(cfg, intervalSeconds, cursor, false)
		if err != nil {
			return nil, err
		}
		out = append(out, next)
		cursor = next
	}
	return out, nil
}

func normalizeHHMM(raw string) (string, error) {
	parts := strings.Split(strings.TrimSpace(raw), ":")
	if len(parts) != 2 {
		return "", errors.New("时间格式应为 HH:MM")
	}
	h, err1 := strconv.Atoi(strings.TrimSpace(parts[0]))
	m, err2 := strconv.Atoi(strings.TrimSpace(parts[1]))
	if err1 != nil || err2 != nil || h < 0 || h > 23 || m < 0 || m > 59 {
		return "", errors.New("小时须在 00~23，分钟须在 00~59")
	}
	return fmt.Sprintf("%02d:%02d", h, m), nil
}

func parseHHMMMinutes(hhmm string) (int, bool) {
	norm, err := normalizeHHMM(hhmm)
	if err != nil {
		return 0, false
	}
	h, _ := strconv.Atoi(norm[:2])
	m, _ := strconv.Atoi(norm[3:5])
	return h*60 + m, true
}

func normalizeHHMMList(raw []string) ([]string, error) {
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		t := strings.TrimSpace(item)
		if t == "" {
			continue
		}
		norm, err := normalizeHHMM(t)
		if err != nil {
			return nil, fmt.Errorf("时间点 %q 无效：%v", item, err)
		}
		if _, dup := seen[norm]; dup {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	sort.Strings(out)
	return out, nil
}

func normalizeWeekdays(raw []int) ([]int, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	seen := make(map[int]struct{}, len(raw))
	out := make([]int, 0, len(raw))
	for _, w := range raw {
		if w < 0 || w > 6 {
			return nil, fmt.Errorf("星期值 %d 无效（应为 0~6）", w)
		}
		if _, dup := seen[w]; dup {
			continue
		}
		seen[w] = struct{}{}
		out = append(out, w)
	}
	if len(out) == 7 {
		// 全选 7 天等价于每天，清空保持配置简洁
		return nil, nil
	}
	sort.Ints(out)
	return out, nil
}

func isInActiveWindow(t time.Time, startHHMM, endHHMM string) bool {
	if startHHMM == "" || endHHMM == "" {
		return true
	}
	sMin, ok1 := parseHHMMMinutes(startHHMM)
	eMin, ok2 := parseHHMMMinutes(endHHMM)
	if !ok1 || !ok2 || sMin == eMin {
		return true
	}
	local := t.In(time.Local)
	cur := local.Hour()*60 + local.Minute()
	if sMin < eMin {
		return cur >= sMin && cur < eMin
	}
	// 跨午夜时段（如 22:00 ~ 08:00）
	return cur >= sMin || cur < eMin
}

func nextActiveWindowStart(t time.Time, startHHMM, endHHMM string) time.Time {
	sMin, ok1 := parseHHMMMinutes(startHHMM)
	eMin, ok2 := parseHHMMMinutes(endHHMM)
	if !ok1 || !ok2 || sMin == eMin {
		return t
	}
	local := t.In(time.Local)
	sHour, sMinute := sMin/60, sMin%60
	todayStart := time.Date(local.Year(), local.Month(), local.Day(), sHour, sMinute, 0, 0, time.Local)
	if todayStart.After(local) {
		return todayStart
	}
	return todayStart.AddDate(0, 0, 1)
}

func clampIntoActiveWindow(candidate time.Time, startHHMM, endHHMM string, fallback time.Time) time.Time {
	if isInActiveWindow(candidate, startHHMM, endHHMM) {
		return candidate
	}
	return fallback
}

func nextDailyTime(times []string, weekdays []int, winStart, winEnd string, afterLocal time.Time) (time.Time, error) {
	if len(times) == 0 {
		return time.Time{}, errors.New("未配置每日执行时间点")
	}
	allowedDays := make(map[time.Weekday]bool, 7)
	if len(weekdays) == 0 {
		for d := time.Sunday; d <= time.Saturday; d++ {
			allowedDays[d] = true
		}
	} else {
		for _, w := range weekdays {
			allowedDays[time.Weekday(w)] = true
		}
	}

	baseDate := time.Date(afterLocal.Year(), afterLocal.Month(), afterLocal.Day(), 0, 0, 0, 0, time.Local)
	for dayOffset := 0; dayOffset <= 14; dayOffset++ {
		day := baseDate.AddDate(0, 0, dayOffset)
		if !allowedDays[day.Weekday()] {
			continue
		}
		for _, hhmm := range times {
			mins, ok := parseHHMMMinutes(hhmm)
			if !ok {
				continue
			}
			cand := time.Date(day.Year(), day.Month(), day.Day(), mins/60, mins%60, 0, 0, time.Local)
			if !cand.After(afterLocal) {
				continue
			}
			if !isInActiveWindow(cand, winStart, winEnd) {
				continue
			}
			return cand, nil
		}
	}
	return time.Time{}, errors.New("所选每日时间点在生效时段内无有效触发时间")
}
