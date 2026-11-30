package codex

// G6.2 黄金回归：.NET CodexModelCatalog / CodexModelFetcher / CodexClientVersionResolver
// 真实输出导出样本（dotnet-codexmodels.json 的 codexcatalog_* / codexmodels_* / codexversion_*）。
//
// 目录刷新样本依赖 .NET 导出时的进程级共享状态顺序：exporter 全程用 public 构造（SharedState），
// 故 reject 样本的 before 已是前面 primary_ok 刷新后的列表。本测试用同一个目录实例（独立 state）
// 按夹具文件顺序驱动以复现该状态序列。

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

type modelsFixture struct {
	Name          string          `json:"name"`
	Kind          string          `json:"kind"`
	Input         json.RawMessage `json:"input"`
	Output        json.RawMessage `json:"output"`
	Request       json.RawMessage `json:"request"`
	AccountID     string          `json:"accountId"`
	Token         string          `json:"token"`
	ClientVersion string          `json:"clientVersion"`
	UserAgent     string          `json:"userAgent"`
}

type sourcePlan struct {
	Status int    `json:"status"`
	Body   string `json:"body"`
}

func TestGoldenCodexModels(t *testing.T) {
	data, err := os.ReadFile("../../../../test/fixtures/dotnet-codexmodels.json")
	if err != nil {
		t.Skipf("夹具缺失: %v", err)
	}
	var all []modelsFixture
	if err := json.Unmarshal(data, &all); err != nil {
		t.Fatal(err)
	}
	var fixtures []modelsFixture
	for _, fx := range all {
		// Kind 形如 catalog_plan / catalog_refresh / models_fetch / codexversion（前缀在 Name 上）。
		if strings.HasPrefix(fx.Kind, "catalog_") || strings.HasPrefix(fx.Kind, "models_") || fx.Kind == "codexversion" || strings.HasPrefix(fx.Kind, "period_") {
			fixtures = append(fixtures, fx)
		}
	}
	// 样本数硬断言：过滤条件写错会静默少测（曾按 Kind 的 codex 前缀过滤只命中 13 个）。
	if len(fixtures) != 67 {
		t.Fatalf("样本数不符: 期望 67，实际 %d", len(fixtures))
	}

	// ---- 目录：独立 state，跨样本共享（模拟进程级 SharedState）；双源由 path 区分 ----
	var primary, secondary sourcePlan
	var hits int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		plan := primary
		if strings.Contains(r.URL.Path, "/secondary/") {
			plan = secondary
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(plan.Status)
		_, _ = w.Write([]byte(plan.Body))
	}))
	t.Cleanup(server.Close)
	catalog := NewModelCatalogWithState(server.Client(), newCatalogState())
	catalog.RemoteURLs = []string{server.URL + "/primary/models.json", server.URL + "/secondary/models.json"}
	catalog.Logf = func(string, ...any) {}

	for _, fx := range fixtures {
		fx := fx
		t.Run(fx.Name, func(t *testing.T) {
			switch fx.Kind {
			case "catalog_plan", "catalog_plan_after":
				assertEqJSON(t, fx.Output, catalog.GetModelsForPlan(derefString(mustStringPtr(t, fx.Input))))

			case "catalog_refresh":
				// 单输入：两源同响应。
				body := string(mustStringRaw(t, fx.Input))
				primary, secondary = sourcePlan{200, body}, sourcePlan{200, body}
				hits = 0
				got := catalog.TryRefreshFromRemote(context.Background())
				assertSubsetJSON(t, fx.Output, map[string]any{"success": got.Success, "changed": got.Changed, "source": sourceLabel(got.Source)})

			case "catalog_refresh_reject":
				body := string(mustStringRaw(t, fx.Input))
				primary, secondary = sourcePlan{200, body}, sourcePlan{200, body}
				before := catalog.GetModelsForPlan("free")
				hits = 0
				got := catalog.TryRefreshFromRemote(context.Background())
				assertEqJSON(t, fx.Output, map[string]any{
					"success": got.Success, "changed": got.Changed, "error": nullableStr(got.Error),
					"before": before, "after": catalog.GetModelsForPlan("free"), "hits": hits,
				})

			case "catalog_sources":
				var in struct{ Primary, Secondary sourcePlan }
				mustJSON(t, fx.Input, &in)
				primary, secondary = in.Primary, in.Secondary
				hits = 0
				got := catalog.TryRefreshFromRemote(context.Background())
				source := any(nil)
				if got.Source != "" {
					if strings.Contains(got.Source, "/secondary/") {
						source = "secondary"
					} else {
						source = "primary"
					}
				}
				assertEqJSON(t, fx.Output, map[string]any{
					"success": got.Success, "changed": got.Changed, "error": nullableStr(got.Error),
					"source": source, "hits": hits,
				})

			case "models_fetch":
				body := string(mustStringRaw(t, fx.Input))
				var wantRequest map[string]any
				mustJSON(t, fx.Request, &wantRequest)
				models, rec := fetchModels(t, body, http.StatusOK, fx.AccountID, fx.Token, stubVersions{version: fx.ClientVersion, userAgent: fx.UserAgent})
				assertEqJSON(t, fx.Output, modelsToJSON(models))
				assertRequestShape(t, wantRequest, rec)

			case "models_fetch_error":
				var status int
				mustJSON(t, fx.Input, &status)
				var want string
				mustJSON(t, fx.Output, &want)
				_, rec := fetchModels(t, `{"error":"x"}`, status, "a", "t", stubVersions{version: "0.153.3", userAgent: "Codex Desktop/0.153.3 (Windows 10.0.19045; x86_64)"})
				switch want {
				case "unauthorized":
					if !errors.Is(rec.err, ErrModelAccessTokenUnauthorized) {
						t.Fatalf("应返回 ErrModelAccessTokenUnauthorized: %v", rec.err)
					}
				case "http_error":
					if rec.err == nil || errors.Is(rec.err, ErrModelAccessTokenUnauthorized) {
						t.Fatalf("应为 HTTP 错误: %v", rec.err)
					}
				default:
					t.Fatalf("未知期望: %s", want)
				}

			case "codexversion":
				var in struct {
					ProfileJSON *string `json:"profileJson"`
					Configured  string  `json:"configured"`
				}
				mustJSON(t, fx.Input, &in)
				resolver := &ClientVersionResolver{Profiles: stubProfileSource{in.ProfileJSON}, ClientVersion: in.Configured}
				if fx.Name == "codexversion_catalog_throws_fallback" {
					resolver.Profiles = throwingProfileSource{}
				}
				info, err := resolver.Resolve(context.Background())
				if err != nil {
					t.Fatalf("Resolve 不应抛错（模板库失败须静默回退）: %v", err)
				}
				assertEqJSON(t, fx.Output, map[string]any{
					"clientVersion": info.ClientVersion, "userAgent": info.UserAgent, "source": info.Source,
				})

			case "period_isgeneral":
				var id *string
				mustJSON(t, fx.Input, &id)
				assertEqJSON(t, fx.Output, IsGeneralWindow(derefString(id)))
			case "period_links":
				var in []struct {
					Id, AccountId, WindowId         string
					DurationSeconds                 float64
					StartAt, ResetAt                int64
					EndAt                           *int64
					BoundaryUncertain               bool
					FirstObservedAt, LastObservedAt int64
					UsedPercent                     *float64
				}
				mustJSON(t, fx.Input, &in)
				periods := make([]domain.CodexQuotaPeriod, 0, len(in))
				for _, r := range in {
					p := domain.CodexQuotaPeriod{
						Id: r.Id, AccountId: r.AccountId, SiteId: "aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa", WindowId: r.WindowId,
						DurationSeconds: r.DurationSeconds, StartAt: domain.NewDbTime(time.Unix(r.StartAt, 0)), ResetAt: domain.NewDbTime(time.Unix(r.ResetAt, 0)),
						BoundaryUncertain: r.BoundaryUncertain, FirstObservedAt: domain.NewDbTime(time.Unix(r.FirstObservedAt, 0)),
						LastObservedAt: domain.NewDbTime(time.Unix(r.LastObservedAt, 0)), UsedPercent: r.UsedPercent,
					}
					if r.EndAt != nil {
						p.EndAt = dbTimePtr(time.Unix(*r.EndAt, 0))
					}
					periods = append(periods, p)
				}
				assertEqJSON(t, fx.Output, PreviousPeriodLinks(periods))

			default:
				t.Fatalf("未知类型 %s", fx.Kind)
			}
		})
	}
}

