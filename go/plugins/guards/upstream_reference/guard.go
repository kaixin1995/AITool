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
	"slices"
	"sort"
	"strings"
	"unicode/utf8"
)

const (
	maxIdentifierBytes = 8192
	maxCompactionBytes = 16 * 1024 * 1024
	maxUnknownFamilies = 8
	maxLabelLength     = 64
)

// knownInlineItemTypes 具备显式载荷白名单的内联历史条目家族；除此之外视为未知家族。
var knownInlineItemTypes = map[string]bool{
	"message": true, "function_call": true, "function_call_output": true,
	"custom_tool_call": true, "custom_tool_call_output": true,
	"local_shell_call": true, "local_shell_call_output": true,
	"shell_call": true, "shell_call_output": true,
	"apply_patch_call": true, "apply_patch_call_output": true,
	"reasoning": true, "compaction": true, "compaction_summary": true,
	"web_search_call": true, "file_search_call": true,
	"code_interpreter_call": true, "image_generation_call": true,
	"mcp_call": true, "mcp_list_tools": true,
	"mcp_approval_request": true, "mcp_approval_response": true,
	"computer_call": true, "computer_call_output": true,
	"additional_tools": true, "tool_search_call": true, "tool_search_output": true,
}

// commonInlinePassthroughMetaFields 所有已知内联历史条目家族通用支持的可选透传元数据键
// （不含 item_reference 或无 type 纯 {id} 引用；存在时必须为 null 或 JSON 对象，内部仍受嵌套引用检查）。
var commonInlinePassthroughMetaFields = []string{
	"metadata",
	"internal_chat_message_metadata_passthrough",
}

// Guard 引用守卫。
type Guard struct {
	Store *OwnerStore
}

// NewGuard 创建守卫。
func NewGuard(store *OwnerStore) *Guard { return &Guard{Store: store} }

// ResolveRequest 请求侧解析（严格 Reject 策略；兼容旧调用方）。
func (g *Guard) ResolveRequest(ctx context.Context, clientScope, originalRawJSON string) (*Restriction, error) {
	res, err := g.ResolveRequestDetailed(ctx, clientScope, originalRawJSON, PolicyReject)
	if err != nil {
		return nil, err
	}
	return res.Restriction, nil
}

// ResolveRequestDetailed 带未知家族策略的请求侧引用解析。
// Reject 保持全白名单闭失败；Warn 对未知家族执行跨 scope id 探针（命中他方立即硬拒，否则放行并输出消毒遥测标签）。
func (g *Guard) ResolveRequestDetailed(ctx context.Context, clientScope, originalRawJSON string, policy UnknownItemPolicy) (ReferenceResolution, error) {
	if err := ctx.Err(); err != nil {
		return ReferenceResolution{}, err
	}
	if err := validateScope(clientScope); err != nil {
		return ReferenceResolution{}, err
	}
	root, err := parseStrict(originalRawJSON)
	if err != nil {
		return ReferenceResolution{}, err
	}
	seen := map[Lookup]bool{}
	var unknownFamilies []UnknownItemFamily
	if previous := root["previous_response_id"]; previous != nil {
		if _, isNull := previous.(jsonNull); isNull {
			// null 跳过
		} else if err := addReference(seen, KindResponse, valueString(previous)); err != nil {
			return ReferenceResolution{}, invalidRef("previous_response_id: invalid identifier")
		}
	}
	if conversation := root["conversation"]; conversation != nil {
		if _, isNull := conversation.(jsonNull); !isNull {
			if convObj, isObj := conversation.(map[string]any); isObj {
				for key := range convObj {
					if key != "id" {
						return ReferenceResolution{}, invalidRef("conversation: unsupported fields")
					}
				}
			}
			if err := addConversation(seen, conversation); err != nil {
				return ReferenceResolution{}, invalidRef("conversation: invalid identifier")
			}
		}
	}
	if _, has := root["item_reference"]; has {
		return ReferenceResolution{}, invalidRef("root: item_reference is unsupported")
	}
	if input, has := root["input"]; has {
		switch t := input.(type) {
		case []any:
			for itemIndex, itemNode := range t {
				if err := ctx.Err(); err != nil {
					return ReferenceResolution{}, err
				}
				item, isObj := itemNode.(map[string]any)
				if !isObj {
					return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: expected object", itemIndex))
				}
				idVal, hasID := item["id"]
				typeVal, hasType := item["type"]
				typeStr, typeIsStr := typeVal.(string)
				isReference := (hasType && typeIsStr && typeStr == "item_reference") || (!hasType && hasID)
				if isReference {
					// 无 type 的 id 对象绝不能绕过归属检查。
					for key := range item {
						if key != "type" && key != "id" {
							return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid reference fields", itemIndex))
						}
					}
					if !hasID {
						return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_reference_item", itemIndex))
					}
					if err := addReference(seen, KindItem, valueString(idVal)); err != nil {
						return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_reference_item", itemIndex))
					}
				} else {
					knownFamily := typeIsStr && knownInlineItemTypes[typeStr]
					if hasID && idVal != nil {
						if !typeIsStr {
							return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
						}
						if knownFamily {
							// 已知家族缺失必需载荷或已知字段类型非法属于引用走私形状：任何策略都必须闭失败。
							if !hasRequiredInlinePayload(item, typeStr) {
								return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
							}
							// 已知家族载荷齐全但携带白名单外的未来扩展字段：Reject 严格拒绝，Warn 走跨 scope 探针后优雅放行。
							if !hasOnlyAllowedInlineFields(item, typeStr) {
								if policy == PolicyReject {
									return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
								}
								if err := g.admitUnknownFamily(ctx, itemIndex, item, typeStr, true, idVal, clientScope, &unknownFamilies); err != nil {
									return ReferenceResolution{}, err
								}
							}
						} else {
							if policy == PolicyReject {
								return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
							}
							if err := g.admitUnknownFamily(ctx, itemIndex, item, typeStr, false, idVal, clientScope, &unknownFamilies); err != nil {
								return ReferenceResolution{}, err
							}
						}
					}
					if err := collectCompaction(item, seen); err != nil {
						return ReferenceResolution{}, invalidRef(fmt.Sprintf("input[%d]: invalid_inline_item", itemIndex))
					}
					allowToolSchemaKeys := typeIsStr && (typeStr == "additional_tools" || typeStr == "tool_search_output")
					if err := rejectNestedReferences(item, allowToolSchemaKeys, 0); err != nil {
						return ReferenceResolution{}, err
					}
				}
			}
		case string:
			// 字符串 input 无引用。
		case nil:
			// null input 无引用。
		default:
			return ReferenceResolution{}, invalidRef("input: unsupported kind")
		}
	}
	lookups := make([]Lookup, 0, len(seen))
	for ref := range seen {
		lookups = append(lookups, ref)
	}
	rest, err := g.Store.Resolve(ctx, clientScope, lookups)
	if err != nil {
		return ReferenceResolution{}, err
	}
	return ReferenceResolution{Restriction: rest, UnknownFamilies: unknownFamilies}, nil
}

