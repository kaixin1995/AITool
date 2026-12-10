package metadata_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestParseAiTargetSpec(t *testing.T) {
	if got := metadata.ParseAiTargetSpec(""); got.Kind != "" {
		t.Fatalf("空串应返回空 kind: %+v", got)
	}
	if got := metadata.ParseAiTargetSpec("00000000-0000-0000-0000-000000000000"); got.Kind != "" {
		t.Fatalf("全零 GUID 应返回空 kind: %+v", got)
	}
	poolSpec := metadata.ParseAiTargetSpec("pool:11111111-1111-1111-1111-111111111111:qwen:7b-instruct")
	if poolSpec.Kind != metadata.AiTargetKindPool || poolSpec.PoolID != "11111111-1111-1111-1111-111111111111" || poolSpec.EntryName != "qwen:7b-instruct" {
		t.Fatalf("含冒号模型名的号池目标解析异常: %+v", poolSpec)
	}
	singleSpec := metadata.ParseAiTargetSpec("22222222-2222-2222-2222-222222222222")
	if singleSpec.Kind != metadata.AiTargetKindSingle || singleSpec.MappingID != "22222222-2222-2222-2222-222222222222" {
		t.Fatalf("单号映射 GUID 解析异常: %+v", singleSpec)
	}
}

func TestGetAiAssistantTargetsAndResolvePoolCandidates(t *testing.T) {
	dir := t.TempDir()
	backend, err := sqlite.Open(filepath.Join(dir, "ai_targets.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = backend.Close() })
	ctx := context.Background()
	if err := backend.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	now := domain.NowDbTime()

	siteA := "10000000-0000-0000-0000-000000000001"
	siteB := "10000000-0000-0000-0000-000000000002"
	modelID := "20000000-0000-0000-0000-000000000001"
	mapA := "30000000-0000-0000-0000-000000000001"
	mapB := "30000000-0000-0000-0000-000000000002"
	poolID := "40000000-0000-0000-0000-000000000001"

	for _, s := range []domain.Site{
		{Id: siteA, Name: "acc-a@example.com", BaseUrl: "https://a.example.com/v1", ApiKey: "sk-a", ProtocolType: "OpenAI", IsEnabled: true, CreatedAt: now},
		{Id: siteB, Name: "acc-b@example.com", BaseUrl: "https://b.example.com/v1", ApiKey: "sk-b", ProtocolType: "OpenAI", IsEnabled: true, CreatedAt: now},
	} {
		sc := s
		if err := storage.Insert(ctx, backend.Writer(), &sc); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.ModelLibraryItem{
		Id: modelID, ModelName: "gpt-5.2-codex", DisplayName: "gpt-5.2-codex", ModelType: "chat", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, mp := range []domain.SiteModelMapping{
		{Id: mapA, SiteId: siteA, ModelLibraryItemId: modelID, RemoteModelName: "gpt-5.2-codex", IsEnabled: true},
		{Id: mapB, SiteId: siteB, ModelLibraryItemId: modelID, RemoteModelName: "gpt-5.2-codex", IsEnabled: true},
	} {
		mc := mp
		if err := storage.Insert(ctx, backend.Writer(), &mc); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.Insert(ctx, backend.Writer(), &domain.AccountPool{
		Id: poolID, Name: "Codex Team 号池", VendorKey: "codex", AutoIncludeMembers: true, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Writer().ExecContext(ctx,
		`INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, ManagedByPoolId, CreatedAt) VALUES ('e-pool', 'gpt-5.2-codex', 0, ?, ?)`,
		poolID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := backend.Writer().ExecContext(ctx,
		`INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, ManagedByPoolId, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		 VALUES ('r-a', 'gpt-5.2-codex', 'gpt-5.2-codex', 'Site', ?, ?, 'gpt-5.2-codex', 1, 1, 1, 1, 'Always', '[]'),
		        ('r-b', 'gpt-5.2-codex', 'gpt-5.2-codex', 'Site', ?, ?, 'gpt-5.2-codex', 2, 1, 2, 1, 'Always', '[]')`,
		poolID, siteA, poolID, siteB); err != nil {
		t.Fatal(err)
	}

	cache := metadata.NewCache(backend.Reader(), nil)
	opts, err := cache.GetAiAssistantTargets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(opts) != 3 {
		t.Fatalf("期望返回 1 个号池 + 2 个单号目标共 3 项，实际 %d: %+v", len(opts), opts)
	}
	if opts[0].Kind != metadata.AiTargetKindPool || opts[0].MemberCount != 2 || opts[0].GroupName != "Codex Team 号池" {
		t.Fatalf("首项应为号池目标且包含 2 个可用账号: %+v", opts[0])
	}
	if opts[1].Kind != metadata.AiTargetKindSingle || opts[2].Kind != metadata.AiTargetKindSingle {
		t.Fatalf("后续两项应为单号目标: %+v", opts[1:])
	}

	poolCandidates, err := cache.ResolveAiAssistantCandidates(ctx, opts[0].Value)
	if err != nil || len(poolCandidates) != 2 {
		t.Fatalf("解析号池目标应返回 2 个候选账号，实际 err=%v len=%d", err, len(poolCandidates))
	}
	singleCandidates, err := cache.ResolveAiAssistantCandidates(ctx, mapA)
	if err != nil || len(singleCandidates) != 1 || singleCandidates[0].SiteId != siteA {
		t.Fatalf("解析单号目标异常: err=%v cands=%+v", err, singleCandidates)
	}
	if _, err := cache.ResolveAiAssistantCandidates(ctx, "pool:missing-pool:gpt-5.2-codex"); err == nil {
		t.Fatal("不存在的号池目标应返回错误")
	}
}
