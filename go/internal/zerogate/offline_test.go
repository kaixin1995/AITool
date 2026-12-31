package zerogate

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

func genTestP256Key(t *testing.T) (*ecdsa.PrivateKey, string) {
	t.Helper()
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen p256: %v", err)
	}
	pubRaw := make([]byte, 65)
	pubRaw[0] = 0x04
	priv.X.FillBytes(pubRaw[1:33])
	priv.Y.FillBytes(pubRaw[33:65])
	return priv, base64.StdEncoding.EncodeToString(pubRaw)
}

func signTestOfflineP256(t *testing.T, priv *ecdsa.PrivateKey, msg string) string {
	t.Helper()
	hash := sha256.Sum256([]byte(msg))
	r, s, err := ecdsa.Sign(rand.Reader, priv, hash[:])
	if err != nil {
		t.Fatalf("ecdsa sign: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return base64.RawURLEncoding.EncodeToString(sig)
}

func rsaPublicToJWK(pub *rsa.PublicKey, kid string) jwkItem {
	return jwkItem{
		Kty: "RSA",
		Use: "sig",
		Alg: "RS256",
		Kid: kid,
		N:   base64.RawURLEncoding.EncodeToString(pub.N.Bytes()),
		E:   base64.RawURLEncoding.EncodeToString(big.NewInt(int64(pub.E)).Bytes()),
	}
}

func signRS256JWT(t *testing.T, priv *rsa.PrivateKey, kid string, claims jwt.MapClaims) string {
	t.Helper()
	tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
	tok.Header["kid"] = kid
	signed, err := tok.SignedString(priv)
	if err != nil {
		t.Fatalf("sign rs256 jwt: %v", err)
	}
	return signed
}

func decodeQRPayload(t *testing.T, qr string) OfflineChallengeQR {
	t.Helper()
	u, err := url.Parse(qr)
	if err != nil {
		t.Fatalf("parse qr url: %v", err)
	}
	if u.Scheme != "zg-offline" || u.Host != "auth" {
		t.Fatalf("unexpected qr scheme/host: %s", qr)
	}
	raw, err := base64.RawURLEncoding.DecodeString(u.Query().Get("d"))
	if err != nil {
		t.Fatalf("decode qr d: %v", err)
	}
	var out OfflineChallengeQR
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatalf("unmarshal qr json: %v", err)
	}
	return out
}

func TestOfflineTrustLoginApprovalAndAuditRoundtrip(t *testing.T) {
	dir := t.TempDir()
	vault, err := crypto.OpenVault(filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}

	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen rsa: %v", err)
	}
	const kid = "zg-key-1"
	const clientID = "zg_aitool_client"
	const clientSecret = "zgs_secret_for_offline_test"

	phonePriv, phonePubB64 := genTestP256Key(t)
	otherPriv, _ := genTestP256Key(t)
	jwksDoc := jwksDocument{Keys: []jwkItem{rsaPublicToJWK(&rsaPriv.PublicKey, kid)}}

	var readyCode atomic.Int32
	readyCode.Store(http.StatusOK)

	var auditReceived []OfflineAuditEvent
	var srvURL string

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/readyz":
			w.WriteHeader(int(readyCode.Load()))
			_, _ = w.Write([]byte(`{"ok":true}`))
		case r.Method == http.MethodGet && r.URL.Path == "/.well-known/jwks.json":
			_ = json.NewEncoder(w).Encode(jwksDoc)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/offline-trust":
			if r.Header.Get("X-ZeroGate-Client-Id") != clientID || r.Header.Get("Authorization") != "Bearer "+clientSecret {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			now := time.Now().UTC()
			exp := now.Add(30 * 24 * time.Hour)
			devs := []OfflineTrustedDevice{
				{
					DeviceID:                "dev_phone_1",
					DeviceName:              "Xiaomi 15",
					UserID:                  "u_1",
					Username:                "alice",
					DisplayName:             "Alice",
					Role:                    "admin",
					Groups:                  []string{"admin", "ops"},
					HardwareBiometric:       true,
					OfflineSignPublicKeyB64: phonePubB64,
				},
			}
			trustJWT := signRS256JWT(t, rsaPriv, kid, jwt.MapClaims{
				"iss":      srvURL,
				"aud":      clientID,
				"typ":      "zerogate.offline_trust",
				"iat":      now.Unix(),
				"exp":      exp.Unix(),
				"ttl_days": 30,
				"devices":  devs,
			})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":          true,
				"enabled":     true,
				"ttlDays":     30,
				"issuedAt":    now.Format(time.RFC3339),
				"expiresAt":   exp.Format(time.RFC3339),
				"deviceCount": len(devs),
				"devices":     devs,
				"trustJwt":    trustJWT,
				"jwks":        jwksDoc,
			})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/offline-audit":
			var in struct {
				Events []OfflineAuditEvent `json:"events"`
			}
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
				http.Error(w, "bad json", http.StatusBadRequest)
				return
			}
			auditReceived = append(auditReceived, in.Events...)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "accepted": len(in.Events)})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/approvals":
			// 模拟 v2.8+ 高权缓存命中直接返回 approved + approvalJwt
			now := time.Now().UTC()
			apprJWT := signRS256JWT(t, rsaPriv, kid, jwt.MapClaims{
				"iss":         srvURL,
				"aud":         clientID,
				"typ":         "zerogate.approval",
				"decision":    "approved",
				"ticket_id":   "tkt_elev_1",
				"sub":         "alice",
				"decided_via": "elevation_cache",
				"iat":         now.Unix(),
				"exp":         now.Add(5 * time.Minute).Unix(),
			})
			_ = json.NewEncoder(w).Encode(ApprovalCreateResponse{
				TicketID:        "tkt_elev_1",
				Status:          "approved",
				ApprovalJWT:     apprJWT,
				AutoApproved:    true,
				ElevationCached: true,
				ExpiresIn:       180,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer ts.Close()
	srvURL = ts.URL

	cfgPath := filepath.Join(dir, FileName)
	mgr, err := NewManager(cfgPath, vault, nil)
	if err != nil {
		t.Fatalf("new manager: %v", err)
	}
	mgr.SetHTTPClient(ts.Client())

	sec := clientSecret
	_, err = mgr.Update(UpdateRequest{
		IssuerURL:          srvURL,
		ClientID:           clientID,
		ClientSecret:       &sec,
		OIDCEnabled:        true,
		AllowLocalLogin:    true,
		AllowedGroups:      []string{"admin"},
		ApprovalEnabled:    true,
		ApprovalTTLSeconds: 180,
		ApprovalActions:    map[string]bool{"sites.delete": true},
	})
	if err != nil {
		t.Fatalf("update settings: %v", err)
	}

	// 1. 拉取并落盘离线信任包
	st, err := mgr.SyncOfflineTrust(context.Background())
	if err != nil {
		t.Fatalf("sync offline trust: %v", err)
	}
	if !st.Ready || st.DeviceCount != 1 || st.TTLDays != 30 {
		t.Fatalf("unexpected offline trust status: %+v", st)
	}

	// 验证磁盘持久化的 trustJwt 能在重启后被新 Manager 加载
	mgr2, err := NewManager(cfgPath, vault, nil)
	if err != nil {
		t.Fatalf("reload manager: %v", err)
	}
	mgr2.SetHTTPClient(ts.Client())
	if !mgr2.IsOfflineFallbackReady() {
		t.Fatalf("reloaded manager should be offline-ready")
	}

	// 2. 防降级守卫：ZeroGate /readyz == 200 时必须拒绝签发离线挑战
	reqLogin := httptest.NewRequest(http.MethodPost, "https://panel.example.com:5029/api/auth/offline/challenge", nil)
	reqLogin.Host = "panel.example.com:5029"
	if _, err := mgr2.CreateOfflineLoginChallenge(context.Background(), reqLogin); !errors.Is(err, ErrZeroGateOnline) {
		t.Fatalf("expected ErrZeroGateOnline when /readyz=200, got %v", err)
	}

	// 3. 模拟 ZeroGate 密封锁定 (423) → 允许发起离线登录挑战
	readyCode.Store(http.StatusLocked)
	ch, err := mgr2.CreateOfflineLoginChallenge(context.Background(), reqLogin)
	if err != nil {
		t.Fatalf("create offline login challenge: %v", err)
	}
	qr := decodeQRPayload(t, ch.QRPayload)
	if qr.App != clientID || qr.Act != OfflineActionLogin || qr.Host != "panel.example.com:5029" || qr.CB != "https://panel.example.com:5029/api/auth/offline/submit" {
		t.Fatalf("unexpected qr payload: %+v", qr)
	}

	// 3a. 错误私钥签名必须被拒绝
	canonical := OfflineCanonicalSignPayload(clientID, qr.Host, qr.Act, qr.CID, "dev_phone_1", qr.Exp, "")
	badProof, _ := json.Marshal(OfflineProof{
		V: 1, CID: qr.CID, DID: "dev_phone_1", Act: qr.Act, Exp: qr.Exp,
		Sig: signTestOfflineP256(t, otherPriv, canonical),
	})
	if _, err := mgr2.SubmitOfflineProof(context.Background(), reqLogin, badProof); !errors.Is(err, ErrOfflineProofInvalid) {
		t.Fatalf("expected ErrOfflineProofInvalid for wrong key, got %v", err)
	}

	// 3b. 正确硬件私钥签名通过手机直连 cb 提交（无 pollToken，响应不得直接泄漏 exchangeCode）
	goodProof, _ := json.Marshal(OfflineProof{
		V: 1, CID: qr.CID, DID: "dev_phone_1", Act: qr.Act, Exp: qr.Exp,
		Sig: signTestOfflineP256(t, phonePriv, canonical),
	})
	// 验证动作隔离：审批提交入口不可消费登录凭证
	if _, err := mgr2.SubmitOfflineProofForAction(context.Background(), reqLogin, goodProof, OfflineActionApprove); !errors.Is(err, ErrOfflineProofInvalid) {
		t.Fatalf("expected ErrOfflineProofInvalid when submitting login proof to approve action, got %v", err)
	}
	submitRes, err := mgr2.SubmitOfflineProof(context.Background(), reqLogin, goodProof)
	if err != nil {
		t.Fatalf("submit offline login proof: %v", err)
	}
	if !submitRes.OK || submitRes.Message == "" || submitRes.Actor != "alice" || submitRes.ExchangeCode != "" {
		t.Fatalf("unexpected phone submit result: %+v", submitRes)
	}

	// 重放同一 cid 必须被拒绝
	if _, err := mgr2.SubmitOfflineProof(context.Background(), reqLogin, goodProof); err == nil {
		t.Fatalf("replaying consumed cid should fail")
	}

	// 错误 pollToken 轮询必须被拒绝
	if _, err := mgr2.PollOfflineChallenge(ch.CID, "wrong-poll-token", OfflineActionLogin, ""); err == nil {
		t.Fatalf("wrong pollToken must be rejected")
	}

	// 浏览器凭正确 pollToken 领取一次性 exchangeCode
	pollRes, err := mgr2.PollOfflineChallenge(ch.CID, ch.PollToken, OfflineActionLogin, "")
	if err != nil || pollRes.Status != "verified" || pollRes.ExchangeCode == "" {
		t.Fatalf("unexpected poll result: %+v, err=%v", pollRes, err)
	}
	// 第二次轮询不再重复吐出 exchangeCode
	pollRes2, err := mgr2.PollOfflineChallenge(ch.CID, ch.PollToken, OfflineActionLogin, "")
	if err != nil || pollRes2.ExchangeCode != "" {
		t.Fatalf("second poll must not re-emit exchangeCode: %+v", pollRes2)
	}

	sub, ok := mgr2.ConsumeOfflineLoginExchange(pollRes.ExchangeCode)
	if !ok || sub != "alice" {
		t.Fatalf("consume offline exchange failed: ok=%v sub=%q", ok, sub)
	}
	if _, okAgain := mgr2.ConsumeOfflineLoginExchange(pollRes.ExchangeCode); okAgain {
		t.Fatalf("exchange code must be single-use")
	}

	// 4. 离线高危审批 + zgoff1.<base64url> 手动回填码通道 + ApprovalGuard 端到端放行
	reqAppr := httptest.NewRequest(http.MethodPost, "https://panel.example.com:5029/api/admin/system/zerogate/approvals/offline", nil)
	reqAppr.Host = "panel.example.com:5029"
	reqAppr = reqAppr.WithContext(context.WithValue(reqAppr.Context(), pluginsdk.CtxKeyAuthSubject, "alice"))

	apprCh, err := mgr2.CreateOfflineApprovalChallenge(context.Background(), reqAppr, StartApprovalInput{
		ActionKey:      "sites.delete",
		Method:         http.MethodDelete,
		Path:           "/api/admin/sites/site-123",
		TargetResource: "站点 site-123",
	})
	if err != nil {
		t.Fatalf("create offline approval challenge: %v", err)
	}
	apprQR := decodeQRPayload(t, apprCh.QRPayload)
	apprCanonical := OfflineCanonicalSignPayload(clientID, apprQR.Host, apprQR.Act, apprQR.CID, "dev_phone_1", apprQR.Exp, "")
	apprProofBytes, _ := json.Marshal(OfflineProof{
		V: 1, CID: apprQR.CID, DID: "dev_phone_1", Act: apprQR.Act, Exp: apprQR.Exp,
		Sig: signTestOfflineP256(t, phonePriv, apprCanonical),
	})
	manualCode := OfflineProofCodePrefix + base64.RawURLEncoding.EncodeToString(apprProofBytes)
	manualBody, _ := json.Marshal(map[string]string{
		"code":      manualCode,
		"pollToken": apprCh.PollToken,
	})
	apprSubmitRes, err := mgr2.SubmitOfflineProof(context.Background(), reqAppr, manualBody)
	if err != nil {
		t.Fatalf("submit manual offline approval code: %v", err)
	}
	if apprSubmitRes.ApprovalToken == "" {
		t.Fatalf("expected approvalToken in manual paste response: %+v", apprSubmitRes)
	}

	guard := ApprovalGuard(mgr2)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("deleted"))
	}))

	// 4a. 无票据 -> 428
	w428 := httptest.NewRecorder()
	delReq := httptest.NewRequest(http.MethodDelete, "/api/admin/sites/site-123", nil)
	delReq = delReq.WithContext(context.WithValue(delReq.Context(), pluginsdk.CtxKeyAuthSubject, "alice"))
	guard.ServeHTTP(w428, delReq)
	if w428.Code != http.StatusPreconditionRequired {
		t.Fatalf("expected 428 without approval token, got %d", w428.Code)
	}

	// 4b. 路径不匹配 -> 403
	wWrongPath := httptest.NewRecorder()
	wrongReq := httptest.NewRequest(http.MethodDelete, "/api/admin/sites/other-999", nil)
	wrongReq.Header.Set(HeaderApprovalToken, apprSubmitRes.ApprovalToken)
	wrongReq = wrongReq.WithContext(context.WithValue(wrongReq.Context(), pluginsdk.CtxKeyAuthSubject, "alice"))
	guard.ServeHTTP(wWrongPath, wrongReq)
	if wWrongPath.Code != http.StatusForbidden {
		t.Fatalf("expected 403 for mismatched path, got %d", wWrongPath.Code)
	}

	// 4c. 正确路径+主体+离线审批票据 -> 200
	wOK := httptest.NewRecorder()
	okReq := httptest.NewRequest(http.MethodDelete, "/api/admin/sites/site-123", nil)
	okReq.Header.Set(HeaderApprovalToken, apprSubmitRes.ApprovalToken)
	okReq = okReq.WithContext(context.WithValue(okReq.Context(), pluginsdk.CtxKeyAuthSubject, "alice"))
	guard.ServeHTTP(wOK, okReq)
	if wOK.Code != http.StatusOK {
		t.Fatalf("expected 200 with valid offline approval token, got %d: %s", wOK.Code, wOK.Body.String())
	}

	// 4d. 一次性防重放 -> 403
	wReplay := httptest.NewRecorder()
	guard.ServeHTTP(wReplay, okReq)
	if wReplay.Code != http.StatusForbidden {
		t.Fatalf("expected 403 on replaying offline approval token, got %d", wReplay.Code)
	}

	// 5. 本地离线审计队列已落盘（2 条：login + approve），恢复在线后回传清空
	if got := mgr2.OfflineTrustStatus().PendingAuditCount; got != 2 {
		t.Fatalf("expected 2 pending offline audit events, got %d", got)
	}
	// 重启后仍保留未回传审计
	mgr3, err := NewManager(cfgPath, vault, nil)
	if err != nil {
		t.Fatalf("reload manager for audit flush: %v", err)
	}
	mgr3.SetHTTPClient(ts.Client())
	if got := mgr3.OfflineTrustStatus().PendingAuditCount; got != 2 {
		t.Fatalf("expected 2 pending offline audit events after reload, got %d", got)
	}
	flushed, err := mgr3.FlushOfflineAudit(context.Background())
	if err != nil || flushed != 2 {
		t.Fatalf("flush offline audit failed: flushed=%d err=%v", flushed, err)
	}
	if len(auditReceived) != 2 || auditReceived[0].Action != OfflineActionLogin || auditReceived[1].Action != OfflineActionApprove {
		t.Fatalf("unexpected received audits: %+v", auditReceived)
	}
	if got := mgr3.OfflineTrustStatus().PendingAuditCount; got != 0 {
		t.Fatalf("expected 0 pending audits after flush, got %d", got)
	}

	// 6. 篡改落盘的 trustJwt 后必须立即拒绝（证明不会轻信明文）
	trustPath := filepath.Join(dir, OfflineTrustFileName)
	rawTrust, err := os.ReadFile(trustPath)
	if err != nil {
		t.Fatalf("read trust file: %v", err)
	}
	var tampered persistedOfflineTrust
	if err := json.Unmarshal(rawTrust, &tampered); err != nil {
		t.Fatalf("unmarshal trust file: %v", err)
	}
	tampered.TrustJWT = tampered.TrustJWT[:len(tampered.TrustJWT)-4] + "AAAA"
	if err := saveJSONFileAtomic(trustPath, tampered); err != nil {
		t.Fatalf("write tampered trust file: %v", err)
	}
	mgrTampered, err := NewManager(cfgPath, vault, nil)
	if err != nil {
		t.Fatalf("reload tampered manager: %v", err)
	}
	if mgrTampered.IsOfflineFallbackReady() {
		t.Fatalf("tampered trustJwt must NOT be considered ready")
	}

	// 7. v2.8+ 高权缓存直通：StartApproval 收到 approved + approvalJwt 立即验签并通过 ApprovalGuard
	readyCode.Store(http.StatusOK)
	elevResp, err := mgr3.StartApproval(context.Background(), reqAppr, StartApprovalInput{
		ActionKey: "sites.delete",
		Method:    http.MethodDelete,
		Path:      "/api/admin/sites/site-elev",
	})
	if err != nil {
		t.Fatalf("start approval with elevation cache: %v", err)
	}
	if elevResp.Status != "approved" || elevResp.ApprovalJWT == "" || !elevResp.ElevationCached {
		t.Fatalf("unexpected elevation approval resp: %+v", elevResp)
	}
	wElev := httptest.NewRecorder()
	elevReq := httptest.NewRequest(http.MethodDelete, "/api/admin/sites/site-elev", nil)
	elevReq.Header.Set(HeaderApprovalToken, elevResp.ApprovalJWT)
	elevReq = elevReq.WithContext(context.WithValue(elevReq.Context(), pluginsdk.CtxKeyAuthSubject, "alice"))
	ApprovalGuard(mgr3)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(wElev, elevReq)
	if wElev.Code != http.StatusOK {
		t.Fatalf("expected 200 for elevation-cached approvalJwt, got %d: %s", wElev.Code, wElev.Body.String())
	}
}
