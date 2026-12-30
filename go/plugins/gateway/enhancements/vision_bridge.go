package enhancements

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

const (
	defaultVisionBridgePrompt = "请准确、详细地描述这张图片中的全部关键信息。若包含文字、代码、报错信息、表格或界面元素，请尽量完整抄录原文并说明结构关系，以便纯文本模型准确理解并回答用户问题。"
	visionBridgeMaxImages     = 8
	visionBridgeMaxConcurrent = 3
	visionBridgeSingleTimeout = 45 * time.Second
	visionCacheMaxEntries     = 256
	visionCacheTTL            = 30 * time.Minute
)

// VisionBridge 网关透明识图桥接器：
// 当客户端向配置为纯文本的目标路由发送含图片的对话请求时，自动将图片先交给管理员指定的识图模型转成文字描述，
// 原位替换进消息体（带 30 分钟按图片内容哈希的进程内缓存，避免多轮对话重复识别），再交由目标纯文本模型处理。
type VisionBridge struct {
	Settings  *SettingsStore
	LocalChat LocalChatInvoker
	Logger    *slog.Logger
	Now       func() time.Time

	mu    sync.Mutex
	cache map[string]visionCacheEntry
}

type visionCacheEntry struct {
	description string
	expiresAt   time.Time
}

func NewVisionBridge(settings *SettingsStore, localChat LocalChatInvoker, logger *slog.Logger) *VisionBridge {
	return &VisionBridge{
		Settings:  settings,
		LocalChat: localChat,
		Logger:    logger,
		cache:     make(map[string]visionCacheEntry),
	}
}

func (vb *VisionBridge) now() time.Time {
	if vb.Now != nil {
		return vb.Now()
	}
	return time.Now()
}

func (vb *VisionBridge) getCached(key string) (string, bool) {
	now := vb.now()
	vb.mu.Lock()
	defer vb.mu.Unlock()
	ent, ok := vb.cache[key]
	if !ok {
		return "", false
	}
	if !ent.expiresAt.After(now) {
		delete(vb.cache, key)
		return "", false
	}
	return ent.description, true
}

func (vb *VisionBridge) putCached(key, desc string) {
	now := vb.now()
	vb.mu.Lock()
	defer vb.mu.Unlock()
	if vb.cache == nil {
		vb.cache = make(map[string]visionCacheEntry)
	}
	// 先清理已过期条目
	for k, v := range vb.cache {
		if !v.expiresAt.After(now) {
			delete(vb.cache, k)
		}
	}
	// 超容时淘汰最早过期的条目
	if len(vb.cache) >= visionCacheMaxEntries {
		var oldestKey string
		var oldestExp time.Time
		for k, v := range vb.cache {
			if oldestKey == "" || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
			}
		}
		if oldestKey != "" {
			delete(vb.cache, oldestKey)
		}
	}
	vb.cache[key] = visionCacheEntry{
		description: desc,
		expiresAt:   now.Add(visionCacheTTL),
	}
}