// ---- 模型拉取 ----

type recordedRequest struct {
	method, pathAndQuery, accept, authorization, originator, userAgent, accountID string
	err                                                                           error
}

func fetchModels(t *testing.T, body string, status int, accountID, token string, versions stubVersions) ([]RemoteModel, recordedRequest) {
	t.Helper()
	var rec recordedRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.method = r.Method
		rec.pathAndQuery = r.URL.Path
		if r.URL.RawQuery != "" {
			rec.pathAndQuery += "?" + r.URL.RawQuery
		}
		rec.accept = strings.Join(r.Header.Values("Accept"), "|")
		rec.authorization = r.Header.Get("Authorization")
		rec.originator = strings.Join(r.Header.Values("Originator"), "|")
		rec.userAgent = r.Header.Get("User-Agent")
		rec.accountID = strings.Join(r.Header.Values("Chatgpt-Account-Id"), "|")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	fetcher := NewModelFetcher(srv.Client(), versions)
	fetcher.Endpoint = srv.URL + "/backend-api/codex/models"
	models, err := fetcher.Fetch(context.Background(), token, accountID)
	rec.err = err
	return models, rec
}

type stubVersions struct{ version, userAgent string }

func (s stubVersions) Resolve(context.Context) (VersionInfo, error) {
	return VersionInfo{ClientVersion: s.version, UserAgent: s.userAgent, Source: "stub"}, nil
}

