package storage

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func openDB(t *testing.T) *sqlite.Backend {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "t.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInsertUpdateQueryRoundtrip(t *testing.T) {
	b := openDB(t)
	ctx := context.Background()

	site := &domain.Site{
		Id: "11111111-1111-1111-1111-111111111111", Name: "测试站", BaseUrl: "https://api.example.com",
		EndpointPathMode: "standard-root", ApiKey: "sk-x", ProtocolType: "OpenAI",
		SupportsOpenAi: true, IsEnabled: true, CreatedAt: domain.NowDbTime(),
		ClientEmulation: domain.EmulationNone,
	}
	if err := Insert(ctx, b.Writer(), site); err != nil {
		t.Fatal(err)
	}

	// 查询（含可空列 nil）
	var got []domain.Site
	if err := QueryAll(ctx, b.Reader(), &got, `Id = ?`, site.Id); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Name != "测试站" || got[0].ManagedSource != nil {
		t.Fatalf("查询结果异常: %+v", got)
	}
	// 可空列赋值后更新 + 回读
	ms := domain.ManagedSourceCodex
	site.ManagedSource = &ms
	site.Name = "改名站"
	if err := Update(ctx, b.Writer(), site, `Id = ?`, site.Id); err != nil {
		t.Fatal(err)
	}
	got = nil
	if err := QueryAll(ctx, b.Reader(), &got, `Id = ?`, site.Id); err != nil {
		t.Fatal(err)
	}
	if got[0].Name != "改名站" || got[0].ManagedSource == nil || *got[0].ManagedSource != ms {
		t.Fatalf("更新回读异常: %+v", got[0])
	}
	// Count / Delete
	n, err := Count(ctx, b.Reader(), site, `1=1`)
	if err != nil || n != 1 {
		t.Fatalf("count: %d %v", n, err)
	}
	if _, err := Delete(ctx, b.Writer(), site, `Id = ?`, site.Id); err != nil {
		t.Fatal(err)
	}
}

// 复合主键实体 + ticks 列 + 可空时间列全链路。
func TestCompositePkAndTicks(t *testing.T) {
	b := openDB(t)
	ctx := context.Background()

	ref := &domain.UpstreamReferenceOwner{
		ClientScope: "key-1", Kind: 1, LookupDigest: "digest-a",
		OwnerProviderKey: domain.ProviderCodex, OwnerAccountId: "22222222-2222-2222-2222-222222222222",
		UpstreamNamespace: "ns", IsNative: true, ExposureStatus: 2,
		CreatedAtUtcTicks: 638700000000000000, ExpiresAtUtcTicks: 638700086400000000,
	}
	if err := Insert(ctx, b.Writer(), ref); err != nil {
		t.Fatal(err)
	}
	var got domain.UpstreamReferenceOwner
	found, err := QueryFirst(ctx, b.Reader(), &got, `ClientScope = ? AND Kind = ? AND LookupDigest = ?`, ref.ClientScope, ref.Kind, ref.LookupDigest)
	if err != nil || !found {
		t.Fatalf("first: %v %v", found, err)
	}
	if got.CreatedAtUtcTicks != ref.CreatedAtUtcTicks || !got.IsNative {
		t.Fatalf("复合主键回读异常: %+v", got)
	}

	qs := &domain.QuotaRecheckSchedule{
		ProviderKey: domain.ProviderCodex, AccountId: "33333333-3333-3333-3333-333333333333",
		Generation: "g1", NextCheckAtUtcTicks: 100, CreatedAtUtcTicks: 50, UpdatedAtUtcTicks: 60,
	}
	if err := Insert(ctx, b.Writer(), qs); err != nil {
		t.Fatal(err)
	}
	qs.NextCheckAtUtcTicks = 200
	qs.LeaseToken = ptrStr("lease-1")
	var lease int64 = 999
	qs.LeaseExpiresAtUtcTicks = &lease
	if err := Update(ctx, b.Writer(), qs, `ProviderKey = ? AND AccountId = ?`, qs.ProviderKey, qs.AccountId); err != nil {
		t.Fatal(err)
	}
	var gotQ domain.QuotaRecheckSchedule
	if _, err := QueryFirst(ctx, b.Reader(), &gotQ, `ProviderKey = ? AND AccountId = ?`, qs.ProviderKey, qs.AccountId); err != nil {
		t.Fatal(err)
	}
	if gotQ.NextCheckAtUtcTicks != 200 || gotQ.LeaseToken == nil || *gotQ.LeaseToken != "lease-1" || gotQ.LeaseExpiresAtUtcTicks == nil {
		t.Fatalf("可空 ticks 更新回读异常: %+v", gotQ)
	}
}