// RewriteIfNeeded 检查请求是否命中自动识图规则；命中且含图片时返回改写后的请求体。
// 未命中或无图片时返回 (nil, false, nil)，热路径零修改。
func (vb *VisionBridge) RewriteIfNeeded(ctx context.Context, hc *pluginsdk.HookContext) ([]byte, bool, error) {
	if vb == nil || vb.Settings == nil || vb.LocalChat == nil || hc == nil || hc.Envelope == nil {
		return nil, false, nil
	}
	if pluginsdk.IsInternalVisionBridge(ctx) {
		return nil, false, nil
	}
	opts := vb.Settings.Current()
	if !opts.VisionBridgeEnabled {
		return nil, false, nil
	}
	visionRoute := strings.TrimSpace(opts.VisionRoute)
	if visionRoute == "" || len(opts.VisionTargetRoutes) == 0 {
		return nil, false, nil
	}
	model := strings.TrimSpace(hc.Envelope.Model)
	if model == "" || strings.EqualFold(model, visionRoute) {
		return nil, false, nil
	}
	if !matchesTargetRoute(model, opts.VisionTargetRoutes) {
		return nil, false, nil
	}
	// 仅处理聊天/对话类请求，跳过 embeddings / legacy completions / compact 等非对话端点。
	reqPath := strings.ToLower(strings.TrimSpace(hc.Envelope.RequestPath))
	if strings.Contains(reqPath, "embeddings") ||
		(strings.HasSuffix(reqPath, "/completions") && !strings.HasSuffix(reqPath, "/chat/completions")) ||
		strings.Contains(reqPath, "/compact") {
		return nil, false, nil
	}
	raw := hc.Envelope.RawBody
	if len(raw) == 0 || !maybeContainsImagePayload(raw) {
		return nil, false, nil
	}

	var root map[string]any
	if err := json.Unmarshal(raw, &root); err != nil || root == nil {
		return nil, false, nil
	}

	slots := collectImageSlots(root, hc.Envelope.ClientProtocol)
	if len(slots) == 0 {
		return nil, false, nil
	}

	// 按图片内容去重，避免多轮/重复引用重复识别
	uniqueRefs := make([]string, 0, len(slots))
	seenRef := make(map[string]struct{}, len(slots))
	for _, slot := range slots {
		if _, ok := seenRef[slot.imageURL]; ok {
			continue
		}
		seenRef[slot.imageURL] = struct{}{}
		uniqueRefs = append(uniqueRefs, slot.imageURL)
	}
	if len(uniqueRefs) > visionBridgeMaxImages {
		return nil, false, fmt.Errorf("单次请求最多支持自动识图 %d 张不同图片（当前 %d 张）", visionBridgeMaxImages, len(uniqueRefs))
	}

	prompt := strings.TrimSpace(opts.VisionPrompt)
	if prompt == "" {
		prompt = defaultVisionBridgePrompt
	}
	authHeader := extractBearerAuthHeader(hc.Envelope.Headers)
	started := time.Now()
	descriptions, cacheHits, err := vb.describeImages(ctx, authHeader, visionRoute, prompt, uniqueRefs)
	if err != nil {
		if vb.Logger != nil {
			vb.Logger.Warn("vision-bridge: 自动识图调用失败",
				"requestId", hc.RequestID,
				"model", model,
				"visionRoute", visionRoute,
				"images", len(uniqueRefs),
				"error", err)
		}
		return nil, false, err
	}

	for _, slot := range slots {
		desc := descriptions[slot.imageURL]
		slot.apply(formatVisionText(desc))
	}
	// 对 OpenAI Chat Completions，如果某条消息在替换图片后仅剩纯 text 数组，合并成字符串以兼容严格纯文本上游。
	collapsePureTextArrays(root, hc.Envelope.ClientProtocol)

	rewritten, err := json.Marshal(root)
	if err != nil {
		return nil, false, err
	}
	if vb.Logger != nil {
		vb.Logger.Info("vision-bridge: 已自动识图并注入纯文本上下文",
			"requestId", hc.RequestID,
			"model", model,
			"visionRoute", visionRoute,
			"protocol", string(hc.Envelope.ClientProtocol),
			"imagesTotal", len(slots),
			"uniqueImages", len(uniqueRefs),
			"cacheHits", cacheHits,
			"durationMs", time.Since(started).Milliseconds())
	}
	return rewritten, true, nil
}

func (vb *VisionBridge) describeImages(
	ctx context.Context,
	authHeader, visionRoute, prompt string,
	imageURLs []string,
) (map[string]string, int, error) {
	results := make(map[string]string, len(imageURLs))
	var pending []string
	cacheHits := 0
	for _, img := range imageURLs {
		ck := visionCacheKey(visionRoute, prompt, img)
		if desc, ok := vb.getCached(ck); ok {
			results[img] = desc
			cacheHits++
			continue
		}
		pending = append(pending, img)
	}
	if len(pending) == 0 {
		return results, cacheHits, nil
	}

	var mu sync.Mutex
	var firstErr error
	sem := make(chan struct{}, visionBridgeMaxConcurrent)
	var wg sync.WaitGroup
	callCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	for _, img := range pending {
		img := img
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-callCtx.Done():
				return
			}
			desc, err := vb.describeOne(callCtx, authHeader, visionRoute, prompt, img)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				if firstErr == nil {
					firstErr = err
					cancel()
				}
				return
			}
			results[img] = desc
			vb.putCached(visionCacheKey(visionRoute, prompt, img), desc)
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return nil, cacheHits, firstErr
	}
	if ctx.Err() != nil {
		return nil, cacheHits, ctx.Err()
	}
	return results, cacheHits, nil
}

