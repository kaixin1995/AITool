package auth

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/golang-jwt/jwt/v5"

	"github.com/kaixin1995/AITool/go/internal/crypto"
	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/internal/zerogate"
)

func TestOfflineLoginEndpointsAndEmergencySessionCap(t *testing.T) {
	dir := t.TempDir()
	vault, err := crypto.OpenVault(filepath.Join(dir, ".master.key"))
	if err != nil {
		t.Fatalf("open vault: %v", err)
	}
	jwtSvc, err := crypto.NewJWTService(crypto.JWTOptions{
		Issuer:             "AITool",
		Audience:           "AIToolAdmin",
		SigningKey:         "0123456789abcdef0123456789abcdef",
		AccessTokenMinutes: 15,
		RefreshTokenDays:   7,
	}, nil)
	if err != nil {
		t.Fatalf("jwt svc: %v", err)
	}

	// 1. 验证应急令牌严格封顶 30 分钟且不签发 refreshToken
	tokCap, err := jwtSvc.IssueEmergencyTokens("alice", 4*time.Hour)
	if err != nil {
		t.Fatalf("issue emergency tokens: %v", err)
	}
	if tokCap.RefreshToken != "" {
		t.Fatalf("emergency session must NOT issue refreshToken")
	}
	if dur := time.Until(tokCap.AccessTokenExpiresAt); dur > 30*time.Minute+5*time.Second || dur < 29*time.Minute {
		t.Fatalf("expected emergency token ttl capped at 30m, got %v", dur)
	}
	claims, err := jwtSvc.ParseAccessToken(tokCap.AccessToken)
	if err != nil || claims.Subject != "alice" {
		t.Fatalf("parse emergency access token failed: claims=%+v err=%v", claims, err)
	}

	// 2. 端到端 HTTP 路由测试（经过 JWTGuard + ApiAuthWhitelist）
	rsaPriv, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatalf("gen rsa: %v", err)
	}
	phonePriv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen p256: %v", err)
	}
	pubRaw := make([]byte, 65)
	pubRaw[0] = 0x04
	phonePriv.X.FillBytes(pubRaw[1:33])
	phonePriv.Y.FillBytes(pubRaw[33:65])
	phonePubB64 := base64.StdEncoding.EncodeToString(pubRaw)

	const clientID = "zg_http_test"
	const clientSecret = "zgs_http_secret"
	var readyStatus atomic.Int32
	readyStatus.Store(http.StatusOK)

	var srvURL string
	zgTS := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/readyz":
			w.WriteHeader(int(readyStatus.Load()))
		case "/api/v1/offline-trust":
			now := time.Now().UTC()
			exp := now.Add(30 * 24 * time.Hour)
			devs := []zerogate.OfflineTrustedDevice{{
				DeviceID:                "dev_m1",
				DeviceName:              "Pixel 9",
				Username:                "alice",
				Groups:                  []string{"admin"},
				HardwareBiometric:       true,
				OfflineSignPublicKeyB64: phonePubB64,
			}}
			tok := jwt.NewWithClaims(jwt.SigningMethodRS256, jwt.MapClaims{
				"iss":      srvURL,
				"aud":      clientID,
				"typ":      "zerogate.offline_trust",
				"iat":      now.Unix(),
				"exp":      exp.Unix(),
				"ttl_days": 30,
				"devices":  devs,
			})
			tok.Header["kid"] = "k1"
			signed, _ := tok.SignedString(rsaPriv)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "enabled": true, "ttlDays": 30,
				"issuedAt": now.Format(time.RFC3339), "expiresAt": exp.Format(time.RFC3339),
				"deviceCount": 1, "devices": devs, "trustJwt": signed,
				"jwks": map[string]any{
					"keys": []map[string]any{{
						"kty": "RSA", "use": "sig", "alg": "RS256", "kid": "k1",
						"n": base64.RawURLEncoding.EncodeToString(rsaPriv.N.Bytes()),
						"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(rsaPriv.E)).Bytes()),
					}},
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer zgTS.Close()
	srvURL = zgTS.URL

	zgMgr, err := zerogate.NewManager(filepath.Join(dir, zerogate.FileName), vault, nil)
	if err != nil {
		t.Fatalf("new zerogate manager: %v", err)
	}
	zgMgr.SetHTTPClient(zgTS.Client())
	sec := clientSecret
	if _, err := zgMgr.Update(zerogate.UpdateRequest{
		IssuerURL:       srvURL,
		ClientID:        clientID,
		ClientSecret:    &sec,
		OIDCEnabled:     true,
		AllowLocalLogin: true,
	}); err != nil {
		t.Fatalf("update zerogate: %v", err)
	}
	if _, err := zgMgr.SyncOfflineTrust(context.Background()); err != nil {
		t.Fatalf("sync offline trust: %v", err)
	}

	p := &Plugin{
		Auth:     crypto.NewLocalAuthSettings(filepath.Join(dir, ".auth.json")),
		JWT:      jwtSvc,
		Limiter:  crypto.NewLoginRateLimitService(),
		ZeroGate: zgMgr,
	}
	router := chi.NewRouter()
	router.Use(JWTGuard(jwtSvc, kernel.ApiAuthWhitelist()))
	router.Route("/api/auth", p.mountRoutes)

	// 2a. /api/auth/status 暴露 offlineFallbackReady == true
	wStatus := httptest.NewRecorder()
	router.ServeHTTP(wStatus, httptest.NewRequest(http.MethodGet, "/api/auth/status", nil))
	if wStatus.Code != http.StatusOK {
		t.Fatalf("status failed: %d", wStatus.Code)
	}
	var statusBody map[string]any
	_ = json.Unmarshal(wStatus.Body.Bytes(), &statusBody)
	if statusBody["offlineFallbackReady"] != true {
		t.Fatalf("expected offlineFallbackReady=true, got %v", statusBody["offlineFallbackReady"])
	}

	// 2b. ZeroGate /readyz == 200 → POST /api/auth/offline/challenge 返回 409 Conflict
	w409 := httptest.NewRecorder()
	req409 := httptest.NewRequest(http.MethodPost, "https://app.example.com/api/auth/offline/challenge", nil)
	req409.Host = "app.example.com"
	router.ServeHTTP(w409, req409)
	if w409.Code != http.StatusConflict {
		t.Fatalf("expected 409 when ZeroGate online, got %d: %s", w409.Code, w409.Body.String())
	}

	// 2c. ZeroGate /readyz == 503 → 匿名创建挑战、手机匿名直连 submit、浏览器 poll & exchange
	readyStatus.Store(http.StatusServiceUnavailable)
	wCh := httptest.NewRecorder()
	reqCh := httptest.NewRequest(http.MethodPost, "https://app.example.com/api/auth/offline/challenge", nil)
	reqCh.Host = "app.example.com"
	router.ServeHTTP(wCh, reqCh)
	if wCh.Code != http.StatusOK {
		t.Fatalf("expected 200 challenge when ZeroGate offline, got %d: %s", wCh.Code, wCh.Body.String())
	}
	var chResp struct {
		Success bool                              `json:"success"`
		Data    zerogate.OfflineChallengeResponse `json:"data"`
	}
	_ = json.Unmarshal(wCh.Body.Bytes(), &chResp)
	u, _ := url.Parse(chResp.Data.QRPayload)
	rawQR, _ := base64.RawURLEncoding.DecodeString(u.Query().Get("d"))
	var qr zerogate.OfflineChallengeQR
	_ = json.Unmarshal(rawQR, &qr)

	canonical := zerogate.OfflineCanonicalSignPayload(clientID, qr.Host, qr.Act, qr.CID, "dev_m1", qr.Exp, "")
	hash := sha256.Sum256([]byte(canonical))
	rSig, sSig, _ := ecdsa.Sign(rand.Reader, phonePriv, hash[:])
	sig64 := make([]byte, 64)
	rSig.FillBytes(sig64[:32])
	sSig.FillBytes(sig64[32:])

	proofBytes, _ := json.Marshal(zerogate.OfflineProof{
		V: 1, CID: qr.CID, DID: "dev_m1", Act: qr.Act, Exp: qr.Exp,
		Sig: base64.RawURLEncoding.EncodeToString(sig64),
	})
	wSub := httptest.NewRecorder()
	router.ServeHTTP(wSub, httptest.NewRequest(http.MethodPost, "/api/auth/offline/submit", bytes.NewReader(proofBytes)))
	if wSub.Code != http.StatusOK {
		t.Fatalf("anonymous phone submit failed: %d: %s", wSub.Code, wSub.Body.String())
	}

	pollReqBody, _ := json.Marshal(map[string]string{"cid": chResp.Data.CID, "pollToken": chResp.Data.PollToken})
	wPoll := httptest.NewRecorder()
	router.ServeHTTP(wPoll, httptest.NewRequest(http.MethodPost, "/api/auth/offline/poll", bytes.NewReader(pollReqBody)))
	if wPoll.Code != http.StatusOK {
		t.Fatalf("poll failed: %d: %s", wPoll.Code, wPoll.Body.String())
	}
	var pollResp struct {
		Data zerogate.OfflinePollResult `json:"data"`
	}
	_ = json.Unmarshal(wPoll.Body.Bytes(), &pollResp)
	if pollResp.Data.Status != "verified" || pollResp.Data.ExchangeCode == "" {
		t.Fatalf("unexpected poll response: %+v", pollResp.Data)
	}

	exBody, _ := json.Marshal(map[string]string{"code": pollResp.Data.ExchangeCode})
	wEx := httptest.NewRecorder()
	router.ServeHTTP(wEx, httptest.NewRequest(http.MethodPost, "/api/auth/offline/exchange", bytes.NewReader(exBody)))
	if wEx.Code != http.StatusOK {
		t.Fatalf("exchange failed: %d: %s", wEx.Code, wEx.Body.String())
	}
	var exResp struct {
		Data tokenPayload `json:"data"`
	}
	_ = json.Unmarshal(wEx.Body.Bytes(), &exResp)
	if exResp.Data.AccessToken == "" || exResp.Data.RefreshToken != "" {
		t.Fatalf("expected non-empty accessToken and empty refreshToken, got %+v", exResp.Data)
	}
}
