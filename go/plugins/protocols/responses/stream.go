package responses

// G4.3 流式状态机：ChatToResponsesStreamState（Chat chunks → Responses SSE events）。

import (
	"encoding/json"
	"strings"
	"time"
)

// ChatToResponsesStreamState Chat→Responses 流式状态。
type ChatToResponsesStreamState struct {
	ResponseID string
	MessageID  string
	CreatedAt  int64
	Started    bool
	ItemAdded  bool
	PartAdded  bool
	TextDone   bool
	Completed  bool
	TextBuf    string
	Model      string
}

// NewChatToResponsesState 构造。
func NewChatToResponsesState() *ChatToResponsesStreamState {
	return &ChatToResponsesStreamState{
		ResponseID: "resp_" + randHex(24),
		MessageID:  "msg_" + randHex(24),
		CreatedAt:  time.Now().Unix(),
	}
}

func sseEvent(event, data string) string {
	return "event: " + event + "\ndata: " + data + "\n\n"
}

func mustJSON(v any) string { b, _ := json.Marshal(v); return string(b) }

func fnum(v any) float64 { f, _ := v.(float64); return f }

func (s *ChatToResponsesStreamState) responseSnapshot(status string) map[string]any {
	return map[string]any{
		"id": s.ResponseID, "object": "response",
		"created_at": s.CreatedAt, "status": status,
		"model": s.Model, "output": []any{}, "usage": nil,
	}
}

// ConvertChunk Chat chunk → 0..n Responses SSE 事件。
func (s *ChatToResponsesStreamState) ConvertChunk(chunkJSON string) string {
	var out strings.Builder
	var root map[string]any
	if json.Unmarshal([]byte(chunkJSON), &root) != nil {
		return ""
	}
	if !s.Started {
		s.Started = true
		out.WriteString(sseEvent("response.created", mustJSON(map[string]any{
			"type": "response.created", "response": s.responseSnapshot("in_progress"),
		})))
		out.WriteString(sseEvent("response.in_progress", mustJSON(map[string]any{
			"type": "response.in_progress", "response": s.responseSnapshot("in_progress"),
		})))
	}
	for _, c := range arrOf(root["choices"]) {
		choice := mapOf(c)
		if choice == nil {
			continue
		}
		delta := mapOf(choice["delta"])
		if delta == nil {
			continue
		}
		if _, hasRole := delta["role"]; hasRole && !s.ItemAdded {
			s.ItemAdded = true
			out.WriteString(sseEvent("response.output_item.added", mustJSON(map[string]any{
				"type": "response.output_item.added", "output_index": 0,
				"item": map[string]any{
					"type": "message", "id": s.MessageID, "status": "in_progress",
					"role": "assistant", "content": []any{},
				},
			})))
			out.WriteString(sseEvent("response.content_part.added", mustJSON(map[string]any{
				"type": "response.content_part.added", "output_index": 0, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": ""},
			})))
			s.PartAdded = true
		}
		if ct, ok := delta["content"].(string); ok && ct != "" {
			s.TextBuf += ct
			out.WriteString(sseEvent("response.output_text.delta", mustJSON(map[string]any{
				"type": "response.output_text.delta", "delta": ct,
				"output_index": 0, "content_index": 0, "item_id": s.MessageID,
			})))
		}
		if fr, ok := choice["finish_reason"].(string); ok && fr != "" && !s.TextDone {
			s.TextDone = true
			out.WriteString(sseEvent("response.output_text.done", mustJSON(map[string]any{
				"type": "response.output_text.done", "text": s.TextBuf,
				"output_index": 0, "content_index": 0, "item_id": s.MessageID,
			})))
			out.WriteString(sseEvent("response.content_part.done", mustJSON(map[string]any{
				"type": "response.content_part.done", "output_index": 0, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": s.TextBuf},
			})))
			out.WriteString(sseEvent("response.output_item.done", mustJSON(map[string]any{
				"type": "response.output_item.done", "output_index": 0,
				"item": map[string]any{
					"type": "message", "id": s.MessageID, "status": "completed",
					"role": "assistant",
					"content": []any{map[string]any{"type": "output_text", "text": s.TextBuf}},
				},
			})))
			usage := mapOf(root["usage"])
			if usage == nil {
				usage = map[string]any{}
			}
			in := fnum(usage["prompt_tokens"])
			outP := fnum(usage["completion_tokens"])
			resp := s.responseSnapshot("completed")
			resp["incomplete_details"] = nil
			resp["error"] = nil
			resp["output"] = []any{map[string]any{
				"type": "message", "id": s.MessageID, "status": "completed",
				"role": "assistant",
				"content": []any{map[string]any{"type": "output_text", "text": s.TextBuf}},
			}}
			resp["usage"] = map[string]any{
				"prompt_tokens": in, "completion_tokens": outP,
				"total_tokens":        in + outP,
				"input_tokens":        in, "output_tokens": outP,
				"total_output_tokens": outP,
				"input_tokens_details": map[string]any{"cached_tokens": 0},
					"prompt_tokens_details": map[string]any{"cached_tokens": 0},
			}
			out.WriteString(sseEvent("response.completed", mustJSON(map[string]any{
				"type": "response.completed", "response": resp,
			})))
			s.Completed = true
		}
	}
	return out.String()
}

// FlushChatResponsesCompletion 收尾兜底。
func (s *ChatToResponsesStreamState) FlushChatResponsesCompletion() string {
	if s.Completed {
		return ""
	}
	var out strings.Builder
	if !s.ItemAdded {
		out.WriteString(sseEvent("response.output_item.added", mustJSON(map[string]any{
			"type": "response.output_item.added", "output_index": 0,
			"item": map[string]any{
				"type": "message", "id": s.MessageID, "status": "in_progress",
				"role": "assistant", "content": []any{},
			},
		})))
		s.ItemAdded = true
	}
	out.WriteString(sseEvent("response.output_text.done", mustJSON(map[string]any{
		"type": "response.output_text.done", "text": s.TextBuf,
		"output_index": 0, "content_index": 0, "item_id": s.MessageID,
	})))
	out.WriteString(sseEvent("response.content_part.done", mustJSON(map[string]any{
		"type": "response.content_part.done", "output_index": 0, "content_index": 0,
		"part": map[string]any{"type": "output_text", "text": s.TextBuf},
	})))
	out.WriteString(sseEvent("response.output_item.done", mustJSON(map[string]any{
		"type": "response.output_item.done", "output_index": 0,
		"item": map[string]any{
			"type": "message", "id": s.MessageID, "status": "completed",
			"role": "assistant",
			"content": []any{map[string]any{"type": "output_text", "text": s.TextBuf}},
		},
	})))
	resp := s.responseSnapshot("completed")
	resp["incomplete_details"] = nil
	resp["error"] = nil
	resp["output"] = []any{map[string]any{
		"type": "message", "id": s.MessageID, "status": "completed",
		"role": "assistant",
		"content": []any{map[string]any{"type": "output_text", "text": s.TextBuf}},
	}}
	resp["usage"] = map[string]any{
		"prompt_tokens": 0, "completion_tokens": 0, "total_tokens": 0,
		"input_tokens": 0, "output_tokens": 0, "total_output_tokens": 0,
		"input_tokens_details": map[string]any{"cached_tokens": 0},
					"prompt_tokens_details": map[string]any{"cached_tokens": 0},
	}
	out.WriteString(sseEvent("response.completed", mustJSON(map[string]any{
		"type": "response.completed", "response": resp,
	})))
	s.Completed = true
	return out.String()
}

func init() { _ = strings.TrimSpace }
