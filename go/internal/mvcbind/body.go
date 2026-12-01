package mvcbind

// [FromBody] JSON 请求体绑定：Content-Type 协商（415）、空体 / null、System.Text.Json 反序列化失败、
// 非空引用类型属性的 required 校验，以及 Guid 属性的转换校验。

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"time"
)

// PropRef 非空引用类型属性（Key = JSON 键，忽略大小写；ClrName = 错误键使用的 CLR 属性名）。
type PropRef struct {
	Key     string
	ClrName string
}

// GuidPath 以字符串承载 Guid 的 JSON 位置（Path 为 STJ 路径，数组元素可用 [*]）。
type GuidPath struct {
	Path    string
	ClrType string // System.Guid / System.Nullable`1[System.Guid]
}

// BodySpec [FromBody] 参数规格。
type BodySpec struct {
	// Param 参数名（required 错误键：req / request）。
	Param string
	// Type 参数 CLR 类型全名（根类型不匹配消息用）。
	Type string
	// AllowEmpty 可空参数（或 EmptyBodyBehavior.Allow）：空体 / null → 模型为 null，不报 required。
	AllowEmpty bool
	// RequiredProps 非空引用类型属性：显式 null → "The X field is required."。
	RequiredProps []PropRef
	// GuidPaths 需按 Guid 校验的字符串位置。
	GuidPaths []GuidPath
	// TypeNames Go 类型无法区分的位置 → CLR 类型名（如枚举 $.networkSelection.mode）。
	TypeNames map[string]string
}

// BodyResult 请求体绑定结果（不写响应，便于与路由 / 查询参数的错误合并后一次写出）。
type BodyResult struct {
	UnsupportedMedia bool
	Internal         bool
	// Errs 绑定 / 校验失败（非空时才有意义）。
	Errs *Errors
}

