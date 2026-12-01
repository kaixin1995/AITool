package analytics

import (
	"math"
	"sort"
	"strings"
)

// PercentileResult 延迟百分位结果（nearest-rank 规则）。
type PercentileResult struct {
	P50         float64 `json:"p50"`
	P95         float64 `json:"p95"`
	P99         float64 `json:"p99"`
	SampleCount int     `json:"sampleCount"`
}

// CalculatePercentiles 过滤负数与非有限数后计算 nearest-rank P50/P95/P99。
func CalculatePercentiles(values []float64) PercentileResult {
	valid := make([]float64, 0, len(values))
	for _, v := range values {
		if v >= 0 && !math.IsNaN(v) && !math.IsInf(v, 0) {
			valid = append(valid, v)
		}
	}
	if len(valid) == 0 {
		return PercentileResult{}
	}
	sort.Float64s(valid)
	pick := func(p float64) float64 {
		rank := int(math.Ceil(p * float64(len(valid))))
		if rank < 1 {
			rank = 1
		}
		if rank > len(valid) {
			rank = len(valid)
		}
		return valid[rank-1]
	}
	return PercentileResult{
		P50:         pick(0.50),
		P95:         pick(0.95),
		P99:         pick(0.99),
		SampleCount: len(valid),
	}
}

// ClassifyError 对失败请求做稳定归类（成功返回 ""）。
func ClassifyError(status string, httpStatus *int, errMsg string, isStreamInterrupted bool) string {
	code := 0
	if httpStatus != nil {
		code = *httpStatus
	}
	if strings.EqualFold(status, "success") || (code >= 200 && code < 300 && !strings.EqualFold(status, "fail")) {
		return ""
	}
	if containsAny(errMsg, "reply_loop:") {
		return "reply-loop"
	}
	if isStreamInterrupted || containsAny(errMsg, "stream interrupted", "stream-interrupted") {
		return "stream-interrupted"
	}
	if code == 408 || containsAny(errMsg, "timeout", "timed out", "deadline exceeded") {
		return "timeout"
	}
	if code == 401 || containsAny(errMsg, "authentication", "unauthorized", "invalid api key", "invalid token") {
		return "authentication"
	}
	if code == 429 || containsAny(errMsg, "rate limit", "rate-limit", "ratelimit", "too many requests") {
		return "rate-limit"
	}
	if code == 404 && containsAny(errMsg, "item") && containsAny(errMsg, "not found", "not persisted", "has expired") {
		return "upstream-reference-not-found"
	}
	if code == 404 || containsAny(errMsg, "model not found", "model-not-found", "model_not_found") {
		return "model-not-found"
	}
	if (code >= 500 && code <= 599) || containsAny(errMsg, "upstream") {
		return "upstream-error"
	}
	if containsAny(errMsg, "network", "connection", "socket", "dns", "name resolution", "no such host") || code == 0 {
		return "network-error"
	}
	return "other"
}

func containsAny(s string, keywords ...string) bool {
	if strings.TrimSpace(s) == "" {
		return false
	}
	low := strings.ToLower(s)
	for _, kw := range keywords {
		if strings.Contains(low, kw) {
			return true
		}
	}
	return false
}
