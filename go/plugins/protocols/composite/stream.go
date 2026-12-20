package composite

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/gemini"
	"github.com/kaixin1995/AITool/go/plugins/protocols/openaianthropic"
	"github.com/kaixin1995/AITool/go/plugins/protocols/responses"
)

func unmarshalJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}

func newStreamSession(clientProto, upstreamProto, model string, originalRequest []byte) core.StreamSession {
	switch {
	case strings.EqualFold(clientProto, "OpenAI") && strings.EqualFold(upstreamProto, "Anthropic"):
		return &anthToOpenAISession{
			model: model,
			state: openaianthropic.NewAnthropicToOpenAiState(model),
		}
	case strings.EqualFold(clientProto, "OpenAI") && strings.EqualFold(upstreamProto, "Responses"):
		return &respToOpenAISession{
			state: responses.NewResponsesToChatState(model, originalRequest),
		}
	case strings.EqualFold(clientProto, "OpenAI") && strings.EqualFold(upstreamProto, "Gemini"):
		return &geminiToOpenAISession{
			model:      model,
			responseID: "chatcmpl-" + randomID(),
			state:      gemini.NewGeminiToOpenAiStreamState(),
		}
	case strings.EqualFold(clientProto, "Anthropic") && strings.EqualFold(upstreamProto, "OpenAI"):
		return &openAIToAnthSession{
			model: model,
			state: openaianthropic.NewStreamState(),
		}
	case strings.EqualFold(clientProto, "Anthropic") && strings.EqualFold(upstreamProto, "Responses"):
		st := a2r.NewResponsesToAnthropicStreamState()
		st.ConfigureReverseToolNames(originalRequest)
		return &respToAnthSession{
			model: model,
			state: st,
		}
	case strings.EqualFold(clientProto, "Anthropic") && strings.EqualFold(upstreamProto, "Gemini"):
		return &geminiToAnthSession{
			model: model,
			state: gemini.NewGeminiToAnthropicStreamState(),
		}
	case strings.EqualFold(clientProto, "Responses") && strings.EqualFold(upstreamProto, "OpenAI"):
		st := responses.NewChatToResponsesStateWithRequest(model, originalRequest)
		st.DeferChatCompletion = true
		return &openAIToRespSession{
			state: st,
		}
	case strings.EqualFold(clientProto, "Responses") && strings.EqualFold(upstreamProto, "Anthropic"):
		st := a2r.NewChatToResponsesStreamState()
		st.Model = model
		st.ToolDefinitions = a2r.ConfigureResponsesToolDefs(originalRequest)
		return &anthToRespSession{
			state: st,
		}
	case strings.EqualFold(clientProto, "Responses") && strings.EqualFold(upstreamProto, "Gemini"):
		rSt := a2r.NewChatToResponsesStreamState()
		rSt.Model = model
		rSt.ToolDefinitions = a2r.ConfigureResponsesToolDefs(originalRequest)
		return &geminiToRespSession{
			model: model,
			gem:   gemini.NewGeminiToAnthropicStreamState(),
			a2rSt: rSt,
		}
	default:
		return nil
	}
}

type anthToOpenAISession struct {
	model string
	state *openaianthropic.AnthropicToOpenAiState
}

func (s *anthToOpenAISession) Start(string) string { return "" }
func (s *anthToOpenAISession) Feed(ev, payload string) string {
	return s.state.ConvertEvent(ev, payload)
}
func (s *anthToOpenAISession) Complete() string { return "" }
func (s *anthToOpenAISession) Usage() (int64, int64, int64) {
	return s.state.InputTokens, s.state.CachedTokens + s.state.CacheCreationTokens, s.state.OutputTokens
}
func (s *anthToOpenAISession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *anthToOpenAISession) Completed() bool        { return s.state.ReceivedMessageStop }

type respToOpenAISession struct {
	state *responses.ResponsesToChatStreamState
}

func (s *respToOpenAISession) Start(string) string { return "" }
func (s *respToOpenAISession) Feed(ev, payload string) string {
	return s.state.ConvertEvent(ev, payload)
}
func (s *respToOpenAISession) Complete() string { return "" }
func (s *respToOpenAISession) Usage() (int64, int64, int64) {
	return int64(s.state.InputTokens), int64(s.state.CachedTokens), int64(s.state.OutputTokens)
}
func (s *respToOpenAISession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *respToOpenAISession) Completed() bool        { return s.state.Completed }

type geminiToOpenAISession struct {
	model      string
	responseID string
	state      *gemini.GeminiToOpenAiStreamState
}

func (s *geminiToOpenAISession) Start(string) string { return "" }
func (s *geminiToOpenAISession) Feed(_, payload string) string {
	return gemini.ConvertGeminiSseChunkToOpenAi(payload, s.model, s.responseID, s.state)
}
func (s *geminiToOpenAISession) Complete() string {
	if s.state.Completed {
		return ""
	}
	return gemini.CompleteGeminiToOpenAiStream(s.model, s.responseID, s.state)
}
func (s *geminiToOpenAISession) Usage() (int64, int64, int64) {
	return int64(s.state.InputTokens), int64(s.state.CachedTokens), int64(s.state.OutputTokens)
}
func (s *geminiToOpenAISession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *geminiToOpenAISession) Completed() bool        { return s.state.Completed }

