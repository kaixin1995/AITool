package xai

// xAI 管理端点集成测试（覆盖全部 12 条路由、ControllerBase 绑定风格、~/.grok/auth.json 导入、
// FetchModels 401 恢复与 BatchApplyModels 跳过非源账号行为）。

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/logging"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type xAdminFixture struct {
	*xFixture
	plugin *Plugin
	router *chi.Mux
	models func(authHeader string) (int, string)
}

func newXAdminFixture(t *testing.T) *xAdminFixture {
	t.Helper()
	xf := newXFixture(t)
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = xf.stub // keep reference
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[{"id":"grok-4.7"},{"id":"grok-custom"}]}`))
	}))
	t.Cleanup(modelSrv.Close)

	f := &xAdminFixture{xFixture: xf}
	f.models = func(string) (int, string) {
		return 200, `{"data":[{"id":"grok-4.7"},{"id":"grok-custom"}]}`
	}
	modelSrv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		status, body := f.models(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(modelSrv2.Close)

	p := NewPlugin(PluginDeps{
		Writer: xf.writer,
		Reader: xf.reader,
		HTTP:   xf.tokenSrv.Client(),
		Cache:  NewCacheAdapter(xf.cache.InvalidateRouteTargets),
		Logger: logging.Discard(),
		Now:    func() time.Time { return xf.clock },
	})
	p.oauth.discovered = &DiscoveryDocument{
		DeviceAuthorizationEndpoint: xf.deviceSrv.URL + "/device/authorize",
		TokenEndpoint:               xf.tokenSrv.URL + "/token",
	}
	p.fetcher.Endpoint = modelSrv2.URL
	p.quota.Endpoint = ""
	f.plugin = p

	r := chi.NewRouter()
	r.Route(AdminRoutePrefix, p.admin.Mount)
	f.router = r
	return f
}

func (f *xAdminFixture) do(method, path, contentType, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, AdminRoutePrefix+path, strings.NewReader(body))
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	rec := httptest.NewRecorder()
	f.router.ServeHTTP(rec, req)
	return rec
}

func TestXaiAdminDeviceFlowLifecycleAndBindSemantics(t *testing.T) {
	f := newXAdminFixture(t)

	// 1. start-device-flow 允许空请求体
	rec := f.do(http.MethodPost, "/start-device-flow", "", "")
	if rec.Code != 200 {
		t.Fatalf("start-device-flow status=%d body=%s", rec.Code, rec.Body.String())
	}
	var startResp map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &startResp)
	sessionID, _ := startResp["serverSessionId"].(string)
	if sessionID == "" || startResp["userCode"] != "uc" {
		t.Fatalf("unexpected start response: %+v", startResp)
	}

	// 2. poll-token: 非 JSON → 415 空体; invalid json → 400 bare JSON
	rec415 := f.do(http.MethodPost, "/poll-token", "text/plain", "{}")
	if rec415.Code != 415 || rec415.Body.Len() != 0 {
		t.Fatalf("expected empty 415, got %d %q", rec415.Code, rec415.Body.String())
	}
	rec400 := f.do(http.MethodPost, "/poll-token", "application/json", `not-json`)
	if rec400.Code != 400 || !strings.Contains(rec400.Body.String(), "DeviceCode") {
		t.Fatalf("expected 400 DeviceCode message, got %d %s", rec400.Code, rec400.Body.String())
	}

	// 3. poll-token: pending → success
	f.exchangeResponder = func(url.Values) (int, string) { return 400, `{"error":"authorization_pending"}` }
	recPend := f.do(http.MethodPost, "/poll-token", "application/json", `{"serverSessionId":"`+sessionID+`"}`)
	if recPend.Code != 200 || !strings.Contains(recPend.Body.String(), `"status":"pending"`) {
		t.Fatalf("pending: %d %s", recPend.Code, recPend.Body.String())
	}
	f.exchangeResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"at-ok","refresh_token":"rt-ok","expires_in":3600,"id_token":"` + xaiJWT("sub-admin", "admin@x.ai") + `"}`
	}
	recSucc := f.do(http.MethodPost, "/poll-token", "application/json", `{"serverSessionId":"`+sessionID+`","displayName":"My Grok"}`)
	if recSucc.Code != 200 || !strings.Contains(recSucc.Body.String(), `"status":"success"`) {
		t.Fatalf("success: %d %s", recSucc.Code, recSucc.Body.String())
	}
	var succ map[string]any
	_ = json.Unmarshal(recSucc.Body.Bytes(), &succ)
	acctMap := succ["account"].(map[string]any)
	id := acctMap["id"].(string)

	// 4. list + update + refresh-token + toggle + delete
	recList := f.do(http.MethodGet, "/accounts", "", "")
	if recList.Code != 200 || !strings.Contains(recList.Body.String(), "My Grok") {
		t.Fatalf("list: %d %s", recList.Code, recList.Body.String())
	}
	recUpd := f.do(http.MethodPut, "/accounts/"+id, "application/json", `{"displayName":"Updated Grok","refreshToken":"rt-2"}`)
	if recUpd.Code != 200 || !strings.Contains(recUpd.Body.String(), "Updated Grok") {
		t.Fatalf("update: %d %s", recUpd.Code, recUpd.Body.String())
	}
	recRef := f.do(http.MethodPost, "/accounts/"+id+"/refresh-token", "", "")
	if recRef.Code != 200 {
		t.Fatalf("refresh-token: %d %s", recRef.Code, recRef.Body.String())
	}
	recTog := f.do(http.MethodPost, "/accounts/"+id+"/toggle", "application/json", `{"isEnabled":false}`)
	if recTog.Code != 200 || f.account(id).IsEnabled {
		t.Fatalf("toggle off: %d", recTog.Code)
	}
	recDel := f.do(http.MethodDelete, "/accounts/"+id, "", "")
	if recDel.Code != 200 || count(t, f.writer, "XaiAccounts", "IsDeleted=0") != 0 {
		t.Fatalf("delete failed: %d", recDel.Code)
	}
}

