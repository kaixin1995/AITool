package codex

// G6.2 冷却/恢复/重置额度测试。

import (
	"context"
	"database/sql"
	"net/http"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

func TestParseUsageLimitError(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name   string
		status int
		body   string
		ok     bool
		until  time.Time
	}{
		{"429 resets_at", 429, `{"error":{"type":"usage_limit_reached","resets_at":1800100000}}`, true, time.Unix(1800100000, 0).UTC()},
		{"402 resets_in_seconds", 402, `{"error":{"type":"usage_limit_reached","resets_in_seconds":600}}`, true, now.Add(10 * time.Minute)},
		{"无时间字段→默认30分钟", 429, `{"error":{"type":"usage_limit_reached"}}`, true, now.Add(DefaultCooldown)},
		{"type 忽略大小写", 429, `{"error":{"type":"USAGE_LIMIT_REACHED","resets_in_seconds":60}}`, true, now.Add(time.Minute)},
		{"普通限流不计入", 429, `{"error":{"type":"rate_limit_exceeded","resets_in_seconds":60}}`, false, time.Time{}},
		{"400 不算", 400, `{"error":{"type":"usage_limit_reached"}}`, false, time.Time{}},
		{"500 不算", 500, `{"error":{"type":"usage_limit_reached"}}`, false, time.Time{}},
		{"非 JSON", 429, `not json`, false, time.Time{}},
		{"空体", 429, `  `, false, time.Time{}},
		{"无 error 字段", 429, `{"message":"x"}`, false, time.Time{}},
		{"resets_at 非数字→回退 resets_in_seconds", 429, `{"error":{"type":"usage_limit_reached","resets_at":"soon","resets_in_seconds":30}}`, true, now.Add(30 * time.Second)},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			until, ok := ParseUsageLimitError(c.status, c.body, now)
			if ok != c.ok {
				t.Fatalf("ok: got %v want %v", ok, c.ok)
			}
			if ok && !until.Equal(c.until) {
				t.Fatalf("until: got %v want %v", until, c.until)
			}
		})
	}
}

func newCooldownFixture(t *testing.T, refreshStatus int, refreshBody string) (*credFixture, *CooldownService) {
	t.Helper()
	f := newCredFixture(t)
	oauth, _ := newRefreshStub(t, refreshStatus, refreshBody)
	svc := &CooldownService{Writer: f.writer, Reader: f.reader, OAuth: oauth, Now: time.Now}
	return f, svc
}

