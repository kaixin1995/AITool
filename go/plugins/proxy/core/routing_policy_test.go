package proxycore

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/netpolicy"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestSessionAffinityTTLAndEviction(t *testing.T) {
	clk := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	aff := NewSessionAffinity()
	aff.Now = func() time.Time { return clk }

	r1 := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{1}, SiteName: "S1"}
	r2 := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{2}, SiteName: "S2"}

	// header session fingerprint vs body hash fingerprint
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("X-Session-Id", "sess-123")
	if k := TryResolveConversationKey(req, "gpt-5", nil); k != "h:sess-123" {
		t.Fatalf("unexpected header key: %s", k)
	}
	if k := TryResolveConversationKey(nil, "gpt-5", []byte(`{"messages":[{"role":"user","content":"hello world"}]}`)); !strings.HasPrefix(k, "m:") {
		t.Fatalf("expected hashed message key, got %q", k)
	}

	// 大于 2MB 的长对话请求体必须与短请求体得出完全一致的会话指纹，避免 prompt_cache_key 漂移导致缓存归零。
	smallBody := []byte(`{"model":"gpt-6.3-astra","messages":[{"role":"system","content":"sys"},{"role":"user","content":"fix bug #42"}]}`)
	largeTail := strings.Repeat("a", 2_500_000)
	largeBody := []byte(`{"model":"gpt-6.3-astra","tools":[{"type":"function","function":{"name":"read","description":"d"}}],"messages":[{"role":"system","content":"sys"},{"role":"user","content":"fix bug #42"},{"role":"assistant","content":"` + largeTail + `"}]}`)
	smallKey := TryResolveConversationKey(nil, "gpt-6.3-astra", smallBody)
	largeKey := TryResolveConversationKey(nil, "gpt-6.3-astra", largeBody)
	if smallKey == "" || largeKey != smallKey {
		t.Fatalf("expected >2MB chat body to keep identical conversation key: small=%q large=%q", smallKey, largeKey)
	}

	// Responses input 数组在 >2MB 时同样稳定提取首条 user 消息。
	smallResp := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"developer","content":"dev"},{"role":"user","content":[{"type":"input_text","text":"hello responses"}]}]}`)
	largeResp := []byte(`{"model":"gpt-6.3-astra","input":[{"role":"developer","content":"dev"},{"role":"user","content":[{"type":"input_text","text":"hello responses"}]},{"role":"assistant","content":"` + largeTail + `"}]}`)
	if TryResolveConversationKey(nil, "gpt-6.3-astra", smallResp) != TryResolveConversationKey(nil, "gpt-6.3-astra", largeResp) {
		t.Fatalf("expected >2MB responses body to keep identical conversation key")
	}

	aff.RecordSuccess("h:sess-123", r2.CircuitKey)
	list := []*metadata.RouteTarget{r1, r2}
	if !aff.TryOrderForConversation(list, "h:sess-123") || list[0] != r2 {
		t.Fatalf("expected r2 reordered to front: %+v", list)
	}

	// TTL 5 min expiration
	clk = clk.Add(6 * time.Minute)
	list2 := []*metadata.RouteTarget{r1, r2}
	if aff.TryOrderForConversation(list2, "h:sess-123") || list2[0] != r1 {
		t.Fatalf("expected expired affinity ignored")
	}

	// Eviction cap = 512
	for i := 0; i < 600; i++ {
		clk = clk.Add(time.Millisecond)
		aff.RecordSuccess(fmt.Sprintf("k-%d", i), metadata.CircuitKey{byte(i % 250)})
	}
	if len(aff.entries) > 512 {
		t.Fatalf("expected max 512 entries, got %d", len(aff.entries))
	}
}

func TestTieredCooldownAndStrictFallback(t *testing.T) {
	b, err := sqlite.Open(t.TempDir()+"/policy.db", logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	clk := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	circuits := NewCircuitStore(0, 0)
	circuits.Now = func() time.Time { return clk }
	policy := NewCandidatePolicy(b.Reader(), circuits, nil)
	policy.Now = func() time.Time { return clk }

	rRate := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{10}, SiteId: "site-rl", SiteName: "RL", SiteModelName: "m", UpstreamModelName: "m"}
	rQuota := &metadata.RouteTarget{CircuitKey: metadata.CircuitKey{11}, SiteId: "site-qt", SiteName: "QT", SiteModelName: "m", UpstreamModelName: "m"}
	resetAt := clk.Add(2 * time.Hour).Unix()
	now := domain.FormatDbTime(clk)
	_, _ = b.Writer().ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, ManagedSource, CreatedAt) VALUES ('site-qt','QT','https://api','standard-root','k','OpenAI','None',1,1,0,0,'Codex',?)`, now)
	_, _ = b.Writer().ExecContext(ctx, `INSERT INTO CodexAccounts (Id, DisplayName, LinkedSiteId, PrimaryResetAt, CreatedAt, UpdatedAt) VALUES ('acc-1','A','site-qt',?,?,?)`, resetAt, now, now)

	// 429 rate limit -> RestLimit
	policy.RecordFailure(ctx, rRate, 429, `rate limit per minute`, 45, true)
	if !circuits.IsBlocked(rRate.CircuitKey) {
		t.Fatal("rate-limited route should rest")
	}

	// 429 quota exhaustion -> RestQuota (using Codex reset timestamp)
	policy.RecordFailure(ctx, rQuota, 429, `insufficient_quota: usage_limit_reached`, 10, true)
	if !circuits.IsBlocked(rQuota.CircuitKey) {
		t.Fatal("quota-exhausted route should rest")
	}
	snap := circuits.Snapshot()
	foundQuota := false
	for _, s := range snap {
		if s.Key == rQuota.CircuitKey {
			for _, rv := range s.Rests {
				if rv.Kind == RestQuota {
					foundQuota = true
				}
			}
		}
	}
	if !foundQuota {
		t.Fatalf("expected IsQuotaRest in circuit snapshot: %+v", snap)
	}

	// Strict fallback classification
	if !ClientErrorBlocksFallback(true, 400, `{"error":"invalid parameter: temperature"}`) {
		t.Fatal("strict mode should block malformed 400 fallback")
	}
	if !ClientErrorBlocksFallback(true, 400, `{"error":{"message":"X-OpenAI-Internal-Codex-Responses-Lite requires parallel_tool_calls to be false","type":"invalid_request_error","param":"parallel_tool_calls","code":"unsupported_value"}}`) {
		t.Fatal("strict mode should block unsupported_value 400 fallback")
	}
	if ClientErrorBlocksFallback(true, 400, `{"error":"model_not_found"}`) {
		t.Fatal("model_not_found 400 should allow fallback")
	}
	if ClientErrorBlocksFallback(true, 400, `{"error":{"message":"model gpt-9 is unsupported on this endpoint","code":"unsupported_value"}}`) {
		t.Fatal("model-level unsupported error should still allow fallback")
	}
}

