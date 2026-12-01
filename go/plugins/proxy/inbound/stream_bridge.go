package inbound

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

const maxCapturedStreamBytes = 128 * 1024

type streamOutcome struct {
	Result               proxycore.ForwardResult
	CanFallback          bool
	ReferenceFault       *ReferenceGuardError
	CompletedID          string
	CompletedOut         string
	BytesWritten         int64
	UpstreamResponseBody string
	ClientResponseBody   string
}

func appendCapturedChunk(sb *strings.Builder, truncated *bool, chunk string) {
	if chunk == "" || *truncated {
		return
	}
	rem := maxCapturedStreamBytes - sb.Len()
	if rem <= 0 {
		*truncated = true
		return
	}
	if len(chunk) <= rem {
		sb.WriteString(chunk)
		return
	}
	sb.WriteString(chunk[:rem])
	sb.WriteString("\n... [流式响应捕获截断：仅保留前 128 KiB]")
	*truncated = true
}

// sseIdleReader 包裹上游响应流，每次 Read 重置空闲读超时定时器。
type sseIdleReader struct {
	ctx  context.Context
	r    io.Reader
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
		return 0, s.ctx.Err()
	case <-timer.C:
		s.hit.Store(true)
		return 0, errors.New("upstream stream idle timeout")
	}
}

