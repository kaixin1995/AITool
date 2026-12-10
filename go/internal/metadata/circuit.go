package metadata

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// CircuitKey 熔断键：SHA256(SiteId 16B + SiteKeyId 16B|零 + 模型名 UTF8) 前 16 字节。
// 保持 [16]byte 原始形态做映射键；NETGuidString 供诊断展示。
// 对齐 .NET BuildCircuitKey（Guid.TryWriteBytes = mixed-endian 字节布局）。
type CircuitKey [16]byte

// BuildCircuitKey 派生熔断键（siteKeyId 空串 = 无 Key 维度，补零）。
func BuildCircuitKey(siteID, siteKeyID, siteModelName string) CircuitKey {
	sid := parseGUIDOrHash(siteID)
	buf := make([]byte, 32+len(siteModelName))
	copy(buf[0:16], sid[:])
	if strings.TrimSpace(siteKeyID) != "" {
		kid := parseGUIDOrHash(siteKeyID)
		copy(buf[16:32], kid[:])
	}
	copy(buf[32:], []byte(siteModelName))
	sum := sha256.Sum256(buf)
	var key CircuitKey
	copy(key[:], sum[:16])
	return key
}

// NETGuidString 按缓存键字节渲染 .NET Guid "D" 格式（mixed-endian）：
// b[3]b[2]b[1]b[0]-b[5]b[4]-b[7]b[6]-b[8]b[9]-b[10..15]。
func (k CircuitKey) NETGuidString() string {
	const hexd = "0123456789abcdef"
	var out [36]byte
	put := func(dst []byte, src ...byte) {
		for i, b := range src {
			dst[i*2] = hexd[b>>4]
			dst[i*2+1] = hexd[b&0x0f]
		}
	}
	put(out[0:8], k[3], k[2], k[1], k[0])
	out[8] = '-'
	put(out[9:13], k[5], k[4])
	out[13] = '-'
	put(out[14:18], k[7], k[6])
	out[18] = '-'
	put(out[19:23], k[8], k[9])
	out[23] = '-'
	put(out[24:36], k[10], k[11], k[12], k[13], k[14], k[15])
	return string(out[:])
}

func (k CircuitKey) String() string { return k.NETGuidString() }

// tryParseGUID 解析 .NET Guid 文本（含/不含连字符；与 Guid.TryWriteBytes 同布局）。
func tryParseGUID(s string) ([16]byte, bool) {
	var b [16]byte
	hexStr := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(s), "-", ""), "{", "")
	hexStr = strings.ReplaceAll(hexStr, "}", "")
	raw, err := hex.DecodeString(hexStr)
	if err != nil || len(raw) != 16 {
		return b, false
	}
	// D/N 格式文本按 .NET 显示序：组1(4B)/组2(2B)/组3(2B) 为小端显示，
	// TryWriteBytes 输出 = ToByteArray = 各组字节反序（组4 保持原序）。
	b[0], b[1], b[2], b[3] = raw[3], raw[2], raw[1], raw[0]
	b[4], b[5] = raw[5], raw[4]
	b[6], b[7] = raw[7], raw[6]
	copy(b[8:], raw[8:16])
	return b, true
}

// parseGUIDOrHash 合法 GUID 保持 .NET mixed-endian 字节序；非空非 GUID ID 取小写 SHA256 前 16 字节，避免坍缩成全零撞车。
func parseGUIDOrHash(s string) [16]byte {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return [16]byte{}
	}
	if b, ok := tryParseGUID(trimmed); ok {
		return b
	}
	sum := sha256.Sum256([]byte(strings.ToLower(trimmed)))
	var out [16]byte
	copy(out[:], sum[:16])
	return out
}

// GUIDEquals 大小写不敏感 ID 比较（合法 GUID 按语义比较，非 GUID 回退大小写无关字符串比较）。
func GUIDEquals(a, b string) bool {
	ga, oka := tryParseGUID(a)
	gb, okb := tryParseGUID(b)
	if oka && okb {
		return ga == gb
	}
	return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
}
