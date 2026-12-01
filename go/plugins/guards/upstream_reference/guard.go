package upstream_reference

// 引用提取守卫（对齐 .NET UpstreamReferenceGuard.cs）。
// 只解析承载引用的协议字段；从不存储转录内容。

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"
)

const maxIdentifierBytes = 8192
const maxCompactionBytes = 16 * 1024 * 1024

// Guard 引用守卫。
type Guard struct {
	Store *OwnerStore
}

// NewGuard 创建守卫。
func NewGuard(store *OwnerStore) *Guard { return &Guard{Store: store} }

// ResolveRequest 请求侧解析（剥离前提取引用，返回上游约束；无引用返回 nil）。
func (g *Guard) ResolveRequest(ctx context.Context, clientScope, originalRawJSON string) (*Restriction, error) {
	if err := validateScope(clientScope); err != nil {
		return nil, err
	}
	root, err := parseStrict(originalRawJSON)
	if err != nil {
		return nil, err
	}
	seen := map[Lookup]bool{}
	if previous := root["previous_response_id"]; previous != nil {
		if _, isNull := previous.(jsonNull); isNull {
			// null 跳过
		} else if err := addReference(seen, KindResponse, valueString(previous)); err != nil {
			return nil, invalidRef("previous_response_id: invalid identifier")
		}
	}
	if conversation := root["conversation"]; conversation != nil {
		if _, isNull := conversation.(jsonNull); !isNull {
			if convObj, isObj := conversation.(map[string]any); isObj {
				for key := range convObj {
					if key != "id" {
						return nil, invalidRef("conversation: unsupported fields")
					}
				}
			}
			if err := addConversation(seen, conversation); err != nil {
				return nil, invalidRef("conversation: invalid identifier")
			}
		}
	}
	if _, has := root["item_reference"]; has {
		return nil, invalidRef("root: item_reference is unsupported")
	}
	if input, has := root["input"]; has {
		switch t := input.(type) {
		case []any:
			for itemIndex, itemNode := range t {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				item, isObj := itemNode.(map[string]any)
				if !isObj {
					return nil, invalidRef(fmt.Sprintf("input[%d]: expected object", itemIndex))
				}
				hasType := item["type"] != nil
				hasID := item["id"] != nil
				typeStr := ""
				if s, isStr := item["type"].(string); isStr {
					typeStr = s
					hasType = true
				} else if item["type"] != nil {
					hasType = true
				}
				isReference := (hasType && typeStr == "item_reference") || (!hasType && hasID)
				if isReference {
					// 无 type 的 id 对象绝不能绕过归属检查。
					for key := range item {
						if key != "type" && key != "id" {
							return nil, invalidRef(fmt.Sprintf("input[%d]: invalid reference fields", itemIndex))
						}
					}
					if !hasID {
						return nil, invalidRef(fmt.Sprintf("input[%d]: invalid_reference_item", itemIndex))
					}
					if err := addReference(seen, KindItem, valueString(item["id"])); err != nil {
						return nil, invalidRef(fmt.Sprintf("input[%d]: invalid_reference_item", itemIndex))
					}
				} else {
					if hasID && (!hasType || !isExplicitInlineItem(item, typeStr)) {
						return nil, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
					}
					if err := collectCompaction(item, seen); err != nil {
						return nil, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
					}
					allowToolSchemaKeys := typeStr == "additional_tools" || typeStr == "tool_search_output"
					if err := rejectNestedReferences(item, allowToolSchemaKeys, 0); err != nil {
						return nil, err
					}
				}
			}
		case string:
			// 字符串 input 无引用。
		case nil:
			// null input 无引用。
		default:
			return nil, invalidRef("input: unsupported kind")
		}
	}
	lookups := make([]Lookup, 0, len(seen))
	for ref := range seen {
		lookups = append(lookups, ref)
	}
	return g.Store.Resolve(ctx, clientScope, lookups)
}

