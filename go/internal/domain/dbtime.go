// Package domain 领域实体（30 张表，字段与 .NET SqlSugar CodeFirst 输出逐列对齐，
// 列名以 go/test/fixtures/dotnet-schema.sql 为权威基线）+ 通用契约。
//
// JSON 契约：对齐 .NET System.Text.Json camelCase 输出（frontend/src/api/*.ts 为
// golden source）；NULL 列使用指针类型（序列化为显式 null，与 .NET 一致）。
package domain

import (
	"database/sql/driver"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// DbTime .NET DateTimeOffset 兼容时间（红线 2）：
// 落库为本地时钟文本（无时区，秒 + 可变小数位，对齐 SqlSugar 实测格式
// "2026-11-29 15:30:45.123" / ".1232026"；读侧兼容 +08:00 / Z / RFC3339 T 分隔）。
type DbTime struct{ time.Time }

// NowDbTime 当前本地时间。
func NowDbTime() DbTime { return DbTime{time.Now()} }

// NewDbTime 包装任意 time.Time（保留原时刻，存储时转本地时钟）。
func NewDbTime(t time.Time) DbTime { return DbTime{t} }

// FormatDbTime 统一存储文本格式（写侧与 .NET SqlSugar 逐字节一致）。
func FormatDbTime(t time.Time) string {
	loc := t.Local()
	base := loc.Format("2006-01-02 15:04:05")
	frac := loc.Format(".0000000") // ".1234560" 固定 7 位
	frac = strings.TrimRight(frac, "0")
	if frac == "." {
		return base
	}
	return base + frac
}

// ParseDbTime 兼容读取：本地无时区 / +08:00 / Z / T 分隔 RFC3339。
func ParseDbTime(s string) (DbTime, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return DbTime{}, fmt.Errorf("dbtime: 空字符串")
	}
	layouts := []string{
		"2006-01-02 15:04:05.999999999",
		"2006-01-02 15:04:05",
		"2006-01-02T15:04:05.999999999",
		"2006-01-02T15:04:05",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02T15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999-07:00",
		time.RFC3339Nano,
	}
	for _, l := range layouts {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return DbTime{t}, nil
		}
	}
	return DbTime{}, fmt.Errorf("dbtime: 无法解析 %q", s)
}

// ParseDbStoredText 解析直接从 datetime 列 Scan 成文本的存储值。
//
// modernc 驱动在写入时把本地时钟文本（"2026-11-30 22:00:00"）规范化为
// "2026-11-30T22:00:00Z"——壁钟保留但标记为 UTC。若直接用 ParseDbTime 解析会按
// UTC 解释，在非 UTC 时区产生固定偏移的误差。此处识别这种驱动归一化形态
// （带 Z / 偏移的 RFC3339），按壁钟分量重定基到本地时区，与 Scan 到 *DbTime 的
// time.Time 分支语义一致。无时区的原始文本按本地解释（同 ParseDbTime）。
//
// 凡是把 datetime 列 Scan 到 string / sql.NullString 再解析的地方必须用本函数。
func ParseDbStoredText(s string) (DbTime, error) {
	pd, err := ParseDbTime(s)
	if err != nil {
		return pd, err
	}
	trimmed := strings.TrimSpace(s)
	// 驱动归一化形态：以 Z 结尾或带 ±hh:mm 偏移的 T 分隔时间戳。
	normalized := strings.HasSuffix(trimmed, "Z") || strings.HasSuffix(trimmed, "z") ||
		(strings.Contains(trimmed, "T") && len(trimmed) >= 6 &&
			(trimmed[len(trimmed)-6] == '+' || trimmed[len(trimmed)-6] == '-'))
	if normalized {
		u := pd.UTC()
		pd = DbTime{time.Date(u.Year(), u.Month(), u.Day(), u.Hour(), u.Minute(), u.Second(), u.Nanosecond(), time.Local)}
	}
	return pd, nil
}

// Value driver.Valuer：写本地时钟文本。
func (t DbTime) Value() (driver.Value, error) {
	if t.IsZero() {
		return nil, fmt.Errorf("dbtime: 拒绝写入零值（对齐 .NET 非空列语义）")
	}
	return FormatDbTime(t.Time), nil
}

