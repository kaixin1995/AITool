// Package mvcbind 仿真 ASP.NET Core [ApiController] 的模型绑定失败响应。
//
// 形态取自真实 .NET 实例实测（2026-12-01，1.0.1.57）与 aspnetcore release/8.0 源码：
//   - 请求体 Content-Type 非 JSON（且不属于「允许空体 + 无请求体」）→ 415 ProblemDetails；
//   - 绑定 / 校验失败 → 400 ValidationProblemDetails（Content-Type application/problem+json），
//     errors 键序 = ModelStateDictionary 的树遍历（根节点 → 逐层广度优先，同层按「长度 → 忽略大小写序数」排序）；
//   - 空 NotFound() → 404 ProblemDetails；
//   - 未处理异常 → 500 {"message":"服务器内部异常"}（UseExceptionHandler）。
//
// 输出不做 HTML 转义（MVC JsonOptions 使用宽松编码器，实测 '<' 原样输出）。
// 已知近似：JSON 语法错误只映射最常见的几种 STJ 文案且 Path 固定为 $；
// 非空值类型属性的显式 null 不报错（STJ 会拒绝）；枚举 / Guid 等 Go 类型无法区分时由 BodySpec 指定。
package mvcbind

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
)

const (
	typeValidation       = "https://tools.ietf.org/html/rfc9110#section-15.5.1"
	typeNotFound         = "https://tools.ietf.org/html/rfc9110#section-15.5.5"
	typeUnsupportedMedia = "https://tools.ietf.org/html/rfc9110#section-15.5.16"

	titleValidation       = "One or more validation errors occurred."
	titleNotFound         = "Not Found"
	titleUnsupportedMedia = "Unsupported Media Type"

	ProblemContentType = "application/problem+json; charset=utf-8"
	JSONContentType    = "application/json; charset=utf-8"

	InternalErrorMessage = "服务器内部异常"
	emptyBodyMessage     = "A non-empty request body is required."
)

// NewTraceID 响应 traceId（Activity.Current.Id 的 W3C 形态 00-{32hex}-{16hex}-00）；测试可替换。
var NewTraceID = defaultTraceID

func defaultTraceID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("00-%s-%s-00", hex.EncodeToString(b[0:12]), hex.EncodeToString(b[12:16]))
}

// ---- 错误树（ModelStateDictionary） ----

// Errors ModelStateDictionary：键按 '.' / '[' 拆成子键构成树；errors 对象的键序为树遍历顺序。
type Errors struct{ root *errorNode }

type errorNode struct {
	subKey   string
	key      string // 首次创建该节点的完整键（根节点为 ""）
	messages []string
	children []*errorNode // 有序：长度 → 忽略大小写序数
}

func NewErrors() *Errors { return &Errors{root: &errorNode{}} }

// Add 向 key 追加一条错误消息。
func (e *Errors) Add(key, message string) {
	n := e.root.getOrAdd(key)
	n.messages = append(n.messages, message)
}

// AddAll 并入另一棵错误树的全部消息（合并路由 / 查询参数与请求体的绑定错误）。
func (e *Errors) AddAll(other *Errors) {
	if other == nil {
		return
	}
	for _, n := range other.ordered() {
		for _, m := range n.messages {
			e.Add(n.key, m)
		}
	}
}

// AddInvalidValue 简单类型参数（路由 / 查询）解析失败。
func (e *Errors) AddInvalidValue(param, value string) { e.Add(param, InvalidValueMessage(value)) }

func (e *Errors) Invalid() bool { return e.root.hasErrors() }

// Keys 按输出顺序返回有错误的键。
func (e *Errors) Keys() []string {
	var out []string
	for _, n := range e.ordered() {
		out = append(out, n.key)
	}
	return out
}

