package codex

// G6.2 凭据持久化/刷新/续期测试。核心是 .NET「写序合同」（788394c 八轮反审确立，
// 写序测试锁定）：偏态永远落在可自愈的「账号新 / site 旧」侧。

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

const (
	credSiteID = "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa"
	credAccID  = "bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb"
	credAccID2 = "cccccccc-cccc-cccc-cccc-cccccccccccc"
)

type credFixture struct {
	writer *sql.DB
	reader *sql.DB
}

func newCredFixture(t *testing.T) *credFixture {
	t.Helper()
	backend, err := sqlite.Open(t.TempDir()+"/cred.db", nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return &credFixture{writer: backend.Writer(), reader: backend.Reader()}
}

func (f *credFixture) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := f.writer.ExecContext(context.Background(), q, args...); err != nil {
		t.Fatalf("exec %q: %v", q, err)
	}
}

func (f *credFixture) seedSite(t *testing.T, id, apiKey string, enabled bool) {
	t.Helper()
	f.exec(t, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
		SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt, ManagedSource)
		VALUES (?, 'site', 'https://codex.test/backend', 'auto', ?, 'openai', 'none', ?, 1, 0, 1, ?, 'codex')`,
		id, apiKey, boolInt(enabled), domain.FormatDbTime(time.Now()))
}

// seedAccount 账号行；expiresAt/lastRefresh 为 nil 表示 NULL。
func (f *credFixture) seedAccount(t *testing.T, id string, access, refresh string, expiresAt, lastRefresh *time.Time) {
	t.Helper()
	f.exec(t, `INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, LinkedSiteId, IsEnabled, RequiresReauth,
		DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt, CreatedAt)
		VALUES (?, 'acc', 0, ?, 1, 0, 0, 0, 0, ?, ?, ?, ?, ?)`,
		id, credSiteID, access, refresh, timeArg(expiresAt), timeArg(lastRefresh), domain.FormatDbTime(time.Now()))
}

func timeArg(t *time.Time) any {
	if t == nil {
		return nil
	}
	return domain.FormatDbTime(*t)
}

func timePtr(t time.Time) *time.Time { return &t }

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

func (f *credFixture) siteKey(t *testing.T, siteID string) string {
	t.Helper()
	var key string
	if err := f.reader.QueryRow("SELECT ApiKey FROM Sites WHERE Id=?", siteID).Scan(&key); err != nil {
		t.Fatal(err)
	}
	return key
}

func (f *credFixture) accountTokens(t *testing.T, id string) (access, refresh string, expiresAt, lastRefresh sql.NullString) {
	t.Helper()
	var a, r sql.NullString
	if err := f.reader.QueryRow("SELECT AccessToken, RefreshToken, TokenExpiresAt, LastRefreshAt FROM CodexAccounts WHERE Id=?", id).
		Scan(&a, &r, &expiresAt, &lastRefresh); err != nil {
		t.Fatal(err)
	}
	return a.String, r.String, expiresAt, lastRefresh
}

// TestSaveCredentialsWriteOrderContract 写序合同。
func TestSaveCredentialsWriteOrderContract(t *testing.T) {
	ctx := context.Background()
	t.Run("站点同步失败不回滚账号凭证", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "old-site-key", true)
		f.seedAccount(t, credAccID, "old-access", "old-refresh", nil, nil)
		// 删除站点制造第二段失败。
		f.exec(t, "DELETE FROM Sites WHERE Id=?", credSiteID)

		now := time.Now()
		account := &domain.CodexAccount{
			LinkedSiteId: credSiteID,
			AccessToken:  strPtr("new-access"),
			RefreshToken: strPtr("new-refresh"),
			IdToken:      strPtr("new-id"),
		}
		applyTokens(account, &TokenSet{AccessToken: "new-access", RefreshToken: "new-refresh", IDToken: "new-id", ExpiresIn: 3600}, now)
		siteSynced, err := SaveCredentials(ctx, f.writer, credAccID, account, false, nil)
		if err != nil {
			t.Fatalf("站点失败不得作为错误上抛: %v", err)
		}
		if siteSynced {
			t.Fatal("站点不存在应返回 siteSynced=false")
		}
		access, refresh, _, lastRefresh := f.accountTokens(t, credAccID)
		// 账号五列必须已提交（偏态落在可自愈侧）。
		if access != "new-access" || refresh != "new-refresh" || !lastRefresh.Valid {
			t.Fatalf("账号凭证应已落库不回滚: access=%q refresh=%q lastRefresh=%v", access, refresh, lastRefresh)
		}
	})
	t.Run("账号与站点均成功", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "old-site-key", true)
		f.seedAccount(t, credAccID, "old-access", "old-refresh", nil, nil)
		now := time.Now()
		account := &domain.CodexAccount{LinkedSiteId: credSiteID, AccessToken: strPtr("new-access"), RefreshToken: strPtr("new-refresh")}
		applyTokens(account, &TokenSet{AccessToken: "new-access", RefreshToken: "new-refresh", ExpiresIn: 7200}, now)
		siteSynced, err := SaveCredentials(ctx, f.writer, credAccID, account, false, nil)
		if err != nil || !siteSynced {
			t.Fatalf("应成功: %v %v", err, siteSynced)
		}
		if got := f.siteKey(t, credSiteID); got != "new-access" {
			t.Fatalf("站点 ApiKey 应同步: %q", got)
		}
		_, _, expiresAt, _ := f.accountTokens(t, credAccID)
		got, err := domain.ParseDbStoredText(expiresAt.String)
		if err != nil {
			t.Fatal(err)
		}
		if d := got.Sub(now); d < 7199*time.Second || d > 7201*time.Second {
			t.Fatalf("过期时间应 now+7200s，实际 %v", d)
		}
	})
	t.Run("账号不存在第一段失败且不碰站点", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "old-site-key", true)
		account := &domain.CodexAccount{AccessToken: strPtr("new-access")}
		_, err := SaveCredentials(ctx, f.writer, credAccID, account, false, nil)
		if err == nil {
			t.Fatal("账号不存在应上抛错误")
		}
		if got := f.siteKey(t, credSiteID); got != "old-site-key" {
			t.Fatal("第一段失败时站点不得被修改")
		}
	})
	t.Run("AccessToken 为空串时站点写空串", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "old-site-key", true)
		f.seedAccount(t, credAccID, "old-access", "old-refresh", nil, nil)
		account := &domain.CodexAccount{LinkedSiteId: credSiteID}
		applyTokens(account, &TokenSet{ExpiresIn: 3600}, time.Now())
		if account.AccessToken != nil {
			t.Fatal("空响应不得把 nil 变成空串")
		}
		if _, err := SaveCredentials(ctx, f.writer, credAccID, account, false, nil); err != nil {
			t.Fatal(err)
		}
		if got := f.siteKey(t, credSiteID); got != "" {
			t.Fatalf("AccessToken 为 NULL 时站点应写空串，实际 %q", got)
		}
	})
}

// TestApplyTokensKeepsExistingOnEmpty 仅在上游返回非空值时覆盖（保留旧 refresh_token）。
func TestApplyTokensKeepsExistingOnEmpty(t *testing.T) {
	account := &domain.CodexAccount{
		AccessToken: strPtr("old-a"), RefreshToken: strPtr("old-r"), IdToken: strPtr("old-i"),
	}
	now := time.Now()
	applyTokens(account, &TokenSet{AccessToken: "new-a", ExpiresIn: 0}, now)
	if *account.AccessToken != "new-a" || *account.RefreshToken != "old-r" || *account.IdToken != "old-i" {
		t.Fatalf("空字段应保留旧值: %+v", account)
	}
	// ExpiresIn<=0 → 3600。
	if d := account.TokenExpiresAt.Sub(now); d != time.Hour {
		t.Fatalf("ExpiresIn<=0 应按 3600s，实际 %v", d)
	}
	if account.LastRefreshAt == nil {
		t.Fatal("应写 LastRefreshAt")
	}
}

// TestRecoverReauthState 恢复启用态与站点启停同事务；尊重手动禁用/特性禁用/冷却。
func TestRecoverReauthState(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name                                  string
		manuallyDisabled, cooling, featureOff int
		wantEnabled                           bool
	}{
		{"无限制→启用并恢复站点", 0, 0, 0, true},
		{"手动禁用→保持禁用", 1, 0, 0, false},
		{"配额冷却→保持禁用", 0, 1, 0, false},
		{"特性禁用→保持禁用", 0, 0, 1, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newCredFixture(t)
			f.seedSite(t, credSiteID, "stale", false)
			f.seedAccount(t, credAccID, "stale-access", "r", nil, nil)
			// OAuth 特性总开关默认关：恢复启用态须在开关开启时进行（对齐 .NET）。
			f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1")
			f.exec(t, "UPDATE CodexAccounts SET RequiresReauth=1, IsEnabled=0, ManuallyDisabled=?, IsQuotaCooling=?, DisabledByFeatureToggle=? WHERE Id=?",
				c.manuallyDisabled, c.cooling, c.featureOff, credAccID)
			account := &domain.CodexAccount{LinkedSiteId: credSiteID, AccessToken: strPtr("fresh-access"), RefreshToken: strPtr("r")}
			// 显式使用带 1ns 尾数的时间戳，确保在 Windows 上也能锁定 Linux 亚 100ns 截断回归。
			applyTokens(account, &TokenSet{AccessToken: "fresh-access", ExpiresIn: 3600}, time.Date(2026, 12, 31, 9, 0, 0, 123456789, time.UTC))
			siteSynced, err := SaveCredentials(ctx, f.writer, credAccID, account, true, slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn})))
			if err != nil || !siteSynced {
				t.Fatalf("恢复应成功: %v %v", err, siteSynced)
			}
			var reauth, enabled int
			if err := f.reader.QueryRow("SELECT RequiresReauth, IsEnabled FROM CodexAccounts WHERE Id=?", credAccID).Scan(&reauth, &enabled); err != nil {
				t.Fatal(err)
			}
			if reauth != 0 || (enabled == 1) != c.wantEnabled {
				t.Fatalf("账号状态错误: reauth=%d enabled=%d want=%v", reauth, enabled, c.wantEnabled)
			}
			var siteEnabled int
			_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
			if (siteEnabled == 1) != c.wantEnabled {
				t.Fatalf("站点启停应与账号一致: %d want=%v", siteEnabled, c.wantEnabled)
			}
		})
	}
	t.Run("无需恢复时不改启用态", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "old", false)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		account := &domain.CodexAccount{LinkedSiteId: credSiteID, AccessToken: strPtr("new"), RefreshToken: strPtr("r")}
		applyTokens(account, &TokenSet{AccessToken: "new", ExpiresIn: 3600}, time.Now())
		if _, err := SaveCredentials(ctx, f.writer, credAccID, account, true, nil); err != nil {
			t.Fatal(err)
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 0 {
			t.Fatal("非恢复账号（RequiresReauth=0）不应改站点启停")
		}
	})
}

// ---- 实时刷新 ----

// atomicHits 上游命中计数。
type atomicHits struct{ n atomic.Int32 }

func (h *atomicHits) Get() int32 { return h.n.Load() }

// newJSONServer 返回固定 JSON 的桩 token 端点。
func newJSONServer(t *testing.T, status int, body string, hits *atomicHits) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.n.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// newRefreshStub 把 token 端点指向桩。
func newRefreshStub(t *testing.T, status int, body string) (*OAuthClient, *atomicHits) {
	t.Helper()
	orig := tokenEndpoint
	t.Cleanup(func() { tokenEndpoint = orig })
	hits := &atomicHits{}
	srv := newJSONServer(t, status, body, hits)
	tokenEndpoint = srv.URL + "/oauth/token"
	return NewOAuthClient(srv.Client()), hits
}

func TestCredentialRefresher(t *testing.T) {
	ctx := context.Background()
	t.Run("刷新并落库同步站点", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "stale", true)
		f.seedAccount(t, credAccID, "stale", "old-r", nil, nil)
		oauth, hits := newRefreshStub(t, http.StatusOK, `{"access_token":"fresh","refresh_token":"new-r","expires_in":3600}`)
		r := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
		token, err := r.RefreshForAccount(ctx, credAccID, "stale")
		if err != nil || token != "fresh" || hits.Get() != 1 {
			t.Fatalf("刷新失败: token=%q err=%v hits=%d", token, err, hits.Get())
		}
		if got := f.siteKey(t, credSiteID); got != "fresh" {
			t.Fatalf("站点应同步新令牌: %q", got)
		}
		access, refresh, _, _ := f.accountTokens(t, credAccID)
		if access != "fresh" || refresh != "new-r" {
			t.Fatalf("账号未更新: %q %q", access, refresh)
		}
	})
	t.Run("令牌已被其他请求刷新则直接返回", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedAccount(t, credAccID, "already-fresh", "r", nil, nil)
		oauth, hits := newRefreshStub(t, http.StatusOK, `{"access_token":"x"}`)
		r := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
		token, err := r.RefreshForAccount(ctx, credAccID, "stale")
		if err != nil || token != "already-fresh" || hits.Get() != 0 {
			t.Fatalf("应直接返回新令牌且不打上游: token=%q err=%v hits=%d", token, err, hits.Get())
		}
	})
	t.Run("无 refresh_token 返回空", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedAccount(t, credAccID, "stale", "", nil, nil)
		oauth, hits := newRefreshStub(t, http.StatusOK, `{}`)
		r := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
		token, err := r.RefreshForAccount(ctx, credAccID, "stale")
		if err != nil || token != "" || hits.Get() != 0 {
			t.Fatalf("应返回空: %q %v", token, err)
		}
	})
	t.Run("账号不存在返回空", func(t *testing.T) {
		f := newCredFixture(t)
		oauth, _ := newRefreshStub(t, http.StatusOK, `{}`)
		r := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
		token, err := r.RefreshForAccount(ctx, credAccID, "stale")
		if err != nil || token != "" {
			t.Fatalf("应返回空: %q %v", token, err)
		}
	})
	t.Run("上游确定性拒绝上抛 RefreshRefusedError 且不落库", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "stale", true)
		f.seedAccount(t, credAccID, "stale", "bad-r", nil, nil)
		oauth, _ := newRefreshStub(t, http.StatusBadRequest, `{"error":"invalid_grant"}`)
		r := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
		_, err := r.RefreshForAccount(ctx, credAccID, "stale")
		var refused *oauthcore.RefreshRefusedError
		if !errors.As(err, &refused) || refused.StatusCode != 400 {
			t.Fatalf("应为 RefreshRefusedError(400): %v", err)
		}
		if got := f.siteKey(t, credSiteID); got != "stale" {
			t.Fatal("拒绝时不得改站点")
		}
	})
	t.Run("RefreshBySite 唯一账号才刷新", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedSite(t, credSiteID, "stale", true)
		f.seedAccount(t, credAccID, "stale", "r", nil, nil)
		oauth, hits := newRefreshStub(t, http.StatusOK, `{"access_token":"fresh","expires_in":3600}`)
		r := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
		if got := r.RefreshBySite(ctx, credSiteID, "stale"); got != "fresh" {
			t.Fatalf("应刷新: %q", got)
		}
		// 第二个账号 → 非唯一 → 空。
		f.seedAccount(t, credAccID2, "stale2", "r2", nil, nil)
		before := hits.Get()
		if got := r.RefreshBySite(ctx, credSiteID, "stale2"); got != "" || hits.Get() != before {
			t.Fatalf("非唯一账号应返回空且不打上游: %q", got)
		}
		if got := r.RefreshBySite(ctx, emptyGUID, "x"); got != "" {
			t.Fatal("空站点应返回空")
		}
	})
}

// ---- 后台续期 ----

func newRenewal(t *testing.T, status int, body string) (*credFixture, *TokenRefresher, *atomicHits, *int, *time.Time) {
	t.Helper()
	f := newCredFixture(t)
	oauth, hits := newRefreshStub(t, status, body)
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	delays := 0
	ref := NewTokenRefresher(f.writer, f.reader, oauth, nil)
	ref.Now = func() time.Time { return clock }
	ref.Delay = func(time.Duration) { delays++ }
	f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1")
	return f, ref, hits, &delays, &clock
}

func TestTokenRefresherDueSelection(t *testing.T) {
	ctx := context.Background()
	t.Run("仅刷新临期账号并按到期排序错峰", func(t *testing.T) {
		f, ref, hits, delays, clock := newRenewal(t, http.StatusOK, `{"access_token":"fresh","expires_in":864000}`)
		soon := clock.Add(2 * time.Hour)   // 临期
		none := (*time.Time)(nil)          // 无到期时间：最急需
		later := clock.Add(48 * time.Hour) // 未临期
		f.seedAccount(t, credAccID+"1", "a1", "r1", timePtr(soon), nil)
		f.seedAccount(t, credAccID+"2", "a2", "r2", none, nil)
		f.seedAccount(t, credAccID+"3", "a3", "r3", timePtr(later), nil)
		outcome, err := ref.RefreshDueAccounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Considered != 2 || outcome.Refreshed != 2 || hits.Get() != 2 {
			t.Fatalf("应只刷新 2 个临期账号: %+v hits=%d", outcome, hits.Get())
		}
		if *delays != 1 {
			t.Fatalf("两个账号之间应错峰 1 次，实际 %d", *delays)
		}
		if a, _, _, _ := f.accountTokens(t, credAccID+"3"); a != "a3" {
			t.Fatal("未临期账号不得被刷新")
		}
	})
	t.Run("特性开关关闭时跳过", func(t *testing.T) {
		f, ref, hits, _, _ := newRenewal(t, http.StatusOK, `{}`)
		f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=0 WHERE Id=1")
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		outcome, err := ref.RefreshDueAccounts(ctx)
		if err != nil || outcome.Considered != 0 || hits.Get() != 0 {
			t.Fatalf("开关关不应刷新: %+v %v hits=%d", outcome, err, hits.Get())
		}
	})
	t.Run("需重新授权的账号跳过", func(t *testing.T) {
		f, ref, hits, _, _ := newRenewal(t, http.StatusOK, `{}`)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET RequiresReauth=1 WHERE Id=?", credAccID)
		if _, err := ref.RefreshDueAccounts(ctx); err != nil {
			t.Fatal(err)
		}
		if hits.Get() != 0 {
			t.Fatal("RequiresReauth 账号不得刷新")
		}
	})
}

func TestTokenRefresherStormGuardAndBackoff(t *testing.T) {
	ctx := context.Background()
	t.Run("短有效期防刷新风暴：30分钟内刷新过且未过期则跳过；已过期不受限", func(t *testing.T) {
		f, ref, hits, _, clock := newRenewal(t, http.StatusOK, `{}`)
		recent := clock.Add(-10 * time.Minute)
		f.seedAccount(t, credAccID+"1", "a1", "r1", timePtr(clock.Add(2*time.Hour)), timePtr(recent))  // 近期刷过且未过期 → 跳过
		f.seedAccount(t, credAccID+"2", "a2", "r2", timePtr(clock.Add(-time.Minute)), timePtr(recent)) // 已过期 → 刷新
		outcome, err := ref.RefreshDueAccounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if outcome.Considered != 1 || hits.Get() != 1 {
			t.Fatalf("应只刷新已过期账号: %+v hits=%d", outcome, hits.Get())
		}
	})
	t.Run("确定性拒绝后退避一小时，到期后重试", func(t *testing.T) {
		f, ref, hits, _, clock := newRenewal(t, http.StatusUnauthorized, `{"error":{"code":"invalid_token"}}`)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		outcome, err := ref.RefreshDueAccounts(ctx)
		if err != nil || outcome.Refreshed != 0 || hits.Get() != 1 {
			t.Fatalf("首轮应尝试并失败: %+v %v hits=%d", outcome, err, hits.Get())
		}
		// 退避期内不再请求。
		outcome, _ = ref.RefreshDueAccounts(ctx)
		if outcome.Considered != 0 || hits.Get() != 1 {
			t.Fatalf("退避期内不应请求: %+v hits=%d", outcome, hits.Get())
		}
		// 退避到期后重试。
		*clock = clock.Add(RenewalFailureBackoff + time.Minute)
		outcome, _ = ref.RefreshDueAccounts(ctx)
		if outcome.Considered != 1 || hits.Get() != 2 {
			t.Fatalf("退避到期应重试: %+v hits=%d", outcome, hits.Get())
		}
	})
	t.Run("403 与 400 退避；5xx 不退避", func(t *testing.T) {
		for _, c := range []struct {
			status  int
			body    string
			backoff bool
		}{{http.StatusForbidden, `{"error":"forbidden"}`, true}, {http.StatusBadRequest, `{"error":"weird"}`, true}, {http.StatusBadGateway, `{}`, false}} {
			f, ref, hits, _, _ := newRenewal(t, c.status, c.body)
			f.seedAccount(t, credAccID, "a", "r", nil, nil)
			_, _ = ref.RefreshDueAccounts(ctx)
			_, _ = ref.RefreshDueAccounts(ctx)
			want := 1
			if !c.backoff {
				want = 2
			}
			if int(hits.Get()) != want {
				t.Fatalf("status=%d: 两轮应命中 %d 次，实际 %d", c.status, want, hits.Get())
			}
		}
	})
	t.Run("锁内重读发现令牌已变则跳过", func(t *testing.T) {
		f, ref, hits, _, _ := newRenewal(t, http.StatusOK, `{"access_token":"fresh","expires_in":864000}`)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		// 调用序列：QueryRow(特性开关) → Query(候选扫描) → QueryRow(锁内重读)。
		// 在锁内重读前模拟实时代理刷新了令牌。
		ref.Reader = &hookDB{DB: f.reader, beforeRowCall: 2, hook: func() {
			f.exec(t, "UPDATE CodexAccounts SET AccessToken='changed-by-live' WHERE Id=?", credAccID)
		}}
		_, err := ref.RefreshDueAccounts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if hits.Get() != 0 {
			t.Fatalf("令牌已变不得打上游，实际 %d 次", hits.Get())
		}
		if a, _, _, _ := f.accountTokens(t, credAccID); a != "changed-by-live" {
			t.Fatalf("应保留实时代理写入的令牌: %q", a)
		}
	})
}

// hookDB 在第 N 次 QueryRowContext 之前触发副作用。
type hookDB struct {
	*sql.DB
	beforeRowCall int
	rows          int
	hook          func()
}

func (h *hookDB) QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row {
	h.rows++
	if h.rows == h.beforeRowCall && h.hook != nil {
		h.hook()
	}
	return h.DB.QueryRowContext(ctx, q, args...)
}
