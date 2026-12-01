// Package zhipuquota 智谱 GLM 编程套餐额度响应解析器（对齐 .NET ZhipuQuotaParser.cs）。
// 供设备 OAuth ZCode 厂商与站点额度 Zhipu 提供方共享。
package zhipuquota

import (
	"encoding/json"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"
)

const (
	// QuotaPath 智谱套餐额度查询路径（个人版；团队版加 ?type=2）。
	QuotaPath = "/api/monitor/usage/quota/limit"

	FiveHourWindowID = "five_hour"
	WeeklyWindowID   = "weekly_limit"
	McpMonthWindowID = "mcp_month"
)

// Window 解析后的单条智谱额度窗口。
type Window struct {
	ID         string     `json:"id"`
	Label      string     `json:"label"`
	UsedPercent float64   `json:"usedPercent"`
	ResetLabel *string    `json:"resetLabel"`
	ResetAt    *time.Time `json:"resetAtUtc"`
	IsAside    bool       `json:"isAside,omitempty"`
}

// ParseResult 解析结果；JSON 无效或结构不识别时由 Parse 返回 nil。
type ParseResult struct {
	Level     *string
	Windows   []Window
	Error     *string
	ErrorCode *int
}

// IsKeyRefusal 是否为「密钥被拒绝」类错误（code 1000..1005）。
func (r *ParseResult) IsKeyRefusal() bool {
	return r != nil && r.ErrorCode != nil && *r.ErrorCode >= 1000 && *r.ErrorCode <= 1005
}

type rawEnvelope struct {
	Success *bool           `json:"success"`
	Msg     json.RawMessage `json:"msg"`
	Code    json.RawMessage `json:"code"`
	Data    json.RawMessage `json:"data"`
}

// Parse 解析智谱额度响应原始报文；结构不可识别返回 nil。
func Parse(rawJSON string) *ParseResult {
	if strings.TrimSpace(rawJSON) == "" {
		return nil
	}
	var root map[string]json.RawMessage
	if err := json.Unmarshal([]byte(rawJSON), &root); err != nil || root == nil {
		return nil
	}

	if rawSucc, ok := root["success"]; ok {
		var succ bool
		if err := json.Unmarshal(rawSucc, &succ); err == nil && !succ {
			msg := readStringField(root["msg"])
			if strings.TrimSpace(msg) == "" {
				msg = "未知错误"
			}
			return &ParseResult{
				Error:     &msg,
				ErrorCode: readErrorCode(root["code"]),
			}
		}
	}

	rawData, ok := root["data"]
	if !ok {
		return nil
	}
	var data map[string]json.RawMessage
	if err := json.Unmarshal(rawData, &data); err != nil || data == nil {
		return nil
	}

	var levelPtr *string
	if lv := readStringField(data["level"]); strings.TrimSpace(lv) != "" {
		levelPtr = &lv
	}
	return &ParseResult{
		Level:   levelPtr,
		Windows: ParseTokenTiers(data),
	}
}

type tierEntry struct {
	percentage float64
	resetAt    *time.Time
}

