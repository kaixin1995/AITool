package kimi

// Kimi 额度响应解析器（GET {ApiBaseURL}/v1/usages；对齐 .NET KimiQuotaParser）。
// 响应结构（逆向自 Kimi Code CLI /usage）：顶层 usage 为周额度（limit 按订阅档位 1024/2048/7168），
// limits[] 为滚动窗口（window.duration + timeUnit，如 300 TIME_UNIT_MINUTE = 5 小时窗口）；数值均为字符串。

import (
	"encoding/json"
	"math"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/mvcbind"
)

// Window 单个额度窗口。
type Window struct {
	ID          string
	Label       string
	UsedPercent float64
	ResetLabel  string
	ResetAtUtc  *time.Time
}

// Parse 解析 usages 原始响应。返回 nil 表示响应中没有可用额度数据。
func Parse(rawJson string) []Window {
	if strings.TrimSpace(rawJson) == "" {
		return nil
	}
	var root map[string]json.RawMessage
	if json.Unmarshal([]byte(rawJson), &root) != nil || root == nil {
		return nil
	}
	var windows []Window
	// 顶层 usage：周额度（按订阅档位）。
	if usage, ok := root["usage"]; ok {
		if w, valid := tryCreateWindow(usage, "weekly", "周额度"); valid {
			windows = append(windows, w)
		}
	}
	// limits[]：滚动限流窗口（如 300 分钟 = 5 小时）。
	if limitsRaw, ok := root["limits"]; ok {
		var limits []json.RawMessage
		if json.Unmarshal(limitsRaw, &limits) == nil {
			for i, item := range limits {
				id := "window-" + itoa(i+1)
				detail, has := objectField(item, "detail")
				if !has {
					continue
				}
				if w, valid := tryCreateWindow(detail, id, describeWindow(item, i+1)); valid {
					windows = append(windows, w)
				}
			}
		}
	}
	if len(windows) == 0 {
		return nil
	}
	return windows
}

func itoa(n int) string {
	digits := "0123456789"
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = digits[n%10]
		n /= 10
	}
	return string(buf[i:])
}

// tryCreateWindow 从含 limit/used/resetTime 的对象构建窗口；limit 无效时返回 false。
func tryCreateWindow(source json.RawMessage, id, label string) (Window, bool) {
	limit := readNumber(source, "limit")
	used := 0.0
	if v := readNumber(source, "used"); v != nil {
		used = *v
	}
	if limit == nil || *limit <= 0 {
		return Window{ID: id, Label: label, UsedPercent: 0, ResetLabel: "N/A"}, false
	}
	percent := math.Max(0, math.Min(100, used / *limit * 100))
	resetAt := readResetTime(source)
	label2 := "N/A"
	if resetAt != nil {
		label2 = resetAt.Local().Format("01-02 15:04")
	}
	return Window{ID: id, Label: label, UsedPercent: percent, ResetLabel: label2, ResetAtUtc: resetAt}, true
}

// describeWindow 把 window.duration + timeUnit 描述为可读标签（300 分钟 → "5 小时窗口"）。
func describeWindow(limitEntry json.RawMessage, index int) string {
	minutes := 0.0
	if windowRaw, ok := objectField(limitEntry, "window"); ok {
		duration := readNumber(windowRaw, "duration")
		factor := 1.0
		if unit, ok := rawStringField(windowRaw, "timeUnit"); ok {
			switch unit {
			case "TIME_UNIT_MINUTE":
				factor = 1
			case "TIME_UNIT_HOUR":
				factor = 60
			case "TIME_UNIT_DAY":
				factor = 1440
			}
		}
		if duration != nil {
			minutes = *duration * factor
		}
	}
	switch {
	case minutes <= 0:
		return "窗口 " + itoa(index)
	case int64(minutes)%60 == 0:
		return itoa(int(minutes/60)) + " 小时窗口"
	default:
		return itoa(int(minutes)) + " 分钟窗口"
	}
}

// readNumber 上游数值以字符串下发（如 "2048"），兼容直接给数字的情况；null/缺失 → nil。
func readNumber(source json.RawMessage, field string) *float64 {
	raw, ok := objectField(source, field)
	if !ok {
		return nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var text string
		if json.Unmarshal(raw, &text) != nil {
			return nil
		}
		// double.TryParse 宽松语义：前后空白可，其余必须是十进制（.NET 不认 1e3）。
		if f, ok := parseDouble(text); ok {
			return &f
		}
		return nil
	}
	var number float64
	if json.Unmarshal(raw, &number) != nil {
		return nil
	}
	return &number
}

// parseDouble 十进制字面量解析（对齐 double.TryParse Invariant：可选符号、整数 / 小数部分）。
func parseDouble(text string) (float64, bool) {
	rest := strings.TrimSpace(text)
	if rest == "" {
		return 0, false
	}
	neg := false
	if strings.HasPrefix(rest, "-") {
		neg, rest = true, rest[1:]
	} else if strings.HasPrefix(rest, "+") {
		rest = rest[1:]
	}
	intPart, fracPart := "", ""
	if i := strings.IndexByte(rest, '.'); i >= 0 {
		intPart, fracPart = rest[:i], rest[i+1:]
	} else {
		intPart = rest
	}
	if intPart == "" && fracPart == "" {
		return 0, false
	}
	value := 0.0
	for _, c := range intPart {
		if c < '0' || c > '9' {
			return 0, false
		}
		value = value*10 + float64(c-'0')
	}
	scale := 0.1
	for _, c := range fracPart {
		if c < '0' || c > '9' {
			return 0, false
		}
		value += float64(c-'0') * scale
		scale /= 10
	}
	if neg {
		value = -value
	}
	return value, true
}

func objectField(source json.RawMessage, field string) (json.RawMessage, bool) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(source, &obj) != nil || obj == nil {
		return nil, false
	}
	raw, ok := obj[field]
	return raw, ok
}

func rawStringField(source json.RawMessage, field string) (string, bool) {
	raw, ok := objectField(source, field)
	if !ok || !strings.HasPrefix(strings.TrimSpace(string(raw)), `"`) {
		return "", false
	}
	var value string
	if json.Unmarshal(raw, &value) != nil {
		return "", false
	}
	return value, true
}

func readResetTime(source json.RawMessage) *time.Time {
	value, ok := rawStringField(source, "resetTime")
	if !ok {
		return nil
	}
	if parsed, err := mvcbind.ParseDateTimeOffset(value); err == nil {
		return &parsed
	}
	return nil
}
