package kimi

// 1:1 搬运 .NET KimiModelNormalizationTests（7）/ KimiOAuthBasicsTests（2）/ KimiQuotaParserTests（4），
// 外加 OAuth 客户端与模型拉取器的桩服务器用例。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ---- KimiModelNormalizationTests ----

func TestNormalizeUpstreamModelStripsKimiPrefix(t *testing.T) {
	for _, c := range [][2]string{
		{"kimi-k2.5", "k2.5"}, {"kimi-k2", "k2"}, {"kimi-k2-thinking", "k2-thinking"},
		{"kimi-k3", "k3"}, {"kimi-k3-256k", "k3-256k"}, {"KIMI-K2.6", "k2.6"},
	} {
		if got := NormalizeUpstreamModel(c[0]); got != c[1] {
			t.Fatalf("%q → %q want %q", c[0], got, c[1])
		}
	}
}

func TestNormalizeUpstreamModelRemapsK27CodeAliases(t *testing.T) {
	for _, c := range [][2]string{
		{"kimi-k2.7-code", "kimi-for-coding"}, {"k2.7-code", "kimi-for-coding"},
		{"kimi-for-coding", "kimi-for-coding"}, {"kimi-k2.7-code-highspeed", "kimi-for-coding-highspeed"},
		{"k2.7-code-highspeed", "kimi-for-coding-highspeed"}, {"for-coding-highspeed", "kimi-for-coding-highspeed"},
	} {
		if got := NormalizeUpstreamModel(c[0]); got != c[1] {
			t.Fatalf("%q → %q want %q", c[0], got, c[1])
		}
	}
}

func TestNormalizeUpstreamModelStripsContextSuffix(t *testing.T) {
	if got := NormalizeUpstreamModel("kimi-k3[1m]"); got != "k3" {
		t.Fatalf("got %q", got)
	}
	if got := NormalizeUpstreamModel("k2.5[1m]"); got != "k2.5" {
		t.Fatalf("got %q", got)
	}
}

func TestNormalizeUpstreamModelIsIdempotentForCanonicalIDs(t *testing.T) {
	for _, canonical := range []string{"k2.5", "kimi-for-coding", "k3"} {
		if once := NormalizeUpstreamModel(canonical); once != canonical {
			t.Fatalf("%q → %q", canonical, once)
		}
		if twice := NormalizeUpstreamModel(NormalizeUpstreamModel(canonical)); twice != canonical {
			t.Fatalf("幂等: %q", twice)
		}
	}
}

func TestNormalizeUpstreamModelHandlesEmptyInput(t *testing.T) {
	for _, input := range []string{"", "   "} {
		if got := NormalizeUpstreamModel(input); got != "" {
			t.Fatalf("%q → %q", input, got)
		}
	}
}

func TestPublicModelNameFromUpstreamMapsKnownUpstreamIDs(t *testing.T) {
	for _, c := range [][2]string{
		{"k2.5", "kimi-k2.5"}, {"k2", "kimi-k2"}, {"k2-thinking", "kimi-k2-thinking"}, {"k2.6", "kimi-k2.6"},
		{"kimi-for-coding", "kimi-k2.7-code"}, {"kimi-for-coding-highspeed", "kimi-k2.7-code-highspeed"},
		{"k3", "kimi-k3"}, {"k3-256k", "kimi-k3-256k"},
	} {
		if got := PublicModelNameFromUpstream(c[0]); got != c[1] {
			t.Fatalf("%q → %q want %q", c[0], got, c[1])
		}
	}
}

func TestPublicModelNameFromUpstreamKeepsUnknownIDs(t *testing.T) {
	if got := PublicModelNameFromUpstream("k4-preview"); got != "k4-preview" {
		t.Fatalf("got %q", got)
	}
	if got := PublicModelNameFromUpstream(""); got != "" {
		t.Fatalf("got %q", got)
	}
}

// ---- KimiOAuthBasicsTests ----

