package google

// 协议层测试：1:1 搬运 .NET GoogleQuotaMatchingTests（解析 5 组）与 AntigravityDesktopHeaderTests
// 中与 OAuth 探测 / 模型拉取相关的部分（转发 / 流式部分归代理转发保真轮），外加 OAuth 客户端的桩服务器用例。

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ---- 桩 ----

// recordingTransport 记录请求头并按配置回放（可 gzip）。
type recordingTransport struct {
	mu               sync.Mutex
	last             http.Header
	lastBody         string
	lastPath         string
	calls            int
	gzip             bool
	status           int
	body             string
	unauthorizedOnce bool
	handler          func(r *http.Request) (int, string)
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	// 先在锁外执行 handler（handler 里可以读快照）与请求体，再上锁记录。
	body := []byte(rt.body)
	status := rt.status
	if status == 0 {
		status, body = http.StatusOK, []byte(`{}`)
	}
	if rt.handler != nil {
		var text string
		status, text = rt.handler(r)
		body = []byte(text)
	}
	var raw []byte
	if r.Body != nil {
		raw, _ = io.ReadAll(r.Body)
	}
	rt.mu.Lock()
	rt.calls++
	call := rt.calls
	clone := r.Header.Clone()
	if r.ContentLength >= 0 && len(clone["Content-Length"]) == 0 && r.ContentLength > 0 {
		clone.Set("Content-Length", fmt.Sprint(r.ContentLength))
	}
	rt.last, rt.lastBody, rt.lastPath = clone, string(raw), r.URL.Path
	rt.mu.Unlock()
	if rt.unauthorizedOnce && call == 1 {
		return &http.Response{StatusCode: http.StatusUnauthorized, Header: http.Header{}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
	}
	var content io.Reader = bytes.NewReader(body)
	hdr := http.Header{}
	hdr.Set("Content-Type", "application/json")
	if rt.gzip {
		var buf bytes.Buffer
		zw := gzip.NewWriter(&buf)
		_, _ = zw.Write(body)
		_ = zw.Close()
		content = &buf
		hdr.Set("Content-Encoding", "gzip")
	}
	return &http.Response{StatusCode: status, Header: hdr, Body: io.NopCloser(content), Request: r, ContentLength: -1}, nil
}

func (rt *recordingTransport) snapshot() (http.Header, string, int) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.last.Clone(), rt.lastPath, rt.calls
}

// mutableCatalog 对齐 MutableDesktopCatalog。
type mutableCatalog struct {
	profile *headerprofile.Profile
}

func newMutableCatalog(t *testing.T, headers map[string]string) *mutableCatalog {
	t.Helper()
	raw, _ := json.Marshal(headers)
	return &mutableCatalog{profile: &headerprofile.Profile{Key: ProfileKey, IsEnabled: true, HeadersJson: strPtr(string(raw))}}
}

func (c *mutableCatalog) SetHeaders(headers map[string]string) {
	raw, _ := json.Marshal(headers)
	c.profile.HeadersJson = strPtr(string(raw))
}

func (c *mutableCatalog) GetByKey(key string) (*headerprofile.Profile, error) { return c.profile, nil }

// withGoogleEndpoints 用桩 Transport 回放（端点保持生产常量；请求不会真正发出）。
func withGoogleEndpoints(t *testing.T, rt http.RoundTripper) (*OAuthClient, *ModelFetcher) {
	t.Helper()
	client := &http.Client{Transport: rt}
	oauth := NewOAuthClient(client, nil)
	oauth.Sleep = func(time.Duration) error { return nil }
	oauth.OnboardPollDelay = 0
	return oauth, &ModelFetcher{HTTP: client}
}

// guidPattern D 格式 Guid。
var guidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// ---- 额度解析（GoogleQuotaMatchingTests） ----

func approx(a, b float64) bool { return a-b < 0.01 && b-a < 0.01 }

func findWindow(ws []Window, id string) *Window {
	for i := range ws {
		if ws[i].Id == id {
			return &ws[i]
		}
	}
	return nil
}

