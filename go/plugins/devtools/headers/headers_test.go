package headers

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

func TestHeaderProfilesCRUDPreviewAndAiLatestVersion(t *testing.T) {
	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")

	feedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"version":"2.5.0"}`))
	}))
	defer feedSrv.Close()

	p := NewPlugin(Deps{
		Catalog:     cat,
		ReleaseFeed: NewReleaseFeedService(feedSrv.Client()),
		AiComplete: func(_ context.Context, _ string) (string, error) {
			return `{"version":"2.5.0","known":true,"note":"发现新版"}`, nil
		},
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. List defaults (bare array)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/", nil))
	if w.Code != 200 || !strings.HasPrefix(strings.TrimSpace(w.Body.String()), "[") {
		t.Fatalf("expected bare JSON array list, got %d %s", w.Code, w.Body.String())
	}

	// 2. Create custom profile (reject CR/LF header injection first)
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/", strings.NewReader(`{"key":"Bad","name":"Bad","headersJson":"{\"X-Test\":\"ok\\r\\nX-Injected: 1\"}"}`)))
	if w.Code != 400 {
		t.Fatalf("expected CR/LF header injection rejected with 400, got %d %s", w.Code, w.Body.String())
	}

	// 2b. Create custom profile
	createBody := `{"key":"MyCustom","name":"Custom Client","headersJson":"{\"User-Agent\":\"MyClient/1.0.0\"}","isEnabled":true,"sortOrder":99}`
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/", strings.NewReader(createBody)))
	if w.Code != 200 {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	var createResp struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &createResp)
	customID := createResp.Data.ID

	// 3. Get, Update, AiLatestVersion, Preview, ResetBuiltIns, Delete
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/"+customID, nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), "MyCustom") {
		t.Fatalf("get failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/"+customID+"/ai-latest-version", nil))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"latestVersion":"2.5.0"`) || !strings.Contains(w.Body.String(), `MyClient/2.5.0`) {
		t.Fatalf("ai-latest-version failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/preview", strings.NewReader(`{"emulationPreset":"MyCustom","modelName":"claude-sonnet"}`)))
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"MyClient/1.0.0"`) {
		t.Fatalf("preview failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPut, AdminPrefix+"/"+customID, strings.NewReader(`{"key":"MyCustom","name":"Custom Updated","headersJson":"{\"User-Agent\":\"MyClient/2.5.0\"}","isEnabled":true,"sortOrder":5}`)))
	if w.Code != 200 {
		t.Fatalf("update failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, AdminPrefix+"/"+customID, nil))
	if w.Code != 200 {
		t.Fatalf("delete custom failed: %d %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/reset-builtins", nil))
	if w.Code != 200 {
		t.Fatalf("reset-builtins failed: %d %s", w.Code, w.Body.String())
	}
}

func TestAntigravityReleaseFeedDigest(t *testing.T) {
	html := `<html><head><script>var v="9.9.9"</script></head><body><article id="rel-hub-1.19.6"><time>2026-11-28</time></article><article id="rel-cli-1.4.2"><time>2026-11-25</time></article></body></html>`
	appLines := parseFeedLines("antigravity-app", html)
	if len(appLines) != 1 || !strings.Contains(appLines[0], "1.19.6") || strings.Contains(appLines[0], "9.9.9") {
		t.Fatalf("antigravity-app digest mismatch: %+v", appLines)
	}
	cliLines := parseFeedLines("antigravity-cli", html)
	if len(cliLines) != 1 || !strings.Contains(cliLines[0], "1.4.2") {
		t.Fatalf("antigravity-cli digest mismatch: %+v", cliLines)
	}
}

func TestWorkBuddyChangelogDigestAndGlobalSource(t *testing.T) {
	glSrcs, ok := knownSources["workbuddyglobal"]
	if !ok || len(glSrcs) == 0 || glSrcs[0].url != "https://www.workbuddy.ai/docs/workbuddy/Changelog" {
		t.Fatalf("missing or wrong workbuddyglobal source: %+v", glSrcs)
	}
	cnHTML := `<html><body><nav><div>侧边栏链接1</div><div>侧边栏链接2</div></nav><main><h1>WorkBuddy 更新日志&#x200B;</h1><h2>5.12.2 版本发布 🚀（2026-11-30）[灰度中]</h2><ul><li>修复 Windows 升级白屏</li></ul></main></body></html>`
	cnLines := parseFeedLines("workbuddy-changelog", cnHTML)
	if len(cnLines) != 1 || !strings.Contains(cnLines[0], "5.12.2") || strings.Contains(cnLines[0], "侧边栏链接1") {
		t.Fatalf("CN changelog digest mismatch: %+v", cnLines)
	}

	glHTML := `<html><body><aside>Sidebar Nav</aside><article><h1>Changelog</h1><h2>5.11.4</h2><p>2026-11-28</p></article></body></html>`
	glLines := parseFeedLines("workbuddy-changelog", glHTML)
	if len(glLines) != 1 || !strings.Contains(glLines[0], "5.11.4") || strings.Contains(glLines[0], "Sidebar Nav") {
		t.Fatalf("Global changelog digest mismatch: %+v", glLines)
	}
}