func (e *Errors) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, n := range e.ordered() {
		if i > 0 {
			buf.WriteByte(',')
		}
		buf.WriteString(encodeString(n.key))
		buf.WriteByte(':')
		buf.WriteByte('[')
		for j, m := range n.messages {
			if j > 0 {
				buf.WriteByte(',')
			}
			buf.WriteString(encodeString(m))
		}
		buf.WriteByte(']')
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// ordered 枚举顺序：根节点 → 逐层广度优先（无错误的容器节点被跳过但照常展开）。
func (e *Errors) ordered() []*errorNode {
	var out []*errorNode
	queue := []*errorNode{e.root}
	for len(queue) > 0 {
		n := queue[0]
		queue = queue[1:]
		queue = append(queue, n.children...)
		if len(n.messages) > 0 {
			out = append(out, n)
		}
	}
	return out
}

func (n *errorNode) hasErrors() bool {
	if len(n.messages) > 0 {
		return true
	}
	for _, c := range n.children {
		if c.hasErrors() {
			return true
		}
	}
	return false
}

// getOrAdd 对齐 ModelStateDictionary.GetOrAddNode / FindNext：
// foo.bar[0].baz[qux] → foo / bar / [0] / baz / [qux]（'[' 归入下一段）。
func (n *errorNode) getOrAdd(key string) *errorNode {
	cur := n
	if key == "" {
		return cur
	}
	idx, prevOpen := 0, false
	for {
		j, isDelim := idx, false
		for ; j < len(key); j++ {
			if key[j] == '.' || key[j] == '[' {
				isDelim = true
				break
			}
		}
		start := idx
		if prevOpen {
			start = idx - 1
		}
		cur = cur.getOrAddChild(key[start:j])
		if !isDelim {
			break
		}
		idx, prevOpen = j+1, key[j] == '['
	}
	if cur.key == "" {
		cur.key = key
	}
	return cur
}

func (n *errorNode) getOrAddChild(sub string) *errorNode {
	i := sort.Search(len(n.children), func(i int) bool { return compareSubKeys(n.children[i].subKey, sub) >= 0 })
	if i < len(n.children) && compareSubKeys(n.children[i].subKey, sub) == 0 {
		return n.children[i]
	}
	child := &errorNode{subKey: sub}
	n.children = append(n.children, nil)
	copy(n.children[i+1:], n.children[i:])
	n.children[i] = child
	return child
}

// compareSubKeys 对齐 ModelStateNode.BinarySearch：先比长度，再忽略大小写序数比较。
func compareSubKeys(a, b string) int {
	if len(a) != len(b) {
		return len(a) - len(b)
	}
	return strings.Compare(strings.ToUpper(a), strings.ToUpper(b))
}

func encodeString(s string) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(s)
	return string(bytes.TrimRight(buf.Bytes(), "\n"))
}

// ---- 文案 ----

// RequiredMessage "The {name} field is required."
func RequiredMessage(name string) string { return "The " + name + " field is required." }

// InvalidValueMessage "The value '{v}' is not valid."
func InvalidValueMessage(value string) string { return "The value '" + value + "' is not valid." }

// ---- 响应 ----

type problemDetails struct {
	Type    string  `json:"type"`
	Title   string  `json:"title"`
	Status  int     `json:"status"`
	Errors  *Errors `json:"errors,omitempty"`
	TraceID string  `json:"traceId"`
}

// WriteProblem 写出 ProblemDetails（400 / 404 / 415 的 title 与 type 取 .NET 默认值）。
func WriteProblem(w http.ResponseWriter, status int, errs *Errors) {
	var typ, title string
	switch status {
	case http.StatusBadRequest:
		typ, title = typeValidation, titleValidation
	case http.StatusNotFound:
		typ, title = typeNotFound, titleNotFound
	case http.StatusUnsupportedMediaType:
		typ, title = typeUnsupportedMedia, titleUnsupportedMedia
	}
	WriteJSON(w, status, ProblemContentType, problemDetails{Type: typ, Title: title, Status: status, Errors: errs, TraceID: NewTraceID()})
}

// WriteValidation 自动 400。
func WriteValidation(w http.ResponseWriter, errs *Errors) {
	WriteProblem(w, http.StatusBadRequest, errs)
}

// WriteNotFound 空的 NotFound()。
func WriteNotFound(w http.ResponseWriter) { WriteProblem(w, http.StatusNotFound, nil) }

// WriteUnsupportedMediaType 请求体 Content-Type 无匹配的输入格式化器。
func WriteUnsupportedMediaType(w http.ResponseWriter) {
	WriteProblem(w, http.StatusUnsupportedMediaType, nil)
}

// WriteInternalError 未处理异常（UseExceptionHandler）。
func WriteInternalError(w http.ResponseWriter) {
	WriteJSON(w, http.StatusInternalServerError, JSONContentType, struct {
		Message string `json:"message"`
	}{InternalErrorMessage})
}

// WriteJSON 以指定 Content-Type 写出 JSON（不转义 HTML、无结尾换行）。
func WriteJSON(w http.ResponseWriter, status int, contentType string, v any) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(v)
	w.Header().Set("Content-Type", contentType)
	w.WriteHeader(status)
	_, _ = w.Write(bytes.TrimRight(buf.Bytes(), "\n"))
}
