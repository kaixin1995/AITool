package inbound

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/internal/domain"
	"github.com/kaixin1995/AITool/go/internal/logging"
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	proxycore "github.com/kaixin1995/AITool/go/plugins/proxy/core"
	sqlite "github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

func TestUnavailableAvailabilityWindowIsNotInverted(t *testing.T) {
	inWindow := time.Date(2026, 12, 3, 14, 30, 0, 0, time.Local)
	outWindow := time.Date(2026, 12, 3, 18, 30, 0, 0, time.Local)
	ranges := `[{"start":"14:00","end":"16:00"}]`

	unavailTarget := &metadata.RouteTarget{
		SiteId:           "s1",
		AvailabilityMode: "Unavailable",
		TimeRangesJson:   ranges,
	}
	availTarget := &metadata.RouteTarget{
		SiteId:           "s2",
		AvailabilityMode: "AvailableOnly",
		TimeRangesJson:   ranges,
	}

	// 14:30 在窗口内：Unavailable 必须被排除，AvailableOnly 必须保留
	gotIn := filterAvailableRoutes([]*metadata.RouteTarget{unavailTarget, availTarget}, inWindow)
	if len(gotIn) != 1 || gotIn[0].SiteId != "s2" {
		t.Fatalf("inside window want [s2], got %+v", gotIn)
	}

	// 18:30 在窗口外：Unavailable 必须放行，AvailableOnly 必须排除
	gotOut := filterAvailableRoutes([]*metadata.RouteTarget{unavailTarget, availTarget}, outWindow)
	if len(gotOut) != 1 || gotOut[0].SiteId != "s1" {
		t.Fatalf("outside window want [s1], got %+v", gotOut)
	}
}

func TestModelsEndpointReturnsCustomRouteEntriesLike1M(t *testing.T) {
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "inbound.db"), logging.Discard())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })
	ctx := context.Background()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}
	token := "sk-test-models-1m"
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyAccessKey{
		Id: "ak-1", KeyName: "test", AccessKeyHash: metadata.AccessKeyHash(token),
		IsEnabled: true,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.Site{
		Id: "site-1", Name: "S1", BaseUrl: "https://s1.test", EndpointPathMode: "standard-root",
		ApiKey: "sk-up", ProtocolType: "OpenAI", SupportsOpenAi: true, IsEnabled: true,
		CreatedAt: domain.NowDbTime(), ClientEmulation: domain.EmulationNone,
	}); err != nil {
		t.Fatal(err)
	}
	// 1M 不在 ModelLibraryItems，只存在 ProxyRouteRules
	if err := storage.Insert(ctx, b.Writer(), &domain.ProxyRouteRule{
		Id: "r-1m", ExternalModelName: "1M", UpstreamModelName: "claude-opus",
		TargetKind: "Site", SiteId: "site-1", SiteModelName: "claude-opus",
		Priority: 0, ModelPriority: 0, InstancePriority: 0, IsEnabled: true, AvailabilityMode: "AllDay",
	}); err != nil {
		t.Fatal(err)
	}

	p := New(Deps{
		Cache:    metadata.NewCache(b.Reader(), logging.Discard()),
		Circuits: proxycore.NewCircuitStore(time.Minute, 5),
	})
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	w := httptest.NewRecorder()
	p.handleModels(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var resp struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if len(resp.Data) != 1 || resp.Data[0].ID != "1M" {
		t.Fatalf("expected /v1/models to return [1M], got %+v", resp.Data)
	}
}