// BindBody 读取并反序列化请求体。AllowEmpty 且无请求体时视为模型 null（dest 不改动）。
func BindBody(r *http.Request, dest any, spec BodySpec) BodyResult {
	if !isJSONContentType(r) {
		if spec.AllowEmpty && !hasBody(r) {
			return BodyResult{}
		}
		return BodyResult{UnsupportedMedia: true}
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil {
		return BodyResult{Internal: true}
	}
	// 空体与 "null" 等价：格式化器返回 NoValue（STJ 对空白输入也返回 null）。
	if isBlankJSON(body) {
		if spec.AllowEmpty {
			return BodyResult{}
		}
		e := NewErrors()
		e.Add("", emptyBodyMessage)
		e.Add(spec.Param, RequiredMessage(spec.Param))
		return BodyResult{Errs: e}
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return BodyResult{Errs: jsonErrors(err, body, spec)}
	}
	tree, terr := walkJSON(body)
	if terr != nil {
		return BodyResult{Errs: jsonErrors(terr, body, spec)}
	}
	e := NewErrors()
	for _, p := range spec.RequiredProps {
		if v := tree.prop(p.Key); v != nil && v.kind == 'n' {
			e.Add(p.ClrName, RequiredMessage(p.ClrName))
		}
	}
	// Guid 转换失败在 STJ 里是 JsonException：模型为 null，非空参数同样补 required。
	for _, g := range spec.GuidPaths {
		for _, v := range tree.resolve(g.Path) {
			if v.kind == 's' && !IsValidGuid(v.str) {
				e.Add(v.path, conversionMessageAt(body, v.end, g.ClrType, v.path))
				if !spec.AllowEmpty {
					e.Add(spec.Param, RequiredMessage(spec.Param))
				}
			}
		}
	}
	if e.Invalid() {
		return BodyResult{Errs: e}
	}
	return BodyResult{}
}

// Write 失败时写出 415 / 400 / 500 并返回 true。
func (res BodyResult) Write(w http.ResponseWriter) bool {
	switch {
	case res.UnsupportedMedia:
		WriteUnsupportedMediaType(w)
		return true
	case res.Internal:
		WriteInternalError(w)
		return true
	case res.Errs != nil && res.Errs.Invalid():
		WriteValidation(w, res.Errs)
		return true
	}
	return false
}

// ReadBody 绑定 JSON 请求体；返回 false 时已写出 415 / 400 / 500 响应。
func ReadBody(w http.ResponseWriter, r *http.Request, dest any, spec BodySpec) bool {
	return !BindBody(r, dest, spec).Write(w)
}

// ---- 响应判定辅助 ----

// isJSONContentType MVC SystemTextJson 输入格式化器支持的媒体类型：application/json、text/json、application/*+json。
func isJSONContentType(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil {
		return false
	}
	mediaType = strings.ToLower(mediaType)
	return mediaType == "application/json" || mediaType == "text/json" ||
		(strings.HasPrefix(mediaType, "application/") && strings.HasSuffix(mediaType, "+json"))
}

// hasBody 请求是否可能带请求体（Content-Length 非零或分块传输）。
func hasBody(r *http.Request) bool {
	return !(r.ContentLength == 0 && r.Header.Get("Transfer-Encoding") == "")
}

func isBlankJSON(body []byte) bool {
	trimmed := bytes.TrimSpace(body)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

// ---- 反序列化失败 → 错误树 ----

func jsonErrors(err error, body []byte, spec BodySpec) *Errors {
	e := NewErrors()
	required := func() {
		if !spec.AllowEmpty {
			e.Add(spec.Param, RequiredMessage(spec.Param))
		}
	}
	var se *json.SyntaxError
	var te *json.UnmarshalTypeError
	switch {
	case errors.As(err, &se):
		e.Add("$", syntaxMessage(body, se))
		required()
	case errors.As(err, &te):
		path := stjPath(te.Field)
		typeName := spec.Type
		if path != "$" {
			typeName = clrTypeName(te.Type, spec.typeName(path))
		}
		e.Add(path, conversionMessageAt(body, te.Offset, typeName, path))
		required()
	default:
		e.Add("$", "Unexpected end of JSON input. Path: $ | LineNumber: 0 | BytePositionInLine: "+strconv.Itoa(len(body))+".")
		required()
	}
	return e
}

// stjPath Go 的 UnmarshalTypeError.Field（以 '.' 分隔，数组下标为数字段）→ STJ 路径；空 → "$"。
func stjPath(field string) string {
	if field == "" {
		return "$"
	}
	var b strings.Builder
	b.WriteString("$")
	for _, seg := range strings.Split(field, ".") {
		if _, err := strconv.Atoi(seg); err == nil {
			b.WriteString("[" + seg + "]")
		} else {
			b.WriteString("." + seg)
		}
	}
	return b.String()
}

func (s BodySpec) typeName(path string) string {
	if s.TypeNames == nil {
		return ""
	}
	if name, ok := s.TypeNames[path]; ok {
		return name
	}
	// 具体下标回退到 [*]。
	if i := strings.LastIndex(path, "["); i > 0 && strings.HasSuffix(path, "]") {
		if name, ok := s.TypeNames[path[:i]+"[*]"]; ok {
			return name
		}
	}
	return ""
}

// clrTypeNames 已登记的 Go 命名类型 → CLR 类型名。
var clrTypeNames = map[reflect.Type]string{}

// RegisterClrName 登记命名类型的 CLR 类型名（反序列化失败的 "could not be converted to X" 消息用）。
func RegisterClrName(sample any, clrName string) {
	clrTypeNames[reflect.TypeOf(sample)] = clrName
}

func clrTypeName(t reflect.Type, override string) string {
	if override != "" {
		return override
	}
	for t.Kind() == reflect.Pointer {
		elem := t.Elem()
		if isValueType(elem) {
			return "System.Nullable`1[" + clrTypeName(elem, "") + "]"
		}
		t = elem
	}
	switch t.Kind() {
	case reflect.String:
		return "System.String"
	case reflect.Bool:
		return "System.Boolean"
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return "System.Int" + strconv.Itoa(t.Bits())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		return "System.UInt" + strconv.Itoa(t.Bits())
	case reflect.Float32:
		return "System.Single"
	case reflect.Float64:
		return "System.Double"
	case reflect.Slice:
		return "System.Collections.Generic.List`1[" + clrTypeName(t.Elem(), "") + "]"
	case reflect.Map:
		return "System.Collections.Generic.Dictionary`2[" + clrTypeName(t.Key(), "") + "," + clrTypeName(t.Elem(), "") + "]"
	case reflect.Interface:
		return "System.Object"
	}
	if name, ok := clrTypeNames[t]; ok {
		return name
	}
	return t.String()
}

func isValueType(t reflect.Type) bool {
	switch t.Kind() {
	case reflect.Pointer, reflect.Slice, reflect.Map, reflect.Interface, reflect.Func, reflect.Chan, reflect.UnsafePointer:
		return false
	}
	return true
}

// conversionMessageAt 字节偏移换算行列后拼出 STJ 的转换失败消息。
func conversionMessageAt(body []byte, offset int64, typeName, path string) string {
	line, pos := linePosition(body, offset)
	return "The JSON value could not be converted to " + typeName + ". Path: " + path +
		" | LineNumber: " + strconv.FormatInt(line, 10) + " | BytePositionInLine: " + strconv.FormatInt(pos, 10) + "."
}

// syntaxMessage 常见语法错误映射到 STJ 文案（其余沿用 Go 文案）；位置为出错字节在行内的 0 基偏移。
func syntaxMessage(body []byte, se *json.SyntaxError) string {
	msg := se.Error()
	off := se.Offset
	if off > int64(len(body)) {
		off = int64(len(body))
	}
	text := msg
	pos := off - 1
	var c byte
	if pos >= 0 && pos < int64(len(body)) {
		c = body[pos]
	}
	switch {
	case strings.Contains(msg, "looking for beginning of object key string"):
		text = displayChar(c) + " is an invalid start of a property name. Expected a '\"'."
	case strings.Contains(msg, "unexpected end of JSON input"):
		text, pos = "Unexpected end of JSON input.", off
	case strings.Contains(msg, "after top-level value"):
		text = displayChar(c) + " is invalid after a single JSON value. Expected end of data."
	case strings.Contains(msg, "looking for beginning of value"):
		text = displayChar(c) + " is an invalid start of a value."
	}
	line, linePos := linePosition(body, pos)
	return text + " Path: $ | LineNumber: " + strconv.FormatInt(line, 10) + " | BytePositionInLine: " + strconv.FormatInt(linePos, 10) + "."
}

func displayChar(c byte) string {
	if c >= 0x20 && c < 0x7f {
		return "'" + string(c) + "'"
	}
	return "0x" + strings.ToUpper(strconv.FormatUint(uint64(c), 16))
}

// linePosition 字节偏移 → (LineNumber 从 0 计, BytePositionInLine 行内 0 基字节数)。
func linePosition(body []byte, offset int64) (int64, int64) {
	if offset < 0 {
		offset = 0
	}
	if offset > int64(len(body)) {
		offset = int64(len(body))
	}
	before := body[:offset]
	line := bytes.Count(before, []byte{'\n'})
	lastNewline := bytes.LastIndexByte(before, '\n')
	return int64(line), offset - int64(lastNewline) - 1
}

// ---- 泛型 JSON 树（带偏移） ----

type jnode struct {
	kind  byte // 'o' 对象 'a' 数组 's' 字符串 'n' null '#' 数字 'b' 布尔
	str   string
	end   int64  // 值 token（复合值含收尾定界符）之后的字节偏移
	path  string // STJ 路径
	props []jprop
	items []*jnode
}

type jprop struct {
	key string
	val *jnode
}

func walkJSON(body []byte) (*jnode, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	n, err := walkValue(dec, "$")
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, errors.New("mvcbind: 顶层值之后有多余内容")
		}
		return nil, err
	}
	return n, nil
}

