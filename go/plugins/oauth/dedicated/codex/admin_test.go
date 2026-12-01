package codex

// 管理端点测试：响应形态取自真实 .NET 实例（1.0.1.57）2026-12-01 实测
// （自动 400 / 415 / 空 NotFound() / 裸对象 / 207 / 404 文案），行为对齐 CodexApiController。

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

const (
	adminTrace       = "00-admin-0000000000000000000000-000000000000-00"
	adminValidation  = `{"type":"https://tools.ietf.org/html/rfc9110#section-15.5.1","title":"One or more validation errors occurred.","status":400,"errors":`
	adminTraceSuffix = `,"traceId":"` + adminTrace + `"}`
)

// stjTimePattern DateTimeOffset 的 System.Text.Json 形态（秒后小数按需出现，偏移 ±hh:mm；库内文本按本地时区回读）。
var stjTimePattern = regexp.MustCompile(`^2026-12-01T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]+)?[+-][0-9]{2}:[0-9]{2}$`)

// oPattern DateTimeOffset.ToString("o")：固定 7 位小数 + ±hh:mm。
var oPattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}\.[0-9]{7}[+-][0-9]{2}:[0-9]{2}$`)

type adminFixture struct {
	t *testing.T
	*provFixture
	api      *AdminAPI
	router   chi.Router
	ts       *tokenServer
	oauth    *OAuthClient
	quota    *QuotaService
	cooldown *CooldownService
	reset    *ResetCreditsService
	fetcher  *ModelFetcher
	feature  atomic.Bool
	insp     atomic.Bool
	clock    time.Time
}

func newAdminFixture(t *testing.T) *adminFixture {
	t.Helper()
	pf := newProvFixture(t)
	pf.exec("UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1")
	oldTrace := mvcbind.NewTraceID
	mvcbind.NewTraceID = func() string { return adminTrace }
	t.Cleanup(func() { mvcbind.NewTraceID = oldTrace })

	ts, oauth := newTokenServer(t)
	versions := stubVersions{version: "0.153.3", userAgent: "Codex Desktop/0.153.3 (x)"}
	refresher := &CredentialRefresher{Writer: pf.writer, Reader: pf.reader, OAuth: oauth, Now: time.Now}
	quota := NewQuotaService(pf.writer, pf.reader, versions, refresher, &oauthcore.InvalidationService{Writer: pf.writer},
		oauthcore.NewStateWriter(pf.writer, pf.reader), nil)
	usage := newJSONServer(t, http.StatusOK, usageBody, nil)
	quota.Endpoint = usage.URL + "/wham/usage"
	reset := &ResetCreditsService{Logger: logging.Discard()}
	f := &adminFixture{
		t: t, provFixture: pf, ts: ts, oauth: oauth, quota: quota,
		cooldown: &CooldownService{Writer: pf.writer, Reader: pf.reader, OAuth: oauth, Logger: logging.Discard(), Now: time.Now},
		reset:    reset, fetcher: NewModelFetcher(http.DefaultClient, versions),
		clock: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC),
	}
	f.feature.Store(true)
	quota.Now = func() time.Time { return f.clock }
	f.api = NewAdminAPI(AdminDeps{
		Writer: pf.writer, Reader: pf.reader, OAuth: oauth, ModelFetcher: f.fetcher, Versions: versions,
		Provisioner: pf.p, Quota: quota, Cooldown: f.cooldown, ResetCredits: reset, Cache: pf.cache,
		FeatureEnabled:    func(_ context.Context) (bool, error) { return f.feature.Load(), nil },
		InspectionEnabled: func(_ context.Context) (bool, error) { return f.insp.Load(), nil },
		Now:               func() time.Time { return f.clock },
		Logger:            logging.Discard(),
	})
	r := chi.NewRouter()
	r.NotFound(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNotFound) })
	r.Route("/api/admin/oauth", f.api.Mount)
	r.Route("/api/admin/codex", f.api.Mount)
	f.router = r
	return f
}

// call 发送请求并返回 (状态码, 响应体)。
func (f *adminFixture) call(method, path, contentType, body string) (int, string) {
	f.t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rdr)
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	w := httptest.NewRecorder()
	f.router.ServeHTTP(w, req)
	resp := w.Result()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func decodeBody(t *testing.T, body string) map[string]any {
	t.Helper()
	var out map[string]any
	if err := json.Unmarshal([]byte(body), &out); err != nil {
		t.Fatalf("响应不是 JSON 对象: %v\n%s", err, body)
	}
	return out
}

func wantBody(t *testing.T, status, wantStatus int, body, want string) {
	t.Helper()
	if status != wantStatus || body != want {
		t.Fatalf("status=%d\n got %s\nwant %s", status, body, want)
	}
}

// provisionA 建立一个带完整凭据的账号（workspace ws-a）。
func provisionA(t *testing.T, f *adminFixture) *domain.CodexAccount {
	t.Helper()
	return mustProvision(f.provFixture, provInput(sp("ws-a"), sp("a@example.com"), sp("plus"), "at-a"))
}

func loginJWT(workspace, email, plan, user string) string {
	return makeJWT(`{"email":"` + email + `","https://api.openai.com/auth":{"chatgpt_account_id":"` + workspace +
		`","chatgpt_plan_type":"` + plan + `","chatgpt_user_id":"` + user + `"}}`)
}