func TestParseAggregatesModelsIntoTwoBuckets(t *testing.T) {
	raw := `{"models":{
		"gemini-3.7-flash-high":{"quotaInfo":{"remainingFraction":0.4}},
		"gemini-3.7-flash-tiered":{"quotaInfo":{"remainingFraction":0.4}},
		"claude-sonnet-4-6":{"quotaInfo":{"remainingFraction":0.9}},
		"gpt-oss-120b":{"quotaInfo":{"remainingFraction":0.9}},
		"some-other-model":{"quotaInfo":{"remainingFraction":0.0}}}}`
	windows := Parse(raw)
	if windows == nil || len(windows) != 2 {
		t.Fatalf("windows=%+v", windows)
	}
	if gemini := findWindow(windows, GeminiBucketId); gemini == nil || !approx(gemini.UsedPercent, 60) {
		t.Fatalf("Gemini 桶应按成员换算已用百分比: %+v", gemini)
	}
	if claude := findWindow(windows, ClaudeGptOssBucketId); claude == nil || !approx(claude.UsedPercent, 10) {
		t.Fatalf("Claude/GPT-OSS 桶聚合 claude 与 gpt-oss 前缀: %+v", claude)
	}
	if windows[0].Id != ClaudeGptOssBucketId || windows[1].Id != GeminiBucketId {
		t.Fatalf("窗口顺序: %+v", windows)
	}
}

func TestParseTakesMaxUsedPercentWithinBucket(t *testing.T) {
	windows := Parse(`{"models":{"gemini-3.7-flash":{"quotaInfo":{"remainingFraction":0.9}},"gemini-3.1-pro":{"quotaInfo":{"remainingFraction":0.1}}}}`)
	if len(windows) != 1 || !IsGeminiBucket(windows[0].Id) || !approx(windows[0].UsedPercent, 90) {
		t.Fatalf("桶内取最大已用（最保守）: %+v", windows)
	}
}

func TestParseTakesResetTimeFromBucketMembers(t *testing.T) {
	windows := Parse(`{"models":{
		"gemini-3.7-flash":{"quotaInfo":{"remainingFraction":0.5}},
		"gemini-3.1-pro":{"quotaInfo":{"remainingFraction":0.5,"resetTime":"2099-01-01T00:00:00Z"}}}}`)
	if len(windows) != 1 || windows[0].ResetAtUtc == nil || windows[0].ResetAtUtc.Year() != 2099 || windows[0].ResetLabel == "" {
		t.Fatalf("桶内任一成员带重置时间即透出: %+v", windows)
	}
	if !strings.HasSuffix(windows[0].ResetLabel, "后重置") {
		t.Fatalf("重置文案: %q", windows[0].ResetLabel)
	}
}

func TestParseIgnoresModelsWithoutRemainingFraction(t *testing.T) {
	if ws := Parse(`{"models":{"gemini-3.7-flash":{"quotaInfo":{}},"claude-sonnet-4-6":{"enabled":true}}}`); ws != nil {
		t.Fatalf("无有效 remainingFraction 不默认 100%%: %+v", ws)
	}
}

func TestParseIgnoresUnclassifiedModels(t *testing.T) {
	if ws := Parse(`{"models":{"some-other-model":{"quotaInfo":{"remainingFraction":0.0}},"another-one":{"quotaInfo":{"remainingFraction":0.5}}}}`); ws != nil {
		t.Fatalf("非 claude/gpt-oss/gemini 前缀的额度数据是噪声: %+v", ws)
	}
}

func TestParseExhaustedModelWithResetTimeIsHundredPercent(t *testing.T) {
	// Proto3 省略 0 值：带 resetTime 但缺 remainingFraction = 剩余 0。
	windows := Parse(`{"models":{"gemini-3.7-flash":{"quotaInfo":{"resetTime":"2099-01-01T00:00:00Z"}}}}`)
	if len(windows) != 1 || !approx(windows[0].UsedPercent, 100) {
		t.Fatalf("应按耗尽处理: %+v", windows)
	}
}