func walkValue(dec *json.Decoder, path string) (*jnode, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	n := &jnode{path: path}
	switch t := tok.(type) {
	case json.Delim:
		switch t {
		case '{':
			n.kind = 'o'
			for dec.More() {
				kt, err := dec.Token()
				if err != nil {
					return nil, err
				}
				key, _ := kt.(string)
				v, err := walkValue(dec, path+"."+key)
				if err != nil {
					return nil, err
				}
				n.props = append(n.props, jprop{key: key, val: v})
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
		case '[':
			n.kind = 'a'
			for i := 0; dec.More(); i++ {
				v, err := walkValue(dec, path+"["+strconv.Itoa(i)+"]")
				if err != nil {
					return nil, err
				}
				n.items = append(n.items, v)
			}
			if _, err := dec.Token(); err != nil {
				return nil, err
			}
		}
	case string:
		n.kind, n.str = 's', t
	case nil:
		n.kind = 'n'
	case json.Number:
		n.kind = '#'
	case bool:
		n.kind = 'b'
	}
	n.end = dec.InputOffset()
	return n, nil
}

// prop 顶层属性（键忽略大小写）。
func (n *jnode) prop(key string) *jnode {
	for _, p := range n.props {
		if strings.EqualFold(p.key, key) {
			return p.val
		}
	}
	return nil
}

type pathSegment struct {
	name    string
	index   int  // 具体下标
	anyItem bool // [*]
}

// resolve 按 STJ 路径取值节点（属性名忽略大小写；[*] 取全部元素）。
func (n *jnode) resolve(path string) []*jnode {
	current := []*jnode{n}
	for _, seg := range parsePath(path) {
		var next []*jnode
		for _, c := range current {
			if seg.name != "" {
				if v := c.prop(seg.name); v != nil {
					next = append(next, v)
				}
				continue
			}
			if seg.anyItem {
				next = append(next, c.items...)
			} else if seg.index >= 0 && seg.index < len(c.items) {
				next = append(next, c.items[seg.index])
			}
		}
		current = next
	}
	return current
}

// parsePath "$.a.b[*].c[0]" → [a, b(*), c, [0]]。
func parsePath(path string) []pathSegment {
	if !strings.HasPrefix(path, "$") {
		return nil
	}
	var out []pathSegment
	rest := path[1:]
	for rest != "" {
		switch rest[0] {
		case '.':
			i := 1
			for i < len(rest) && rest[i] != '.' && rest[i] != '[' {
				i++
			}
			out = append(out, pathSegment{name: rest[1:i]})
			rest = rest[i:]
		case '[':
			i := strings.IndexByte(rest, ']')
			if i < 0 {
				return out
			}
			inner := rest[1:i]
			if inner == "*" {
				out = append(out, pathSegment{anyItem: true})
			} else if idx, err := strconv.Atoi(inner); err == nil {
				out = append(out, pathSegment{index: idx})
			}
			rest = rest[i+1:]
		default:
			return out
		}
	}
	return out
}

// ---- 简单类型解析（路由 / 查询参数） ----

// IsValidGuid 字符串是否为 Guid 文本（Guid.TryParse 的 N / D / B / P 格式，不支持 X 格式）。
func IsValidGuid(s string) bool {
	_, ok := ParseGuid(s)
	return ok
}

// ParseGuid 解析 Guid 文本并返回 D 格式小写；失败返回 false。
func ParseGuid(s string) (string, bool) {
	if len(s) >= 2 && (s[0] == '{' || s[0] == '(') {
		closing := byte('}')
		if s[0] == '(' {
			closing = ')'
		}
		if s[len(s)-1] != closing {
			return "", false
		}
		s = s[1 : len(s)-1]
	}
	hex := s
	if len(s) == 36 {
		if s[8] != '-' || s[13] != '-' || s[18] != '-' || s[23] != '-' {
			return "", false
		}
		hex = s[0:8] + s[9:13] + s[14:18] + s[19:23] + s[24:]
	} else if len(s) != 32 {
		return "", false
	}
	if !isHexRun(hex) {
		return "", false
	}
	hex = strings.ToLower(hex)
	return hex[0:8] + "-" + hex[8:12] + "-" + hex[12:16] + "-" + hex[16:20] + "-" + hex[20:], true
}

func isHexRun(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// ParseInt32 int.TryParse（NumberStyles.Integer：首尾空白、可选符号）。
func ParseInt32(s string) (int, bool) {
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 32)
	if err != nil {
		return 0, false
	}
	return int(n), true
}

var dateTimeOffsetLayouts = []string{
	"2006-01-02",
	"2006-01-02T15:04",
	"2006-01-02T15:04:05",
	"2006-01-02T15:04:05.999999999",
	"2006-01-02T15:04Z07:00",
	"2006-01-02T15:04:05Z07:00",
	"2006-01-02T15:04:05.999999999Z07:00",
	"2006-01-02 15:04",
	"2006-01-02 15:04:05",
	"2006-01-02 15:04:05.999999999",
	"2006-01-02 15:04Z07:00",
	"2006-01-02 15:04:05Z07:00",
	"2006-01-02 15:04:05.999999999Z07:00",
}

// ParseDateTimeOffset DateTimeOffset.TryParse(s, InvariantCulture, DateTimeStyles.None) 的 ISO 8601 子集：
// 无偏移的时间按本地时区；日历格式（如 11/01/2026）与 RFC 1123 不支持。
func ParseDateTimeOffset(s string) (time.Time, error) {
	s = strings.TrimSpace(s)
	for _, layout := range dateTimeOffsetLayouts {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("mvcbind: 无法解析 DateTimeOffset " + strconv.Quote(s))
}

// ---- 非 [ApiController] 控制器（如 GoogleAccountsApiController）----

// PlainBodyResult 普通 ControllerBase 的 [FromBody] 绑定结果：没有自动 400，
// 模型绑定失败时动作照常执行、模型为 null。
type PlainBodyResult struct {
	// UnsupportedMedia 请求体 Content-Type 无匹配的输入格式化器 → 415 空体（MVC 的 Consumes 行为）。
	UnsupportedMedia bool
	// Null 模型为 null（空体 / null / 畸形 JSON / 顶层非对象）。
	Null bool
}

// BindPlain 读取 JSON 请求体到 dest；绑定失败不报错，仅标记 Null（dest 保持零值）。
func BindPlain(r *http.Request, dest any) PlainBodyResult {
	if !isJSONContentType(r) {
		return PlainBodyResult{UnsupportedMedia: true}
	}
	body, err := io.ReadAll(r.Body)
	_ = r.Body.Close()
	if err != nil || isBlankJSON(body) {
		return PlainBodyResult{Null: true}
	}
	if err := json.Unmarshal(body, dest); err != nil {
		return PlainBodyResult{Null: true}
	}
	return PlainBodyResult{}
}

// WriteUnsupportedMediaTypeEmpty 415 空体。
func WriteUnsupportedMediaTypeEmpty(w http.ResponseWriter) {
	w.WriteHeader(http.StatusUnsupportedMediaType)
}

// ParseGuidOrEmpty Guid 参数绑定：解析失败得到 Guid.Empty（不产生模型错误）。
func ParseGuidOrEmpty(s string) string {
	id, ok := ParseGuid(s)
	if !ok {
		return "00000000-0000-0000-0000-000000000000"
	}
	return id
}
