package codex

// G6.2 额度查询服务测试：缓存/single-flight/401 恢复链/两列持久化/自动禁用/启停路径。

import (
	"context"
	"database/sql"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

func newQuota(t *testing.T, usageStatus int, usageBody string) (*credFixture, *QuotaService, *atomicHits, *time.Time) {
	t.Helper()
	f := newCredFixture(t)
	f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1, CodexAutoDisableThresholdPercent=95 WHERE Id=1")
	oauth, _ := newRefreshStub(t, http.StatusOK, `{"access_token":"fresh","expires_in":3600}`)
	hits := &atomicHits{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.n.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(usageStatus)
		_, _ = w.Write([]byte(usageBody))
	}))
	t.Cleanup(srv.Close)
	clock := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	invalidator := &oauthcore.InvalidationService{Writer: f.writer}
	refresher := &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
	svc := NewQuotaService(f.writer, f.reader, stubVersions{version: "0.153.3", userAgent: "Codex Desktop/0.153.3 (x)"}, refresher, invalidator,
		oauthcore.NewStateWriter(f.writer, f.reader), nil)
	svc.Endpoint = srv.URL + "/wham/usage"
	svc.HTTP = srv.Client()
	svc.Now = func() time.Time { return clock }
	return f, svc, hits, &clock
}

const usageBody = `{"plan_type":"pro","rate_limit":{"allowed":true,"limit_reached":false,"primary_window":{"used_percent":42.5,"limit_window_seconds":18000,"reset_at":1800100000},"secondary_window":{"used_percent":10,"limit_window_seconds":604800,"reset_at":1800200000}}}`

func TestQuotaQueryCacheAndParse(t *testing.T) {
	ctx := context.Background()
	f, svc, hits, clock := newQuota(t, http.StatusOK, usageBody)
	f.seedSite(t, credSiteID, "a", true)
	f.seedAccount(t, credAccID, "a", "r", nil, nil)

	info, err := svc.Query(ctx, credAccID, false)
	if err != nil || !info.Success || hits.Get() != 1 {
		t.Fatalf("首查失败: %v %+v hits=%d", err, info, hits.Get())
	}
	if info.PlanType != "Pro" || len(info.Windows) != 2 || info.FiveHourUsed == nil || *info.FiveHourUsed != 42.5 || info.WeeklyUsed == nil || *info.WeeklyUsed != 10 {
		t.Fatalf("解析错误: %+v", info)
	}
	// 持久化两列。
	var raw sql.NullString
	var checked sql.NullString
	_ = f.reader.QueryRow("SELECT LastQuotaRawJson, LastQuotaCheckedAt FROM CodexAccounts WHERE Id=?", credAccID).Scan(&raw, &checked)
	if raw.String != usageBody || !checked.Valid {
		t.Fatal("应持久化原始响应与检查时间")
	}
	// 非强制：命中 30s 缓存不打上游。
	if _, err := svc.Query(ctx, credAccID, false); err != nil || hits.Get() != 1 {
		t.Fatalf("应命中缓存: %v hits=%d", err, hits.Get())
	}
	// 强制刷新绕过缓存。
	if _, err := svc.Query(ctx, credAccID, true); err != nil || hits.Get() != 2 {
		t.Fatalf("强制刷新应打上游: %v hits=%d", err, hits.Get())
	}
	// 缓存到期后重新请求。
	*clock = clock.Add(QuotaResultCacheTtl + time.Second)
	_, _ = svc.Query(ctx, credAccID, false)
	if hits.Get() != 3 {
		t.Fatalf("到期应重新请求 hits=%d", hits.Get())
	}
	// 账号不存在。
	if info, err := svc.Query(ctx, "ffffffff-ffff-ffff-ffff-ffffffffffff", false); err != nil || info.Success || info.Error != "账号不存在" {
		t.Fatalf("账号不存在: %v %+v", err, info)
	}
}

func TestParseCachedQuota(t *testing.T) {
	if ParseCachedQuota("  ", nil) != nil {
		t.Fatal("空应返回 nil")
	}
	info := ParseCachedQuota(usageBody, nil)
	if info == nil || !info.Success || len(info.Windows) != 2 {
		t.Fatalf("解析缓存失败: %+v", info)
	}
	for _, w := range info.Windows {
		if w.ResetAtUTC != nil {
			t.Fatal("无观测时刻时重置时间应置空")
		}
	}
	observed := time.Unix(1_800_000_000, 0)
	info = ParseCachedQuota(usageBody, &observed)
	if info.Windows[0].ResetAtUTC == nil || info.Windows[0].ResetAtUTC.Unix() != 1800100000 {
		t.Fatalf("有观测时刻应保留绝对重置时间: %+v", info.Windows[0])
	}
	// 未知形态：窗口为空 → Success=false。
	if info = ParseCachedQuota(`{"items":[]}`, nil); info == nil || info.Success {
		t.Fatal("无窗口应为失败")
	}
}

