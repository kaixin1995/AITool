package google

// Antigravity 额度响应解析（对齐 .NET GoogleQuotaParser）：
//   - v1internal:retrieveUserQuotaSummary（quotaSummary.groups：5h 与 weekly 分组双桶，推荐权威源）；
//   - v1internal:fetchAvailableModels 的 models[].quotaInfo（旧缓存及摘要不可用时回退为两桶聚合）。

import (
	"bytes"
	"encoding/json"
	"io"
	"math"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// 额度桶稳定标识（暴露给前端 / 巡检展示与禁用判定）。
const (
	ClaudeGptOssBucketId   = "claude-gpt-oss"
	GeminiBucketId         = "gemini"
	GeminiFiveHourBucketId = "gemini-5h"
	GeminiWeeklyBucketId   = "gemini-weekly"

	FiveHourWindowSeconds = 5.0 * 3600.0
	WeeklyWindowSeconds   = 7.0 * 24.0 * 3600.0
)

// Window 单个额度桶窗口。
type Window struct {
	Id                 string     `json:"id"`
	Label              string     `json:"label"`
	UsedPercent        float64    `json:"usedPercent"`
	ResetLabel         string     `json:"resetLabel"`
	ResetAtUtc         *time.Time `json:"resetAtUtc"`
	LimitWindowSeconds *float64   `json:"limitWindowSeconds"`
}

type quotaBucket int

const (
	bucketClaudeGptOss quotaBucket = iota
	bucketGemini
)

type summaryBucket struct {
	bucketID    string
	windowKind  string
	displayName string
	usedPercent float64
	resetAtUtc  *time.Time
}

type member struct {
	usedPercent float64
	resetAt     *time.Time
}

// MergeQuotaPayloads 把 fetchAvailableModels 与 retrieveUserQuotaSummary 合并为单个落库 JSON 快照。
// 若摘要为空或不合法（不含 groups 数组），原样保留 modelsJson。
func MergeQuotaPayloads(modelsJson, summaryJson string) string {
	if isBlank(modelsJson) || isBlank(summaryJson) {
		return modelsJson
	}
	summaryObj, ok := parseOrderedObject(summaryJson)
	if !ok {
		return modelsJson
	}
	if groups, has := summaryObj.get("groups"); !has || groups == nil || groups.kind != 'a' {
		return modelsJson
	}
	modelsObj, ok := parseOrderedObject(modelsJson)
	if !ok {
		return modelsJson
	}
	modelsObj.set("quotaSummary", summaryObj)
	return writeCompactJSON(modelsObj)
}

// Parse 解析缓存或上游原始响应并输出额度窗口列表。返回 nil 表示响应中没有可用额度数据。
func Parse(rawJson string) []Window {
	return ParseAt(rawJson, time.Now())
}

// ParseAt 同 Parse，nowUtc 可注入（重置文案与窗口归类依赖当前时间）。
func ParseAt(rawJson string, now time.Time) []Window {
	now = now.UTC()
	if isBlank(rawJson) {
		return nil
	}
	root, ok := parseOrderedObject(rawJson)
	if !ok {
		return nil
	}
	var claudeMembers, geminiMembers []member
	extractModelMembers(root, &claudeMembers, &geminiMembers)

	summaryGeminiFiveHour, summaryGeminiWeekly, summaryClaudeMax := extractSummaryBuckets(root, now)

	var windows []Window
	if len(claudeMembers) > 0 {
		windows = appendBucket(windows, ClaudeGptOssBucketId, "Claude/GPT-OSS 系列", claudeMembers, now, nil)
	} else if summaryClaudeMax != nil {
		windows = append(windows, createWindow(ClaudeGptOssBucketId, "Claude/GPT-OSS 系列", summaryClaudeMax.usedPercent, summaryClaudeMax.resetAtUtc, now, nil))
	}
	if summaryGeminiFiveHour != nil || summaryGeminiWeekly != nil {
		if summaryGeminiFiveHour != nil {
			windows = append(windows, createWindow(GeminiFiveHourBucketId, "Gemini 5H", summaryGeminiFiveHour.usedPercent, summaryGeminiFiveHour.resetAtUtc, now, floatPtr(FiveHourWindowSeconds)))
		}
		if summaryGeminiWeekly != nil {
			windows = append(windows, createWindow(GeminiWeeklyBucketId, "Gemini 周配额", summaryGeminiWeekly.usedPercent, summaryGeminiWeekly.resetAtUtc, now, floatPtr(WeeklyWindowSeconds)))
		}
	} else {
		windows = appendBucket(windows, GeminiBucketId, "Gemini 系列", geminiMembers, now, nil)
	}
	if len(windows) == 0 {
		return nil
	}
	return windows
}

// IsGeminiBucket 判断额度窗口是否为 Gemini 系列桶（自动禁用与恢复仅看 Gemini 窗口）。
func IsGeminiBucket(windowID string) bool {
	return strings.EqualFold(windowID, GeminiBucketId) || strings.EqualFold(windowID, GeminiFiveHourBucketId) ||
		strings.EqualFold(windowID, GeminiWeeklyBucketId)
}

func extractModelMembers(root *jsonNode, claudeMembers, geminiMembers *[]member) {
	models, ok := root.get("models")
	if !ok || models == nil || models.kind != 'o' {
		return
	}
	for _, prop := range models.members {
		bucket, classified := classifyModel(prop.key)
		if !classified {
			continue
		}
		if prop.val == nil || prop.val.kind != 'o' {
			continue
		}
		quota, ok := prop.val.get("quotaInfo")
		if !ok || quota == nil || quota.kind != 'o' {
			continue
		}
		var resetAt *time.Time
		if raw, ok := quota.get("resetTime"); ok && raw != nil && raw.kind == 's' {
			if parsed, err := mvcbind.ParseDateTimeOffset(raw.str); err == nil {
				resetAt = utcPtr(parsed)
			}
		}
		var remaining float64
		if raw, ok := quota.get("remainingFraction"); ok && raw != nil && raw.kind == 'n' {
			remaining = raw.num
		} else if resetAt != nil {
			// Proto3 JSON 省略值为 0 的标量字段：带有效 resetTime 但缺 remainingFraction 代表剩余 0（已耗尽 100%）。
			remaining = 0
		} else {
			// 既无 remainingFraction 也无有效 resetTime，视为无额度数据（不能默认 100% 触发自动禁用）。
			continue
		}
		if math.IsNaN(remaining) || math.IsInf(remaining, 0) {
			continue
		}
		m := member{usedPercent: clampPercent(remaining), resetAt: resetAt}
		if bucket == bucketGemini {
			*geminiMembers = append(*geminiMembers, m)
		} else {
			*claudeMembers = append(*claudeMembers, m)
		}
	}
}

func clampPercent(remaining float64) float64 {
	return math.Max(0, math.Min(100, (1-remaining)*100))
}

func extractSummaryBuckets(root *jsonNode, now time.Time) (fiveHour, weekly, claudeMax *summaryBucket) {
	groups, ok := summaryGroups(root)
	if !ok {
		return nil, nil, nil
	}
	var mainGemini, fallbackGemini, thirdParty []*summaryBucket
	for _, group := range groups.items {
		if group == nil || group.kind != 'o' {
			continue
		}
		groupName := group.stringOr("displayName", "")
		bucketsEl, ok := group.get("buckets")
		if !ok || bucketsEl == nil || bucketsEl.kind != 'a' {
			continue
		}
		var parsed []*summaryBucket
		for _, el := range bucketsEl.items {
			if b := tryParseSummaryBucket(el); b != nil {
				parsed = append(parsed, b)
			}
		}
		if len(parsed) == 0 {
			continue
		}
		isThirdParty := containsAnyCI(groupName, "claude", "gpt", "3p") || anyBucket(parsed, func(b *summaryBucket) bool {
			return containsAnyCI(b.bucketID, "3p", "claude", "gpt")
		})
		if isThirdParty {
			thirdParty = append(thirdParty, parsed...)
			continue
		}
		isSeparateArgon := containsAnyCI(groupName, "argon", "neon") || anyBucket(parsed, func(b *summaryBucket) bool {
			return containsAnyCI(b.bucketID, "argon", "neon")
		})
		if isSeparateArgon {
			fallbackGemini = append(fallbackGemini, parsed...)
			continue
		}
		isGemini := containsAnyCI(groupName, "gemini") || anyBucket(parsed, func(b *summaryBucket) bool {
			return containsAnyCI(b.bucketID, "gemini")
		})
		if isGemini {
			mainGemini = append(mainGemini, parsed...)
		}
	}
	source := mainGemini
	if len(mainGemini) == 0 {
		source = fallbackGemini
	}
	fh, wk := splitGeminiSummaryWindows(source, now)
	if len(thirdParty) > 0 {
		claudeMax = thirdParty[0]
		for _, b := range thirdParty[1:] {
			if b.usedPercent > claudeMax.usedPercent {
				claudeMax = b
			}
		}
	}
	return fh, wk, claudeMax
}

func summaryGroups(root *jsonNode) (*jsonNode, bool) {
	if summary, ok := root.get("quotaSummary"); ok && summary != nil && summary.kind == 'o' {
		if groups, ok := summary.get("groups"); ok && groups != nil && groups.kind == 'a' {
			return groups, true
		}
	}
	if groups, ok := root.get("groups"); ok && groups != nil && groups.kind == 'a' {
		return groups, true
	}
	return nil, false
}

func tryParseSummaryBucket(el *jsonNode) *summaryBucket {
	if el == nil || el.kind != 'o' {
		return nil
	}
	if disabled, ok := el.get("disabled"); ok && disabled != nil && disabled.kind == 'b' && disabled.boolean {
		return nil
	}
	var resetAt *time.Time
	if raw, ok := el.get("resetTime"); ok && raw != nil && raw.kind == 's' {
		if parsed, err := mvcbind.ParseDateTimeOffset(raw.str); err == nil {
			resetAt = utcPtr(parsed)
		}
	}
	var remaining float64
	if raw, ok := el.get("remainingFraction"); ok && raw != nil && raw.kind == 'n' {
		remaining = raw.num
	} else if resetAt != nil {
		// Proto3 JSON 省略值为 0 的标量字段：带 resetTime 且缺 remainingFraction 代表已耗尽 0%。
		remaining = 0
	} else {
		return nil
	}
	if math.IsNaN(remaining) || math.IsInf(remaining, 0) {
		return nil
	}
	return &summaryBucket{
		bucketID:    el.stringOr("bucketId", ""),
		windowKind:  el.stringOr("window", ""),
		displayName: el.stringOr("displayName", ""),
		usedPercent: clampPercent(remaining),
		resetAtUtc:  resetAt,
	}
}

func splitGeminiSummaryWindows(buckets []*summaryBucket, now time.Time) (*summaryBucket, *summaryBucket) {
	if len(buckets) == 0 {
		return nil, nil
	}
	// OrderByDescending(UsedPercent).ThenBy(ResetAtUtc)（稳定排序；ResetAtUtc 为 null 者在前）.FirstOrDefault()
	pick := func(match func(*summaryBucket) bool) *summaryBucket {
		var best *summaryBucket
		for _, b := range buckets {
			if !match(b) {
				continue
			}
			if best == nil || b.usedPercent > best.usedPercent ||
				(b.usedPercent == best.usedPercent && lessNullableTime(b.resetAtUtc, best.resetAtUtc)) {
				best = b
			}
		}
		return best
	}
	fiveHour := pick(isFiveHourBucket)
	weekly := pick(isWeeklyBucket)

	for _, b := range buckets {
		if isWeeklyBucket(b) || isFiveHourBucket(b) {
			continue
		}
		if b.resetAtUtc != nil {
			remaining := b.resetAtUtc.Sub(now)
			if remaining > 12*time.Hour {
				if weekly == nil || b.usedPercent > weekly.usedPercent {
					weekly = b
				}
			} else if fiveHour == nil || b.usedPercent > fiveHour.usedPercent {
				fiveHour = b
			}
		}
	}
	return fiveHour, weekly
}

// lessNullableTime 可空时间升序比较（null 视为最小）。
func lessNullableTime(a, b *time.Time) bool {
	if a == nil {
		return b != nil
	}
	if b == nil {
		return false
	}
	return a.Before(*b)
}

func isFiveHourBucket(b *summaryBucket) bool {
	return containsAnyCI(b.windowKind, "5h", "hour") || containsAnyCI(b.bucketID, "5h", "hour") ||
		containsAnyCI(b.displayName, "5h", "five hour")
}

func isWeeklyBucket(b *summaryBucket) bool {
	return containsAnyCI(b.windowKind, "week", "7d", "7_day", "7 day") || containsAnyCI(b.bucketID, "week", "7d", "7_day") ||
		containsAnyCI(b.displayName, "week", "7 day")
}

func containsAnyCI(source string, tokens ...string) bool {
	if source == "" {
		return false
	}
	lower := strings.ToLower(source)
	for _, token := range tokens {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}

func anyBucket(buckets []*summaryBucket, match func(*summaryBucket) bool) bool {
	for _, b := range buckets {
		if match(b) {
			return true
		}
	}
	return false
}

func classifyModel(modelName string) (quotaBucket, bool) {
	lower := strings.ToLower(modelName)
	switch {
	case strings.HasPrefix(lower, "gemini"):
		return bucketGemini, true
	case strings.HasPrefix(lower, "claude"), strings.HasPrefix(lower, "gpt-oss"):
		return bucketClaudeGptOss, true
	}
	// 其余模型的 quotaInfo 属于上游噪声，不参与桶聚合。
	return 0, false
}

func appendBucket(windows []Window, id, label string, members []member, now time.Time, limit *float64) []Window {
	if len(members) == 0 {
		return windows
	}
	// 桶内成员共享同一额度，理论上同值；取最大已用（最保守），重置时间优先随该成员，缺省取任一非空值。
	representative := members[0]
	for _, m := range members {
		if m.usedPercent > representative.usedPercent || (representative.resetAt == nil && m.resetAt != nil) {
			representative = m
		}
	}
	resetAt := representative.resetAt
	if resetAt == nil {
		for _, m := range members {
			if m.resetAt != nil {
				resetAt = m.resetAt
				break
			}
		}
	}
	return append(windows, createWindow(id, label, representative.usedPercent, resetAt, now, limit))
}

func createWindow(id, label string, usedPercent float64, resetAt *time.Time, now time.Time, limit *float64) Window {
	resetLabel := ""
	if resetAt != nil {
		resetLabel = oauthcore.FormatResetLabel(resetAt.Sub(now))
	}
	return Window{Id: id, Label: label, UsedPercent: usedPercent, ResetLabel: resetLabel, ResetAtUtc: resetAt, LimitWindowSeconds: limit}
}

func utcPtr(t time.Time) *time.Time { u := t.UTC(); return &u }

// ---- 有序 JSON 节点（对齐 System.Text.Json.Nodes 的 DOM 语义：保留属性顺序与数字原文） ----

type jsonNode struct {
	kind    byte // 'o' 对象 'a' 数组 's' 字符串 'n' 数字 'b' 布尔 'x' null
	str     string
	num     float64
	numText string
	boolean bool
	members []jsonMember
	items   []*jsonNode
}

type jsonMember struct {
	key string
	val *jsonNode
}

func parseOrderedObject(raw string) (*jsonNode, bool) {
	node, err := parseOrderedJSON(raw)
	if err != nil || node == nil || node.kind != 'o' {
		return nil, false
	}
	return node, true
}

// parseOrderedJSON 解析单个 JSON 值（拒绝尾随内容）。
func parseOrderedJSON(raw string) (*jsonNode, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	node, err := readNode(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, io.ErrUnexpectedEOF
	}
	return node, nil
}

func readNode(dec *json.Decoder) (*jsonNode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		node := &jsonNode{kind: 'a'}
		if t == '{' {
			node.kind = 'o'
		}
		if node.kind == 'o' {
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := keyTok.(string)
				val, err := readNode(dec)
				if err != nil {
					return nil, err
				}
				node.members = append(node.members, jsonMember{key: key, val: val})
			}
		} else {
			for dec.More() {
				val, err := readNode(dec)
				if err != nil {
					return nil, err
				}
				node.items = append(node.items, val)
			}
		}
		if _, err := dec.Token(); err != nil {
			return nil, err
		}
		return node, nil
	case string:
		return &jsonNode{kind: 's', str: t}, nil
	case json.Number:
		f, _ := t.Float64()
		return &jsonNode{kind: 'n', num: f, numText: t.String()}, nil
	case bool:
		return &jsonNode{kind: 'b', boolean: t}, nil
	case nil:
		return &jsonNode{kind: 'x'}, nil
	}
	return nil, io.ErrUnexpectedEOF
}

