package proxycore

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// SSEErrorInfo 上游 SSE 流中捕获的结构化错误（如 Codex event: error / response.failed / Anthropic error）。
type SSEErrorInfo struct {
	Code              string
	Type              string
	Message           string
	StatusCode        int // 映射后的非 2xx HTTP 状态码（503 / 429 / 502 等）
	RetryAfterSeconds int
}

// FormattedMessage 返回保留真实错误码与说明的可读文本，供日志、冷却分类与客户端错误响应使用。
func (e *SSEErrorInfo) FormattedMessage() string {
	if e == nil {
		return ""
	}
	code := strings.TrimSpace(e.Code)
	typ := strings.TrimSpace(e.Type)
	msg := strings.TrimSpace(e.Message)
	switch {
	case code != "" && msg != "":
		if strings.Contains(strings.ToLower(msg), strings.ToLower(code)) {
			return msg
		}
		return code + ": " + msg
	case msg != "":
		if typ != "" && !strings.Contains(strings.ToLower(msg), strings.ToLower(typ)) {
			return typ + ": " + msg
		}
		return msg
	case code != "" && typ != "":
		return code + " (" + typ + ")"
	case code != "":
		return code
	case typ != "":
		return typ
	default:
		return "upstream sse error"
	}
}

// ErrorPayloadJSON 构造保留原始错误码与类型的标准错误 JSON 体（供首字节前截获 SSE 错误透传给客户端）。
func (e *SSEErrorInfo) ErrorPayloadJSON(anthropicFmt bool) []byte {
	if e == nil {
		return nil
	}
	msg := strings.TrimSpace(e.Message)
	if msg == "" {
		msg = e.FormattedMessage()
	}
	errType := strings.TrimSpace(e.Type)
	if errType == "" {
		switch e.StatusCode {
		case http.StatusTooManyRequests:
			errType = "rate_limit_error"
		case http.StatusPaymentRequired:
			errType = "insufficient_quota"
		case http.StatusUnauthorized:
			errType = "authentication_error"
		case http.StatusForbidden:
			errType = "permission_error"
		case http.StatusBadRequest, http.StatusUnprocessableEntity:
			errType = "invalid_request_error"
		case http.StatusServiceUnavailable, 529:
			if anthropicFmt {
				errType = "overloaded_error"
			} else {
				errType = "service_unavailable_error"
			}
		default:
			if anthropicFmt {
				errType = "api_error"
			} else {
				errType = "server_error"
			}
		}
	}
	if anthropicFmt {
		b, _ := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    errType,
				"message": msg,
			},
		})
		return b
	}
	errObj := map[string]any{
		"type":    errType,
		"message": msg,
	}
	code := strings.TrimSpace(e.Code)
	if code == "" && (e.StatusCode == http.StatusTooManyRequests || e.StatusCode == http.StatusPaymentRequired) && LooksLikeQuotaExhaustion(e.FormattedMessage()) {
		code = "insufficient_quota"
	}
	if code != "" {
		errObj["code"] = code
	}
	b, _ := json.Marshal(map[string]any{"error": errObj})
	return b
}

// ParseSSEErrorPayload 解析上游 SSE 单条事件载荷；命中错误事件时返回结构化详情与映射状态码。
// 兼容：
//  1. OpenAI/Codex: {"type":"error","error":{"code":"server_is_overloaded","type":"service_unavailable_error","message":"...","headers":{"retry-after":"343"}}}
//  2. Responses:    {"type":"response.failed","response":{"status":"failed","error":{"code":"...","message":"..."}}}
//  3. Anthropic:    {"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}
//  4. 通用错误帧:    {"error":{...}}（不含 choices 且不含非错误 response）
func ParseSSEErrorPayload(payload string) (*SSEErrorInfo, bool) {
	trimmed := strings.TrimSpace(payload)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return nil, false
	}
	var root map[string]any
	if json.Unmarshal([]byte(trimmed), &root) != nil || root == nil {
		return nil, false
	}

	rootType, _ := root["type"].(string)
	isExplicitErrorType := strings.EqualFold(rootType, "error") || strings.EqualFold(rootType, "response.failed")

	var errNode any
	if isExplicitErrorType {
		if v, ok := root["error"]; ok && v != nil {
			errNode = v
		} else if respObj, ok := root["response"].(map[string]any); ok && respObj != nil {
			if v, ok2 := respObj["error"]; ok2 && v != nil {
				errNode = v
			}
		}
	} else if v, ok := root["error"]; ok && v != nil {
		if _, hasChoices := root["choices"]; !hasChoices {
			if _, hasResp := root["response"]; !hasResp {
				errNode = v
			}
		}
	}

	if !isExplicitErrorType && errNode == nil {
		return nil, false
	}

	info := &SSEErrorInfo{}
	if errObj, ok := errNode.(map[string]any); ok && errObj != nil {
		info.Code = strings.TrimSpace(anyString(errObj["code"]))
		info.Type = strings.TrimSpace(anyString(errObj["type"]))
		info.Message = strings.TrimSpace(anyString(errObj["message"]))
		info.RetryAfterSeconds = extractSSEErrorRetryAfter(errObj, root)
		if sc := extractHTTPStatusFromMap(errObj); sc >= 400 && sc <= 599 {
			info.StatusCode = sc
		}
	} else if s, ok := errNode.(string); ok {
		info.Message = strings.TrimSpace(s)
	}
	if info.Message == "" {
		info.Message = strings.TrimSpace(anyString(root["message"]))
	}
	if info.Code == "" {
		info.Code = strings.TrimSpace(anyString(root["code"]))
	}
	if info.StatusCode == 0 {
		if sc := extractHTTPStatusFromMap(root); sc >= 400 && sc <= 599 {
			info.StatusCode = sc
		}
	}
	if info.StatusCode == 0 {
		info.StatusCode = classifySSEErrorStatus(info)
	}
	if info.RetryAfterSeconds == 0 {
		info.RetryAfterSeconds = extractSSEErrorRetryAfter(nil, root)
	}
	return info, true
}