func TestConstantsContainCorrectEndpointsAndClientID(t *testing.T) {
	if OAuthHost != "https://auth.kimi.com" || DeviceAuthorizationEndpoint != "https://auth.kimi.com/api/oauth/device_authorization" ||
		TokenEndpoint != "https://auth.kimi.com/api/oauth/token" || ClientID != "17e5f671-d194-4dfb-9706-5516cb48c098" ||
		ManagedSource != "kimi_oauth" || ApiBaseURL != "https://api.kimi.com/coding" {
		t.Fatal("常量与 .NET 不一致")
	}
}

func TestDefaultModelsContainStandardKimiModels(t *testing.T) {
	if len(DefaultModels) == 0 {
		t.Fatal("DefaultModels 空")
	}
	contains := func(slug string) bool {
		for _, m := range DefaultModels {
			if m.Slug == slug {
				return true
			}
		}
		return false
	}
	for _, slug := range []string{"kimi-k2.5", "kimi-k3", "kimi-k2.7-code"} {
		if !contains(slug) {
			t.Fatalf("缺 %s", slug)
		}
	}
	if NormalizeUpstreamModel("kimi-k2.5") != "k2.5" || NormalizeUpstreamModel("kimi-k2.7-code") != "kimi-for-coding" {
		t.Fatal("换算错误")
	}
	// 每个公开名换算出的上游 ID 都能反查回公开名（往返一致）。
	for _, m := range DefaultModels {
		upstream := NormalizeUpstreamModel(m.Slug)
		if back := PublicModelNameFromUpstream(upstream); back != m.Slug {
			t.Fatalf("往返不一致: %s → %s → %s", m.Slug, upstream, back)
		}
	}
}

// ---- KimiQuotaParserTests ----

const sampleUsageJSON = `{
  "usage": {
    "limit": "2048",
    "used": "214",
    "remaining": "1834",
    "resetTime": "2026-01-09T15:23:13.716839300Z"
  },
  "limits": [
    {
      "window": { "duration": 300, "timeUnit": "TIME_UNIT_MINUTE" },
      "detail": {
        "limit": "200",
        "used": "139",
        "remaining": "61",
        "resetTime": "2026-01-06T13:33:02.717479433Z"
      }
    }
  ]
}`

func approx(a, b float64) bool { return a-b < 0.001 && b-a < 0.001 }

func TestParseExtractsWeeklyAndRollingWindows(t *testing.T) {
	windows := Parse(sampleUsageJSON)
	if windows == nil || len(windows) != 2 {
		t.Fatalf("windows=%+v", windows)
	}
	if windows[0].ID != "weekly" || windows[0].Label != "周额度" || !approx(windows[0].UsedPercent, 214.0/2048.0*100) || windows[0].ResetAtUtc == nil {
		t.Fatalf("weekly: %+v", windows[0])
	}
	if windows[1].ID != "window-1" || windows[1].Label != "5 小时窗口" || !approx(windows[1].UsedPercent, 139.0/200.0*100) {
		t.Fatalf("window-1: %+v", windows[1])
	}
}

func TestParseLabelsHourAndDayWindows(t *testing.T) {
	json := `{
	  "usage": { "limit": "100", "used": "1" },
	  "limits": [
	    { "window": { "duration": 1, "timeUnit": "TIME_UNIT_HOUR" }, "detail": { "limit": "10", "used": "2" } },
	    { "window": { "duration": 1, "timeUnit": "TIME_UNIT_DAY" }, "detail": { "limit": "10", "used": "0" } }
	  ]
	}`
	windows := Parse(json)
	if windows == nil || len(windows) != 3 || windows[1].Label != "1 小时窗口" || windows[2].Label != "24 小时窗口" {
		t.Fatalf("windows=%+v", windows)
	}
}

func TestParseReturnsNullForInvalidOrEmptyPayloads(t *testing.T) {
	for _, raw := range []string{"", "not json", "{}", `{"usage":{"limit":"0","used":"0"}}`} {
		if ws := Parse(raw); ws != nil {
			t.Fatalf("%q → %+v", raw, ws)
		}
	}
}

