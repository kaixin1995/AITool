// Package composite 聚合 6 大协议桥接插件（core / openaianthropic / responses / a2r / gemini / workbuddy）
// 为单个统一的 core.ConverterRegistry，供代理入站插件（OpenAI / Anthropic / Responses）直接消费。
package composite

import (
	"fmt"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
	"github.com/kaixin1995/AITool/go/plugins/protocols/codextools"
	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
	"github.com/kaixin1995/AITool/go/plugins/protocols/gemini"
	"github.com/kaixin1995/AITool/go/plugins/protocols/openaianthropic"
	"github.com/kaixin1995/AITool/go/plugins/protocols/responses"
)

// Registry 返回覆盖全双向协议转换的聚合 ConverterRegistry。
func Registry() *core.ConverterRegistry {
	oa := openaianthropic.Registry()
	resp := responses.Registry()
	ar := a2r.Registry()
	gem := gemini.Registry()

	return &core.ConverterRegistry{
		ChatToResponses:          resp.ChatToResponses,
		ResponsesToChat:          resp.ResponsesToChat,
		OpenAIToAnthropic:        oa.OpenAIToAnthropic,
		AnthropicToOpenAI:        oa.AnthropicToOpenAI,
		AnthropicToResponses:     ar.AnthropicToResponses,
		ResponsesToAnthropic:     ar.ResponsesToAnthropic,
		GeminiInnerFromOpenAI:    gem.GeminiInnerFromOpenAI,
		GeminiInnerFromResponses: gem.GeminiInnerFromResponses,
		GeminiInnerFromAnthro:    gem.GeminiInnerFromAnthro,
		WrapGeminiUpstream:       gem.WrapGeminiUpstream,
		ApplyGeminiThinking:      gem.ApplyGeminiThinking,
		NewStreamSession:         newStreamSession,
		SSEBlockToCompletions:    openaianthropic.ConvertChatCompletionSSEBlockToCompletions,
		ChatResponseToComp:       convertChatResponseToCompletions,
		Compact: &core.CompactHooks{
			HasCompactionTrigger:  codextools.HasCompactionTrigger,
			ContainsOpaqueCompact: codextools.ContainsOpaqueCompaction,
			ExpandLocalCompact:    codextools.ExpandLocalCompactions,
			PrepareCompactSummary: codextools.PrepareCompactSummaryRequest,
			PreparePlainSummary:   codextools.PreparePlainCompactSummaryRequest,
			BuildCompactResponse:  codextools.BuildCompactResponse,
			BuildLocalCompactResp: codextools.BuildLocalCompactResponse,
			CompactResponseAsSse:  codextools.CompactResponseAsSse,
			ShortenCallID:         codextools.ShortenCodexCallId,
		},
		AdaptResponse: func(client, upstream string, body []byte, streaming bool, model string,
			in, cached, out int64, originalRequest []byte) ([]byte, error) {
			if strings.EqualFold(client, upstream) {
				return body, nil
			}
			if strings.EqualFold(upstream, "Gemini") {
				return gem.AdaptResponse(client, upstream, body, streaming, model, in, cached, out, originalRequest)
			}
			if (strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "Responses")) ||
				(strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "Anthropic")) {
				return ar.AdaptResponse(client, upstream, body, streaming, model, in, cached, out, originalRequest)
			}
			if (strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Responses")) ||
				(strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "OpenAI")) {
				return resp.AdaptResponse(client, upstream, body, streaming, model, in, cached, out, originalRequest)
			}
			if (strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Anthropic")) ||
				(strings.EqualFold(client, "Anthropic") && strings.EqualFold(upstream, "OpenAI")) {
				return oa.AdaptResponse(client, upstream, body, streaming, model, in, cached, out, originalRequest)
			}
			return nil, fmt.Errorf("composite: 不支持的响应适配 %s <- %s", client, upstream)
		},
	}
}