func TestWorkBuddyChannelRewriteAndAntigravityChunkedForwarder(t *testing.T) {
	var gotAuth, gotCustom, gotBody string
	var gotContentLength int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotCustom = r.Header.Get(RewriteChannelHeader)
		gotContentLength = r.ContentLength
		var buf [4096]byte
		n, _ := r.Body.Read(buf[:])
		gotBody = string(buf[:n])
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":1,"candidatesTokenCount":1}}`))
	}))
	defer srv.Close()

	fwd := NewForwarder()
	fwd.ChannelRewrite = func(channel string, body []byte) []byte {
		if strings.EqualFold(channel, "workbuddy") {
			return []byte(strings.ReplaceAll(string(body), "old", "new"))
		}
		return body
	}
	h := http.Header{}
	h.Set(RewriteChannelHeader, "workbuddy")
	res := fwd.Forward(context.Background(), &ForwardRequest{
		TargetBaseURL:    srv.URL,
		EndpointPathMode: "versioned-base",
		TargetPath:       "v1internal:generateContent",
		TargetAPIKey:     "tok",
		ProtocolType:     "Gemini",
		ManagedSource:    "Google",
		IsGoogleAccount:  true,
		RequestBody:      []byte(`{"model":"old"}`),
		ForwardHeaders:   h,
	})
	if !res.Success || gotCustom != "" || gotAuth != "Bearer tok" || gotContentLength != -1 || !strings.Contains(gotBody, "new") {
		t.Fatalf("unexpected forward result: res=%+v customHdr=%q auth=%q cl=%d body=%q", res, gotCustom, gotAuth, gotContentLength, gotBody)
	}
}