type openAIToAnthSession struct {
	model     string
	started   bool
	completed bool
	state     *openaianthropic.AnthropicStreamState
}

func (s *openAIToAnthSession) Start(model string) string {
	if s.started {
		return ""
	}
	if model != "" {
		s.model = model
	}
	s.started = true
	return s.state.BuildStreamStart(s.model)
}
func (s *openAIToAnthSession) Feed(_, payload string) string {
	chunk := s.state.ConvertChunk(payload)
	if s.state.ConversionFailed || chunk == "" {
		return ""
	}
	var out strings.Builder
	if !s.started {
		out.WriteString(s.Start(s.model))
	}
	out.WriteString(chunk)
	return out.String()
}
func (s *openAIToAnthSession) Complete() string {
	if s.completed || s.state.ConversionFailed || (!s.started && s.state.StopReason == "") {
		return ""
	}
	var out strings.Builder
	if !s.started {
		out.WriteString(s.Start(s.model))
	}
	tail := s.state.Complete()
	if tail == "" {
		return ""
	}
	s.completed = true
	out.WriteString(tail)
	return out.String()
}
func (s *openAIToAnthSession) Usage() (int64, int64, int64) {
	return s.state.InputTokens, s.state.CachedTokens + s.state.CacheCreationTokens, s.state.OutputTokens
}
func (s *openAIToAnthSession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *openAIToAnthSession) Completed() bool        { return s.completed }

type respToAnthSession struct {
	model     string
	started   bool
	completed bool
	state     *a2r.ResponsesToAnthropicStreamState
}

func (s *respToAnthSession) Start(model string) string {
	if s.started {
		return ""
	}
	if model != "" {
		s.model = model
	}
	s.started = true
	return s.state.StreamStart(s.model)
}
func (s *respToAnthSession) Feed(ev, payload string) string {
	chunk := a2r.ConvertResponsesSseEventToAnthropic(ev, payload, s.state)
	if s.state.Failed || s.state.Core.ConversionFailed {
		return ""
	}
	var out strings.Builder
	if (chunk != "" || s.state.Completed) && !s.started {
		out.WriteString(s.Start(s.model))
	}
	if chunk != "" {
		out.WriteString(chunk)
	}
	if s.state.Completed && !s.completed {
		s.completed = true
		out.WriteString(s.state.Complete())
	}
	return out.String()
}
func (s *respToAnthSession) Complete() string {
	if s.completed || s.state.Failed || s.state.Core.ConversionFailed {
		return ""
	}
	s.completed = true
	var out strings.Builder
	if !s.started {
		out.WriteString(s.Start(s.model))
	}
	out.WriteString(s.state.Complete())
	return out.String()
}
func (s *respToAnthSession) Usage() (int64, int64, int64) {
	var totalIn, cacheRead, cacheWrite, out int64
	if s.state.TotalInput != nil {
		totalIn = int64(*s.state.TotalInput)
	}
	if s.state.CacheRead != nil {
		cacheRead = int64(*s.state.CacheRead)
	}
	if s.state.CacheWrite != nil {
		cacheWrite = int64(*s.state.CacheWrite)
	}
	if s.state.Output != nil {
		out = int64(*s.state.Output)
	}
	cached := cacheRead + cacheWrite
	in := totalIn - cached
	if in < 0 {
		in = 0
	}
	return in, cached, out
}
func (s *respToAnthSession) ConversionFailed() bool {
	return s.state.Failed || s.state.Core.ConversionFailed
}
func (s *respToAnthSession) Completed() bool { return s.completed }

type geminiToAnthSession struct {
	model string
	state *gemini.GeminiToAnthropicStreamState
}

func (s *geminiToAnthSession) Start(string) string { return "" }
func (s *geminiToAnthSession) Feed(_, payload string) string {
	return gemini.ConvertGeminiSseChunkToAnthropic(payload, s.model, s.state)
}
func (s *geminiToAnthSession) Complete() string {
	if s.state.Completed {
		return ""
	}
	return gemini.CompleteGeminiToAnthropicStream(s.state)
}
func (s *geminiToAnthSession) Usage() (int64, int64, int64) {
	return int64(s.state.InputTokens), int64(s.state.CachedTokens), int64(s.state.OutputTokens)
}
func (s *geminiToAnthSession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *geminiToAnthSession) Completed() bool        { return s.state.Completed }

type openAIToRespSession struct {
	state *responses.ChatToResponsesStreamState
}