// ---- 功能开关与绑定顺序 ----

func TestAdminFeatureToggleHidesEverything(t *testing.T) {
	f := newAdminFixture(t)
	provisionA(t, f)
	f.feature.Store(false)
	for _, prefix := range []string{"/api/admin/oauth", "/api/admin/codex"} {
		status, body := f.call("GET", prefix+"/accounts", "", "")
		wantBody(t, status, http.StatusNotFound, body, `{"message":"OAuth 账号功能未启用"}`)
	}
	status, body := f.call("POST", "/api/admin/oauth/inspection/run", "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"message":"OAuth 账号功能未启用"}`)
	// 模型绑定（含自动 400）先于动作过滤器：绑定失败不受开关影响。
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", "")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"":["A non-empty request body is required."],"req":["The req field is required."]}`+adminTraceSuffix)
	status, body = f.call("POST", "/api/admin/oauth/accounts/abc/refresh-quota", "", "")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"id":["The value 'abc' is not valid."]}`+adminTraceSuffix)
	// 路由参数合法 + 请求体合法 + 开关关闭 → 404（动作不执行）。
	status, body = f.call("POST", "/api/admin/oauth/accounts/export-credentials", "application/json", `{"accountIds":["0f8fad5b-d9cb-469f-a165-70867728950e"]}`)
	wantBody(t, status, http.StatusNotFound, body, `{"message":"OAuth 账号功能未启用"}`)
}

func TestAdminBindingFailures(t *testing.T) {
	f := newAdminFixture(t)
	// 415：无 Content-Type / 非 JSON。
	want415 := `{"type":"https://tools.ietf.org/html/rfc9110#section-15.5.16","title":"Unsupported Media Type","status":415,"traceId":"` + adminTrace + `"}`
	for _, ct := range []string{"", "text/plain"} {
		status, body := f.call("POST", "/api/admin/oauth/complete-oauth", ct, "{}")
		wantBody(t, status, http.StatusUnsupportedMediaType, body, want415)
	}
	// 空体 / null / 畸形 JSON。
	wantEmpty := adminValidation + `{"":["A non-empty request body is required."],"req":["The req field is required."]}` + adminTraceSuffix
	for _, b := range []string{"", "null", "  "} {
		status, body := f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", b)
		wantBody(t, status, http.StatusBadRequest, body, wantEmpty)
	}
	status, body := f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{bad`)
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"$":["'b' is an invalid start of a property name. Expected a '\"'. Path: $ | LineNumber: 0 | BytePositionInLine: 1."],"req":["The req field is required."]}`+adminTraceSuffix)
	// 嵌套类型错误排在 required 之后（ModelStateDictionary 树遍历顺序）。
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":5}`)
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"req":["The req field is required."],"$.callbackUrl":["The JSON value could not be converted to System.String. Path: $.callbackUrl | LineNumber: 0 | BytePositionInLine: 16."]}`+adminTraceSuffix)
	// 可空参数（start-oauth）不补 required。
	status, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"zzz"}`)
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"$.reauthorizeAccountId":["The JSON value could not be converted to `+clrNullableGuid+`. Path: $.reauthorizeAccountId | LineNumber: 0 | BytePositionInLine: 29."]}`+adminTraceSuffix)
	// 非空引用类型属性显式 null。
	status, body = f.call("POST", "/api/admin/oauth/accounts/batch-apply-models", "application/json", `{"selections":null}`)
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"Selections":["The Selections field is required."]}`+adminTraceSuffix)
	// 导出：空体先自动 400，再是业务 400。
	status, body = f.call("POST", "/api/admin/oauth/accounts/export-credentials", "application/json", "")
	wantBody(t, status, http.StatusBadRequest, body, wantEmpty)
	status, body = f.call("POST", "/api/admin/oauth/accounts/export-credentials", "application/json", `{}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"请至少选择一个账号"}`)
	status, body = f.call("POST", "/api/admin/oauth/accounts/export-credentials", "application/json", `{"accountIds":["abc"]}`)
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"req":["The req field is required."],"$.accountIds[0]":["The JSON value could not be converted to System.Guid. Path: $.accountIds[0] | LineNumber: 0 | BytePositionInLine: 20."]}`+adminTraceSuffix)
	// 批量应用：源账号缺失即 Guid.Empty → 交给供给器。
	status, body = f.call("POST", "/api/admin/oauth/accounts/batch-apply-models", "application/json", `{"selections":[{"remoteModelName":"gpt-x","selected":true}]}`)
	wantBody(t, status, http.StatusNotFound, body, `{"message":"源账号不存在"}`)
	status, body = f.call("POST", "/api/admin/oauth/accounts/batch-apply-models", "application/json", `{"sourceAccountId":"zzz","selections":[{"remoteModelName":"gpt-x","selected":true}]}`)
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"request":["The request field is required."],"$.sourceAccountId":["The JSON value could not be converted to System.Guid. Path: $.sourceAccountId | LineNumber: 0 | BytePositionInLine: 24."]}`+adminTraceSuffix)
	// 导入模型 / 编辑账号：缺请求体。
	status, body = f.call("POST", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/import-selected-models", "application/json", "")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"":["A non-empty request body is required."],"request":["The request field is required."]}`+adminTraceSuffix)
	status, body = f.call("PUT", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000", "application/json", "")
	wantBody(t, status, http.StatusBadRequest, body, wantEmpty)
	// 查询参数简单类型。
	status, body = f.call("POST", "/api/admin/oauth/import-credential?networkMode=abc", "application/json", "{}")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"networkMode":["The value 'abc' is not valid."]}`+adminTraceSuffix)
	status, body = f.call("POST", "/api/admin/oauth/import-credential?networkMode=abc&proxyProfileId=zzz", "application/json", "{}")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"networkMode":["The value 'abc' is not valid."],"proxyProfileId":["The value 'zzz' is not valid."]}`+adminTraceSuffix)
	// Guid 路由参数。
	status, body = f.call("GET", "/api/admin/oauth/accounts/abc/reset-credits", "", "")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"id":["The value 'abc' is not valid."]}`+adminTraceSuffix)
	// {id:guid} 路由约束：不匹配即不属于本路由（宿主兜底）。
	status, body = f.call("GET", "/api/admin/oauth/accounts/abc/quota-periods", "", "")
	wantBody(t, status, http.StatusNotFound, body, "")
	// {id:guid} 命中但账号不存在 → 空 NotFound()（ProblemDetails）。
	status, body = f.call("GET", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/quota-periods", "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"type":"https://tools.ietf.org/html/rfc9110#section-15.5.5","title":"Not Found","status":404,"traceId":"`+adminTrace+`"}`)
	// quota-usage：缺失参数绑定到默认值 → 业务 400；非法值 → 自动 400（键序 end、start）。
	status, body = f.call("GET", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/quota-usage", "", "")
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"请选择不超过 366 天的有效时间范围"}`)
	status, body = f.call("GET", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/quota-usage?start=abc&end=xyz", "", "")
	wantBody(t, status, http.StatusBadRequest, body, adminValidation+`{"end":["The value 'xyz' is not valid."],"start":["The value 'abc' is not valid."]}`+adminTraceSuffix)
}

// ---- 登录 / 导入 ----

func TestAdminStartAndCompleteOAuth(t *testing.T) {
	f := newAdminFixture(t)
	status, body := f.call("POST", "/api/admin/oauth/start-oauth", "application/json", "")
	if status != 200 {
		t.Fatalf("start-oauth status=%d body=%s", status, body)
	}
	start := decodeBody(t, body)
	state, _ := start["state"].(string)
	urlText, _ := start["url"].(string)
	if state == "" || !strings.Contains(urlText, "state="+state) || len(f.api.sessions) != 1 {
		t.Fatalf("start-oauth 响应错误: %s", body)
	}
	// 回调 URL 缺参 / 空。
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:1455/auth/callback"}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"回调 URL 缺少 code 或 state"}`)
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"   "}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"回调 URL 不能为空"}`)
	// state 一次性 + 过期。
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:1455/auth/callback?code=c&state=bogus"}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"state 无效或已过期（10 分钟），请重新开始登录"}`)
	for k := range f.api.sessions {
		state = k
	}
	f.clock = f.clock.Add(11 * time.Minute)
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:1455/auth/callback?code=c&state=`+state+`"}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"state 已过期，请重新开始登录"}`)

	// 完整登录。
	f.clock = f.clock.Add(-11 * time.Minute)
	f.ts.body = `{"access_token":"at-login","refresh_token":"rt-login","id_token":"` + loginJWT("ws-login", "login@example.com", "plus", "u-login") + `","expires_in":3600}`
	_, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", "")
	state = decodeBody(t, body)["state"].(string)
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:1455/auth/callback?code=the-code&state=`+state+`","displayName":"  My Name  "}`)
	if status != 200 {
		t.Fatalf("complete-oauth status=%d body=%s", status, body)
	}
	form := f.ts.form(t, int(f.ts.hits.Load())-1)
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "the-code" || form.Get("code_verifier") == "" {
		t.Fatalf("token 交换请求形态错误: %v", form)
	}
	summary := decodeBody(t, body)
	if summary["displayName"] != "My Name" || summary["email"] != "login@example.com" || summary["planType"] != "plus" ||
		summary["accountId"] != "ws-login" || summary["windows"] != nil || summary["message"] != nil || summary["isEnabled"] != true {
		t.Fatalf("summary 错误: %s", body)
	}
	if created, _ := summary["createdAt"].(string); !stjTimePattern.MatchString(created) {
		t.Fatalf("createdAt 应为 System.Text.Json DateTimeOffset 形态: %v", summary["createdAt"])
	}
	if f.count("CodexAccounts", "") != 1 {
		t.Fatal("应建立 1 个账号")
	}
	// state 已消费。
	status, _ = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:1455/auth/callback?code=c&state=`+state+`"}`)
	if status != 400 {
		t.Fatalf("state 应一次性: %d", status)
	}
	// 授权码交换失败。
	_, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", "")
	state = decodeBody(t, body)["state"].(string)
	f.ts.status = http.StatusBadRequest
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost:1455/auth/callback?code=c&state=`+state+`"}`)
	if status != 400 || !strings.HasPrefix(body, `{"message":"授权码交换失败：`) {
		t.Fatalf("交换失败形态: %d %s", status, body)
	}
}

