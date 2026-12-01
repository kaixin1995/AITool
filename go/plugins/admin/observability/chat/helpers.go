package chat

import (
	"crypto/rand"
	"encoding/hex"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

func buildSuccessResult(
	requestID string,
	content string,
	reasoningContent string,
	reasoningEnabled bool,
	isStreaming bool,
	res *TargetOutcome,
	attempts []ChatAttemptResult,
	durationMs int64,
) ChatSendResult {
	var inTok, cachedTok, outTok, ftMs, totMs int
	if res != nil {
		inTok = int(res.InputTokens)
		cachedTok = int(res.CachedTokens)
		outTok = int(res.OutputTokens)
		ftMs = int(res.FirstTokenMs)
		totMs = int(res.TotalDurationMs)
	}
	return ChatSendResult{
		Success:             true,
		RequestID:           &requestID,
		Content:             content,
		ReasoningContent:    reasoningContent,
		DurationMs:          durationMs,
		ReasoningEnabled:    reasoningEnabled,
		IsStreaming:         isStreaming,
		InputTokens:         inTok,
		CachedTokens:        cachedTok,
		OutputTokens:        outTok,
		TotalTokens:         inTok + cachedTok + outTok,
		FirstTokenLatencyMs: ftMs,
		TotalDurationMs:     totMs,
		Attempts:            attempts,
	}
}

func buildAttemptResult(
	attemptIndex int,
	siteName string,
	attemptedModel string,
	siteModelName string,
	res *TargetOutcome,
	isFinalResult bool,
	requestBody string,
	responseBody string,
) ChatAttemptResult {
	status := "fail"
	var errMsg string
	var isStreaming bool
	var inTok, cachedTok, outTok, ftMs, totMs int
	if res != nil {
		if res.Success {
			status = "success"
		}
		errMsg = res.ErrorMessage
		isStreaming = res.IsStreaming
		inTok = int(res.InputTokens)
		cachedTok = int(res.CachedTokens)
		outTok = int(res.OutputTokens)
		ftMs = int(res.FirstTokenMs)
		totMs = int(res.TotalDurationMs)
	}
	return ChatAttemptResult{
		AttemptIndex:        attemptIndex,
		SiteName:            siteName,
		AttemptedModel:      attemptedModel,
		SiteModelName:       siteModelName,
		Status:              status,
		ErrorMessage:        errMsg,
		IsFinalResult:       isFinalResult,
		IsStreaming:         isStreaming,
		InputTokens:         inTok,
		CachedTokens:        cachedTok,
		OutputTokens:        outTok,
		TotalTokens:         inTok + cachedTok + outTok,
		FirstTokenLatencyMs: ftMs,
		TotalDurationMs:     totMs,
		RequestBody:         requestBody,
		ResponseBody:        responseBody,
	}
}

func buildUsageLog(
	requestID string,
	proto string,
	forwardingMode *string,
	requestModel string,
	attemptedModel string,
	siteID string,
	success bool,
	source string,
	retryCount int,
	rateLimitRetries int,
	attemptIndex int,
	isFinal bool,
	fallbackTriggered bool,
	errMsg string,
	statusCode int,
	inTok, cachedTok, outTok int64,
	isStreaming bool,
	ftMs, streamMs, totMs int64,
	enableReasoning bool,
	reasoningEffort string,
	now time.Time,
) *domain.ProxyUsageLog {
	status := "fail"
	msg := errMsg
	if success {
		status = "success"
		msg = ""
	}
	var httpCode *int
	if statusCode > 0 {
		sc := statusCode
		httpCode = &sc
	}
	effort := ""
	if enableReasoning {
		effort = NormalizeReasoningEffort(reasoningEffort)
	}
	return &domain.ProxyUsageLog{
		Id:                  newGUID(),
		RequestId:           requestID,
		AccessKeyId:         emptyGUID,
		ProtocolType:        proto,
		ForwardingMode:      forwardingMode,
		RequestModel:        requestModel,
		AttemptedModel:      attemptedModel,
		TargetSiteId:        siteID,
		Status:              status,
		Source:              source,
		RetryCount:          retryCount,
		RateLimitRetries:    rateLimitRetries,
		AttemptIndex:        attemptIndex,
		IsFinalResult:       isFinal,
		FallbackTriggered:   fallbackTriggered,
		ErrorMessage:        msg,
		HttpStatusCode:      httpCode,
		InputTokens:         int(inTok),
		CachedTokens:        int(cachedTok),
		OutputTokens:        int(outTok),
		TotalTokens:         int(inTok + cachedTok + outTok),
		IsStreaming:         isStreaming,
		FirstTokenLatencyMs: int(ftMs),
		StreamDurationMs:    int(streamMs),
		TotalDurationMs:     int(totMs),
		ReasoningEffort:     effort,
		RequestedAt:         domain.NewDbTime(now),
	}
}

func boolRetry(success bool, attemptIndex int) int {
	if success {
		if attemptIndex > 0 {
			return attemptIndex - 1
		}
		return 0
	}
	return attemptIndex
}

func emitErr(cb StreamCallbacks, msg string, attempts []ChatAttemptResult) {
	if cb.OnError != nil {
		cb.OnError(msg, attempts)
	}
}

func errChatResult(errMsg string, reasoningEnabled, isStreaming bool) ChatSendResult {
	return ChatSendResult{
		Success:          false,
		Error:            strPtr(errMsg),
		ReasoningEnabled: reasoningEnabled,
		IsStreaming:      isStreaming,
		Attempts:         []ChatAttemptResult{},
	}
}

func strPtr(s string) *string { return &s }

func newGUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b[:])
	return strings.ToLower(h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32])
}
