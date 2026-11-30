package core

// 站点删除端点（对齐 SitesApiController.Delete / BulkDelete + SiteCascadeDeleter）。

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
)

func (p *Plugin) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := p.d.Writer.ExecContext(context.Background(), query, args...); err != nil {
		t.Fatalf("exec %q: %v", query[:min(len(query), 60)], err)
	}
}

func (p *Plugin) count(t *testing.T, table, where string, args ...any) int {
	t.Helper()
	var n int
	q := "SELECT COUNT(*) FROM " + table
	if where != "" {
		q += " WHERE " + where
	}
	if err := p.d.Reader.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatalf("count %s: %v", table, err)
	}
	return n
}

var seededAt = domain.FormatDbTime(time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC))

func (p *Plugin) seedSiteRow(t *testing.T, id, managed string) {
	t.Helper()
	p.exec(t, `INSERT INTO Sites (Id, Name, BaseUrl, EndpointPathMode, ApiKey, ProtocolType, ClientEmulation, IsEnabled,
		SupportsOpenAi, SupportsAnthropic, SupportsResponses, CreatedAt, ManagedSource) VALUES (?, ?, 'https://x.test', 'standard-root', 'k', 'OpenAI', 'None', 1, 1, 0, 0, ?, ?)`,
		id, id, seededAt, nullableText(managed))
}

func nullableText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// callWithURLParam 经 chi 路由上下文调用处理器（{id} 路径参数）。
func callWithURLParam(t *testing.T, h http.HandlerFunc, method, param, body string) recorded {
	t.Helper()
	var req *http.Request
	if body == "" {
		req = httptest.NewRequest(method, "/api/admin/sites/x", nil)
	} else {
		req = httptest.NewRequest(method, "/api/admin/sites/x", strings.NewReader(body))
	}
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", param)
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	w := httptest.NewRecorder()
	h(w, req)
	return recorded{w.Code, w.Body.String()}
}

