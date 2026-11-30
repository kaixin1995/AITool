// Package metadata 热路径元数据缓存（G2.5，对齐 .NET ProxyRequestMetadataCache）：
// 300s TTL 兜底 + 管理写操作显式失效（EventBus 订阅）+ singleflight 防击穿 +
// 路由展开（多 Key 展开/单层路由引用防环/三级优先级）+ 熔断键派生 + 时间窗。
package metadata

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// 协议常量（对齐 .NET ProxyProtocolResolver）。
const (
	ProtocolOpenAI    = "OpenAI"
	ProtocolAnthropic = "Anthropic"
	ProtocolResponses = "Responses"
	ProtocolGemini    = "Gemini"
)

func eqFold(a, b string) bool { return strings.EqualFold(a, b) }

// ResolveSiteProtocolType 站点协议类型解析（Responses 能力优先）。
func ResolveSiteProtocolType(supportsOpenAI, supportsAnthropic, supportsResponses bool, legacyProtocolType string) string {
	if legacyProtocolType != "" && eqFold(legacyProtocolType, ProtocolGemini) {
		return ProtocolGemini
	}
	if supportsResponses || eqFold(legacyProtocolType, ProtocolResponses) || (!supportsOpenAI && !supportsAnthropic) {
		return ProtocolResponses
	}
	if supportsOpenAI || !supportsAnthropic {
		return ProtocolOpenAI
	}
	return ProtocolAnthropic
}

// SupportsResponses 该站点是否按 Responses 处理。
func SupportsResponses(supportsOpenAI, supportsAnthropic, supportsResponses bool, legacyProtocolType string) bool {
	return ResolveSiteProtocolType(supportsOpenAI, supportsAnthropic, supportsResponses, legacyProtocolType) == ProtocolResponses
}

// SupportsProtocol 站点是否支持指定客户端协议。
func SupportsProtocol(protocolType string, supportsOpenAI, supportsAnthropic, supportsResponses bool, legacyProtocolType string) bool {
	if eqFold(protocolType, ProtocolGemini) {
		return eqFold(legacyProtocolType, ProtocolGemini)
	}
	if eqFold(protocolType, ProtocolResponses) {
		return SupportsResponses(supportsOpenAI, supportsAnthropic, supportsResponses, legacyProtocolType)
	}
	if eqFold(protocolType, ProtocolAnthropic) {
		return supportsAnthropic
	}
	return supportsOpenAI
}

// ResolveProtocolForClient 客户端协议 → 实际转发协议（桥接决策入口）。
func ResolveProtocolForClient(clientProtocol, protocolType string,
	supportsOpenAI, supportsAnthropic, supportsResponses bool, legacyProtocolType string) string {
	if SupportsProtocol(clientProtocol, supportsOpenAI, supportsAnthropic, supportsResponses, legacyProtocolType) {
		return NormalizeProtocol(clientProtocol)
	}
	if SupportsProtocol(ProtocolGemini, supportsOpenAI, supportsAnthropic, supportsResponses, legacyProtocolType) {
		return ProtocolGemini
	}
	if eqFold(clientProtocol, ProtocolResponses) {
		if supportsOpenAI {
			return ProtocolOpenAI
		}
		if supportsAnthropic {
			return ProtocolAnthropic
		}
		return ProtocolResponses
	}
	if (eqFold(clientProtocol, ProtocolOpenAI) || eqFold(clientProtocol, ProtocolAnthropic)) &&
		SupportsProtocol(ProtocolResponses, supportsOpenAI, supportsAnthropic, supportsResponses, legacyProtocolType) {
		return ProtocolResponses
	}
	if eqFold(clientProtocol, ProtocolAnthropic) {
		return ProtocolOpenAI
	}
	return ProtocolAnthropic
}

// NormalizeProtocol 协议名归一（未知值回退 OpenAI）。
func NormalizeProtocol(protocolType string) string {
	if eqFold(protocolType, ProtocolResponses) {
		return ProtocolResponses
	}
	if eqFold(protocolType, ProtocolAnthropic) {
		return ProtocolAnthropic
	}
	if eqFold(protocolType, ProtocolGemini) {
		return ProtocolGemini
	}
	return ProtocolOpenAI
}

// AccessKeyHash 访问密钥哈希（大写 hex——.NET Convert.ToHexString 存储）。
func AccessKeyHash(accessToken string) string {
	sum := sha256.Sum256([]byte(accessToken))
	return strings.ToUpper(hex.EncodeToString(sum[:]))
}
