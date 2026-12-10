// Package clientversion User-Agent 版本号的提取、比较与替换
// （对齐 .NET AITool.Infrastructure/Proxy/ClientVersionText.cs；纯函数、无状态）。
// 供请求头模板「AI 查最新版」与各客户端版本解析共用。
// 兼容 Product/1.2.3、Product 1.2.3 及带 prerelease 后缀（0.149.0-alpha.4.3）等格式；
// 取字符串中第一个「名称/版本」段。
package clientversion

import (
	"regexp"
	"strings"
	"unicode"
)

// versionRegex 对齐 .NET `[/\s]v?(?<version>...)`：分隔符为 `/` 或空白。
// \s 在此显式展开为 .NET 的 Unicode 空白集合（Go RE2 的 \s 只认 ASCII，
// 会漏掉 NBSP/全角空格等中文环境常见分隔符）。
var versionRegex = regexp.MustCompile(`[\p{Z}\f\n\r\t\v\x85/]v?(?P<version>\d+\.\d+(?:\.\d+)?(?:-[0-9A-Za-z][0-9A-Za-z.\-]*)?)`)

func isBlank(s string) bool { return strings.TrimSpace(s) == "" }

// ExtractVersion 从 User-Agent（或任意含 name/version 段的字符串）提取第一个版本号；
// 识别不到返回空串（.NET 返回 null）。
func ExtractVersion(text string) string {
	if isBlank(text) {
		return ""
	}
	// 允许字符串以版本段开头（前面没有 / 或空白）时补一个前导分隔再匹配。
	m := versionRegex.FindStringSubmatch(" " + strings.TrimLeftFunc(text, unicode.IsSpace))
	if m == nil {
		return ""
	}
	return m[1]
}

// ReplaceVersion 把文本中第一个版本号替换为 newVersion，其余内容原样保留；
// 找不到版本号时返回原文。
// 对齐 .NET：匹配与拼接统一在去前导空白的副本上进行（有替换时前导空白不保留）。
func ReplaceVersion(text, newVersion string) string {
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	loc := versionRegex.FindStringSubmatchIndex(" " + trimmed)
	if loc == nil {
		return text
	}
	// 子组 version 的起止：loc[2]、loc[3]；前导分隔符占 1 个字节（" "）。
	start := loc[2] - 1
	end := loc[3] - 1
	return trimmed[:start] + newVersion + trimmed[end:]
}

// ReplaceProductVersions 把文本中所有「等于 currentVersion」的版本号段替换为 newVersion，
// 其余版本段原样保留（用于产品版本在 UA 中出现多次的客户端，精确匹配当前版本
// 可避免误伤依赖库 / 系统版本段）。找不到匹配段时返回原文。
func ReplaceProductVersions(text, currentVersion, newVersion string) string {
	if isBlank(text) || isBlank(currentVersion) {
		return text
	}
	trimmed := strings.TrimLeftFunc(text, unicode.IsSpace)
	all := versionRegex.FindAllStringSubmatchIndex(" "+trimmed, -1)
	var b strings.Builder
	cursor := 0
	replaced := false
	for _, loc := range all {
		// 补的前导 " " 使索引整体 +1。
		if trimmed[loc[2]-1:loc[3]-1] != currentVersion {
			continue
		}
		start := loc[2] - 1
		end := loc[3] - 1
		b.WriteString(trimmed[cursor:start])
		b.WriteString(newVersion)
		cursor = end
		replaced = true
	}
	if !replaced {
		return text
	}
	b.WriteString(trimmed[cursor:])
	return b.String()
}

// CompareVersions 逐段数值比较两个版本号；核心段相等时带 prerelease 后缀的一方更低
// （1.0.0-beta < 1.0.0）。无法解析的段按 0 处理。
// 返回负数表示 a<b，0 表示相等，正数表示 a>b。
func CompareVersions(a, b string) int {
	switch {
	case isBlank(a) && isBlank(b):
		return 0
	case isBlank(a):
		return -1
	case isBlank(b):
		return 1
	}
	// hasPre 区分「无后缀」与「后缀为空串」（.NET 中 "1.0-" 的 pre 为 "" 而非 null，低于 "1.0"）。
	coreA, preA, hasPreA := splitPrerelease(strings.TrimLeft(strings.TrimSpace(a), "v"))
	coreB, preB, hasPreB := splitPrerelease(strings.TrimLeft(strings.TrimSpace(b), "v"))

	partsA := strings.Split(coreA, ".")
	partsB := strings.Split(coreB, ".")
	length := len(partsA)
	if len(partsB) > length {
		length = len(partsB)
	}
	for i := 0; i < length; i++ {
		var va, vb int64
		if i < len(partsA) {
			va = parseLeadingNumber(partsA[i])
		}
		if i < len(partsB) {
			vb = parseLeadingNumber(partsB[i])
		}
		if va != vb {
			if va < vb {
				return -1
			}
			return 1
		}
	}
	switch {
	case !hasPreA && !hasPreB:
		return 0
	case !hasPreA:
		return 1
	case !hasPreB:
		return -1
	}
	return comparePrerelease(preA, preB)
}

// comparePrerelease 按 SemVer 2.0.0 逐点分段比较预发布号（纯数字段按数值比较，解决 alpha.10 < alpha.4.1 字典序误判）。
func comparePrerelease(a, b string) int {
	partsA := strings.Split(a, ".")
	partsB := strings.Split(b, ".")
	minLen := len(partsA)
	if len(partsB) < minLen {
		minLen = len(partsB)
	}
	for i := 0; i < minLen; i++ {
		sa := partsA[i]
		sb := partsB[i]
		if sa == sb {
			continue
		}
		na, okA := parsePureUint64(sa)
		nb, okB := parsePureUint64(sb)
		switch {
		case okA && okB:
			if na < nb {
				return -1
			}
			if na > nb {
				return 1
			}
		case okA:
			return -1
		case okB:
			return 1
		default:
			if c := strings.Compare(strings.ToLower(sa), strings.ToLower(sb)); c != 0 {
				return c
			}
		}
	}
	if len(partsA) < len(partsB) {
		return -1
	}
	if len(partsA) > len(partsB) {
		return 1
	}
	return 0
}

func parsePureUint64(s string) (uint64, bool) {
	if s == "" {
		return 0, false
	}
	var v uint64
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch < '0' || ch > '9' {
			return 0, false
		}
		d := uint64(ch - '0')
		if v > (^(uint64(0))-d)/10 {
			return 0, false
		}
		v = v*10 + d
	}
	return v, true
}

// splitPrerelease 拆出首个 '-' 之后的 prerelease；hasPre=false 表示没有 '-'。
func splitPrerelease(version string) (core, pre string, hasPre bool) {
	if dash := strings.IndexByte(version, '-'); dash >= 0 {
		return version[:dash], version[dash+1:], true
	}
	return version, "", false
}

// parseLeadingNumber 取段的前导数字（遇非数字停止；溢出按 int64 环绕，对齐 .NET unchecked）。
func parseLeadingNumber(segment string) int64 {
	var digits int64
	for _, ch := range segment {
		if ch < '0' || ch > '9' {
			break
		}
		digits = digits*10 + int64(ch-'0')
	}
	return digits
}
