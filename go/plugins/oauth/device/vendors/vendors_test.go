package vendors

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/pem"
	"strings"
	"testing"
	"time"
)

func TestRegistryContainsAll12VendorsInOrder(t *testing.T) {
	reg := NewRegistry(Deps{})
	all := reg.All()
	if len(all) != 12 {
		t.Fatalf("expected 12 vendors, got %d", len(all))
	}
	want := []string{
		"minimax-cn", "minimax-global",
		"workbuddy-cn", "workbuddy-global",
		"qoder", "qoder-cn",
		"trae-cn", "trae-global",
		"kiro", "copilot", "claude", "zcode",
	}
	for i, k := range want {
		if all[i].VendorKey() != k {
			t.Fatalf("vendor[%d] want %s got %s", i, k, all[i].VendorKey())
		}
		if reg.Find(strings.ToUpper(k)) == nil {
			t.Fatalf("case-insensitive lookup failed for %s", k)
		}
	}
}

func TestMiniMaxSignAndParsers(t *testing.T) {
	qs, sig, yy := MiniMaxSignHeaders("/matrix/api/v1/commerce/get_membership_info", map[string]string{
		"client":  "mcode",
		"user_id": "123",
	}, "{}", 1700000000, 1700000000123)
	if qs != "client=mcode&user_id=123" {
		t.Fatalf("unexpected queryString: %s", qs)
	}
	if len(sig) != 32 || len(yy) != 32 {
		t.Fatalf("expected 32-hex md5 signatures: sig=%s yy=%s", sig, yy)
	}

	windows := ParseMiniMaxPlanWindows(`{
		"model_remains": [
			{ "model_name": "general", "current_interval_remaining_percent": 60, "current_interval_status": 0, "end_time": 1780000000000, "current_weekly_remaining_percent": 20, "current_weekly_status": 0, "weekly_end_time": 1780500000000 },
			{ "model_name": "hailuo", "current_interval_remaining_percent": 0, "current_interval_status": 2 }
		]
	}`)
	if len(windows) != 3 || windows[0].ID != "minimax_interval" || *windows[0].UsedPercent != 40 || *windows[2].UsedPercent != 100 {
		t.Fatalf("unexpected minimax windows: %+v", windows)
	}
	pt, bal := ParseMiniMaxMembership(`{"has_token_plan":true,"tier":"Pro","balance":123.5}`)
	if pt != "M Plan Pro" || bal != "123.5 积分" {
		t.Fatalf("unexpected membership: pt=%s bal=%s", pt, bal)
	}
	snap := SerializeMiniMaxSnapshot(strPtr("M Plan Pro · 余额 123.5 积分"), windows)
	cached := ParseMiniMaxCached(snap)
	if cached == nil || len(cached.Windows) != 3 {
		t.Fatalf("cached roundtrip failed: %+v", cached)
	}
}

func TestQoderCosyHeadersAndParser(t *testing.T) {
	headers, err := BuildQoderCosyHeaders("https://api3.qoder.sh/algo/api/v2/model/list?Encode=1", "u1", "alice", "a@b.com", "tok", "mach-1", 1700000000)
	if err != nil {
		t.Fatalf("BuildQoderCosyHeaders failed: %v", err)
	}
	if !strings.HasPrefix(headers["Authorization"], "Bearer COSY.") {
		t.Fatalf("unexpected COSY auth header: %s", headers["Authorization"])
	}
	if headers["Cosy-Key"] == "" || headers["Cosy-User"] != "u1" {
		t.Fatalf("missing required cosy headers: %+v", headers)
	}

	q := ParseQoderUsage(`{"displayMode":"qoder","qoderUsage":{"userType":"Pro","userQuota":{"total":2000,"used":500,"name":"Credits","unit":"credits"}}}`)
	if q == nil || !q.Success || len(q.Windows) != 1 || *q.Windows[0].UsedPercent != 25 {
		t.Fatalf("unexpected qoder quota: %+v", q)
	}
}

func TestTraeP256SignAndVerify(t *testing.T) {
	priv, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	der, _ := x509.MarshalPKCS8PrivateKey(priv)
	privPEM := string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der}))

	sigB64, err := SignTraeDeviceProof(privPEM, "en1oxy7wnw8j9n", "rt-1", 1700000000, "abc123")
	if err != nil {
		t.Fatalf("sign failed: %v", err)
	}
	sigDER, err := base64.StdEncoding.DecodeString(sigB64)
	if err != nil {
		t.Fatal(err)
	}
	digest := sha256.Sum256([]byte("POST\n/trae/api/v3/oauth/ExchangeToken\nen1oxy7wnw8j9n\nrt-1\n1700000000\nabc123"))
	if !ecdsa.VerifyASN1(&priv.PublicKey, digest[:], sigDER) {
		t.Fatal("ECDSA signature verification failed")
	}
}

func TestWorkBuddySummaryAndSnapshotIsolation(t *testing.T) {
	fp1 := DeriveWorkBuddyFingerprint("machine", "u123")
	fp2 := DeriveWorkBuddyFingerprint("machine", "u123")
	if len(fp1) != 36 || fp1 != fp2 {
		t.Fatalf("unexpected workbuddy fingerprint: %s vs %s", fp1, fp2)
	}
	now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
	root, ok := TryExtractWorkBuddySummaryRoot(`{"data":{"SubscriptionPackageName":"Pro","IsPaidUser":true,"Packages":[{"PackageCode":"TCACA_code_002_AkiJS3ZHF5"}],"CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":1000,"CycleUsedCapacity":250},{"Kind":"extra","CycleTotalCapacity":500,"CycleUsedCapacity":100}]}}`)
	if !ok {
		t.Fatal("expected summary root")
	}
	res := ParseWorkBuddySummary(root, nil, false, now)
	if res == nil || len(res.Windows) != 3 || res.Windows[0].ID != "wb_credits" || *res.Windows[0].UsedPercent != 25 {
		t.Fatalf("unexpected workbuddy summary: %+v", res)
	}
	snap := SerializeWorkBuddySnapshot("workbuddy-cn", res.PlanType, res.Windows)
	if ParseWorkBuddySnapshot(snap, "workbuddy-global") != nil {
		t.Fatal("snapshot must not cross vendor boundaries")
	}
	if round := ParseWorkBuddySnapshot(snap, "workbuddy-cn"); round == nil || len(round.Windows) != 3 {
		t.Fatalf("expected workbuddy-cn snapshot, got %+v", round)
	}
}

func TestCopilotAndKiroQuotaParsers(t *testing.T) {
	cp := ParseCopilotUsage(`{"quota_snapshots":{"chat":{"percent_remaining":80},"premium_interactions":{"percent_remaining":25}}}`)
	if cp == nil || len(cp.Windows) != 2 || *cp.Windows[0].UsedPercent != 20 || *cp.Windows[1].UsedPercent != 75 {
		t.Fatalf("unexpected copilot quota: %+v", cp)
	}
	kr := ParseKiroUsage(`{"usageBreakdownList":[{"currentUsageWithPrecision":15,"usageLimitWithPrecision":100,"freeTrialInfo":{"freeTrialStatus":"ACTIVE","currentUsageWithPrecision":5,"usageLimitWithPrecision":50}}]}`)
	if kr == nil || len(kr.Windows) != 2 || *kr.Windows[0].UsedPercent != 15 || *kr.Windows[1].UsedPercent != 10 {
		t.Fatalf("unexpected kiro quota: %+v", kr)
	}
}
