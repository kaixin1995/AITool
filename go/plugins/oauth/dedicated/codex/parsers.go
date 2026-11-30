// Package codex G6.2 Codex 专用 OAuth 插件——协议层
// （对齐 .NET AITool.Infrastructure/Codex：CodexJwtParser / CodexCredentialParser /
// CodexUsageParser + Common/QuotaResetLabelFormatter）。常量与流程源自 CPA（CLIProxyAPI）。
//
// JSON 解码口径刻意对齐 System.Text.Json 默认行为（与 Go encoding/json 默认不同）：
//   - 键名精确匹配且大小写敏感（"Plan_Type" 既不匹配 "plan_type" 也不匹配 "PlanType"）
//   - 任一已出现键的类型与目标不符 → 整体反序列化失败（而非忽略该键）
//   - 模型以 snake_case / camelCase 双属性各自绑定，取值时 `snake ?? camel`（仅 null 回退）
package codex

import (
	crand "crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// ---- 严格 JSON 解码原语（对齐 System.Text.Json）----

// decodeRoot 严格解码：UseNumber 保精度；拒绝尾随内容。根为 JSON null → (nil, nil)。
func decodeRoot(text string) (map[string]any, error) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, fmt.Errorf("json: 尾随内容")
	}
	return root, nil
}

// jsonRootKind 判定「JSON 非法」与「合法但根不是对象」（对齐 .NET 两类错误文案）。
func jsonRootKind(text string) (root map[string]any, kind string) {
	dec := json.NewDecoder(strings.NewReader(text))
	dec.UseNumber()
	var value any
	if err := dec.Decode(&value); err != nil || dec.More() {
		return nil, "invalid"
	}
	obj, isObj := value.(map[string]any)
	if !isObj {
		return nil, "not_object"
	}
	return obj, "object"
}

// optNullableString 可空字符串属性：缺失/JSON null → (nil, ok)；非字符串 → (!ok)。
func optNullableString(obj map[string]any, name string) (*string, bool) {
	raw, has := obj[name]
	if !has || raw == nil {
		return nil, true
	}
	s, isStr := raw.(string)
	if !isStr {
		return nil, false
	}
	return &s, true
}

// optNullableBool 可空布尔属性。
func optNullableBool(obj map[string]any, name string) (*bool, bool) {
	raw, has := obj[name]
	if !has || raw == nil {
		return nil, true
	}
	b, ok := raw.(bool)
	if !ok {
		return nil, false
	}
	return &b, true
}

// optNullableFloat 可空浮点属性（JSON 数字；非有限值视为解码失败）。
func optNullableFloat(obj map[string]any, name string) (*float64, bool) {
	raw, has := obj[name]
	if !has || raw == nil {
		return nil, true
	}
	num, ok := raw.(json.Number)
	if !ok {
		return nil, false
	}
	f, err := num.Float64()
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return nil, false
	}
	return &f, true
}

// coalesce 「a ?? b」：a 非 nil 取 a。
func coalesce[T any](a, b *T) *T {
	if a != nil {
		return a
	}
	return b
}