func TestExtractJSONBlockAndPrereleaseUpgrade(t *testing.T) {
	noisy := "<think>check {foo: bar} first</think>\n```json\n{\"version\":\"rust-v0.154.0-alpha.1\",\"known\":true,\"note\":\"测试版发布\"}\n```\nextra {ignored}"
	got := extractJSONBlock(noisy)
	if !strings.Contains(got, `"version":"rust-v0.154.0-alpha.1"`) {
		t.Fatalf("extractJSONBlock failed on noisy output: %q", got)
	}
	if v := normalizeVersionTag("rust-v0.154.0-alpha.1"); v != "0.154.0-alpha.1" {
		t.Fatalf("normalizeVersionTag failed: %q", v)
	}

	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
	wbGlobal, err := cat.GetByKey(headerprofile.KeyWorkBuddyGlobal)
	if err != nil || wbGlobal == nil {
		t.Fatalf("missing WorkBuddyGlobal built-in: %v", err)
	}

	// 通过 mock RoundTripper 拦截 workbuddy.ai/docs/workbuddy/Changelog
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.String() == "https://www.workbuddy.ai/docs/workbuddy/Changelog" {
				rec := httptest.NewRecorder()
				_, _ = rec.WriteString(`<main><h1>Changelog</h1><h2>5.12.0 (2026-12-05) [Preview]</h2></main>`)
				return rec.Result(), nil
			}
			rec := httptest.NewRecorder()
			rec.WriteHeader(http.StatusNotFound)
			return rec.Result(), nil
		}),
	}
	var seenPrompt string
	p := NewPlugin(Deps{
		Catalog:     cat,
		ReleaseFeed: NewReleaseFeedService(mockClient),
		AiComplete: func(_ context.Context, prompt string) (string, error) {
			seenPrompt = prompt
			return "```json\n{\"version\":\"v5.12.0\",\"known\":true,\"note\":\"workbuddy.ai 官方更新页 5.12.0 测试版\"}\n```", nil
		},
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/"+wbGlobal.Id+"/ai-latest-version", nil))
	if w.Code != 200 {
		t.Fatalf("WorkBuddyGlobal ai-latest-version status=%d body=%s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"latestVersion":"5.12.0"`) || !strings.Contains(body, `"changed":true`) || !strings.Contains(body, `workbuddy-ai/5.12.0`) {
		t.Fatalf("WorkBuddyGlobal upgrade response mismatch: %s", body)
	}
	if !strings.Contains(seenPrompt, "workbuddy.ai/docs/workbuddy/Changelog") || !strings.Contains(seenPrompt, "允许灰度版") {
		t.Fatalf("prompt should include global changelog source and allow prereleases: %s", seenPrompt)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestDailyAutoUpgradeScheduleAndExecution(t *testing.T) {
	loc := time.FixedZone("CST", 8*3600)
	// 02:30 -> 当日 03:00
	t1 := time.Date(2026, 12, 3, 2, 30, 0, 0, loc)
	if got := nextDailyRun(t1, 3, 0); !got.Equal(time.Date(2026, 12, 3, 3, 0, 0, 0, loc)) {
		t.Fatalf("expected same day 03:00, got %v", got)
	}
	// 03:00 或 18:00 -> 次日 03:00
	t2 := time.Date(2026, 12, 3, 18, 0, 0, 0, loc)
	if got := nextDailyRun(t2, 3, 0); !got.Equal(time.Date(2026, 12, 4, 3, 0, 0, 0, loc)) {
		t.Fatalf("expected next day 03:00, got %v", got)
	}

	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			switch req.URL.String() {
			case "https://www.workbuddy.cn/docs/workbuddy/Changelog":
				_, _ = rec.WriteString(`<main><h1>WorkBuddy 更新日志</h1><h2>5.13.0 版本发布（2026-12-05）[灰度中]</h2></main>`)
			case "https://www.workbuddy.ai/docs/workbuddy/Changelog":
				_, _ = rec.WriteString(`<main><h1>Changelog</h1><h2>5.12.0</h2></main>`)
			case "https://api.github.com/repos/openai/codex/releases?per_page=5":
				_, _ = rec.WriteString(`[{"tag_name":"rust-v0.177.0-alpha.1","prerelease":true,"published_at":"2026-12-05T00:00:00Z"}]`)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}
	p := NewPlugin(Deps{
		Catalog:                 cat,
		ReleaseFeed:             NewReleaseFeedService(mockClient),
		AutoUpgradePause:        -1, // 测试无等待
		StartupAutoUpgradeDelay: -1, // 显式同步调用 RunAutoUpgradeOnce，禁用后台启动抢跑
	})
	if err := p.Start(context.Background(), nil); err != nil {
		t.Fatalf("Start failed: %v", err)
	}
	defer func() { _ = p.Stop(context.Background()) }()

	upgraded := p.RunAutoUpgradeOnce(context.Background())
	if upgraded < 3 {
		t.Fatalf("expected at least 3 profiles upgraded (WorkBuddy, WorkBuddyGlobal, CodexCli/CodexVsCode), got %d", upgraded)
	}

	wb, _ := cat.GetByKey(headerprofile.KeyWorkBuddy)
	wbHdrs, _ := wb.HeaderMap()
	if wbHdrs["User-Agent"] != "WorkBuddy/5.13.0 WorkBuddy/5.13.0 CLI/2.165.0" || wbHdrs["X-IDE-Version"] != "5.13.0" {
		t.Fatalf("WorkBuddy auto-upgrade mismatch: %+v", wbHdrs)
	}
	wbg, _ := cat.GetByKey(headerprofile.KeyWorkBuddyGlobal)
	wbgHdrs, _ := wbg.HeaderMap()
	if wbgHdrs["User-Agent"] != "WorkBuddy/5.12.0 workbuddy-ai/5.12.0 CLI/2.165.0" || wbgHdrs["X-IDE-Version"] != "5.12.0" {
		t.Fatalf("WorkBuddyGlobal auto-upgrade mismatch: %+v", wbgHdrs)
	}
	codex, _ := cat.GetByKey(headerprofile.KeyCodexCli)
	codexHdrs, _ := codex.HeaderMap()
	if !strings.Contains(codexHdrs["User-Agent"], "Codex Desktop/0.177.0-alpha.1") {
		t.Fatalf("CodexCli prerelease auto-upgrade mismatch: %+v", codexHdrs)
	}
}

func TestEnsureProfileFreshAndStartupAutoUpgrade(t *testing.T) {
	t.Run("按需保鲜单模板且冷却生效、不调用AI", func(t *testing.T) {
		dir := t.TempDir()
		cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
		now := time.Date(2026, 12, 5, 17, 0, 0, 0, time.UTC)
		hits := 0
		aiCalled := false
		mockClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				hits++
				rec := httptest.NewRecorder()
				switch req.URL.String() {
				case "https://registry.npmjs.org/@openai/codex/latest":
					_, _ = rec.WriteString(`{"version":"0.175.0"}`)
				case "https://api.github.com/repos/openai/codex/releases?per_page=5":
					_, _ = rec.WriteString(`[{"tag_name":"rust-v0.177.0-alpha.2","prerelease":true,"published_at":"2026-12-05T00:00:00Z"}]`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			}),
		}
		feed := NewReleaseFeedService(mockClient)
		feed.Now = func() time.Time { return now }
		p := NewPlugin(Deps{
			Catalog:     cat,
			ReleaseFeed: feed,
			Now:         func() time.Time { return now },
			AiComplete: func(_ context.Context, _ string) (string, error) {
				aiCalled = true
				return `{"version":"9.9.9","known":true}`, nil
			},
		})

		if !p.EnsureProfileFresh(context.Background(), headerprofile.KeyCodexCli) {
			t.Fatal("首次按需保鲜应升级 CodexCli 并返回 true")
		}
		if aiCalled {
			t.Fatal("EnsureProfileFresh 不应调用 AiComplete")
		}
		codex, _ := cat.GetByKey(headerprofile.KeyCodexCli)
		codexHdrs, _ := codex.HeaderMap()
		if !strings.Contains(codexHdrs["User-Agent"], "Codex Desktop/0.177.0-alpha.2") {
			t.Fatalf("CodexCli 按需升级结果异常: %+v", codexHdrs)
		}
		firstHits := hits
		// 冷却期内再次调用不得触发网络请求。
		if p.EnsureProfileFresh(context.Background(), headerprofile.KeyCodexCli) {
			t.Fatal("冷却期内不应重复升级")
		}
		if hits != firstHits {
			t.Fatalf("冷却期内不应再打上游: before=%d after=%d", firstHits, hits)
		}
	})

	t.Run("启动后短延迟自动触发一次升级", func(t *testing.T) {
		dir := t.TempDir()
		cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
		mockClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				if req.URL.String() == "https://registry.npmjs.org/@openai/codex/latest" {
					_, _ = rec.WriteString(`{"version":"0.178.0"}`)
					return rec.Result(), nil
				}
				rec.WriteHeader(http.StatusNotFound)
				return rec.Result(), nil
			}),
		}
		p := NewPlugin(Deps{
			Catalog:                 cat,
			ReleaseFeed:             NewReleaseFeedService(mockClient),
			AutoUpgradePause:        -1,
			StartupAutoUpgradeDelay: 15 * time.Millisecond,
		})
		if err := p.Start(context.Background(), nil); err != nil {
			t.Fatalf("Start failed: %v", err)
		}
		defer func() { _ = p.Stop(context.Background()) }()

		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			codex, _ := cat.GetByKey(headerprofile.KeyCodexCli)
			if codex != nil {
				hdrs, _ := codex.HeaderMap()
				if strings.Contains(hdrs["User-Agent"], "Codex Desktop/0.178.0") {
					return
				}
			}
			time.Sleep(20 * time.Millisecond)
		}
		t.Fatal("启动后自动升级未在预期时间内将 CodexCli 升级到 0.178.0")
	})
}