// ParseTokenTiers 解析 data.limits[] 为 5 小时 / 每周 / MCP 月度窗口。
func ParseTokenTiers(data map[string]json.RawMessage) []Window {
	var fiveHour, weekly, mcpMonth *tierEntry
	var unclassified []tierEntry

	if rawLimits, ok := data["limits"]; ok {
		var limits []map[string]json.RawMessage
		if err := json.Unmarshal(rawLimits, &limits); err == nil {
			for _, item := range limits {
				if item == nil {
					continue
				}
				limitType := readStringField(item["type"])
				if strings.EqualFold(limitType, "TIME_LIMIT") {
					if mcpMonth == nil {
						e := tierEntry{percentage: readPercentage(item["percentage"]), resetAt: readResetTime(item["nextResetTime"])}
						mcpMonth = &e
					}
					continue
				}
				if !strings.EqualFold(limitType, "TOKENS_LIMIT") && !strings.EqualFold(limitType, "CREDIT_LIMIT") {
					continue
				}
				e := tierEntry{percentage: readPercentage(item["percentage"]), resetAt: readResetTime(item["nextResetTime"])}
				switch classifyWindow(item["unit"]) {
				case 3:
					if fiveHour == nil {
						cp := e
						fiveHour = &cp
					} else {
						unclassified = append(unclassified, e)
					}
				case 6:
					if weekly == nil {
						cp := e
						weekly = &cp
					} else {
						unclassified = append(unclassified, e)
					}
				default:
					unclassified = append(unclassified, e)
				}
			}
		}
	}

	sort.SliceStable(unclassified, func(i, j int) bool {
		aNil := unclassified[i].resetAt == nil
		bNil := unclassified[j].resetAt == nil
		if aNil != bNil {
			return aNil
		}
		if aNil {
			return false
		}
		return unclassified[i].resetAt.Before(*unclassified[j].resetAt)
	})
	for i := range unclassified {
		e := unclassified[i]
		if fiveHour == nil {
			fiveHour = &e
		} else if weekly == nil {
			weekly = &e
		}
	}

	windows := make([]Window, 0, 3)
	if fiveHour != nil {
		windows = append(windows, toWindow(FiveHourWindowID, "5 小时窗口", *fiveHour, false))
	}
	if weekly != nil {
		windows = append(windows, toWindow(WeeklyWindowID, "每周额度", *weekly, false))
	}
	if mcpMonth != nil {
		windows = append(windows, toWindow(McpMonthWindowID, "MCP 月度", *mcpMonth, true))
	}
	return windows
}

func toWindow(id, label string, e tierEntry, isAside bool) Window {
	var resetLabel *string
	var resetUTC *time.Time
	if e.resetAt != nil {
		u := e.resetAt.UTC()
		resetUTC = &u
		s := e.resetAt.In(time.Local).Format("01-02 15:04")
		resetLabel = &s
	}
	return Window{
		ID:          id,
		Label:       label,
		UsedPercent: e.percentage,
		ResetLabel:  resetLabel,
		ResetAt:     resetUTC,
		IsAside:     isAside,
	}
}

func classifyWindow(raw json.RawMessage) int {
	if len(raw) == 0 {
		return 0
	}
	var v int
	if err := json.Unmarshal(raw, &v); err == nil && (v == 3 || v == 6) {
		return v
	}
	return 0
}

func readStringField(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		return s
	}
	return ""
}

func readPercentage(raw json.RawMessage) float64 {
	if len(raw) == 0 {
		return 0
	}
	var n float64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if f, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
			return f
		}
	}
	return 0
}

func readResetTime(raw json.RawMessage) *time.Time {
	if len(raw) == 0 {
		return nil
	}
	var ms int64
	if err := json.Unmarshal(raw, &ms); err != nil || ms <= 0 {
		return nil
	}
	t := time.UnixMilli(ms).UTC()
	return &t
}

func readErrorCode(raw json.RawMessage) *int {
	if len(raw) == 0 {
		return nil
	}
	var n int
	if err := json.Unmarshal(raw, &n); err == nil {
		return &n
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if v, err := strconv.Atoi(strings.TrimSpace(s)); err == nil {
			return &v
		}
	}
	return nil
}

// MatchesBaseURL 检查站点 baseURL 是否属于 bigmodel.cn / z.ai 域。
func MatchesBaseURL(baseURL string) bool {
	host, ok := tryGetHost(baseURL)
	return ok && (hostEndsWith(host, "bigmodel.cn") || hostEndsWith(host, "z.ai"))
}

// ResolveQuotaBase 根据 baseURL 选择智谱或 z.ai 额度接口根地址。
func ResolveQuotaBase(baseURL string) string {
	if host, ok := tryGetHost(baseURL); ok && hostEndsWith(host, "bigmodel.cn") {
		return "https://open.bigmodel.cn"
	}
	return "https://api.z.ai"
}

func tryGetHost(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", false
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || !u.IsAbs() {
		return "", false
	}
	return strings.ToLower(u.Hostname()), true
}

func hostEndsWith(host, suffix string) bool {
	return host == suffix || strings.HasSuffix(host, "."+suffix)
}
