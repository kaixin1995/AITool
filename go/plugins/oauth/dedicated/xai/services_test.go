package xai

// 1:1 搬运 .NET GrokQuotaParserTests（10）+ 服务层关键行为（供给 / 凭据刷新 / 额度 / 续期）。

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	oauthcore "github.com/kaixin1995/AITool/go/plugins/oauth/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

const nowSeconds = int64(1_750_000_000)

// ---- protobuf 编码辅助（测试内最小实现，对齐 .NET 测试） ----

func encodeVarint(value uint64) []byte {
	var out []byte
	for value >= 0x80 {
		out = append(out, byte(value&0x7F)|0x80)
		value >>= 7
	}
	return append(out, byte(value))
}

func tag(field, wireType uint) []byte { return encodeVarint(uint64(field)<<3 | uint64(wireType)) }

func varintFieldT(field uint, value uint64) []byte {
	return append(tag(field, 0), encodeVarint(value)...)
}

func float32FieldT(field uint, value float32) []byte {
	buf := make([]byte, 4)
	binary.LittleEndian.PutUint32(buf, math.Float32bits(value))
	return append(tag(field, 5), buf...)
}

func lenDelimFieldT(field uint, payload []byte) []byte {
	return append(append(tag(field, 2), encodeVarint(uint64(len(payload)))...), payload...)
}

func grpcFrameT(payload []byte, flags byte) []byte {
	out := []byte{flags}
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	out = append(out, lenBuf[:]...)
	return append(out, payload...)
}

func TestParseExtractsPercentAndExactPathResetTime(t *testing.T) {
	var inner []byte
	inner = append(inner, float32FieldT(1, 42.0)...)
	inner = append(inner, lenDelimFieldT(5, varintFieldT(1, uint64(nowSeconds+86_400)))...)
	payload := lenDelimFieldT(1, inner)
	snapshot, err := Parse(grpcFrameT(payload, 0x00), nowSeconds)
	if err != nil || snapshot.UsedPercent != 42.0 || snapshot.ResetsAtSeconds == nil || *snapshot.ResetsAtSeconds != nowSeconds+86_400 {
		t.Fatalf("snapshot=%+v err=%v", snapshot, err)
	}
}

func TestParsePrefersExactResetPathOverEarlierCandidate(t *testing.T) {
	var inner []byte
	inner = append(inner, float32FieldT(1, 10.0)...)
	inner = append(inner, lenDelimFieldT(5, varintFieldT(1, uint64(nowSeconds+7_200)))...)
	inner = append(inner, lenDelimFieldT(2, varintFieldT(1, uint64(nowSeconds+3_600)))...)
	payload := lenDelimFieldT(1, inner)
	snapshot, err := Parse(grpcFrameT(payload, 0x00), nowSeconds)
	if err != nil || snapshot.ResetsAtSeconds == nil || *snapshot.ResetsAtSeconds != nowSeconds+7_200 {
		t.Fatalf("启发式优先精确路径 [1,5,1]: %+v %v", snapshot, err)
	}
}

func TestParseIgnoresPastAndOutOfRangeTimestamps(t *testing.T) {
	var inner []byte
	inner = append(inner, float32FieldT(1, 50.0)...)
	inner = append(inner, lenDelimFieldT(5, varintFieldT(1, uint64(nowSeconds-3_600)))...)
	inner = append(inner, lenDelimFieldT(2, varintFieldT(1, 9_999_999_999))...)
	payload := lenDelimFieldT(1, inner)
	snapshot, err := Parse(grpcFrameT(payload, 0x00), nowSeconds)
	if err != nil || snapshot.UsedPercent != 50.0 || snapshot.ResetsAtSeconds != nil {
		t.Fatalf("过去时间与超范围值不作为候选: %+v %v", snapshot, err)
	}
}