func TestTryApplyCooldownFromError(t *testing.T) {
	ctx := context.Background()
	body := `{"error":{"type":"usage_limit_reached","resets_in_seconds":600}}`
	t.Run("命中→标记冷却并禁用站点", func(t *testing.T) {
		f, svc := newCooldownFixture(t, 200, `{}`)
		f.seedSite(t, credSiteID, "a", true)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		hit, err := svc.TryApplyCooldownFromError(ctx, 429, body, credSiteID)
		if err != nil || !hit {
			t.Fatalf("应命中: %v %v", hit, err)
		}
		var cooling int
		var until sql.NullString
		_ = f.reader.QueryRow("SELECT IsQuotaCooling, QuotaCoolingUntil FROM CodexAccounts WHERE Id=?", credAccID).Scan(&cooling, &until)
		if cooling != 1 || !until.Valid {
			t.Fatal("应标记冷却")
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 0 {
			t.Fatal("应禁用站点")
		}
		// 冷却时间可被解析回时刻（datetime 读回口径）。
		parsed, err := domain.ParseDbStoredText(until.String)
		if err != nil || time.Since(parsed.Time) > time.Hour || parsed.Time.Before(time.Now()) {
			t.Fatalf("冷却时间解析异常: %v %v", parsed.Time, err)
		}
	})
	t.Run("普通限流不命中", func(t *testing.T) {
		f, svc := newCooldownFixture(t, 200, `{}`)
		f.seedSite(t, credSiteID, "a", true)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		hit, err := svc.TryApplyCooldownFromError(ctx, 429, `{"error":{"type":"rate_limit_exceeded"}}`, credSiteID)
		if err != nil || hit {
			t.Fatalf("不应命中: %v %v", hit, err)
		}
	})
	t.Run("无账号 false", func(t *testing.T) {
		_, svc := newCooldownFixture(t, 200, `{}`)
		hit, err := svc.TryApplyCooldownFromError(ctx, 429, body, credSiteID)
		if err != nil || hit {
			t.Fatalf("无账号应 false: %v %v", hit, err)
		}
	})
}

func TestCooldownReset(t *testing.T) {
	ctx := context.Background()
	t.Run("清冷却并恢复仍启用账号的站点，且刷新令牌", func(t *testing.T) {
		f, svc := newCooldownFixture(t, http.StatusOK, `{"access_token":"reset-fresh","expires_in":3600}`)
		f.seedSite(t, credSiteID, "a", false)
		f.seedAccount(t, credAccID, "stale", "r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1, QuotaCoolingUntil=? WHERE Id=?", domain.FormatDbTime(time.Now().Add(time.Hour)), credAccID)
		res, err := svc.Reset(ctx, credAccID)
		if err != nil || !res.Completed {
			t.Fatalf("重置应完成: %+v %v", res, err)
		}
		var cooling int
		var until sql.NullString
		_ = f.reader.QueryRow("SELECT IsQuotaCooling, QuotaCoolingUntil FROM CodexAccounts WHERE Id=?", credAccID).Scan(&cooling, &until)
		if cooling != 0 || until.Valid {
			t.Fatal("应清除冷却标记")
		}
		if a, _, _, _ := f.accountTokens(t, credAccID); a != "reset-fresh" {
			t.Fatalf("应刷新令牌: %q", a)
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 1 {
			t.Fatal("账号启用时应恢复站点路由")
		}
	})
	t.Run("账号已禁用：不改启用态、不恢复站点", func(t *testing.T) {
		f, svc := newCooldownFixture(t, http.StatusOK, `{"access_token":"x","expires_in":3600}`)
		f.seedSite(t, credSiteID, "a", false)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1, IsEnabled=0, ManuallyDisabled=1 WHERE Id=?", credAccID)
		res, err := svc.Reset(ctx, credAccID)
		if err != nil || !res.Completed {
			t.Fatalf("重置应完成: %+v %v", res, err)
		}
		var enabled, cooling int
		_ = f.reader.QueryRow("SELECT IsEnabled, IsQuotaCooling FROM CodexAccounts WHERE Id=?", credAccID).Scan(&enabled, &cooling)
		if enabled != 0 || cooling != 0 {
			t.Fatalf("应保持禁用并清冷却: enabled=%d cooling=%d", enabled, cooling)
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 0 {
			t.Fatal("禁用账号不得恢复站点")
		}
	})
	t.Run("刷新被拒仍清冷却（令牌不动）", func(t *testing.T) {
		f, svc := newCooldownFixture(t, http.StatusBadRequest, `{"error":"invalid_grant"}`)
		f.seedSite(t, credSiteID, "a", true)
		f.seedAccount(t, credAccID, "stale", "bad-r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1 WHERE Id=?", credAccID)
		res, err := svc.Reset(ctx, credAccID)
		if err != nil || !res.Completed {
			t.Fatalf("刷新失败不应阻断清冷却: %+v %v", res, err)
		}
		if a, _, _, _ := f.accountTokens(t, credAccID); a != "stale" {
			t.Fatalf("刷新失败令牌应不变: %q", a)
		}
	})
	t.Run("部分凭据：无 access_token 仍落 refresh/id", func(t *testing.T) {
		f, svc := newCooldownFixture(t, http.StatusOK, `{"refresh_token":"new-r","id_token":"new-i"}`)
		f.seedSite(t, credSiteID, "stale", true)
		f.seedAccount(t, credAccID, "stale", "old-r", nil, nil)
		if _, err := svc.Reset(ctx, credAccID); err != nil {
			t.Fatal(err)
		}
		a, r, _, _ := f.accountTokens(t, credAccID)
		if a != "stale" || r != "new-r" {
			t.Fatalf("应保留 access、更新 refresh: a=%q r=%q", a, r)
		}
	})
	t.Run("落盘超时→读库确认未完成步骤", func(t *testing.T) {
		f, svc := newCooldownFixture(t, 200, `{}`)
		zero := time.Duration(0)
		svc.LocalPersistTimeout = &zero
		f.seedSite(t, credSiteID, "a", false)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1 WHERE Id=?", credAccID)
		res, err := svc.Reset(ctx, credAccID)
		if err != nil {
			t.Fatalf("超时不应上抛: %v", err)
		}
		if res.Completed || res.UnconfirmedStep != "清除冷却标记" {
			t.Fatalf("应报告未确认清冷却: %+v", res)
		}
	})
	t.Run("账号不存在", func(t *testing.T) {
		_, svc := newCooldownFixture(t, 200, `{}`)
		if _, err := svc.Reset(ctx, "ffffffff-ffff-ffff-ffff-ffffffffffff"); err == nil {
			t.Fatal("应报错")
		}
	})
}

func TestRecoverDueCooling(t *testing.T) {
	ctx := context.Background()
	t.Run("到期恢复并恢复站点；未到期不动", func(t *testing.T) {
		f := newCredFixture(t)
		f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1")
		f.seedSite(t, credSiteID, "a", false)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		f.seedAccount(t, credAccID2, "a2", "r2", nil, nil)
		now := time.Now()
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1, QuotaCoolingUntil=? WHERE Id=?", domain.FormatDbTime(now.Add(-time.Minute)), credAccID)
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1, QuotaCoolingUntil=? WHERE Id=?", domain.FormatDbTime(now.Add(time.Hour)), credAccID2)
		n, err := RecoverDueCooling(ctx, f.writer, f.reader, now, nil)
		if err != nil || n != 1 {
			t.Fatalf("应恢复 1 个: n=%d err=%v", n, err)
		}
		var cooling, cooling2 int
		_ = f.reader.QueryRow("SELECT IsQuotaCooling FROM CodexAccounts WHERE Id=?", credAccID).Scan(&cooling)
		_ = f.reader.QueryRow("SELECT IsQuotaCooling FROM CodexAccounts WHERE Id=?", credAccID2).Scan(&cooling2)
		if cooling != 0 || cooling2 != 1 {
			t.Fatalf("到期应恢复、未到期不动: %d %d", cooling, cooling2)
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 1 {
			t.Fatal("仍启用的账号应恢复站点")
		}
	})
	t.Run("手动禁用的账号不恢复站点", func(t *testing.T) {
		f := newCredFixture(t)
		f.exec(t, "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1")
		f.seedSite(t, credSiteID, "a", false)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		now := time.Now()
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1, QuotaCoolingUntil=?, ManuallyDisabled=1, IsEnabled=0 WHERE Id=?", domain.FormatDbTime(now.Add(-time.Minute)), credAccID)
		if _, err := RecoverDueCooling(ctx, f.writer, f.reader, now, nil); err != nil {
			t.Fatal(err)
		}
		var siteEnabled int
		_ = f.reader.QueryRow("SELECT IsEnabled FROM Sites WHERE Id=?", credSiteID).Scan(&siteEnabled)
		if siteEnabled != 0 {
			t.Fatal("手动禁用的账号不得恢复站点")
		}
	})
	t.Run("总开关关闭时跳过", func(t *testing.T) {
		f := newCredFixture(t)
		f.seedAccount(t, credAccID, "a", "r", nil, nil)
		now := time.Now()
		f.exec(t, "UPDATE CodexAccounts SET IsQuotaCooling=1, QuotaCoolingUntil=? WHERE Id=?", domain.FormatDbTime(now.Add(-time.Minute)), credAccID)
		n, err := RecoverDueCooling(ctx, f.writer, f.reader, now, nil)
		if err != nil || n != 0 {
			t.Fatalf("开关关应跳过: n=%d err=%v", n, err)
		}
	})
}

func TestResetCredits(t *testing.T) {
	ctx := context.Background()
	account := &domain.CodexAccount{AccessToken: strPtr("tok"), AccountId: strPtr("ws-1")}
	t.Run("解析可用额度", func(t *testing.T) {
		srv := newJSONServer(t, http.StatusOK, `{"available_count":2,"credits":[
			{"id":"c1","status":"available","reset_type":"codex_rate_limits","expires_at":1800100000,"granted_at":1800000000},
			{"id":"c2","status":"used","reset_type":"codex_rate_limits","expires_at":1800100000},
			{"id":"c3","status":"available","reset_type":"other","expires_at":1800100000},
			{"id":"c4","status":"available","reset_type":"codex_rate_limits"},
			{"status":"available","reset_type":"codex_rate_limits","expires_at":"1800200000"}
		]}`, nil)
		svc := &ResetCreditsService{QueryEndpoint: srv.URL, HTTP: srv.Client()}
		info := svc.Query(ctx, account)
		if !info.Success || info.AvailableCount != 2 || len(info.Credits) != 2 {
			t.Fatalf("解析错误: %+v", info)
		}
		if info.Credits[0].ID != "c1" || info.Credits[0].ExpiresAt.Unix() != 1800100000 || info.Credits[0].GrantedAt.Unix() != 1800000000 {
			t.Fatalf("额度条目错误: %+v", info.Credits[0])
		}
		if info.Credits[1].ID == "" || info.Credits[1].ExpiresAt.Unix() != 1800200000 {
			t.Fatalf("缺 id 应生成、数字字符串 expires_at 应解析: %+v", info.Credits[1])
		}
	})
	t.Run("无 token / 非 2xx", func(t *testing.T) {
		svc := &ResetCreditsService{}
		if info := svc.Query(ctx, &domain.CodexAccount{}); info.Success || info.Error == "" {
			t.Fatal("无 token 应报错")
		}
		srv := newJSONServer(t, http.StatusForbidden, `denied`, nil)
		svc = &ResetCreditsService{QueryEndpoint: srv.URL, HTTP: srv.Client()}
		if info := svc.Query(ctx, account); info.Success || info.Error != "HTTP 403: denied" {
			t.Fatalf("非 2xx: %+v", info)
		}
	})
	t.Run("消费成功与失败", func(t *testing.T) {
		srv := newJSONServer(t, http.StatusOK, `{}`, nil)
		svc := &ResetCreditsService{ConsumeEndpoint: srv.URL, HTTP: srv.Client()}
		if ok, e := svc.Consume(ctx, account, "rr-1"); !ok || e != "" {
			t.Fatalf("应成功: %v %q", ok, e)
		}
		srv4xx := newJSONServer(t, http.StatusBadRequest, `bad`, nil)
		svc = &ResetCreditsService{ConsumeEndpoint: srv4xx.URL, HTTP: srv4xx.Client()}
		if ok, e := svc.Consume(ctx, account, "rr-1"); ok || e == "" {
			t.Fatalf("应失败: %v %q", ok, e)
		}
	})
}
