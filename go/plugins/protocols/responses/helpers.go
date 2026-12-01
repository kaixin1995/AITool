package responses

import (
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

func arrOf(v any) []any          { a, _ := v.([]any); return a }
func arr(v any) []any            { return arrOf(v) }
func mapOf(v any) map[string]any { m, _ := v.(map[string]any); return m }
func str(v any) string           { s, _ := v.(string); return s }
func num(v any) float64          { f, _ := v.(float64); return f }

func orDef(v, d string) string {
	if strings.TrimSpace(v) == "" {
		return d
	}
	return v
}

func copyIf(src, dst map[string]any, key string) {
	if v, ok := src[key]; ok && v != nil {
		dst[key] = v
	}
}

func marshal(root map[string]any, fallback []byte) []byte {
	b, err := json.Marshal(root)
	if err != nil {
		return fallback
	}
	return b
}

func timeNowSec() int64 { return time.Now().Unix() }

func randHex(n int) string {
	if n <= 0 {
		n = 24
	}
	b := make([]byte, (n+1)/2)
	_, _ = crandRead(b)
	s := hex.EncodeToString(b)
	if len(s) > n {
		return s[:n]
	}
	return s
}

func restoreToolName(name string, reverse map[string]string) string {
	if reverse != nil {
		if orig, ok := reverse[name]; ok {
			return orig
		}
	}
	return name
}
