package headers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	"github.com/kaixin1995/AITool/go/internal/headerprofile"
)

func TestAsyncVersionCheckTaskProgressAndOperationLogs(t *testing.T) {
	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
	logPath := filepath.Join(dir, "version-check-logs.json")

	codex, err := cat.GetByKey(headerprofile.KeyCodexCli)
	if err != nil || codex == nil {
		t.Fatalf("missing built-in CodexCli: %v", err)
	}

	var releaseHits atomic.Int32
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			releaseHits.Add(1)
			rec := httptest.NewRecorder()
			switch req.URL.String() {
			case "https://registry.npmjs.org/@openai/codex/latest":
				_, _ = rec.WriteString(`{"version":"0.180.0"}`)
			case "https://api.github.com/repos/openai/codex/releases?per_page=5":
				_, _ = rec.WriteString(`[{"tag_name":"rust-v0.181.0-alpha.1","prerelease":true,"published_at":"2026-12-05T10:00:00Z"}]`)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}

	p := NewPlugin(Deps{
		Catalog:          cat,
		ReleaseFeed:      NewReleaseFeedService(mockClient),
		OperationLogPath: logPath,
		AiComplete: func(ctx context.Context, _ string) (string, error) {
			NotifyAiCallObserver(ctx, AiCallAttemptTrace{
				AttemptIndex:    1,
				CandidateIndex:  1,
				CandidateTotal:  2,
				SiteName:        "号池站点A",
				ModelName:       "gpt-5.4",
				ProtocolType:    "OpenAI",
				ReasoningEffort: "low",
				Status:          "running",
			})
			time.Sleep(15 * time.Millisecond)
			NotifyAiCallObserver(ctx, AiCallAttemptTrace{
				AttemptIndex:    1,
				CandidateIndex:  1,
				CandidateTotal:  2,
				SiteName:        "号池站点A",
				ModelName:       "gpt-5.4",
				ProtocolType:    "OpenAI",
				ReasoningEffort: "low",
				Status:          "success",
				HttpStatus:      200,
				DurationMs:      15,
				InputTokens:     320,
				OutputTokens:    45,
				ResponsePreview: `{"version":"0.181.0-alpha.1","known":true}`,
			})
			return `{"version":"0.181.0-alpha.1","known":true,"note":"GitHub 预发布版 0.181.0-alpha.1"}`, nil
		},
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. 启动异步查版任务
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/"+codex.Id+"/ai-latest-version/start", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("start task failed: %d %s", w.Code, w.Body.String())
	}
	var startResp struct {
		Data VersionCheckTaskSnapshot `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &startResp); err != nil {
		t.Fatalf("decode start resp failed: %v", err)
	}
	taskID := startResp.Data.TaskID
	if taskID == "" {
		t.Fatalf("expected non-empty taskId, got %+v", startResp.Data)
	}

	// 2. 轮询直到完成
	var finalSnap VersionCheckTaskSnapshot
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		rw := httptest.NewRecorder()
		r.ServeHTTP(rw, httptest.NewRequest(http.MethodGet, AdminPrefix+"/ai-latest-version/tasks/"+taskID, nil))
		if rw.Code != http.StatusOK {
			t.Fatalf("poll task failed: %d %s", rw.Code, rw.Body.String())
		}
		var pollResp struct {
			Data VersionCheckTaskSnapshot `json:"data"`
		}
		_ = json.Unmarshal(rw.Body.Bytes(), &pollResp)
		finalSnap = pollResp.Data
		if finalSnap.Status != "running" {
			break
		}
		time.Sleep(15 * time.Millisecond)
	}
	if finalSnap.Status != "succeeded" || finalSnap.Percent != 100 {
		t.Fatalf("expected succeeded 100%%, got status=%s percent=%d err=%s", finalSnap.Status, finalSnap.Percent, finalSnap.Error)
	}
	if len(finalSnap.FeedSources) != 2 {
		t.Fatalf("expected 2 release source probes, got %+v", finalSnap.FeedSources)
	}
	if len(finalSnap.AiAttempts) != 1 || finalSnap.AiAttempts[0].SiteName != "号池站点A" || finalSnap.AiAttempts[0].ReasoningEffort != "low" || finalSnap.AiAttempts[0].OutputTokens != 45 {
		t.Fatalf("unexpected aiAttempts: %+v", finalSnap.AiAttempts)
	}
	if len(finalSnap.Steps) < 4 {
		t.Fatalf("expected at least 4 steps, got %+v", finalSnap.Steps)
	}
	if finalSnap.Result["latestVersion"] != "0.181.0-alpha.1" {
		t.Fatalf("unexpected result latestVersion: %+v", finalSnap.Result)
	}

	// 3. 查询操作日志并校验持久化重启可恢复
	lw := httptest.NewRecorder()
	r.ServeHTTP(lw, httptest.NewRequest(http.MethodGet, AdminPrefix+"/ai-latest-version/logs?status=succeeded", nil))
	if lw.Code != http.StatusOK {
		t.Fatalf("list logs failed: %d %s", lw.Code, lw.Body.String())
	}
	var logsResp struct {
		Data struct {
			Items []VersionCheckLogEntry `json:"items"`
			Total int                    `json:"total"`
		} `json:"data"`
	}
	_ = json.Unmarshal(lw.Body.Bytes(), &logsResp)
	if logsResp.Data.Total != 1 || logsResp.Data.Items[0].LatestVersion != "0.181.0-alpha.1" || len(logsResp.Data.Items[0].AiAttempts) != 1 {
		t.Fatalf("unexpected logs list: %+v", logsResp.Data)
	}

	// 模拟进程重启：新建 Tracker 从同一磁盘文件恢复日志
	reloaded := NewVersionCheckTracker(logPath, nil, nil)
	restored := reloaded.ListLogs("", "", 10)
	if len(restored) != 1 || restored[0].ProfileKey != headerprofile.KeyCodexCli {
		t.Fatalf("expected logs persisted and restored from disk, got %+v", restored)
	}

	// 4. 清空日志
	cw := httptest.NewRecorder()
	r.ServeHTTP(cw, httptest.NewRequest(http.MethodDelete, AdminPrefix+"/ai-latest-version/logs", nil))
	if cw.Code != http.StatusOK {
		t.Fatalf("clear logs failed: %d %s", cw.Code, cw.Body.String())
	}
	if after := p.tracker.ListLogs("", "", 10); len(after) != 0 {
		t.Fatalf("expected 0 logs after clear, got %d", len(after))
	}
}

func TestCancelRunningVersionCheckTask(t *testing.T) {
	dir := t.TempDir()
	cat := headerprofile.NewCatalog(filepath.Join(dir, "profiles.json"), "")
	custom, err := cat.Create(headerprofile.Profile{
		Key:         "SlowClient",
		Name:        "Slow Client",
		HeadersJson: ptrOf(`{"User-Agent":"SlowClient/1.0.0"}`),
		IsEnabled:   true,
	})
	if err != nil {
		t.Fatalf("create profile failed: %v", err)
	}

	startedCh := make(chan struct{})
	canceledCh := make(chan struct{})
	p := NewPlugin(Deps{
		Catalog: cat,
		AiComplete: func(ctx context.Context, _ string) (string, error) {
			close(startedCh)
			<-ctx.Done()
			close(canceledCh)
			return "", ctx.Err()
		},
	})
	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/"+custom.Id+"/ai-latest-version/start", nil))
	var startResp struct {
		Data VersionCheckTaskSnapshot `json:"data"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &startResp)
	taskID := startResp.Data.TaskID

	select {
	case <-startedCh:
	case <-time.After(2 * time.Second):
		t.Fatal("AiComplete was not invoked in time")
	}

	cw := httptest.NewRecorder()
	r.ServeHTTP(cw, httptest.NewRequest(http.MethodPost, AdminPrefix+"/ai-latest-version/tasks/"+taskID+"/cancel", nil))
	if cw.Code != http.StatusOK || !strings.Contains(cw.Body.String(), `"status":"canceled"`) {
		t.Fatalf("cancel task failed: %d %s", cw.Code, cw.Body.String())
	}

	select {
	case <-canceledCh:
	case <-time.After(2 * time.Second):
		t.Fatal("cancel did not propagate to AiComplete ctx")
	}

	logs := p.tracker.ListLogs(custom.Id, "canceled", 10)
	if len(logs) != 1 || logs[0].Status != "canceled" {
		t.Fatalf("expected canceled log entry, got %+v", logs)
	}
}

func TestReleaseFeedConcurrentLookupAndCacheProbe(t *testing.T) {
	var hits atomic.Int32
	mockClient := &http.Client{
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			hits.Add(1)
			rec := httptest.NewRecorder()
			switch req.URL.String() {
			case "https://registry.npmjs.org/@openai/codex/latest":
				_, _ = rec.WriteString(`{"version":"0.175.0"}`)
			case "https://api.github.com/repos/openai/codex/releases?per_page=5":
				rec.WriteHeader(http.StatusForbidden)
			default:
				rec.WriteHeader(http.StatusNotFound)
			}
			return rec.Result(), nil
		}),
	}
	svc := NewReleaseFeedService(mockClient)
	res1 := svc.Lookup(context.Background(), "codexcli")
	if !res1.Success || res1.Cached || len(res1.Probes) != 2 {
		t.Fatalf("first lookup mismatch: %+v", res1)
	}
	if res1.Probes[0].Status != "ok" || res1.Probes[1].Status != "failed" || res1.Probes[1].HttpStatus != 403 {
		t.Fatalf("expected probe[0]=ok and probe[1]=failed 403, got %+v", res1.Probes)
	}

	res2 := svc.Lookup(context.Background(), "codexcli")
	if !res2.Success || !res2.Cached || hits.Load() != 2 {
		t.Fatalf("expected cached lookup without extra HTTP hits, got res2=%+v hits=%d", res2, hits.Load())
	}
}

func ptrOf(s string) *string { return &s }
