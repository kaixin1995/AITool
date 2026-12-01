package inbound

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
)

const maxInboundBodyBytes = 32 * 1024 * 1024

func (p *Plugin) handleChatCompletionsV2(w http.ResponseWriter, r *http.Request) {
	p.handleOpenAIRequest(w, r, false, false)
}

func (p *Plugin) handleCompletionsV2(w http.ResponseWriter, r *http.Request) {
	p.handleOpenAIRequest(w, r, false, true)
}

func (p *Plugin) handleEmbeddingsV2(w http.ResponseWriter, r *http.Request) {
	p.handleOpenAIRequest(w, r, true, false)
}

func (p *Plugin) handleOpenAIRequest(w http.ResponseWriter, r *http.Request, isEmbeddings, isCompletions bool) {
	pipe := newPipeline(p.d)
	ak, ok := pipe.authenticateKey(w, r, false)
	if !ok {
		return
	}

	rawBody, err := readLimitedBody(r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "Failed to read request body.", "invalid_request_error")
		return
	}

	var root map[string]any
	if json.Unmarshal(rawBody, &root) != nil || root == nil {
		writeError(w, http.StatusBadRequest, "Invalid JSON request body.", "invalid_request_error")
		return
	}
	modelName := strings.TrimSpace(stringValue(root["model"]))
	if modelName == "" {
		writeError(w, http.StatusBadRequest, "请求体缺少 model 字段，请指定要调用的模型名称", "invalid_request_error")
		return
	}

	if !pipe.checkAllowedRouteModel(w, ak, modelName, false) {
		return
	}

	enableStreaming := false
	if !isEmbeddings {
		if b, ok := root["stream"].(bool); ok {
			enableStreaming = b
		}
	}
	reasoningEffort := extractReasoningEffortFromMap(root)

	pipe.execute(r.Context(), w, r, ak, &inboundRequest{
		ClientProtocol:  "OpenAI",
		ModelName:       modelName,
		RawBody:         rawBody,
		EnableStreaming: enableStreaming,
		ReasoningEffort: reasoningEffort,
		Source:          resolveSource(r),
		IsEmbeddings:    isEmbeddings,
		IsCompletions:   isCompletions,
		IncomingHeaders: r.Header,
	})
}

func readLimitedBody(r *http.Request) ([]byte, error) {
	return io.ReadAll(io.LimitReader(r.Body, maxInboundBodyBytes))
}

func extractReasoningEffortFromMap(root map[string]any) string {
	if v, ok := root["reasoning_effort"].(string); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	if rObj, ok := root["reasoning"].(map[string]any); ok {
		if v, ok := rObj["effort"].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