func TestParseSummaryBuckets(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	raw := `{"models":{"gemini-x":{"quotaInfo":{"remainingFraction":0.1}},"claude-x":{"quotaInfo":{"remainingFraction":0.5}}},
		"quotaSummary":{"groups":[
			{"displayName":"Gemini","buckets":[
				{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.25,"resetTime":"2026-12-01T03:00:00Z"},
				{"bucketId":"gemini-weekly","window":"7d","remainingFraction":0.5,"resetTime":"2026-12-05T00:00:00Z"}]},
			{"displayName":"Claude 3p","buckets":[{"bucketId":"claude-3p","remainingFraction":0.8}]},
			{"displayName":"Disabled","buckets":[{"bucketId":"x","disabled":true,"remainingFraction":0.1}]}]}}`
	windows := ParseAt(raw, now)
	if len(windows) != 3 {
		t.Fatalf("摘要优先于模型聚合: %+v", windows)
	}
	claude, five, weekly := windows[0], windows[1], windows[2]
	// Claude 桶：模型成员存在时优先于摘要的第三方最大值（对齐 .NET claudeMembers.Count > 0 分支）。
	if claude.Id != ClaudeGptOssBucketId || !approx(claude.UsedPercent, 50) || !approx(five.UsedPercent, 75) || !approx(weekly.UsedPercent, 50) ||
		five.Id != GeminiFiveHourBucketId || weekly.Id != GeminiWeeklyBucketId || five.LimitWindowSeconds == nil || *five.LimitWindowSeconds != FiveHourWindowSeconds ||
		*weekly.LimitWindowSeconds != WeeklyWindowSeconds {
		t.Fatalf("摘要窗口: %+v", windows)
	}
	if five.ResetLabel != oauthcore.FormatResetLabel(five.ResetAtUtc.Sub(now)) {
		t.Fatalf("重置文案 %q", five.ResetLabel)
	}
	// 顶层 groups（无 quotaSummary 包裹）也可解析；未归类窗口按剩余时间 >12h 归周、否则归 5h，取最大已用。
	raw2 := `{"groups":[{"displayName":"Gemini","buckets":[
		{"bucketId":"g-a","remainingFraction":0.6,"resetTime":"2026-12-01T04:00:00Z"},
		{"bucketId":"g-b","remainingFraction":0.3,"resetTime":"2026-12-03T04:00:00Z"},
		{"bucketId":"g-c","remainingFraction":0.1,"resetTime":"2026-12-01T10:00:00Z"}]}]}`
	w2 := ParseAt(raw2, now)
	// 5h：g-c（剩 10h，已用 90）> g-a（剩 4h，已用 40）；周：g-b（剩 >12h，已用 70）。
	if len(w2) != 2 || w2[0].Id != GeminiFiveHourBucketId || !approx(w2[0].UsedPercent, 90) || w2[1].Id != GeminiWeeklyBucketId || !approx(w2[1].UsedPercent, 70) {
		t.Fatalf("按剩余时间归类: %+v", w2)
	}
	// Argon/Neon 为回退源：主 Gemini 组存在时不参与。
	raw3 := `{"groups":[{"displayName":"Gemini","buckets":[{"bucketId":"gemini-5h","remainingFraction":0.9}]},
		{"displayName":"Argon","buckets":[{"bucketId":"argon-5h","remainingFraction":0.1}]}]}`
	w3 := ParseAt(raw3, now)
	if len(w3) != 1 || !approx(w3[0].UsedPercent, 10) {
		t.Fatalf("主源优先: %+v", w3)
	}
	if Parse("not json") != nil || Parse("[]") != nil || Parse("") != nil {
		t.Fatal("非法 / 非对象 / 空输入应为 nil")
	}
}

