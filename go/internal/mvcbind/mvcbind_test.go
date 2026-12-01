package mvcbind

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// 期望值均取自真实 .NET 实例（1.0.1.57）2026-12-01 实测；traceId 固定为 00-fixed-0000000000000000000000-000000000000-00。
const testTrace = "00-fixed-0000000000000000000000-000000000000-00"

type testComplete struct {
	CallbackURL *string `json:"callbackUrl"`
	DisplayName *string `json:"displayName"`
}

type testSelection struct {
	Mode           int     `json:"mode"`
	ProxyProfileID *string `json:"proxyProfileId"`
}

type testStart struct {
	NetworkSelection     *testSelection `json:"networkSelection"`
	DisplayName          *string        `json:"displayName"`
	ReauthorizeAccountID *string        `json:"reauthorizeAccountId"`
}

type testExport struct {
	AccountIds []string `json:"accountIds"`
}

type testModelSelection struct {
	RemoteModelName *string `json:"remoteModelName"`
	DisplayName     *string `json:"displayName"`
	Selected        bool    `json:"selected"`
}

type testBatch struct {
	SourceAccountId string                `json:"sourceAccountId"`
	Selections      []*testModelSelection `json:"selections"`
}

func fixedTrace(t *testing.T) {
	t.Helper()
	old := NewTraceID
	NewTraceID = func() string { return testTrace }
	t.Cleanup(func() { NewTraceID = old })
}

// run 发送请求并返回 (状态码, Content-Type, 响应体)。
func run(t *testing.T, method, target, contentType, body string, dest any, spec BodySpec) (int, string, string, bool) {
	t.Helper()
	r := httptest.NewRequest(method, target, strings.NewReader(body))
	if contentType != "" {
		r.Header.Set("Content-Type", contentType)
	}
	r.ContentLength = int64(len(body))
	w := httptest.NewRecorder()
	ok := ReadBody(w, r, dest, spec)
	resp := w.Result()
	return resp.StatusCode, resp.Header.Get("Content-Type"), w.Body.String(), ok
}

const (
	validationPrefix = `{"type":"https://tools.ietf.org/html/rfc9110#section-15.5.1","title":"One or more validation errors occurred.","status":400,"errors":`
	traceSuffix      = `,"traceId":"` + testTrace + `"}`
)

func TestReadBodyEmptyAndNullRequiredBody(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", Type: "AITool.Web.Controllers.Admin.CompleteOAuthRequest"}
	want := validationPrefix + `{"":["A non-empty request body is required."],"req":["The req field is required."]}` + traceSuffix
	for _, body := range []string{"", "null", "   "} {
		status, ct, got, ok := run(t, "POST", "/", "application/json", body, &testComplete{}, spec)
		if ok || status != 400 || ct != ProblemContentType || got != want {
			t.Fatalf("body %q: ok=%v status=%d ct=%s\n got %s\nwant %s", body, ok, status, ct, got, want)
		}
	}
}