func classifySSEErrorStatus(info *SSEErrorInfo) int {
	combined := strings.ToLower(strings.Join([]string{info.Code, info.Type, info.Message}, " "))
	switch {
	case LooksLikeServerOverloaded(combined):
		return http.StatusServiceUnavailable
	case LooksLikeQuotaExhaustion(combined) ||
		strings.Contains(combined, "rate_limit") ||
		strings.Contains(combined, "rate limit") ||
		strings.Contains(combined, "too_many_requests") ||
		strings.Contains(combined, "too many requests"):
		return http.StatusTooManyRequests
	case strings.Contains(combined, "authentication_error") ||
		strings.Contains(combined, "invalid_api_key") ||
		strings.Contains(combined, "unauthorized"):
		return http.StatusUnauthorized
	case strings.Contains(combined, "permission_error") ||
		strings.Contains(combined, "forbidden"):
		return http.StatusForbidden
	default:
		return http.StatusBadGateway
	}
}

func extractSSEErrorRetryAfter(errObj, root map[string]any) int {
	for _, m := range []map[string]any{errObj, root} {
		if m == nil {
			continue
		}
		if hdrs, ok := m["headers"].(map[string]any); ok && hdrs != nil {
			if s := extractRetryAfterFromHeadersMap(hdrs); s > 0 {
				return s
			}
		}
		if s := parsePositiveSeconds(m["retry_after"]); s > 0 {
			return s
		}
		if s := parsePositiveSeconds(m["resets_in_seconds"]); s > 0 {
			return s
		}
		if ms := parsePositiveFloat(m["retry_after_ms"]); ms > 0 {
			return int(math.Ceil(ms / 1000.0))
		}
	}
	return 0
}

func extractRetryAfterFromHeadersMap(hdrs map[string]any) int {
	var msFallback int
	for k, v := range hdrs {
		lk := strings.ToLower(strings.TrimSpace(k))
		switch lk {
		case "retry-after":
			if s := parsePositiveSeconds(v); s > 0 {
				return s
			}
			if strVal, ok := v.(string); ok {
				if t, err := http.ParseTime(strings.TrimSpace(strVal)); err == nil {
					if secs := int(math.Ceil(time.Until(t).Seconds())); secs > 0 {
						return secs
					}
				}
			}
		case "retry-after-ms":
			if ms := parsePositiveFloat(v); ms > 0 {
				msFallback = int(math.Ceil(ms / 1000.0))
			}
		}
	}
	return msFallback
}

func extractHTTPStatusFromMap(m map[string]any) int {
	if m == nil {
		return 0
	}
	for _, k := range []string{"status", "status_code", "http_status"} {
		if v, ok := m[k]; ok {
			if s := parsePositiveSeconds(v); s >= 400 && s <= 599 {
				return s
			}
		}
	}
	return 0
}

func parsePositiveSeconds(v any) int {
	f := parsePositiveFloat(v)
	if f <= 0 {
		return 0
	}
	return int(math.Ceil(f))
}

func parsePositiveFloat(v any) float64 {
	switch x := v.(type) {
	case float64:
		if x > 0 {
			return x
		}
	case int:
		if x > 0 {
			return float64(x)
		}
	case int64:
		if x > 0 {
			return float64(x)
		}
	case string:
		s := strings.TrimSpace(x)
		if s == "" {
			return 0
		}
		if f, err := strconv.ParseFloat(s, 64); err == nil && f > 0 {
			return f
		}
	case json.Number:
		if f, err := x.Float64(); err == nil && f > 0 {
			return f
		}
	}
	return 0
}

func anyString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return s
	}
	return fmt.Sprint(v)
}