func TestMergeQuotaPayloads(t *testing.T) {
	models := `{"models": {"gemini-x": {}}}`
	merged := MergeQuotaPayloads(models, `{"groups": [], "other": 1}`)
	if merged != `{"models":{"gemini-x":{}},"quotaSummary":{"groups":[],"other":1}}` {
		t.Fatalf("合并快照: %s", merged)
	}
	// 已有 quotaSummary 原地替换；数字原文与属性顺序保留；字符串按 STJ 默认编码器转义。
	models2 := `{"a": 1.50, "quotaSummary": {"old": true}, "b": "<x>"}`
	if got := MergeQuotaPayloads(models2, `{"groups":[{"displayName":"Gemini & Co"}]}`); got != `{"a":1.50,"quotaSummary":{"groups":[{"displayName":"Gemini \u0026 Co"}]},"b":"\u003Cx\u003E"}` {
		t.Fatalf("原地替换: %s", got)
	}
	for _, bad := range []string{`{}`, `{"groups": {}}`, `not json`, `[]`} {
		if got := MergeQuotaPayloads(models, bad); got != models {
			t.Fatalf("摘要不合法应原样保留: %s", got)
		}
	}
	if MergeQuotaPayloads("", `{"groups":[]}`) != "" || MergeQuotaPayloads(models, "") != models {
		t.Fatal("空输入原样返回")
	}
}

// ---- 客户端特征头（AntigravityDesktopHeaderTests：models / profile 及其 gzip 变体） ----

func assertCaptured(t *testing.T, hdr http.Header, userAgent string) {
	t.Helper()
	if hdr.Get("User-Agent") != userAgent || hdr.Get("Authorization") != "Bearer live-account-token" ||
		hdr.Get("Accept-Encoding") != "gzip" || hdr.Get("Content-Type") != "application/json" {
		t.Fatalf("请求头不符: %v", hdr)
	}
	for _, key := range []string{"RequestId", "RequestType", "X-Goog-Api-Client", "Transfer-Encoding"} {
		if _, ok := hdr[http.CanonicalHeaderKey(key)]; ok {
			t.Fatalf("不应携带 %s: %v", key, hdr)
		}
	}
}

func TestHeadersModelsAndProfileReadLiveProfile(t *testing.T) {
	for _, operation := range []string{"models", "profile", "gzip-models", "gzip-profile"} {
		rt := &recordingTransport{gzip: strings.HasPrefix(operation, "gzip-"), handler: func(r *http.Request) (int, string) {
			if strings.Contains(r.URL.Path, "loadCodeAssist") {
				return 200, `{"currentTier":{"id":"pro"},"cloudaicompanionProject":"aicode-consumers"}`
			}
			return 200, `{"models":{"gemini-test":{}}}`
		}}
		catalog := newMutableCatalog(t, cliDefaults())
		client := &http.Client{Transport: rt}
		oauth := NewOAuthClient(client, catalog)
		oauth.Sleep = func(time.Duration) error { return nil }
		models := &ModelFetcher{HTTP: client, Profiles: catalog}
		send := func(op string) error {
			switch op {
			case "models":
				list, err := models.Fetch(context.Background(), KindAntigravity, "live-account-token")
				if err != nil {
					return err
				}
				if len(list) != 1 || list[0].Slug != "gemini-test" {
					t.Fatalf("models: %+v", list)
				}
				return nil
			default:
				profile := oauth.LoadCodeAssistProfile(context.Background(), KindAntigravity, "live-account-token")
				if profile.ProjectID == nil || *profile.ProjectID != "aicode-consumers" || profile.Tier == nil || *profile.Tier != "pro" {
					t.Fatalf("profile: %+v", profile)
				}
				return nil
			}
		}
		op := strings.ReplaceAll(operation, "gzip-", "")
		if err := send(op); err != nil {
			t.Fatal(err)
		}
		hdr, _, _ := rt.snapshot()
		assertCaptured(t, hdr, AntigravityUserAgent)
		// 模板档案实时覆盖：UA 大小写不敏感、占位符求值。
		catalog.SetHeaders(map[string]string{"user-agent": "antigravity/cli/1.5.15 (custom override)", "Accept-Encoding": "gzip", "X-Test-Live": "${guid}"})
		if err := send(op); err != nil {
			t.Fatal(err)
		}
		hdr, _, _ = rt.snapshot()
		assertCaptured(t, hdr, "antigravity/cli/1.5.15 (custom override)")
		if !guidPattern.MatchString(hdr.Get("X-Test-Live")) {
			t.Fatalf("占位符应求值为 Guid: %q", hdr.Get("X-Test-Live"))
		}
		// 仅 UA 的档案：无 X-Test-Live、无 Accept-Encoding，Content-Type 回落默认。
		catalog.SetHeaders(map[string]string{"User-Agent": "antigravity/cli/1.5.17"})
		if err := send(op); err != nil {
			t.Fatal(err)
		}
		hdr, _, _ = rt.snapshot()
		if hdr.Get("User-Agent") != "antigravity/cli/1.5.17" || hdr.Get("X-Test-Live") != "" || hdr.Get("Accept-Encoding") != "" ||
			hdr.Get("Content-Type") != "application/json" || hdr.Get("Authorization") != "Bearer live-account-token" {
			t.Fatalf("档案热更新后请求头: %v", hdr)
		}
	}
}

