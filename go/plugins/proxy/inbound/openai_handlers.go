package inbound

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

var maxInboundBodyBytes int64 = 100 * 1024 * 1024

var errInboundBodyTooLarge = errors.New("request body exceeds maximum allowed size")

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
		writeInboundBodyReadError(w, err, false)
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

	if !pluginsdk.IsInternalVisionBridge(r.Context()) && !pipe.checkAllowedRouteModel(w, ak, modelName, false) {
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
	if r == nil || r.Body == nil {
		return nil, nil
	}
	limit := maxInboundBodyBytes
	if limit <= 0 {
		limit = 100 * 1024 * 1024
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, errInboundBodyTooLarge
		}
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errInboundBodyTooLarge
	}
	return data, nil
}

func writeInboundBodyReadError(w http.ResponseWriter, err error, anthropicFmt bool) {
	if errors.Is(err, errInboundBodyTooLarge) {
		if anthropicFmt {
			writeAnthropicError(w, http.StatusRequestEntityTooLarge, "request_too_large", "Request body exceeds the 100MB limit.")
			return
		}
		writeError(w, http.StatusRequestEntityTooLarge, "Request body exceeds the 100MB limit.", "invalid_request_error")
		return
	}
	if anthropicFmt {
		writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "Failed to read request body.")
		return
	}
	writeError(w, http.StatusBadRequest, "Failed to read request body.", "invalid_request_error")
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