func TestReadBodyMalformed(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", Type: "AITool.Web.Controllers.Admin.CompleteOAuthRequest"}
	want := validationPrefix + `{"$":["'b' is an invalid start of a property name. Expected a '\"'. Path: $ | LineNumber: 0 | BytePositionInLine: 1."],"req":["The req field is required."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{bad`, &testComplete{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestReadBodyRootTypeMismatch(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", Type: "AITool.Web.Controllers.Admin.CompleteOAuthRequest"}
	want := validationPrefix + `{"$":["The JSON value could not be converted to AITool.Web.Controllers.Admin.CompleteOAuthRequest. Path: $ | LineNumber: 0 | BytePositionInLine: 1."],"req":["The req field is required."]}` + traceSuffix
	for _, body := range []string{"5", "[]"} {
		_, _, got, ok := run(t, "POST", "/", "application/json", body, &testComplete{}, spec)
		if ok || got != want {
			t.Fatalf("body %q: ok=%v\n got %s\nwant %s", body, ok, got, want)
		}
	}
}

func TestReadBodyNestedTypeMismatchComesAfterRequired(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", Type: "AITool.Web.Controllers.Admin.CompleteOAuthRequest"}
	want := validationPrefix + `{"req":["The req field is required."],"$.callbackUrl":["The JSON value could not be converted to System.String. Path: $.callbackUrl | LineNumber: 0 | BytePositionInLine: 16."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"callbackUrl":5}`, &testComplete{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
	want = validationPrefix + `{"req":["The req field is required."],"$.displayName":["The JSON value could not be converted to System.String. Path: $.displayName | LineNumber: 0 | BytePositionInLine: 34."]}` + traceSuffix
	_, _, got, ok = run(t, "POST", "/", "application/json", `{"callbackUrl":"x","displayName":5}`, &testComplete{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestReadBodyGuidListElement(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", GuidPaths: []GuidPath{{Path: "$.accountIds[*]", ClrType: "System.Guid"}}}
	want := validationPrefix + `{"req":["The req field is required."],"$.accountIds[0]":["The JSON value could not be converted to System.Guid. Path: $.accountIds[0] | LineNumber: 0 | BytePositionInLine: 20."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"accountIds":["abc"]}`, &testExport{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestReadBodyGuidProperty(t *testing.T) {
	fixedTrace(t)
	// batch-apply：非空 Guid 属性 → 先 required（request）再路径错误。
	spec := BodySpec{Param: "request", GuidPaths: []GuidPath{{Path: "$.sourceAccountId", ClrType: "System.Guid"}}}
	want := validationPrefix + `{"request":["The request field is required."],"$.sourceAccountId":["The JSON value could not be converted to System.Guid. Path: $.sourceAccountId | LineNumber: 0 | BytePositionInLine: 24."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"sourceAccountId":"zzz","selections":[{"remoteModelName":"gpt-x","selected":true}]}`, &testBatch{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestReadBodyGuidNullable(t *testing.T) {
	fixedTrace(t)
	// start-oauth：可空参数，Guid? 转换失败 → 仅路径错误。
	spec := BodySpec{Param: "req", AllowEmpty: true, GuidPaths: []GuidPath{{Path: "$.reauthorizeAccountId", ClrType: "System.Nullable`1[System.Guid]"}}}
	want := validationPrefix + `{"$.reauthorizeAccountId":["The JSON value could not be converted to System.Nullable` + "`1[System.Guid]. Path: $.reauthorizeAccountId | LineNumber: 0 | BytePositionInLine: 29.\"]}" + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"reauthorizeAccountId":"zzz"}`, &testStart{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestReadBodyRequiredPropertyNull(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "request", RequiredProps: []PropRef{{Key: "selections", ClrName: "Selections"}}}
	want := validationPrefix + `{"Selections":["The Selections field is required."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"selections":null}`, &testBatch{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
	// 缺失 → 默认空列表，不报错。
	if _, _, _, ok := run(t, "POST", "/", "application/json", `{}`, &testBatch{}, spec); !ok {
		t.Fatal("{} 应绑定成功")
	}
}

func TestReadBodyEnumTypeNameOverride(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", AllowEmpty: true, TypeNames: map[string]string{"$.networkSelection.mode": "AITool.Domain.Operations.NetworkMode"}}
	want := validationPrefix + `{"$.networkSelection.mode":["The JSON value could not be converted to AITool.Domain.Operations.NetworkMode. Path: $.networkSelection.mode | LineNumber: 0 | BytePositionInLine: 31."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"networkSelection":{"mode":"x"}}`, &testStart{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestReadBodyUnsupportedMediaType(t *testing.T) {
	fixedTrace(t)
	want := `{"type":"https://tools.ietf.org/html/rfc9110#section-15.5.16","title":"Unsupported Media Type","status":415,"traceId":"` + testTrace + `"}`
	spec := BodySpec{Param: "req", Type: "T"}
	for _, ct := range []string{"", "text/plain"} {
		status, contentType, got, ok := run(t, "POST", "/", ct, "", &testComplete{}, spec)
		if ok || status != 415 || contentType != ProblemContentType || got != want {
			t.Fatalf("ct %q: ok=%v status=%d\n got %s\nwant %s", ct, ok, status, got, want)
		}
	}
	// 允许空体 + 无请求体：不协商 Content-Type，模型为 null。
	if _, _, _, ok := run(t, "POST", "/", "", "", &testStart{}, BodySpec{Param: "req", AllowEmpty: true}); !ok {
		t.Fatal("允许空体且无请求体应绑定成功")
	}
	// 允许空体但有请求体且非 JSON → 415。
	status, _, got, ok := run(t, "POST", "/", "", "{}", &testStart{}, BodySpec{Param: "req", AllowEmpty: true})
	if ok || status != 415 || got != want {
		t.Fatalf("ok=%v status=%d\n got %s\nwant %s", ok, status, got, want)
	}
	// JSON 媒体类型变体。
	for _, ct := range []string{"application/json; charset=utf-8", "text/json", "application/merge-patch+json", "APPLICATION/JSON"} {
		if _, _, _, ok := run(t, "POST", "/", ct, "{}", &testComplete{}, spec); !ok {
			t.Fatalf("ct %q 应可绑定", ct)
		}
	}
}

func TestWriteNotFoundAndInternal(t *testing.T) {
	fixedTrace(t)
	w := httptest.NewRecorder()
	WriteNotFound(w)
	if got, want := w.Body.String(), `{"type":"https://tools.ietf.org/html/rfc9110#section-15.5.5","title":"Not Found","status":404,"traceId":"`+testTrace+`"}`; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	if w.Header().Get("Content-Type") != ProblemContentType || w.Code != 404 {
		t.Fatalf("status=%d ct=%s", w.Code, w.Header().Get("Content-Type"))
	}
	w = httptest.NewRecorder()
	WriteInternalError(w)
	if got, want := w.Body.String(), `{"message":"服务器内部异常"}`; got != want || w.Code != 500 || w.Header().Get("Content-Type") != JSONContentType {
		t.Fatalf("\n got %s (status %d)\nwant %s", got, w.Code, want)
	}
}

func TestErrorsEnumerationOrder(t *testing.T) {
	e := NewErrors()
	e.AddInvalidValue("start", "abc")
	e.AddInvalidValue("end", "xyz")
	e.AddInvalidValue("networkMode", "abc")
	e.AddInvalidValue("proxyProfileId", "zzz")
	e.Add("", emptyBodyMessage)
	e.Add("req", "r")
	e.Add("$.a[0]", "x")
	e.Add("$.b", "y")
	// 同层按「长度 → 忽略大小写序数」：end/req(3) < start(5) < networkMode(11) < proxyProfileId(14)；
	// 深一层节点（$.a[0]）排在当前层全部节点（含 $.b）之后。
	want := []string{"", "end", "req", "start", "networkMode", "proxyProfileId", "$.b", "$.a[0]"}
	if got := e.Keys(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("keys %v\nwant %v", got, want)
	}
	// 同一键的多条消息按加入顺序。
	e2 := NewErrors()
	e2.Add("id", "one")
	e2.Add("id", "two")
	if got, want := string(mustJSON(e2)), `{"id":["one","two"]}`; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func mustJSON(e *Errors) []byte {
	b, err := e.MarshalJSON()
	if err != nil {
		panic(err)
	}
	return b
}

func TestErrorsNoHTMLEscaping(t *testing.T) {
	e := NewErrors()
	e.AddInvalidValue("id", `<a&b>`)
	if got, want := string(mustJSON(e)), `{"id":["The value '<a&b>' is not valid."]}`; got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
}

func TestParseGuid(t *testing.T) {
	const d = "0f8fad5b-d9cb-469f-a165-70867728950e"
	for _, s := range []string{d, strings.ToUpper(d), "0f8fad5bd9cb469fa16570867728950e", "{" + d + "}", "(" + d + ")"} {
		got, ok := ParseGuid(s)
		if !ok || got != d {
			t.Fatalf("%q → %q ok=%v", s, got, ok)
		}
	}
	for _, s := range []string{"", "abc", "0f8fad5b-d9cb-469f-a165-70867728950", "{" + d, " " + d + " ", "0f8fad5b-d9cb-469f-a165-70867728950g"} {
		if _, ok := ParseGuid(s); ok {
			t.Fatalf("%q 不应解析成功", s)
		}
	}
}

func TestParseDateTimeOffset(t *testing.T) {
	local := time.Local
	cases := []struct {
		in   string
		want time.Time
	}{
		{"2026-11-01", time.Date(2026, 11, 1, 0, 0, 0, 0, local)},
		{"2026-11-30T00:00:00", time.Date(2026, 11, 30, 0, 0, 0, 0, local)},
		{"2026-11-30 00:00:00", time.Date(2026, 11, 30, 0, 0, 0, 0, local)},
		{"2026-11-01T00:00:00+08:00", time.Date(2026, 11, 1, 0, 0, 0, 0, time.FixedZone("", 8*3600))},
		{"2026-11-01T00:00:00.1234567Z", time.Date(2026, 11, 1, 0, 0, 0, 123456700, time.UTC)},
	}
	for _, c := range cases {
		got, err := ParseDateTimeOffset(c.in)
		if err != nil || !got.Equal(c.want) {
			t.Fatalf("%q → %v (%v)\nwant %v", c.in, got, err, c.want)
		}
	}
	for _, s := range []string{"", "abc", "2026-13-01"} {
		if _, err := ParseDateTimeOffset(s); err == nil {
			t.Fatalf("%q 不应解析成功", s)
		}
	}
}

func TestSyntaxMessageVariants(t *testing.T) {
	fixedTrace(t)
	spec := BodySpec{Param: "req", Type: "T"}
	want := validationPrefix + `{"$":["Unexpected end of JSON input. Path: $ | LineNumber: 0 | BytePositionInLine: 6."],"req":["The req field is required."]}` + traceSuffix
	_, _, got, ok := run(t, "POST", "/", "application/json", `{"a":1`, &testComplete{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
	want = validationPrefix + `{"$":["'x' is invalid after a single JSON value. Expected end of data. Path: $ | LineNumber: 0 | BytePositionInLine: 8."],"req":["The req field is required."]}` + traceSuffix
	_, _, got, ok = run(t, "POST", "/", "application/json", `{"a":1} x`, &testComplete{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
	want = validationPrefix + `{"$":["'y' is an invalid start of a value. Path: $ | LineNumber: 0 | BytePositionInLine: 5."],"req":["The req field is required."]}` + traceSuffix
	_, _, got, ok = run(t, "POST", "/", "application/json", `{"a":y}`, &testComplete{}, spec)
	if ok || got != want {
		t.Fatalf("ok=%v\n got %s\nwant %s", ok, got, want)
	}
}

func TestLinePosition(t *testing.T) {
	line, pos := linePosition([]byte("{\"a\":\n5}"), 7)
	if line != 1 || pos != 1 {
		t.Fatalf("line=%d pos=%d", line, pos)
	}
}
