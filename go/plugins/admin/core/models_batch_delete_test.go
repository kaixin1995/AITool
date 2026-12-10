package core

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
)

func TestBatchDeleteModels_CascadesAndKeepsUnselected(t *testing.T) {
	p, _ := newModelsFixture(t)
	ctx := context.Background()
	now := domain.NowDbTime()

	siteID := "10000000-0000-0000-0000-000000000001"
	modelDel1 := "20000000-0000-0000-0000-000000000001"
	modelDel2 := "20000000-0000-0000-0000-000000000002"
	modelKeep := "20000000-0000-0000-0000-000000000003"
	mapDel1 := "30000000-0000-0000-0000-000000000001"
	mapKeep := "30000000-0000-0000-0000-000000000002"
	monDel1 := "40000000-0000-0000-0000-000000000001"
	monKeep := "40000000-0000-0000-0000-000000000002"
	taskID := "50000000-0000-0000-0000-000000000001"

	if err := storage.Insert(ctx, p.d.Writer, &domain.Site{
		Id: siteID, Name: "OpenAI", BaseUrl: "https://api.openai.com/v1",
		ProtocolType: "OpenAI", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range []domain.ModelLibraryItem{
		{Id: modelDel1, ModelName: "gpt-5.6-luna", DisplayName: "gpt-5.6-luna", ModelType: "chat", IsEnabled: true, CreatedAt: now},
		{Id: modelDel2, ModelName: "gpt-5.6-sol", DisplayName: "gpt-5.6-sol", ModelType: "chat", IsEnabled: true, CreatedAt: now},
		{Id: modelKeep, ModelName: "gpt-5.2-codex", DisplayName: "gpt-5.2-codex", ModelType: "chat", IsEnabled: true, CreatedAt: now},
	} {
		mm := m
		if err := storage.Insert(ctx, p.d.Writer, &mm); err != nil {
			t.Fatal(err)
		}
	}
	if err := storage.Insert(ctx, p.d.Writer, &domain.SiteModelMapping{
		Id: mapDel1, SiteId: siteID, ModelLibraryItemId: modelDel1, RemoteModelName: "gpt-5.6-luna", IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, p.d.Writer, &domain.SiteModelMapping{
		Id: mapKeep, SiteId: siteID, ModelLibraryItemId: modelKeep, RemoteModelName: "gpt-5.2-codex", IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := p.d.Writer.ExecContext(ctx, `INSERT INTO ModelHealthMonitors (Id, ModelLibraryItemId, CreatedAt) VALUES (?, ?, ?), (?, ?, ?)`,
		monDel1, modelDel1, now, monKeep, modelKeep, now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.d.Writer.ExecContext(ctx, `INSERT INTO DetectionTasks (Id, Name, CronExpression, IntervalSeconds, SiteModelMappingId, IsEnabled, ModelLibraryItemId, CreatedAt)
		VALUES (?, 'probe', '*/30 * * * *', 1800, ?, 1, ?, ?)`, taskID, mapDel1, modelDel1, now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.d.Writer.ExecContext(ctx, `INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt) VALUES ('e1', 'gpt-5.6-luna', 0, ?), ('e2', 'gpt-5.2-codex', 0, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := p.d.Writer.ExecContext(ctx, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES ('r1', 'gpt-5.6-luna', 'gpt-5.6-luna', 'Site', ?, 'gpt-5.6-luna', 1, 1, 1, 1, 'Always', '[]'),
		       ('r2', 'gpt-5.2-codex', 'gpt-5.2-codex', 'Site', ?, 'gpt-5.2-codex', 1, 1, 1, 1, 'Always', '[]')`, siteID, siteID); err != nil {
		t.Fatal(err)
	}

	// 传入大写重复 ID + 合法 ID + 不存在的 ID，验证幂等与原子清理
	rec := call(t, p.batchDeleteModels, http.MethodPost, `{"modelIds":["20000000-0000-0000-0000-000000000001","20000000-0000-0000-0000-000000000001","20000000-0000-0000-0000-000000000002","non-existent-id"]}`)
	if rec.status != http.StatusOK {
		t.Fatalf("期望 200，得到 %d: %s", rec.status, rec.body)
	}
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			DeletedModels   int64 `json:"deletedModels"`
			DeletedMappings int64 `json:"deletedMappings"`
			DeletedMonitors int64 `json:"deletedMonitors"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(rec.body), &resp); err != nil {
		t.Fatal(err)
	}
	if !resp.Success || resp.Data.DeletedModels != 2 || resp.Data.DeletedMappings != 1 || resp.Data.DeletedMonitors != 1 {
		t.Fatalf("返回统计异常: %+v", resp)
	}

	count := func(table string) int {
		var n int
		if err := p.d.Reader.QueryRow(`SELECT COUNT(*) FROM ` + table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if got := count("ModelLibraryItems"); got != 1 {
		t.Fatalf("期望剩余 1 个模型，实际 %d", got)
	}
	if got := count("SiteModelMappings"); got != 1 {
		t.Fatalf("期望剩余 1 条映射，实际 %d", got)
	}
	if got := count("ModelHealthMonitors"); got != 1 {
		t.Fatalf("期望剩余 1 条监控，实际 %d", got)
	}
	if got := count("ProxyRouteRules"); got != 1 {
		t.Fatalf("期望剩余 1 条直连路由规则，实际 %d", got)
	}
	if got := count("ProxyRouteEntries"); got != 1 {
		t.Fatalf("期望清理空的非号池路由入口后剩余 1 条，实际 %d", got)
	}

	var taskModelID, taskMapID *string
	if err := p.d.Reader.QueryRow(`SELECT ModelLibraryItemId, SiteModelMappingId FROM DetectionTasks WHERE Id = ?`, taskID).Scan(&taskModelID, &taskMapID); err != nil {
		t.Fatal(err)
	}
	if taskModelID != nil || taskMapID != nil {
		t.Fatalf("期望 DetectionTasks 外键置空，实际 model=%v mapping=%v", taskModelID, taskMapID)
	}
}

func TestBatchDeleteModels_RejectsEmptyPayload(t *testing.T) {
	p, _ := newModelsFixture(t)
	rec := call(t, p.batchDeleteModels, http.MethodPost, `{"modelIds":[]}`)
	if rec.status != http.StatusBadRequest {
		t.Fatalf("空数组期望 400，实际 %d: %s", rec.status, rec.body)
	}
}