// admitUnknownFamily 收集脱敏后的未知条目家族或已知家族未知扩展字段形状，并对携带 id 做跨 scope 归属探针（命中他方则硬拒）。
func (g *Guard) admitUnknownFamily(ctx context.Context, itemIndex int, item map[string]any, itemType string, knownType bool, idVal any, clientScope string, unknownFamilies *[]UnknownItemFamily) error {
	fieldSet := make(map[string]struct{}, len(item))
	for k := range item {
		fieldSet[sanitizeLabel(k)] = struct{}{}
	}
	fields := make([]string, 0, len(fieldSet))
	for f := range fieldSet {
		fields = append(fields, f)
	}
	sort.Strings(fields)
	if len(fields) > 8 {
		fields = fields[:8]
	}
	family := UnknownItemFamily{
		Type:      sanitizeLabel(itemType),
		Fields:    fields,
		KnownType: knownType,
	}
	if len(*unknownFamilies) < maxUnknownFamilies {
		dup := false
		for _, existing := range *unknownFamilies {
			if existing.Type == family.Type && existing.KnownType == family.KnownType && slices.Equal(existing.Fields, family.Fields) {
				dup = true
				break
			}
		}
		if !dup {
			*unknownFamilies = append(*unknownFamilies, family)
		}
	}
	idStr, isStr := idVal.(string)
	if !isStr || strings.TrimSpace(idStr) == "" || !utf8.ValidString(idStr) {
		return nil
	}
	rawBytes := []byte(idStr)
	defer clear(rawBytes)
	if len(rawBytes) > maxIdentifierBytes {
		return nil
	}
	sum := sha256.Sum256(rawBytes)
	digest := hex.EncodeToString(sum[:])
	own, err := g.Store.ProbeOwnership(ctx, clientScope, Lookup{Kind: KindItem, Digest: digest})
	if err != nil {
		return err
	}
	if own == IDOwnershipOwnedByOther {
		return &ReferenceError{
			Code:       "reference_owner_mismatch",
			Message:    "The request item belongs to a different upstream owner.",
			Diagnostic: fmt.Sprintf("input[%d]: type=%s; reason=unknown_family_foreign_id", itemIndex, family.Type),
		}
	}
	return nil
}