func TestHeadersMissingDisabledOrInvalidProfileFallsBack(t *testing.T) {
	for _, c := range []struct {
		json    *string
		enabled bool
	}{
		{nil, true}, {strPtr("invalid json"), true}, {strPtr("{}"), false},
	} {
		catalog := newMutableCatalog(t, cliDefaults())
		catalog.profile.HeadersJson, catalog.profile.IsEnabled = c.json, c.enabled
		headers, err := (&DesktopHeaders{Profiles: catalog}).Resolve(context.Background())
		if err != nil || headers["User-Agent"] != AntigravityUserAgent {
			t.Fatalf("%v: %v %v", c.json, err, headers)
		}
	}
}

func TestHeadersProfileCannotOverrideCredentialsOrFraming(t *testing.T) {
	catalog := newMutableCatalog(t, map[string]string{
		"Authorization": "Bearer reusable-secret", "Cookie": "secret", "Host": "wrong.invalid",
		"Transfer-Encoding": "chunked", "Content-Length": "999", "Content-Type": "invalid type",
	})
	req, _ := http.NewRequest(http.MethodPost, "https://example.invalid", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer account-specific")
	if err := (&DesktopHeaders{Profiles: catalog}).Apply(req); err != nil {
		t.Fatal(err)
	}
	if req.Header.Get("Authorization") != "Bearer account-specific" || req.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("凭证与内容类型: %v", req.Header)
	}
	for _, name := range []string{"Cookie", "Host", "Transfer-Encoding", "Content-Length"} {
		if _, ok := req.Header[http.CanonicalHeaderKey(name)]; ok {
			t.Fatalf("模板不得覆盖 %s: %v", name, req.Header)
		}
	}
}

func TestHeadersAdvertisesOnlySupportedCompression(t *testing.T) {
	for _, c := range []struct{ value, expected string }{{"", ""}, {"br, zstd", ""}, {"gzip, br", "gzip"}} {
		catalog := newMutableCatalog(t, map[string]string{"Accept-Encoding": c.value})
		req, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
		if err := (&DesktopHeaders{Profiles: catalog}).Apply(req); err != nil {
			t.Fatal(err)
		}
		if got := req.Header.Get("Accept-Encoding"); got != c.expected {
			t.Fatalf("%q → %q want %q", c.value, got, c.expected)
		}
	}
	// 控制字符拒绝。
	catalog := newMutableCatalog(t, map[string]string{"X-Bad": "a\r\nb"})
	req, _ := http.NewRequest(http.MethodGet, "https://example.invalid", nil)
	if err := (&DesktopHeaders{Profiles: catalog}).Apply(req); !errors.Is(err, errProhibitedHeader) {
		t.Fatalf("应拒绝含 CR/LF 的头: %v", err)
	}
}

