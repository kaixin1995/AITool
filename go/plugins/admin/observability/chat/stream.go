package chat

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

const (
	maxSSELineBytes    = 1024 * 1024
	maxSSEBlockBytes   = 2 * 1024 * 1024
	maxChatOutputBytes = 8 * 1024 * 1024
	maxStreamLifetime  = 30 * time.Minute
)

// streamParseResult 单路流式转发解析汇总（对齐 .NET ChatStreamForwardResult）。
type streamParseResult struct {
	Success             bool
	HadAnyContent       bool
	Content             string
	ReasoningContent    string
	InputTokens         int64
	CachedTokens        int64
	OutputTokens        int64
	FirstTokenLatencyMs int
	TotalDurationMs     int
	ErrorMessage        string
	StatusCode          int
	ResponseBodySummary string
}

type sseIdleReader struct {
	ctx  context.Context
	r    io.ReadCloser
	idle time.Duration
	hit  atomic.Bool
}

func (s *sseIdleReader) Read(p []byte) (int, error) {
	if s.idle <= 0 {
		return s.r.Read(p)
	}
	type readRes struct {
		n   int
		err error
	}
	ch := make(chan readRes, 1)
	go func() {
		n, err := s.r.Read(p)
		ch <- readRes{n, err}
	}()
	timer := time.NewTimer(s.idle)
	defer timer.Stop()
	select {
	case res := <-ch:
		return res.n, res.err
	case <-s.ctx.Done():
		_ = s.r.Close()
		return 0, s.ctx.Err()
	case <-timer.C:
		s.hit.Store(true)
		_ = s.r.Close()
		return 0, errors.New("upstream stream idle timeout")
	}
}

type sseProcessState struct {
	firstTokenMs  int
	inputTokens   int64
	cachedTokens  int64
	outputTokens  int64
	hadAnyContent bool
	sawDone       bool
	content       strings.Builder
	reasoning     strings.Builder
}