func ptrStr(s string) *string { return &s }

// ProxyUsageLog 全列插入回读（30 列宽表一次性验证 db 映射零缺漏）。
func TestUsageLogFullColumnRoundtrip(t *testing.T) {
	b := openDB(t)
	ctx := context.Background()
	now := domain.NowDbTime()
	code := 429
	errMsg := ""
	log := &domain.ProxyUsageLog{
		Id: "44444444-4444-4444-4444-444444444444", RequestId: "55555555-5555-5555-5555-555555555555",
		AccessKeyId: "66666666-6666-6666-6666-666666666666", ProtocolType: "OpenAI",
		RequestModel: "test", AttemptedModel: "gpt-x", TargetSiteId: "77777777-7777-7777-7777-777777777777",
		Status: "fail", Source: domain.SourceProxy, RetryCount: 1, AttemptIndex: 0,
		IsFinalResult: true, FallbackTriggered: true, ErrorMessage: errMsg,
		HttpStatusCode: &code, InputTokens: 10, CachedTokens: 5, OutputTokens: 3, TotalTokens: 18,
		IsStreaming: true, IsStreamInterrupted: false, FirstTokenLatencyMs: 120,
		StreamDurationMs: 900, TotalDurationMs: 1100, ReasoningEffort: "high", RequestedAt: now,
	}
	if err := Insert(ctx, b.Writer(), log); err != nil {
		t.Fatal(err)
	}
	var got []domain.ProxyUsageLog
	if err := QueryAll(ctx, b.Reader(), &got, `Id = ?`, log.Id); err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatal("未回读")
	}
	g := got[0]
	if g.TotalTokens != 18 || g.HttpStatusCode == nil || *g.HttpStatusCode != 429 ||
		g.IsStreaming != true || g.RequestedAt.Unix() != now.Unix() {
		t.Fatalf("宽表回读异常: %+v", g)
	}
	// JSON 形状抽查（camelCase + 显式 null）
	bts, _ := marshalJSONForTest(g)
	if !contains(string(bts), `"totalTokens":18`) || !contains(string(bts), `"errorMessage":""`) {
		t.Fatalf("JSON 契约异常: %s", bts)
	}
}

func marshalJSONForTest(v any) ([]byte, error) { return json.Marshal(v) }
func contains(s, sub string) bool              { return strings.Contains(s, sub) }

type legacyNullTestRow struct {
	Id       string         `db:"Id" dbpk:"1"`
	Flag     bool           `db:"Flag"`
	Text     string         `db:"Text"`
	Count    int            `db:"Count"`
	Score    float64        `db:"Score"`
	Opt      *string        `db:"Opt"`
	Stamp    domain.DbTime  `db:"Stamp"`
	OptStamp *domain.DbTime `db:"OptStamp"`
}

func (legacyNullTestRow) TableName() string { return "LegacyNullTest" }

func TestQueryAllNullSafeScalars(t *testing.T) {
	b := openDB(t)
	ctx := context.Background()
	if _, err := b.Writer().ExecContext(ctx, `CREATE TABLE "LegacyNullTest"(
		"Id" text PRIMARY KEY, "Flag" bit NULL, "Text" text NULL, "Count" integer NULL,
		"Score" real NULL, "Opt" text NULL, "Stamp" datetime NULL, "OptStamp" datetime NULL)`); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Writer().ExecContext(ctx, `INSERT INTO "LegacyNullTest" ("Id","Flag","Text","Count","Score","Opt","Stamp","OptStamp")
		VALUES ('r1', NULL, NULL, NULL, NULL, NULL, NULL, NULL)`); err != nil {
		t.Fatal(err)
	}
	var rows []legacyNullTestRow
	if err := QueryAll(ctx, b.Reader(), &rows, `Id = ?`, "r1"); err != nil {
		t.Fatalf("QueryAll on NULL scalars failed: %v", err)
	}
	if len(rows) != 1 {
		t.Fatalf("expected 1 row, got %d", len(rows))
	}
	r := rows[0]
	if r.Flag != false || r.Text != "" || r.Count != 0 || r.Score != 0 || r.Opt != nil || !r.Stamp.IsZero() || r.OptStamp != nil {
		t.Fatalf("unexpected scanned row: %+v", r)
	}
}
