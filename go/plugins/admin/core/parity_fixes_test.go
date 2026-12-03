package core

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func TestAdminCoreExportImportAndSettingsParity(t *testing.T) {
	p, _ := newModelsFixture(t)

	// 1) 站点导出包含 id 与 apiKey，且重新导入无 keys 时自动创建默认 SiteKey
	p.exec(t, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
		SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt)
		VALUES ('SITE-UPPER-1', 'Alpha', 'https://a.test', 'standard-root', 'sk-primary-1234', 'Anthropic', 'None', 1, 0, 1, 0, ?)`, seededAt)
	p.exec(t, `INSERT INTO SiteKeys (Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt)
		VALUES ('KEY-1', 'site-upper-1', 'sk-primary-1234', 0, 1, ?), ('KEY-2', 'site-upper-1', 'sk-disabled-9999', 1, 0, ?)`, seededAt, seededAt)

	listRes := call(t, p.listSites, http.MethodGet, "")
	if listRes.status != http.StatusOK || !strings.Contains(listRes.body, `"keyCount":2`) {
		t.Fatalf("listSites should count all keys case-insensitively: %d %s", listRes.status, listRes.body)
	}

	expRes := call(t, p.exportSites, http.MethodGet, "")
	if expRes.status != http.StatusOK {
		t.Fatalf("exportSites: %d %s", expRes.status, expRes.body)
	}
	var expEnv struct {
		Data []struct {
			ID     string `json:"id"`
			APIKey string `json:"apiKey"`
			Name   string `json:"name"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(expRes.body), &expEnv); err != nil {
		t.Fatalf("unmarshal export: %v", err)
	}
	if len(expEnv.Data) != 1 || expEnv.Data[0].ID != "SITE-UPPER-1" || expEnv.Data[0].APIKey != "sk-primary-1234" {
		t.Fatalf("exportSites missing id/apiKey: %+v", expEnv.Data)
	}

	impRes := call(t, p.importSites, http.MethodPost, `[{"name":"Beta","baseUrl":"https://b.test","apiKey":"sk-beta-1","supportsOpenAi":true}]`)
	if impRes.status != http.StatusOK || !strings.Contains(impRes.body, `"importedCount":1`) {
		t.Fatalf("importSites: %d %s", impRes.status, impRes.body)
	}
	if p.count(t, "SiteKeys", "KeyValue = 'sk-beta-1'") != 1 {
		t.Fatal("importSites should auto-create default SiteKey from apiKey")
	}

	// 2) putSettings 允许 proxyStreamIdleTimeoutSeconds=0、EMPTY_GUID→NULL、且保留未传布尔开关
	p.exec(t, `UPDATE SystemRuntimeSettings SET RouteQuotaOrderingEnabled = 1 WHERE Id = 1`)
	putRes := call(t, p.putSettings, http.MethodPut, `{
		"proxyRequestTimeoutSeconds": 900,
		"proxyStreamIdleTimeoutSeconds": 0,
		"rateLimitRetryCount": 8,
		"defaultAiTargetMappingId": "00000000-0000-0000-0000-000000000000"
	}`)
	if putRes.status != http.StatusOK {
		t.Fatalf("putSettings: %d %s", putRes.status, putRes.body)
	}
	var idleSec, reqSec, rlRetry, quotaOrd int
	var defTarget *string
	if err := p.d.Reader.QueryRow(`SELECT ProxyRequestTimeoutSeconds, ProxyStreamIdleTimeoutSeconds, RateLimitRetryCount, RouteQuotaOrderingEnabled, DefaultAiTargetMappingId FROM SystemRuntimeSettings WHERE Id = 1`).
		Scan(&reqSec, &idleSec, &rlRetry, &quotaOrd, &defTarget); err != nil {
		t.Fatal(err)
	}
	if reqSec != 900 || idleSec != 0 || rlRetry != 8 || quotaOrd != 1 || defTarget != nil {
		t.Fatalf("settings mismatch: req=%d idle=%d rl=%d quotaOrd=%d defTarget=%v", reqSec, idleSec, rlRetry, quotaOrd, defTarget)
	}

	// 3) clearUsageLogs 回写 LastUsageLogPrunedAt / LastUsageLogPrunedCount
	clrRes := call(t, p.clearUsageLogs, http.MethodPost, `{}`)
	if clrRes.status != http.StatusOK {
		t.Fatalf("clearUsageLogs: %d %s", clrRes.status, clrRes.body)
	}
	var prunedAt *string
	if err := p.d.Reader.QueryRow(`SELECT LastUsageLogPrunedAt FROM SystemRuntimeSettings WHERE Id = 1`).Scan(&prunedAt); err != nil || prunedAt == nil || *prunedAt == "" {
		t.Fatalf("expected LastUsageLogPrunedAt updated, got %v err=%v", prunedAt, err)
	}
}

