package core

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
)

func callQuery(t *testing.T, h http.HandlerFunc, target string) recorded {
	t.Helper()
	req := httptest.NewRequest(http.MethodGet, target, nil)
	w := httptest.NewRecorder()
	h(w, req)
	return recorded{w.Code, w.Body.String()}
}

func TestRouteEntriesIncludesLegacyRuleOnlyEntries(t *testing.T) {
	p, _ := newModelsFixture(t)
	p.seedSiteRow(t, "SITE-ALPHA", "")
	p.exec(t, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES ('m-1', 'gpt-4o', 'GPT-4o', 'chat', '', 'None', 1, ?)`, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt, ManagedByPoolId)
		VALUES ('e-gpt', 'gpt-4o', 0, ?, NULL), ('e-pool', 'pool-codex', 0, ?, 'pool-1')`, seededAt, seededAt)
	// 历史老库迁移常见：ProxyRouteRules 有 "1M" 规则（含 1 条启用 + 1 条禁用），但 ProxyRouteEntries 无对应行。
	p.exec(t, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson, TargetRouteEntryId, TargetRouteEntryName)
		VALUES ('r-1m-a', '1M', 'claude-opus', 'Site', 'site-alpha', 'claude-opus', 1, 0, 0, 1, 'AllDay', '[]', NULL, NULL),
		       ('r-1m-b', '1M', 'claude-opus', 'Site', 'site-alpha', 'claude-opus-2', 2, 0, 1, 0, 'AllDay', '[]', NULL, NULL),
		       ('r-gpt-a', 'gpt-4o', 'gpt-4o', 'Site', 'site-alpha', 'gpt-4o', 0, 0, 0, 1, 'AllDay', '[]', NULL, NULL)`)

	res := call(t, p.routeEntries, http.MethodGet, "")
	if res.status != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.status, res.body)
	}
	var env struct {
		Success bool `json:"success"`
		Data    []struct {
			EntryID            *string `json:"entryId"`
			ManagedByPoolID    *string `json:"managedByPoolId"`
			HasRouteReferences bool    `json:"hasRouteReferences"`
			IsDisabled         bool    `json:"isDisabled"`
			EntryName          string  `json:"entryName"`
			DisplayName        *string `json:"displayName"`
			CandidateCount     int     `json:"candidateCount"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(res.body), &env); err != nil {
		t.Fatalf("unmarshal: %v body=%s", err, res.body)
	}
	if !env.Success || len(env.Data) != 3 {
		t.Fatalf("want 3 entries, got %+v", env)
	}
	// 按入口名排序：1M < gpt-4o < pool-codex
	e0 := env.Data[0]
	if e0.EntryName != "1M" || e0.EntryID != nil || e0.ManagedByPoolID != nil || e0.IsDisabled || e0.CandidateCount != 2 {
		t.Fatalf("unexpected legacy 1M entry: %+v", e0)
	}
	e1 := env.Data[1]
	if e1.EntryName != "gpt-4o" || e1.DisplayName == nil || *e1.DisplayName != "GPT-4o" || e1.CandidateCount != 1 {
		t.Fatalf("unexpected gpt-4o entry: %+v", e1)
	}
	e2 := env.Data[2]
	if e2.EntryName != "pool-codex" || e2.ManagedByPoolID == nil || *e2.ManagedByPoolID != "pool-1" {
		t.Fatalf("unexpected pool-codex entry: %+v", e2)
	}
}

