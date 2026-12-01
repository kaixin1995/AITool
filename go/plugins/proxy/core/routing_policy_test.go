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
	if ClientErrorBlocksFallback(true, 400, `{"error":"model_not_found"}`) {
		t.Fatal("model_not_found 400 should allow fallback")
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
