// Package a2r G4.4 Anthropic↔Responses 直转桥接器（对齐 .NET BridgeAnthropicResponses.cs）。
// 请求双向 + 非流式响应双向（流式状态机 Phase 4 后续迭代）。
// 请求转换失败（ProtocolConversionException 语义）→ 返回 error，分发层回退原始 body；
// 响应转换失败 → errConvFailed（对齐 .NET string.Empty 约定），分发层回退原始 body。
package a2r

import (
	"bytes"
	crand "crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/kaixin1995/AITool/go/plugins/protocols/core"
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

// Registry 返回桥接器注册表（供 PrepareRequestBody Converters 注入）。
func Registry() *core.ConverterRegistry {
	return &core.ConverterRegistry{
		AnthropicToResponses: AnthropicToResponses,
		ResponsesToAnthropic: ResponsesToAnthropic,
		AdaptResponse:        adaptResponseEntry,
	}
}

// adaptResponseEntry 响应适配分发（client=客户端协议输出，upstream=上游协议输入）。
func adaptResponseEntry(client, upstream string, body []byte, streaming bool, model string,
	in, cached, out int64, originalRequest []byte) ([]byte, error) {
	if strings.EqualFold(client, upstream) {
		return body, nil
	}
	// 上游 Anthropic → 客户端 Responses（请求体提供工具定义表）。
	if strings.EqualFold(upstream, "Anthropic") && strings.EqualFold(client, "Responses") {
		return ConvertAnthropicResponseToResponses(body, originalRequest, model)
	}
	// 上游 Responses → 客户端 Anthropic（reverse 工具名映射由请求体工具表构建）。
	if strings.EqualFold(upstream, "Responses") && strings.EqualFold(client, "Anthropic") {
		return ConvertResponsesResponseToAnthropic(body, model, in, cached, out, buildReverseToolNames(originalRequest))
	}
	return nil, errConvFailed
}

// buildReverseToolNames 对齐 .NET BuildAnthropicReverseToolNames：
// 由原始 Anthropic 请求体 tools 生成「短名→原名」映射。
func buildReverseToolNames(requestBody []byte) map[string]string {
	if len(requestBody) == 0 {
		return nil
	}
	var root map[string]any
	if unmarshalJSON(requestBody, &root) != nil {
		return nil
	}
	_, reverse := buildResponsesToolNameMaps(extractAnthropicToolNames(root))
	if len(reverse) == 0 {
		return nil
	}
	return reverse
}

// ---- 小工具 ----

func arrOf(v any) []any          { a, _ := v.([]any); return a }
func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }
func str(v any) string           { s, _ := v.(string); return s }
func num(v any) float64 {
	switch t := v.(type) {
	case json.Number:
		f, _ := t.Float64()
		return f
	case float64:
		return t
	case int:
		return float64(t)
	case int64:
		return float64(t)
	}
	return 0
}
func boolV(v any) bool           { b, _ := v.(bool); return b }
func orDef(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}
func marshal(root map[string]any, fallback []byte) []byte {
	b, err := json.Marshal(root)
	if err != nil {
		return fallback
	}
	return b
}
func copyIf(src, dst map[string]any, key string) {
	if v, ok := src[key]; ok {
		dst[key] = v
	}
}
func randHex(n int) string {
	const hexd = "0123456789abcdef"
	b := make([]byte, (n+1)/2)
	_, _ = crand.Read(b)
	out := make([]byte, 0, n)
	for _, x := range b {
		out = append(out, hexd[x>>4], hexd[x&0x0f])
	}
	return string(out)[:n]
}
func currentUnixSec() int64 { return time.Now().Unix() }
