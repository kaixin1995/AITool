package codex

// G6.2 黄金回归：.NET AITool.Infrastructure/Codex 真实解析器导出样本
//（CodexJwtParser / CodexCredentialParser / CodexUsageParser / QuotaResetLabelFormatter /
// OAuthRefreshRefusedException.IsCredentialRejection / CodexOAuthClient.BuildAuthorizeUrlAsync）。

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"
)

type codexOAuthFixture struct {
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	FileName   *string         `json:"fileName"`
	Status     int             `json:"status"`
	ObservedAt int64           `json:"observedAt"`
	Input      json.RawMessage `json:"input"`
	Output     json.RawMessage `json:"output"`
}

func TestGoldenCodexOAuth(t *testing.T) {
	data, err := os.ReadFile("../../../../test/fixtures/dotnet-codexoauth.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []codexOAuthFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	if len(all) == 0 {
		t.Fatal("夹具为空")
	}
	for _, fx := range all {
		fx := fx
		t.Run(fx.Name, func(t *testing.T) {
			switch fx.Kind {
			case "jwt":
				var idToken string
				mustUnmarshal(t, fx.Input, &idToken)
				var got any
				if claims := ParseJWT(idToken); claims != nil {
					// 指针字段直接序列化：nil → null、空串 → ""，忠实保留 .NET string? 的区别。
					got = map[string]any{
						"accountId": claims.AccountID, "email": claims.Email,
						"planType": claims.PlanType, "userId": claims.UserID,
						"subscriptionWindowStart": unixOrNull(claims.SubscriptionWindowStart),
						"subscriptionWindowEnd":   unixOrNull(claims.SubscriptionWindowEnd),
					}
				}
				assertGolden(t, fx.Output, got)
			case "cred":
				var body string
				mustUnmarshal(t, fx.Input, &body)
				r := ParseCredential(body, derefString(fx.FileName))
				got := map[string]any{
					"success": r.Success, "error": r.Error, "fileName": fileNameAsFixture(r.FileName, fx.FileName),
					"displayName": r.DisplayName, "typeInferred": r.TypeInferred,
					"accessToken": r.AccessToken, "refreshToken": r.RefreshToken,
					"idTokenPresent": r.IDToken != nil, "accountId": r.AccountID,
					"email": r.Email, "planType": r.PlanType,
					"tokenExpiresAt": unixOrNull(r.TokenExpiresAt),
				}
				assertGolden(t, fx.Output, got)
			case "usage":
				var body string
				mustUnmarshal(t, fx.Input, &body)
				observed := time.Unix(fx.ObservedAt, 0).UTC()
				r := ParseUsage(body, &observed)
				windows := make([]any, 0, len(r.Windows))
				for _, w := range r.Windows {
					windows = append(windows, map[string]any{
						"id": w.ID, "label": w.Label, "usedPercent": w.UsedPercent,
						"resetAtUtc": unixOrNull(w.ResetAtUTC), "limitWindowSeconds": w.LimitWindowSeconds,
					})
				}
				assertGolden(t, fx.Output, map[string]any{"planType": nullablePlanType(r.PlanType), "windows": windows})
			case "resetlabel":
				var seconds int64
				mustUnmarshal(t, fx.Input, &seconds)
				assertGolden(t, fx.Output, FormatResetLabel(time.Duration(seconds)*time.Second))
			case "refusal":
				var body string
				mustUnmarshal(t, fx.Input, &body)
				assertGolden(t, fx.Output, IsCredentialRejection(fx.Status, body))
			case "authorize_url":
				var want string
				mustUnmarshal(t, fx.Output, &want)
				client := NewOAuthClient(nil)
				got, err := client.BuildAuthorizeURL(stateSample, verifierSample)
				if err != nil {
					t.Fatal(err)
				}
				if got != want {
					t.Fatalf("授权 URL 不一致:\n want = %s\n got  = %s", want, got)
				}
				// 键序逐项对齐（FormUrlEncodedContent 插入序）。
				assertKeyOrder(t, want, got)
			default:
				t.Fatalf("未知夹具类型: %s", fx.Kind)
			}
		})
	}
}

