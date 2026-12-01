package google

// Antigravity 上游发送边界：为 OAuth 探测 / 额度 / 模型拉取统一应用客户端特征头
// （对齐 .NET AntigravityDesktopHeaders）。默认解析 CLI（agy）人格档案，模板库 Antigravity 档案仍可覆盖。
// 已知差异：.NET 按官方抓包顺序重排可控请求头（UA → Authorization → Accept-Encoding），
// Go net/http 写出时按键名排序，顺序不可控。

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"

	"github.com/kaixin1995/AITool/go/internal/clientemulation"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

// ProfileKey 请求头模板库中 Antigravity 档案的 Key。
const ProfileKey = headerprofile.KeyAntigravity

// HeaderProfileSource 请求头模板目录读取面（*headerprofile.Catalog 满足）。
type HeaderProfileSource interface {
	GetByKey(key string) (*headerprofile.Profile, error)
}

// DesktopHeaders Antigravity 客户端特征头解析与应用。
type DesktopHeaders struct {
	// Profiles 请求头模板目录（nil = 直接用默认 CLI 档案）。
	Profiles HeaderProfileSource
}

// reservedHeaders 由 HTTP 栈 / 认证层控制、模板不得覆盖的请求头（忽略大小写）。
var reservedHeaders = map[string]bool{
	"authorization": true, "proxy-authorization": true, "x-api-key": true, "cookie": true, "host": true,
	"content-length": true, "transfer-encoding": true, "connection": true, "keep-alive": true, "upgrade": true,
	"te": true, "trailer": true, "x-sidecar-token": true, "x-codeium-csrf-token": true,
}

// cliDefaults 对齐 ClientEmulationEngine.AntigravityCliHeaders()。
func cliDefaults() map[string]string {
	return map[string]string{"User-Agent": AntigravityUserAgent, "Content-Type": "application/json", "Accept-Encoding": "gzip"}
}

// Resolve 对齐 ResolveAsync：模板库 Antigravity 档案启用且 HeadersJson 可解析时覆盖默认档案，
// 过滤保留头并求值占位符；User-Agent 缺省回落默认值，Content-Type 非法回落默认值。
func (h *DesktopHeaders) Resolve(ctx context.Context) (map[string]string, error) {
	defaults := cliDefaults()
	if h.Profiles == nil {
		return defaults, nil
	}
	profile, err := h.Profiles.GetByKey(ProfileKey)
	if err != nil || profile == nil || !profile.IsEnabled || profile.HeadersJson == nil || strings.TrimSpace(*profile.HeadersJson) == "" {
		return defaults, nil
	}
	var custom map[string]string
	if json.Unmarshal([]byte(*profile.HeadersJson), &custom) != nil || custom == nil {
		return defaults, nil
	}
	headers := map[string]string{}
	for key, value := range custom {
		if !reservedHeaders[strings.ToLower(key)] {
			// 键按 HTTP 规范大小写归一（对齐 .NET 忽略大小写字典；写请求时 Set 也会规范化）
			headers[http.CanonicalHeaderKey(key)] = clientemulation.EvaluatePlaceholders(value, "", "")
		}
	}
	if ua, _ := headers["User-Agent"]; isBlank(ua) {
		headers["User-Agent"] = defaults["User-Agent"]
	}
	if ct, _ := headers["Content-Type"]; !isMediaType(ct) {
		headers["Content-Type"] = defaults["Content-Type"]
	}
	return headers, nil
}

func isMediaType(v string) bool {
	_, _, err := mime.ParseMediaType(v)
	return err == nil
}

func hasControlRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

// Apply 对齐 ApplyAsync：保留 Authorization，重设 User-Agent / Accept-Encoding，
// 模板头逐项校验（键含控制字符、值含 CR/LF/NUL → 报错），Content-Type 落到请求体，Accept-Encoding 只认 gzip。
func (h *DesktopHeaders) Apply(req *http.Request) error {
	resolved, err := h.Resolve(req.Context())
	if err != nil {
		return err
	}
	return ApplyResolved(req, resolved)
}

// ApplyResolved 把已解析的档案头套到请求上。
func ApplyResolved(req *http.Request, resolved map[string]string) error {
	authorization := req.Header.Get("Authorization")
	req.Header.Del("Authorization")
	req.Header.Del("User-Agent")
	req.Header.Del("Accept-Encoding")
	acceptEncoding := ""
	for key, value := range resolved {
		if hasControlRune(key) || strings.ContainsAny(value, "\r\n\x00") {
			return errProhibitedHeader
		}
		switch {
		case strings.EqualFold(key, "Content-Type"):
			if req.Body != nil && isMediaType(value) {
				req.Header.Set("Content-Type", value)
			}
		case strings.EqualFold(key, "Accept-Encoding"):
			// This client supports gzip, not arbitrary editable encodings such as br/zstd.
			for _, enc := range strings.Split(value, ",") {
				if strings.EqualFold(strings.TrimSpace(enc), "gzip") {
					acceptEncoding = "gzip"
				}
			}
		default:
			req.Header.Set(key, value)
		}
	}
	if authorization != "" {
		req.Header.Set("Authorization", authorization)
	}
	if acceptEncoding != "" {
		req.Header.Set("Accept-Encoding", acceptEncoding)
	}
	return nil
}

// DecodeResponse 对齐 DecodeResponse：Content-Encoding 为单个 gzip 时透明解压（流式，保留内容/传输租约归属）。
func DecodeResponse(resp *http.Response) *http.Response {
	encodings := resp.Header["Content-Encoding"]
	if len(encodings) != 1 || !strings.EqualFold(strings.TrimSpace(encodings[0]), "gzip") {
		return resp
	}
	zr, err := gzip.NewReader(resp.Body)
	if err != nil {
		return resp
	}
	resp.Body = &gzipBody{Reader: zr, closer: resp.Body}
	resp.Header.Del("Content-Encoding")
	resp.Header.Del("Content-Length")
	resp.ContentLength = -1
	resp.Uncompressed = true
	return resp
}

type gzipBody struct {
	*gzip.Reader
	closer io.Closer
}

func (b *gzipBody) Close() error {
	_ = b.Reader.Close()
	return b.closer.Close()
}

// decodeGzipBytes 测试与缓存回放用：解压 gzip 字节。
func decodeGzipBytes(raw []byte) ([]byte, error) {
	zr, err := gzip.NewReader(bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	return io.ReadAll(zr)
}
