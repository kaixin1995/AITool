package responses

import (
	"fmt"
	"strings"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

// Registry 返回 Chat <-> Responses 协议转换器注册表。
func Registry() *core.ConverterRegistry {
	return &core.ConverterRegistry{
		ChatToResponses: ConvertChatRequestToResponses,
		ResponsesToChat: ConvertResponsesRequestToChat,
		AdaptResponse:   adaptResponseEntry,
	}
}

func adaptResponseEntry(client, upstream string, body []byte, streaming bool, model string,
	in, cached, out int64, originalRequest []byte) ([]byte, error) {
	if strings.EqualFold(client, upstream) {
		return body, nil
	}
	if strings.EqualFold(client, "Responses") && strings.EqualFold(upstream, "OpenAI") {
		return ConvertChatResponseToResponses(body, originalRequest)
	}
	if strings.EqualFold(client, "OpenAI") && strings.EqualFold(upstream, "Responses") {
		return ConvertResponsesResponseToChatWithTools(body, model, in, cached, out, BuildChatReverseToolNames(originalRequest))
	}
	return nil, fmt.Errorf("responses: 不支持的方向 client=%s upstream=%s", client, upstream)
}