// ---- OAuth 客户端 ----

func TestOAuthClientAuthorizeURLAndExchange(t *testing.T) {
	oauth := NewOAuthClient(nil, nil)
	session := oauth.CreateSession()
	if len(session.State) != 43 || session.IsExpired(oauth.now()) {
		t.Fatalf("state 应为 32 字节 base64url: %q", session.State)
	}
	if !session.IsExpired(oauth.now().Add(SessionLifetime + time.Second)) {
		t.Fatal("超过 10 分钟应过期")
	}
	urlText := oauth.BuildAuthorizeURL(KindAntigravity, session)
	want := AuthorizeURL + "?client_id=" + escapeDataString(ClientID()) + "&redirect_uri=" + escapeDataString(RedirectURI) +
		"&scope=" + escapeDataString(strings.Join(Scopes(), " ")) +
		"&response_type=code&access_type=offline&prompt=consent&include_granted_scopes=true&state=" + session.State
	if urlText != want {
		t.Fatalf("\n got %s\nwant %s", urlText, want)
	}
	if !strings.Contains(urlText, "redirect_uri=http%3A%2F%2Flocalhost%3A17891") {
		t.Fatalf("EscapeDataString 语义: %s", urlText)
	}

	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var forms []url.Values
	oauth2, _ := withGoogleEndpoints(t, &recordingTransport{handler: func(r *http.Request) (int, string) {
		_ = r.ParseForm()
		forms = append(forms, r.PostForm)
		if r.Header.Get("Accept") != "application/json" || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
			t.Errorf("token 请求头: %v", r.Header)
		}
		return 200, `{"access_token":"at-1","refresh_token":null,"expires_in":3599,"scope":"a b"}`
	}})
	set, err := oauth2.ExchangeCode(context.Background(), KindAntigravity, "the code")
	if err != nil || set.AccessToken != "at-1" || set.RefreshToken != nil || set.ExpiresIn != 3599 || *set.Scope != "a b" {
		t.Fatalf("ExchangeCode: %+v %v", set, err)
	}
	if forms[0].Get("grant_type") != "authorization_code" || forms[0].Get("client_id") != ClientID() ||
		forms[0].Get("client_secret") != ClientSecret() || forms[0].Get("redirect_uri") != RedirectURI || forms[0].Get("code") != "the code" {
		t.Fatalf("交换表单: %v", forms[0])
	}
	if got := set.ExpiresAt(now).Sub(now); got != 3599*time.Second {
		t.Fatalf("ExpiresAt = now + expires_in: %v", got)
	}
	oauth2.Sleep = nil
	set, err = oauth2.RefreshToken(context.Background(), KindAntigravity, "rt-1")
	if err != nil || set.AccessToken != "at-1" || forms[1].Get("grant_type") != "refresh_token" || forms[1].Get("refresh_token") != "rt-1" {
		t.Fatalf("RefreshToken: %+v %v %v", set, err, forms)
	}
}

func TestOAuthClientTokenErrors(t *testing.T) {
	cases := []struct {
		status  int
		body    string
		refused bool
		message string
	}{
		{400, `{"error":"invalid_grant"}`, true, "Google token endpoint returned 400 (invalid_grant)"},
		// access_denied 不在凭据拒绝码表内（invalid_grant / invalid_token / refresh_token_*）→ 普通错误。
		{403, `{"error":"access_denied"}`, false, "Google token endpoint returned 403 (access_denied)"},
		{401, `{"error":"refresh_token_expired"}`, true, "Google token endpoint returned 401 (upstream_error)"},
		{500, `{"error":"server_error"}`, false, "Google token endpoint returned 500 (upstream_error)"},
		{400, `not json`, false, "Google token endpoint returned 400 (upstream_error)"},
		{200, `{"refresh_token":"x"}`, false, "Google token endpoint response missing access_token"},
	}
	for _, c := range cases {
		oauth, _ := withGoogleEndpoints(t, &recordingTransport{status: c.status, body: c.body})
		_, err := oauth.RefreshToken(context.Background(), KindAntigravity, "rt")
		if err == nil || err.Error() != c.message {
			t.Fatalf("%d %s: %v", c.status, c.body, err)
		}
		var refused *oauthcore.RefreshRefusedError
		if errors.As(err, &refused) != c.refused {
			t.Fatalf("%d %s: refused=%v want %v", c.status, c.body, !c.refused, c.refused)
		}
	}
	// 授权码交换失败不是凭据拒绝（不产生 RefreshRefusedError）。
	oauth, _ := withGoogleEndpoints(t, &recordingTransport{status: 400, body: `{"error":"invalid_grant"}`})
	_, err := oauth.ExchangeCode(context.Background(), KindAntigravity, "code")
	var refused *oauthcore.RefreshRefusedError
	if err == nil || errors.As(err, &refused) {
		t.Fatalf("ExchangeCode 失败形态: %v", err)
	}
}