// 与导出器一致的固定 state / verifier。
const (
	stateSample    = "MDEyMzQ1Njc4OWFiY2RlZjAxMjM0NTY3ODlhYmNkZWY"
	verifierSample = "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8gISIjJCUmJygpKissLS4vMDEyMzQ1Njc4OTo7PD0-P0BBQkNERUZHSElKS0xNTk9QUVJTVFVWV1hZWltcXV5fYGFiY2RlZmdoaWprbG1ub3BxcnN0dXZ3eHl6"
)

func mustUnmarshal(t *testing.T, raw json.RawMessage, dest any) {
	t.Helper()
	if err := json.Unmarshal(raw, dest); err != nil {
		t.Fatalf("输入解析失败: %v\n%s", err, raw)
	}
}

// fileNameAsFixture Go API 用空串表示「未提供文件名」，.NET 用 null：
// 夹具未带 fileName 键（.NET 传 null）时 Go 侧对应输出 nil；其余原样保留。
func fileNameAsFixture(got *string, fixtureFile *string) any {
	if fixtureFile == nil {
		return nil
	}
	return got
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// nullablePlanType 仅用于用量解析失败路径：.NET 解析失败返回 planType=null，
// Go 用空串表示同一状态（成功但无 plan_type 时为 "Unknown"，可区分）。
func nullablePlanType(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func unixOrNull(t *time.Time) any {
	if t == nil {
		return nil
	}
	return t.Unix()
}

// assertGolden 归一化后深比较：Go 侧把 null 与 "" 视为同一（.NET string? 的 null/空串
// 在导出 JSON 中分别为 null 与 ""，按 nullable() 对齐），数字统一为 float64。
func assertGolden(t *testing.T, wantRaw json.RawMessage, got any) {
	t.Helper()
	var want any
	dec := json.NewDecoder(strings.NewReader(string(wantRaw)))
	dec.UseNumber()
	if err := dec.Decode(&want); err != nil {
		t.Fatalf("want 解析失败: %v", err)
	}
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("got 序列化失败: %v", err)
	}
	var gotNorm any
	dec2 := json.NewDecoder(strings.NewReader(string(gotBytes)))
	dec2.UseNumber()
	if err := dec2.Decode(&gotNorm); err != nil {
		t.Fatalf("got 解析失败: %v", err)
	}
	if !reflect.DeepEqual(normalizeJSON(want), normalizeJSON(gotNorm)) {
		t.Fatalf("语义不一致:\n want = %s\n got  = %s", wantRaw, gotBytes)
	}
}

// normalizeJSON 数字 → float64（消除 100 vs 100.0 之类的表示差异）；其余保持。
func normalizeJSON(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, val := range t {
			out[k] = normalizeJSON(val)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, val := range t {
			out[i] = normalizeJSON(val)
		}
		return out
	case json.Number:
		f, _ := t.Float64()
		return f
	}
	return v
}

// assertKeyOrder 断言两个 URL 的 query 键序完全一致。
func assertKeyOrder(t *testing.T, wantURL, gotURL string) {
	t.Helper()
	wantKeys := queryKeys(t, wantURL)
	gotKeys := queryKeys(t, gotURL)
	if !reflect.DeepEqual(wantKeys, gotKeys) {
		t.Fatalf("query 键序不一致:\n want = %v\n got  = %v", wantKeys, gotKeys)
	}
}

func queryKeys(t *testing.T, raw string) []string {
	t.Helper()
	idx := strings.Index(raw, "?")
	if idx < 0 {
		t.Fatalf("URL 无 query: %s", raw)
	}
	var keys []string
	for _, pair := range strings.Split(raw[idx+1:], "&") {
		if i := strings.Index(pair, "="); i >= 0 {
			keys = append(keys, pair[:i])
		} else {
			keys = append(keys, pair)
		}
	}
	return keys
}
