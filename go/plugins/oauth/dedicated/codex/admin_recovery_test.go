package codex

// 1:1 搬运 .NET CodexCredentialRecoveryTests（6 组）与 CodexResetQuotaPartialTests（1 组）：
// 编辑 refresh_token / 手动刷新 / 重新登录对「需重新授权」账号的恢复语义，以及不得覆盖其它禁用原因。

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/mvcbind"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
)

// seedRecovery 对齐 SeedAsync：停用站点 + 过期账号（RequiresReauth，可选手动禁用 / 冷却）+ 总开关。
func seedRecovery(t *testing.T, f *adminFixture, manual, cooling, featureEnabled bool) (acctID, siteID string) {
	t.Helper()
	siteID = newGUIDD()
	acctID = newGUIDD()
	f.exec(`INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
		SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt)
		VALUES (?, 'Codex', 'https://example.com', 'standard-root', 'old-access', 'Responses', 'None', 0, 0, 0, 1, ?)`,
		siteID, domain.FormatDbTime(time.Now()))
	f.exec(`INSERT INTO CodexAccounts (Id, DisplayName, IsDisplayNameCustom, AccessToken, RefreshToken, LastRefreshAt, LinkedSiteId,
		IsEnabled, RequiresReauth, DisabledByFeatureToggle, ManuallyDisabled, IsQuotaCooling, CreatedAt)
		VALUES (?, 'Codex', 0, 'old-access', 'old-refresh', ?, ?, 0, 1, 0, ?, ?, ?)`,
		acctID, domain.FormatDbTime(time.Now().Add(-time.Hour)), siteID, boolToInt(manual), boolToInt(cooling), domain.FormatDbTime(time.Now()))
	f.exec("UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=? WHERE Id=1", boolToInt(featureEnabled))
	return acctID, siteID
}

// stubOAuth 对齐 StubOAuth(access)：refresh 返回 access（nil = 上游拒绝）；rotated-refresh；3600s。
func stubOAuth(f *adminFixture, access *string) {
	f.ts.handler = func(r *http.Request) (int, string) {
		if r.PostForm.Get("grant_type") == "refresh_token" {
			if access == nil {
				return http.StatusBadRequest, `{"error":"invalid_grant"}`
			}
			return http.StatusOK, fmt.Sprintf(`{"access_token":%q,"refresh_token":"rotated-refresh","expires_in":3600}`, *access)
		}
		return http.StatusOK, f.ts.body
	}
}

// stubLoginOAuth 对齐 LoginOAuth(workspace, email)：授权码交换返回带 email / chatgpt_account_id 的 id_token。
func stubLoginOAuth(f *adminFixture, workspace, email string) {
	f.ts.body = `{"access_token":"new-access","refresh_token":"new-refresh","id_token":"` +
		makeJWT(`{"email":"`+email+`","https://api.openai.com/auth":{"chatgpt_account_id":"`+workspace+`"}}`) + `","expires_in":3600}`
}

func reauthorize(t *testing.T, f *adminFixture, acctID string, displayName string) int {
	t.Helper()
	_, body := f.call("POST", "/api/admin/oauth/start-oauth", "application/json", `{"reauthorizeAccountId":"`+acctID+`"}`)
	state := decodeBody(t, body)["state"].(string)
	req := `{"callbackUrl":"http://localhost/callback?code=test&state=` + state + `"`
	if displayName != "" {
		req += `,"displayName":"` + displayName + `"`
	}
	req += `}`
	status, _ := f.call("POST", "/api/admin/oauth/complete-oauth", "application/json", req)
	return status
}

func strp(s string) *string { return &s }