func deref(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// ---- JWT 解析（对齐 CodexJwtParser）----

// IdTokenClaims Codex id_token 关键 claim。字符串字段对齐 .NET 的 string?：
// nil = claim 未出现或非字符串；非 nil 指向空串 = JWT 里确实是空串（两者语义不同，
// 例如凭据解析的 `claims?.Email ?? 顶层 email` 仅在 null 时回退）。
type IdTokenClaims struct {
	AccountID               *string
	Email                   *string
	PlanType                *string
	UserID                  *string
	SubscriptionWindowStart *time.Time
	SubscriptionWindowEnd   *time.Time
}

// JWT 解析缓存：按 token 内容短时缓存（含失败结果），容量有上限，
// 避免刷新 token 后无界保留历史凭证。
const (
	jwtCacheMaxEntries = 256
	jwtCacheDuration   = 10 * time.Minute
)

var (
	jwtCacheGate sync.Mutex
	jwtCache     = map[string]*IdTokenClaims{}
	jwtCacheExp  = map[string]time.Time{}
	// jwtNow 时钟注入点（测试用）；生产恒为 time.Now。
	jwtNow = time.Now
)

// ParseJWT 解析 id_token（无验签：token 来自 TLS 直连可信端点），失败返回 nil（不抛异常）。
func ParseJWT(idToken string) *IdTokenClaims {
	if strings.TrimSpace(idToken) == "" {
		return nil
	}
	now := jwtNow()
	jwtCacheGate.Lock()
	if exp, ok := jwtCacheExp[idToken]; ok {
		if now.Before(exp) {
			claims := jwtCache[idToken]
			jwtCacheGate.Unlock()
			return claims
		}
		delete(jwtCache, idToken)
		delete(jwtCacheExp, idToken)
	}
	jwtCacheGate.Unlock()

	claims, _ := parseJWTInternal(idToken)

	jwtCacheGate.Lock()
	jwtCacheTrimLocked(now)
	jwtCache[idToken] = claims
	jwtCacheExp[idToken] = now.Add(jwtCacheDuration)
	jwtCacheGate.Unlock()
	return claims
}

// jwtCacheTrimLocked 清过期项并按最早到期逐出至上限以下（调用方持锁）。
func jwtCacheTrimLocked(now time.Time) {
	for key, exp := range jwtCacheExp {
		if !now.Before(exp) {
			delete(jwtCache, key)
			delete(jwtCacheExp, key)
		}
	}
	for len(jwtCache) >= jwtCacheMaxEntries {
		oldestKey := ""
		var oldest time.Time
		for key, exp := range jwtCacheExp {
			if oldestKey == "" || exp.Before(oldest) {
				oldestKey, oldest = key, exp
			}
		}
		if oldestKey == "" {
			break
		}
		delete(jwtCache, oldestKey)
		delete(jwtCacheExp, oldestKey)
	}
}

func parseJWTInternal(idToken string) (*IdTokenClaims, error) {
	segments := strings.Split(idToken, ".")
	if len(segments) < 2 {
		return nil, fmt.Errorf("jwt: 段数不足")
	}
	payload, err := Base64URLDecodeBytes(segments[1])
	if err != nil {
		return nil, err
	}
	if !utf8.Valid(payload) {
		return nil, fmt.Errorf("jwt: 负载非 UTF-8")
	}
	root, err := decodeRoot(string(payload))
	if err != nil || root == nil {
		return nil, fmt.Errorf("jwt: 负载非对象")
	}
	claims := &IdTokenClaims{}
	claims.Email = optionalString(root, "email")
	// Codex 关键 claim 嵌套在 "https://api.openai.com/auth" 对象下。
	if auth, ok := root["https://api.openai.com/auth"].(map[string]any); ok {
		claims.AccountID = optionalString(auth, "chatgpt_account_id")
		claims.PlanType = optionalString(auth, "chatgpt_plan_type")
		claims.UserID = optionalString(auth, "chatgpt_user_id")
		claims.SubscriptionWindowStart = jsonSubscriptionBound(auth, "subscription_window_start")
		claims.SubscriptionWindowEnd = jsonSubscriptionBound(auth, "subscription_window_end")
	}
	return claims, nil
}

// optionalString 字符串值才返回（非字符串 → nil，不视为失败）。
func optionalString(obj map[string]any, name string) *string {
	s, ok := obj[name].(string)
	if !ok {
		return nil
	}
	return &s
}

// jsonSubscriptionBound 订阅窗口边界：上游可能为 unix 秒（整数数字）或 ISO 字符串。
func jsonSubscriptionBound(auth map[string]any, name string) *time.Time {
	switch raw := auth[name].(type) {
	case json.Number:
		// 对齐 TryGetInt64：仅整数可取。
		unix, err := raw.Int64()
		if err != nil {
			return nil
		}
		t := time.Unix(unix, 0).UTC()
		return &t
	case string:
		t, err := parseDateTimeOffset(raw)
		if err != nil {
			return nil
		}
		return &t
	}
	return nil
}

// Base64URLDecodeBytes base64url 解码为字节（自动补 padding；对齐 .NET 的空白容忍）。
func Base64URLDecodeBytes(input string) ([]byte, error) {
	var sb strings.Builder
	for _, r := range input {
		switch r {
		case '-':
			sb.WriteByte('+')
		case '_':
			sb.WriteByte('/')
		case ' ', '\t', '\r', '\n':
			// Convert.FromBase64String 忽略空白。
		default:
			sb.WriteRune(r)
		}
	}
	s := sb.String()
	s += strings.Repeat("=", (4-len(s)%4)%4)
	return base64.StdEncoding.DecodeString(s)
}

// parseDateTimeOffset 对齐 DateTimeOffset.TryParse 的常用子集：RFC3339（Z / 偏移）、
// 无小数秒、空格分隔；无时区信息按 UTC（.NET 按本地时区——网关部署时区不确定，
// 以 UTC 为唯一确定口径）。无法解析返回错误。
func parseDateTimeOffset(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, fmt.Errorf("datetimeoffset: 空")
	}
	layouts := []string{
		time.RFC3339Nano, time.RFC3339,
		"2006-01-02T15:04:05.999999999",
		"2006-01-02 15:04:05.999999999Z07:00",
		"2006-01-02 15:04:05.999999999",
		"2006-01-02T15:04Z07:00",
		"2006-01-02T15:04",
		"2006-01-02",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), nil
		}
	}
	return time.Time{}, fmt.Errorf("datetimeoffset: 无法解析")
}

