package gemini

// G4.5 桥接器注册表（供 PrepareRequestBody Converters 注入）+ 响应分发。

import (
	"bytes"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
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

// Registry 返回 Gemini 桥接器注册表。
func Registry() *core.ConverterRegistry {
	return &core.ConverterRegistry{
		GeminiInnerFromOpenAI:    BuildGeminiInnerFromOpenAI,
		GeminiInnerFromAnthro:    BuildGeminiInnerFromAnthropic,
		GeminiInnerFromResponses: GeminiInnerFromResponses,
		WrapGeminiUpstream:       WrapGeminiUpstreamBody,
		ApplyGeminiThinking:      ApplyGeminiThinkingEffort,
		AdaptResponse:            adaptResponseEntry,
	}
}

// GeminiInnerFromResponses Responses 请求 → Gemini 内层。
// 对齐 .NET：去掉 text 字段经 Anthropic 中转（保 reasoning/tool 语义），
// Responses 结构化输出（text.format）单独立在 generationConfig 上应用。
func GeminiInnerFromResponses(body []byte, targetModelName string) ([]byte, error) {
	var root map[string]any
	if unmarshalJSON(body, &root) != nil || root == nil {
		return body, nil
	}
	var textFormat map[string]any
	if t, isObj := root["text"].(map[string]any); isObj {
		if f, isFmt := t["format"].(map[string]any); isFmt {
			textFormat = f
		}
	}
	intermediate := deepCopyAny(root).(map[string]any)
	delete(intermediate, "text")
	mid, err := json.Marshal(intermediate)
	if err != nil {
		return nil, err
	}
	anthropicBody, err := a2r.ResponsesToAnthropic(mid, targetModelName, false)
	if err != nil {
		return nil, err
	}
	inner, err := buildGeminiInnerFromAnthropicNode(parseObj(anthropicBody))
	if err != nil {
		return nil, err
	}
	if err := NormalizeGeminiInner(inner, targetModelName); err != nil {
		return nil, err
	}
	if contents, isArr := inner["contents"].([]any); !isArr || len(contents) == 0 {
		inner["contents"] = []any{map[string]any{
			"role":  "user",
			"parts": []any{map[string]any{"text": "请根据系统指令回答。"}},
		}}
	}
	if textFormat != nil {
		config, _ := inner["generationConfig"].(map[string]any)
		if config == nil {
			config = map[string]any{}
			inner["generationConfig"] = config
		}
		if err := applyResponsesFormatToGemini(config, textFormat); err != nil {
			return nil, err
		}
	}
	return marshalOrdered(inner), nil
}

// adaptResponseEntry Gemini 上游响应分发（对齐 .NET AdaptResponseBodyForClient Gemini 分支）。
func adaptResponseEntry(client, upstream string, body []byte, streaming bool, model string,
	in, cached, out int64, originalRequest []byte) ([]byte, error) {
	if !strings.EqualFold(upstream, "Gemini") {
		return nil, errConvFailedG
	}
	switch {
	case strings.EqualFold(client, "OpenAI"):
		return BuildOpenAIResponseFromGemini(body, model)
	case strings.EqualFold(client, "Responses"):
		// Responses 客户端经 Anthropic 桥链转（复用既有双向桥）。
		anthropicBody, err := BuildAnthropicResponseFromGemini(body, model)
		if err != nil || len(anthropicBody) == 0 {
			return nil, errConvFailedG
		}
		return a2r.ConvertAnthropicResponseToResponses(anthropicBody, originalRequest, model)
	default:
		return BuildAnthropicResponseFromGemini(body, model)
	}
}

// adaptResponseStreamingEntry Gemini 上游流式响应分发。
func adaptResponseStreamingEntry(client, upstream string, body []byte, model string) ([]byte, error) {
	switch {
	case strings.EqualFold(client, "OpenAI"):
		return BuildOpenAiStreamingResponseFromGemini(string(body), model)
	case strings.EqualFold(client, "Responses"):
		anthropicSSE, err := BuildAnthropicStreamingResponseFromGemini(string(body), model)
		if err != nil {
			return nil, err
		}
		return []byte(a2r.BuildResponsesStreamFromAnthropic(string(anthropicSSE))), nil
	default:
		return BuildAnthropicStreamingResponseFromGemini(string(body), model)
	}
}

// ---- 小工具 ----

func newRandHex(n int) string {
	const hexd = "0123456789abcdef"
	b := make([]byte, (n+1)/2)
	_, _ = crand.Read(b)
	out := make([]byte, 0, n)
	for _, x := range b {
		out = append(out, hexd[x>>4], hexd[x&0x0f])
	}
	return string(out)[:n]
}

func parseObj(data []byte) map[string]any {
	var m map[string]any
	if unmarshalJSON(data, &m) != nil || m == nil {
		return map[string]any{}
	}
	return m
}

func intFromAny(v any) int {
	if v, ok := toInt(v); ok {
		return v
	}
	return 0
}
