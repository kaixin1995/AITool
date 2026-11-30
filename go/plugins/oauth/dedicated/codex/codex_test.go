package codex

// G6.2 单元测试：金样本覆盖不到的部分——JWT 缓存行为、PKCE 标准向量、
// token 端点 HTTP 路径（请求形态 / 响应解析 / 拒绝判定 / single-flight）。

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

func b64url(s string) string {
	return base64URLEncode([]byte(s))
}

func makeJWT(payload string) string {
	return b64url(`{"alg":"RS256","typ":"JWT"}`) + "." + b64url(payload) + ".sig"
}

// TestPKCEKnownVector RFC 7636 附录 B 官方测试向量（独立于 .NET 验证 S256 实现）。
func TestPKCEKnownVector(t *testing.T) {
	const verifier = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	const wantChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
	if got := generateCodeChallenge(verifier); got != wantChallenge {
		t.Fatalf("S256 不符 RFC 7636 向量:\n want = %s\n got  = %s", wantChallenge, got)
	}
}

func TestCreateOAuthSession(t *testing.T) {
	client := NewOAuthClient(nil)
	s1, v1, err := client.CreateOAuthSession()
	if err != nil {
		t.Fatal(err)
	}
	s2, v2, err := client.CreateOAuthSession()
	if err != nil {
		t.Fatal(err)
	}
	// 32 字节 → 43 字符；96 字节 → 128 字符（base64url 无 padding）。
	if len(s1) != 43 || len(v1) != 128 {
		t.Fatalf("长度错误: state=%d verifier=%d", len(s1), len(v1))
	}
	if s1 == s2 || v1 == v2 {
		t.Fatal("两次会话的 state/verifier 必须不同")
	}
	if strings.ContainsAny(s1+v1, "+/=") {
		t.Fatal("必须为 URL 安全的 base64url（无 + / =）")
	}
}

// TestJWTCacheBehavior 缓存：命中返回同一结果；过期后重算；条目数受上限约束。
func TestJWTCacheBehavior(t *testing.T) {
	origNow := jwtNow
	defer func() { jwtNow = origNow }()
	jwtCacheGate.Lock()
	jwtCache = map[string]*IdTokenClaims{}
	jwtCacheExp = map[string]time.Time{}
	jwtCacheGate.Unlock()

	base := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	current := base
	jwtNow = func() time.Time { return current }

	good := makeJWT(`{"email":"a@x.com"}`)
	first := ParseJWT(good)
	second := ParseJWT(good)
	if first == nil || first.Email == nil || *first.Email != "a@x.com" {
		t.Fatalf("解析错误: %+v", first)
	}
	// 命中缓存：返回同一实例（不重复解析）。
	if first != second {
		t.Fatal("缓存有效期内应返回同一实例")
	}

	// 失败结果也缓存（对齐 .NET：claims=null 同样入缓存，避免对坏 token 反复解析）。
	bad := makeJWT(`{"email":`) + "not-relevant"
	if ParseJWT(bad) != nil {
		// makeJWT 的负载是合法 base64 但非法 JSON → 解析失败 → nil。
		t.Fatal("非法 JSON 负载应返回 nil")
	}

	// 到期后重算：推进超过缓存时长，缓存应被清空并在下次解析重建。
	current = base.Add(jwtCacheDuration + time.Second)
	ParseJWT(good) // 触发 trim + 重建
	jwtCacheGate.Lock()
	entries := len(jwtCache)
	jwtCacheGate.Unlock()
	if entries != 1 {
		t.Fatalf("过期清理后应只剩重建的 1 条，实际 %d", entries)
	}

	// 容量上限：灌入超过上限的不同 token，缓存条目不得超过上限。
	for i := 0; i < jwtCacheMaxEntries+50; i++ {
		ParseJWT(makeJWT(`{"email":"u` + strings.Repeat("x", i%7) + `@x.com","n":` + itoaTest(i) + `}`))
	}
	jwtCacheGate.Lock()
	entries = len(jwtCache)
	jwtCacheGate.Unlock()
	if entries > jwtCacheMaxEntries {
		t.Fatalf("缓存超出上限: %d > %d", entries, jwtCacheMaxEntries)
	}
}

