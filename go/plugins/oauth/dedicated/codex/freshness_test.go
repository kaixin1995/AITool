package codex

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

func TestModelFetcherUsesProfileOriginatorAndEnsureClientFresh(t *testing.T) {
	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
	resolver := &ClientVersionResolver{Profiles: cat}

	// 验证 Originator 跟随 CodexCli 请求头模板而不是硬编码。
	codexProf, err := cat.GetByKey(headerprofile.KeyCodexCli)
	if err != nil || codexProf == nil {
		t.Fatalf("missing CodexCli profile: %v", err)
	}
	if _, err := cat.Update(codexProf.Id, func(p *headerprofile.Profile) {
		raw := `{"User-Agent":"codex_vscode/0.175.0 (Windows 10.0.19045; x86_64)","Originator":"codex_vscode"}`
		p.HeadersJson = &raw
	}); err != nil {
		t.Fatalf("update CodexCli profile failed: %v", err)
	}

	var gotOriginator, gotClientVersion, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotOriginator = r.Header.Get("Originator")
		gotClientVersion = r.URL.Query().Get("client_version")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-6.2-astra","display_name":"GPT-6.2 Astra"}]}`))
	}))
	defer srv.Close()

	fetcher := NewModelFetcher(srv.Client(), resolver)
	fetcher.Endpoint = srv.URL + "/backend-api/codex/models"
	models, err := fetcher.Fetch(context.Background(), "at-1", "ws-1")
	if err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}
	if len(models) != 1 || models[0].Slug != "gpt-6.2-astra" {
		t.Fatalf("unexpected models: %+v", models)
	}
	if gotOriginator != "codex_vscode" || gotClientVersion != "0.175.0" || !strings.HasPrefix(gotUA, "codex_vscode/0.175.0") {
		t.Fatalf("unexpected headers/query: originator=%q client_version=%q ua=%q", gotOriginator, gotClientVersion, gotUA)
	}

	// 验证 AdminAPI.fetchModels 会在请求上游前先调用 EnsureClientFresh，且刷新后的版本号立即生效。
	f := newAdminFixture(t)
	acct := mustProvision(f.provFixture, provInput(sp("ws-fresh"), sp("fresh@example.com"), sp("team"), "at-fresh"))

	var seenVer string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenVer = r.URL.Query().Get("client_version")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"models":[{"slug":"gpt-6.2-astra","display_name":"GPT-6.2 Astra"},{"slug":"gpt-6.2-sol","display_name":"GPT-6.2 Sol"}]}`))
	}))
	defer upstream.Close()

	liveFetcher := NewModelFetcher(upstream.Client(), resolver)
	liveFetcher.Endpoint = upstream.URL + "/backend-api/codex/models"
	f.api.d.ModelFetcher = liveFetcher
	f.api.d.Versions = resolver
	f.api.d.EnsureClientFresh = func(context.Context) {
		_, _ = cat.Update(codexProf.Id, func(p *headerprofile.Profile) {
			raw := `{"User-Agent":"Codex Desktop/0.176.0 (Windows 10.0.19045; x86_64)","Originator":"Codex Desktop"}`
			p.HeadersJson = &raw
		})
	}

	status, body := f.call(http.MethodGet, "/api/admin/oauth/accounts/"+acct.Id+"/fetch-models", "", "")
	if status != http.StatusOK {
		t.Fatalf("fetch-models status=%d body=%s", status, body)
	}
	if seenVer != "0.176.0" {
		t.Fatalf("expected EnsureClientFresh updated client_version=0.176.0, got %q", seenVer)
	}
	if !strings.Contains(body, `"gpt-6.2-astra"`) || !strings.Contains(body, `"gpt-6.2-sol"`) {
		t.Fatalf("expected latest models in response, got %s", body)
	}
}