// consumeUpstreamStream 解析上游 SSE 流并实时回调 token / reasoning 增量。
func consumeUpstreamStream(
	ctx context.Context,
	resp *http.Response,
	actualProto string,
	targetModel string,
	requestBody []byte,
	idleTimeoutSeconds int,
	sessionFn StreamSessionFactory,
	onContent func(string),
	onReasoning func(string),
) streamParseResult {
	start := time.Now()
	if idleTimeoutSeconds <= 0 {
		idleTimeoutSeconds = 60
	}
	idleBudget := time.Duration(idleTimeoutSeconds) * time.Second
	lifeCtx, lifeCancel := context.WithTimeout(ctx, maxStreamLifetime)
	defer lifeCancel()

	idleReader := &sseIdleReader{ctx: lifeCtx, r: resp.Body, idle: idleBudget}
	reader := bufio.NewReaderSize(idleReader, 64*1024)

	var session StreamSession
	if !strings.EqualFold(actualProto, "OpenAI") && !strings.EqualFold(actualProto, "Anthropic") && sessionFn != nil {
		session = sessionFn("OpenAI", actualProto, targetModel, requestBody)
	}

	var st sseProcessState
	var currentEvent string
	var dataLines []string
	var dataLen int

	processBlock := func() (bool, error) {
		if len(dataLines) == 0 {
			currentEvent = ""
			dataLen = 0
			return false, nil
		}
		done := processSSEBlock(
			actualProto, currentEvent, dataLines, start, session, &st, onContent, onReasoning,
		)
		currentEvent = ""
		dataLines = dataLines[:0]
		dataLen = 0
		return done, nil
	}

	for !st.sawDone {
		lineBytes, isPrefix, err := readSSELine(reader, maxSSELineBytes)
		if isPrefix {
			return streamParseResult{
				StatusCode:      resp.StatusCode,
				TotalDurationMs: int(msSince(start)),
				ErrorMessage:    "Admin chat stream line exceeded bounded size.",
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				if len(lineBytes) > 0 {
					line := strings.TrimRight(string(lineBytes), "\r")
					switch {
					case strings.HasPrefix(strings.ToLower(line), "event:"):
						currentEvent = strings.TrimSpace(line[6:])
					case strings.HasPrefix(strings.ToLower(line), "data:"):
						val := strings.TrimLeft(line[5:], " ")
						dataLines = append(dataLines, val)
						dataLen += len(val)
					}
				}
				break
			}
			if ctx.Err() != nil {
				return streamParseResult{
					StatusCode:      resp.StatusCode,
					TotalDurationMs: int(msSince(start)),
					ErrorMessage:    ctx.Err().Error(),
				}
			}
			msg := err.Error()
			if idleReader.hit.Load() {
				msg = fmt.Sprintf("Request timed out after %ds: %s", idleTimeoutSeconds, err.Error())
			}
			return streamParseResult{
				Success:             false,
				HadAnyContent:       st.hadAnyContent,
				Content:             st.content.String(),
				ReasoningContent:    st.reasoning.String(),
				InputTokens:         st.inputTokens,
				CachedTokens:        st.cachedTokens,
				OutputTokens:        st.outputTokens,
				FirstTokenLatencyMs: st.firstTokenMs,
				TotalDurationMs:     int(msSince(start)),
				StatusCode:          resp.StatusCode,
				ErrorMessage:        msg,
			}
		}

		line := strings.TrimRight(string(lineBytes), "\r")
		if len(line) == 0 {
			_, _ = processBlock()
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "event:") {
			currentEvent = strings.TrimSpace(line[6:])
			continue
		}
		if strings.HasPrefix(strings.ToLower(line), "data:") {
			val := strings.TrimLeft(line[5:], " ")
			dataLen += len(val)
			if dataLen > maxSSEBlockBytes || st.content.Len()+st.reasoning.Len() > maxChatOutputBytes {
				return streamParseResult{
					StatusCode:      resp.StatusCode,
					TotalDurationMs: int(msSince(start)),
					ErrorMessage:    "Admin chat stream exceeded its bounded response size.",
				}
			}
			dataLines = append(dataLines, val)
		}
	}

	if !st.sawDone && len(dataLines) > 0 {
		_, _ = processBlock()
	}

	if session != nil {
		if !session.Completed() {
			if rem := session.Complete(); rem != "" {
				consumeOpenAISSEText(rem, start, &st, onContent, onReasoning)
			}
		}
		in, cached, out := session.Usage()
		st.inputTokens = max64(st.inputTokens, in)
		st.cachedTokens = max64(st.cachedTokens, cached)
		st.outputTokens = max64(st.outputTokens, out)
		if session.Completed() {
			st.sawDone = true
		}
	}

	summary := fmt.Sprintf("[SSE streaming] content=%d chars, reasoning=%d chars, input=%d, output=%d",
		st.content.Len(), st.reasoning.Len(), st.inputTokens, st.outputTokens)
	success := st.sawDone || st.hadAnyContent || st.content.Len() > 0 || st.reasoning.Len() > 0
	errMsg := ""
	if !st.hadAnyContent && !success {
		errMsg = "上游未返回可用内容"
	}
	return streamParseResult{
		Success:             success,
		HadAnyContent:       st.hadAnyContent,
		Content:             st.content.String(),
		ReasoningContent:    st.reasoning.String(),
		InputTokens:         st.inputTokens,
		CachedTokens:        st.cachedTokens,
		OutputTokens:        st.outputTokens,
		FirstTokenLatencyMs: st.firstTokenMs,
		TotalDurationMs:     int(msSince(start)),
		StatusCode:          resp.StatusCode,
		ErrorMessage:        errMsg,
		ResponseBodySummary: summary,
	}
}

func readSSELine(r *bufio.Reader, limit int) ([]byte, bool, error) {
	var buf []byte
	for {
		part, isPrefix, err := r.ReadLine()
		if len(part) > 0 {
			if len(buf)+len(part) > limit {
				return nil, true, nil
			}
			buf = append(buf, part...)
		}
		if err != nil {
			return buf, false, err
		}
		if !isPrefix {
			return buf, false, nil
		}
	}
}

func processSSEBlock(
	actualProto string,
	eventName string,
	dataLines []string,
	start time.Time,
	session StreamSession,
	st *sseProcessState,
	onContent func(string),
	onReasoning func(string),
) bool {
	if len(dataLines) == 0 {
		return false
	}
	data := strings.Join(dataLines, "\n")
	if strings.TrimSpace(data) == "[DONE]" {
		st.sawDone = true
		return true
	}

	if session != nil {
		converted := session.Feed(eventName, data)
		if converted != "" {
			consumeOpenAISSEText(converted, start, st, onContent, onReasoning)
		}
		if session.Completed() {
			st.sawDone = true
			return true
		}
		return false
	}

	var root map[string]any
	if json.Unmarshal([]byte(data), &root) != nil || root == nil {
		return false // 保活帧或非 JSON 块，直接跳过
	}

	if strings.EqualFold(actualProto, "Anthropic") {
		if eventName == "" {
			if t, ok := root["type"].(string); ok {
				eventName = t
			}
		}
		processAnthropicEvent(eventName, root, start, st, onContent, onReasoning)
		return false
	}

	processOpenAIRoot(root, start, st, onContent, onReasoning)
	return false
}