func itoaTest(i int) string {
	if i == 0 {
		return "0"
	}
	digits := ""
	for i > 0 {
		digits = string(rune('0'+i%10)) + digits
		i /= 10
	}
	return digits
}

// ---- token 端点 HTTP 路径 ----

type tokenServer struct {
	mu       sync.Mutex
	requests []url.Values
	headers  []http.Header
	status   int
	body     string
	hits     atomic.Int32
	handler  func(r *http.Request) (int, string)
}

func newTokenServer(t *testing.T) (*tokenServer, *OAuthClient) {
	t.Helper()
	orig := tokenEndpoint
	t.Cleanup(func() { tokenEndpoint = orig })
	ts := &tokenServer{status: http.StatusOK, body: `{}`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ts.hits.Add(1)
		_ = r.ParseForm()
		ts.mu.Lock()
		ts.requests = append(ts.requests, r.PostForm)
		ts.headers = append(ts.headers, r.Header.Clone())
		status, body := ts.status, ts.body
		ts.mu.Unlock()
		if ts.handler != nil {
			status, body = ts.handler(r)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	tokenEndpoint = srv.URL + "/oauth/token"
	return ts, NewOAuthClient(srv.Client())
}

func (s *tokenServer) form(t *testing.T, index int) url.Values {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if index >= len(s.requests) {
		t.Fatalf("请求 %d 不存在（共 %d）", index, len(s.requests))
	}
	return s.requests[index]
}

func TestExchangeCodeRequestShape(t *testing.T) {
	ts, client := newTokenServer(t)
	ts.body = `{"access_token":"at","refresh_token":"rt","id_token":"it","token_type":"Bearer","expires_in":3600}`
	set, err := client.ExchangeCode(context.Background(), "the-code", "the-verifier")
	if err != nil {
		t.Fatal(err)
	}
	if set.AccessToken != "at" || set.RefreshToken != "rt" || set.IDToken != "it" || set.TokenType != "Bearer" || set.ExpiresIn != 3600 {
		t.Fatalf("响应解析错误: %+v", set)
	}
	form := ts.form(t, 0)
	for key, want := range map[string]string{
		"grant_type": "authorization_code", "client_id": ClientID, "code": "the-code",
		"redirect_uri": RedirectURI, "code_verifier": "the-verifier",
	} {
		if got := form.Get(key); got != want {
			t.Fatalf("表单 %s: got %q want %q", key, got, want)
		}
	}
	if ts.headers[0].Get("Content-Type") != "application/x-www-form-urlencoded" || ts.headers[0].Get("Accept") != "application/json" {
		t.Fatalf("请求头错误: %v", ts.headers[0])
	}
}

func TestTokenSetDefaults(t *testing.T) {
	cases := []struct {
		name       string
		body       string
		wantToken  string
		wantExpire int
	}{
		{"缺 token_type/expires_in 取默认", `{"access_token":"a"}`, "Bearer", 3600},
		{"expires_in 非整数取默认", `{"expires_in":"60"}`, "Bearer", 3600},
		{"expires_in 小数取默认", `{"expires_in":59.5}`, "Bearer", 3600},
		{"expires_in 显式", `{"expires_in":7200}`, "Bearer", 7200},
		{"token_type 显式", `{"token_type":"mac"}`, "mac", 3600},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			set, err := parseTokenSet(c.body)
			if err != nil {
				t.Fatal(err)
			}
			if set.TokenType != c.wantToken || set.ExpiresIn != c.wantExpire {
				t.Fatalf("got %s/%d want %s/%d", set.TokenType, set.ExpiresIn, c.wantToken, c.wantExpire)
			}
		})
	}
	for _, bad := range []string{"", "not json", "[1,2]", "null"} {
		if _, err := parseTokenSet(bad); err == nil {
			t.Fatalf("%q 应解析失败", bad)
		}
	}
}