// bridgeSSEStream 消费上游 2xx SSE 流并桥接输出到本地 HTTP SSE（或 FrameEmitter）。
// 核心红线：首块客户端内容写出前保留 CanFallback；Responses 输出先过 ReferenceGuard 再写字节。
func bridgeSSEStream(
	ctx context.Context,
	w http.ResponseWriter,
	emitFrame func(sseBlock string) error,
	resp *http.Response,
	startTime time.Time,
	clientProtocol string,
	actualProtocol string,
	targetModel string,
	originalReqBody []byte,
	isCompletions bool,
	headBufferEnabled bool,
	idleTimeout time.Duration,
	converters *protocore.ConverterRegistry,
	refGuard ReferenceGuard,
	commitCtx *ReferenceCommitContext,
	captureBodies bool,
) (outcome streamOutcome) {
	var upstreamBuf, clientBuf strings.Builder
	var upstreamTrunc, clientTrunc bool
	defer func() {
		if captureBodies {
			outcome.UpstreamResponseBody = upstreamBuf.String()
			outcome.ClientResponseBody = clientBuf.String()
			if outcome.ClientResponseBody == "" {
				outcome.ClientResponseBody = outcome.UpstreamResponseBody
			}
		}
	}()

	outcome.Result = proxycore.ForwardResult{
		StatusCode:  resp.StatusCode,
		IsStreaming: true,
	}

	isPassthrough := strings.EqualFold(clientProtocol, actualProtocol)
	var session protocore.StreamSession
	if !isPassthrough && converters != nil && converters.NewStreamSession != nil {
		session = converters.NewStreamSession(clientProtocol, actualProtocol, targetModel, originalReqBody)
	}

	var headBuf *proxycore.SseHeadBuffer
	if headBufferEnabled {
		extended := strings.EqualFold(clientProtocol, "OpenAI") || strings.EqualFold(clientProtocol, "Responses")
		headBuf = proxycore.NewSseHeadBuffer(extended)
	}
	loopDetector := proxycore.NewReplyLoopDetector()

	flusher, _ := w.(http.Flusher)
	headerWritten := false

	writeBlock := func(block string) error {
		if block == "" {
			return nil
		}
		if captureBodies {
			appendCapturedChunk(&clientBuf, &clientTrunc, block)
		}
		// 客户端侧 SSE 块若为 Responses 事件，暴露前原子提交归属引用。
		if refGuard != nil && commitCtx != nil && strings.EqualFold(clientProtocol, "Responses") {
			if _, payload := parseSSEEventAndPayload(block); payload != "" && !strings.EqualFold(payload, "[DONE]") {
				if rerr := refGuard.CommitOutput(ctx, *commitCtx, payload, isPassthrough); rerr != nil {
					outcome.ReferenceFault = rerr
					return rerr
				}
				outcome.CompletedID, outcome.CompletedOut = captureCompletedResponse(payload, outcome.CompletedID, outcome.CompletedOut)
			}
		}
		if emitFrame != nil {
			if err := emitFrame(block); err != nil {
				return err
			}
			outcome.BytesWritten += int64(len(block))
			outcome.Result.HasStartedStreaming = true
			return nil
		}
		if w != nil {
			if !headerWritten {
				w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
				w.Header().Set("Cache-Control", "no-cache")
				w.Header().Set("Connection", "keep-alive")
				w.Header().Set("X-Accel-Buffering", "no")
				w.WriteHeader(http.StatusOK)
				headerWritten = true
			}
			if _, err := io.WriteString(w, block); err != nil {
				return err
			}
			if flusher != nil {
				flusher.Flush()
			}
			outcome.BytesWritten += int64(len(block))
			outcome.Result.HasStartedStreaming = true
		}
		return nil
	}

	maybeRewriteCompletions := func(sseChunk string) string {
		if !isCompletions || converters == nil || converters.SSEBlockToCompletions == nil || sseChunk == "" {
			return sseChunk
		}
		var out strings.Builder
		norm := strings.ReplaceAll(sseChunk, "\r\n", "\n")
		for _, blk := range strings.Split(norm, "\n\n") {
			blk = strings.TrimSpace(blk)
			if blk == "" {
				continue
			}
			if conv := converters.SSEBlockToCompletions(blk); conv != "" {
				out.WriteString(conv)
				if !strings.HasSuffix(conv, "\n\n") {
					out.WriteString("\n\n")
				}
			}
		}
		return out.String()
	}

	deliverChunk := func(sseText string) error {
		if sseText == "" {
			return nil
		}
		sseText = maybeRewriteCompletions(sseText)
		if !strings.HasSuffix(sseText, "\n\n") {
			if strings.HasSuffix(sseText, "\n") {
				sseText += "\n"
			} else {
				sseText += "\n\n"
			}
		}
		if headBuf != nil && !headBuf.Released() {
			if headBuf.TryHold(sseText) {
				return nil
			}
			for _, held := range headBuf.Drain() {
				if err := writeBlock(held); err != nil {
					return err
				}
			}
		}
		return writeBlock(sseText)
	}

	idleReader := &sseIdleReader{ctx: ctx, r: resp.Body, idle: idleTimeout}
	reader := bufio.NewReaderSize(idleReader, 16*1024)
	var blockLines []string
	var firstTokenAt time.Time
	doneSent := false
	seenDataBlock := false

	processRawBlock := func(rawBlock string) error {
		if captureBodies && strings.TrimSpace(rawBlock) != "" {
			appendCapturedChunk(&upstreamBuf, &upstreamTrunc, rawBlock+"\n\n")
		}
		evName, payload := parseSSEEventAndPayload(rawBlock)
		if payload == "" {
			return nil
		}
		if firstTokenAt.IsZero() {
			firstTokenAt = time.Now()
		}
		seenDataBlock = true
		if strings.EqualFold(payload, "[DONE]") {
			if session != nil && !session.Completed() {
				if comp := session.Complete(); comp != "" {
					if err := deliverChunk(comp); err != nil {
						return err
					}
				}
			}
			if !strings.EqualFold(clientProtocol, "Anthropic") && !strings.EqualFold(clientProtocol, "Responses") {
				if err := deliverChunk("data: [DONE]\n\n"); err != nil {
					return err
				}
				doneSent = true
			}
			return nil
		}

		// 检查死循环重复推理/输出
		if loopDetector.Observe(payload) {
			return errors.New("upstream reply loop detected")
		}

		// 检测上游 SSE Error 事件在首字节前触发可回退（直通与跨协议均生效）
		if outcome.BytesWritten == 0 && looksLikeSSEErrorPayload(payload) {
			outcome.CanFallback = true
			return errors.New("upstream sse error before content")
		}

		// 统一从上游原始事件提取规范化用量（直通与跨协议口径完全一致，避免 OpenAI/Responses 缓存 token 双算）
		if in, cached, out, ok := proxycore.ExtractUsageFromChunk([]byte(payload), actualProtocol); ok {
			if in > outcome.Result.InputTokens {
				outcome.Result.InputTokens = in
			}
			if cached > outcome.Result.CachedTokens {
				outcome.Result.CachedTokens = cached
			}
			if out > outcome.Result.OutputTokens {
				outcome.Result.OutputTokens = out
			}
		}

		if isPassthrough {
			return deliverChunk(rawBlock + "\n\n")
		}

		if session == nil {
			return deliverChunk(rawBlock + "\n\n")
		}
		converted := session.Feed(evName, payload)
		if session.ConversionFailed() && outcome.BytesWritten == 0 {
			outcome.CanFallback = true
			return errors.New("stream protocol conversion failed")
		}
		if outcome.Result.InputTokens == 0 && outcome.Result.CachedTokens == 0 && outcome.Result.OutputTokens == 0 {
			if in, cached, out := session.Usage(); in > 0 || cached > 0 || out > 0 {
				outcome.Result.InputTokens = in
				outcome.Result.CachedTokens = cached
				outcome.Result.OutputTokens = out
			}
		}
		if converted != "" {
			if err := deliverChunk(converted); err != nil {
				return err
			}
			if strings.Contains(converted, "data: [DONE]") {
				doneSent = true
			}
		}
		return nil
	}

	var readErr error
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if len(blockLines) > 0 {
					if perr := processRawBlock(strings.Join(blockLines, "\n")); perr != nil {
						readErr = perr
						break
					}
					blockLines = blockLines[:0]
				}
			} else {
				blockLines = append(blockLines, trimmed)
			}
		}
		if err != nil {
			if len(blockLines) > 0 && readErr == nil {
				if perr := processRawBlock(strings.Join(blockLines, "\n")); perr != nil {
					readErr = perr
				}
			}
			if err != io.EOF && readErr == nil {
				readErr = err
			}
			break
		}
	}

	now := time.Now()
	outcome.Result.TotalDurationMs = maxMs(now.Sub(startTime))
	if !firstTokenAt.IsZero() {
		outcome.Result.FirstTokenMs = maxMs(firstTokenAt.Sub(startTime))
		outcome.Result.StreamDurationMs = maxMs(now.Sub(firstTokenAt))
	}

	if ctx.Err() != nil {
		outcome.Result.IsCanceled = true
		outcome.Result.ErrorMessage = ctx.Err().Error()
		outcome.CanFallback = false
		return outcome
	}
	if outcome.ReferenceFault != nil {
		outcome.Result.Success = false
		outcome.Result.ErrorMessage = outcome.ReferenceFault.Error()
		outcome.CanFallback = outcome.BytesWritten == 0
		return outcome
	}
	if readErr != nil || idleReader.hit.Load() {
		outcome.Result.IsStreamInterrupted = seenDataBlock && outcome.BytesWritten > 0
		if readErr != nil {
			outcome.Result.ErrorMessage = readErr.Error()
		} else {
			outcome.Result.ErrorMessage = "upstream stream idle timeout"
		}
		outcome.CanFallback = outcome.BytesWritten == 0
		if outcome.BytesWritten > 0 && !doneSent && w != nil && emitFrame == nil {
			proxycore.TryWriteTerminator(w, ctx.Err() != nil, "data: [DONE]\n\n", proxycore.DefaultWriteBudget)
		}
		return outcome
	}

	// 正常收尾：先刷 session Complete，再放行蓄流缓冲
	if session != nil && !session.Completed() {
		if tail := session.Complete(); tail != "" {
			if err := deliverChunk(tail); err != nil {
				outcome.Result.ErrorMessage = err.Error()
				outcome.CanFallback = outcome.BytesWritten == 0
				return outcome
			}
		}
		if in, cached, out := session.Usage(); in > 0 || cached > 0 || out > 0 {
			outcome.Result.InputTokens = in
			outcome.Result.CachedTokens = cached
			outcome.Result.OutputTokens = out
		}
	}
	if headBuf != nil && !headBuf.Released() {
		headBuf.Release()
		for _, held := range headBuf.Drain() {
			if err := writeBlock(held); err != nil {
				outcome.Result.ErrorMessage = err.Error()
				return outcome
			}
		}
	}

	if outcome.BytesWritten == 0 && !seenDataBlock {
		outcome.CanFallback = true
		outcome.Result.ErrorMessage = "upstream returned empty stream"
		return outcome
	}

	if w != nil && emitFrame == nil && !strings.EqualFold(clientProtocol, "Anthropic") && !strings.EqualFold(clientProtocol, "Responses") {
		proxycore.EnsureSSEClosed(w, ctx.Err() != nil, doneSent, "")
	}

	outcome.Result.Success = true
	return outcome
}

