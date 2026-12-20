package inbound

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"sync/atomic"
	"time"

	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/virtualizer"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
)

const maxCapturedStreamBytes = 2 * 1024 * 1024 // 放宽至 2 MiB，与磁盘缓存诊断抓包对齐

type streamOutcome struct {
	Result               proxycore.ForwardResult
	FailureStatusCode    int
	CanFallback          bool
	ClientWriteFailed    bool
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
	sb.WriteString("\n... [流式响应捕获截断：仅保留前 2 MiB]")
	*truncated = true
}

// sseIdleReader 包裹上游响应流，每次 Read 重置空闲读超时定时器；
// 超时或上下文取消时主动关闭上游 Body，促使阻塞读立即返回，防止 goroutine 泄漏。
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
	loopDetectionEnabled bool,
	extendedHeadBufferEnabled bool,
	idleTimeout time.Duration,
	converters *protocore.ConverterRegistry,
	refGuard ReferenceGuard,
	commitCtx *ReferenceCommitContext,
	captureBodies bool,
	virtSession *virtualizer.Session,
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
	var virtRewriter *virtualizer.StreamRewriter
	if virtSession != nil && virtSession.Active() {
		virtRewriter = virtSession.NewStreamRewriter()
	}

	var headBuf *proxycore.SseHeadBuffer
	if headBufferEnabled || extendedHeadBufferEnabled {
		extended := extendedHeadBufferEnabled ||
			(headBufferEnabled && (strings.EqualFold(clientProtocol, "OpenAI") || strings.EqualFold(clientProtocol, "Responses")))
		headBuf = proxycore.NewSseHeadBuffer(extended)
	}
	var loopDetector *proxycore.ReplyLoopDetector
	if loopDetectionEnabled {
		loopDetector = proxycore.NewReplyLoopDetector()
	}

	flusher, _ := w.(http.Flusher)
	headerWritten := false
	defer func() {
		if headerWritten || outcome.BytesWritten > 0 || outcome.ClientWriteFailed {
			outcome.CanFallback = false
		}
	}()

	writeBlock := func(block string) error {
		if block == "" {
			return nil
		}
		if captureBodies {
			appendCapturedChunk(&clientBuf, &clientTrunc, block)
		}
		// 客户端侧 SSE 块若为 Responses 事件，暴露前原子提交归属引用（跨协议转换单块可能含多个 SSE 事件，须逐事件提交）。
		if refGuard != nil && commitCtx != nil && strings.EqualFold(clientProtocol, "Responses") {
			for _, payload := range extractWebSocketPayloadsFromSSE(block) {
				if rerr := refGuard.CommitOutput(ctx, *commitCtx, payload, isPassthrough); rerr != nil {
					outcome.ReferenceFault = rerr
					return rerr
				}
			}
		}
		if emitFrame != nil {
			if err := emitFrame(block); err != nil {
				outcome.ClientWriteFailed = true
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
				outcome.ClientWriteFailed = true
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

	deliverFinalChunk := func(sseText string) error {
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

	deliverChunk := func(sseText string) error {
		if sseText == "" {
			return nil
		}
		if virtRewriter != nil {
			sseText = virtRewriter.FeedChunk(sseText)
			if sseText == "" {
				return nil
			}
		}
		return deliverFinalChunk(sseText)
	}

	idleReader := &sseIdleReader{ctx: ctx, r: resp.Body, idle: idleTimeout}
	reader := bufio.NewReaderSize(idleReader, 16*1024)
	var blockLines []string
	var firstTokenAt time.Time
	doneSent := false
	seenDataBlock := false
	receivedTerminator := false
	sawMidStreamError := false
	midStreamErrMsg := ""
	wsCollector := &wsOutputCollector{}
	var maxPromptTotal, maxCached, maxOut int64

	observeOut := func(sseChunk string) {
		if strings.Contains(sseChunk, "data: [DONE]") {
			doneSent = true
		}
		if strings.EqualFold(clientProtocol, "Responses") && sseChunk != "" {
			for _, blk := range extractWebSocketPayloadsFromSSE(sseChunk) {
				if id, out, ok := wsCollector.Observe(blk); ok {
					outcome.CompletedID = id
					outcome.CompletedOut = out
				}
			}
		}
	}

	processRawBlock := func(rawBlock string) error {
		if captureBodies && strings.TrimSpace(rawBlock) != "" {
			appendCapturedChunk(&upstreamBuf, &upstreamTrunc, rawBlock+"\n\n")
		}
		evName, payload := parseSSEEventAndPayload(rawBlock)
		if payload == "" {
			// 已进入流式输出阶段时，将上游 SSE 注释保活帧（如 : ping / : keepalive）透传给客户端，
			// 防止长思考静默期间下游代理或客户端读超时断连（首字节前绝不提前写头，保留 CanFallback）。
			if headerWritten && emitFrame == nil && w != nil && hasSSECommentLine(rawBlock) {
				if _, err := io.WriteString(w, ": keepalive\n\n"); err != nil {
					outcome.ClientWriteFailed = true
					return err
				}
				if flusher != nil {
					flusher.Flush()
				}
			}
			return nil
		}
		if firstTokenAt.IsZero() {
			firstTokenAt = time.Now()
		}
		seenDataBlock = true
		if strings.EqualFold(payload, "[DONE]") {
			receivedTerminator = true
			if session != nil && !session.Completed() {
				if comp := session.Complete(); comp != "" {
					if err := deliverChunk(comp); err != nil {
						return err
					}
					observeOut(comp)
				}
			}
			if virtRewriter != nil {
				if tail := virtRewriter.Flush(); tail != "" {
					if err := deliverFinalChunk(tail); err != nil {
						return err
					}
					observeOut(tail)
				}
			}
			if !strings.EqualFold(clientProtocol, "Anthropic") && !strings.EqualFold(clientProtocol, "Responses") && !doneSent {
				if err := deliverFinalChunk("data: [DONE]\n\n"); err != nil {
					return err
				}
				doneSent = true
			}
			return nil
		}

		if strings.EqualFold(evName, "message_stop") || ssePayloadHasTerminator(payload, actualProtocol) {
			receivedTerminator = true
		}

		// 检查死循环重复推理/输出（受网关增强 LoopDetectionEnabled 门控）
		if loopDetector != nil && loopDetector.Observe(payload) {
			return errors.New("upstream reply loop detected")
		}

		// 检测上游 SSE Error 事件：首字节前触发可回退并归位状态码，首字节后透传并标记本轮失败。
		if sseErr, ok := proxycore.ParseSSEErrorPayload(payload); ok {
			errMsg := sseErr.FormattedMessage()
			if sseErr.RetryAfterSeconds > 0 {
				outcome.Result.RetryAfterSeconds = sseErr.RetryAfterSeconds
			}
			if sseErr.StatusCode >= 400 {
				outcome.FailureStatusCode = sseErr.StatusCode
			}
			if !headerWritten && outcome.BytesWritten == 0 {
				outcome.CanFallback = true
				if sseErr.StatusCode >= 400 {
					outcome.Result.StatusCode = sseErr.StatusCode
				}
				outcome.Result.Body = sseErr.ErrorPayloadJSON(strings.EqualFold(clientProtocol, "Anthropic"))
				return errors.New(errMsg)
			}
			sawMidStreamError = true
			if midStreamErrMsg == "" {
				midStreamErrMsg = errMsg
			}
		}

		// 统一从上游原始事件提取规范化用量：分别追踪最大 promptTotal 与最大 cached 后计算净新输入，
		// 避免后片单独补发 cachedContentTokenCount 时缓存丢失或双算。
		if in, cached, out, ok := proxycore.ExtractUsageFromChunk([]byte(payload), actualProtocol); ok {
			chunkPrompt := in + cached
			if chunkPrompt > maxPromptTotal {
				maxPromptTotal = chunkPrompt
			}
			if cached > maxCached {
				maxCached = cached
			}
			if out > maxOut {
				maxOut = out
			}
			netIn := maxPromptTotal - maxCached
			if netIn < 0 {
				netIn = 0
			}
			outcome.Result.InputTokens = netIn
			outcome.Result.CachedTokens = maxCached
			outcome.Result.OutputTokens = maxOut
		}

		if isPassthrough {
			chunk := rawBlock + "\n\n"
			if err := deliverChunk(chunk); err != nil {
				return err
			}
			observeOut(chunk)
			return nil
		}

		if session == nil {
			chunk := rawBlock + "\n\n"
			if err := deliverChunk(chunk); err != nil {
				return err
			}
			observeOut(chunk)
			return nil
		}
		converted := session.Feed(evName, payload)
		if session.ConversionFailed() {
			if !headerWritten && outcome.BytesWritten == 0 {
				outcome.CanFallback = true
				return errors.New("stream protocol conversion failed")
			}
			sawMidStreamError = true
			if midStreamErrMsg == "" {
				midStreamErrMsg = "stream protocol conversion failed"
			}
			return errors.New(midStreamErrMsg)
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
			observeOut(converted)
		}
		return nil
	}

	const (
		maxUpstreamSSELineBytes  = 2 << 20 // 单行上限 2 MiB，防止恶意上游不换行触发 OOM
		maxUpstreamSSEBlockBytes = 4 << 20 // 单个 SSE 事件块上限 4 MiB
	)
	var readErr error
	blockBytes := 0
	for {
		line, err := readLineBounded(reader, maxUpstreamSSELineBytes)
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			if trimmed == "" {
				if len(blockLines) > 0 {
					if perr := processRawBlock(strings.Join(blockLines, "\n")); perr != nil {
						readErr = perr
						break
					}
					blockLines = blockLines[:0]
					blockBytes = 0
				}
			} else {
				blockBytes += len(trimmed) + 1
				if blockBytes > maxUpstreamSSEBlockBytes {
					readErr = fmt.Errorf("upstream SSE event block exceeded %d bytes", maxUpstreamSSEBlockBytes)
					break
				}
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
		if (receivedTerminator || (session != nil && session.Completed())) && !sawMidStreamError && outcome.BytesWritten > 0 {
			outcome.Result.Success = true
			return outcome
		}
		outcome.Result.IsCanceled = true
		outcome.Result.ErrorMessage = ctx.Err().Error()
		outcome.CanFallback = false
		return outcome
	}
	if outcome.ReferenceFault != nil {
		outcome.Result.Success = false
		outcome.Result.ErrorMessage = outcome.ReferenceFault.Error()
		outcome.CanFallback = !headerWritten && outcome.BytesWritten == 0
		return outcome
	}
	if readErr != nil || idleReader.hit.Load() {
		outcome.Result.IsStreamInterrupted = seenDataBlock && (outcome.BytesWritten > 0 || headerWritten)
		if readErr != nil {
			outcome.Result.ErrorMessage = readErr.Error()
		} else {
			outcome.Result.ErrorMessage = "upstream stream idle timeout"
		}
		if !headerWritten && outcome.BytesWritten == 0 && outcome.Result.StatusCode >= 200 && outcome.Result.StatusCode < 300 {
			if idleReader.hit.Load() {
				outcome.Result.StatusCode = http.StatusGatewayTimeout
			} else {
				outcome.Result.StatusCode = http.StatusBadGateway
			}
		}
		outcome.CanFallback = !headerWritten && outcome.BytesWritten == 0 && !outcome.ClientWriteFailed
		if !outcome.ClientWriteFailed && outcome.BytesWritten > 0 && !doneSent {
			term := interruptedTerminator(clientProtocol, outcome.Result.ErrorMessage)
			if emitFrame != nil {
				_ = emitFrame(term)
			} else if w != nil {
				proxycore.TryWriteTerminator(w, ctx.Err() != nil, term, proxycore.DefaultWriteBudget)
			}
		}
		return outcome
	}

	// 正常收尾：仅在收到上游终止事件且未发生流中错误/转换失败时刷 session Complete 并放行蓄流缓冲。
	sessionFailed := session != nil && session.ConversionFailed()
	if receivedTerminator && !sawMidStreamError && !sessionFailed && session != nil && !session.Completed() {
		if tail := session.Complete(); tail != "" {
			if err := deliverChunk(tail); err != nil {
				outcome.Result.ErrorMessage = err.Error()
				outcome.CanFallback = !headerWritten && outcome.BytesWritten == 0 && !outcome.ClientWriteFailed
				return outcome
			}
			observeOut(tail)
		}
		if outcome.Result.InputTokens == 0 && outcome.Result.CachedTokens == 0 && outcome.Result.OutputTokens == 0 {
			if in, cached, out := session.Usage(); in > 0 || cached > 0 || out > 0 {
				outcome.Result.InputTokens = in
				outcome.Result.CachedTokens = cached
				outcome.Result.OutputTokens = out
			}
		}
	}
	completed := !sawMidStreamError && !sessionFailed && (receivedTerminator || (session != nil && session.Completed()))
	if completed && virtRewriter != nil {
		if tail := virtRewriter.Flush(); tail != "" {
			if err := deliverFinalChunk(tail); err != nil {
				outcome.Result.ErrorMessage = err.Error()
				outcome.CanFallback = !headerWritten && outcome.BytesWritten == 0 && !outcome.ClientWriteFailed
				return outcome
			}
			observeOut(tail)
		}
	}
	if completed && headBuf != nil && !headBuf.Released() {
		headBuf.Release()
		for _, held := range headBuf.Drain() {
			if err := writeBlock(held); err != nil {
				outcome.Result.ErrorMessage = err.Error()
				return outcome
			}
			observeOut(held)
		}
	}

	if outcome.BytesWritten == 0 && !seenDataBlock {
		outcome.CanFallback = !headerWritten
		if outcome.Result.StatusCode >= 200 && outcome.Result.StatusCode < 300 {
			outcome.Result.StatusCode = http.StatusBadGateway
		}
		outcome.Result.ErrorMessage = "upstream returned empty stream"
		return outcome
	}
	if sawMidStreamError || sessionFailed {
		if midStreamErrMsg == "" {
			midStreamErrMsg = "stream protocol conversion failed"
		}
		outcome.Result.Success = false
		outcome.Result.IsStreamInterrupted = true
		outcome.Result.ErrorMessage = midStreamErrMsg
		if !outcome.ClientWriteFailed && outcome.BytesWritten > 0 && !doneSent {
			if !isPassthrough {
				term := interruptedTerminator(clientProtocol, midStreamErrMsg)
				if emitFrame != nil {
					_ = emitFrame(term)
				} else if w != nil {
					proxycore.TryWriteTerminator(w, ctx.Err() != nil, term, proxycore.DefaultWriteBudget)
				}
			} else if w != nil && emitFrame == nil && !strings.EqualFold(clientProtocol, "Anthropic") && !strings.EqualFold(clientProtocol, "Responses") {
				proxycore.EnsureSSEClosed(w, ctx.Err() != nil, doneSent, "")
			}
		}
		return outcome
	}
	if !receivedTerminator && !(session != nil && session.Completed()) && seenDataBlock {
		outcome.Result.IsStreamInterrupted = outcome.BytesWritten > 0 || headerWritten
		if !headerWritten && outcome.BytesWritten == 0 && outcome.Result.StatusCode >= 200 && outcome.Result.StatusCode < 300 {
			outcome.Result.StatusCode = http.StatusBadGateway
		}
		outcome.Result.ErrorMessage = "upstream stream ended before completion"
		outcome.CanFallback = !headerWritten && outcome.BytesWritten == 0 && !outcome.ClientWriteFailed
		if !outcome.ClientWriteFailed && outcome.BytesWritten > 0 && !doneSent {
			term := interruptedTerminator(clientProtocol, outcome.Result.ErrorMessage)
			if emitFrame != nil {
				_ = emitFrame(term)
			} else if w != nil {
				proxycore.TryWriteTerminator(w, ctx.Err() != nil, term, proxycore.DefaultWriteBudget)
			}
		}
		return outcome
	}

	if w != nil && emitFrame == nil && !strings.EqualFold(clientProtocol, "Anthropic") && !strings.EqualFold(clientProtocol, "Responses") {
		proxycore.EnsureSSEClosed(w, ctx.Err() != nil, doneSent, "")
	}

	outcome.Result.Success = true
	return outcome
}

func hasSSECommentLine(block string) bool {
	for _, line := range strings.Split(strings.ReplaceAll(block, "\r\n", "\n"), "\n") {
		if strings.HasPrefix(line, ":") {
			return true
		}
	}
	return false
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
	if eventName == "" && payload != "" && !strings.EqualFold(payload, "[DONE]") {
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal([]byte(payload), &probe) == nil {
			eventName = strings.TrimSpace(probe.Type)
		}
	}
	return eventName, payload
}

type wsOutputCollector struct {
	completedItems map[int]any
	deltaText      strings.Builder
}

func (c *wsOutputCollector) Observe(payloadJSON string) (string, string, bool) {
	var root map[string]any
	if json.Unmarshal([]byte(payloadJSON), &root) != nil || root == nil {
		return "", "", false
	}
	typ, _ := root["type"].(string)
	switch strings.ToLower(typ) {
	case "response.output_text.delta":
		if d, ok := root["delta"].(string); ok {
			c.deltaText.WriteString(d)
		}
		return "", "", false
	case "response.output_item.done":
		if item, ok := root["item"].(map[string]any); ok && item != nil {
			if idxF, okIdx := root["output_index"].(float64); okIdx && int(idxF) >= 0 {
				if c.completedItems == nil {
					c.completedItems = map[int]any{}
				}
				c.completedItems[int(idxF)] = item
			}
		}
		return "", "", false
	case "response.completed", "response.incomplete":
		resp, ok := root["response"].(map[string]any)
		if !ok || resp == nil {
			return "", "", false
		}
		id, _ := resp["id"].(string)
		outSlice, _ := resp["output"].([]any)
		if len(outSlice) > 0 {
			if outBytes, err := json.Marshal(outSlice); err == nil {
				return id, string(outBytes), true
			}
		}
		if len(c.completedItems) > 0 {
			indices := make([]int, 0, len(c.completedItems))
			for k := range c.completedItems {
				indices = append(indices, k)
			}
			sort.Ints(indices)
			items := make([]any, 0, len(indices))
			for _, k := range indices {
				items = append(items, c.completedItems[k])
			}
			if outBytes, err := json.Marshal(items); err == nil {
				return id, string(outBytes), true
			}
		}
		if c.deltaText.Len() > 0 {
			fallback := []map[string]any{{
				"type": "message",
				"role": "assistant",
				"content": []map[string]any{{
					"type": "output_text",
					"text": c.deltaText.String(),
				}},
			}}
			if outBytes, err := json.Marshal(fallback); err == nil {
				return id, string(outBytes), true
			}
		}
		return id, "[]", id != ""
	}
	return "", "", false
}

func ssePayloadHasTerminator(payload, actualProto string) bool {
	var root map[string]any
	if json.Unmarshal([]byte(payload), &root) != nil || root == nil {
		return false
	}
	if t, _ := root["type"].(string); strings.EqualFold(t, "message_stop") ||
		strings.EqualFold(t, "response.completed") || strings.EqualFold(t, "response.incomplete") {
		return true
	}
	if strings.EqualFold(actualProto, "Gemini") {
		var cands []any
		if w, ok := root["response"].(map[string]any); ok {
			cands, _ = w["candidates"].([]any)
		} else {
			cands, _ = root["candidates"].([]any)
		}
		for _, c := range cands {
			if m, _ := c.(map[string]any); m != nil {
				if fr, ok := m["finishReason"].(string); ok {
					upper := strings.ToUpper(strings.TrimSpace(fr))
					// 仅 STOP / MAX_TOKENS 为正常终态；排除 SAFETY / RECITATION / PROHIBITED_CONTENT / BLOCKLIST / SPII / IMAGE_SAFETY / MALFORMED_FUNCTION_CALL 等失败终态。
					if upper == "STOP" || upper == "MAX_TOKENS" {
						return true
					}
				}
			}
		}
	}
	if choices, ok := root["choices"].([]any); ok {
		for _, c := range choices {
			if m, _ := c.(map[string]any); m != nil {
				if fr, ok := m["finish_reason"].(string); ok && strings.TrimSpace(fr) != "" {
					return true
				}
			}
		}
	}
	return false
}

func interruptedTerminator(clientProtocol, message string) string {
	if strings.TrimSpace(message) == "" {
		message = "Upstream stream ended before completion."
	}
	switch strings.ToLower(strings.TrimSpace(clientProtocol)) {
	case "anthropic":
		b, _ := json.Marshal(map[string]any{
			"type": "error",
			"error": map[string]any{
				"type":    "api_error",
				"message": message,
			},
		})
		return "event: error\ndata: " + string(b) + "\n\n"
	case "responses":
		b, _ := json.Marshal(map[string]any{
			"type": "response.failed",
			"response": map[string]any{
				"status": "failed",
				"error": map[string]any{
					"code":    "upstream_stream_interrupted",
					"message": message,
				},
			},
		})
		return "event: response.failed\ndata: " + string(b) + "\n\n"
	default:
		b, _ := json.Marshal(map[string]any{
			"error": map[string]any{
				"code":    "upstream_stream_interrupted",
				"message": message,
			},
		})
		return "data: " + string(b) + "\n\ndata: [DONE]\n\n"
	}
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

// readLineBounded 有界读取单行（保留与 ReadString('\n') 一致的语义：正常行尾含 '\n'，空行返回 "\n", nil；纯 EOF 返回 "", io.EOF），
// 防止异常上游长期不发送换行符导致内存无限增长。
func readLineBounded(r *bufio.Reader, maxBytes int) (string, error) {
	var sb strings.Builder
	for {
		frag, isPrefix, err := r.ReadLine()
		if len(frag) > 0 {
			if sb.Len()+len(frag) > maxBytes {
				return "", fmt.Errorf("upstream SSE line exceeded %d bytes", maxBytes)
			}
			sb.Write(frag)
		}
		if err != nil {
			return sb.String(), err
		}
		if !isPrefix {
			sb.WriteByte('\n')
			return sb.String(), nil
		}
	}
}