func TestQuota401Recovery(t *testing.T) {
	ctx := context.Background()
	t.Run("401→刷新一次→重试成功", func(t *testing.T) {
		f, svc, _, _ := newQuota(t, http.StatusOK, usageBody)
		f.seedAccount(t, credAccID, "stale", "r", nil, nil)
		var calls atomic.Int32
		svc.HTTP = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			calls.Add(1)
			// 第一次 401（旧令牌），刷新后带新令牌重试成功。
			if r.Header.Get("Authorization") == "Bearer stale" {
				return jsonResp(http.StatusUnauthorized, `{"error":"unauthorized"}`), nil
			}
			return jsonResp(http.StatusOK, usageBody), nil
		})}
		info, err := svc.Query(ctx, credAccID, true)
		if err != nil || !info.Success || calls.Load() != 2 {
			t.Fatalf("应刷新后重试成功: %v %+v calls=%d", err, info, calls.Load())
		}
		if a, _, _, _ := f.accountTokens(t, credAccID); a != "fresh" {
			t.Fatalf("库内令牌应已刷新: %q", a)
		}
	})
	t.Run("401且刷新被拒→失效账号并清缓存", func(t *testing.T) {
		f := newCredFixture(t)
		f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1")
		oauth, _ := newRefreshStub(t, http.StatusBadRequest, `{"error":"invalid_grant"}`)
		hits := &atomicHits{}
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.n.Add(1)
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"unauthorized"}`))
		}))
		t.Cleanup(srv.Close)
		invalidator := &oauthcore.InvalidationService{Writer: f.writer}
		svc := NewQuotaService(f.writer, f.reader, nil, &CredentialRefresher{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now},
			invalidator, oauthcore.NewStateWriter(f.writer, f.reader), nil)
		svc.Endpoint = srv.URL
		svc.HTTP = srv.Client()
		svc.Now = time.Now
		f.seedSite(t, credSiteID, "stale", true)
		f.seedAccount(t, credAccID, "stale", "bad-r", nil, nil)
		info, err := svc.Query(ctx, credAccID, true)
		if err != nil || info.Success || !info.UpstreamUnauthorized {
			t.Fatalf("应 401 失败: %v %+v", err, info)
		}
		var reauth int
		_ = f.reader.QueryRow("SELECT RequiresReauth FROM CodexAccounts WHERE Id=?", credAccID).Scan(&reauth)
		if reauth != 1 {
			t.Fatal("刷新被拒应失效账号")
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 0 {
			t.Fatal("失效应联动禁用站点")
		}
		// 401 不缓存：再查仍打上游。
		_, _ = svc.Query(ctx, credAccID, false)
		if hits.Get() != 2 {
			t.Fatalf("401 结果不得缓存 hits=%d", hits.Get())
		}
	})
	t.Run("401且无 refresh_token→失效不刷新", func(t *testing.T) {
		f, svc, _, _ := newQuota(t, http.StatusUnauthorized, `{}`)
		f.seedAccount(t, credAccID, "stale", "", nil, nil)
		info, err := svc.Query(ctx, credAccID, true)
		if err != nil || info.Success || !info.UpstreamUnauthorized {
			t.Fatalf("应 401: %v %+v", err, info)
		}
		var reauth int
		_ = f.reader.QueryRow("SELECT RequiresReauth FROM CodexAccounts WHERE Id=?", credAccID).Scan(&reauth)
		if reauth != 1 {
			t.Fatal("无 refresh_token 的 401 应直接失效")
		}
	})
	t.Run("无 access_token", func(t *testing.T) {
		f, svc, hits, _ := newQuota(t, http.StatusOK, usageBody)
		f.seedAccount(t, credAccID, "", "r", nil, nil)
		info, err := svc.Query(ctx, credAccID, true)
		if err != nil || info.Success || info.Error != "账号无 access_token" || hits.Get() != 0 {
			t.Fatalf("应直接返回: %v %+v", err, info)
		}
	})
}

func TestQuotaPersistOnlyTwoColumns(t *testing.T) {
	// account 为旧快照（AccessToken 旧），库内已被后台刷新为新值：持久化不得回滚令牌。
	ctx := context.Background()
	f, svc, _, _ := newQuota(t, http.StatusOK, usageBody)
	f.seedAccount(t, credAccID, "new-token", "r", nil, nil)
	stale := &domain.CodexAccount{Id: credAccID, LinkedSiteId: credSiteID, AccessToken: strPtr("old-token")}
	info, err := svc.QueryAccount(ctx, stale, true)
	if err != nil || !info.Success {
		t.Fatalf("查询失败: %v %+v", err, info)
	}
	if a, _, _, _ := f.accountTokens(t, credAccID); a != "new-token" {
		t.Fatalf("持久化不得回滚令牌: %q", a)
	}
}

func TestQuotaAutoDisableThreshold(t *testing.T) {
	ctx := context.Background()
	for _, c := range []struct {
		name     string
		body     string
		disabled bool
	}{
		{"达到阈值→禁用并同步站点", `{"rate_limit":{"primary_window":{"used_percent":96,"limit_window_seconds":18000}}}`, true},
		{"低于阈值→不禁用", `{"rate_limit":{"primary_window":{"used_percent":50,"limit_window_seconds":18000}}}`, false},
		{"无窗口→不禁用", `{"items":[]}`, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			f, svc, _, _ := newQuota(t, http.StatusOK, c.body)
			f.seedSite(t, credSiteID, "a", true)
			f.seedAccount(t, credAccID, "a", "r", nil, nil)
			if _, err := svc.Query(ctx, credAccID, true); err != nil {
				t.Fatal(err)
			}
			var enabled, siteEnabled int
			_ = f.reader.QueryRow("SELECT IsEnabled FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled)
			_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
			want := 1
			if c.disabled {
				want = 0
			}
			if enabled != want || siteEnabled != want {
				t.Fatalf("账号/站点启停错误: account=%d site=%d want=%d", enabled, siteEnabled, want)
			}
		})
	}
}

func TestQuotaSetEnabledPaths(t *testing.T) {
	ctx := context.Background()
	t.Run("feature-toggle-on 清除特性禁用并启用", func(t *testing.T) {
		f, svc, _, _ := newQuota(t, http.StatusOK, usageBody)
		f.seedSite(t, credSiteID, "a", false)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET IsEnabled=0, DisabledByFeatureToggle=1 WHERE Id=?", credAccID)
		svc.SetEnabled(ctx, &domain.CodexAccount{Id: credAccID, LinkedSiteId: credSiteID}, true, "feature-toggle-on")
		var enabled, byFeature, siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled, DisabledByFeatureToggle FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled, &byFeature)
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if enabled != 1 || byFeature != 0 || siteEnabled != 1 {
			t.Fatalf("应启用并清除标记: %d %d %d", enabled, byFeature, siteEnabled)
		}
	})
	t.Run("quota-recovered 不越过手动禁用", func(t *testing.T) {
		f, svc, _, _ := newQuota(t, http.StatusOK, usageBody)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET IsEnabled=0, ManuallyDisabled=1 WHERE Id=?", credAccID)
		svc.SetEnabled(ctx, &domain.CodexAccount{Id: credAccID}, true, "quota-recovered")
		var enabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled)
		if enabled != 0 {
			t.Fatal("手动禁用的账号不得被配额恢复启用")
		}
	})
	t.Run("feature-toggle-off 记录原启用态并禁用站点", func(t *testing.T) {
		f, svc, _, _ := newQuota(t, http.StatusOK, usageBody)
		f.seedSite(t, credSiteID, "a", true)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		svc.SetEnabled(ctx, &domain.CodexAccount{Id: credAccID, LinkedSiteId: credSiteID, IsEnabled: true}, false, "feature-toggle-off")
		var enabled, byFeature, siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled, DisabledByFeatureToggle FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled, &byFeature)
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if enabled != 0 || byFeature != 1 || siteEnabled != 0 {
			t.Fatalf("应禁用并标记: %d %d %d", enabled, byFeature, siteEnabled)
		}
	})
	t.Run("ApplyFeatureToggle 关→全禁用标记；开→恢复", func(t *testing.T) {
		f, svc, _, _ := newQuota(t, http.StatusOK, usageBody)
		f.seedSite(t, credSiteID, "a", true)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		if err := svc.ApplyFeatureToggle(ctx, false); err != nil {
			t.Fatal(err)
		}
		var enabled, byFeature int
		_ = f.reader.QueryRow("SELECT IsEnabled, DisabledByFeatureToggle FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled, &byFeature)
		if enabled != 0 || byFeature != 1 {
			t.Fatalf("关后应禁用并标记: %d %d", enabled, byFeature)
		}
		if err := svc.ApplyFeatureToggle(ctx, true); err != nil {
			t.Fatal(err)
		}
		_ = f.reader.QueryRow("SELECT IsEnabled, DisabledByFeatureToggle FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled, &byFeature)
		if enabled != 1 || byFeature != 0 {
			t.Fatalf("开后应恢复: %d %d", enabled, byFeature)
		}
	})
}

// ---- HTTP 桩辅助 ----

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// jsonResp 构造 JSON 响应。
func jsonResp(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}
