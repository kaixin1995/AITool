package declarative

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/kernel"
	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

type kernelRegistrarHost struct {
	k *kernel.Kernel
}

func (h *kernelRegistrarHost) RegisterDynamic(p pluginsdk.Plugin) error { return h.k.Register(p) }
func (h *kernelRegistrarHost) UnregisterDynamic(id string) error        { return h.k.Unregister(id) }
func (h *kernelRegistrarHost) Activate(ctx context.Context, id string) error {
	return h.k.Activate(ctx, id)
}

func TestDeclarativeHotLoadReloadAndRemoval(t *testing.T) {
	ctx := context.Background()
	pluginsDir := filepath.Join(t.TempDir(), "plugins")
	packDir := filepath.Join(pluginsDir, "custom-pack")
	if err := os.MkdirAll(packDir, 0o755); err != nil {
		t.Fatal(err)
	}

	toolSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"status":"healthy","q":"` + r.URL.Query().Get("query") + `"}`))
	}))
	defer toolSrv.Close()

	tomlV1 := `
id = "ext.test.pack"
name = "Test TOML Pack"
version = "1.0.0"

[[header_profiles]]
key = "TestPreset"
name = "Test Preset"
headers = { "User-Agent" = "TestCLI/1.0", "X-Model" = "${model}" }

[[compat_rules]]
model_pattern = "^my-custom-"
rules = [ { op = "strip", target = "top_k", scope = "all" } ]

[[vendor_patterns]]
vendor = "CustomV"
display_name = "Custom Vendor"
icon = "custom"
regex = "^my-custom-"

[[site_quota_rules]]
key = "custom-v"
label = "Custom Quota"
match_host = "custom.invalid"
url = "{baseUrl}/quota"
expression = "$.remain"
currency = "USD"

[[tools]]
name = "custom_toml_tool"
description = "Test HTTP tool"
url = "` + toolSrv.URL + `?query={query}"
method = "GET"
`
	tomlPath := filepath.Join(packDir, "plugin.toml")
	if err := os.WriteFile(tomlPath, []byte(tomlV1), 0o644); err != nil {
		t.Fatal(err)
	}

	k := kernel.New(kernel.Options{Guard: kernel.PassthroughGuard()})
	defer k.Shutdown(ctx)
	eng := NewEngine(pluginsDir, &kernelRegistrarHost{k: k}, toolSrv.Client(), nil)

	snap, err := eng.Reload(ctx)
	if err != nil || len(snap.Errors) != 0 || len(snap.Packs) != 1 {
		t.Fatalf("reload v1 failed: snap=%+v err=%v", snap, err)
	}
	if hdrs, ok := eng.ResolveHeaderPreset("TestPreset", "my-custom-1", ""); !ok || hdrs["X-Model"] != "my-custom-1" {
		t.Fatalf("header preset resolution failed: ok=%v hdrs=%+v", ok, hdrs)
	}
	if rules := eng.CompatRulesForModel("my-custom-1"); len(rules) != 1 || rules[0].Target != "top_k" {
		t.Fatalf("compat rule match failed: %+v", rules)
	}
	if vp, ok := eng.MatchVendor("my-custom-1"); !ok || vp.Vendor != "CustomV" {
		t.Fatalf("vendor match failed: ok=%v vp=%+v", ok, vp)
	}
	if len(eng.SiteQuotaRules()) != 1 {
		t.Fatalf("expected 1 quota rule")
	}
	if len(k.Pipeline().Tools) != 1 || k.Pipeline().Tools[0].ToolName() != "custom_toml_tool" {
		t.Fatalf("expected dynamic tool mounted in CompiledPipeline, got %+v", k.Pipeline().Tools)
	}
	res, err := k.Pipeline().Tools[0].Execute(ctx, nil, []byte(`{"query":"ping"}`))
	if err != nil || !strings.Contains(res.Content, `"q":"ping"`) {
		t.Fatalf("tool exec failed: res=%+v err=%v", res, err)
	}

	// Remove plugin.toml and reload -> cleanly releases rules and removes tool from CompiledPipeline!
	_ = os.Remove(tomlPath)
	snap, err = eng.Reload(ctx)
	if err != nil || len(snap.Packs) != 0 || len(k.Pipeline().Tools) != 0 {
		t.Fatalf("removal reload failed: snap=%+v tools=%d err=%v", snap, len(k.Pipeline().Tools), err)
	}
}