// sanitizeLabel 保守协议标识符字符集过滤（^[a-z][a-zA-Z0-9_.]{0,63}$），不匹配折叠为 "unknown"。
func sanitizeLabel(value string) string {
	if value == "" || len(value) > maxLabelLength {
		return "unknown"
	}
	if value[0] < 'a' || value[0] > 'z' {
		return "unknown"
	}
	for i := 1; i < len(value); i++ {
		c := value[i]
		isAlphaNum := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9')
		if !isAlphaNum && c != '_' && c != '.' {
			return "unknown"
		}
	}
	return value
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
			if id, has := item["id"]; has && id != nil {
				if idStr, isStr := id.(string); !isStr || strings.TrimSpace(idStr) != "" {
					if err := addReference(seen, KindItem, valueString(id)); err != nil {
						return err
					}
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
	if id, has := response["id"]; has && id != nil {
		if idStr, isStr := id.(string); !isStr || strings.TrimSpace(idStr) != "" {
			if err := addReference(seen, KindResponse, valueString(id)); err != nil {
				return err
			}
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
			if id, has := item["id"]; has && id != nil {
				if idStr, isStr := id.(string); !isStr || strings.TrimSpace(idStr) != "" {
					if err := addReference(seen, KindItem, valueString(id)); err != nil {
						return err
					}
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

// ---- 内联历史项族校验（两层拆分：核心必需载荷校验 + 允许字段白名单校验）----

func isExplicitInlineItem(item map[string]any, typ string) bool {
	return hasRequiredInlinePayload(item, typ) && hasOnlyAllowedInlineFields(item, typ)
}

// hasRequiredInlinePayload 校验已知内联历史条目的核心必需载荷与已知字段类型（含通用透传元数据键）。
// 校验失败视为引用走私或非法协议形态，在 PolicyReject 与 PolicyWarn 下都必须闭失败。
func hasRequiredInlinePayload(item map[string]any, typ string) bool {
	if !hasString(item, "id", false) || !validOptionalStatus(item) ||
		!optionalObject(item, "metadata") ||
		!optionalObject(item, "internal_chat_message_metadata_passthrough") {
		return false
	}
	switch typ {
	case "message":
		return hasString(item, "role", false) &&
			isOneOf(valueString(item["role"]), "user", "assistant", "system", "developer") &&
			hasTextOrContent(item, "content") &&
			optionalString(item, "phase", true) &&
			optionalString(item, "channel", true) &&
			optionalBoolean(item, "end_turn")
	case "function_call":
		return optionalString(item, "namespace", true) && hasString(item, "call_id", false) &&
			hasString(item, "name", false) && hasString(item, "arguments", true)
	case "function_call_output":
		// Codex 0.171 alpha namespace 工具用 name (+namespace) 关联输出，不再携带 call_id。
		return optionalString(item, "call_id", true) &&
			optionalString(item, "name", true) &&
			optionalString(item, "namespace", true) &&
			(hasString(item, "call_id", false) || hasString(item, "name", false)) &&
			hasTextOrContent(item, "output")
	case "custom_tool_call":
		return optionalString(item, "namespace", true) && hasString(item, "call_id", false) &&
			hasString(item, "name", false) && hasString(item, "input", true)
	case "custom_tool_call_output":
		return optionalString(item, "name", true) && hasString(item, "call_id", false) &&
			hasTextOrContent(item, "output")
	case "local_shell_call":
		return hasString(item, "call_id", false) &&
			isObject(item["action"])
	case "local_shell_call_output":
		return hasString(item, "call_id", false) && hasTextOrContent(item, "output")
	case "shell_call":
		return hasString(item, "call_id", false) && isObject(item["action"])
	case "shell_call_output":
		return hasString(item, "call_id", false) && hasShellOutput(item)
	case "apply_patch_call":
		return hasString(item, "call_id", false) && isObject(item["operation"])
	case "apply_patch_call_output":
		return hasString(item, "call_id", false) &&
			(optionalString(item, "output", true) || hasTextOrContent(item, "output"))
	case "reasoning":
		_, hasSummary := item["summary"]
		summaryOK := hasSummary && isArray(item["summary"])
		encryptedOK := hasString(item, "encrypted_content", false)
		return (summaryOK || encryptedOK) &&
			optionalTypedTextArray(item, "summary", "summary_text") &&
			optionalTypedTextArray(item, "content", "reasoning_text", "text") &&
			optionalString(item, "encrypted_content", true)
	case "compaction", "compaction_summary":
		return hasString(item, "encrypted_content", false)
	case "web_search_call":
		action, isObj := item["action"].(map[string]any)
		return isObj && hasString(action, "type", false)
	case "file_search_call":
		_, hasQueries := item["queries"]
		return hasQueries && isArray(item["queries"])
	case "code_interpreter_call":
		_, hasOutputs := item["outputs"]
		return optionalString(item, "container_id", true) &&
			(optionalString(item, "code", true) || hasString(item, "container_id", false) || hasOutputs)
	case "image_generation_call":
		_, hasResult := item["result"]
		return optionalString(item, "result", true) && (hasResult || hasString(item, "status", false))
	case "mcp_call":
		return hasString(item, "server_label", false) && hasString(item, "name", false) &&
			hasString(item, "arguments", true) && optionalString(item, "output", true)
	case "mcp_list_tools":
		_, hasTools := item["tools"]
		return hasString(item, "server_label", false) && hasTools && isArray(item["tools"])
	case "mcp_approval_request":
		return hasString(item, "server_label", false) && hasString(item, "name", false) &&
			hasString(item, "arguments", true)
	case "mcp_approval_response":
		approve := item["approve"]
		approveOK := approve == true || approve == false
		return hasString(item, "approval_request_id", false) && approveOK &&
			optionalString(item, "reason", true)
	case "computer_call":
		_, isObj := item["action"].(map[string]any)
		return hasString(item, "call_id", false) && isObj
	case "computer_call_output":
		output := item["output"]
		outputOK := isObject(output) || isString(output) || isArray(output)
		return hasString(item, "call_id", false) && outputOK
	case "additional_tools":
		_, hasTools := item["tools"]
		return hasString(item, "role", false) && hasTools && isArray(item["tools"])
	case "tool_search_call":
		args := item["arguments"]
		return hasString(item, "call_id", false) && (isObject(args) || isString(args))
	case "tool_search_output":
		_, hasTools := item["tools"]
		return hasString(item, "call_id", false) && hasTools && isArray(item["tools"])
	default:
		return false
	}
}

// hasOnlyAllowedInlineFields 校验已知内联历史条目是否仅包含该家族标准字段与通用透传元数据键。
func hasOnlyAllowedInlineFields(item map[string]any, typ string) bool {
	switch typ {
	case "message":
		return hasOnlyWithCommonMeta(item, "type", "id", "role", "content", "status", "phase", "channel", "end_turn")
	case "function_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "name", "namespace", "arguments", "status")
	case "function_call_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "name", "namespace", "output", "status")
	case "custom_tool_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "name", "namespace", "input", "status")
	case "custom_tool_call_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "name", "output", "status")
	case "local_shell_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "action", "status")
	case "local_shell_call_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "output", "status")
	case "shell_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "action", "environment", "status")
	case "shell_call_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "output", "max_output_length", "status")
	case "apply_patch_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "operation", "status")
	case "apply_patch_call_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "output", "status")
	case "reasoning":
		return hasOnlyWithCommonMeta(item, "type", "id", "summary", "content", "encrypted_content", "status")
	case "compaction", "compaction_summary":
		return hasOnlyWithCommonMeta(item, "type", "id", "encrypted_content", "status")
	case "web_search_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "status", "action")
	case "file_search_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "queries", "results", "status")
	case "code_interpreter_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "container_id", "code", "outputs", "status")
	case "image_generation_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "result", "status")
	case "mcp_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "server_label", "name", "arguments", "output", "error", "status")
	case "mcp_list_tools":
		return hasOnlyWithCommonMeta(item, "type", "id", "server_label", "tools", "error", "status")
	case "mcp_approval_request":
		return hasOnlyWithCommonMeta(item, "type", "id", "server_label", "name", "arguments", "status")
	case "mcp_approval_response":
		return hasOnlyWithCommonMeta(item, "type", "id", "approval_request_id", "approve", "reason", "status")
	case "computer_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "action", "pending_safety_checks", "status")
	case "computer_call_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "output", "acknowledged_safety_checks", "status")
	case "additional_tools":
		return hasOnlyWithCommonMeta(item, "type", "id", "role", "tools")
	case "tool_search_call":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "execution", "arguments", "status")
	case "tool_search_output":
		return hasOnlyWithCommonMeta(item, "type", "id", "call_id", "execution", "tools", "status")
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
	allowed := make(map[string]bool, len(fields))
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

func hasOnlyWithCommonMeta(item map[string]any, fields ...string) bool {
	allowed := make(map[string]bool, len(fields)+len(commonInlinePassthroughMetaFields))
	for _, f := range fields {
		allowed[f] = true
	}
	for _, f := range commonInlinePassthroughMetaFields {
		allowed[f] = true
	}
	for key := range item {
		if !allowed[key] {
			return false
		}
	}
	return true
}

func optionalObject(item map[string]any, name string) bool {
	v, has := item[name]
	if !has || v == nil {
		return true
	}
	_, isObj := v.(map[string]any)
	return isObj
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
	if !has || v == nil {
		return true
	}
	_, isBool := v.(bool)
	return isBool
}

func validOptionalStatus(item map[string]any) bool {
	status, has := item["status"]
	if !has || status == nil {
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
		if !isObj {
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