func TestModelsClearAllAndCompatProfileUnbindDelete(t *testing.T) {
	p, _ := newModelsFixture(t)
	p.seedSiteRow(t, "SITE-1", "")
	p.exec(t, `INSERT INTO CompatibilityProfiles (Id, Name, Description, RulesJson, IsEnabled, CreatedAt, UpdatedAt)
		VALUES ('PROF-UPPER-1', 'p1', '', '[]', 1, ?, ?)`, seededAt, seededAt)
	p.exec(t, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, CompatibilityProfileId, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES ('MODEL-UPPER-1', 'm1', 'M1', 'chat', 'PROF-UPPER-1', '', 'None', 1, ?)`, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt) VALUES ('e-manual', '1M', 0, ?)`, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson)
		VALUES ('r-manual', '1M', 'm1', 'Site', 'SITE-1', 'm1', 0, 0, 0, 1, 'AllDay', '[]')`)

	// 1) updateModel 显式传 compatibilityProfileId: null 必须成功解绑（大小写无关 Id）
	updRes := callWithURLParam(t, p.updateModel, http.MethodPut, "model-upper-1", `{"modelName":"m1","displayName":"","compatibilityProfileId":null,"isEnabled":true}`)
	if updRes.status != http.StatusOK {
		t.Fatalf("updateModel unbind: %d %s", updRes.status, updRes.body)
	}
	var boundProf *string
	if err := p.d.Reader.QueryRow(`SELECT CompatibilityProfileId FROM ModelLibraryItems WHERE Id = 'MODEL-UPPER-1'`).Scan(&boundProf); err != nil || boundProf != nil {
		t.Fatalf("expected CompatibilityProfileId cleared to NULL, got %v err=%v", boundProf, err)
	}

	// 2) 重新绑定后直接删除兼容规则集必须允许，并自动解绑模型（不再 409 死锁）
	p.exec(t, `UPDATE ModelLibraryItems SET CompatibilityProfileId = 'PROF-UPPER-1' WHERE Id = 'MODEL-UPPER-1'`)
	delProf := callWithURLParam(t, p.deleteCompatProfile, http.MethodDelete, "prof-upper-1", "")
	if delProf.status != http.StatusOK {
		t.Fatalf("deleteCompatProfile bound: %d %s", delProf.status, delProf.body)
	}
	if p.count(t, "CompatibilityProfiles", "") != 0 {
		t.Fatal("expected CompatibilityProfile deleted")
	}
	if err := p.d.Reader.QueryRow(`SELECT CompatibilityProfileId FROM ModelLibraryItems WHERE Id = 'MODEL-UPPER-1'`).Scan(&boundProf); err != nil || boundProf != nil {
		t.Fatalf("expected CompatibilityProfileId unbound on profile delete, got %v", boundProf)
	}

	// 3) clearAllModels 不得误删手工 ProxyRouteEntries / ProxyRouteRules
	clrModels := call(t, p.clearAllModels, http.MethodPost, "")
	if clrModels.status != http.StatusOK {
		t.Fatalf("clearAllModels: %d %s", clrModels.status, clrModels.body)
	}
	if p.count(t, "ModelLibraryItems", "") != 0 {
		t.Fatal("expected models cleared")
	}
	if p.count(t, "ProxyRouteEntries", "Id = 'e-manual'") != 1 || p.count(t, "ProxyRouteRules", "Id = 'r-manual'") != 1 {
		t.Fatal("clearAllModels must NOT delete manual ProxyRouteEntries or ProxyRouteRules")
	}
}

func TestPoolManagedRuleGuardsAndQueueCompleteness(t *testing.T) {
	p, _ := newModelsFixture(t)
	p.seedSiteRow(t, "SITE-1", "")
	p.exec(t, `INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt, ManagedByPoolId)
		VALUES ('ENTRY-POOL-1', 'pool-e', 0, ?, 'POOL-1')`, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson, ManagedByPoolId)
		VALUES ('RULE-1', 'pool-e', 'm1', 'Site', 'SITE-1', 'm1', 0, 0, 0, 1, 'AllDay', '[]', 'POOL-1'),
		       ('RULE-2', 'pool-e', 'm1', 'Site', 'SITE-1', 'm2', 1, 0, 1, 1, 'AllDay', '[]', 'POOL-1')`)

	// savePoolQueue 缺少规则时必须 409 queue_conflict
	partial := call(t, p.savePoolQueue, http.MethodPost, `{
		"entryId": "entry-pool-1",
		"rules": [{"ruleId":"rule-1","expectedPriority":0,"expectedModelPriority":0,"expectedInstancePriority":0,"expectedIsEnabled":true,"isEnabled":false}]
	}`)
	if partial.status != http.StatusConflict {
		t.Fatalf("partial savePoolQueue want 409, got %d %s", partial.status, partial.body)
	}
}
