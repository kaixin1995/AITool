package headerprofile

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestCatalog(t *testing.T, withTemplate bool) (*Catalog, string, string) {
	t.Helper()
	dir := t.TempDir()
	runtimePath := filepath.Join(dir, "bin", CatalogFileName)
	templatePath := ""
	if withTemplate {
		templatePath = filepath.Join(dir, "wwwroot", CatalogFileName)
	}
	c := NewCatalog(runtimePath, templatePath)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	c.Now = func() time.Time { return now }
	return c, runtimePath, templatePath
}

func writeTemplate(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func strPtr(s string) *string        { return &s }
func timePtr(t time.Time) *time.Time { return &t }

// TestFirstRunInitializesDefaults 无文件无模板 → 内置默认初始化并落盘；排序正确。
func TestFirstRunInitializesDefaults(t *testing.T) {
	c, runtimePath, _ := newTestCatalog(t, false)
	all, err := c.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 11 {
		t.Fatalf("内置默认应 11 个，实际 %d", len(all))
	}
	// 内置优先、SortOrder 升序、同序按 Key。
	wantOrder := []string{"OpenCode", "ClaudeCode", "ClaudeCodeDesktop", "CodexCli", "CodexVsCode", "ZCode",
		"Antigravity", "AntigravityDesktop", "Kimi", "WorkBuddy", "WorkBuddyGlobal"}
	for i, key := range wantOrder {
		if all[i].Key != key {
			t.Fatalf("排序位置 %d: got %s want %s", i, all[i].Key, key)
		}
	}
	if !fileExists(runtimePath) {
		t.Fatal("首次初始化应写入运行时文件")
	}
	// 第二个实例从文件加载，结果一致。
	c2 := NewCatalog(runtimePath, "")
	all2, err := c2.GetAll()
	if err != nil || len(all2) != 11 {
		t.Fatalf("二次加载失败: %v %d", err, len(all2))
	}
	for i := range all {
		if all[i].Key != all2[i].Key || all[i].Id != all2[i].Id {
			t.Fatalf("二次加载第 %d 项不一致", i)
		}
	}
	// GetByKey 大小写/空白不敏感。
	p, err := c.GetByKey("  codexcli ")
	if err != nil || p == nil || p.Key != "CodexCli" {
		t.Fatalf("GetByKey 失败: %v %v", err, p)
	}
	// CodexCli 的 UA 含可解析版本号（版本解析器依赖此档案）。
	hm, err := p.HeaderMap()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(hm["User-Agent"], "Codex Desktop/0.153.3") {
		t.Fatalf("CodexCli UA 不符: %q", hm["User-Agent"])
	}
	if _, err := c.GetByKey(""); err != nil || c != nil {
		if err != nil {
			t.Fatal(err)
		}
	}
}

// TestLoadsFromTemplateWithoutWritingRuntime 模板存在、运行时文件缺失 → 从模板加载，不写运行时文件。
func TestLoadsFromTemplateWithoutWritingRuntime(t *testing.T) {
	c, runtimePath, templatePath := newTestCatalog(t, true)
	custom := `[{"Id":"20000000-0000-0000-0000-000000000001","Key":"MyCustom","Name":"mine","HeadersJson":"{\"X-A\":\"1\"}","IsBuiltIn":false,"IsEnabled":true,"SortOrder":50,"CreatedAt":"2026-01-01T00:00:00+00:00"}]`
	writeTemplate(t, templatePath, custom)
	all, err := c.GetAll()
	if err != nil {
		t.Fatal(err)
	}
	// 用户自定义 + 自动补齐的 11 个内置。
	if len(all) != 12 {
		t.Fatalf("应 12 个，实际 %d", len(all))
	}
	if fileExists(runtimePath) {
		t.Fatal("仅从模板加载时不应写运行时文件")
	}
}

// TestCorruptCatalogIsNeverOverwritten 损坏/空文件：报错并保留原文件。
func TestCorruptCatalogIsNeverOverwritten(t *testing.T) {
	for name, content := range map[string]string{"invalid_json": "{not json", "empty": "   ", "empty_array": "[]"} {
		t.Run(name, func(t *testing.T) {
			c, runtimePath, _ := newTestCatalog(t, false)
			writeTemplate(t, runtimePath, content)
			if _, err := c.GetAll(); !errors.Is(err, ErrCatalogUnreadable) {
				t.Fatalf("应报 ErrCatalogUnreadable: %v", err)
			}
			raw, _ := os.ReadFile(runtimePath)
			if string(raw) != content {
				t.Fatal("损坏文件不得被覆盖")
			}
			// 写操作同样被拒。
			if _, err := c.Create(Profile{Key: "x", Name: "x"}); !errors.Is(err, ErrCatalogUnreadable) {
				t.Fatalf("损坏文件上的写操作应被拒: %v", err)
			}
		})
	}
}

// TestEnsureBuiltInDefaultsRules 内置补齐/升级规则。
func TestEnsureBuiltInDefaultsRules(t *testing.T) {
	base := func(key, headers string, builtin bool, updatedAt *time.Time) Profile {
		return Profile{Id: newGUID(), Key: key, Name: "old-" + key, HeadersJson: strPtr(headers),
			IsBuiltIn: builtin, IsEnabled: true, SortOrder: 99, UpdatedAt: updatedAt}
	}
	t.Run("旧版特征头升级且同步名称排序", func(t *testing.T) {
		p := base("CodexCli", `{"User-Agent":"codex_cli_rs/0.1.0"}`, true, nil)
		list := ensureBuiltInDefaults([]Profile{p})
		var got *Profile
		for i := range list {
			if list[i].Key == "CodexCli" {
				got = &list[i]
			}
		}
		def, _ := DefaultBuiltInProfiles()
		var defCodex Profile
		for _, d := range def {
			if d.Key == "CodexCli" {
				defCodex = d
			}
		}
		if got.HeadersJson == nil || *got.HeadersJson != *defCodex.HeadersJson {
			t.Fatal("旧版特征头应升级为默认")
		}
		if got.Name != defCodex.Name || got.SortOrder != defCodex.SortOrder {
			t.Fatal("内置预设应同步名称与排序")
		}
		if got.Id != p.Id {
			t.Fatal("同步不应改变 Id")
		}
	})
	t.Run("用户编辑过的头不升级", func(t *testing.T) {
		edited := `{"User-Agent":"Codex Desktop/0.153.3 (custom; edited by user)"}`
		p := base("CodexCli", edited, true, timePtr(time.Now()))
		list := ensureBuiltInDefaults([]Profile{p})
		if *list[0].HeadersJson != edited {
			t.Fatal("用户编辑过的头不得被覆盖")
		}
	})
	t.Run("用户自定义同Key不受影响", func(t *testing.T) {
		// 对齐 .NET：同 Key 已存在（即便是用户自定义）则不补内置默认，自定义方案原样保留。
		p := base("codexcli", `{"User-Agent":"mine/1.0"}`, false, nil)
		list := ensureBuiltInDefaults([]Profile{p})
		var custom, builtin int
		for _, x := range list {
			if !x.IsBuiltIn && x.Key == "codexcli" {
				custom++
				if x.Name != "old-codexcli" || x.SortOrder != 99 || *x.HeadersJson != `{"User-Agent":"mine/1.0"}` {
					t.Fatal("用户自定义同名方案被改动")
				}
			}
			if x.IsBuiltIn && strings.EqualFold(x.Key, "CodexCli") {
				builtin++
			}
		}
		if custom != 1 || builtin != 0 {
			t.Fatalf("自定义 %d 内置 %d（期望 1/0：同 Key 不补内置）", custom, builtin)
		}
		if len(list) != 1+10 {
			t.Fatalf("其余 10 个内置应补齐，实际 %d", len(list))
		}
	})
	t.Run("缺失补齐与下线清理", func(t *testing.T) {
		only := base("OpenCode", "{}", true, nil)
		dead := base("GeminiCli", `{"User-Agent":"x"}`, true, nil)
		customDead := base("GeminiCli", `{"User-Agent":"mine"}`, false, nil)
		list := ensureBuiltInDefaults([]Profile{only, dead, customDead})
		// OpenCode 已存在（同步）→ 补 10 个；GeminiCli 内置被清、自定义保留。
		if len(list) != 1+10+1 {
			t.Fatalf("应 10 补齐 + 1 已有内置 + 1 自定义，实际 %d", len(list))
		}
		for _, x := range list {
			if x.IsBuiltIn && strings.EqualFold(x.Key, "GeminiCli") {
				t.Fatal("下线的内置预设应被清理")
			}
		}
	})
	t.Run("Antigravity 旧版单UA精确升级", func(t *testing.T) {
		p := base("Antigravity", `{"User-Agent":"`+legacyAntigravityCliUA+`"}`, true, nil)
		list := ensureBuiltInDefaults([]Profile{p})
		hm, err := list[0].HeaderMap()
		if err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(hm["User-Agent"], "antigravity/cli/1.5.14") {
			t.Fatalf("旧版单 UA 应升级: %q", hm["User-Agent"])
		}
		// 已编辑过（UpdatedAt 非空）的旧 UA 不升级。
		p2 := base("Antigravity", `{"User-Agent":"`+legacyAntigravityCliUA+`"}`, true, timePtr(time.Now()))
		list2 := ensureBuiltInDefaults([]Profile{p2})
		if !strings.Contains(*list2[0].HeadersJson, legacyAntigravityCliUA) {
			t.Fatal("用户编辑过的 Antigravity 档案不得升级")
		}
	})
	t.Run("AntigravityDesktop 仅头为空才补", func(t *testing.T) {
		edited := `{"User-Agent":"antigravity/custom"}`
		list := ensureBuiltInDefaults([]Profile{base("AntigravityDesktop", edited, true, nil)})
		if *list[0].HeadersJson != edited {
			t.Fatal("Desktop 已有头不得覆盖")
		}
		list2 := ensureBuiltInDefaults([]Profile{base("AntigravityDesktop", "", true, nil)})
		hm, err := list2[0].HeaderMap()
		if err != nil || !strings.HasPrefix(hm["User-Agent"], "antigravity/hub/") {
			t.Fatalf("Desktop 空头应补默认: %v %v", err, hm)
		}
	})
	t.Run("WorkBuddy 回填强制流式标记且保留已编辑头", func(t *testing.T) {
		list := ensureBuiltInDefaults([]Profile{base("WorkBuddy", `{"User-Agent":"WorkBuddy/custom","X-Mine":"1"}`, true, timePtr(time.Now()))})
		hm, err := list[0].HeaderMap()
		if err != nil {
			t.Fatal(err)
		}
		if hm[ForceStreamHeader] != "true" || hm["X-Mine"] != "1" || hm["User-Agent"] != "WorkBuddy/custom" {
			t.Fatalf("回填应仅追加缺失标记: %v", hm)
		}
		// 已显式存在（含 false）不改。
		list2 := ensureBuiltInDefaults([]Profile{base("WorkBuddy", `{"User-Agent":"WorkBuddy/custom","x-aitool-force-stream":"false"}`, true, timePtr(time.Now()))})
		hm2, _ := list2[0].HeaderMap()
		if hm2["x-aitool-force-stream"] != "false" {
			t.Fatal("已显式存在的标记不得改动")
		}
	})
}

// TestCrudAndReset CRUD 与重置内置。
func TestCrudAndReset(t *testing.T) {
	c, _, _ := newTestCatalog(t, false)
	created, err := c.Create(Profile{Key: "  MyClient ", Name: "My", HeadersJson: strPtr(`{"X":"1"}`), IsEnabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if created.Key != "MyClient" || created.Id == "" || created.UpdatedAt != nil || !created.CreatedAt.Equal(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)) {
		t.Fatalf("Create 结果错误: %+v", created)
	}
	// 重复 Key（忽略大小写）。
	var dk *ErrDuplicateKey
	if _, err := c.Create(Profile{Key: "myclient", Name: "dup"}); !errors.As(err, &dk) {
		t.Fatalf("重复 Key 应报 ErrDuplicateKey: %v", err)
	}
	// 与内置 Key 冲突。
	if _, err := c.Create(Profile{Key: "codexcli", Name: "x"}); err == nil {
		t.Fatal("与内置 Key 冲突应拒绝")
	}
	// Update。
	updated, err := c.Update(created.Id, func(p *Profile) { p.IsEnabled = false })
	if err != nil || updated == nil || updated.IsEnabled || updated.UpdatedAt == nil {
		t.Fatalf("Update 失败: %v %v", err, updated)
	}
	if got, _ := c.GetByKey("MyClient"); got == nil || got.IsEnabled {
		t.Fatal("更新应立即对读可见")
	}
	if miss, err := c.Update(newGUID(), func(*Profile) {}); err != nil || miss != nil {
		t.Fatalf("更新不存在应返回 nil: %v %v", miss, err)
	}
	// 内置不可删。
	if _, err := c.Delete(mustIdByKey(t, c, "CodexCli")); !errors.Is(err, ErrBuiltInUndeletable) {
		t.Fatalf("内置应拒绝删除: %v", err)
	}
	// 自定义可删。
	if ok, err := c.Delete(created.Id); err != nil || !ok {
		t.Fatalf("自定义删除失败: %v %v", err, ok)
	}
	if ok, _ := c.Delete(created.Id); ok {
		t.Fatal("重复删除应返回 false")
	}
	// 重置内置：保留自定义，内置恢复默认。
	if _, err := c.Create(Profile{Key: "KeepMe", Name: "keep"}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Update(mustIdByKey(t, c, "CodexCli"), func(p *Profile) { p.Name = "篡改" }); err != nil {
		t.Fatal(err)
	}
	all, err := c.ResetBuiltIns()
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 12 {
		t.Fatalf("重置后应 11 内置 + 1 自定义，实际 %d", len(all))
	}
	if got, _ := c.GetByKey("CodexCli"); got == nil || got.Name == "篡改" {
		t.Fatal("重置应恢复内置默认")
	}
	if got, _ := c.GetByKey("KeepMe"); got == nil {
		t.Fatal("重置应保留自定义")
	}
}

func mustIdByKey(t *testing.T, c *Catalog, key string) string {
	t.Helper()
	p, err := c.GetByKey(key)
	if err != nil || p == nil {
		t.Fatalf("GetByKey %s: %v %v", key, err, p)
	}
	return p.Id
}

// TestActiveProfilesDictionary 仅启用且头非空的方案。
func TestActiveProfilesDictionary(t *testing.T) {
	c, _, _ := newTestCatalog(t, false)
	if _, err := c.Update(mustIdByKey(t, c, "OpenCode"), func(p *Profile) { p.IsEnabled = false }); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(Profile{Key: "EmptyHeaders", Name: "e", IsEnabled: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Create(Profile{Key: "DisabledCustom", Name: "d", HeadersJson: strPtr(`{"X":"1"}`), IsEnabled: false}); err != nil {
		t.Fatal(err)
	}
	dict, err := c.GetActiveProfilesDictionary()
	if err != nil {
		t.Fatal(err)
	}
	if _, has := dict["opencode"]; has {
		t.Fatal("停用的方案不应出现")
	}
	if _, has := dict["emptyheaders"]; has {
		t.Fatal("头为空的方案不应出现")
	}
	if _, has := dict["disabledcustom"]; has {
		t.Fatal("停用的自定义方案不应出现")
	}
	if dict["codexcli"] == "" {
		t.Fatal("启用的内置方案应出现")
	}
}

// TestConcurrentInitializeInitializesOnce 并发首次访问只初始化一次。
func TestConcurrentInitializeInitializesOnce(t *testing.T) {
	c, runtimePath, _ := newTestCatalog(t, false)
	var wg sync.WaitGroup
	errs := make([]error, 16)
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			all, err := c.GetAll()
			if err == nil && len(all) != 11 {
				err = errors.New("count mismatch")
			}
			errs[i] = err
		}(i)
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("goroutine %d: %v", i, err)
		}
	}
	raw, err := os.ReadFile(runtimePath)
	if err != nil {
		t.Fatal(err)
	}
	var list []Profile
	if err := json.Unmarshal(raw, &list); err != nil || len(list) != 11 {
		t.Fatalf("落盘内容错误: %v %d", err, len(list))
	}
}

// TestEmbeddedDefaultsParse 内嵌默认档案可解析且 Key 唯一、Id 为固定 GUID。
func TestEmbeddedDefaultsParse(t *testing.T) {
	defaults, err := DefaultBuiltInProfiles()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, d := range defaults {
		if !d.IsBuiltIn || !d.IsEnabled || d.Key == "" || len(d.Id) != 36 {
			t.Fatalf("默认档案字段异常: %+v", d)
		}
		if seen[strings.ToLower(d.Key)] {
			t.Fatalf("默认档案 Key 重复: %s", d.Key)
		}
		seen[strings.ToLower(d.Key)] = true
		if _, err := d.HeaderMap(); err != nil {
			t.Fatalf("%s HeadersJson 非法: %v", d.Key, err)
		}
	}
}
