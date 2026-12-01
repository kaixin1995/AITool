package kimi

import (
	"context"
	"encoding/json"
	"net/url"
	"strings"
	"testing"
)

func TestKimiAdminExtraFrontendRoutes(t *testing.T) {
	f := newKFixture(t)

	// 1. start-device-flow + poll-token（带 serverSessionId）
	status, body := f.call("POST", "/api/admin/kimi-accounts/start-device-flow", "application/json", `{}`)
	if status != 200 || !strings.Contains(body, `"serverSessionId":"`) {
		t.Fatalf("start-device-flow: %d %s", status, body)
	}
	session := decode(t, body)
	sessionID := session["serverSessionId"].(string)

	f.exchangeResponder = func(url.Values) (int, string) { return 400, `{"error":"authorization_pending"}` }
	status, body = f.call("POST", "/api/admin/kimi-accounts/poll-token", "application/json", `{"serverSessionId":"`+sessionID+`"}`)
	if status != 200 || !strings.Contains(body, `"status":"pending"`) {
		t.Fatalf("poll-token pending: %d %s", status, body)
	}
	f.exchangeResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"tok-fe","refresh_token":"rt-fe","token_type":"bearer","expires_in":3600}`
	}
	status, body = f.call("POST", "/api/admin/kimi-accounts/poll-token", "application/json", `{"serverSessionId":"`+sessionID+`","displayName":"FE Kimi"}`)
	if status != 200 || !strings.Contains(body, `"status":"success"`) || !strings.Contains(body, `"displayName":"FE Kimi"`) {
		t.Fatalf("poll-token success: %d %s", status, body)
	}
	pollSuccess := decode(t, body)
	acctID := pollSuccess["account"].(map[string]any)["id"].(string)

	// 2. toggle 兼容 frontend 的 isEnabled 字段
	status, body = f.call("POST", "/api/admin/kimi-accounts/accounts/"+acctID+"/toggle", "application/json", `{"isEnabled":false}`)
	if status != 200 || decode(t, body)["isEnabled"] != false {
		t.Fatalf("toggle isEnabled=false: %d %s", status, body)
	}

	// 3. 手动 refresh-token
	f.refreshResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"tok-refreshed","refresh_token":"rt-refreshed","expires_in":3600}`
	}
	status, body = f.call("POST", "/api/admin/kimi-accounts/accounts/"+acctID+"/refresh-token", "", "")
	if status != 200 || deref(f.account(acctID).AccessToken) != "tok-refreshed" {
		t.Fatalf("refresh-token: %d %s", status, body)
	}

	// 4. import-credential（含 nested storage 形态）+ export-credential
	credJSON := `{"display_name":"Imported Kimi","email":"imp@kimi.test","storage":{"access_token":"imp-at","refresh_token":"imp-rt","device_id":"dev-imp"}}`
	status, body = f.call("POST", "/api/admin/kimi-accounts/import-credential?name=k.json", "application/json", credJSON)
	if status != 200 || !strings.Contains(body, `"Imported Kimi"`) {
		t.Fatalf("import-credential: %d %s", status, body)
	}
	var impResp struct {
		Successes []struct {
			ID string `json:"id"`
		} `json:"successes"`
	}
	_ = json.Unmarshal([]byte(body), &impResp)
	if len(impResp.Successes) != 1 {
		t.Fatalf("expected 1 imported credential: %s", body)
	}

	status, body = f.call("GET", "/api/admin/kimi-accounts/export-credential?ids="+impResp.Successes[0].ID, "", "")
	if status != 200 || !strings.Contains(body, `"imp-at"`) || !strings.Contains(body, `"type":"kimi"`) {
		t.Fatalf("export-credential: %d %s", status, body)
	}

	// 5. batch-apply-models：仅对源账号应用，其他账号报告跳过
	batchReq := `{"sourceAccountId":"` + acctID + `","models":[{"remoteModelName":"kimi-k2.5","selected":true}]}`
	status, body = f.call("POST", "/api/admin/kimi-accounts/accounts/batch-apply-models", "application/json", batchReq)
	if status != 200 {
		t.Fatalf("batch-apply-models: %d %s", status, body)
	}
	var batch struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
	}
	_ = json.Unmarshal([]byte(body), &batch)
	if batch.Succeeded != 1 || batch.Failed != 1 {
		t.Fatalf("expected 1 succeeded + 1 skipped, got %+v (%s)", batch, body)
	}
	_ = context.Background()
}