func modelsToJSON(list []RemoteModel) []map[string]string {
	out := make([]map[string]string, 0, len(list))
	for _, m := range list {
		out = append(out, map[string]string{"slug": m.Slug, "displayName": m.DisplayName})
	}
	return out
}

func assertRequestShape(t *testing.T, want map[string]any, got recordedRequest) {
	t.Helper()
	checks := []struct {
		name      string
		want, got string
	}{
		{"method", want["method"].(string), got.method},
		{"path", want["path"].(string), got.pathAndQuery},
		{"accept", want["accept"].(string), got.accept},
		{"authorization", want["authorization"].(string), got.authorization},
		{"originator", want["originator"].(string), got.originator},
	}
	for _, c := range checks {
		if c.want != c.got {
			t.Fatalf("请求 %s 不一致:\n want = %q\n got  = %q", c.name, c.want, c.got)
		}
	}
	if normUA(want["userAgent"].(string)) != normUA(got.userAgent) {
		t.Fatalf("请求 User-Agent 不一致:\n want = %q\n got  = %q", want["userAgent"], got.userAgent)
	}
	if want["accountId"] != got.accountID {
		t.Fatalf("请求 Chatgpt-Account-Id 不一致: want %q got %q", want["accountId"], got.accountID)
	}
}

// sourceLabel 来源 URL → primary/secondary 标签（.NET 样本导出 host 名）。
func sourceLabel(url string) any {
	if url == "" {
		return nil
	}
	if strings.Contains(url, "/secondary/") {
		return "secondary"
	}
	return "primary"
}

// assertSubsetJSON 仅比较 want 中出现的键（.NET 各样本的匿名对象键集不完全一致）。
func assertSubsetJSON(t *testing.T, wantRaw json.RawMessage, got map[string]any) {
	t.Helper()
	var want map[string]any
	if err := json.Unmarshal(wantRaw, &want); err != nil {
		t.Fatalf("want 解析失败: %v", err)
	}
	// 早期样本导出 host 名、后期样本导出 primary/secondary 标签：统一为标签。
	if host, ok := want["source"].(string); ok {
		if strings.Contains(host, "githubusercontent") {
			want["source"] = "secondary"
		} else if host != "" {
			want["source"] = "primary"
		}
	}
	wantNormalized, _ := json.Marshal(want)
	wantRaw = wantNormalized
	subset := map[string]any{}
	for k, v := range got {
		if _, has := want[k]; has {
			subset[k] = v
		}
	}
	assertEqJSON(t, wantRaw, subset)
}

func normUA(s string) string { return strings.NewReplacer("|", "", " ", "").Replace(s) }

// ---- 版本解析器的档案源桩 ----

// stubProfileSource 返回固定档案（nil = 档案不存在；HeadersJson 非法时 GetByKey 报错）。
type stubProfileSource struct{ raw *string }

func (s stubProfileSource) GetByKey(string) (*headerprofile.Profile, error) {
	if s.raw == nil {
		return nil, nil
	}
	var p headerprofile.Profile
	if err := json.Unmarshal([]byte(*s.raw), &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// throwingProfileSource 模板库读取抛异常（.NET 用 IHeaderProfileCatalogService 抛 InvalidOperationException）。
type throwingProfileSource struct{}

func (throwingProfileSource) GetByKey(string) (*headerprofile.Profile, error) {
	return nil, errors.New("boom")
}

// ---- JSON 辅助 ----

func mustStringPtr(t *testing.T, raw json.RawMessage) *string {
	t.Helper()
	var p *string
	if err := json.Unmarshal(raw, &p); err != nil {
		t.Fatalf("输入解析失败: %v\n%s", err, raw)
	}
	return p
}

// mustStringRaw 样本 input 为 JSON 字符串，解出一层得到原始文本。
func mustStringRaw(t *testing.T, raw json.RawMessage) []byte {
	t.Helper()
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("输入解析失败: %v\n%s", err, raw)
	}
	return []byte(s)
}

func nullableStr(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func mustJSON(t *testing.T, raw json.RawMessage, dest any) {
	t.Helper()
	if raw == nil {
		return
	}
	if err := json.Unmarshal(raw, dest); err != nil {
		t.Fatalf("输入解析失败: %v\n%s", err, raw)
	}
}

func assertEqJSON(t *testing.T, wantRaw json.RawMessage, got any) {
	t.Helper()
	gotBytes, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("got 序列化失败: %v", err)
	}
	var want, gotV any
	if json.Unmarshal(wantRaw, &want) != nil || json.Unmarshal(gotBytes, &gotV) != nil {
		t.Fatalf("解析失败: want=%s got=%s", wantRaw, gotBytes)
	}
	if !reflect.DeepEqual(want, gotV) {
		t.Fatalf("语义不一致:\n want = %s\n got  = %s", wantRaw, gotBytes)
	}
}
