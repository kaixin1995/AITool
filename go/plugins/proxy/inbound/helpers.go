package inbound

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/domain"
	protocore "github.com/kaixin1995/AITool/go/plugins/protocols/core"
)

func isGoogleManagedTarget(baseURL, managedSource string) bool {
	return protocore.IsAntigravityTarget(baseURL) ||
		strings.EqualFold(managedSource, domain.ManagedSourceGoogle) ||
		strings.EqualFold(managedSource, "google_oauth")
}

func newRequestID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	const hexd = "0123456789abcdef"
	out := make([]byte, 0, 36)
	seg := func(bs ...byte) {
		for _, x := range bs {
			out = append(out, hexd[x>>4], hexd[x&0x0f])
		}
	}
	seg(b[0], b[1], b[2], b[3])
	out = append(out, '-')
	seg(b[4], b[5])
	out = append(out, '-')
	seg(b[6], b[7])
	out = append(out, '-')
	seg(b[8], b[9])
	out = append(out, '-')
	seg(b[10], b[11], b[12], b[13], b[14], b[15])
	return string(out)
}

func requestIdOf(s string) string { return s }

func strPtr(s string) *string { return &s }

func optStr(s string) *string {
	if s == "" {
		return nil
	}
	return &s
}

// defaultTargetPath 按协议默认端点（embeddings 走 embeddings 端点）。
func defaultTargetPath(protocolType string, embeddings bool) string {
	if embeddings {
		return "embeddings"
	}
	if strings.EqualFold(protocolType, "Anthropic") {
		return "messages"
	}
	if strings.EqualFold(protocolType, "Gemini") {
		return "chat/completions" // Gemini 桥接形态 Phase 4 接入；当前仅 OpenAI 形态上游
	}
	return "chat/completions"
}

// forceStreamBody 流式请求注入 stream:true（幂等）。
func forceStreamBody(body []byte) []byte {
	var root map[string]any
	if json.Unmarshal(body, &root) != nil {
		return body
	}
	root["stream"] = true
	out, err := json.Marshal(root)
	if err != nil {
		return body
	}
	return out
}

var (
	_ = context.Background
	_ = http.MethodGet
)

func upstreamErrText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
