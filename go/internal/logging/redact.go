package logging

import (
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// IsSensitiveHeader 判断请求头名称是否为凭据或敏感头（大小写不敏感）。
func IsSensitiveHeader(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "authorization",
		"proxy-authorization",
		"x-api-key",
		"x-goog-api-key",
		"api-key",
		"x-auth-token",
		"cookie",
		"set-cookie",
		"x-aitool-api-key":
		return true
	default:
		return false
	}
}

// RedactHeaderValue 对敏感请求头或常见令牌前缀做脱敏处理。
func RedactHeaderValue(name, value string) string {
	if IsSensitiveHeader(name) {
		return "[REDACTED]"
	}
	trimmed := strings.TrimSpace(value)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "bearer ") ||
		strings.HasPrefix(trimmed, "sk-") ||
		strings.HasPrefix(trimmed, "AIza") {
		return "[REDACTED]"
	}
	return value
}

// HeaderNames 返回去重并排序后的请求头名称列表（绝不包含任何值）。
func HeaderNames(h http.Header) []string {
	if len(h) == 0 {
		return nil
	}
	names := make([]string, 0, len(h))
	for k := range h {
		names = append(names, k)
	}
	sort.Strings(names)
	return names
}

// SafeHost 仅提取 URL 的 host（剥离 userinfo、path 与 query 参数），解析失败返回空串。
func SafeHost(rawURL string) string {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	return u.Host
}