func TestAdminReauthorizeFlow(t *testing.T) {
	f := newAdminFixture(t)
	// 存量账号带可解析的 user id：不同成员（同邮箱）登录必须被拒绝。
	in := provInput(sp("ws-a"), sp("a@example.com"), sp("plus"), "at-a")
	in.IdToken = loginJWT("ws-a", "a@example.com", "plus", "u-1")
	acct := mustProvision(f.provFixture, in)
	// 原账号不存在 / Guid.Empty。
	status, body := f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"00000000-0000-0000-0000-000000000000"}`)
	wantBody(t, status, http.StatusNotFound, body, `{"message":"原账号不存在，请刷新列表。"}`)
	status, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"0f8fad5b-d9cb-469f-a165-70867728950e"}`)
	wantBody(t, status, http.StatusNotFound, body, `{"message":"原账号不存在，请刷新列表。"}`)
	// 重新登录不得改网络选择。
	status, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"`+acct.Id+`","networkSelection":{"mode":1}}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"重新登录沿用原账号网络策略，请先在账号设置中修改。"}`)

	// 不同成员 → codex_reauthorization_rejected。
	_, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"`+strings.ToUpper(acct.Id)+`"}`)
	state := decodeBody(t, body)["state"].(string)
	f.ts.body = `{"access_token":"at-other","refresh_token":"rt-other","id_token":"` + loginJWT("ws-a", "a@example.com", "plus", "u-other") + `","expires_in":3600}`
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost/cb?code=c&state=`+state+`","displayName":"Ignored"}`)
	if status != 400 || !strings.HasPrefix(body, `{"code":"codex_reauthorization_rejected","message":"`) {
		t.Fatalf("status=%d body=%s", status, body)
	}
	// 同成员 → 原地更新，账号数不变；重新登录时 displayName 入参被忽略。
	_, body = f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"`+acct.Id+`"}`)
	state = decodeBody(t, body)["state"].(string)
	f.ts.body = `{"access_token":"at-re","refresh_token":"rt-re","id_token":"` + loginJWT("ws-a", "a@example.com", "plus", "u-1") + `","expires_in":3600}`
	status, body = f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", `{"callbackUrl":"http://localhost/cb?code=c&state=`+state+`","displayName":"Ignored"}`)
	if status != 200 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if f.count("CodexAccounts", "") != 1 || derefPtr(f.account(acct.Id).AccessToken) != "at-re" || f.account(acct.Id).DisplayName == "Ignored" {
		t.Fatalf("重新登录应原地更新: %s", body)
	}
}

func TestAdminImportCredential(t *testing.T) {
	f := newAdminFixture(t)
	good := `{"access_token":"imp-at","refresh_token":"imp-rt","id_token":"` + loginJWT("ws-imp", "imp@example.com", "pro", "u-imp") + `"}`
	// raw body：无 name 查询参数 → 失败项 fileName 为 null。
	status, body := f.call("POST", "/api/admin/oauth/import-credential", "application/json", `{bad`)
	wantBody(t, status, http.StatusMultiStatus, body, `{"successes":[],"failures":[{"fileName":null,"error":"JSON 格式非法"}]}`)
	status, body = f.call("POST", "/api/admin/oauth/import-credential?name=auth.json", "application/json", `{}`)
	wantBody(t, status, http.StatusMultiStatus, body, `{"successes":[],"failures":[{"fileName":"auth.json","error":"缺少 access_token / refresh_token / id_token 中的必填项"}]}`)
	// raw body 成功。
	status, body = f.call("POST", "/api/admin/oauth/import-credential", "application/json", good)
	if status != 200 || !strings.HasPrefix(body, `{"successes":[{`) || strings.Contains(body, `"failures"`) || f.count("CodexAccounts", "") != 1 {
		t.Fatalf("status=%d body=%s", status, body)
	}
	if got := f.account(f.accounts()[0].Id).DisplayName; !strings.HasPrefix(got, "imp@example.com") {
		t.Fatalf("默认名应由 provisioner 按邮箱生成: %q", got)
	}
	// multipart：两个文件（一好一坏）→ 207，顺序与文件名保留。
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for _, item := range [][2]string{{"a.json", `{"type":"codex"}`}, {"b.json", `{bad`}} {
		part, _ := mw.CreateFormFile("files", item[0])
		_, _ = part.Write([]byte(item[1]))
	}
	_ = mw.Close()
	status, body = f.call("POST", "/api/admin/oauth/import-credential", mw.FormDataContentType(), buf.String())
	if status != 207 || !strings.Contains(body, `"fileName":"a.json"`) || !strings.Contains(body, `"fileName":"b.json"`) ||
		strings.Index(body, "a.json") > strings.Index(body, "b.json") {
		// 失败项按 part 顺序：a.json 在 b.json 之前。
		t.Fatalf("multipart 失败项应按 part 顺序: %d %s", status, body)
	}
	// multipart 无文件：请求体已被表单消费，原文为空 → 单个解析失败。
	buf.Reset()
	mw = multipart.NewWriter(&buf)
	_ = mw.WriteField("note", "x")
	_ = mw.Close()
	status, body = f.call("POST", "/api/admin/oauth/import-credential", mw.FormDataContentType(), buf.String())
	wantBody(t, status, http.StatusMultiStatus, body, `{"successes":[],"failures":[{"fileName":null,"error":"JSON 格式非法"}]}`)
}

// ---- 账号列表 / 启停 / 删除 ----

func TestAdminListToggleDelete(t *testing.T) {
	f := newAdminFixture(t)
	acct := provisionA(t, f)
	status, body := f.call("GET", "/api/admin/oauth/accounts", "", "")
	if status != 200 || !strings.HasPrefix(body, `[{"id":"`) || f.count("CodexAccounts", "") != 1 {
		t.Fatalf("list status=%d body=%s", status, body)
	}
	if !strings.Contains(body, `"quotaCoolingUntil":null,"autoDisableThreshold":null,"windows":null,"fiveHourUsedPercent":null`) {
		t.Fatalf("列表项字段形态错误: %s", body)
	}
	// 禁用：账号与站点同步禁用，ManuallyDisabled=1。
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/toggle", "", "")
	if status != 200 || decodeBody(t, body)["isEnabled"] != false || !f.account(acct.Id).ManuallyDisabled ||
		f.count("Sites", "IsEnabled=0 AND Id=?", acct.LinkedSiteId) != 1 {
		t.Fatalf("toggle off: %d %s manually=%v", status, body, f.account(acct.Id).ManuallyDisabled)
	}
	// 再切回启用（Guid 不区分大小写）。
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+strings.ToUpper(acct.Id)+"/toggle", "", "")
	if status != 200 || decodeBody(t, body)["isEnabled"] != true || f.count("Sites", "IsEnabled=1 AND Id=?", acct.LinkedSiteId) != 1 {
		t.Fatalf("toggle on: %d %s", status, body)
	}
	// 删除：级联。
	status, body = f.call("DELETE", "/api/admin/oauth/accounts/"+acct.Id, "", "")
	wantBody(t, status, http.StatusOK, body, `{"message":"已删除"}`)
	if f.count("CodexAccounts", "") != 0 || f.count("Sites", "Id=?", acct.LinkedSiteId) != 0 {
		t.Fatal("删除应级联站点")
	}
	status, body = f.call("DELETE", "/api/admin/oauth/accounts/"+acct.Id, "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"message":"账号不存在"}`)
	// 开关缓存失效被调用。
	if f.cache.routeTargets.Load() == 0 || f.cache.codexAccounts.Load() == 0 {
		t.Fatal("配置变更后应失效缓存")
	}
}

func TestAdminUpdateAndRefreshToken(t *testing.T) {
	f := newAdminFixture(t)
	acct := provisionA(t, f)
	status, body := f.call("PUT", "/api/admin/oauth/accounts/"+acct.Id, "application/json", `{"displayName":"Renamed"}`)
	if status != 200 || decodeBody(t, body)["displayName"] != "Renamed" || f.account(acct.Id).DisplayName != "Renamed" {
		t.Fatalf("update status=%d body=%s", status, body)
	}
	// 附带 refresh_token：更新凭证并立即刷新（本端点刷新失败也是 200 + 提示）。
	f.ts.status, f.ts.body = http.StatusBadRequest, `{"error":"invalid_grant"}`
	status, body = f.call("PUT", "/api/admin/oauth/accounts/"+acct.Id, "application/json", `{"refreshToken":"rt-new"}`)
	if status != 200 || !strings.HasPrefix(decodeBody(t, body)["message"].(string), "凭证已更新，但立即刷新失败：") ||
		derefPtr(f.account(acct.Id).RefreshToken) != "rt-new" {
		t.Fatalf("update+refresh 失败形态: %d %s", status, body)
	}
	f.ts.status, f.ts.body = http.StatusOK, `{"access_token":"at-fresh","refresh_token":"rt-rot","expires_in":3600}`
	status, body = f.call("PUT", "/api/admin/oauth/accounts/"+acct.Id, "application/json", `{"refreshToken":"rt-new-2"}`)
	if status != 200 || decodeBody(t, body)["message"] != nil || derefPtr(f.account(acct.Id).AccessToken) != "at-fresh" ||
		derefPtr(f.account(acct.Id).RefreshToken) != "rt-rot" {
		t.Fatalf("update+refresh status=%d body=%s", status, body)
	}
	// refresh-token 端点。
	f.ts.body = `{"access_token":"","expires_in":3600}`
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/refresh-token", "", "")
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"上游未返回有效 access_token，登录状态尚未恢复"}`)
	f.ts.status = http.StatusBadRequest
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/refresh-token", "", "")
	if status != 400 || !strings.HasPrefix(body, `{"message":"刷新失败：`) {
		t.Fatalf("refresh-token 失败形态: %d %s", status, body)
	}
	f.ts.status, f.ts.body = http.StatusOK, `{"access_token":"at-fresh-2","expires_in":3600}`
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/refresh-token", "", "")
	if status != 200 || derefPtr(f.account(acct.Id).AccessToken) != "at-fresh-2" {
		t.Fatalf("refresh-token status=%d body=%s", status, body)
	}
	// 无 refresh_token 的账号。
	siteID := f.seedLegacySite("legacy", "k", "Responses")
	legacyID := f.seedLegacyAccount(siteID, "Legacy", sp("l@example.com"), nil, nil, "at", "", false)
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+legacyID+"/refresh-token", "", "")
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"账号无 refresh_token"}`)
	// 不存在。
	status, body = f.call("POST", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/refresh-token", "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"message":"账号不存在"}`)
}

// ---- 模型 ----

func TestAdminFetchModelsAndImport(t *testing.T) {
	f := newAdminFixture(t)
	acct := provisionA(t, f)
	models := newJSONServer(t, http.StatusOK, `{"models":[{"slug":"gpt-a","display_name":"A"},{"slug":"gpt-b","display_name":"B"}]}`, nil)
	f.fetcher.Endpoint = models.URL
	status, body := f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/fetch-models", "", "")
	if status != 200 {
		t.Fatalf("fetch-models status=%d body=%s", status, body)
	}
	got := decodeBody(t, body)
	if got["catalogRefreshed"] != false || got["catalogChanged"] != false || got["catalogNote"] != "公共模型目录使用缓存；本次仅拉取账号模型" {
		t.Fatalf("fetch-models 形态: %s", body)
	}
	items := got["models"].([]any)
	if len(items) != 2 || items[0].(map[string]any)["remoteModelName"] != "gpt-a" || items[0].(map[string]any)["existingMappingId"] != nil {
		t.Fatalf("models: %s", body)
	}
	// 导入选中模型。
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/import-selected-models", "application/json",
		`{"selections":[{"remoteModelName":"gpt-a","displayName":"A Custom","selected":true},{"remoteModelName":"gpt-x","selected":false}]}`)
	wantBody(t, status, http.StatusOK, body, `{"importedCount":1}`)
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/fetch-models", "", "")
	// existingDisplayName 取模型库 ModelName（非 DisplayName）：模型名仍等于 slug 时为 null（对齐 .NET）。
	if !strings.Contains(body, `"existingMappingId":"`) || !strings.Contains(body, `"existingDisplayName":null`) {
		t.Fatalf("导入后应识别已有映射: %s", body)
	}
	// 未勾选 / null 元素。
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/import-selected-models", "application/json", `{"selections":[{"remoteModelName":"gpt-a","selected":false}]}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"请至少选择一个模型"}`)
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/import-selected-models", "application/json", `{"selections":[null]}`)
	wantBody(t, status, http.StatusInternalServerError, body, `{"message":"服务器内部异常"}`)
	// 上游失败 → 200 + success=false。
	broken := newJSONServer(t, http.StatusInternalServerError, `oops`, nil)
	f.fetcher.Endpoint = broken.URL
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/fetch-models", "", "")
	if status != 200 || decodeBody(t, body)["success"] != false {
		t.Fatalf("上游失败应为 200 success=false: %d %s", status, body)
	}
	// 无 access_token。
	f.exec("UPDATE CodexAccounts SET AccessToken='' WHERE Id=?", acct.Id)
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/fetch-models", "", "")
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"账号无 access_token"}`)
	// 批量应用：仅源账号；模型名 / 显示名去空白后落库。
	status, body = f.call("POST", "/api/admin/oauth/accounts/batch-apply-models", "application/json",
		`{"sourceAccountId":"`+strings.ToUpper(acct.Id)+`","selections":[{"remoteModelName":" gpt-c ","displayName":" C ","selected":true}]}`)
	if status != 200 || !strings.Contains(body, `"succeeded":1,"failed":0`) || !strings.Contains(body, `"ok":true,"error":null,"importedCount":1`) {
		t.Fatalf("batch-apply: %d %s", status, body)
	}
	var remoteName, displayName string
	if err := f.reader.QueryRow("SELECT m.RemoteModelName, i.DisplayName FROM SiteModelMappings m JOIN ModelLibraryItems i ON i.Id = m.ModelLibraryItemId WHERE m.SiteId=? AND m.RemoteModelName=?",
		acct.LinkedSiteId, "gpt-c").Scan(&remoteName, &displayName); err != nil || displayName != "C" {
		t.Fatalf("批量应用应按去空白后的远端名 / 显示名落库: %q %q %v", remoteName, displayName, err)
	}
	status, body = f.call("POST", "/api/admin/oauth/accounts/batch-apply-models", "application/json", `{"selections":[{"remoteModelName":"  ","selected":true}]}`)
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"请至少选择一个模型"}`)
}