// CommitOutput 输出侧提交（协议响应根/生命周期事件/输出项事件三类形状）。
func (g *Guard) CommitOutput(ctx context.Context, context Context, bodyOrEventJSON string, native bool) error {
	if err := validateContext(context); err != nil {
		return err
	}
	root, err := parseStrict(bodyOrEventJSON)
	if err != nil {
		return err
	}
	seen := map[Lookup]bool{}
	if response, has := root["response"]; has {
		respObj, isObj := response.(map[string]any)
		if !isObj {
			return invalidRef("")
		}
		if err := collectResponse(respObj, seen, native); err != nil {
			return err
		}
	} else {
		eventType := ""
		if t, isStr := root["type"].(string); isStr {
			eventType = t
		}
		isLifecycle := eventType == "" || eventType == "response" ||
			eventType == "response.created" || eventType == "response.in_progress" ||
			eventType == "response.completed" || eventType == "response.incomplete" ||
			eventType == "response.failed"
		isFlatResponse := false
		if obj, isStr := root["object"].(string); isStr && obj == "response" {
			isFlatResponse = true
		}
		if isLifecycle || isFlatResponse {
			// 旧式扁平生命周期事件把响应本体放在根；仅这些已知生命周期形状合格，
			// delta/事件关联 id 一律不算。
			if err := collectResponse(root, seen, native); err != nil {
				return err
			}
		} else if eventType == "response.output_item.added" || eventType == "response.output_item.done" {
			item, isObj := root["item"].(map[string]any)
			if !isObj {
				return invalidRef("")
			}
			if id, has := item["id"]; has {
				if err := addReference(seen, KindItem, valueString(id)); err != nil {
					return err
				}
			}
			if native && eventType == "response.output_item.done" {
				if err := collectCompaction(item, seen); err != nil {
					return err
				}
			}
		}
		if eventType != "" {
			if conversation, has := root["conversation"]; has && conversation != nil {
				if _, isNull := conversation.(jsonNull); !isNull {
					if err := addConversation(seen, conversation); err != nil {
						return err
					}
				}
			}
		}
	}
	lookups := make([]Lookup, 0, len(seen))
	for ref := range seen {
		lookups = append(lookups, ref)
	}
	return g.Store.Commit(ctx, context, lookups, native)
}