// Scan sql.Scanner：字符串/时间/字节均兼容。
func (t *DbTime) Scan(src any) error {
	if src == nil {
		return fmt.Errorf("dbtime: 非空列读到 NULL")
	}
	switch v := src.(type) {
	case time.Time:
		// modernc 驱动会把 datetime 文本预解析为 UTC 时刻；而存储语义是本地壁钟
		// （.NET AOP 写入本地时钟文本）。此处按 UTC 分量原样重定基到本地时区，
		// 保证读回壁钟与落库一致（带 Z/偏移的真实时刻形态同样被驱动归一，壁钟语义等价）。
		if v.Location() == time.UTC {
			t.Time = time.Date(v.Year(), v.Month(), v.Day(), v.Hour(), v.Minute(), v.Second(), v.Nanosecond(), time.Local)
		} else {
			t.Time = v
		}
		return nil
	case string:
		pd, err := ParseDbStoredText(v)
		if err != nil {
			return err
		}
		*t = pd
		return nil
	case []byte:
		pd, err := ParseDbStoredText(string(v))
		if err != nil {
			return err
		}
		*t = pd
		return nil
	default:
		return fmt.Errorf("dbtime: 不支持的源类型 %T", src)
	}
}

// FormatDbTimeJSON System.Text.Json 对 DateTimeOffset 的文本形态（金样本 test/fixtures/dotnet-dbtime.json）：
// ISO 8601 往返格式——小数秒按 100ns 刻度最多 7 位且去尾零（整秒不带小数）；偏移恒写 ±hh:mm（UTC 为 +00:00，不写 Z）。
func FormatDbTimeJSON(t time.Time) string {
	base := t.Format("2006-01-02T15:04:05")
	if frac := ticksFraction(t.Nanosecond()); frac != "" {
		base += "." + frac
	}
	return base + t.Format("-07:00")
}

// FormatDbTimeO .NET 的 "o" 往返格式：固定 7 位小数 + ±hh:mm 偏移（导出凭证等逐字节对齐处使用）。
func FormatDbTimeO(t time.Time) string {
	return t.Format("2006-01-02T15:04:05.0000000-07:00")
}

// ticksFraction 纳秒 → 100ns 刻度的小数部分（7 位去尾零；为 0 返回空串）。
func ticksFraction(nsec int) string {
	ticks := int64(nsec) / 100
	if ticks == 0 {
		return ""
	}
	return strings.TrimRight(fmt.Sprintf("%07d", ticks), "0")
}

// MarshalJSON 对齐 System.Text.Json 的 DateTimeOffset 序列化（见 FormatDbTimeJSON）；零值输出 null。
func (t DbTime) MarshalJSON() ([]byte, error) {
	if t.IsZero() {
		return []byte(`null`), nil
	}
	return []byte(strconv.Quote(FormatDbTimeJSON(t.Time))), nil
}

// UnmarshalJSON 兼容 RFC3339。
func (t *DbTime) UnmarshalJSON(b []byte) error {
	s := strings.Trim(string(b), `"`)
	if s == "" || s == "null" {
		return nil
	}
	pd, err := ParseDbTime(s)
	if err != nil {
		return err
	}
	t.Time = pd.Time
	return nil
}

// ScanNullableDbTime 可空时间列辅助：NULL 或空白字符串 → nil。
func ScanNullableDbTime(dest **DbTime, src any) error {
	if src == nil {
		*dest = nil
		return nil
	}
	switch v := src.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			*dest = nil
			return nil
		}
	case []byte:
		if strings.TrimSpace(string(v)) == "" {
			*dest = nil
			return nil
		}
	}
	var d DbTime
	if err := d.Scan(src); err != nil {
		return err
	}
	*dest = &d
	return nil
}

// PtrText 可空文本辅助：NULL → nil。
func PtrText(dest **string, src any) error {
	if src == nil {
		*dest = nil
		return nil
	}
	switch v := src.(type) {
	case string:
		s := v
		*dest = &s
	case []byte:
		s := string(v)
		*dest = &s
	default:
		return fmt.Errorf("text: 不支持的源类型 %T", src)
	}
	return nil
}