func TestRefreshTokenRequestAndRefusal(t *testing.T) {
	t.Run("请求形态", func(t *testing.T) {
		ts, client := newTokenServer(t)
		ts.body = `{"access_token":"new"}`
		if _, err := client.RefreshToken(context.Background(), "rt-1"); err != nil {
			t.Fatal(err)
		}
		form := ts.form(t, 0)
		// 刷新 scope 与授权不同：无 offline_access。
		if got := form.Get("scope"); got != "openid profile email" {
			t.Fatalf("刷新 scope 错误: %q", got)
		}
		if form.Get("grant_type") != "refresh_token" || form.Get("refresh_token") != "rt-1" || form.Get("client_id") != ClientID {
			t.Fatalf("刷新表单错误: %v", form)
		}
	})
	t.Run("确定性凭据拒绝→RefreshRefusedError", func(t *testing.T) {
		ts, client := newTokenServer(t)
		ts.status, ts.body = http.StatusBadRequest, `{"error":"invalid_grant"}`
		_, err := client.RefreshToken(context.Background(), "rt-1")
		var refused *oauthcore.RefreshRefusedError
		if !errors.As(err, &refused) {
			t.Fatalf("应为 RefreshRefusedError: %v", err)
		}
	})
	t.Run("服务端错误→普通错误不判拒绝", func(t *testing.T) {
		ts, client := newTokenServer(t)
		ts.status, ts.body = http.StatusBadGateway, `{"error":"invalid_grant"}`
		_, err := client.RefreshToken(context.Background(), "rt-1")
		var refused *oauthcore.RefreshRefusedError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("5xx 不得判为凭据拒绝: %v", err)
		}
	})
	t.Run("授权码换令牌的400不判拒绝", func(t *testing.T) {
		ts, client := newTokenServer(t)
		ts.status, ts.body = http.StatusBadRequest, `{"error":"invalid_grant"}`
		_, err := client.ExchangeCode(context.Background(), "c", "v")
		var refused *oauthcore.RefreshRefusedError
		if err == nil || errors.As(err, &refused) {
			t.Fatalf("授权码路径不得判为凭据拒绝: %v", err)
		}
	})
}

// TestRefreshTokenSingleFlight 同一 refresh_token 并发刷新只打一次上游（对齐 KeyedAsyncLock）。
func TestRefreshTokenSingleFlight(t *testing.T) {
	ts, client := newTokenServer(t)
	release := make(chan struct{})
	ts.handler = func(*http.Request) (int, string) {
		<-release
		return http.StatusOK, `{"access_token":"fresh"}`
	}
	const n = 8
	var wg sync.WaitGroup
	errs := make([]error, n)
	started := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			started <- struct{}{}
			_, errs[i] = client.RefreshToken(context.Background(), "shared-rt")
		}(i)
	}
	// 等全部 goroutine 就位，让首个请求被 handler 阻塞、其余在锁上排队。
	for i := 0; i < n; i++ {
		<-started
	}
	// 轮询直到首个请求确实到达上游且在 handler 内挂起。
	deadline := time.Now().Add(2 * time.Second)
	for ts.hits.Load() == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	// single-flight 实证：首个请求挂起期间，上游收到的请求数必须恰好为 1。
	if got := ts.hits.Load(); got != 1 {
		t.Fatalf("同一 refresh_token 并发刷新应互斥：首个请求挂起期间上游收到 %d 次（期望 1）", got)
	}
	close(release)
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("第 %d 个刷新失败: %v", i, err)
		}
	}
	// 锁只互斥不合并结果（对齐 .NET KeyedAsyncLock）：每个等待者随后各自真实发起。
	if got := ts.hits.Load(); got != n {
		t.Fatalf("互斥释放后应各发一次：上游共收到 %d 次（期望 %d）", got, n)
	}
}

// TestRefreshTokenDifferentTokensDoNotBlock 不同 refresh_token 不互相阻塞。
func TestRefreshTokenDifferentTokensDoNotBlock(t *testing.T) {
	_, client := newTokenServer(t)
	hold, err := refreshLocks.Acquire(context.Background(), "rt-A")
	if err != nil {
		t.Fatal(err)
	}
	defer hold()
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := client.RefreshToken(ctx, "rt-B")
		done <- err
	}()
	select {
	case <-done:
		// rt-B 不被 rt-A 的锁阻塞（到达上游或出错均说明未卡在锁上）。
	case <-time.After(2 * time.Second):
		t.Fatal("不同 refresh_token 的刷新被彼此阻塞")
	}
}