// ---- 凭据文件解析（对齐 CodexCredentialParser；CPA 扁平 JSON）----

// CredentialParseResult 凭据文件逐项解析结果。字符串字段对齐 .NET 的 string?：
// nil 与空串语义不同（如「JWT 里 email 是空串」vs「没有 email」）。
type CredentialParseResult struct {
	Success        bool
	Error          *string
	FileName       *string
	DisplayName    *string
	TypeInferred   bool
	AccessToken    *string
	RefreshToken   *string
	IDToken        *string
	AccountID      *string
	Email          *string
	PlanType       *string
	TokenExpiresAt *time.Time
}

// ParseCredential 解析单个 JSON 字符串。失败返回 Success=false（不抛异常）。
// fileName 为空表示未提供文件名（.NET 的 null）。
func ParseCredential(jsonText, fileName string) CredentialParseResult {
	result := CredentialParseResult{FileName: strPtr(fileName)}
	root, kind := jsonRootKind(jsonText)
	switch kind {
	case "invalid":
		result.Error = strPtr("JSON 格式非法")
		return result
	case "not_object":
		result.Error = strPtr("JSON 顶层不是对象")
		return result
	}

	// type 判定：必须 codex；缺失（或非字符串/null）时宽松推断（本期仅支持 codex）。
	typeOK := true
	if typeRaw, has := root["type"]; has {
		if t, isStr := typeRaw.(string); isStr {
			if !strings.EqualFold(t, "codex") {
				result.Error = strPtr(fmt.Sprintf("非 Codex 类型凭证（type=%s）", t))
				return result
			}
		} else {
			typeOK = false
		}
	} else {
		typeOK = false
	}

	// 必填字段（对齐 .NET GetString：字符串且非空白）。
	accessToken := nonBlankString(root, "access_token")
	refreshToken := nonBlankString(root, "refresh_token")
	idToken := nonBlankString(root, "id_token")
	if accessToken == nil || refreshToken == nil || idToken == nil {
		result.Error = strPtr("缺少 access_token / refresh_token / id_token 中的必填项")
		return result
	}
	result.TypeInferred = !typeOK

	// id_token JWT 解析（权威），失败回退顶层字段。
	// 对齐 .NET `claims?.X ?? 顶层`：仅当 claim 为 null（未出现）时回退，空串不回退。
	claims := ParseJWT(*idToken)
	if claims != nil && claims.AccountID != nil {
		result.AccountID = claims.AccountID
	} else {
		result.AccountID = nonBlankString(root, "account_id")
	}
	if claims != nil && claims.Email != nil {
		result.Email = claims.Email
	} else {
		result.Email = nonBlankString(root, "email")
	}
	if claims != nil {
		result.PlanType = claims.PlanType
	}

	// 过期时间：优先 expired 字段（ISO / unix 秒），其次 JWT exp claim。
	if expired := nonBlankString(root, "expired"); expired != nil {
		result.TokenExpiresAt = parseExpiredField(*expired)
	}
	if result.TokenExpiresAt == nil {
		result.TokenExpiresAt = tryGetJWTExp(*idToken)
	}

	result.AccessToken = accessToken
	result.RefreshToken = refreshToken
	result.IDToken = idToken

	// 默认显示名：email ?? 文件名去扩展名 ?? "Codex 账号"。
	// .NET：string.IsNullOrEmpty(email) 才回退（空白串 email 仍是 email）。
	switch {
	case result.Email != nil && *result.Email != "":
		result.DisplayName = result.Email
	case fileName != "":
		result.DisplayName = strPtr(strings.TrimSuffix(filepath.Base(fileName), filepath.Ext(fileName)))
	default:
		result.DisplayName = strPtr("Codex 账号")
	}
	result.Success = true
	return result
}