func TestOAuthClientUserInfoAndProjects(t *testing.T) {
	oauth, _ := withGoogleEndpoints(t, &recordingTransport{handler: func(r *http.Request) (int, string) {
		switch {
		case strings.Contains(r.URL.Path, "userinfo"):
			if r.Header.Get("Authorization") != "Bearer at" {
				t.Errorf("userinfo 应带 Bearer: %v", r.Header)
			}
			return 200, `{"email":"user@example.com","name":"x"}`
		case strings.Contains(r.URL.Path, "projects"):
			if r.Header.Get("User-Agent") != "antigravity-oauth/1.0" {
				t.Errorf("projects UA: %v", r.Header)
			}
			return 200, `{"projects":[{"projectId":"active","lifecycleState":"ACTIVE"},{"projectId":"deleted","lifecycleState":"DELETE_REQUESTED"},{"projectId":"legacy"}]}`
		}
		return 404, `{}`
	}})
	if email := oauth.GetUserEmail(context.Background(), "at"); email == nil || *email != "user@example.com" {
		t.Fatalf("email: %v", email)
	}
	projects := oauth.GetUserProjects(context.Background(), "at")
	if strings.Join(projects, ",") != "active,legacy" {
		t.Fatalf("projects: %v", projects)
	}
	// 失败路径。
	oauth2, _ := withGoogleEndpoints(t, &recordingTransport{status: 500})
	if oauth2.GetUserEmail(context.Background(), "at") != nil || len(oauth2.GetUserProjects(context.Background(), "at")) != 0 {
		t.Fatal("非 2xx 应分别返回 nil / 空")
	}
}