type capturedLogRecord struct {
	msg   string
	attrs map[string]any
}

type captureSlogHandler struct {
	mu      *sync.Mutex
	records *[]capturedLogRecord
}

func (h *captureSlogHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *captureSlogHandler) Handle(_ context.Context, r slog.Record) error {
	attrs := make(map[string]any)
	r.Attrs(func(a slog.Attr) bool {
		attrs[a.Key] = a.Value.Any()
		return true
	})
	h.mu.Lock()
	*h.records = append(*h.records, capturedLogRecord{msg: r.Message, attrs: attrs})
	h.mu.Unlock()
	return nil
}
func (h *captureSlogHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *captureSlogHandler) WithGroup(string) slog.Handler      { return h }

func TestClaudeCodeDesktopAutoUpgradeLoggingAndMismatch(t *testing.T) {
	setupClaudeDesktop := func(t *testing.T, cliHTML, npmJSON, deskHTML string) (*Plugin, *headerprofile.Catalog, *[]capturedLogRecord, string, string) {
		t.Helper()
		dir := t.TempDir()
		cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
		prof, err := cat.GetByKey(headerprofile.KeyClaudeCodeDesktop)
		if err != nil || prof == nil {
			t.Fatalf("missing built-in ClaudeCodeDesktop: %v", err)
		}
		// 固定初始版本确保测试完全确定性
		initHeaders := `{"User-Agent":"claude-cli/2.1.337 (external, claude-desktop)","Anthropic-Client-Version":"1.1.3800"}`
		if _, err := cat.Update(prof.Id, func(cur *headerprofile.Profile) {
			cp := initHeaders
			cur.HeadersJson = &cp
		}); err != nil {
			t.Fatalf("seed ClaudeCodeDesktop: %v", err)
		}
		mockClient := &http.Client{
			Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				switch req.URL.String() {
				case "https://code.claude.com/docs/en/changelog":
					if cliHTML == "" {
						rec.WriteHeader(http.StatusNotFound)
					} else {
						_, _ = rec.WriteString(cliHTML)
					}
				case "https://registry.npmjs.org/@anthropic-ai/claude-code/latest":
					if npmJSON == "" {
						rec.WriteHeader(http.StatusNotFound)
					} else {
						_, _ = rec.WriteString(npmJSON)
					}
				case "https://aiticker.site/tools/claude-desktop/releases/":
					if deskHTML == "" {
						rec.WriteHeader(http.StatusNotFound)
					} else {
						_, _ = rec.WriteString(deskHTML)
					}
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			}),
		}
		var mu sync.Mutex
		var logs []capturedLogRecord
		logger := slog.New(&captureSlogHandler{mu: &mu, records: &logs})
		p := NewPlugin(Deps{
			Catalog:                 cat,
			ReleaseFeed:             NewReleaseFeedService(mockClient),
			Logger:                  logger,
			AutoUpgradePause:        -1,
			StartupAutoUpgradeDelay: -1,
		})
		return p, cat, &logs, "2.1.337", "1.1.3800"
	}

	t.Run("双源不一致跳过CLI仅升级Desktop时日志与摘要无空版本", func(t *testing.T) {
		p, cat, logs, curCLI, curDesk := setupClaudeDesktop(
			t,
			`<div class="update-container" id="2-1-339"></div>`,
			`{"version":"2.1.338"}`,
			`<ul class="rel-list"><li><a><code>v1.1.3814</code></a></li></ul>`,
		)
		if !p.EnsureProfileFresh(context.Background(), headerprofile.KeyClaudeCodeDesktop) {
			t.Fatal("仅 Desktop 升级时应返回 true")
		}
		prof, _ := cat.GetByKey(headerprofile.KeyClaudeCodeDesktop)
		hdrs, _ := prof.HeaderMap()
		if !strings.Contains(hdrs["User-Agent"], curCLI) {
			t.Fatalf("双源不一致时 CLI 版本应保持 %s, got %q", curCLI, hdrs["User-Agent"])
		}
		if hdrs["Anthropic-Client-Version"] != "1.1.3814" {
			t.Fatalf("Desktop 版本应升级为 1.1.3814, got %q", hdrs["Anthropic-Client-Version"])
		}
		// 校验 slog.Info 的 cliTo / desktopTo 为实际生效版本
		foundSlog := false
		for _, rec := range *logs {
			if rec.msg == "ClaudeCodeDesktop 模板已自动升级" {
				foundSlog = true
				if rec.attrs["cliFrom"] != curCLI || rec.attrs["cliTo"] != curCLI ||
					rec.attrs["desktopFrom"] != curDesk || rec.attrs["desktopTo"] != "1.1.3814" {
					t.Fatalf("slog 字段不准确: %+v", rec.attrs)
				}
			}
		}
		if !foundSlog {
			t.Fatalf("未捕获到 ClaudeCodeDesktop 模板已自动升级 日志: %+v", *logs)
		}
		// 校验操作日志：CurrentVersion/LatestVersion 使用 Desktop 版本，Summary 明确区分保持与升级
		opLogs := p.tracker.ListLogs(prof.Id, "succeeded", 10)
		if len(opLogs) != 1 {
			t.Fatalf("预期 1 条成功操作日志, got %+v", opLogs)
		}
		entry := opLogs[0]
		if entry.CurrentVersion != curDesk || entry.LatestVersion != "1.1.3814" {
			t.Fatalf("仅 Desktop 升级时应记录 Desktop 版本 (%s -> 1.1.3814), got %s -> %s", curDesk, entry.CurrentVersion, entry.LatestVersion)
		}
		if strings.Contains(entry.Summary, curCLI+"→") ||
			!strings.Contains(entry.Summary, "CLI 保持 "+curCLI+"（发布源暂未对齐）") ||
			!strings.Contains(entry.Summary, "Desktop "+curDesk+"→1.1.3814") {
			t.Fatalf("摘要格式不符: %q", entry.Summary)
		}
	})

	t.Run("仅升级CLI且Desktop保持时日志与摘要准确", func(t *testing.T) {
		p, cat, logs, curCLI, curDesk := setupClaudeDesktop(
			t,
			`<div class="update-container" id="2-1-340"></div>`,
			`{"version":"2.1.340"}`,
			`<ul class="rel-list"><li><a><code>v1.1.3800</code></a></li></ul>`,
		)
		if !p.EnsureProfileFresh(context.Background(), headerprofile.KeyClaudeCodeDesktop) {
			t.Fatal("仅 CLI 升级时应返回 true")
		}
		prof, _ := cat.GetByKey(headerprofile.KeyClaudeCodeDesktop)
		hdrs, _ := prof.HeaderMap()
		if !strings.Contains(hdrs["User-Agent"], "2.1.340") || hdrs["Anthropic-Client-Version"] != curDesk {
			t.Fatalf("头升级结果不符: %+v", hdrs)
		}
		for _, rec := range *logs {
			if rec.msg == "ClaudeCodeDesktop 模板已自动升级" {
				if rec.attrs["cliTo"] != "2.1.340" || rec.attrs["desktopTo"] != curDesk {
					t.Fatalf("slog 生效版本不准确: %+v", rec.attrs)
				}
			}
		}
		opLogs := p.tracker.ListLogs(prof.Id, "succeeded", 10)
		if len(opLogs) != 1 || opLogs[0].CurrentVersion != curCLI || opLogs[0].LatestVersion != "2.1.340" {
			t.Fatalf("仅 CLI 升级日志版本不符: %+v", opLogs)
		}
		if !strings.Contains(opLogs[0].Summary, "CLI "+curCLI+"→2.1.340") ||
			!strings.Contains(opLogs[0].Summary, "Desktop 保持 "+curDesk) {
			t.Fatalf("仅 CLI 升级摘要不符: %q", opLogs[0].Summary)
		}
	})

	t.Run("CLI与Desktop同时升级时双端版本均准确记录", func(t *testing.T) {
		p, cat, logs, curCLI, curDesk := setupClaudeDesktop(
			t,
			`<div class="update-container" id="2-1-341"></div>`,
			`{"version":"2.1.341"}`,
			`<ul class="rel-list"><li><a><code>v1.1.3820</code></a></li></ul>`,
		)
		if !p.EnsureProfileFresh(context.Background(), headerprofile.KeyClaudeCodeDesktop) {
			t.Fatal("双升级时应返回 true")
		}
		prof, _ := cat.GetByKey(headerprofile.KeyClaudeCodeDesktop)
		for _, rec := range *logs {
			if rec.msg == "ClaudeCodeDesktop 模板已自动升级" {
				if rec.attrs["cliTo"] != "2.1.341" || rec.attrs["desktopTo"] != "1.1.3820" {
					t.Fatalf("双升级 slog 不准确: %+v", rec.attrs)
				}
			}
		}
		opLogs := p.tracker.ListLogs(prof.Id, "succeeded", 10)
		if len(opLogs) != 1 || opLogs[0].CurrentVersion != curCLI || opLogs[0].LatestVersion != "2.1.341" {
			t.Fatalf("双升级操作日志版本不符: %+v", opLogs)
		}
		if !strings.Contains(opLogs[0].Summary, "CLI "+curCLI+"→2.1.341") ||
			!strings.Contains(opLogs[0].Summary, "Desktop "+curDesk+"→1.1.3820") {
			t.Fatalf("双升级摘要不符: %q", opLogs[0].Summary)
		}
	})
}
