package responses

// 流式事件比较辅助：拆分 SSE 事件→剥离随机字段→逐事件深度比对。

import (
	"encoding/json"
	"strings"
	"testing"
)

// splitSSEEvents 拆分拼接的 SSE 事件文本为独立事件字符串列表。
func splitSSEEvents(text string) []string {
	var out []string
	for _, blk := range strings.Split(text, "\n\n") {
		blk = strings.TrimSpace(blk)
		if blk != "" {
			out = append(out, blk)
		}
	}
	return out
}

// parseSSEEvent 提取事件类型和数据。
func parseSSEEvent(ev string) (string, map[string]any) {
	var eventType string
	var data string
	for _, line := range strings.Split(ev, "\n") {
		if strings.HasPrefix(line, "event: ") {
			eventType = strings.TrimPrefix(line, "event: ")
		} else if strings.HasPrefix(line, "data: ") {
			data = strings.TrimPrefix(line, "data: ")
		}
	}
	var v map[string]any
	json.Unmarshal([]byte(data), &v) //nolint:errcheck
	return eventType, v
}

// stripVolatileJSON 递归剥随机字段（id/created_at/created/model/item_id）。
func stripVolatileJSON(v any) {
	m, ok := v.(map[string]any)
	if !ok {
		if arr, isArr := v.([]any); isArr {
			for _, item := range arr {
				stripVolatileJSON(item)
			}
		}
		return
	}
	delete(m, "created_at")
	delete(m, "created")
	delete(m, "model")
	delete(m, "item_id")
	if id, ok := m["id"].(string); ok {
		if strings.HasPrefix(id, "msg_") || strings.HasPrefix(id, "resp_") ||
			strings.HasPrefix(id, "chatcmpl-") {
			m["id"] = "<id>"
		}
	}
	for _, child := range m {
		stripVolatileJSON(child)
	}
}

// compareStreamEvents 拆分+剥离+逐事件比对。
func compareStreamEvents(t *testing.T, wantAll, gotAll string) {
	t.Helper()
	wantEvs := splitSSEEvents(wantAll)
	gotEvs := splitSSEEvents(gotAll)
	if len(wantEvs) != len(gotEvs) {
		t.Fatalf("事件数不一致: want %d got %d", len(wantEvs), len(gotEvs))
	}
	for i := range wantEvs {
		wType, wData := parseSSEEvent(wantEvs[i])
		gType, gData := parseSSEEvent(gotEvs[i])
		if wType != gType {
			t.Fatalf("事件 %d 类型不一致: want=%s got=%s", i, wType, gType)
		}
		stripVolatileJSON(wData)
		stripVolatileJSON(gData)
		wb, _ := json.Marshal(wData)
		gb, _ := json.Marshal(gData)
		if string(wb) != string(gb) {
			t.Fatalf("事件 %d (%s) 数据不一致:\nwant=%s\ngot =%s", i, wType, wb, gb)
		}
	}
}
