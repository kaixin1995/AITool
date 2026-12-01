package a2r

// ResponsesToolEntry 展平后的 Responses 工具条目。
type ResponsesToolEntry struct {
	Tool      map[string]any
	Namespace string
}

// FlatToolName 对齐 .NET FlatToolName：namespace 展平为 ns__name（functions 例外）。
func FlatToolName(ns, name string) string { return flatToolName(ns, name) }

// BuildResponsesToolNameMaps 生成长工具名缩短正反向映射（64 字符封顶 + 冲突去重）。
func BuildResponsesToolNameMaps(names []string) (forward, reverse map[string]string) {
	return buildResponsesToolNameMaps(names)
}

// MapShortToolName 将工具名按映射表缩短（保底截断 <=64 字符）。
func MapShortToolName(name string, forward map[string]string) string {
	return mapShortToolName(name, forward)
}

// CustomToolSchema 返回 custom tool 转 Chat/Anthropic function 时的标准 input Schema。
func CustomToolSchema() map[string]any { return customToolSchema() }

// ResponsesToolsIter 展平顶层 tools 与 input 内 additional_tools / tool_search_output。
func ResponsesToolsIter(root map[string]any) []ResponsesToolEntry {
	entries := responsesToolsIter(root)
	out := make([]ResponsesToolEntry, len(entries))
	for i, e := range entries {
		out[i] = ResponsesToolEntry{Tool: e.tool, Namespace: e.ns}
	}
	return out
}

// ApplyResponsesAllowedTools 展开并校检 tool_choice=allowed_tools。
func ApplyResponsesAllowedTools(root map[string]any) (map[string]any, error) {
	return applyResponsesAllowedTools(root)
}

// BuildToolArgumentsDone 构造工具参数完成 SSE 事件。
func BuildToolArgumentsDone(item map[string]any, outputIndex int) string {
	return buildToolArgumentsDone(item, outputIndex)
}

// BuildResponsesEventObj 构造对象型 Responses SSE 事件。
func BuildResponsesEventObj(eventType string, data map[string]any, outputIndex, contentIndex int, itemID string) string {
	return buildResponsesEventObj(eventType, data, outputIndex, contentIndex, itemID)
}

// BuildResponsesEventDelta 构造文本增量/完成 Responses SSE 事件。
func BuildResponsesEventDelta(eventType, deltaText string, outputIndex, contentIndex int, itemID string) string {
	return buildResponsesEventDelta(eventType, deltaText, outputIndex, contentIndex, itemID)
}
