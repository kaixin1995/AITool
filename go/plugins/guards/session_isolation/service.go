package session_isolation

// 账号/客户端域会话字段应用服务（对齐 .NET AccountSessionIsolationService.cs）。
// 身份/设备指纹头不重写；亲和仅路由提示，绝非所有权证明。

import (
	"bytes"
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"time"
)

func unmarshalJSON(data []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("unexpected trailing JSON token")
		}
		return err
	}
	return nil
}

func findHeaderKeyCI(headers map[string]string, name string) (string, bool) {
	for k := range headers {
		if strings.EqualFold(k, name) {
			return k, true
		}
	}
	return "", false
}

func marshalAntigravityOrdered(root map[string]any) ([]byte, error) {
	orderedKeys := []string{"project", "requestId", "model", "userAgent", "requestType", "request"}
	emitted := make(map[string]bool, len(orderedKeys))
	var buf bytes.Buffer
	buf.WriteByte('{')
	first := true
	writeField := func(k string, v any) error {
		kb, err := json.Marshal(k)
		if err != nil {
			return err
		}
		vb, err := json.Marshal(v)
		if err != nil {
			return err
		}
		if !first {
			buf.WriteByte(',')
		}
		first = false
		buf.Write(kb)
		buf.WriteByte(':')
		buf.Write(vb)
		return nil
	}
	for _, k := range orderedKeys {
		if v, ok := root[k]; ok {
			if err := writeField(k, v); err != nil {
				return nil, err
			}
			emitted[k] = true
		}
	}
	var extra []string
	for k := range root {
		if !emitted[k] {
			extra = append(extra, k)
		}
	}
	sort.Strings(extra)
	for _, k := range extra {
		if err := writeField(k, root[k]); err != nil {
			return nil, err
		}
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// SessionHeaders 会话种子捕获头集合。
var sessionHeaders = []string{
	"Session-Id", "X-Session-Id", "X-Session-Affinity", "X-Conversation-Id",
	"Conversation_id", "Thread-Id", "X-Claude-Code-Session-Id", "X-Codex-Turn-Metadata",
}

// IsReferenceIdentityHeader 显式非凭据字段之外全部保守视为可能凭据。
func IsReferenceIdentityHeader(name string) bool {
	if strings.EqualFold(name, "User-Agent") {
		return false
	}
	for _, h := range sessionHeaders {
		if strings.EqualFold(h, name) {
			return false
		}
	}
	return true
}

// IsReferenceIdentityHeaderValue 信任内置请求 ID 模板精确值（HeaderProfile 合并后）。
func IsReferenceIdentityHeaderValue(name, value string) bool {
	if !IsReferenceIdentityHeader(name) {
		return false
	}
	if strings.EqualFold(name, "x-opencode-request") {
		return value != "msg_${nanoid:12}"
	}
	if strings.EqualFold(name, "X-Codex-Window-Id") {
		return value != "${guid}:0"
	}
	if strings.EqualFold(name, "X-Client-Request-Id") ||
		strings.EqualFold(name, "x-query-id") ||
		strings.EqualFold(name, "x-request-id") ||
		strings.EqualFold(name, "x-zcode-trace-id") {
		return value != "${guid}"
	}
	return true
}

// IsolationContext 原始客户端输入（协议转换/仿真前捕获）。
type IsolationContext struct {
	ClientScope      string
	Headers          map[string]string
	SessionSeed      string
	ConversationSeed string
	ThreadSeed       string
}

// AccountIdentity 账号身份（与 egress 包同构；包内独立定义避免插件间耦合）。
type AccountIdentity struct {
	ProviderKey string
	AccountID   string
}

// Capture 捕获会话种子（body 优先，头次之，多级回退）。
func Capture(clientScope string, headers map[string]string, originalRequestBody string, fallbackSeed string) IsolationContext {
	captured := map[string]string{}
	for _, name := range sessionHeaders {
		if v, has := lookupHeader(headers, name); has && strings.TrimSpace(v) != "" {
			captured[name] = v
		}
	}
	var root map[string]any
	_ = unmarshalJSON([]byte(originalRequestBody), &root)
	if root == nil {
		root = map[string]any{}
	}
	inner, _ := root["request"].(map[string]any)
	if inner == nil {
		inner = root
	}
	codexMetadataRaw := headerOf(captured, "X-Codex-Turn-Metadata")
	if codexMetadataRaw == "" {
		codexMetadataRaw = "{}"
	}
	var codexMetadata map[string]any
	_ = unmarshalJSON([]byte(codexMetadataRaw), &codexMetadata)

	metadata, _ := root["metadata"].(map[string]any)
	rawAnthropicUserID := textOf(metadata["user_id"])
	var anthropicUser map[string]any
	_ = unmarshalJSON([]byte(orDefaultStr(rawAnthropicUserID, "{}")), &anthropicUser)

	session := firstNonEmpty(
		textOf(root["prompt_cache_key"]),
		headerOf(captured, "Session-Id"),
		headerOf(captured, "X-Session-Id"),
		headerOf(captured, "X-Session-Affinity"),
		headerOf(captured, "X-Conversation-Id"),
		headerOf(captured, "Conversation_id"),
		headerOf(captured, "Thread-Id"),
		headerOf(captured, "X-Claude-Code-Session-Id"),
		textOf(codexMetadata["session_id"]),
		textOf(codexMetadata["sessionId"]),
		textOf(anthropicUser["session_id"]),
		extractLegacyClaudeSessionID(rawAnthropicUserID),
		textOf(inner["sessionId"]),
		textOf(labelsOf(inner)["trajectory_id"]),
		fallbackSeed,
		orDefaultStr("", newRandHex(32)),
	)
	conversation := firstNonEmpty(headerOf(captured, "Conversation_id"), headerOf(captured, "X-Conversation-Id"))
	thread := headerOf(captured, "Thread-Id")
	return IsolationContext{
		ClientScope:      clientScope,
		Headers:          captured,
		SessionSeed:      session,
		ConversationSeed: conversation,
		ThreadSeed:       thread,
	}
}

// ExtractLegacyClaudeSessionID Claude Code 旧式 user_id 内嵌会话段。
func extractLegacyClaudeSessionID(rawUserID string) string {
	if strings.TrimSpace(rawUserID) == "" {
		return ""
	}
	marker := strings.LastIndex(rawUserID, "_session_")
	if marker < 0 {
		return ""
	}
	suffix := strings.TrimSpace(rawUserID[marker+len("_session_"):])
	if suffix == "" {
		return ""
	}
	return suffix
}

// IsolationResult 应用结果（准备好的请求体 + 转发头）。
type IsolationResult struct {
	PreparedRequestBody string
	ForwardHeaders      map[string]string
}

// Service 会话隔离应用服务。
type Service struct {
	Deriver *Deriver
	// DB 仅 WorkBuddy 设备供应商校验用（nil 且查 WorkBuddy 时 fail-closed）。
	DB *sql.DB
}

// Apply 会话字段改写：头别名 + 已知结构化会话字段（设备/窗口指纹元数据保持原样）。
func (svc *Service) Apply(ctx context.Context, context IsolationContext, account *AccountIdentity,
	protocolType string, isAntigravity bool, preparedRequestBody string, mergedHeaders map[string]string,
) (IsolationResult, error) {
	headers := map[string]string{}
	for k, v := range mergedHeaders {
		headers[k] = v
	}
	if account == nil {
		return IsolationResult{PreparedRequestBody: preparedRequestBody, ForwardHeaders: headers}, nil
	}
	derive := func(domain, seed string) (string, error) {
		return svc.Deriver.Derive(ctx, context.ClientScope, account.ProviderKey, account.AccountID, domain, seed)
	}
	var root map[string]any
	_ = unmarshalJSON([]byte(preparedRequestBody), &root)
	bodyChanged := false
	responses := strings.EqualFold(protocolType, "Responses")
	openAI := responses || strings.EqualFold(protocolType, "OpenAI")
	anthropic := strings.EqualFold(protocolType, "Anthropic")
	gemini := strings.EqualFold(protocolType, "Gemini")

	// 别名头可在任意协议的站点/仿真合并后存活；大小写不敏感匹配，只重写确会转发的（捕获不发明头）。
	// WorkBuddy 同名 X-Session-ID 是设备指纹而非会话 ID。
	if hk, has := findHeaderKeyCI(headers, "X-Session-Id"); has {
		workbuddy, err := svc.isWorkBuddy(ctx, account)
		if err != nil {
			return IsolationResult{}, err
		}
		if !workbuddy {
			v, derr := derive("session", context.SessionSeed)
			if derr != nil {
				return IsolationResult{}, derr
			}
			headers[hk] = v
		}
	}
	if hk, has := findHeaderKeyCI(headers, "X-Session-Affinity"); has {
		v, err := derive("session", context.SessionSeed)
		if err != nil {
			return IsolationResult{}, err
		}
		headers[hk] = v
	}
	if hk, has := findHeaderKeyCI(headers, "X-Conversation-Id"); has {
		v, err := derive("conversation", orDefaultStr(context.ConversationSeed, context.SessionSeed))
		if err != nil {
			return IsolationResult{}, err
		}
		headers[hk] = v
	}

	session, err := derive("session", context.SessionSeed)
	if err != nil {
		return IsolationResult{}, err
	}
	// Responses/Codex 主动生成 Session-Id 促成 prompt-cache 一致；其他协议只改已存在头。
	if hk, has := findHeaderKeyCI(headers, "Session-Id"); has {
		headers[hk] = session
	} else if responses {
		headers["Session-Id"] = session
	}
	if hk, has := findHeaderKeyCI(headers, "X-Claude-Code-Session-Id"); has {
		headers[hk] = session
	}
	for _, pair := range []struct {
		name   string
		domain string
		seed   string
	}{
		{"Conversation_id", "conversation", orDefaultStr(context.ConversationSeed, context.SessionSeed)},
		{"Thread-Id", "thread", orDefaultStr(context.ThreadSeed, context.SessionSeed)},
	} {
		if hk, has := findHeaderKeyCI(headers, pair.name); has {
			v, derr := derive(pair.domain, pair.seed)
			if derr != nil {
				return IsolationResult{}, derr
			}
			headers[hk] = v
		}
	}
	// 仅已知结构化会话字段；设备/窗口指纹元数据保持原样。
	if hk, has := findHeaderKeyCI(headers, "X-Codex-Turn-Metadata"); has {
		codexRaw := headers[hk]
		var structured map[string]any
		if unmarshalJSON([]byte(codexRaw), &structured) != nil || structured == nil {
			delete(headers, hk) // 不透明元数据无法安全改写会话
		} else {
			originalRaw := headerOf(context.Headers, "X-Codex-Turn-Metadata")
			if originalRaw == "" {
				originalRaw = "{}"
			}
			var originalMetadata map[string]any
			_ = unmarshalJSON([]byte(originalRaw), &originalMetadata)
			for _, pair := range []struct {
				name   string
				domain string
			}{
				{"session_id", "session"}, {"sessionId", "session"},
				{"conversation_id", "conversation"}, {"thread_id", "thread"},
			} {
				if textOf(structured[pair.name]) != "" {
					if pair.domain == "session" {
						structured[pair.name] = session
					} else {
						seed := context.SessionSeed
						if v := textOf(originalMetadata[pair.name]); v != "" {
							seed = v
						}
						v, derr := derive(pair.domain, seed)
						if derr != nil {
							return IsolationResult{}, derr
						}
						structured[pair.name] = v
					}
				}
			}
			b, merr := json.Marshal(structured)
			if merr != nil {
				return IsolationResult{}, merr
			}
			headers[hk] = string(b)
		}
	}
	if openAI && root != nil {
		if responses {
			root["prompt_cache_key"] = session
			bodyChanged = true
		} else if _, has := root["prompt_cache_key"]; has {
			root["prompt_cache_key"] = session
			bodyChanged = true
		}
	}
	if anthropic && root != nil {
		// Claude Code 结构化 user_id 混合会话与设备身份：仅重写可识别的 session 成员。
		if metadata, isObj := root["metadata"].(map[string]any); isObj {
			if userID := textOf(metadata["user_id"]); userID != "" {
				var structuredUser map[string]any
				if unmarshalJSON([]byte(userID), &structuredUser) == nil && structuredUser != nil &&
					textOf(structuredUser["session_id"]) != "" {
					structuredUser["session_id"] = session
					b, _ := json.Marshal(structuredUser)
					metadata["user_id"] = string(b)
					bodyChanged = true
				}
			}
		}
	}
	if gemini && isAntigravity && root != nil {
		inner, isObj := root["request"].(map[string]any)
		if !isObj {
			inner = root
		}
		geminiSession, derr := svc.Deriver.DeriveInt64(ctx, context.ClientScope, account.ProviderKey, account.AccountID, "session", context.SessionSeed)
		if derr != nil {
			return IsolationResult{}, derr
		}
		inner["sessionId"] = geminiSession

		// 指纹对齐（官方 CLI 抓包）：conversation/trajectory 为会话稳定 UUID，
		// requestId 步号随轮次递增；labels 九键与 requestId/trajectory 一致。
		conversationSeed := orDefaultStr(context.ConversationSeed, context.SessionSeed)
		conversationID, derr := svc.Deriver.DeriveUUID(ctx, context.ClientScope, account.ProviderKey, account.AccountID, "conversation", conversationSeed)
		if derr != nil {
			return IsolationResult{}, derr
		}
		step := countAntigravityUserTurns(inner)
		if step < 1 {
			step = 1
		}
		nowMs := fmt.Sprintf("%d", currentUnixMilli())
		root["requestId"] = "agent/" + conversationID + "/" + nowMs + "/" + conversationID + "/" + itoa(step)
		root["userAgent"] = "antigravity"
		modelSlug := textOf(root["model"])
		requestType := "agent"
		if strings.Contains(strings.ToLower(modelSlug), "image") {
			requestType = "image_gen"
		}
		root["requestType"] = requestType
		usedClaude := "false"
		if strings.Contains(strings.ToLower(modelSlug), "claude") {
			usedClaude = "true"
		}
		usedNonGemini := "true"
		if strings.Contains(strings.ToLower(modelSlug), "gemini") {
			usedNonGemini = "false"
		}
		inner["labels"] = map[string]any{
			"cascade_id":               conversationID,
			"last_step_index":          itoa(step - 1),
			"model_enum":               MapAntigravityModelEnum(modelSlug),
			"request_id":               fmt.Sprintf("%s-%d", conversationID, step-1),
			"root_cascade_id":          conversationID,
			"trajectory_id":            conversationID,
			"used_claude":              usedClaude,
			"used_claude_conservative": usedClaude,
			"used_non_gemini_model":    usedNonGemini,
		}
		bodyChanged = true
	}
	body := preparedRequestBody
	if bodyChanged && root != nil {
		var b []byte
		var merr error
		if gemini && isAntigravity {
			b, merr = marshalAntigravityOrdered(root)
		} else {
			b, merr = json.Marshal(root)
		}
		if merr != nil {
			return IsolationResult{}, merr
		}
		body = string(b)
	}
	return IsolationResult{PreparedRequestBody: body, ForwardHeaders: headers}, nil
}

// DerivedReferenceOwner 引用归属派生身份。
type DerivedReferenceOwner struct {
	Owner         AccountIdentity
	KeyGeneration string
}

// DeriveReferenceOwner 普通 API 凭据可原地变更：归属绑定当前密钥组合
// （不持久化、不暴露指纹）。托管账号直接返回（零派生）。
func (svc *Service) DeriveReferenceOwner(ctx context.Context, managedAccount *AccountIdentity,
	siteID, siteKeyID *string, currentCredential string, credentialHeaders map[string]string,
) (DerivedReferenceOwner, error) {
	if managedAccount != nil {
		return DerivedReferenceOwner{Owner: *managedAccount}, nil
	}
	keyIdentity := "legacy-site-key"
	if siteKeyID != nil && *siteKeyID != "" {
		keyIdentity = strings.ToLower(*siteKeyID)
	}
	field := func(value string) string {
		return fmt.Sprintf("%d:%s", len(value), value)
	}
	var seed strings.Builder
	seed.WriteString(field(keyIdentity))
	seed.WriteString(field(currentCredential))
	// 任意配置头都可能是上游凭据或账号选择器：除显式非凭据字段外全部绑定；
	// 名字规范化小写、值原样、无歧义帧化。
	names := map[string]bool{}
	ordered := make([]string, 0, len(credentialHeaders))
	for name := range credentialHeaders {
		ordered = append(ordered, name)
	}
	sort.Strings(ordered)
	for _, name := range ordered {
		value := credentialHeaders[name]
		if names[strings.ToLower(name)] {
			return DerivedReferenceOwner{}, errors.New("invalid_reference_context: Ambiguous configured headers cannot establish stable reference ownership.")
		}
		names[strings.ToLower(name)] = true
		if !IsReferenceIdentityHeaderValue(name, value) {
			continue
		}
		if strings.Contains(value, "${") {
			return DerivedReferenceOwner{}, errors.New("invalid_reference_context: Dynamic configured headers cannot establish stable reference ownership.")
		}
		seed.WriteString(field(strings.ToLower(name)))
		seed.WriteString(field(value))
	}
	derivation, err := svc.Deriver.DeriveWithGeneration(ctx, "upstream-reference-owner-v1", "site", siteIDOrEmpty(siteID), "credential-instance", seed.String())
	if err != nil {
		return DerivedReferenceOwner{}, err
	}
	// 解析规范十六进制表示（与原生 Guid 字节序无关）。
	ownerGUID := derivation.Value[:32]
	owner := AccountIdentity{ProviderKey: "site", AccountID: formatGUIDDFromN(ownerGUID)}
	return DerivedReferenceOwner{Owner: owner, KeyGeneration: derivation.KeyGeneration}, nil
}

// ScopeAffinity 亲和哈希（作用域限认证调用者）。
func ScopeAffinity(clientScope, conversationKey string) string {
	if conversationKey == "" {
		return ""
	}
	material := fmt.Sprintf("%d:%s%d:%s", len(clientScope), clientScope, len(conversationKey), conversationKey)
	sum := sha256.Sum256([]byte(material))
	return hex.EncodeToString(sum[:])
}

// isWorkBuddy 设备供应商核验（查表失败 fail-closed，不从头猜测）。
func (svc *Service) isWorkBuddy(ctx context.Context, account *AccountIdentity) (bool, error) {
	if !strings.EqualFold(account.ProviderKey, "device-oauth") {
		return false, nil
	}
	if svc.DB == nil {
		return false, errors.New("Device OAuth vendor verification is unavailable.")
	}
	var vendor string
	err := svc.DB.QueryRowContext(ctx,
		"SELECT VendorKey FROM DeviceOAuthAccounts WHERE Id=? COLLATE NOCASE AND IsDeleted=0", account.AccountID).Scan(&vendor)
	if err != nil {
		return false, errors.New("Device OAuth vendor verification is unavailable.")
	}
	vendor = strings.TrimSpace(vendor)
	if vendor == "" {
		return false, errors.New("Device OAuth vendor verification is unavailable.")
	}
	return strings.EqualFold(vendor, "workbuddy-cn") || strings.EqualFold(vendor, "workbuddy-global"), nil
}

func countAntigravityUserTurns(inner map[string]any) int {
	count := 0
	if contents, isArr := inner["contents"].([]any); isArr {
		for _, contentNode := range contents {
			content, isObj := contentNode.(map[string]any)
			if isObj && strings.EqualFold(textOf(content["role"]), "user") {
				count++
			}
		}
	}
	return count
}

// MapAntigravityModelEnum 对齐 .NET（gemini 包已移植；此处复制常量映射避免插件依赖）。
func MapAntigravityModelEnum(modelSlug string) string {
	if modelSlug == "" {
		return "MODEL_PLACEHOLDER_UNSPECIFIED"
	}
	if strings.ToLower(strings.TrimSpace(modelSlug)) == "gemini-4-neon-high" {
		return "MODEL_PLACEHOLDER_M532"
	}
	return modelSlug
}

// ---- 小工具 ----

func lookupHeader(headers map[string]string, name string) (string, bool) {
	for k, v := range headers {
		if strings.EqualFold(k, name) {
			return v, true
		}
	}
	return "", false
}

func headerOf(headers map[string]string, name string) string {
	if v, has := lookupHeader(headers, name); has && strings.TrimSpace(v) != "" {
		return v
	}
	return ""
}

func textOf(v any) string {
	s, _ := v.(string)
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

func labelsOf(inner map[string]any) map[string]any {
	labels, _ := inner["labels"].(map[string]any)
	return labels
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func orDefaultStr(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}

func itoa(v int) string { return fmt.Sprintf("%d", v) }

func currentUnixMilli() int64 {
	return unixMilli()
}

func siteIDOrEmpty(siteID *string) string {
	if siteID == nil {
		return ""
	}
	return *siteID
}

// formatGUIDDFromN 32 位 N 格式 hex → D 格式（十六进制解析，与字节序无关）。
func formatGUIDDFromN(n string) string {
	if len(n) != 32 {
		return n
	}
	return n[0:8] + "-" + n[8:12] + "-" + n[12:16] + "-" + n[16:20] + "-" + n[20:32]
}

func newRandHex(n int) string {
	b := make([]byte, (n+1)/2)
	_, _ = crand.Read(b)
	out := make([]byte, 0, n)
	const digits = "0123456789abcdef"
	for _, x := range b {
		out = append(out, digits[x>>4], digits[x&0x0f])
	}
	return string(out)[:n]
}

func unixMilli() int64 {
	return time.Now().UnixMilli()
}