func TestParseZeroUsageWithPeriodMarkerTreatsAsZeroPercent(t *testing.T) {
	// proto3 省略 0 值 float：无 fixed32 字段、有重置时间 + 用量周期标记（[1,6,*]）→ 0%。
	usage := lenDelimFieldT(6, varintFieldT(1, 1))
	reset := lenDelimFieldT(5, varintFieldT(1, uint64(nowSeconds+86_400)))
	payload := lenDelimFieldT(1, append(usage, reset...))
	snapshot, err := Parse(grpcFrameT(payload, 0x00), nowSeconds)
	if err != nil || snapshot.UsedPercent != 0.0 || snapshot.ResetsAtSeconds == nil || *snapshot.ResetsAtSeconds != nowSeconds+86_400 {
		t.Fatalf("零用量特判: %+v %v", snapshot, err)
	}
}

func TestParseKeepsInRangePercentAsIs(t *testing.T) {
	payload := lenDelimFieldT(1, float32FieldT(1, 99.5))
	snapshot, err := Parse(grpcFrameT(payload, 0x00), nowSeconds)
	if err != nil || snapshot.UsedPercent != 99.5 {
		t.Fatalf("got %+v %v", snapshot, err)
	}
}

func TestParseOutOfRangeFloatsAreNotPercentCandidates(t *testing.T) {
	payload := lenDelimFieldT(1, float32FieldT(1, 150.0))
	if _, err := Parse(grpcFrameT(payload, 0x00), nowSeconds); !errors.Is(err, ErrNoPercent) {
		t.Fatalf("应 ErrNoPercent: %v", err)
	}
}

func TestParseThrowsOnNonProtobufPayload(t *testing.T) {
	if _, err := Parse([]byte("not protobuf at all"), nowSeconds); !errors.Is(err, ErrNoPayload) {
		t.Fatalf("应 ErrNoPayload: %v", err)
	}
}

func TestParseScansMultipleDataFramesWithIndependentOrder(t *testing.T) {
	// 两个 data 帧：序号计数在每帧内独立；取最浅路径的百分比（第二帧的 [1]=30%）。
	frame1 := grpcFrameT(lenDelimFieldT(1, lenDelimFieldT(1, float32FieldT(1, 42.0))), 0x00)
	frame2 := grpcFrameT(float32FieldT(1, 30.0), 0x00)
	snapshot, err := Parse(append(append([]byte{}, frame1...), frame2...), nowSeconds)
	if err != nil || snapshot.UsedPercent != 30.0 {
		t.Fatalf("got %+v %v", snapshot, err)
	}
}

func TestParseGrpcWebTrailersExtractsStatusAndMessage(t *testing.T) {
	// trailer 帧（flags=0x80）：grpc-status: 5、grpc-message: %20hello%22（percent 解码）。
	trailerText := "grpc-status: 5\r\ngrpc-message: %20hello%22"
	var out []byte
	out = append(out, grpcFrameT([]byte{0x01}, 0x00)...)
	out = append(out, 0x80)
	var lenBuf [4]byte
	binary.BigEndian.PutUint32(lenBuf[:], uint32(len(trailerText)))
	out = append(out, lenBuf[:]...)
	out = append(out, trailerText...)
	trailers := ParseGrpcWebTrailers(out)
	if trailers["grpc-status"] != "5" || trailers["grpc-message"] != " hello\"" {
		t.Fatalf("trailers: %v", trailers)
	}
}

func TestDescribeWindowMapsResetDistanceToLabels(t *testing.T) {
	cases := []struct {
		reset *int64
		want  string
	}{
		{ptrInt64(nowSeconds + 7*86_400), "每周额度"},
		{ptrInt64(nowSeconds + 30*86_400), "月度额度"},
		{ptrInt64(nowSeconds + 86_400), "Credits 额度"},
		{nil, "Credits 额度"},
	}
	for _, c := range cases {
		if got := DescribeWindow(c.reset, nowSeconds); got != c.want {
			t.Fatalf("got %q want %q", got, c.want)
		}
	}
}