func TestLegacyRuleOnlyEntryLifecycle(t *testing.T) {
	p, _ := newModelsFixture(t)
	// 站点 ID 大写、规则里存小写，验证大小写无关 GUID 匹配
	p.seedSiteRow(t, "SITE-UPPER-1", "")
	p.exec(t, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson, TargetRouteEntryId, TargetRouteEntryName)
		VALUES ('r-1m-2', '1M', 'm-b', 'Site', 'site-upper-1', 'm-b', 2, 1, 0, 1, 'AllDay', '[]', NULL, NULL),
		       ('r-1m-0', '1M', 'm-a', 'Site', 'site-upper-1', 'm-a', 0, 0, 0, 1, 'AllDay', '[]', NULL, NULL),
		       ('r-2m-0', '2M', 'm-a', 'Site', 'site-upper-1', 'm-a', 0, 0, 0, 1, 'AllDay', '[]', NULL, NULL),
		       ('r-3m-0', '3M', 'm-a', 'Site', 'site-upper-1', 'm-a', 0, 0, 0, 1, 'AllDay', '[]', NULL, NULL)`)

	// 1) 创建同名入口必须 409 拒绝
	dup := call(t, p.createRouteEntry, http.MethodPost, `{"entryName":"1M"}`)
	if dup.status != http.StatusConflict {
		t.Fatalf("create duplicate legacy entry: want 409 got %d %s", dup.status, dup.body)
	}

	// 2) list 必须按 Priority ASC 排序并正确解析大小写不同的站点名
	listRes := callQuery(t, p.routeRulesList, "/api/admin/route-rules/list?modelName=1M")
	if listRes.status != http.StatusOK {
		t.Fatalf("list 1M: %d %s", listRes.status, listRes.body)
	}
	var listEnv struct {
		Data []struct {
			RuleID   string `json:"ruleId"`
			SiteName string `json:"siteName"`
			Priority int    `json:"priority"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(listRes.body), &listEnv); err != nil {
		t.Fatalf("unmarshal list: %v", err)
	}
	if len(listEnv.Data) != 2 || listEnv.Data[0].RuleID != "r-1m-0" || listEnv.Data[1].RuleID != "r-1m-2" {
		t.Fatalf("expected Priority ASC order [r-1m-0, r-1m-2], got %+v", listEnv.Data)
	}
	if listEnv.Data[0].SiteName != "SITE-UPPER-1" {
		t.Fatalf("expected resolved siteName SITE-UPPER-1, got %q", listEnv.Data[0].SiteName)
	}

	// 3) 禁用纯规则入口：自动补建 ProxyRouteEntries 并置 IsDisabled = 1
	toggleRes := call(t, p.setRouteEntryEnabled, http.MethodPost, `{"entryName":"1M","isEnabled":false}`)
	if toggleRes.status != http.StatusOK {
		t.Fatalf("disable 1M: %d %s", toggleRes.status, toggleRes.body)
	}
	if p.count(t, "ProxyRouteEntries", "EntryName = '1M' AND IsDisabled = 1") != 1 {
		t.Fatal("expected ProxyRouteEntries row created for 1M with IsDisabled=1")
	}

	// 4) 保存纯规则入口 2M：自动补建 ProxyRouteEntries 并按序计算 ModelPriority / InstancePriority
	saveRes := call(t, p.saveRouteRules, http.MethodPost, `{
		"externalModelName": "2M",
		"supportsRouteReferences": true,
		"rules": [
			{"targetKind":"Site","siteId":"SITE-UPPER-1","siteModelName":"m1","upstreamModelName":"u1","isEnabled":true,"availabilityMode":"AllDay"},
			{"targetKind":"Site","siteId":"SITE-UPPER-1","siteModelName":"m2","upstreamModelName":"u1","isEnabled":true,"availabilityMode":"AllDay"},
			{"targetKind":"Site","siteId":"SITE-UPPER-1","siteModelName":"m3","upstreamModelName":"u2","isEnabled":true,"availabilityMode":"AllDay"}
		]
	}`)
	if saveRes.status != http.StatusOK {
		t.Fatalf("save 2M: %d %s", saveRes.status, saveRes.body)
	}
	if p.count(t, "ProxyRouteEntries", "EntryName = '2M'") != 1 {
		t.Fatal("expected ProxyRouteEntries row created on save for 2M")
	}
	if p.count(t, "ProxyRouteRules", "ExternalModelName = '2M' AND ModelPriority = 0 AND InstancePriority = 1") != 1 ||
		p.count(t, "ProxyRouteRules", "ExternalModelName = '2M' AND ModelPriority = 1 AND InstancePriority = 0") != 1 {
		t.Fatal("expected ModelPriority/InstancePriority computed properly on save")
	}

	// 5) 删除纯规则入口 3M：清理其全部规则，不报 404
	delRes := call(t, p.deleteRouteEntry, http.MethodPost, `{"entryName":"3M"}`)
	if delRes.status != http.StatusOK {
		t.Fatalf("delete 3M: %d %s", delRes.status, delRes.body)
	}
	if p.count(t, "ProxyRouteRules", "ExternalModelName = '3M'") != 0 {
		t.Fatal("expected all 3M rules deleted")
	}
}

func TestRouteReferenceTargetsParity(t *testing.T) {
	p, _ := newModelsFixture(t)
	p.exec(t, `INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt, ManagedByPoolId)
		VALUES ('E-ALPHA', 'alpha', 0, ?, NULL),
		       ('E-POOL', 'pool-codex', 0, ?, 'pool-1'),
		       ('E-DISABLED', 'disabled-e', 1, ?, NULL),
		       ('E-NESTED', 'nested-e', 0, ?, NULL)`, seededAt, seededAt, seededAt, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson, TargetRouteEntryId, TargetRouteEntryName)
		VALUES ('r-nested', 'nested-e', 'pool-codex', 'RouteEntry', '00000000-0000-0000-0000-000000000000', '', 0, 0, 0, 1, 'AllDay', '[]', 'e-pool', 'pool-codex')`)

	res := callQuery(t, p.routeReferenceTargets, "/api/admin/route-rules/reference-targets?parentEntryName=alpha")
	if res.status != http.StatusOK {
		t.Fatalf("reference-targets: %d %s", res.status, res.body)
	}
	var env struct {
		Data []struct {
			EntryName string  `json:"entryName"`
			CanSelect bool    `json:"canSelect"`
			Reason    *string `json:"reason"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(res.body), &env); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	byName := map[string]bool{}
	for _, it := range env.Data {
		byName[it.EntryName] = it.CanSelect
	}
	if !byName["pool-codex"] {
		t.Fatalf("pool-managed enabled entry must be selectable, got %+v", env.Data)
	}
	if byName["alpha"] || byName["disabled-e"] || byName["nested-e"] {
		t.Fatalf("self/disabled/nested must not be selectable, got %+v", env.Data)
	}

	// 号池托管入口作为父入口时，全部目标不可选
	poolParent := callQuery(t, p.routeReferenceTargets, "/api/admin/route-rules/reference-targets?parentEntryName=pool-codex")
	var poolEnv struct {
		Data []struct {
			EntryName string `json:"entryName"`
			CanSelect bool   `json:"canSelect"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(poolParent.body), &poolEnv); err != nil {
		t.Fatalf("unmarshal poolParent: %v", err)
	}
	for _, it := range poolEnv.Data {
		if it.CanSelect {
			t.Fatalf("pool-managed parent must not allow selecting any target, got %+v", poolEnv.Data)
		}
	}
}