func (vb *VisionBridge) describeOne(ctx context.Context, authHeader, visionRoute, prompt, imageURL string) (string, error) {
	callCtx, cancel := context.WithTimeout(pluginsdk.WithInternalVisionBridge(ctx), visionBridgeSingleTimeout)
	defer cancel()

	payload, err := json.Marshal(map[string]any{
		"model":  visionRoute,
		"stream": false,
		"messages": []map[string]any{
			{
				"role": "user",
				"content": []map[string]any{
					{"type": "text", "text": prompt},
					{"type": "image_url", "image_url": map[string]any{"url": imageURL}},
				},
			},
		},
	})
	if err != nil {
		return "", err
	}
	sessionID := "vision-bridge-" + strings.ReplaceAll(newGUIDBytes(), "-", "")
	status, respBody, lerr := vb.LocalChat(callCtx, authHeader, sessionID, payload)
	if lerr != nil {
		return "", fmt.Errorf("识图模型路由 %q 调用异常: %w", visionRoute, lerr)
	}
	if status < 200 || status >= 300 {
		detail := extractErrorSummary(respBody)
		if detail == "" {
			detail = fmt.Sprintf("HTTP %d", status)
		}
		return "", fmt.Errorf("识图模型路由 %q 返回失败 (%d): %s", visionRoute, status, detail)
	}
	text := extractChatCompletionText(respBody)
	if strings.TrimSpace(text) == "" {
		return "", fmt.Errorf("识图模型路由 %q 未返回有效的图片描述内容", visionRoute)
	}
	return strings.TrimSpace(text), nil
}

type imageSlot struct {
	imageURL string
	apply    func(text string)
}

func collectImageSlots(root map[string]any, proto pluginsdk.ProtocolKind) []imageSlot {
	var slots []imageSlot
	// 1. OpenAI Chat Completions & Anthropic Messages: messages[].content[]
	if msgs, ok := root["messages"].([]any); ok {
		for _, rawMsg := range msgs {
			msg, ok := rawMsg.(map[string]any)
			if !ok {
				continue
			}
			parts, ok := msg["content"].([]any)
			if !ok {
				continue
			}
			collectFromContentParts(parts, proto, &slots)
		}
	}
	// 2. OpenAI Responses API: input[]
	if inputArr, ok := root["input"].([]any); ok {
		for i, rawItem := range inputArr {
			item, ok := rawItem.(map[string]any)
			if !ok {
				continue
			}
			itemType, _ := item["type"].(string)
			if strings.EqualFold(itemType, "input_image") {
				if img := extractImageURLFromMap(item); img != "" {
					idx := i
					slots = append(slots, imageSlot{
						imageURL: img,
						apply: func(text string) {
							inputArr[idx] = map[string]any{"type": "input_text", "text": text}
						},
					})
				}
				continue
			}
			if contentArr, ok := item["content"].([]any); ok {
				collectFromResponsesContent(contentArr, &slots)
			}
			// 兼容 Responses function_call_output.output[] 中携带 input_image 截图
			if outputArr, ok := item["output"].([]any); ok {
				collectFromResponsesContent(outputArr, &slots)
			}
		}
	}
	return slots
}

func collectFromContentParts(parts []any, proto pluginsdk.ProtocolKind, slots *[]imageSlot) {
	for i, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		partType, _ := part["type"].(string)
		switch strings.ToLower(partType) {
		case "image_url":
			if img := extractImageURLFromMap(part); img != "" {
				idx := i
				*slots = append(*slots, imageSlot{
					imageURL: img,
					apply: func(text string) {
						parts[idx] = map[string]any{"type": "text", "text": text}
					},
				})
			}
		case "image":
			if img := extractAnthropicImage(part); img != "" {
				idx := i
				*slots = append(*slots, imageSlot{
					imageURL: img,
					apply: func(text string) {
						parts[idx] = map[string]any{"type": "text", "text": text}
					},
				})
			}
		case "tool_result":
			if nested, ok := part["content"].([]any); ok {
				collectFromContentParts(nested, proto, slots)
			}
		}
	}
}

func collectFromResponsesContent(parts []any, slots *[]imageSlot) {
	for i, rawPart := range parts {
		part, ok := rawPart.(map[string]any)
		if !ok {
			continue
		}
		partType, _ := part["type"].(string)
		switch strings.ToLower(partType) {
		case "input_image", "image_url":
			if img := extractImageURLFromMap(part); img != "" {
				idx := i
				*slots = append(*slots, imageSlot{
					imageURL: img,
					apply: func(text string) {
						parts[idx] = map[string]any{"type": "input_text", "text": text}
					},
				})
			}
		}
	}
}

func extractImageURLFromMap(part map[string]any) string {
	raw, ok := part["image_url"]
	if !ok || raw == nil {
		return ""
	}
	switch v := raw.(type) {
	case string:
		return strings.TrimSpace(v)
	case map[string]any:
		u, _ := v["url"].(string)
		return strings.TrimSpace(u)
	default:
		return ""
	}
}