func (n *jsonNode) get(key string) (*jsonNode, bool) {
	if n == nil || n.kind != 'o' {
		return nil, false
	}
	for _, m := range n.members {
		if m.key == key {
			return m.val, true
		}
	}
	return nil, false
}

func (n *jsonNode) stringOr(key, def string) string {
	if v, ok := n.get(key); ok && v != nil && v.kind == 's' {
		return v.str
	}
	return def
}

// set 对齐 JsonObject 索引器赋值：已存在则原地替换，否则追加到末尾。
func (n *jsonNode) set(key string, val *jsonNode) {
	for i := range n.members {
		if n.members[i].key == key {
			n.members[i].val = val
			return
		}
	}
	n.members = append(n.members, jsonMember{key: key, val: val})
}

// writeCompactJSON 对齐 JsonNode.ToJsonString()：紧凑输出、数字保留原文、
// 字符串按 STJ 默认编码器转义（控制字符、引号、反斜杠，以及 < > & ' + 共 5 个 HTML 敏感字符）。
func writeCompactJSON(n *jsonNode) string {
	var buf bytes.Buffer
	writeNode(&buf, n)
	return buf.String()
}

func writeNode(buf *bytes.Buffer, n *jsonNode) {
	if n == nil {
		buf.WriteString("null")
		return
	}
	switch n.kind {
	case 'o':
		buf.WriteByte('{')
		for i, m := range n.members {
			if i > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(escapeJSONString(m.key))
			buf.WriteByte(':')
			writeNode(buf, m.val)
		}
		buf.WriteByte('}')
	case 'a':
		buf.WriteByte('[')
		for i, item := range n.items {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeNode(buf, item)
		}
		buf.WriteByte(']')
	case 's':
		buf.WriteString(escapeJSONString(n.str))
	case 'n':
		buf.WriteString(n.numText)
	case 'b':
		if n.boolean {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	default:
		buf.WriteString("null")
	}
}

const hexDigits = "0123456789ABCDEF"

// escapeJSONString 对齐 STJ 默认 JavaScriptEncoder 的字符串转义。
func escapeJSONString(s string) string {
	var buf bytes.Buffer
	buf.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			buf.WriteString(`\"`)
		case r == '\\':
			buf.WriteString(`\\`)
		case r == '\b':
			buf.WriteString(`\b`)
		case r == '\f':
			buf.WriteString(`\f`)
		case r == '\n':
			buf.WriteString(`\n`)
		case r == '\r':
			buf.WriteString(`\r`)
		case r == '\t':
			buf.WriteString(`\t`)
		case r < 0x20 || r == '<' || r == '>' || r == '&' || r == '\'' || r == '+':
			buf.WriteString(`\u00`)
			buf.WriteByte(hexDigits[byte(r)>>4])
			buf.WriteByte(hexDigits[byte(r)&0x0f])
		default:
			buf.WriteRune(r)
		}
	}
	buf.WriteByte('"')
	return buf.String()
}
