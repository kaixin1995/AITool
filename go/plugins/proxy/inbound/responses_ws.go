package inbound

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/coder/websocket"

	"github.com/kaixin1995/AITool/go/internal/metadata"
)

type wsSessionState struct {
	LastRequestJSON       string
	LastResponseOutput    string
	ConnectionSeed        string
	LastCompletedRespID   string
	LastCompletedOwner    *ReferenceRestriction
	HasFullTranscript     bool
}

func (p *ResponsesPlugin) handleResponsesWebSocket(w http.ResponseWriter, r *http.Request) {
	pipe := newPipeline(p.d)
	ak, ok := pipe.authenticateKey(w, r, false)
	if !ok {
		return
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{
		InsecureSkipVerify: true,
	})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	ctx := r.Context()
	state := &wsSessionState{
		LastResponseOutput: "[]",
		ConnectionSeed:     newUUIDv7String(),
	}

	for {
		msgType, data, rerr := conn.Read(ctx)
		if rerr != nil {
			_ = conn.Close(websocket.StatusNormalClosure, "Session closed")
			return
		}
		if msgType != websocket.MessageText {
			continue
		}

		// 验证上一轮已完成 id 的本地上下文重放约束 + 引用守卫校验
		var rawRoot map[string]any
		if json.Unmarshal(data, &rawRoot) != nil || rawRoot == nil {
			_ = writeWSErrorFrame(ctx, conn, http.StatusBadRequest, "Invalid JSON request.")
			continue
		}

		var restriction *ReferenceRestriction
		if pipe.d.RefGuard != nil {
			var refErr *ReferenceGuardError
			restriction, refErr = pipe.d.RefGuard.ResolveRequest(ctx, ak.Id, data)
			if refErr != nil {
				_ = writeWSErrorFrame(ctx, conn, refErr.HTTPStatus(), refErr.Error())
				continue
			}
		}

		lastReq := ""
		lastOut := "[]"
		if state.HasFullTranscript {
			lastReq = state.LastRequestJSON
			lastOut = state.LastResponseOutput
			if prevID := strings.TrimSpace(stringValue(rawRoot["previous_response_id"])); prevID != "" &&
				prevID == state.LastCompletedRespID && restriction == nil && state.LastCompletedOwner != nil {
				restriction = state.LastCompletedOwner
			}
		}

		normalizedReq, normErr := normalizeResponsesWebSocketRequest(data, lastReq, lastOut)
		if normErr != "" {
			_ = writeWSErrorFrame(ctx, conn, http.StatusBadRequest, normErr)
			continue
		}

		var normRoot map[string]any
		if json.Unmarshal(normalizedReq, &normRoot) != nil || normRoot == nil {
			_ = writeWSErrorFrame(ctx, conn, http.StatusBadRequest, "Invalid normalized request.")
			continue
		}
		modelName := strings.TrimSpace(stringValue(normRoot["model"]))
		if modelName == "" {
			_ = writeWSErrorFrame(ctx, conn, http.StatusBadRequest, "请求体缺少 model 字段，请指定要调用的模型名称")
			continue
		}
		if !pipe.checkAllowedRouteModel(w, ak, modelName, false) {
			_ = writeWSErrorFrame(ctx, conn, http.StatusForbidden, "Model not allowed for this API key.")
			continue
		}

		enableStreaming := true
		if b, has := normRoot["stream"].(bool); has {
			enableStreaming = b
		}
		compactTrig := pipe.d.Converters != nil && pipe.d.Converters.Compact != nil &&
			pipe.d.Converters.Compact.HasCompactionTrigger != nil && pipe.d.Converters.Compact.HasCompactionTrigger(normalizedReq)

		success, lastRes, refFault := pipe.execute(ctx, nil, r, ak, &inboundRequest{
			ClientProtocol:  "Responses",
			ModelName:       modelName,
			RawBody:         normalizedReq,
			EnableStreaming: enableStreaming,
			ReasoningEffort: extractReasoningEffortFromMap(normRoot),
			Source:          resolveSource(r),
			HasCompactTrig:  compactTrig,
			SessionSeed:     state.ConnectionSeed,
			Restriction:     restriction,
			IncomingHeaders: r.Header,
			EmitWSFrame: func(payload string) error {
				for _, frame := range extractWSSendFrames(payload) {
					if err := conn.Write(ctx, websocket.MessageText, []byte(frame)); err != nil {
						return err
					}
				}
				return nil
			},
			OnTurnSuccess: func(completedID, completedOut string, _ *metadata.RouteTarget, _ string, lastOwner *ReferenceRestriction) {
				state.LastCompletedRespID = completedID
				state.LastCompletedOwner = lastOwner
				state.HasFullTranscript = completedID != "" && hasCompleteLocalTranscript(normalizedReq)
				if compactTrig {
					var obj map[string]any
					if json.Unmarshal(normalizedReq, &obj) == nil {
						obj["input"] = []any{}
						if b, merr := json.Marshal(obj); merr == nil {
							state.LastRequestJSON = string(b)
						}
					}
				} else {
					state.LastRequestJSON = string(normalizedReq)
				}
				if strings.TrimSpace(completedOut) != "" {
					state.LastResponseOutput = completedOut
				} else {
					state.LastResponseOutput = "[]"
				}
			},
		})
		if !success {
			status := http.StatusBadGateway
			msg := "All upstream routes failed."
			if refFault != nil {
				status = refFault.HTTPStatus()
				msg = refFault.Error()
			} else if lastRes != nil {
				if lastRes.StatusCode > 0 {
					status = lastRes.StatusCode
				}
				if lastRes.ErrorMessage != "" {
					msg = lastRes.ErrorMessage
				}
			}
			_ = writeWSErrorFrame(ctx, conn, status, msg)
		}
	}
}