func TestDeleteSiteEndpoint(t *testing.T) {
	p, _ := newModelsFixture(t)
	// 不存在 → 404 site_not_found（非泛型失败：无 data 键）。
	res := callWithURLParam(t, p.deleteSite, http.MethodDelete, "nope", "")
	if res.status != http.StatusNotFound || !strings.HasPrefix(res.body, `{"success":false,"message":"站点不存在","errorCode":"site_not_found"}`) {
		t.Fatalf("404: %d %s", res.status, res.body)
	}
	// 托管站点 → 400 managed_site_protected，站点保留。
	p.seedSiteRow(t, "managed-site", "Codex")
	res = callWithURLParam(t, p.deleteSite, http.MethodDelete, "managed-site", "")
	if res.status != http.StatusBadRequest ||
		!strings.Contains(res.body, `"message":"该站点为 Codex 托管站点，请到对应账号管理页删除"`) ||
		!strings.Contains(res.body, `"errorCode":"managed_site_protected"`) {
		t.Fatalf("托管: %d %s", res.status, res.body)
	}
	if p.count(t, "Sites", "Id = 'managed-site'") != 1 {
		t.Fatal("托管站点不得被删除")
	}
	// 自建站点：级联映射 / 直接规则 / 密钥 / 变空入口；引用规则与仍有规则的入口保留。
	p.seedSiteRow(t, "site-del", "")
	p.exec(t, `INSERT INTO ModelLibraryItems (Id, ModelName, DisplayName, ModelType, OverrideReasoningEffort, ClientEmulation, IsEnabled, CreatedAt)
		VALUES ('model-1', 'm', 'm', 'chat', '', 'None', 1, ?)`, seededAt)
	p.exec(t, `INSERT INTO SiteModelMappings (Id, SiteId, ModelLibraryItemId, RemoteModelName, LastStatus, MaxConcurrency, IsEnabled, ClientEmulation)
		VALUES ('map-1', 'site-del', 'model-1', 'm', '', 0, 1, 'None')`)
	p.exec(t, `INSERT INTO SiteKeys (Id, SiteId, KeyValue, Priority, IsEnabled, CreatedAt) VALUES ('key-1', 'site-del', 'k1', 0, 1, ?)`, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteEntries (Id, EntryName, IsDisabled, CreatedAt) VALUES ('e-own', 'own', 0, ?), ('e-shared', 'shared', 0, ?)`, seededAt, seededAt)
	p.exec(t, `INSERT INTO ProxyRouteRules (Id, ExternalModelName, UpstreamModelName, TargetKind, SiteId, SiteModelName, Priority, ModelPriority, InstancePriority, IsEnabled, AvailabilityMode, TimeRangesJson, TargetRouteEntryId, TargetRouteEntryName)
		VALUES ('r-own', 'own', 'm', 'Site', 'site-del', 'm', 0, 0, 0, 1, 'AllDay', '[]', NULL, NULL),
		       ('r-shared', 'shared', 'm', 'Site', 'site-del', 'm', 0, 0, 0, 1, 'AllDay', '[]', NULL, NULL),
		       ('r-ref', 'own', 'm', 'RouteEntry', '00000000-0000-0000-0000-000000000000', '', 0, 0, 0, 1, 'AllDay', '[]', 'e-own', 'own')`)
	res = callWithURLParam(t, p.deleteSite, http.MethodDelete, "site-del", "")
	if res.status != http.StatusOK || res.body != `{"success":true,"message":"站点已删除","errorCode":null}`+"\n" {
		t.Fatalf("删除: %d %s", res.status, res.body)
	}
	if p.count(t, "Sites", "Id = 'site-del'") != 0 || p.count(t, "SiteModelMappings", "") != 0 || p.count(t, "SiteKeys", "") != 0 {
		t.Fatal("站点/映射/密钥应删除")
	}
	// own 的直接规则被删、仍有引用规则 → 入口保留；shared 失去全部规则 → 入口清理。
	if p.count(t, "ProxyRouteRules", "Id IN ('r-own','r-shared')") != 0 || p.count(t, "ProxyRouteRules", "Id = 'r-ref'") != 1 {
		t.Fatalf("仅直接规则被删: %d", p.count(t, "ProxyRouteRules", ""))
	}
	if p.count(t, "ProxyRouteEntries", "Id = 'e-own'") != 1 || p.count(t, "ProxyRouteEntries", "Id = 'e-shared'") != 0 {
		t.Fatal("own 入口保留（仍有引用规则）、shared 入口清理（失去全部规则）")
	}
	if p.count(t, "ModelLibraryItems", "") != 1 {
		t.Fatal("模型库条目不属于站点级联范围")
	}
}

func TestBulkDeleteSitesEndpoint(t *testing.T) {
	p, _ := newModelsFixture(t)
	p.seedSiteRow(t, "site-a", "")
	p.seedSiteRow(t, "site-b", "")
	p.seedSiteRow(t, "site-managed", "Codex")
	for _, body := range []string{`null`, ``, `{"siteIds":[]}`} {
		res := call(t, p.bulkDeleteSites, http.MethodPost, body)
		if res.status != http.StatusBadRequest || !strings.Contains(res.body, `"message":"请先选择要删除的站点"`) ||
			!strings.Contains(res.body, `"errorCode":"no_selection"`) || strings.Contains(res.body, `"data"`) {
			t.Fatalf("空选择 %q: %d %s", body, res.status, res.body)
		}
	}
	// 仅托管 + 不存在 → 没有可删除的站点。
	res := call(t, p.bulkDeleteSites, http.MethodPost, `{"siteIds":["site-managed","ghost"]}`)
	if res.status != http.StatusOK || !strings.HasPrefix(res.body, `{"success":true,"message":"没有可删除的站点","errorCode":null,"data":{"deletedCount":0}}`) {
		t.Fatalf("无可删: %d %s", res.status, res.body)
	}
	if p.count(t, "Sites", "") != 3 {
		t.Fatal("不得删除任何站点")
	}
	// 混合：只删自建站点；Guid 等值不区分大小写；重复 Id 不重复计。
	res = call(t, p.bulkDeleteSites, http.MethodPost, `{"siteIds":["SITE-A","site-a","site-managed","site-b"]}`)
	if res.status != http.StatusOK ||
		!strings.HasPrefix(res.body, `{"success":true,"message":"已批量删除 2 个站点","errorCode":null,"data":{"deletedCount":2}}`) {
		t.Fatalf("批量: %d %s", res.status, res.body)
	}
	if p.count(t, "Sites", "") != 1 || p.count(t, "Sites", "Id = 'site-managed'") != 1 {
		t.Fatal("仅自建站点被删除")
	}
}