func TestPreorderCandidatesRespectsModelPriorityTiers(t *testing.T) {
	b, err := sqlite.Open(t.TempDir()+"/tier_policy.db", logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	ctx := context.Background()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	clk := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	now := domain.FormatDbTime(clk)
	_, err = b.Writer().ExecContext(ctx, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled, SupportsOpenAi, SupportsAnthropic, SupportsResponses, ManagedSource, CreatedAt) VALUES
		('site-oauth-1','OAuth1','https://api','standard-root','k','OpenAI','CodexCli',1,0,0,1,'Codex',?),
		('site-oauth-2','OAuth2','https://api','standard-root','k','OpenAI','CodexCli',1,0,0,1,'Codex',?),
		('site-relay-1','Relay1','https://relay','standard-root','rk','OpenAI','None',1,1,0,1,NULL,?)`, now, now, now)
	if err != nil {
		t.Fatal(err)
	}
	// OAuth1 重置较晚（+5h），OAuth2 重置较早（+2h），Relay1 的 SiteKey 有更早重置（+30m）但 ModelPriority=1 属于兜底梯队。
	resetLate := fmt.Sprintf(`{"resetAt":"%s"}`, clk.Add(5*time.Hour).Format(time.RFC3339))
	resetEarly := fmt.Sprintf(`{"resetAt":"%s"}`, clk.Add(2*time.Hour).Format(time.RFC3339))
	resetRelaySoon := fmt.Sprintf(`{"resetAt":"%s"}`, clk.Add(30*time.Minute).Format(time.RFC3339))
	_, err = b.Writer().ExecContext(ctx, `INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, LastQuotaRawJson, CreatedAt) VALUES
		('acc-1','OAuth1',0,'site-oauth-1',1,0,0,0,0,?,?),
		('acc-2','OAuth2',0,'site-oauth-2',1,0,0,0,0,?,?)`, resetLate, now, resetEarly, now)
	if err != nil {
		t.Fatal(err)
	}
	_, err = b.Writer().ExecContext(ctx, `INSERT INTO SiteKeys (Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt, LastQuotaRawJson) VALUES
		('key-relay-1','site-relay-1','rk',0,1,?,?)`, now, resetRelaySoon)
	if err != nil {
		t.Fatal(err)
	}

	policy := NewCandidatePolicy(b.Reader(), NewCircuitStore(0, 0), nil)
	policy.Now = func() time.Time { return clk }

	rOAuth1 := &metadata.RouteTarget{
		SiteId: "site-oauth-1", SiteName: "OAuth1", ModelPriority: 0, InstancePriority: 0,
		AccountIdentity: &netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: "acc-1"},
	}
	rOAuth2 := &metadata.RouteTarget{
		SiteId: "site-oauth-2", SiteName: "OAuth2", ModelPriority: 0, InstancePriority: 1,
		AccountIdentity: &netpolicy.AccountIdentity{ProviderKey: "codex", AccountID: "acc-2"},
	}
	rRelay := &metadata.RouteTarget{
		SiteId: "site-relay-1", SiteKeyId: "key-relay-1", SiteName: "Relay1", ModelPriority: 1, InstancePriority: 0,
	}

	ordered := policy.PreorderCandidates(ctx, []*metadata.RouteTarget{rOAuth1, rOAuth2, rRelay}, true, "")
	if len(ordered) != 3 {
		t.Fatalf("expected 3 routes, got %d", len(ordered))
	}
	if ordered[0].SiteId != "site-oauth-2" || ordered[1].SiteId != "site-oauth-1" || ordered[2].SiteId != "site-relay-1" {
		t.Fatalf("unexpected tier order: [%s, %s, %s]", ordered[0].SiteId, ordered[1].SiteId, ordered[2].SiteId)
	}
}