func extractWSSendFrames(blockOrJSON string) []string {
	trimmed := strings.TrimSpace(blockOrJSON)
	if trimmed == "" {
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		return []string{trimmed}
	}
	return extractWebSocketPayloadsFromSSE(trimmed)
}

func writeWSErrorFrame(ctx context.Context, conn *websocket.Conn, status int, message string) error {
	if strings.TrimSpace(message) == "" {
		message = "Unknown websocket error"
	}
	b, _ := json.Marshal(map[string]any{
		"type":   "error",
		"status": status,
		"error": map[string]any{
			"type":    "server_error",
			"message": message,
		},
	})
	return conn.Write(ctx, websocket.MessageText, b)
}

// normalizeResponsesWebSocketRequest 1:1 对齐 .NET TryNormalizeResponsesWebSocketRequest。
func normalizeResponsesWebSocketRequest(raw []byte, lastRequestJSON, lastOutputJSON string) ([]byte, string) {
	var root map[string]any
	if json.Unmarshal(raw, &root) != nil || root == nil {
		return nil, "WebSocket request payload must be a JSON object."
	}
	reqType := strings.TrimSpace(stringValue(root["type"]))
	switch reqType {
	case "response.create", "":
		delete(root, "type")
		root["stream"] = true
		b, err := json.Marshal(root)
		if err != nil {
			return nil, err.Error()
		}
		return b, ""
	case "response.append":
		if strings.TrimSpace(lastRequestJSON) == "" {
			return nil, "response.append requires an active response.create turn in the current websocket session"
		}
		var lastRoot map[string]any
		if json.Unmarshal([]byte(lastRequestJSON), &lastRoot) != nil || lastRoot == nil {
			return nil, "invalid previous websocket request state"
		}
		nextInput, ok := root["input"].([]any)
		if !ok {
			return nil, "websocket request requires array field: input"
		}
		hasPrev := false
		if _, exists := root["previous_response_id"]; exists {
			hasPrev = true
		}
		delete(root, "type")
		delete(root, "previous_response_id")
		root["stream"] = true
		for _, k := range []string{"model", "instructions", "tools", "tool_choice"} {
			if _, exists := root[k]; !exists {
				if lv, lok := lastRoot[k]; lok {
					root[k] = lv
				}
			}
		}
		if !hasPrev && shouldReplaceWSTranscript(nextInput) {
			b, err := json.Marshal(root)
			if err != nil {
				return nil, err.Error()
			}
			return b, ""
		}

		merged := make([]any, 0)
		if lastIn, ok := lastRoot["input"].([]any); ok {
			merged = append(merged, lastIn...)
		}
		if strings.TrimSpace(lastOutputJSON) != "" {
			var lastOut []any
			if json.Unmarshal([]byte(lastOutputJSON), &lastOut) == nil {
				merged = append(merged, lastOut...)
			}
		}
		merged = append(merged, nextInput...)
		root["input"] = deduplicateWSInputItems(merged)
		b, err := json.Marshal(root)
		if err != nil {
			return nil, err.Error()
		}
		return b, ""
	default:
		return nil, "unsupported websocket request type: " + reqType
	}
}

func shouldReplaceWSTranscript(nextInput []any) bool {
	for _, it := range nextInput {
		obj, ok := it.(map[string]any)
		if !ok {
			continue
		}
		typ := strings.ToLower(strings.TrimSpace(stringValue(obj["type"])))
		switch typ {
		case "function_call", "custom_tool_call", "compaction", "compaction_summary":
			return true
		case "message":
			if strings.EqualFold(strings.TrimSpace(stringValue(obj["role"])), "assistant") {
				return true
			}
		}
	}
	return false
}

func deduplicateWSInputItems(items []any) []any {
	lastIdx := map[string]int{}
	for i, it := range items {
		if obj, ok := it.(map[string]any); ok {
			if id := strings.TrimSpace(stringValue(obj["id"])); id != "" {
				lastIdx[id] = i
			}
		}
	}
	out := make([]any, 0, len(items))
	for i, it := range items {
		if obj, ok := it.(map[string]any); ok {
			if id := strings.TrimSpace(stringValue(obj["id"])); id != "" && lastIdx[id] != i {
				continue
			}
		}
		out = append(out, it)
	}
	return out
}

func hasCompleteLocalTranscript(normalized []byte) bool {
	var root map[string]any
	if json.Unmarshal(normalized, &root) != nil || root == nil {
		return false
	}
	if v, ok := root["previous_response_id"].(string); ok && strings.TrimSpace(v) != "" {
		return false
	}
	return true
}