func parseSSEEventAndPayload(block string) (eventName, payload string) {
	norm := strings.ReplaceAll(block, "\r\n", "\n")
	var dataParts []string
	for _, line := range strings.Split(norm, "\n") {
		switch {
		case strings.HasPrefix(line, "event:"):
			eventName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		case strings.HasPrefix(line, "data:"):
			dataParts = append(dataParts, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	payload = strings.Join(dataParts, "\n")
	return eventName, payload
}

func captureCompletedResponse(payloadJSON, prevID, prevOut string) (string, string) {
	var root map[string]any
	if json.Unmarshal([]byte(payloadJSON), &root) != nil || root == nil {
		return prevID, prevOut
	}
	typ, _ := root["type"].(string)
	if typ != "response.completed" {
		return prevID, prevOut
	}
	resp, ok := root["response"].(map[string]any)
	if !ok {
		return prevID, prevOut
	}
	id, _ := resp["id"].(string)
	if id == "" {
		id = prevID
	}
	outBytes, err := json.Marshal(resp["output"])
	outStr := prevOut
	if err == nil && len(outBytes) > 0 && string(outBytes) != "null" {
		outStr = string(outBytes)
	}
	return id, outStr
}

func looksLikeSSEErrorPayload(payload string) bool {
	var root map[string]any
	if json.Unmarshal([]byte(payload), &root) != nil || root == nil {
		return false
	}
	if t, _ := root["type"].(string); strings.EqualFold(t, "error") || strings.EqualFold(t, "response.failed") {
		return true
	}
	if _, hasErr := root["error"]; hasErr {
		if _, hasChoices := root["choices"]; !hasChoices {
			if _, hasResp := root["response"]; !hasResp {
				return true
			}
		}
	}
	return false
}

func extractWebSocketPayloadsFromSSE(sseText string) []string {
	if strings.TrimSpace(sseText) == "" {
		return nil
	}
	var out []string
	norm := strings.ReplaceAll(sseText, "\r\n", "\n")
	for _, blk := range strings.Split(norm, "\n\n") {
		blk = strings.TrimSpace(blk)
		if blk == "" {
			continue
		}
		_, payload := parseSSEEventAndPayload(blk)
		if payload == "" || strings.EqualFold(payload, "[DONE]") {
			continue
		}
		out = append(out, payload)
	}
	return out
}

func maxMs(d time.Duration) int64 {
	if d <= 0 {
		return 1
	}
	if ms := d.Milliseconds(); ms >= 1 {
		return ms
	}
	return 1
}
