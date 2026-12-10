// Package clientemulation 客户端伪装的纯函数底座：请求头模板里的动态占位符求值。
// 代理热路径（plugins/proxy/core）与各 OAuth 专用栈（发送边界套用厂商档案头）共用，避免插件间互相导入。
package clientemulation

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"regexp"
	"strings"
	"time"
)

// NanoIDAlphabet nanoid 字母表（与 .NET 逐字一致）。
const NanoIDAlphabet = "_-0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

var placeholderRe = regexp.MustCompile(`\$\{([a-zA-Z0-9_\-:]+)\}`)

// EvaluatePlaceholders 动态占位符求值（对齐 .NET EvaluatePlaceholders 全键族+启发式回退）。
// modelName / projectID 为空时对应占位符退化为随机值。
func EvaluatePlaceholders(template, modelName, projectID string) string {
	if template == "" || !strings.Contains(template, "${") {
		return template
	}
	return placeholderRe.ReplaceAllStringFunc(template, func(m string) string {
		key := strings.TrimSpace(placeholderRe.FindStringSubmatch(m)[1])
		lower := strings.ToLower(key)
		switch {
		case lower == "guid" || lower == "uuid":
			return NewGuidD()
		case lower == "guid:n" || lower == "uuid:n":
			return NewGuidN()
		case lower == "timestamp":
			return fmt.Sprint(time.Now().Unix())
		case lower == "timestamp_ms":
			return fmt.Sprint(time.Now().UnixMilli())
		case lower == "model":
			if strings.TrimSpace(modelName) != "" {
				return modelName
			}
			return "model-" + generateNanoID(8)
		case lower == "project_id" || lower == "projectid":
			if strings.TrimSpace(projectID) != "" {
				return projectID
			}
			return "proj-" + generateNanoID(10)
		case strings.HasPrefix(lower, "nanoid"):
			length := 12
			if parts := strings.Split(key, ":"); len(parts) > 1 {
				if n := atoiClamp(parts[1], 1, 64); n > 0 {
					length = n
				}
			}
			return generateNanoID(length)
		case strings.HasPrefix(lower, "random_hex") || strings.HasPrefix(lower, "hex"):
			length := 16
			if parts := strings.Split(key, ":"); len(parts) > 1 {
				if n := atoiClamp(parts[1], 1, 128); n > 0 {
					length = n
				}
			}
			return generateRandomHex(length)
		}
		// 启发式回退（对齐 .NET 未知键策略）
		switch {
		case strings.Contains(lower, "guid:n") || strings.Contains(lower, "uuid:n"):
			return NewGuidN()
		case strings.Contains(lower, "guid") || strings.Contains(lower, "uuid") || strings.HasSuffix(lower, "id"):
			return NewGuidD()
		case strings.Contains(lower, "time") || strings.Contains(lower, "date"):
			return fmt.Sprint(time.Now().UnixMilli())
		case strings.Contains(lower, "hex"):
			return generateRandomHex(16)
		}
		return generateNanoID(16)
	})
}

// NewGuidD .NET Guid.ToString("D") 小写连字符形态（RFC 4122 v4 随机）。
// 注意第 3 段按小端序先输出 b[7] 再输出 b[6]，故版本号 4 必须写入 b[7] 高四位。
func NewGuidD() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[7] = (b[7] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, 36)
	seg := func(bs ...byte) {
		for _, x := range bs {
			out = append(out, hexd[x>>4], hexd[x&0x0f])
		}
	}
	seg(b[3], b[2], b[1], b[0])
	out = append(out, '-')
	seg(b[5], b[4])
	out = append(out, '-')
	seg(b[7], b[6])
	out = append(out, '-')
	seg(b[8], b[9])
	out = append(out, '-')
	seg(b[10], b[11], b[12], b[13], b[14], b[15])
	return string(out)
}

// NewGuidN N 格式 Guid（jti 用；对齐 .NET Guid.ToString("N")）。
func NewGuidN() string { return strings.ReplaceAll(NewGuidD(), "-", "") }

func generateNanoID(n int) string {
	out := make([]byte, n)
	buf := make([]byte, n)
	_, _ = rand.Read(buf)
	for i := range out {
		out[i] = NanoIDAlphabet[int(buf[i])%len(NanoIDAlphabet)]
	}
	return string(out)
}

func generateRandomHex(n int) string {
	buf := make([]byte, (n+1)/2)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)[:n]
}

func atoiClamp(s string, lo, hi int) int {
	n := 0
	for _, c := range s {
		if c < '0' || c > '9' {
			return -1
		}
		n = n*10 + int(c-'0')
		if n > hi*10 {
			return -1
		}
	}
	if n < lo || n > hi {
		return -1
	}
	return n
}