// nonBlankString 对齐 .NET GetString：字符串且非空白才返回（否则 nil）。
func nonBlankString(obj map[string]any, name string) *string {
	s, ok := obj[name].(string)
	if !ok || strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

// parseExpiredField expired 字段：优先 ISO 8601，兼容纯 unix 秒。
// .NET long.TryParse 仅接受整数十进制文本（允许前后空白与符号）。
func parseExpiredField(expired string) *time.Time {
	if expired == "" {
		return nil
	}
	if t, err := parseDateTimeOffset(expired); err == nil {
		return &t
	}
	var unix int64
	if _, err := fmt.Sscanf(strings.TrimSpace(expired), "%d", &unix); err != nil {
		return nil
	}
	if fmt.Sprintf("%d", unix) != strings.TrimSpace(expired) {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

// tryGetJWTExp 从 id_token 的 exp claim 取过期时间（失败返回 nil）。
func tryGetJWTExp(idToken string) *time.Time {
	segments := strings.Split(idToken, ".")
	if len(segments) < 2 {
		return nil
	}
	payload, err := Base64URLDecodeBytes(segments[1])
	if err != nil || !utf8.Valid(payload) {
		return nil
	}
	root, err := decodeRoot(string(payload))
	if err != nil || root == nil {
		return nil
	}
	num, ok := root["exp"].(json.Number)
	if !ok {
		return nil
	}
	unix, err := num.Int64()
	if err != nil {
		return nil
	}
	t := time.Unix(unix, 0).UTC()
	return &t
}

// ---- 用量解析（对齐 CodexUsageParser；chatgpt.com/backend-api/wham/usage）----

const (
	fiveHourSeconds = 18_000
	weekSeconds     = 604_800
)

// QuotaWindow 单个额度窗口（供前端进度条 + 巡检缓存策略判断）。
type QuotaWindow struct {
	ID                 string
	Label              string
	UsedPercent        *float64
	ResetLabel         string
	ResetAtUTC         *time.Time
	LimitWindowSeconds *float64
}

// UsageParseResult 用量解析结果。上游只暴露 used_percent，没有 used/limit/remaining 绝对值。
type UsageParseResult struct {
	PlanType string
	Windows  []QuotaWindow
}

// ParseUsage 解析 wham/usage 响应体，返回所有额度窗口（5 小时 / 周 / 代码审查 / 额外）。
// observedAt：reset_after 相对偏移的观测时刻（nil=当前时间）。解码失败返回空结果。
func ParseUsage(body string, observedAt *time.Time) UsageParseResult {
	windows := []QuotaWindow{}
	payload, ok := decodeUsagePayload(body)
	if !ok || payload == nil {
		return UsageParseResult{Windows: windows}
	}
	at := time.Now()
	if observedAt != nil {
		at = *observedAt
	}
	if payload.RateLimit != nil {
		windows = appendUsageWindows(windows, payload.RateLimit, "", "", at)
	}
	if payload.CodeReviewRateLimit != nil {
		windows = appendUsageWindows(windows, payload.CodeReviewRateLimit, "code-review-", "代码审查 ", at)
	}
	for i, item := range payload.AdditionalRateLimits {
		if item.RateLimit == nil {
			continue
		}
		limitName := deref(coalesce(coalesce(item.LimitName, item.MeteredFeature),
			strPtr(fmt.Sprintf("additional-%d", i+1))))
		windows = appendUsageWindows(windows, item.RateLimit, fmt.Sprintf("additional-%d-", i), limitName+" ", at)
	}
	return UsageParseResult{PlanType: normalizePlanType(deref(payload.PlanType)), Windows: windows}
}

func strPtr(s string) *string { return &s }

// ---- 负载模型（对齐 CodexUsagePayload，snake ?? camel）----

type usagePayload struct {
	PlanType             *string
	RateLimit            *rateLimitInfo
	CodeReviewRateLimit  *rateLimitInfo
	AdditionalRateLimits []additionalRateLimit
}

type rateLimitInfo struct {
	Allowed         *bool
	LimitReached    *bool
	PrimaryWindow   *usageWindow
	SecondaryWindow *usageWindow
}

type usageWindow struct {
	UsedPercent        *float64
	LimitWindowSeconds *float64
	ResetAfterSeconds  *float64
	ResetAt            *float64
}

type additionalRateLimit struct {
	LimitName      *string
	MeteredFeature *string
	RateLimit      *rateLimitInfo
}

// decodeUsagePayload 严格解码；任一已出现键的类型不匹配 → ok=false（对齐 JsonException）。
func decodeUsagePayload(body string) (*usagePayload, bool) {
	root, err := decodeRoot(body)
	if err != nil {
		return nil, false
	}
	if root == nil {
		return nil, true // JSON null → payload null
	}
	p := &usagePayload{}
	var ok bool
	if p.PlanType, ok = stringPair(root, "plan_type", "PlanType"); !ok {
		return nil, false
	}
	if p.RateLimit, ok = rateLimitPair(root, "rate_limit", "RateLimit"); !ok {
		return nil, false
	}
	if p.CodeReviewRateLimit, ok = rateLimitPair(root, "code_review_rate_limit", "CodeReviewRateLimit"); !ok {
		return nil, false
	}
	if p.AdditionalRateLimits, ok = additionalPair(root); !ok {
		return nil, false
	}
	return p, true
}

// stringPair 「snake ?? camel」：两键各自绑定、各自校验类型。
func stringPair(obj map[string]any, snake, camel string) (*string, bool) {
	a, ok := optNullableString(obj, snake)
	if !ok {
		return nil, false
	}
	b, ok := optNullableString(obj, camel)
	if !ok {
		return nil, false
	}
	return coalesce(a, b), true
}

// rateLimitPair 「snake ?? camel」的对象属性（map 的 nil 即 JSON null）。
func rateLimitPair(obj map[string]any, snake, camel string) (*rateLimitInfo, bool) {
	a, ok := nullableObject(obj, snake)
	if !ok {
		return nil, false
	}
	b, ok := nullableObject(obj, camel)
	if !ok {
		return nil, false
	}
	chosen := a
	if chosen == nil {
		chosen = b
	}
	if chosen == nil {
		return nil, true
	}
	return decodeRateLimit(chosen)
}

// nullableObject 对象属性：缺失/null → (nil, ok)；非对象 → (!ok)。
func nullableObject(obj map[string]any, name string) (map[string]any, bool) {
	raw, has := obj[name]
	if !has || raw == nil {
		return nil, true
	}
	m, ok := raw.(map[string]any)
	if !ok {
		return nil, false
	}
	return m, true
}

func decodeRateLimit(obj map[string]any) (*rateLimitInfo, bool) {
	info := &rateLimitInfo{}
	var ok bool
	if info.Allowed, ok = optNullableBool(obj, "Allowed"); !ok {
		return nil, false
	}
	if info.LimitReached, ok = boolPair(obj, "limit_reached", "LimitReached"); !ok {
		return nil, false
	}
	if info.PrimaryWindow, ok = windowPair(obj, "primary_window", "PrimaryWindow"); !ok {
		return nil, false
	}
	if info.SecondaryWindow, ok = windowPair(obj, "secondary_window", "SecondaryWindow"); !ok {
		return nil, false
	}
	return info, true
}

func boolPair(obj map[string]any, snake, camel string) (*bool, bool) {
	a, ok := optNullableBool(obj, snake)
	if !ok {
		return nil, false
	}
	b, ok := optNullableBool(obj, camel)
	if !ok {
		return nil, false
	}
	return coalesce(a, b), true
}

func windowPair(obj map[string]any, snake, camel string) (*usageWindow, bool) {
	a, ok := nullableObject(obj, snake)
	if !ok {
		return nil, false
	}
	b, ok := nullableObject(obj, camel)
	if !ok {
		return nil, false
	}
	chosen := a
	if chosen == nil {
		chosen = b
	}
	if chosen == nil {
		return nil, true
	}
	return decodeWindow(chosen)
}

func decodeWindow(obj map[string]any) (*usageWindow, bool) {
	w := &usageWindow{}
	var ok bool
	if w.UsedPercent, ok = floatPair(obj, "used_percent", "UsedPercent"); !ok {
		return nil, false
	}
	if w.LimitWindowSeconds, ok = floatPair(obj, "limit_window_seconds", "LimitWindowSeconds"); !ok {
		return nil, false
	}
	if w.ResetAfterSeconds, ok = floatPair(obj, "reset_after_seconds", "ResetAfterSeconds"); !ok {
		return nil, false
	}
	if w.ResetAt, ok = floatPair(obj, "reset_at", "ResetAt"); !ok {
		return nil, false
	}
	return w, true
}

func floatPair(obj map[string]any, snake, camel string) (*float64, bool) {
	a, ok := optNullableFloat(obj, snake)
	if !ok {
		return nil, false
	}
	b, ok := optNullableFloat(obj, camel)
	if !ok {
		return nil, false
	}
	return coalesce(a, b), true
}

// additionalPair 「additional_rate_limits ?? AdditionalRateLimits」数组属性。
func additionalPair(obj map[string]any) ([]additionalRateLimit, bool) {
	a, ok := nullableArray(obj, "additional_rate_limits")
	if !ok {
		return nil, false
	}
	b, ok := nullableArray(obj, "AdditionalRateLimits")
	if !ok {
		return nil, false
	}
	chosen := coalesce(a, b)
	if chosen == nil {
		return nil, true
	}
	out := make([]additionalRateLimit, 0, len(*chosen))
	for _, raw := range *chosen {
		// 数组元素为 null → .NET 得到 null 元素（item?. 全部安全访问）→ 视作空条目。
		if raw == nil {
			out = append(out, additionalRateLimit{})
			continue
		}
		item, isObj := raw.(map[string]any)
		if !isObj {
			return nil, false
		}
		var entry additionalRateLimit
		if entry.LimitName, ok = stringPair(item, "limit_name", "LimitName"); !ok {
			return nil, false
		}
		if entry.MeteredFeature, ok = stringPair(item, "metered_feature", "MeteredFeature"); !ok {
			return nil, false
		}
		if entry.RateLimit, ok = rateLimitPair(item, "rate_limit", "RateLimit"); !ok {
			return nil, false
		}
		out = append(out, entry)
	}
	return out, true
}

func nullableArray(obj map[string]any, name string) (*[]any, bool) {
	raw, has := obj[name]
	if !has || raw == nil {
		return nil, true
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, false
	}
	return &arr, true
}

// appendUsageWindows rate_limit 的主/次窗口 → 额度窗口。
func appendUsageWindows(result []QuotaWindow, info *rateLimitInfo, prefix, labelPrefix string, observedAt time.Time) []QuotaWindow {
	for i, window := range []*usageWindow{info.PrimaryWindow, info.SecondaryWindow} {
		index := i + 1 // 1=primary 2=secondary（对齐 .NET 循环开头递增）
		if window == nil {
			continue
		}
		seconds := window.LimitWindowSeconds
		var id, label string
		switch {
		case seconds != nil && *seconds == fiveHourSeconds:
			id, label = "five-hour", "5 小时限额"
		case seconds != nil && *seconds == weekSeconds:
			id, label = "weekly", "周限额"
		case seconds != nil && *seconds == 28*86400:
			id, label = "monthly", "4 周限额"
		case seconds != nil && *seconds >= 29*86400 && *seconds <= 31*86400:
			id, label = "monthly", "月度限额"
		default:
			id, label = fmt.Sprintf("window-%d", index), "其他额度窗口"
		}
		if hasWindowID(result, prefix+id) {
			id += fmt.Sprintf("-%d", index)
		}
		limitReached := info.LimitReached != nil && *info.LimitReached
		result = append(result, buildQuotaWindow(prefix+id, labelPrefix+label, window, limitReached, info.Allowed, observedAt))
	}
	return result
}

func hasWindowID(windows []QuotaWindow, id string) bool {
	for _, w := range windows {
		if w.ID == id {
			return true
		}
	}
	return false
}

func buildQuotaWindow(id, label string, window *usageWindow, limitReached bool, allowed *bool, observedAt time.Time) QuotaWindow {
	isLimitReached := limitReached || (allowed != nil && !*allowed)
	usedPercent := window.UsedPercent
	if usedPercent == nil && isLimitReached {
		v := 100.0
		usedPercent = &v
	}
	reset := resolveResetAtUTC(window, observedAt)
	resetLabel := "-"
	if reset != nil {
		// 相对时间依赖当前时刻（金样本不比对 ResetLabel，格式化另以固定跨度验证）。
		resetLabel = FormatResetLabel(reset.Sub(time.Now()))
	}
	return QuotaWindow{
		ID: id, Label: label, UsedPercent: usedPercent, ResetLabel: resetLabel,
		ResetAtUTC: reset, LimitWindowSeconds: window.LimitWindowSeconds,
	}
}

// resolveResetAtUTC 优先 reset_at 绝对时间戳，其次 observedAt+reset_after_seconds；无则 nil。
func resolveResetAtUTC(window *usageWindow, observedAt time.Time) *time.Time {
	if v := window.ResetAt; v != nil && *v > 0 {
		t := time.Unix(int64(*v), 0).UTC()
		return &t
	}
	if v := window.ResetAfterSeconds; v != nil && *v > 0 {
		t := observedAt.Add(time.Duration(*v * float64(time.Second)))
		return &t
	}
	return nil
}

func normalizePlanType(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "plus":
		return "Plus"
	case "team":
		return "Team"
	case "free":
		return "Free"
	case "pro":
		return "Pro"
	case "prolite", "pro_lite", "pro-lite":
		return "ProLite"
	}
	if strings.TrimSpace(raw) == "" {
		return "Unknown"
	}
	return strings.TrimSpace(raw)
}

// FormatResetLabel 对齐 QuotaResetLabelFormatter.Format：剩余时间 → 「2天3小时后重置」。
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

// newGUIDN 32 位无连字符随机 GUID（.NET Guid.NewGuid().ToString("N")）。
func newGUIDN() string {
	b := make([]byte, 16)
	_, _ = crand.Read(b)
	return hex.EncodeToString(b)
}

// newGUIDD 带连字符 GUID（D 格式，小写；.NET Guid.NewGuid().ToString("D")）。
func newGUIDD() string {
	b := make([]byte, 16)
	_, _ = crand.Read(b)
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}