func TestParseClampsUsageOverLimit(t *testing.T) {
	windows := Parse(`{"usage":{"limit":"100","used":"180"}}`)
	if windows == nil || windows[0].UsedPercent != 100 {
		t.Fatalf("windows=%+v", windows)
	}
}

// ---- OAuth 客户端桩 ----

type kimiStub struct {
	deviceStatus  int
	deviceBody    string
	tokenHandler  func(form url.Values) (int, string)
	deviceForms   []url.Values
	tokenForms    []url.Values
	deviceHeaders []http.Header
	tokenHeaders  []http.Header
}

func newKimiStub(t *testing.T) (*kimiStub, *OAuthClient) {
	t.Helper()
	stub := &kimiStub{deviceStatus: 200, deviceBody: `{"device_code":"dc","user_code":"uc","verification_uri":"https://auth.kimi.com/device"}`,
		tokenHandler: func(url.Values) (int, string) {
			return 200, `{"access_token":"at","refresh_token":"rt","token_type":"bearer","expires_in":3600}`
		}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		form := r.PostForm
		hdr := r.Header.Clone()
		var status int
		var body string
		if strings.HasSuffix(r.URL.Path, "device_authorization") {
			stub.deviceForms = append(stub.deviceForms, form)
			stub.deviceHeaders = append(stub.deviceHeaders, hdr)
			status, body = stub.deviceStatus, stub.deviceBody
		} else {
			stub.tokenForms = append(stub.tokenForms, form)
			stub.tokenHeaders = append(stub.tokenHeaders, hdr)
			status, body = stub.tokenHandler(form)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	oldDevice, oldToken := deviceAuthURL, tokenURL
	deviceAuthURL, tokenURL = server.URL+"/device_authorization", server.URL+"/token"
	t.Cleanup(func() { deviceAuthURL, tokenURL = oldDevice, oldToken })
	return stub, NewOAuthClient(server.Client())
}

func checkMshHeaders(t *testing.T, hdr http.Header, deviceID string) {
	t.Helper()
	for key, want := range map[string]string{
		"X-Msh-Platform": "CLIProxyAPI", "X-Msh-Version": ClientVersion, "X-Msh-Device-Id": deviceID,
	} {
		if got := hdr.Get(key); got != want {
			t.Fatalf("%s = %q want %q（headers=%v）", key, got, want, hdr)
		}
	}
	if hdr.Get("X-Msh-Device-Name") == "" || hdr.Get("X-Msh-Device-Model") == "" {
		t.Fatalf("设备名 / 型号头缺失: %v", hdr)
	}
}

func TestDeviceFlowStartAndExchange(t *testing.T) {
	stub, client := newKimiStub(t)
	fixed := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	client.Now = func() time.Time { return fixed }
	resp, err := client.StartDeviceFlow(context.Background(), "  device-1  ")
	// 完整回跳缺失 → 拼 verification_uri?user_code=。
	if err != nil || resp.DeviceCode != "dc" || resp.UserCode != "uc" || resp.DeviceID != "device-1" ||
		resp.VerificationURIComplete != "https://auth.kimi.com/device?user_code=uc" || resp.ExpiresIn != 300 || resp.Interval != 5 {
		t.Fatalf("StartDeviceFlow: %+v %v", resp, err)
	}
	checkMshHeaders(t, stub.deviceHeaders[0], "device-1")
	if form := stub.deviceForms[0]; form.Get("client_id") != ClientID {
		t.Fatalf("device 表单: %v", form)
	}
	// 显式提供完整回跳时原样透出。
	stub.deviceBody = `{"device_code":"dc","user_code":"uc","verification_uri":"https://auth.kimi.com/device","verification_uri_complete":"https://auth.kimi.com/device?user_code=uc&x=1"}`
	resp, _ = client.StartDeviceFlow(context.Background(), "")
	if resp.VerificationURIComplete != "https://auth.kimi.com/device?user_code=uc&x=1" || resp.DeviceID == "" {
		t.Fatalf("完整回跳: %+v", resp)
	}
	// 交换：pending → slow_down → 成功。
	responses := []string{
		`{"error":"authorization_pending","error_description":"wait"}`,
		`{"error":"slow_down"}`,
		`{"access_token":"exchanged","refresh_token":"ert","expires_in":3600,"scope":"s1"}`,
	}
	index := 0
	stub.tokenHandler = func(url.Values) (int, string) {
		body := responses[index]
		index++
		return 400, body
	}
	result, err := client.ExchangeDeviceCode(context.Background(), "dc", "device-1")
	if err != nil || !result.IsPending || result.IsSlowDown || deref(result.Error) != "authorization_pending" || deref(result.ErrorDescription) != "wait" {
		t.Fatalf("pending: %+v %v", result, err)
	}
	result, err = client.ExchangeDeviceCode(context.Background(), "dc", "device-1")
	if err != nil || !result.IsSlowDown || result.IsPending {
		t.Fatalf("slow_down: %+v %v", result, err)
	}
	result, err = client.ExchangeDeviceCode(context.Background(), "dc", "device-1")
	if err != nil || !result.IsSuccess || result.TokenSet == nil || result.TokenSet.AccessToken != "exchanged" ||
		result.TokenSet.RefreshToken != "ert" || result.TokenSet.TokenType != "bearer" || result.TokenSet.ExpiresIn != 3600 ||
		deref(result.TokenSet.Scope) != "s1" || result.TokenSet.ExpiresAt == nil {
		t.Fatalf("success: %+v %v", result, err)
	}
	if got := result.TokenSet.ExpiresAt.Sub(fixed); got != 3600*time.Second {
		t.Fatalf("ExpiresAt = now + expires_in: %v", got)
	}
	if form := stub.tokenForms[0]; form.Get("client_id") != ClientID || form.Get("device_code") != "dc" ||
		form.Get("grant_type") != "urn:ietf:params:oauth:grant-type:device_code" {
		t.Fatalf("exchange 表单: %v", form)
	}
	checkMshHeaders(t, stub.tokenHeaders[0], "device-1")
	// 空 access_token。
	stub.tokenHandler = func(url.Values) (int, string) { return 200, `{"token_type":"bearer"}` }
	result, err = client.ExchangeDeviceCode(context.Background(), "dc", "")
	if err != nil || result.IsSuccess || deref(result.Error) != "empty_access_token" {
		t.Fatalf("empty access_token: %+v %v", result, err)
	}
	// 空 deviceCode。
	if _, err := client.ExchangeDeviceCode(context.Background(), "  ", ""); err == nil {
		t.Fatal("空 deviceCode 应报错")
	}
	// 设备授权失败 → 错误含状态码与响应体。
	stub.deviceStatus, stub.deviceBody = 503, `backend down`
	if _, err := client.StartDeviceFlow(context.Background(), ""); err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("device 失败: %v", err)
	}
}

func TestKimiRefreshToken(t *testing.T) {
	stub, client := newKimiStub(t)
	fixed := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	client.Now = func() time.Time { return fixed }
	stub.tokenHandler = func(url.Values) (int, string) { return 200, `{"access_token":"fresh","expires_in":7200}` }
	set, err := client.RefreshToken(context.Background(), "rt-1", "device-9")
	if err != nil || set.AccessToken != "fresh" || set.ExpiresAt == nil {
		t.Fatalf("refresh: %+v %v", set, err)
	}
	if form := stub.tokenForms[0]; form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "rt-1" || form.Get("client_id") != ClientID {
		t.Fatalf("refresh 表单: %v", form)
	}
	checkMshHeaders(t, stub.tokenHeaders[0], "device-9")
	// 凭据拒绝 → RefreshRefusedError。
	stub.tokenHandler = func(url.Values) (int, string) { return 400, `{"error":"invalid_grant"}` }
	_, err = client.RefreshToken(context.Background(), "rt-2", "")
	var refused *oauthcore.RefreshRefusedError
	if !errors.As(err, &refused) {
		t.Fatalf("拒绝类应 RefreshRefusedError: %v", err)
	}
	// 其余失败 → TokenEndpointError（消息含状态码与响应体，对齐 .NET）。
	stub.tokenHandler = func(url.Values) (int, string) { return 503, `oops` }
	_, err = client.RefreshToken(context.Background(), "rt-3", "")
	var plain *TokenEndpointError
	if !errors.As(err, &plain) || plain.Error() != "Kimi 刷新 Token 失败 (503)：oops" {
		t.Fatalf("其余失败应 TokenEndpointError: %v", err)
	}
	// 上游不回传 refresh_token → 保留旧值。
	stub.tokenHandler = func(url.Values) (int, string) { return 200, `{"access_token":"fresh-2","expires_in":60}` }
	set2, err := client.RefreshToken(context.Background(), "rt-keep", "")
	if err != nil || set2.RefreshToken != "rt-keep" {
		t.Fatalf("保留旧 refresh_token: %+v %v", set2, err)
	}
	// 非法 JSON。
	stub.tokenHandler = func(url.Values) (int, string) { return 200, `nope` }
	if _, err = client.RefreshToken(context.Background(), "rt-4", ""); err == nil {
		t.Fatal("非法 JSON 应报错")
	}
}

// ---- 模型拉取 ----

func TestModelFetcherFallbackAndMerge(t *testing.T) {
	// 上游 500 / 非 JSON → 默认目录兜底。
	_, client := newKimiStub(t)
	fetcher := &ModelFetcher{HTTP: client.HTTP}
	// 无 token → 默认目录（不发请求）。
	models, err := fetcher.Fetch(context.Background(), "  ", "")
	if err != nil || len(models) != len(DefaultModels) {
		t.Fatalf("默认目录: %v %d", err, len(models))
	}
	// 上游合并：k2.5 已在目录（去重）、k4-preview 追加、空 ID 跳过。
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer at" || r.Header.Get("User-Agent") != ClientUserAgent ||
			r.Header.Get("X-Msh-Platform") != "kimi_cli" {
			t.Errorf("请求头: %v", r.Header)
		}
		w.WriteHeader(500)
	}))
	t.Cleanup(server.Close)
	fetcher2 := &ModelFetcher{HTTP: server.Client(), Endpoint: server.URL + "/v1/models"}
	models, err = fetcher2.Fetch(context.Background(), "at", "device-3")
	if err != nil || len(models) != len(DefaultModels) {
		t.Fatalf("500 兜底: %v %d", err, len(models))
	}
	mergeServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`{"data":[{"id":"k2.5"},{"id":"kimi-for-coding"},{"id":"k4-preview"},{"id":"  "}]}`))
	}))
	t.Cleanup(mergeServer.Close)
	fetcher3 := &ModelFetcher{HTTP: mergeServer.Client(), Endpoint: mergeServer.URL}
	models, err = fetcher3.Fetch(context.Background(), "at", "")
	if err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, m := range models {
		slugs = append(slugs, m.Slug)
	}
	want := "kimi-k2,kimi-k2-thinking,kimi-k2.5,kimi-k2.6,kimi-k2.7-code,kimi-k2.7-code-highspeed,kimi-k3,kimi-k3-256k,k4-preview"
	if got := strings.Join(slugs, ","); got != want {
		t.Fatalf("\n got %s\nwant %s", got, want)
	}
	// kimi-for-coding 反查为 kimi-k2.7-code（已在目录，去重保留原显示名）；k4-preview 追加且展示名即 slug。
	if models[len(models)-1].Slug != "k4-preview" || models[len(models)-1].DisplayName != "k4-preview" {
		t.Fatalf("上游新模型应追加: %+v", models[len(models)-1])
	}
	// 401 → ModelAccessTokenUnauthorized。
	unauth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(401)
	}))
	defer unauth.Close()
	fetcher4 := &ModelFetcher{HTTP: unauth.Client(), Endpoint: unauth.URL + "/v1/models"}
	if _, err := fetcher4.Fetch(context.Background(), "at", ""); err == nil {
		t.Fatal("401 应报错")
	} else {
		var target oauthcore.ModelAccessTokenUnauthorized
		if !errors.As(err, &target) {
			t.Fatalf("401 应为 ModelAccessTokenUnauthorized: %v", err)
		}
	}
}
