package google

// 1:1 搬运 .NET GoogleAccountBasicsTests.cs 里与 Google 栈相关的用例：
// GoogleAccountKindsTests（3）、GoogleQuotaParserTests（6）、QuotaResetLabelFormatterTests（2）、
// GoogleOAuthClientUrlTests（2）、GoogleModelFetcherDynamicListTests（4）；
// ProxyProtocolResolverGeminiTests（5）归 internal/metadata。

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// ---- GoogleAccountKindsTests ----

func TestKindsNormalizeMapsKindNames(t *testing.T) {
	for _, in := range []string{"Antigravity", "antigravity", "", "bogus"} {
		if NormalizeKind(in) != KindAntigravity {
			t.Fatalf("Normalize(%q)", in)
		}
	}
	if !IsValidKind("Antigravity") || IsValidKind("bogus") {
		t.Fatal("IsValid")
	}
}

func TestKindsBaseUrlAndScopes(t *testing.T) {
	if BaseURL() != "https://daily-cloudcode-pa.googleapis.com" {
		t.Fatalf("BaseURL: %s", BaseURL())
	}
	scopes := Scopes()
	if len(scopes) != 7 || !contains(scopes, "openid") ||
		!contains(scopes, "https://www.googleapis.com/auth/cclog") ||
		!contains(scopes, "https://www.googleapis.com/auth/experimentsandconfigs") ||
		!contains(scopes, "https://www.googleapis.com/auth/aicode") {
		t.Fatalf("Scopes: %v", scopes)
	}
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

// ---- GoogleQuotaParserTests ----

func TestParserMapsRemainingFractionToUsedPercentWindows(t *testing.T) {
	raw := `{"models":{
		"gemini-3-pro-preview":{"quotaInfo":{"remainingFraction":0.85,"resetTime":"2026-08-20T02:30:00Z"}},
		"claude-sonnet-4-6":{"quotaInfo":{"remainingFraction":0.05,"resetTime":"2026-08-19T10:00:00Z"}},
		"no-quota-model":{"enabled":true}}}`
	windows := Parse(raw)
	if windows == nil || len(windows) != 2 {
		t.Fatalf("windows=%+v", windows)
	}
	gemini, claude := findWindow(windows, GeminiBucketId), findWindow(windows, ClaudeGptOssBucketId)
	if gemini == nil || !approx(gemini.UsedPercent, 15) || gemini.ResetAtUtc == nil || gemini.ResetLabel == "N/A" {
		t.Fatalf("gemini: %+v", gemini)
	}
	if claude == nil || !approx(claude.UsedPercent, 95) {
		t.Fatalf("claude: %+v", claude)
	}
}

func TestParserReturnsNullWhenNoModelsOrInvalidJson(t *testing.T) {
	for _, raw := range []string{`{ "models": {} }`, `{ "models": { "a": { "quotaInfo": {} } } }`, "not json", ""} {
		if ws := Parse(raw); ws != nil {
			t.Fatalf("%q → %+v", raw, ws)
		}
	}
}

func TestParserMergedSummaryExtractsFiveHourAndWeekly(t *testing.T) {
	modelsJson := `{"models":{
		"gemini-3-pro-preview":{"quotaInfo":{"remainingFraction":0.0,"resetTime":"2099-01-07T00:00:00Z"}},
		"claude-sonnet-4-6":{"quotaInfo":{"remainingFraction":0.75,"resetTime":"2099-01-01T05:00:00Z"}}}}`
	summaryJson := `{"groups":[
		{"displayName":"Gemini Models","buckets":[
			{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.46,"resetTime":"2099-01-07T00:00:00Z"},
			{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.63,"resetTime":"2099-01-01T04:00:00Z"},
			{"bucketId":"gemini-disabled","window":"5h","disabled":true,"remainingFraction":0.0}]},
		{"displayName":"Claude and GPT models","buckets":[{"bucketId":"3p-5h","window":"5h","remainingFraction":1.0}]}]}`
	windows := Parse(MergeQuotaPayloads(modelsJson, summaryJson))
	if len(windows) != 3 {
		t.Fatalf("windows=%+v", windows)
	}
	// 顺序对齐 .NET：Claude/GPT-OSS 桶在前，随后 Gemini 5H / 周。
	claude, five, weekly := windows[0], windows[1], windows[2]
	if five.Id != GeminiFiveHourBucketId || five.Label != "Gemini 5H" || !approx(five.UsedPercent, 37) || *five.LimitWindowSeconds != FiveHourWindowSeconds || !IsGeminiBucket(five.Id) {
		t.Fatalf("5h: %+v", five)
	}
	if weekly.Id != GeminiWeeklyBucketId || weekly.Label != "Gemini 周配额" || !approx(weekly.UsedPercent, 54) || *weekly.LimitWindowSeconds != WeeklyWindowSeconds || !IsGeminiBucket(weekly.Id) {
		t.Fatalf("weekly: %+v", weekly)
	}
	// Claude 桶：模型成员（25%）优先于摘要第三方桶（0%）。
	if claude.Id != ClaudeGptOssBucketId || !approx(claude.UsedPercent, 25) || IsGeminiBucket(claude.Id) {
		t.Fatalf("claude: %+v", claude)
	}
}

func TestParserSummaryTreatsOmittedRemainingFractionAsExhausted(t *testing.T) {
	summary := `{"groups":[{"displayName":"Gemini Models","buckets":[
		{"bucketId":"gemini-5h","window":"5h","resetTime":"2099-01-01T04:00:00Z"},
		{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.8,"resetTime":"2099-01-07T00:00:00Z"}]}]}`
	windows := Parse(summary)
	if len(windows) != 2 || windows[0].Id != GeminiFiveHourBucketId || !approx(windows[0].UsedPercent, 100) ||
		windows[1].Id != GeminiWeeklyBucketId || !approx(windows[1].UsedPercent, 20) {
		t.Fatalf("windows=%+v", windows)
	}
}

func TestParserSummaryWeeklyOnlyDoesNotFabricateFiveHour(t *testing.T) {
	models := `{"models":{"gemini-3-flash":{"quotaInfo":{"remainingFraction":0.4,"resetTime":"2099-01-07T00:00:00Z"}}}}`
	summary := `{"groups":[{"displayName":"Gemini Models","buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.4,"resetTime":"2099-01-07T00:00:00Z"}]}]}`
	windows := Parse(MergeQuotaPayloads(models, summary))
	if len(windows) != 1 || windows[0].Id != GeminiWeeklyBucketId || windows[0].Label != "Gemini 周配额" || !approx(windows[0].UsedPercent, 60) {
		t.Fatalf("windows=%+v", windows)
	}
}

func TestMergeQuotaPayloadsReturnsModelsWhenSummaryUnrelated(t *testing.T) {
	const models = `{"models":{"gemini-3-pro":{"quotaInfo":{"remainingFraction":0.9}}}}`
	for _, summary := range []string{"", "{}", `{"candidates":[]}`, "invalid json"} {
		if got := MergeQuotaPayloads(models, summary); got != models {
			t.Fatalf("%q → %s", summary, got)
		}
	}
}

// ---- QuotaResetLabelFormatterTests ----

func TestFormatResetLabel(t *testing.T) {
	cases := map[time.Duration]string{
		20*time.Hour + 40*time.Minute: "20小时40分后重置",
		24*time.Hour + 2*time.Hour:    "1天2小时后重置",
		14 * 24 * time.Hour:           "2周后重置",
		60 * 24 * time.Hour:           "2个月后重置",
	}
	for in, want := range cases {
		if got := oauthcore.FormatResetLabel(in); got != want {
			t.Fatalf("%v → %q want %q", in, got, want)
		}
	}
}

// ---- GoogleOAuthClientUrlTests ----

func TestBuildAuthorizeUrlIncludesOfflineConsentAndState(t *testing.T) {
	client := NewOAuthClient(nil, nil)
	session := client.CreateSession()
	url := client.BuildAuthorizeURL(KindAntigravity, session)
	for _, part := range []string{
		"https://accounts.google.com/o/oauth2/auth?", "response_type=code", "access_type=offline", "prompt=consent",
		"include_granted_scopes=true", "state=" + session.State, "client_id=" + escapeDataString(ClientID()), "scope=",
		escapeDataString("https://www.googleapis.com/auth/cclog"),
	} {
		if !strings.Contains(url, part) {
			t.Fatalf("授权 URL 缺 %q: %s", part, url)
		}
	}
}

func TestCreateSessionStateIsUrlSafeAndUnique(t *testing.T) {
	client := NewOAuthClient(nil, nil)
	first, second := client.CreateSession(), client.CreateSession()
	if first.State == second.State || strings.ContainsAny(first.State, "+/=") || first.IsExpired(time.Now()) {
		t.Fatalf("state: %q %q", first.State, second.State)
	}
}

// ---- GoogleModelFetcherDynamicListTests ----

// failingBody 读取即出错的响应体（对齐 ThrowingContent）。
type failingBody struct {
	err    error
	onRead func()
}

func (b *failingBody) Read([]byte) (int, error) {
	if b.onRead != nil {
		b.onRead()
	}
	return 0, b.err
}
func (b *failingBody) Close() error { return nil }

type fixedTransport struct {
	status int
	body   io.ReadCloser
}

func (ft fixedTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return &http.Response{StatusCode: ft.status, Header: http.Header{"Content-Type": {"application/json"}}, Body: ft.body}, nil
}

func TestFetcherKeepsSlugAndReadsDisplayName(t *testing.T) {
	fetcher := &ModelFetcher{HTTP: &http.Client{Transport: fixedTransport{status: 200,
		body: io.NopCloser(strings.NewReader(`{"models":{"claude-sonnet-4-6":{"displayName":"Claude Sonnet 4.6"},"gemini-3-pro":{"label":"Gemini 3 Pro"},"name-only":{"name":"models/name-only"}}}`))}}}
	models, err := fetcher.Fetch(context.Background(), KindAntigravity, "token")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range [][2]string{{"claude-sonnet-4-6", "claude-sonnet-4-6"}, {"gemini-3-pro", "gemini-3-pro"}, {"name-only", "name-only"}} {
		found := false
		for _, m := range models {
			if m.Slug == want[0] && m.DisplayName == want[1] {
				found = true
			}
		}
		if !found {
			t.Fatalf("缺少 %v: %+v", want, models)
		}
	}
}

func TestFetcherNonSuccessUnreadableBodyPreservesStatus(t *testing.T) {
	for _, c := range []struct {
		status  int
		readErr error
	}{
		{http.StatusForbidden, errors.New("simulated read timeout")},
		{http.StatusInternalServerError, errors.New("connection reset while reading error body")},
	} {
		fetcher := &ModelFetcher{HTTP: &http.Client{Transport: fixedTransport{status: c.status, body: &failingBody{err: c.readErr}}}}
		_, err := fetcher.Fetch(context.Background(), KindAntigravity, "token")
		var statusErr *HTTPStatusError
		if !errors.As(err, &statusErr) || statusErr.StatusCode != c.status || !strings.HasPrefix(err.Error(), "fetchAvailableModels returned ") {
			t.Fatalf("%d: %v", c.status, err)
		}
	}
}

func TestFetcherCallerCancellationDuringErrorBodyReadPropagates(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	fetcher := &ModelFetcher{HTTP: &http.Client{Transport: fixedTransport{status: http.StatusForbidden,
		body: &failingBody{err: context.Canceled, onRead: cancel}}}}
	_, err := fetcher.Fetch(ctx, KindAntigravity, "token")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("调用方取消应透传: %v", err)
	}
}