// ---- 重置额度 / 导出 / 额度 ----

func TestAdminResetCreditsAndExport(t *testing.T) {
	f := newAdminFixture(t)
	acct := provisionA(t, f)
	f.reset.QueryEndpoint = newJSONServer(t, http.StatusOK, `{"available_count":1,"credits":[{"id":"c1","status":"available","reset_type":"codex_rate_limits","granted_at":1764547200,"expires_at":1767139200}]}`, nil).URL
	status, body := f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/reset-credits", "", "")
	if status != 200 || !strings.HasPrefix(body, `{"availableCount":1,"credits":[{"id":"c1","status":"available","grantedAt":"`) ||
		!strings.Contains(body, `"success":true,"error":null,"rawJson":"`) {
		t.Fatalf("reset-credits: %d %s", status, body)
	}
	consume := newJSONServer(t, http.StatusInternalServerError, `nope`, nil)
	f.reset.ConsumeEndpoint = consume.URL
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/consume-reset-credit", "", "")
	if status != 400 || !strings.HasPrefix(body, `{"message":"HTTP 500`) {
		t.Fatalf("consume 失败形态: %d %s", status, body)
	}
	f.reset.ConsumeEndpoint = newJSONServer(t, http.StatusOK, `{"ok":true}`, nil).URL
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/consume-reset-credit", "", "")
	wantBody(t, status, http.StatusOK, body, `{"message":"手动重置额度成功"}`)

	// 导出：snake_case，时间用 "o" 格式（固定 7 位小数）。
	status, body = f.call("POST", "/api/admin/oauth/accounts/export-credentials", "application/json", `{"accountIds":["`+strings.ToUpper(acct.Id)+`"]}`)
	if status != 200 || !strings.HasPrefix(body, `{"credentials":[{"account_id":"ws-a","email":"a@example.com","display_name":"`) {
		t.Fatalf("export: %d %s", status, body)
	}
	cred := decodeBody(t, body)["credentials"].([]any)[0].(map[string]any)
	if exp, _ := cred["token_expires_at"].(string); !oPattern.MatchString(exp) {
		t.Fatalf("token_expires_at 应为 o 格式: %q", exp)
	}
	if created, _ := cred["created_at"].(string); !oPattern.MatchString(created) || cred["access_token"] != "at-a" {
		t.Fatalf("created_at / access_token: %v %v", created, cred["access_token"])
	}
	status, body = f.call("POST", "/api/admin/oauth/accounts/export-credentials", "application/json", `{"accountIds":["0f8fad5b-d9cb-469f-a165-70867728950e"]}`)
	wantBody(t, status, http.StatusNotFound, body, `{"message":"未找到匹配的账号"}`)
}

