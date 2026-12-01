package pools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type poolSpyCache struct {
	deletedEntries []string
	routeTargets   int
	modelMeta      int
}

func (c *poolSpyCache) InvalidateDeletedRouteEntry(name string) {
	c.deletedEntries = append(c.deletedEntries, name)
}
func (c *poolSpyCache) InvalidateRouteTargets()  { c.routeTargets++ }
func (c *poolSpyCache) InvalidateModelMetadata() { c.modelMeta++ }

func setupPoolFixture(t *testing.T) (*sqlite.Backend, *poolSpyCache, *Plugin) {
	t.Helper()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "pools.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	if err := b.InitializeDatabase(context.Background()); err != nil {
		t.Fatal(err)
	}
	cache := &poolSpyCache{}
	p := NewPlugin(PluginDeps{
		Writer: b.Writer(),
		Reader: b.Reader(),
		Cache:  cache,
		DeviceVendors: func() []VendorDescriptor {
			return []VendorDescriptor{{VendorKey: "minimax-cn", Label: "MiniMax Code"}}
		},
	})
	return b, cache, p
}

func seedCodexAccountWithModels(t *testing.T, b *sqlite.Backend, name string, models ...string) (accID, siteID string) {
	t.Helper()
	ctx := context.Background()
	accID = newGUID()
	siteID = newGUID()
	ms := domain.ManagedSourceCodex
	now := domain.NowDbTime()
	if err := storage.Insert(ctx, b.Writer(), &domain.Site{
		Id: siteID, Name: name, BaseUrl: "https://chatgpt.com/backend-api", EndpointPathMode: "versioned-base",
		ProtocolType: "Responses", SupportsResponses: true, ManagedSource: &ms, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	pt := "plus"
	if err := storage.Insert(ctx, b.Writer(), &domain.CodexAccount{
		Id: accID, DisplayName: name, PlanType: &pt, LinkedSiteId: siteID, IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	for _, m := range models {
		var item domain.ModelLibraryItem
		found, _ := storage.QueryFirst(ctx, b.Reader(), &item, `ModelName = ?`, m)
		if !found {
			item = domain.ModelLibraryItem{Id: newGUID(), ModelName: m, DisplayName: m, IsEnabled: true, CreatedAt: now, ClientEmulation: domain.EmulationNone}
			if err := storage.Insert(ctx, b.Writer(), &item); err != nil {
				t.Fatal(err)
			}
		}
		if err := storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
			Id: newGUID(), SiteId: siteID, ModelLibraryItemId: item.Id, RemoteModelName: m, IsEnabled: true, ClientEmulation: domain.EmulationNone,
		}); err != nil {
			t.Fatal(err)
		}
	}
	return accID, siteID
}

func TestPoolLifecycleCollisionAndReconciliation(t *testing.T) {
	b, cache, p := setupPoolFixture(t)
	ctx := context.Background()

	_, site1 := seedCodexAccountWithModels(t, b, "AccB", "gpt-5", "gpt-4o")
	acc2, site2 := seedCodexAccountWithModels(t, b, "AccA", "gpt-5")

	// Pre-create manual route on "gpt-4o" -> must be skipped by pool collision check
	manualEntry := domain.ProxyRouteEntry{Id: newGUID(), EntryName: "gpt-4o", CreatedAt: domain.NowDbTime()}
	if err := storage.Insert(ctx, b.Writer(), &manualEntry); err != nil {
		t.Fatal(err)
	}

	router := chi.NewRouter()
	router.Route(AdminRoutePrefix, p.Admin().Mount)

	// Create auto pool via HTTP
	createBody, _ := json.Marshal(map[string]any{
		"name":               "codex-pool",
		"vendorKey":          "codex",
		"planType":           "plus",
		"autoIncludeMembers": true,
	})
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, AdminRoutePrefix+"/", bytes.NewReader(createBody))
	req.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(rec, req)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"modelCount":1`) || !strings.Contains(rec.Body.String(), `"ruleCount":2`) || !strings.Contains(rec.Body.String(), `"skippedModels":["gpt-4o"]`) {
		t.Fatalf("unexpected create pool response (%d): %s", rec.Code, rec.Body.String())
	}

	var parsed struct {
		Data struct {
			PoolID string     `json:"poolId"`
			Sync   SyncResult `json:"sync"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatal(err)
	}
	poolID := parsed.Data.PoolID

	// Verify reconciliation skips unchanged and picks up new site mapping
	if err := p.Reconciliation().RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	_, _ = site1, acc2
	item2 := domain.ModelLibraryItem{Id: newGUID(), ModelName: "codex-mini", DisplayName: "codex-mini", IsEnabled: true, CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone}
	_ = storage.Insert(ctx, b.Writer(), &item2)
	_ = storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
		Id: newGUID(), SiteId: site2, ModelLibraryItemId: item2.Id, RemoteModelName: "codex-mini", IsEnabled: true, ClientEmulation: domain.EmulationNone,
	})
	if err := p.Reconciliation().RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	cnt, _ := storage.Count(ctx, b.Reader(), domain.ProxyRouteEntry{}, `ManagedByPoolId = ?`, poolID)
	if cnt != 2 {
		t.Fatalf("expected 2 managed entries after reconcile, got %d", cnt)
	}

	// Update whitelist -> keep only gpt-5 (codex-mini pruned)
	updBody, _ := json.Marshal(map[string]any{"exposedModels": []string{"gpt-5"}})
	recUpd := httptest.NewRecorder()
	reqUpd := httptest.NewRequest(http.MethodPut, AdminRoutePrefix+"/"+poolID+"/models", bytes.NewReader(updBody))
	reqUpd.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recUpd, reqUpd)
	if recUpd.Code != 200 || !strings.Contains(recUpd.Body.String(), `"modelCount":1`) {
		t.Fatalf("unexpected update models (%d): %s", recUpd.Code, recUpd.Body.String())
	}
	if len(cache.deletedEntries) == 0 {
		t.Fatal("expected deleted entry invalidation for codex-mini")
	}

	// Delete pool -> cleans up generated entries/rules, keeps manual "gpt-4o"
	recDel := httptest.NewRecorder()
	router.ServeHTTP(recDel, httptest.NewRequest(http.MethodDelete, AdminRoutePrefix+"/"+poolID, nil))
	if recDel.Code != 200 {
		t.Fatalf("delete pool failed: %d %s", recDel.Code, recDel.Body.String())
	}
	manualStill, _ := storage.Count(ctx, b.Reader(), domain.ProxyRouteEntry{}, `EntryName = 'gpt-4o'`)
	if manualStill != 1 {
		t.Fatal("manual entry must survive pool delete")
	}
	poolGone, _ := storage.Count(ctx, b.Reader(), domain.ProxyRouteEntry{}, `ManagedByPoolId = ?`, poolID)
	if poolGone != 0 {
		t.Fatalf("expected pool entries deleted, got %d", poolGone)
	}
	_ = time.Second
}