// collectResponse 响应根收集（response id/conversation/output[] 项 id + 原生压缩）。
func collectResponse(response map[string]any, seen map[Lookup]bool, native bool) error {
	if id, has := response["id"]; has {
		if err := addReference(seen, KindResponse, valueString(id)); err != nil {
			return err
		}
	}
	if conversation, has := response["conversation"]; has && conversation != nil {
		if _, isNull := conversation.(jsonNull); !isNull {
			if err := addConversation(seen, conversation); err != nil {
				return err
			}
		}
	}
	if output, has := response["output"]; has {
		items, isArr := output.([]any)
		if !isArr {
			return invalidRef("")
		}
		for _, itemNode := range items {
			item, isObj := itemNode.(map[string]any)
			if !isObj {
				return invalidRef("")
			}
			if id, has := item["id"]; has {
				if err := addReference(seen, KindItem, valueString(id)); err != nil {
					return err
				}
			}
			if native {
				if err := collectCompaction(item, seen); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// collectCompaction 压缩项引用提取（本网关自有容器前缀豁免）。
func collectCompaction(item map[string]any, seen map[Lookup]bool) error {
	typ := valueString(item["type"])
	if typ != "compaction" && typ != "compaction_summary" {
		return nil
	}
	encrypted, has := item["encrypted_content"]
	if !has {
		return invalidRef("")
	}
	value, isStr := encrypted.(string)
	if !isStr {
		return invalidRef("")
	}
	if strings.HasPrefix(value, "aitool-compact-v1:") || strings.HasPrefix(value, "magpie1:") {
		return nil
	}
	return addReference(seen, KindCompaction, value)
}

// addConversation 会话引用（对象取 id；标量直取）。
func addConversation(seen map[Lookup]bool, conversation any) error {
	if convObj, isObj := conversation.(map[string]any); isObj {
		id, has := convObj["id"]
		if !has {
			return invalidRef("")
		}
		return addReference(seen, KindConversation, valueString(id))
	}
	return addReference(seen, KindConversation, valueString(conversation))
}

// addReference 引用入集（字符串限定 + 长度上限 + SHA-256 hex 小写摘要；≤256 引用）。
func addReference(seen map[Lookup]bool, kind int, value string) error {
	limit := maxIdentifierBytes
	if kind == KindCompaction {
		limit = maxCompactionBytes
	}
	if strings.TrimSpace(value) == "" || len(value) > limit || !utf8.ValidString(value) {
		return invalidRef("")
	}
	sum := sha256.Sum256([]byte(value))
	lookup := Lookup{Kind: kind, Digest: hex.EncodeToString(sum[:])}
	seen[lookup] = true
	if len(seen) > MaxReferences {
		return invalidRef("")
	}
	return nil
}

// valueString JSON 值 → 字符串（非字符串原样转文本供校验拒绝）。
func valueString(v any) string {
	if s, isStr := v.(string); isStr {
		return s
	}
	if v == nil {
		return ""
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// jsonNull JSON null 标记（encoding/json 解码 map 时 null → nil，无差别；
// 依赖 nil 判断即可，此类型仅为可读性保留）。
type jsonNull struct{}

// ---- 内联历史项族校验（对齐 .NET IsExplicitInlineItem 全表）----

func isExplicitInlineItem(item map[string]any, typ string) bool {
	if !hasString(item, "id", false) || !validOptionalStatus(item) {
		return false
	}
	switch typ {
	case "message":
		return hasOnly(item, "type", "id", "role", "content", "status", "phase", "channel", "end_turn") &&
			hasString(item, "role", false) &&
			isOneOf(valueString(item["role"]), "user", "assistant", "system", "developer") &&
			hasTextOrContent(item, "content") &&
			optionalString(item, "phase", false) &&
			optionalString(item, "channel", false) &&
			optionalBoolean(item, "end_turn")
	case "function_call":
		return hasOnly(item, "type", "id", "call_id", "name", "namespace", "arguments", "status") &&
			optionalString(item, "namespace", false) && hasString(item, "call_id", false) &&
			hasString(item, "name", false) && hasString(item, "arguments", true)
	case "function_call_output":
		return hasOnly(item, "type", "id", "call_id", "output", "status") &&
			hasString(item, "call_id", false) && hasTextOrContent(item, "output")
	case "custom_tool_call":
		return hasOnly(item, "type", "id", "call_id", "name", "namespace", "input", "status") &&
			optionalString(item, "namespace", false) && hasString(item, "call_id", false) &&
			hasString(item, "name", false) && hasString(item, "input", true)
	case "custom_tool_call_output":
		return hasOnly(item, "type", "id", "call_id", "name", "output", "status") &&
			optionalString(item, "name", false) && hasString(item, "call_id", false) &&
			hasTextOrContent(item, "output")
	case "local_shell_call":
		return hasOnly(item, "type", "id", "call_id", "action", "status") &&
			hasString(item, "call_id", false) &&
			isObject(item["action"])
	case "local_shell_call_output":
		return hasOnly(item, "type", "id", "call_id", "output", "status") &&
			hasString(item, "call_id", false) && hasTextOrContent(item, "output")
	case "shell_call":
		return hasOnly(item, "type", "id", "call_id", "action", "environment", "status") &&
			hasString(item, "call_id", false) && isObject(item["action"])
	case "shell_call_output":
		return hasOnly(item, "type", "id", "call_id", "output", "max_output_length", "status") &&
			hasString(item, "call_id", false) && hasShellOutput(item)
	case "apply_patch_call":
		return hasOnly(item, "type", "id", "call_id", "operation", "status") &&
			hasString(item, "call_id", false) && isObject(item["operation"])
	case "apply_patch_call_output":
		return hasOnly(item, "type", "id", "call_id", "output", "status") &&
			hasString(item, "call_id", false) &&
			(optionalString(item, "output", true) || hasTextOrContent(item, "output"))
	case "reasoning":
		_, hasSummary := item["summary"]
		summaryOK := hasSummary && isArray(item["summary"])
		encryptedOK := hasString(item, "encrypted_content", false)
		return hasOnly(item, "type", "id", "summary", "content", "encrypted_content", "status") &&
			(summaryOK || encryptedOK) &&
			optionalTypedTextArray(item, "summary", "summary_text") &&
			optionalTypedTextArray(item, "content", "reasoning_text", "text") &&
			optionalString(item, "encrypted_content", true)
	case "compaction", "compaction_summary":
		return hasOnly(item, "type", "id", "encrypted_content", "status") &&
			hasString(item, "encrypted_content", false)
	case "web_search_call":
		action, isObj := item["action"].(map[string]any)
		return hasOnly(item, "type", "id", "status", "action") && isObj && hasString(action, "type", false)
	case "file_search_call":
		_, hasQueries := item["queries"]
		return hasOnly(item, "type", "id", "queries", "results", "status") &&
			hasQueries && isArray(item["queries"])
	case "code_interpreter_call":
		_, hasOutputs := item["outputs"]
		return hasOnly(item, "type", "id", "container_id", "code", "outputs", "status") &&
			optionalString(item, "container_id", true) &&
			(optionalString(item, "code", true) || hasString(item, "container_id", false) || hasOutputs)
	case "image_generation_call":
		_, hasResult := item["result"]
		return hasOnly(item, "type", "id", "result", "status") &&
			optionalString(item, "result", true) && (hasResult || hasString(item, "status", false))
	case "mcp_call":
		return hasOnly(item, "type", "id", "server_label", "name", "arguments", "output", "error", "status") &&
			hasString(item, "server_label", false) && hasString(item, "name", false) &&
			hasString(item, "arguments", true) && optionalString(item, "output", true)
	case "mcp_list_tools":
		_, hasTools := item["tools"]
		return hasOnly(item, "type", "id", "server_label", "tools", "error", "status") &&
			hasString(item, "server_label", false) && hasTools && isArray(item["tools"])
	case "mcp_approval_request":
		return hasOnly(item, "type", "id", "server_label", "name", "arguments", "status") &&
			hasString(item, "server_label", false) && hasString(item, "name", false) &&
			hasString(item, "arguments", true)
	case "mcp_approval_response":
		approve := item["approve"]
		approveOK := approve == true || approve == false
		return hasOnly(item, "type", "id", "approval_request_id", "approve", "reason", "status") &&
			hasString(item, "approval_request_id", false) && approveOK &&
			optionalString(item, "reason", false)
	case "computer_call":
		_, isObj := item["action"].(map[string]any)
		return hasOnly(item, "type", "id", "call_id", "action", "pending_safety_checks", "status") &&
			hasString(item, "call_id", false) && isObj
	case "computer_call_output":
		output := item["output"]
		outputOK := isObject(output) || isString(output) || isArray(output)
		return hasOnly(item, "type", "id", "call_id", "output", "acknowledged_safety_checks", "status") &&
			hasString(item, "call_id", false) && outputOK
	case "additional_tools":
		_, hasTools := item["tools"]
		return hasOnly(item, "type", "id", "role", "tools") &&
			hasString(item, "role", false) && hasTools && isArray(item["tools"])
	case "tool_search_call":
		args := item["arguments"]
		return hasOnly(item, "type", "id", "call_id", "execution", "arguments", "status") &&
			hasString(item, "call_id", false) && (isObject(args) || isString(args))
	case "tool_search_output":
		_, hasTools := item["tools"]
		return hasOnly(item, "type", "id", "call_id", "execution", "tools", "status") &&
			hasString(item, "call_id", false) && hasTools && isArray(item["tools"])
	default:
		return false
	}
}

// rejectNestedReferences 嵌套引用拒绝（item_reference / previous_response_id / conversation）。
func rejectNestedReferences(element any, allowToolSchemaKeys bool, depth int) error {
	switch t := element.(type) {
	case map[string]any:
		if typ, isStr := t["type"].(string); isStr && typ == "item_reference" {
			return invalidRef("")
		}
		for key, value := range t {
			if key == "item_reference" || key == "previous_response_id" || key == "conversation" {
				return invalidRef("")
			}
			// additional_tools / tool_search_output 的工具声明 schema 合法定义名为
			// "conversation" 的参数键：depth 0 豁免。
			if allowToolSchemaKeys && depth == 0 && key == "tools" {
				continue
			}
			if err := rejectNestedReferences(value, allowToolSchemaKeys, depth+1); err != nil {
				return err
			}
		}
	case []any:
		for _, item := range t {
			if err := rejectNestedReferences(item, allowToolSchemaKeys, depth+1); err != nil {
				return err
			}
		}
	}
	return nil
}

// ---- 形状判别帮手 ----

func hasOnly(item map[string]any, fields ...string) bool {
	allowed := map[string]bool{}
	for _, f := range fields {
		allowed[f] = true
	}
	for key := range item {
		if !allowed[key] {
			return false
		}
	}
	return true
}

func hasString(item map[string]any, name string, allowEmpty bool) bool {
	v, has := item[name]
	if !has {
		return false
	}
	s, isStr := v.(string)
	if !isStr {
		return false
	}
	return allowEmpty || strings.TrimSpace(s) != ""
}

func optionalString(item map[string]any, name string, nullable bool) bool {
	v, has := item[name]
	if !has {
		return true
	}
	if _, isStr := v.(string); isStr {
		return true
	}
	return nullable && v == nil
}

func optionalBoolean(item map[string]any, name string) bool {
	v, has := item[name]
	if !has {
		return true
	}
	_, isBool := v.(bool)
	return isBool
}

func validOptionalStatus(item map[string]any) bool {
	status, has := item["status"]
	if !has {
		return true
	}
	s, isStr := status.(string)
	if !isStr {
		return false
	}
	return isOneOf(s, "in_progress", "completed", "incomplete", "calling", "failed")
}

func hasTextOrContent(item map[string]any, name string) bool {
	content, has := item[name]
	if !has {
		return false
	}
	if isString(content) {
		return true
	}
	parts, isArr := content.([]any)
	if !isArr {
		return false
	}
	for _, part := range parts {
		if !isInlineContentPart(part) {
			return false
		}
	}
	return true
}

func isInlineContentPart(part any) bool {
	po, isObj := part.(map[string]any)
	if !isObj || !hasString(po, "type", false) {
		return false
	}
	switch valueString(po["type"]) {
	case "input_text", "output_text", "text":
		return hasString(po, "text", true)
	case "refusal":
		return hasString(po, "refusal", true)
	case "input_image":
		return hasString(po, "image_url", false) || hasString(po, "file_id", false)
	case "input_file":
		return hasString(po, "file_data", false) || hasString(po, "file_id", false) || hasString(po, "file_url", false)
	case "input_audio":
		audio, isAudioObj := po["input_audio"].(map[string]any)
		return isAudioObj && hasString(audio, "data", false) && hasString(audio, "format", false)
	default:
		return false
	}
}

func optionalTypedTextArray(item map[string]any, name string, expectedTypes ...string) bool {
	values, has := item[name]
	if !has || values == nil {
		return true
	}
	arr, isArr := values.([]any)
	if !isArr {
		return false
	}
	for _, part := range arr {
		po, isObj := part.(map[string]any)
		if !isObj || !hasOnly(po, "type", "text") {
			return false
		}
		typ := valueString(po["type"])
		matched := false
		for _, expected := range expectedTypes {
			if typ == expected {
				matched = true
				break
			}
		}
		if !matched || !hasString(po, "text", true) {
			return false
		}
	}
	return true
}

func hasShellOutput(item map[string]any) bool {
	output, has := item["output"]
	if !has {
		return false
	}
	if isString(output) {
		return true
	}
	arr, isArr := output.([]any)
	if !isArr {
		return false
	}
	for _, entry := range arr {
		if _, isObj := entry.(map[string]any); !isObj {
			return false
		}
	}
	return true
}

func isString(v any) bool {
	_, ok := v.(string)
	return ok
}

func isArray(v any) bool {
	_, ok := v.([]any)
	return ok
}

func isObject(v any) bool {
	_, ok := v.(map[string]any)
	return ok
}

func isOneOf(s string, options ...string) bool {
	for _, o := range options {
		if s == o {
			return true
		}
	}
	return false
}

// parseStrict 严格解析：语法合法 + 根为对象 + 任意层重复键拒绝。
func parseStrict(raw string) (map[string]any, error) {
	dec := json.NewDecoder(bytes.NewReader([]byte(raw)))
	dec.UseNumber()
	var root map[string]any
	if err := dec.Decode(&root); err != nil || root == nil {
		return nil, invalidRef("json: invalid syntax")
	}
	// 语法尾巴拒绝（.NET JsonDocument 默认严格单值）。
	if dec.More() {
		return nil, invalidRef("json: invalid syntax")
	}
	// 重复键检测（token 流重放）。
	if err := rejectDuplicates(raw); err != nil {
		return nil, err
	}
	return root, nil
}

// rejectDuplicates token 流逐对象键唯一性检查（严格追踪 expectKey，避免把字符串字段值误判为属性名）。
func rejectDuplicates(raw string) error {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()

	type frame struct {
		isObject  bool
		expectKey bool
		keys      map[string]bool
	}
	stack := []*frame{}
	for {
		tok, err := dec.Token()
		if err != nil {
			return nil // 顶层 Decode 已保证语法
		}
		if delim, isDelim := tok.(json.Delim); isDelim {
			switch delim {
			case '{':
				stack = append(stack, &frame{isObject: true, expectKey: true, keys: map[string]bool{}})
			case '[':
				stack = append(stack, &frame{isObject: false})
			case '}', ']':
				stack = stack[:len(stack)-1]
				if len(stack) > 0 && stack[len(stack)-1].isObject {
					stack[len(stack)-1].expectKey = true
				}
			}
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1].isObject {
			top := stack[len(stack)-1]
			if !top.expectKey {
				top.expectKey = true
				continue
			}
			key, isStr := tok.(string)
			if !isStr {
				return invalidRef("json: expected property name")
			}
			if top.keys[key] {
				return invalidRef("json: duplicate property")
			}
			top.keys[key] = true
			top.expectKey = false
		}
	}
}