func TestOAuthClientLoadCodeAssistProfile(t *testing.T) {
	now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	// 直接命中：paidTier / currentTier / 积分（数字与字符串两种形态）。
	rt := &recordingTransport{handler: func(r *http.Request) (int, string) {
		return 200, `{"paidTier":{"id":"g1-ultra-tier","availableCredits":[{"creditAmount":"42"}]},"currentTier":{"id":"x"},"cloudaicompanionProject":"proj-1"}`
	}}
	oauth, _ := withGoogleEndpoints(t, rt)
	oauth.Now = func() time.Time { return now }
	profile := oauth.LoadCodeAssistProfile(context.Background(), KindAntigravity, "at")
	if *profile.ProjectID != "proj-1" || *profile.RawTier != "g1-ultra-tier" || *profile.Tier != "ultra" || *profile.CreditAmount != 42 {
		t.Fatalf("profile: %+v", profile)
	}
	if _, _, calls := rt.snapshot(); calls != 1 {
		t.Fatalf("命中后不应走 onboardUser: calls=%d", calls)
	}
	// currentTier 为字符串（已激活）、未知 tier 按 pro、currentTier.id 回退。
	rt.handler = func(r *http.Request) (int, string) {
		return 200, `{"currentTier":"free-tier","cloudaicompanionProject":""}`
	}
	profile = oauth.LoadCodeAssistProfile(context.Background(), KindAntigravity, "at")
	// currentTier 为字符串：不取 tier（仅对象取 id），但视为已激活；project 为空串（非 null）→ 不走 onboard。
	if profile.Tier != nil || profile.RawTier != nil || profile.ProjectID == nil || *profile.ProjectID != "" {
		t.Fatalf("profile: %+v", profile)
	}
	// 未激活 → onboardUser 轮询回退：两次未完成后完成；tier 取默认档。
	var onboardCalls int
	rt.handler = func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "loadCodeAssist") {
			return 200, `{"allowedTiers":[{"id":"g1-pro-tier","isDefault":true},{"id":"other","isDefault":false}]}`
		}
		onboardCalls++
		if onboardCalls < 3 {
			return 200, `{"done":false}`
		}
		return 200, `{"done":true,"response":{"cloudaicompanionProject":{"id":"onboarded-project"}}}`
	}
	oauth.Sleep = func(time.Duration) error { return nil }
	profile = oauth.LoadCodeAssistProfile(context.Background(), KindAntigravity, "at")
	if profile.ProjectID == nil || *profile.ProjectID != "onboarded-project" || onboardCalls != 3 {
		t.Fatalf("onboardUser 回退: %+v calls=%d", profile, onboardCalls)
	}
	if !strings.Contains(rt.lastBody, `"tierId":"g1-pro-tier"`) {
		t.Fatalf("onboardUser 应带默认 tier: %s", rt.lastBody)
	}
	// onboardUser 非 2xx → nil。
	rt.handler = func(r *http.Request) (int, string) {
		if strings.HasSuffix(r.URL.Path, "onboardUser") {
			return 403, `denied`
		}
		return 200, `{}`
	}
	if profile = oauth.LoadCodeAssistProfile(context.Background(), KindAntigravity, "at"); profile.ProjectID != nil {
		t.Fatalf("非 2xx 应为 nil: %+v", profile)
	}
}

func TestModelFetcherErrors(t *testing.T) {
	rt := &recordingTransport{status: http.StatusForbidden, body: `quota exceeded`}
	oauth, fetcher := withGoogleEndpoints(t, rt)
	_ = oauth
	_, err := fetcher.Fetch(context.Background(), KindAntigravity, "at")
	var statusErr *HTTPStatusError
	if !errors.As(err, &statusErr) || statusErr.StatusCode != 403 || statusErr.Body != "quota exceeded" {
		t.Fatalf("403 形态: %v", err)
	}
	rt.status, rt.body = http.StatusUnauthorized, ""
	_, err = fetcher.Fetch(context.Background(), KindAntigravity, "at")
	if _, ok := err.(oauthcore.ModelAccessTokenUnauthorized); !ok {
		t.Fatalf("401 应为 ModelAccessTokenUnauthorized: %T %v", err, err)
	}
	// 别名补齐。
	models, err := ParseModelsResponse(`{"models":{"claude-sonnet-4-6":{},"claude-sonnet-4-6-thinking":{},"gemini-3.7-flash-tiered":{},"gemini-3.7-flash-low":{},"gemini-pro-agent":{},"other":{}}}`)
	if err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, m := range models {
		slugs = append(slugs, m.Slug)
	}
	want := "claude-sonnet-4-6,claude-sonnet-4-6-thinking,gemini-3.7-flash-tiered,gemini-3.7-flash-low,gemini-pro-agent,other,gemini-3.7-flash-high,gemini-3.7-flash-medium,gemini-3.7-flash,gemini-3.1-pro-high"
	if strings.Join(slugs, ",") != want {
		t.Fatalf("\n got %s\nwant %s", strings.Join(slugs, ","), want)
	}
	if models, err := ParseModelsResponse(`{"models":[]}`); err != nil || len(models) != 0 {
		t.Fatalf("models 非对象 → 空: %v %v", models, err)
	}
	if _, err := ParseModelsResponse(`nope`); err == nil {
		t.Fatal("非 JSON 应报错")
	}
}