func TestXaiAdminModelsImportBatchAndQuota(t *testing.T) {
	f := newXAdminFixture(t)
	ctx := context.Background()

	// 账单服务端桩
	billingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var inner []byte
		inner = append(inner, float32FieldT(1, 25.0)...)
		inner = append(inner, lenDelimFieldT(5, varintFieldT(1, uint64(f.clock.Add(7*24*time.Hour).Unix())))...)
		_, _ = w.Write(grpcFrameT(lenDelimFieldT(1, inner), 0x00))
	}))
	t.Cleanup(billingSrv.Close)
	f.plugin.quota.Endpoint = billingSrv.URL

	// import-credential: ~/.grok/auth.json (OIDC 优先于 /sign-in)
	authJSON := `{
		"https://grok.com/sign-in": {"key": "legacy-tok", "refresh_token": "legacy-rt"},
		"https://auth.x.ai::cli": {"key": "oidc-tok", "refresh_token": "oidc-rt", "expires_at": "2026-12-05T00:00:00Z"},
		"email": "grok@example.com"
	}`
	recImp := f.do(http.MethodPost, "/import-credential?name=cli.json", "application/json", authJSON)
	if recImp.Code != 200 || !strings.Contains(recImp.Body.String(), `"grok@example.com"`) {
		t.Fatalf("import-credential: %d %s", recImp.Code, recImp.Body.String())
	}
	var impBody struct {
		Successes []struct {
			Id string `json:"id"`
		} `json:"successes"`
	}
	_ = json.Unmarshal(recImp.Body.Bytes(), &impBody)
	if len(impBody.Successes) != 1 {
		t.Fatalf("expected 1 imported account: %s", recImp.Body.String())
	}
	a1 := impBody.Successes[0].Id
	if deref(f.account(a1).AccessToken) != "oidc-tok" {
		t.Fatalf("OIDC entry should win over legacy: %v", f.account(a1).AccessToken)
	}

	// 再建第二个账号用于 batch-apply-models 验证非源账号跳过
	a2, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{
		DisplayName: "Second", Email: strPtr("second@example.com"), AccessToken: "at-2",
	}, nil, false)
	if err != nil {
		t.Fatal(err)
	}

	// refresh-quota
	recQ := f.do(http.MethodPost, "/accounts/"+a1+"/refresh-quota", "", "")
	if recQ.Code != 200 || !strings.Contains(recQ.Body.String(), `"grok_credits"`) {
		t.Fatalf("refresh-quota: %d %s", recQ.Code, recQ.Body.String())
	}

	// fetch-models (401 → 刷新重试 → 200)
	calls := 0
	f.models = func(auth string) (int, string) {
		calls++
		if calls == 1 {
			return 401, ""
		}
		return 200, `{"data":[{"id":"grok-4.7"},{"id":"grok-extra"}]}`
	}
	recFM := f.do(http.MethodGet, "/accounts/"+a1+"/fetch-models", "", "")
	if recFM.Code != 200 || !strings.Contains(recFM.Body.String(), `"grok-extra"`) {
		t.Fatalf("fetch-models: %d %s", recFM.Code, recFM.Body.String())
	}

	// import-selected-models + batch-apply-models
	selPayload := `{"models":[{"remoteModelName":"grok-extra","displayName":"Grok Extra","selected":true}]}`
	recSel := f.do(http.MethodPost, "/accounts/"+a1+"/import-selected-models", "application/json", selPayload)
	if recSel.Code != 200 {
		t.Fatalf("import-selected-models: %d %s", recSel.Code, recSel.Body.String())
	}
	recBatch := f.do(http.MethodPost, "/accounts/batch-apply-models", "application/json",
		`{"sourceAccountId":"`+a1+`","models":[{"remoteModelName":"grok-extra","selected":true}]}`)
	if recBatch.Code != 200 {
		t.Fatalf("batch-apply: %d %s", recBatch.Code, recBatch.Body.String())
	}
	var batchOut struct {
		Succeeded int `json:"succeeded"`
		Failed    int `json:"failed"`
	}
	_ = json.Unmarshal(recBatch.Body.Bytes(), &batchOut)
	if batchOut.Succeeded != 1 || batchOut.Failed != 1 {
		t.Fatalf("expected 1 succeeded + 1 skipped, got %+v (%s)", batchOut, recBatch.Body.String())
	}
	_ = a2

	// Feature toggle 关闭 → 所有接口返回 404
	if err := f.plugin.ApplyFeatureToggle(ctx, false); err != nil {
		t.Fatal(err)
	}
	if _, err := f.writer.ExecContext(ctx, `UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=0 WHERE Id=1`); err != nil {
		t.Fatal(err)
	}
	if rec404 := f.do(http.MethodGet, "/accounts", "", ""); rec404.Code != 404 || !strings.Contains(rec404.Body.String(), "OAuth 账号功能未启用") {
		t.Fatalf("feature disabled should return JSON 404, got %d %s", rec404.Code, rec404.Body.String())
	}
	_ = bytes.NewReader
	_ = sqlite.Open
}