func extractAnthropicImage(part map[string]any) string {
	src, ok := part["source"].(map[string]any)
	if !ok || src == nil {
		return ""
	}
	srcType, _ := src["type"].(string)
	switch strings.ToLower(strings.TrimSpace(srcType)) {
	case "base64":
		data, _ := src["data"].(string)
		data = strings.TrimSpace(data)
		if data == "" {
			return ""
		}
		mediaType, _ := src["media_type"].(string)
		mediaType = strings.TrimSpace(mediaType)
		if mediaType == "" {
			mediaType = "image/png"
		}
		return "data:" + mediaType + ";base64," + data
	case "url":
		u, _ := src["url"].(string)
		return strings.TrimSpace(u)
	default:
		return ""
	}
}

func collapsePureTextArrays(root map[string]any, proto pluginsdk.ProtocolKind) {
	if !strings.EqualFold(string(proto), string(pluginsdk.ProtocolOpenAI)) {
		return
	}
	msgs, ok := root["messages"].([]any)
	if !ok {
		return
	}
	for _, rawMsg := range msgs {
		msg, ok := rawMsg.(map[string]any)
		if !ok {
			continue
		}
		parts, ok := msg["content"].([]any)
		if !ok || len(parts) == 0 {
			continue
		}
		texts := make([]string, 0, len(parts))
		allPlainText := true
		for _, rawPart := range parts {
			p, ok := rawPart.(map[string]any)
			if !ok {
				allPlainText = false
				break
			}
			pt, _ := p["type"].(string)
			txt, hasText := p["text"].(string)
			if !strings.EqualFold(pt, "text") || !hasText || len(p) != 2 {
				allPlainText = false
				break
			}
			texts = append(texts, txt)
		}
		if allPlainText {
			msg["content"] = strings.Join(texts, "\n\n")
		}
	}
}

func maybeContainsImagePayload(raw []byte) bool {
	return bytes.Contains(raw, []byte(`"image_url"`)) ||
		bytes.Contains(raw, []byte(`"input_image"`)) ||
		bytes.Contains(raw, []byte(`"image"`))
}

func matchesTargetRoute(model string, targets []string) bool {
	for _, t := range targets {
		if strings.EqualFold(strings.TrimSpace(t), model) {
			return true
		}
	}
	return false
}

func extractBearerAuthHeader(headers http.Header) string {
	if headers == nil {
		return ""
	}
	if auth := strings.TrimSpace(headers.Get("Authorization")); auth != "" {
		if len(auth) >= 7 && strings.EqualFold(auth[:7], "Bearer ") {
			return auth
		}
		return "Bearer " + auth
	}
	if key := strings.TrimSpace(headers.Get("x-api-key")); key != "" {
		return "Bearer " + key
	}
	if key := strings.TrimSpace(headers.Get("x-goog-api-key")); key != "" {
		return "Bearer " + key
	}
	return ""
}

func visionCacheKey(visionRoute, prompt, imageURL string) string {
	h := sha256.New()
	h.Write([]byte(strings.ToLower(strings.TrimSpace(visionRoute))))
	h.Write([]byte{0})
	h.Write([]byte(prompt))
	h.Write([]byte{0})
	h.Write([]byte(imageURL))
	return hex.EncodeToString(h.Sum(nil))
}

func formatVisionText(desc string) string {
	return "[图片内容识别]\n" + strings.TrimSpace(desc)
}

func extractChatCompletionText(respBody []byte) string {
	var parsed struct {
		Choices []struct {
			Message struct {
				Content any `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil || len(parsed.Choices) == 0 {
		return ""
	}
	switch v := parsed.Choices[0].Message.Content.(type) {
	case string:
		return v
	case []any:
		var sb strings.Builder
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if t, ok := m["text"].(string); ok && t != "" {
				if sb.Len() > 0 {
					sb.WriteByte('\n')
				}
				sb.WriteString(t)
			}
		}
		return sb.String()
	default:
		return ""
	}
}

func extractErrorSummary(body []byte) string {
	var parsed map[string]any
	if err := json.Unmarshal(body, &parsed); err == nil && parsed != nil {
		if e, ok := parsed["error"].(map[string]any); ok {
			if msg, ok := e["message"].(string); ok && strings.TrimSpace(msg) != "" {
				return strings.TrimSpace(msg)
			}
		}
		if msg, ok := parsed["message"].(string); ok && strings.TrimSpace(msg) != "" {
			return strings.TrimSpace(msg)
		}
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 200 {
		return s[:200] + "..."
	}
	return s
}

var _ = errors.New