func TestRecoveryReauthorizeUpdatesOnlyMatchingExistingAccount(t *testing.T) {
	for _, c := range []struct{ workspace, email string }{
		{"workspace", "member@example.com"},
		{"wrong-workspace", "member@example.com"},
		{"workspace", "other@example.com"},
	} {
		matches := c.workspace == "workspace" && c.email == "member@example.com"
		f := newAdminFixture(t)
		acctID, siteID := seedRecovery(t, f, false, false, true)
		f.exec("UPDATE CodexAccounts SET AccountId='workspace', Email='member@example.com' WHERE Id=?", acctID)
		stubLoginOAuth(f, c.workspace, c.email)
		status := reauthorize(t, f, acctID, "must-not-rename")
		want := http.StatusBadRequest
		if matches {
			want = http.StatusOK
		}
		if status != want {
			t.Fatalf("%+v: status=%d want %d", c, status, want)
		}
		acct, site := f.account(acctID), f.site(siteID)
		wantToken := "old-access"
		if matches {
			wantToken = "new-access"
		}
		if acct.DisplayName != "Codex" || derefPtr(acct.AccessToken) != wantToken || site.ApiKey != wantToken || f.count("CodexAccounts", "") != 1 {
			t.Fatalf("%+v: display=%q access=%q siteKey=%q count=%d", c, acct.DisplayName, derefPtr(acct.AccessToken), site.ApiKey, f.count("CodexAccounts", ""))
		}
	}
}

func TestRecoveryReauthorizationPreservesManualCoolingAndGlobalDisable(t *testing.T) {
	for _, c := range []struct{ manual, cooling, featureEnabled bool }{
		{true, false, true}, {false, true, true}, {false, false, false},
	} {
		f := newAdminFixture(t)
		acctID, siteID := seedRecovery(t, f, c.manual, c.cooling, c.featureEnabled)
		f.exec("UPDATE CodexAccounts SET AccountId='workspace', Email='member@example.com' WHERE Id=?", acctID)
		stubLoginOAuth(f, "workspace", "member@example.com")
		if status := reauthorize(t, f, acctID, ""); status != http.StatusOK {
			t.Fatalf("%+v: status=%d", c, status)
		}
		acct, site := f.account(acctID), f.site(siteID)
		if acct.RequiresReauth || acct.IsEnabled || acct.ManuallyDisabled != c.manual || acct.IsQuotaCooling != c.cooling || site.IsEnabled {
			t.Fatalf("%+v: requiresReauth=%v enabled=%v manual=%v cooling=%v site=%v", c,
				acct.RequiresReauth, acct.IsEnabled, acct.ManuallyDisabled, acct.IsQuotaCooling, site.IsEnabled)
		}
	}
}

func TestRecoveryEditingRefreshTokenRecoversExpiredAccount(t *testing.T) {
	for _, c := range []struct {
		manual, cooling, featureEnabled, expectedEnabled bool
	}{
		{false, false, true, true}, {true, false, true, false}, {false, true, true, false}, {false, false, false, false},
	} {
		f := newAdminFixture(t)
		acctID, siteID := seedRecovery(t, f, c.manual, c.cooling, c.featureEnabled)
		old := f.account(acctID)
		oldSnapshot := oauthcore.NewCredentialSnapshot("codex", acctID, siteID, "old-access", old.RefreshToken, &old.LastRefreshAt.Time, nil)
		stubOAuth(f, strp("new-access"))
		status, body := f.call("PUT", "/api/admin/oauth/accounts/"+acctID, "application/json",
			`{"displayName":"Codex","refreshToken":"replacement"}`)
		if status != http.StatusOK {
			t.Fatalf("%+v: status=%d body=%s", c, status, body)
		}
		acct, site := f.account(acctID), f.site(siteID)
		if acct.RequiresReauth || acct.IsEnabled != c.expectedEnabled || acct.ManuallyDisabled != c.manual || acct.IsQuotaCooling != c.cooling ||
			acct.DisabledByFeatureToggle != !c.featureEnabled || derefPtr(acct.AccessToken) != "new-access" ||
			derefPtr(acct.RefreshToken) != "rotated-refresh" || site.ApiKey != "new-access" || site.IsEnabled != c.expectedEnabled {
			t.Fatalf("%+v: acct=%+v site=%+v", c, acct, site)
		}
		// 过期凭证的迟到 401 不得使新凭证失效。
		if err := (&oauthcore.InvalidationService{Writer: f.writer}).Invalidate(context.Background(), "old-access", oldSnapshot); err != nil {
			t.Fatal(err)
		}
		if f.account(acctID).RequiresReauth {
			t.Fatalf("%+v: 迟到 401 不应使新凭证失效", c)
		}
	}
}