func ptrInt64(v int64) *int64 { return &v }

// ---- 服务层 ----

type xCache struct{ routeTargets, modelMetadata atomic.Int32 }

func (c *xCache) InvalidateRouteTargets()  { c.routeTargets.Add(1) }
func (c *xCache) InvalidateModelMetadata() { c.modelMetadata.Add(1) }

type xStub struct {
	mu                      chanstruct
	discovery               func() (int, string)
	device                  func() (int, string)
	token                   func(form url.Values) (int, string)
	deviceForms, tokenForms []url.Values
	hits                    atomic.Int32
}

type chanstruct struct{ c chan struct{} }

type xFixture struct {
	t                  *testing.T
	writer             *sql.DB
	reader             *sql.DB
	cache              *xCache
	clock              time.Time
	stub               *xStub
	deviceSrv          *httptest.Server
	tokenSrv           *httptest.Server
	tokenCalls         atomic.Int32
	discoveryResponder func() (int, string)
	refreshResponder   func(url.Values) (int, string)
	exchangeResponder  func(url.Values) (int, string)
	oauth              *OAuthClient
	prov               *Provisioner
	refresher          *CredentialRefresher
	svc                *QuotaService
}

func ptrTime(v time.Time) *time.Time { return &v }

func newXFixture(t *testing.T) *xFixture {
	t.Helper()
	backend, err := sqlite.Open(t.TempDir()+"/xai.db", logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	if err := backend.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	writer, reader := backend.Writer(), backend.Reader()
	if _, err := writer.ExecContext(context.Background(), "UPDATE SystemRuntimeSettings SET CodexFeaturesEnabled=1 WHERE Id=1"); err != nil {
		t.Fatal(err)
	}
	f := &xFixture{t: t, writer: writer, reader: reader, cache: &xCache{},
		clock: time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)}
	stub := &xStub{}
	stub.discovery = func() (int, string) {
		return 200, `{"device_authorization_endpoint":"` + f.deviceSrv.URL + `/device/authorize","token_endpoint":"` + f.tokenSrv.URL + `/token"}`
	}
	f.discoveryResponder = stub.discovery
	stub.device = func() (int, string) {
		return 200, `{"device_code":"dc","user_code":"uc","verification_uri":"https://auth.x.ai/device"}`
	}
	stub.token = func(form url.Values) (int, string) {
		f.tokenCalls.Add(1)
		switch form.Get("grant_type") {
		case "refresh_token":
			return f.refreshResponder(form)
		default:
			return f.exchangeResponder(form)
		}
	}
	f.stub = stub
	f.refreshResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"refreshed","refresh_token":"rotated","expires_in":3600,"id_token":"` + xaiJWT("sub-1", "u@example.com") + `"}`
	}
	f.exchangeResponder = func(url.Values) (int, string) {
		return 200, `{"access_token":"exchanged","refresh_token":"ert","expires_in":3600,"id_token":"` + xaiJWT("sub-1", "u@example.com") + `"}`
	}
	deviceSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		stub.deviceForms = append(stub.deviceForms, r.PostForm)
		status, body := stub.device()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	tokenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var status int
		var body string
		if r.URL.Path == "/.well-known/openid-configuration" {
			status, body = f.discoveryResponder()
		} else {
			_ = r.ParseForm()
			stub.tokenForms = append(stub.tokenForms, r.PostForm)
			status, body = stub.token(r.PostForm)
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(deviceSrv.Close)
	t.Cleanup(tokenSrv.Close)
	f.deviceSrv, f.tokenSrv = deviceSrv, tokenSrv
	oldDiscovery := DiscoveryURL
	DiscoveryURL = tokenSrv.URL + "/.well-known/openid-configuration"
	t.Cleanup(func() { DiscoveryURL = oldDiscovery })

	oauth := NewOAuthClient(tokenSrv.Client())
	oauth.Now = func() time.Time { return f.clock }
	oauth.discovered = &DiscoveryDocument{
		DeviceAuthorizationEndpoint: deviceSrv.URL + "/device/authorize",
		TokenEndpoint:               tokenSrv.URL + "/token",
	}
	prov := NewProvisioner(writer, reader, f.cache, nil, logging.Discard())
	prov.Now = func() time.Time { return f.clock }
	refresher := &CredentialRefresher{Writer: writer, Reader: reader, OAuth: oauth, Cache: f.cache, Logger: logging.Discard(), Now: func() time.Time { return f.clock }}
	quota := NewQuotaService(writer, reader, logging.Discard())
	quota.HTTP = http.DefaultClient
	quota.Now = func() time.Time { return f.clock }
	quota.stateWriter = oauthcore.NewStateWriter(writer, reader)
	quota.Invalidate = func() {}
	f.oauth, f.prov, f.refresher, f.svc = oauth, prov, refresher, quota
	return f
}

func xaiJWT(sub, email string) string {
	payload, _ := json.Marshal(map[string]string{"sub": sub, "email": email})
	return "h." + base64.RawURLEncoding.EncodeToString(payload) + ".sig"
}

func okJSON(body string) func(url.Values) (int, string) {
	return func(url.Values) (int, string) { return 200, body }
}

func (f *xFixture) account(id string) *domain.XaiAccount {
	f.t.Helper()
	a, err := loadAccountT(context.Background(), f.reader, id)
	if err != nil || a == nil {
		f.t.Fatalf("account %s: %v", id, err)
	}
	return a
}

func count(t *testing.T, db *sql.DB, table, where string, args ...any) int {
	t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM " + table
	if where != "" {
		q += " WHERE " + where
	}
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

func TestXaiProvisionAndLifecycle(t *testing.T) {
	f := newXFixture(t)
	ctx := context.Background()
	input := ProvisionInput{DisplayName: "Grok Main", Email: strPtr("g@example.com"), ExternalUserID: strPtr("sub-9"),
		AccessToken: "at-1", RefreshToken: strPtr("rt-1"), TokenExpiresAt: ptrTime(f.clock.Add(time.Hour))}
	acct, err := f.prov.ProvisionFromTokens(ctx, input, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	site, _ := loadSiteT(ctx, f.reader, acct.LinkedSiteId)
	var mode, protocol, managed string
	var supports [3]int
	if err := f.reader.QueryRow(`SELECT EndpointPathMode, ProtocolType, ManagedSource, SupportsOpenAi, SupportsAnthropic, SupportsResponses FROM Sites WHERE Id=?`, site.Id).
		Scan(&mode, &protocol, &managed, &supports[0], &supports[1], &supports[2]); err != nil {
		t.Fatal(err)
	}
	// api.x.ai/v1 已含版本段；xAI 原生双能力（OpenAI + Responses）。
	if mode != "versioned-base" || protocol != "OpenAI" || managed != ManagedSource || supports != [3]int{1, 0, 1} {
		t.Fatalf("站点: %s %s %s %v", mode, protocol, managed, supports)
	}
	if site.BaseUrl != ApiBaseURL {
		t.Fatalf("BaseUrl: %s", site.BaseUrl)
	}
	// 同邮箱二次供给 → 原地更新。
	input.AccessToken = "at-2"
	if _, err := f.prov.ProvisionFromTokens(ctx, input, nil, false); err != nil {
		t.Fatal(err)
	}
	if deref(f.account(acct.Id).AccessToken) != "at-2" || count(t, f.writer, "XaiAccounts", "") != 1 {
		t.Fatal("应原地更新")
	}
	// Update：改名 + 换 refresh_token（仅清刷新拒绝标记）。
	if _, err := f.prov.Update(ctx, acct.Id, "Renamed", strPtr("rt-new")); err != nil {
		t.Fatal(err)
	}
	if f.account(acct.Id).DisplayName != "Renamed" || deref(f.account(acct.Id).RefreshToken) != "rt-new" {
		t.Fatal("应改名并换 token")
	}
	// RequiresReauth=1 且 IsEnabled=0 → 不清标记。
	if _, err := f.writer.ExecContext(ctx, `UPDATE XaiAccounts SET RequiresReauth=1, IsEnabled=0 WHERE Id=?`, acct.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := f.prov.Update(ctx, acct.Id, "Renamed2", strPtr("rt-new-2")); err != nil {
		t.Fatal(err)
	}
	if !f.account(acct.Id).RequiresReauth {
		t.Fatal("禁用账号的转发 401 标记不应清除")
	}
	// Toggle + Delete。
	if err := f.prov.Toggle(ctx, acct.Id, false); err != nil {
		t.Fatal(err)
	}
	if a := f.account(acct.Id); a.IsEnabled || !a.ManuallyDisabled {
		t.Fatal("toggle off")
	}
	deleted, err := f.prov.Delete(ctx, acct.Id)
	if err != nil || !deleted || count(t, f.writer, "XaiAccounts", "") != 0 || count(t, f.writer, "Sites", "Id=?", acct.LinkedSiteId) != 0 {
		t.Fatal("删除应级联")
	}
}

func TestXaiDeviceFlowAndIdentity(t *testing.T) {
	f := newXFixture(t)
	resp, err := f.oauth.StartDeviceFlow(context.Background())
	if err != nil || resp.DeviceCode != "dc" || resp.VerificationURIComplete != "https://auth.x.ai/device?user_code=uc" || resp.ExpiresIn != 600 || resp.Interval != 5 {
		t.Fatalf("device flow: %+v %v", resp, err)
	}
	form := f.stub.deviceForms[0]
	if form.Get("client_id") != ClientID || form.Get("scope") != Scope {
		t.Fatalf("device 表单: %v", form)
	}
	// exchange：身份应从 id_token 提取（sub / email）。
	result, err := f.oauth.ExchangeDeviceCode(context.Background(), "dc")
	if err != nil || !result.IsSuccess || result.TokenSet == nil ||
		deref(result.TokenSet.ExternalUserID) != "sub-1" || deref(result.TokenSet.Email) != "u@example.com" {
		t.Fatalf("exchange: %+v %v", result, err)
	}
	// pending / slow_down / error。
	f.exchangeResponder = func(url.Values) (int, string) { return 400, `{"error":"authorization_pending"}` }
	result, err = f.oauth.ExchangeDeviceCode(context.Background(), "dc")
	if err != nil || !result.IsPending || result.ErrorDescription != nil {
		t.Fatalf("pending: %+v %v", result, err)
	}
	f.exchangeResponder = func(url.Values) (int, string) { return 400, `{"error":"slow_down"}` }
	result, _ = f.oauth.ExchangeDeviceCode(context.Background(), "dc")
	if !result.IsSlowDown {
		t.Fatalf("slow_down: %+v", result)
	}
	f.exchangeResponder = func(url.Values) (int, string) { return 400, `{"error":"access_denied","error_description":"no"}` }
	result, _ = f.oauth.ExchangeDeviceCode(context.Background(), "dc")
	if result.IsPending || result.IsSlowDown || deref(result.Error) != "access_denied" || deref(result.ErrorDescription) != "no" {
		t.Fatalf("error: %+v", result)
	}
	// discovery 端点校验失败。
	f.discoveryResponder = func() (int, string) {
		return 200, `{"device_authorization_endpoint":"http://evil.com/x","token_endpoint":"https://auth.x.ai/token"}`
	}
	f.oauth.discovered = nil
	if _, err := f.oauth.StartDeviceFlow(context.Background()); err == nil || !strings.Contains(err.Error(), "https://auth.x.ai:443") {
		t.Fatalf("端点校验: %v", err)
	}
}

func TestXaiRefreshTokenInvalid(t *testing.T) {
	f := newXFixture(t)
	// 凭据拒绝 → XaiRefreshTokenInvalid。
	f.refreshResponder = func(url.Values) (int, string) { return 400, `{"error":"invalid_grant"}` }
	if _, err := f.oauth.RefreshToken(context.Background(), "rt-1"); !errors.Is(err, XaiRefreshTokenInvalid) {
		t.Fatalf("应 XaiRefreshTokenInvalid: %v", err)
	}
	// 2xx + invalid_grant → 同样失效。
	f.refreshResponder = func(url.Values) (int, string) { return 200, `{"error":"invalid_token"}` }
	if _, err := f.oauth.RefreshToken(context.Background(), "rt-2"); !errors.Is(err, XaiRefreshTokenInvalid) {
		t.Fatalf("应 XaiRefreshTokenInvalid: %v", err)
	}
	// 其余非 2xx → 普通错误。
	f.refreshResponder = func(url.Values) (int, string) { return 503, `backend` }
	_, err := f.oauth.RefreshToken(context.Background(), "rt-3")
	if err == nil || errors.Is(err, XaiRefreshTokenInvalid) || !strings.Contains(err.Error(), "503") {
		t.Fatalf("其余失败: %v", err)
	}
	// 成功。
	f.refreshResponder = okJSON(`{"access_token":"fresh","expires_in":3600}`)
	set, err := f.oauth.RefreshToken(context.Background(), "rt-4")
	if err != nil || set.AccessToken != "fresh" || set.ExpiresAt == nil {
		t.Fatalf("refresh: %+v %v", set, err)
	}
}

func TestXaiQuotaAndCredentialInvalidation(t *testing.T) {
	f := newXFixture(t)
	ctx := context.Background()
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("q@example.com"), AccessToken: "at",
		RefreshToken: strPtr("rt"), TokenExpiresAt: ptrTime(f.clock.Add(time.Hour))}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// 账单桩：单个 float 42% + [1,5,1] 重置时间。
	var billingHits atomic.Int32
	billingSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		billingHits.Add(1)
		if r.Header.Get("Content-Type") != "application/grpc-web+proto" || r.Header.Get("Origin") != "https://grok.com" ||
			r.Header.Get("x-grpc-web") != "1" {
			t.Errorf("账单请求头: %v", r.Header)
		}
		body, _ := readAll(r.Body)
		if string(body) != "\x00\x00\x00\x00\x00" {
			t.Errorf("应发空 gRPC-web 帧: %q", body)
		}
		var inner []byte
		inner = append(inner, float32FieldT(1, 42.0)...)
		inner = append(inner, lenDelimFieldT(5, varintFieldT(1, uint64(f.clock.Add(7*24*time.Hour).Unix())))...)
		_, _ = w.Write(grpcFrameT(lenDelimFieldT(1, inner), 0x00))
	}))
	t.Cleanup(billingSrv.Close)
	f.svc.Endpoint = billingSrv.URL
	info, err := f.svc.Query(ctx, acct, true)
	if err != nil || !info.Success || len(info.Windows) != 1 || info.Windows[0].ID != "grok_credits" ||
		info.Windows[0].UsedPercent != 42 || info.Windows[0].Label != "每周额度" {
		t.Fatalf("quota: %+v %v", info, err)
	}
	if f.account(acct.Id).LastQuotaRawJson == nil {
		t.Fatal("两列应持久化")
	}
	// 缓存命中（不应再次打上游账单桩）。
	if cached, err := f.svc.Query(ctx, acct, false); err != nil || !cached.Success || billingHits.Load() != 1 {
		t.Fatalf("应命中缓存 hits=%d info=%+v err=%v", billingHits.Load(), cached, err)
	}
	// 401 → 条件失效写。
	f.svc.Endpoint = newStatusServer(t, http.StatusUnauthorized)
	info, err = f.svc.Query(ctx, acct, true)
	if err != nil || info.Success || !info.UpstreamUnauthorized || !info.CredentialInvalid || deref(info.Error) != "登录已失效（上游 HTTP 401），请重新登录" {
		t.Fatalf("401: %+v %v", info, err)
	}
	a := f.account(acct.Id)
	if !a.RequiresReauth || a.IsEnabled {
		t.Fatal("条件失效写应标记需重登并停用")
	}
	if site, _ := loadSiteT(ctx, f.reader, acct.LinkedSiteId); site.IsEnabled {
		t.Fatal("站点应停用")
	}
	// RequiresReauth 时直接确定性报错不打上游。
	info, err = f.svc.Query(ctx, f.account(acct.Id), true)
	if err != nil || info.Success || !info.CredentialInvalid || deref(info.Error) != "登录已失效，请重新登录" {
		t.Fatalf("RequiresReauth: %+v %v", info, err)
	}
	// ParseCachedQuota（base64 往返）。
	if cached := ParseCachedQuota(*f.account(acct.Id).LastQuotaRawJson); cached == nil || len(cached.Windows) != 1 || cached.Windows[0].UsedPercent != 42 {
		t.Fatalf("ParseCachedQuota: %+v", cached)
	}
}

func readAll(r io.Reader) ([]byte, error) { return io.ReadAll(r) }

func newStatusServer(t *testing.T, status int) string {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestXaiTokenRenewal(t *testing.T) {
	f := newXFixture(t)
	ctx := context.Background()
	expiring := f.clock.Add(10 * time.Minute)
	acct, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("e@example.com"), AccessToken: "stale",
		RefreshToken: strPtr("rt"), TokenExpiresAt: &expiring}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	// 拨老 LastRefreshAt（MinRefreshInterval 过滤会跳过「未过期且刚刷新过」的账号）。
	if _, err := f.writer.ExecContext(ctx, `UPDATE XaiAccounts SET LastRefreshAt=? WHERE Id=?`,
		domain.FormatDbTime(f.clock.Add(-6*time.Minute)), acct.Id); err != nil {
		t.Fatal(err)
	}
	freshAt := f.clock.Add(time.Hour)
	fresh, err := f.prov.ProvisionFromTokens(ctx, ProvisionInput{Email: strPtr("f@example.com"), AccessToken: "fresh-at",
		RefreshToken: strPtr("rt-2"), TokenExpiresAt: &freshAt}, nil, false)
	if err != nil {
		t.Fatal(err)
	}
	refresher := NewTokenRefresher(f.writer, f.reader, f.oauth, f.cache, logging.Discard())
	refresher.Now = func() time.Time { return f.clock }
	refresher.Delay = func(time.Duration) {}
	if _, err := refresher.RefreshDueAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if deref(f.account(acct.Id).AccessToken) != "refreshed" {
		t.Fatal("临期账号应刷新")
	}
	if deref(f.account(fresh.Id).AccessToken) != "fresh-at" {
		t.Fatal("刚刷新过的账号应跳过")
	}
	// 刷新失败 → 退避。
	f.refreshResponder = func(url.Values) (int, string) { return 400, `{"error":"invalid_grant"}` }
	if _, err := f.writer.ExecContext(ctx, `UPDATE XaiAccounts SET AccessToken='stale2', RefreshToken='rt3', TokenExpiresAt=? WHERE Id=?`,
		domain.FormatDbTime(f.clock.Add(5*time.Minute)), acct.Id); err != nil {
		t.Fatal(err)
	}
	if _, err := refresher.RefreshDueAccounts(ctx); err != nil {
		t.Fatal(err)
	}
	if deref(f.account(acct.Id).AccessToken) != "stale2" {
		t.Fatal("刷新失败应保留旧令牌")
	}
}