func consumeOpenAISSEText(sseText string, start time.Time, st *sseProcessState, onContent, onReasoning func(string)) {
	norm := strings.ReplaceAll(sseText, "\r\n", "\n")
	for _, rawLine := range strings.Split(norm, "\n") {
		line := strings.TrimSpace(rawLine)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" {
			continue
		}
		if strings.EqualFold(payload, "[DONE]") {
			st.sawDone = true
			return
		}
		var root map[string]any
		if json.Unmarshal([]byte(payload), &root) != nil || root == nil {
			continue
		}
		processOpenAIRoot(root, start, st, onContent, onReasoning)
	}
}

func processAnthropicEvent(eventName string, root map[string]any, start time.Time, st *sseProcessState, onContent, onReasoning func(string)) {
	switch eventName {
	case "message_start":
		if msg, ok := root["message"].(map[string]any); ok {
			if usage, ok := msg["usage"].(map[string]any); ok {
				inTokens := jsonInt64(usage["input_tokens"], st.inputTokens)
				cached := jsonInt64(usage["cache_read_input_tokens"], 0) + jsonInt64(usage["cache_creation_input_tokens"], 0)
				st.inputTokens = max64(0, inTokens-cached)
				st.cachedTokens = cached
				st.outputTokens = jsonInt64(usage["output_tokens"], st.outputTokens)
			}
		}
	case "message_delta":
		if usage, ok := root["usage"].(map[string]any); ok {
			st.outputTokens = jsonInt64(usage["output_tokens"], st.outputTokens)
		}
	case "content_block_delta":
		delta, ok := root["delta"].(map[string]any)
		if !ok {
			return
		}
		dt, _ := delta["type"].(string)
		if strings.EqualFold(dt, "thinking_delta") {
			chunk := extractMapTextRaw(delta, "thinking", "text", "content")
			if strings.TrimSpace(chunk) != "" || chunk != "" {
				emitReasoning(chunk, start, st, onReasoning)
			}
			return
		}
		chunk := extractMapTextRaw(delta, "text", "content")
		if chunk != "" {
			emitContent(chunk, start, st, onContent)
		}
	}
}

func processOpenAIRoot(root map[string]any, start time.Time, st *sseProcessState, onContent, onReasoning func(string)) {
	if usage, ok := root["usage"].(map[string]any); ok && usage != nil {
		inTokens := jsonInt64(usage["prompt_tokens"], st.inputTokens)
		outTokens := jsonInt64(usage["completion_tokens"], st.outputTokens)
		cached := st.cachedTokens
		if details, ok := usage["prompt_tokens_details"].(map[string]any); ok {
			cached = jsonInt64(details["cached_tokens"], cached)
		}
		st.inputTokens = max64(0, inTokens-cached)
		st.cachedTokens = cached
		st.outputTokens = outTokens
	}
	choices, ok := root["choices"].([]any)
	if !ok || len(choices) == 0 {
		return
	}
	first, ok := choices[0].(map[string]any)
	if !ok {
		return
	}
	delta, ok := first["delta"].(map[string]any)
	if !ok {
		return
	}
	if reasoningChunk := extractReasoningFromMap(delta); strings.TrimSpace(reasoningChunk) != "" {
		emitReasoning(reasoningChunk, start, st, onReasoning)
	}
	if contentChunk := extractDeltaContent(delta); contentChunk != "" {
		emitContent(contentChunk, start, st, onContent)
	}
}

func emitContent(chunk string, start time.Time, st *sseProcessState, cb func(string)) {
	if chunk == "" {
		return
	}
	if st.firstTokenMs == 0 {
		st.firstTokenMs = int(msSince(start))
	}
	st.content.WriteString(chunk)
	st.hadAnyContent = true
	if cb != nil {
		cb(chunk)
	}
}

func emitReasoning(chunk string, start time.Time, st *sseProcessState, cb func(string)) {
	if chunk == "" {
		return
	}
	if st.firstTokenMs == 0 {
		st.firstTokenMs = int(msSince(start))
	}
	st.reasoning.WriteString(chunk)
	st.hadAnyContent = true
	if cb != nil {
		cb(chunk)
	}
}

func jsonInt64(v any, fallback int64) int64 {
	switch x := v.(type) {
	case float64:
		return int64(x)
	case int64:
		return x
	case int:
		return int64(x)
	case json.Number:
		if n, err := x.Int64(); err == nil {
			return n
		}
	case string:
		if n, err := strconv.ParseInt(strings.TrimSpace(x), 10, 64); err == nil {
			return n
		}
	}
	return fallback
}

func max64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}

func msSince(t time.Time) int64 {
	d := time.Since(t).Milliseconds()
	if d < 0 {
		return 0
	}
	return d
}