func TestRecoveryEditingDoesNotRecoverWhenRefreshFails(t *testing.T) {
	for _, fail := range []bool{true, false} {
		f := newAdminFixture(t)
		acctID, siteID := seedRecovery(t, f, false, false, true)
		var access *string
		if !fail {
			access = strp("")
		}
		stubOAuth(f, access)
		status, body := f.call("PUT", "/api/admin/oauth/accounts/"+acctID, "application/json",
			`{"displayName":"Codex","refreshToken":"replacement"}`)
		if status != http.StatusOK {
			t.Fatalf("fail=%v: status=%d body=%s", fail, status, body)
		}
		acct, site := f.account(acctID), f.site(siteID)
		if !acct.RequiresReauth || acct.IsEnabled || site.IsEnabled {
			t.Fatalf("fail=%v: requiresReauth=%v enabled=%v site=%v", fail, acct.RequiresReauth, acct.IsEnabled, site.IsEnabled)
		}
	}
}

func TestRecoveryManualRefreshRecoversExpiredAccount(t *testing.T) {
	f := newAdminFixture(t)
	acctID, siteID := seedRecovery(t, f, false, false, true)
	stubOAuth(f, strp("new-access"))
	status, body := f.call("POST", "/api/admin/oauth/accounts/"+acctID+"/refresh-token", "", "")
	if status != http.StatusOK {
		t.Fatalf("status=%d body=%s", status, body)
	}
	acct, site := f.account(acctID), f.site(siteID)
	if acct.RequiresReauth || !acct.IsEnabled || !site.IsEnabled {
		t.Fatalf("requiresReauth=%v enabled=%v site=%v", acct.RequiresReauth, acct.IsEnabled, site.IsEnabled)
	}
}

func TestRecoverySiteSyncFailurePreservesRotatedCredentials(t *testing.T) {
	f := newAdminFixture(t)
	acctID, siteID := seedRecovery(t, f, false, false, true)
	f.exec("CREATE TRIGGER reject_site_sync BEFORE UPDATE OF ApiKey ON Sites BEGIN SELECT RAISE(ABORT, 'site sync failed'); END")
	stubOAuth(f, strp("new-access"))
	status, body := f.call("PUT", "/api/admin/oauth/accounts/"+acctID, "application/json",
		`{"displayName":"Codex","refreshToken":"replacement"}`)
	if status != http.StatusOK || !strings.Contains(decodeBody(t, body)["message"].(string), "同步未完成") {
		t.Fatalf("status=%d body=%s", status, body)
	}
	acct, site := f.account(acctID), f.site(siteID)
	if derefPtr(acct.AccessToken) != "new-access" || derefPtr(acct.RefreshToken) != "rotated-refresh" || !acct.RequiresReauth ||
		acct.IsEnabled || site.IsEnabled || site.ApiKey != "old-access" {
		t.Fatalf("acct=%+v site=%+v", acct, site)
	}
}

// TestRecoveryResetReturnsCompletedStatusAndActionableMessage 对齐 CodexResetQuotaPartialTests：
// 重置端点的两种响应体（完成 / 未完成）。
func TestRecoveryResetReturnsCompletedStatusAndActionableMessage(t *testing.T) {
	got := jsonOf(t, resetQuotaBody(QuotaResetResult{Completed: true, CoolingCleared: true}))
	if got != `{"message":"已重置","completed":true}` {
		t.Fatalf("完成响应: %s", got)
	}
	got = jsonOf(t, resetQuotaBody(QuotaResetResult{CoolingCleared: true, UnconfirmedStep: "恢复站点路由"}))
	if !strings.Contains(got, `"completed":false,"coolingCleared":true,"unconfirmedStep":"恢复站点路由"`) || !strings.Contains(got, "重试") {
		t.Fatalf("未完成响应: %s", got)
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	w := httptest.NewRecorder()
	mvcbind.WriteJSON(w, http.StatusOK, mvcbind.JSONContentType, v)
	return w.Body.String()
}