func TestAdminQuotaEndpoints(t *testing.T) {
	f := newAdminFixture(t)
	acct := provisionA(t, f)
	// refresh-quota：CodexQuotaInfo 形态。
	status, body := f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/refresh-quota", "", "")
	if status != 200 || !strings.HasPrefix(body, `{"success":true,"upstreamUnauthorized":false,"error":null,"planType":"Pro","windows":[{"id":"five-hour"`) ||
		!strings.Contains(body, `"fiveHourUsedPercent":42.5,"weeklyUsedPercent":10,"rawJson":"`) ||
		!strings.HasSuffix(body, `,"checkedAt":"2026-12-01T08:00:00+00:00"}`) {
		t.Fatalf("refresh-quota: %d %s", status, body)
	}
	status, body = f.call("POST", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/refresh-quota", "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"message":"账号不存在"}`)
	// 列表里出现已缓存的窗口。
	status, body = f.call("GET", "/api/admin/oauth/accounts", "", "")
	if !strings.Contains(body, `"windows":[{"id":"five-hour","label":"5 小时限额","usedPercent":42.5`) || !strings.Contains(body, `"fiveHourUsedPercent":42.5,"weeklyUsedPercent":10`) {
		t.Fatalf("列表应带缓存窗口: %s", body)
	}
	// reset-quota。
	status, body = f.call("POST", "/api/admin/oauth/accounts/00000000-0000-0000-0000-000000000000/reset-quota", "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"message":"账号不存在"}`)
	f.ts.body = `{"access_token":"at-refreshed","expires_in":3600}`
	status, body = f.call("POST", "/api/admin/oauth/accounts/"+acct.Id+"/reset-quota", "", "")
	wantBody(t, status, http.StatusOK, body, `{"message":"已重置","completed":true}`)
	if derefPtr(f.account(acct.Id).AccessToken) != "at-refreshed" || f.account(acct.Id).IsQuotaCooling {
		t.Fatal("reset-quota 应刷新凭证并清冷却")
	}
	// quota-periods / quota-usage。
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/quota-periods", "", "")
	wantBody(t, status, http.StatusOK, body, "[]")
	// SuccessCount 总是赋值（0）；UnpricedCount 仅在定价可用时有值。
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/quota-usage?start=2026-11-01&end=2026-11-30", "", "")
	wantBody(t, status, http.StatusOK, body, `{"inputTokens":0,"cachedTokens":0,"outputTokens":0,"totalTokens":0,"requestCount":0,"successCount":0,"unknownCount":0,"estimatedCostUsd":null,"unpricedCount":null,"models":[]}`)
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/quota-usage?start=2025-01-01&end=2026-12-01", "", "")
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"请选择不超过 366 天的有效时间范围"}`)
	f.clock = f.clock.Add(-48 * time.Hour)
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+acct.Id+"/quota-usage?start=2026-11-30&end=2026-12-02", "", "")
	wantBody(t, status, http.StatusBadRequest, body, `{"message":"开始时间须早于当前时间"}`)
	// N 格式 Guid 同样命中 {id:guid} 路由。
	status, body = f.call("GET", "/api/admin/oauth/accounts/"+strings.ReplaceAll(acct.Id, "-", "")+"/quota-periods", "", "")
	wantBody(t, status, http.StatusOK, body, "[]")
}

func TestAdminInspectionToggle(t *testing.T) {
	f := newAdminFixture(t)
	status, body := f.call("GET", "/api/admin/oauth/inspection/status", "", "")
	wantBody(t, status, http.StatusNotFound, body, `{"message":"账号额度巡检未启用"}`)
	f.insp.Store(true)
	status, body = f.call("GET", "/api/admin/oauth/inspection/status", "", "")
	wantBody(t, status, http.StatusNotImplemented, body, `{"message":"账号额度巡检尚未实现（Phase 7）"}`)
}