func (s *openAIToRespSession) Start(model string) string {
	if model != "" && s.state.Model == "" {
		s.state.Model = model
	}
	return ""
}
func (s *openAIToRespSession) Feed(_, payload string) string {
	return s.state.ConvertChunk(payload)
}
func (s *openAIToRespSession) Complete() string {
	return s.state.FlushChatResponsesCompletion()
}
func (s *openAIToRespSession) Usage() (int64, int64, int64) {
	prompt, cached, out := s.state.Usage()
	netIn := prompt - cached
	if netIn < 0 {
		netIn = 0
	}
	return netIn, cached, out
}
func (s *openAIToRespSession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *openAIToRespSession) Completed() bool        { return s.state.Completed }

type anthToRespSession struct {
	state *a2r.ChatToResponsesStreamState
}

func (s *anthToRespSession) Start(model string) string {
	if model != "" && s.state.Model == "" {
		s.state.Model = model
	}
	return ""
}
func (s *anthToRespSession) Feed(ev, payload string) string {
	return a2r.ConvertAnthropicStreamChunkToResponses(ev, payload, s.state)
}
func (s *anthToRespSession) Complete() string { return "" }
func (s *anthToRespSession) Usage() (int64, int64, int64) {
	return int64(s.state.UsageInput), int64(s.state.UsageCached) + int64(s.state.CacheCreationTokens), int64(s.state.UsageOutput)
}
func (s *anthToRespSession) ConversionFailed() bool { return s.state.ConversionFailed }
func (s *anthToRespSession) Completed() bool        { return s.state.Done }

type geminiToRespSession struct {
	model string
	gem   *gemini.GeminiToAnthropicStreamState
	a2rSt *a2r.ChatToResponsesStreamState
}

func (s *geminiToRespSession) Start(string) string { return "" }
func (s *geminiToRespSession) Feed(_, payload string) string {
	anthSSE := gemini.ConvertGeminiSseChunkToAnthropic(payload, s.model, s.gem)
	return s.pipeAnthropicSSE(anthSSE)
}
func (s *geminiToRespSession) Complete() string {
	if s.gem.Completed {
		return ""
	}
	anthSSE := gemini.CompleteGeminiToAnthropicStream(s.gem)
	return s.pipeAnthropicSSE(anthSSE)
}
func (s *geminiToRespSession) pipeAnthropicSSE(anthSSE string) string {
	if anthSSE == "" {
		return ""
	}
	var out strings.Builder
	normalized := strings.ReplaceAll(anthSSE, "\r\n", "\n")
	for _, block := range strings.Split(normalized, "\n\n") {
		block = strings.TrimSpace(block)
		if block == "" {
			continue
		}
		var evName, data string
		for _, line := range strings.Split(block, "\n") {
			switch {
			case strings.HasPrefix(line, "event:"):
				evName = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
			case strings.HasPrefix(line, "data:"):
				if data != "" {
					data += "\n"
				}
				data += strings.TrimSpace(strings.TrimPrefix(line, "data:"))
			}
		}
		if data == "" || strings.EqualFold(data, "[DONE]") {
			continue
		}
		if respChunk := a2r.ConvertAnthropicStreamChunkToResponses(evName, data, s.a2rSt); respChunk != "" {
			out.WriteString(respChunk)
		}
	}
	return out.String()
}
func (s *geminiToRespSession) Usage() (int64, int64, int64) {
	return int64(s.gem.InputTokens), int64(s.gem.CachedTokens), int64(s.gem.OutputTokens)
}
func (s *geminiToRespSession) ConversionFailed() bool {
	return s.gem.ConversionFailed || s.a2rSt.ConversionFailed
}
func (s *geminiToRespSession) Completed() bool {
	return s.a2rSt.Done || s.gem.Completed
}

// convertChatResponseToCompletions 将 Chat Completions JSON 非流式体转 Legacy Text Completion。
func convertChatResponseToCompletions(chatRespBody []byte) []byte {
	var root map[string]any
	if unmarshalJSON(chatRespBody, &root) != nil || root == nil {
		return nil
	}
	rawChoices, ok := root["choices"].([]any)
	if !ok {
		return nil
	}
	choices := make([]any, 0, len(rawChoices))
	for _, item := range rawChoices {
		ch, ok := item.(map[string]any)
		if !ok {
			continue
		}
		text := ""
		if msg, ok := ch["message"].(map[string]any); ok {
			if c, ok := msg["content"].(string); ok {
				text = c
			}
		} else if t, ok := ch["text"].(string); ok {
			text = t
		}
		choices = append(choices, map[string]any{
			"text":          text,
			"index":         ch["index"],
			"logprobs":      nil,
			"finish_reason": ch["finish_reason"],
		})
	}
	out := map[string]any{
		"id":      root["id"],
		"object":  "text_completion",
		"created": root["created"],
		"model":   root["model"],
		"choices": choices,
	}
	if u, has := root["usage"]; has {
		out["usage"] = u
	}
	b, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return b
}

func randomID() string {
	var b [12]byte
	if _, err := rand.Read(b[:]); err == nil {
		return hex.EncodeToString(b[:])
	}
	return "bridge000000"
}
