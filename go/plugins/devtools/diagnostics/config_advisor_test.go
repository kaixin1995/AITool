package diagnostics

import (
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
	"github.com/kaixin1995/AITool/go/internal/metadata"
	"github.com/kaixin1995/AITool/go/internal/storage"
	"github.com/kaixin1995/AITool/go/plugins/devtools/dumps"
	"github.com/kaixin1995/AITool/go/plugins/protocols/composite"
	"github.com/kaixin1995/AITool/go/plugins/storage/sqlite"
)

type stubDumpProvider struct {
	items   []dumps.DiagnosticDumpItem
	content map[string]string
}

func (s *stubDumpProvider) ListRecentDumps(limit int) []dumps.DiagnosticDumpItem {
	if limit > 0 && len(s.items) > limit {
		return s.items[:limit]
	}
	return s.items
}

func (s *stubDumpProvider) ReadDumpContent(fileName string) (string, bool) {
	v, ok := s.content[fileName]
	return v, ok
}

type stubEventBus struct {
	topics []string
}

func (b *stubEventBus) Publish(topic string, _ any) {
	b.topics = append(b.topics, topic)
}

type captureAdvisorExec struct {
	lastPrompt string
	replyJSON  string
}

func (e *captureAdvisorExec) Forward(_ context.Context, _, _ string, _ *metadata.RouteTarget, rawBody []byte, _ int) (bool, int, []byte, int64, string) {
	e.lastPrompt = string(rawBody)
	resp, _ := json.Marshal(map[string]any{
		"choices": []map[string]any{
			{
				"message": map[string]any{
					"reasoning_content": "逐步分析抓包状态码与超时参数",
					"content":           "```json\n" + e.replyJSON + "\n```",
				},
			},
		},
	})
	return true, http.StatusOK, resp, 25, ""
}

func TestConfigAdvisorDiagnoseApplyAndRevert(t *testing.T) {
	ctx := context.Background()
	b, err := sqlite.Open(filepath.Join(t.TempDir(), "advisor.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Close()
	if err := b.InitializeDatabase(ctx); err != nil {
		t.Fatal(err)
	}

	now := domain.NewDbTime(time.Now().Local())
	diagModelID := "11111111-1111-1111-1111-111111111111"
	customSiteID := "22222222-2222-2222-2222-222222222222"
	managedSiteID := "22222222-2222-2222-2222-222222222223"
	mapID := "33333333-3333-3333-3333-333333333333"
	managedSource := "Codex"

	if err := storage.Insert(ctx, b.Writer(), &domain.ModelLibraryItem{
		Id: diagModelID, ModelName: "claude-sonnet-4-5", DisplayName: "Claude Sonnet",
		ModelType: "chat", OverrideReasoningEffort: "", ClientEmulation: "default", IsEnabled: true, CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.Site{
		Id: customSiteID, Name: "CustomRelay", BaseUrl: "https://relay.example.com",
		ApiKey: "sk-super-secret-do-not-leak", ProtocolType: "OpenAI", SupportsOpenAi: true,
		IsEnabled: true, EndpointPathMode: "standard-root", ClientEmulation: "default", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.Site{
		Id: managedSiteID, Name: "ManagedCodex", BaseUrl: "https://codex.example.com",
		ApiKey: "sk-managed-secret", ProtocolType: "Responses", SupportsResponses: true,
		ManagedSource: &managedSource, IsEnabled: true, EndpointPathMode: "standard-root", ClientEmulation: "CodexCli", CreatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := storage.Insert(ctx, b.Writer(), &domain.SiteModelMapping{
		Id: mapID, SiteId: customSiteID, ModelLibraryItemId: diagModelID,
		RemoteModelName: "claude-sonnet-4-5", MaxConcurrency: 0, IsEnabled: true, ClientEmulation: "default",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Writer().ExecContext(ctx, `UPDATE SystemRuntimeSettings
		SET DefaultAiTargetMappingId=?, ProxyRequestTimeoutSeconds=60, ProxyRetryCount=1,
		    CircuitBreakerFailureThreshold=5, CircuitBreakerRecoveryMinutes=2,
		    StreamHeadBufferEnabled=0, DeveloperFeaturesEnabled=1, DeveloperFailureDumpEnabled=1,
		    DeveloperProtocolDiagnosticsEnabled=0, DeveloperTraceEnabled=0
		WHERE Id=1`, mapID); err != nil {
		t.Fatal(err)
	}

	replyObj := map[string]any{
		"summary":           "当前代理超时偏短且未开启流式首包缓冲",
		"rootCause":         "抓包显示流式请求早期报 400/502 且缺少兼容剥离规则",
		"suggestedAction":   "按建议开启流式首包缓冲并限制映射并发",
		"configHealthScore": 68,
		"rules":             []any{},
		"configProposals": []map[string]any{
			{
				"targetScope":     "system_settings",
				"targetId":        "1",
				"fieldKey":        "streamHeadBufferEnabled",
				"currentValue":    true, // 故意填错以测试服务端 DB 校准
				"proposedValue":   true,
				"severity":        "critical",
				"currentDrawback": "未开启首包缓冲导致上游早期失败无法切流",
				"pros":            []string{"上游首包报错时可自动切换备用通道"},
				"cons":            []string{"首字到达前增加微小缓冲延迟"},
			},
			{
				"targetScope":     "system_settings",
				"targetId":        "1",
				"fieldKey":        "proxyRequestTimeoutSeconds",
				"currentValue":    999, // 故意填错
				"proposedValue":   "180",
				"severity":        "recommended",
				"currentDrawback": "60 秒超时对长推理模型偏短",
				"pros":            []string{"降低长思考任务被提前掐断的概率"},
				"cons":            []string{"慢上游卡死时占槽时间更长"},
			},
			{
				"targetScope":     "system_settings",
				"targetId":        "1",
				"fieldKey":        "circuitBreakerFailureThreshold",
				"proposedValue":   3,
				"severity":        "recommended",
				"currentDrawback": "熔断阈值偏高",
				"pros":            []string{"更快隔离故障站点"},
				"cons":            []string{"偶发抖动时更容易触发熔断"},
			},
			{
				"targetScope":     "system_settings",
				"targetId":        "1",
				"fieldKey":        "proxyRetryCount",
				"proposedValue":   1, // 与 DB 现值相同，应被过滤
				"severity":        "optional",
				"currentDrawback": "无变化",
				"pros":            []string{"无"},
				"cons":            []string{"无"},
			},
			{
				"targetScope":     "site",
				"targetId":        customSiteID,
				"fieldKey":        "apiKey", // 非白名单，必须被拦截
				"proposedValue":   "hacked",
				"severity":        "critical",
				"currentDrawback": "非法字段",
				"pros":            []string{"无"},
				"cons":            []string{"无"},
			},
			{
				"targetScope":     "site",
				"targetId":        managedSiteID, // OAuth 托管站点，必须被拦截
				"fieldKey":        "endpointPathMode",
				"proposedValue":   "versioned-base",
				"severity":        "recommended",
				"currentDrawback": "托管站点不应允许修改",
				"pros":            []string{"无"},
				"cons":            []string{"无"},
			},
			{
				"targetScope":     "site",
				"targetId":        customSiteID,
				"fieldKey":        "endpointPathMode",
				"proposedValue":   "versioned-base",
				"severity":        "recommended",
				"currentDrawback": "上游路径带版本前缀导致 404",
				"pros":            []string{"匹配中转站版本路径"},
				"cons":            []string{"切换标准上游时需改回 standard-root"},
			},
			{
				"targetScope":     "model",
				"targetId":        diagModelID,
				"fieldKey":        "overrideReasoningEffort",
				"proposedValue":   "medium",
				"severity":        "optional",
				"currentDrawback": "默认思考开销波动较大",
				"pros":            []string{"稳定推理时延与成本"},
				"cons":            []string{"复杂任务可能略微降低深度"},
			},
			{
				"targetScope":     "model_mapping",
				"targetId":        mapID,
				"fieldKey":        "maxConcurrency",
				"proposedValue":   4,
				"severity":        "recommended",
				"currentDrawback": "未限制并发导致频繁 429",
				"pros":            []string{"削峰防限流"},
				"cons":            []string{"突发请求需排队或切换其他站点"},
			},
			{
				"targetScope":     "compatibility_rules",
				"targetId":        diagModelID,
				"fieldKey":        "rules",
				"proposedValue":   []map[string]any{{"op": "strip", "target": "frequency_penalty", "scope": "all"}},
				"severity":        "critical",
				"currentDrawback": "上游拒绝 frequency_penalty 字段",
				"pros":            []string{"自动剔除不兼容字段消除 400"},
				"cons":            []string{"无法透传频率惩罚参数"},
			},
		},
	}
	replyBytes, _ := json.Marshal(replyObj)
	exec := &captureAdvisorExec{replyJSON: string(replyBytes)}
	bus := &stubEventBus{}
	var circuitCalls []int
	snapPath := filepath.Join(t.TempDir(), "ai-config-snapshots.json")

	dumpFile := "2026-12-05_fail.json"
	dumpProvider := &stubDumpProvider{
		items: []dumps.DiagnosticDumpItem{{FileName: dumpFile, Category: "failure", SiteName: "CustomRelay", RequestModel: "claude-sonnet-4-5"}},
		content: map[string]string{
			dumpFile: `{"category":"failure","status":"failed","diagnostic":{"siteId":"` + customSiteID + `","siteName":"CustomRelay","requestModel":"claude-sonnet-4-5","attemptedModel":"claude-sonnet-4-5","clientProtocol":"OpenAI","upstreamProtocol":"OpenAI","httpStatusCode":400,"totalDurationMs":61200,"errorMessage":"unsupported parameter: frequency_penalty"},"clientHeaders":{"Authorization":"Bearer sk-client-secret","User-Agent":"test-cli"},"clientRequestBody":{"model":"claude-sonnet-4-5","frequency_penalty":0.2}}`,
		},
	}

	metaCache := metadata.NewCache(b.Reader(), nil)
	p := NewPlugin(Deps{
		Reader:        b.Reader(),
		Writer:        b.Writer(),
		Metadata:      metaCache,
		Bus:           bus,
		Dumps:         dumpProvider,
		SnapshotsPath: snapPath,
		UpdateCircuitOptions: func(_ time.Duration, failThreshold int) {
			circuitCalls = append(circuitCalls, failThreshold)
		},
		Converters: composite.Registry(),
		Executor:   exec,
	})

	r := chi.NewRouter()
	r.Route(AdminPrefix, p.Admin().Mount)

	// 1. 仅开启了 DeveloperFailureDumpEnabled（未开 DeveloperProtocolDiagnosticsEnabled）时也能发起 AI 抓包诊断
	diagPayload := map[string]any{
		"mode":          "batch",
		"dumpFileNames": []string{dumpFile},
		"targetSiteName": "ManagedCodex", // 故意也引入托管站点以验证脱敏与隔离
	}
	diagBody, _ := json.Marshal(diagPayload)
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/ai-diagnose", strings.NewReader(string(diagBody))))
	if w.Code != http.StatusOK {
		t.Fatalf("ai-diagnose status=%d body=%s", w.Code, w.Body.String())
	}

	// 验证脱敏红线：绝不可把任何站点密钥或客户端 Bearer 凭证发送给诊断大模型
	for _, secret := range []string{"sk-super-secret-do-not-leak", "sk-managed-secret", "sk-client-secret"} {
		if strings.Contains(exec.lastPrompt, secret) {
			t.Fatalf("prompt leaked secret %q", secret)
		}
	}

	var diagResp struct {
		Success bool `json:"success"`
		Data    struct {
			Success           bool                 `json:"success"`
			Reasoning         string               `json:"reasoning"`
			ConfigHealthScore int                  `json:"configHealthScore"`
			ConfigProposals   []ConfigProposalItem `json:"configProposals"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &diagResp); err != nil {
		t.Fatalf("unmarshal ai-diagnose resp: %v", err)
	}
	if !diagResp.Data.Success || diagResp.Data.ConfigHealthScore != 68 || diagResp.Data.Reasoning == "" {
		t.Fatalf("unexpected diag data: %+v", diagResp.Data)
	}
	// 10 条原始提案中，剔除了无变化(1)、非白名单apiKey(1)、托管站点site修改(1)，剩余 7 条
	if len(diagResp.Data.ConfigProposals) != 7 {
		t.Fatalf("expected 7 grounded proposals, got %d: %+v", len(diagResp.Data.ConfigProposals), diagResp.Data.ConfigProposals)
	}
	// 验证服务端 DB 校准了 currentValue（不是 AI 瞎写的 999 / true）
	for _, prop := range diagResp.Data.ConfigProposals {
		if prop.FieldKey == "streamHeadBufferEnabled" && prop.CurrentValue != false {
			t.Fatalf("expected grounded streamHeadBufferEnabled currentValue=false, got %#v", prop.CurrentValue)
		}
		if prop.FieldKey == "proxyRequestTimeoutSeconds" {
			if n, ok := toIntLoose(prop.CurrentValue); !ok || n != 60 {
				t.Fatalf("expected grounded proxyRequestTimeoutSeconds currentValue=60, got %#v", prop.CurrentValue)
			}
		}
		if prop.FieldLabel == "" || len(prop.Pros) == 0 || len(prop.Cons) == 0 {
			t.Fatalf("proposal missing label/pros/cons: %+v", prop)
		}
	}

	// 2. 验证托管站点直接提交 apply 会被拒绝
	badApply, _ := json.Marshal(ApplyConfigProposalsRequest{
		Items: []ConfigProposalItem{{TargetScope: scopeSite, TargetID: managedSiteID, FieldKey: "endpointPathMode", ProposedValue: "versioned-base"}},
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/ai-config-proposals/apply", strings.NewReader(string(badApply))))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "managed_site_protected") {
		t.Fatalf("expected 400 managed_site_protected, got %d %s", w.Code, w.Body.String())
	}

	// 3. 原子一键替换 7 项合法提案
	applyBody, _ := json.Marshal(ApplyConfigProposalsRequest{
		SourceSummary: "测试抓包配置优化",
		Items:         diagResp.Data.ConfigProposals,
	})
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, AdminPrefix+"/ai-config-proposals/apply", strings.NewReader(string(applyBody))))
	if w.Code != http.StatusOK {
		t.Fatalf("apply failed: %d %s", w.Code, w.Body.String())
	}
	var applyResp struct {
		Data struct {
			AppliedCount int                  `json:"appliedCount"`
			Snapshot     *ConfigPatchSnapshot `json:"snapshot"`
		} `json:"data"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &applyResp); err != nil || applyResp.Data.Snapshot == nil {
		t.Fatalf("invalid apply resp: %v %s", err, w.Body.String())
	}
	if applyResp.Data.AppliedCount != 7 {
		t.Fatalf("expected appliedCount=7, got %d", applyResp.Data.AppliedCount)
	}
	if len(circuitCalls) != 1 || circuitCalls[0] != 3 {
		t.Fatalf("expected UpdateCircuitOptions(3), got %+v", circuitCalls)
	}
	if len(bus.topics) == 0 || bus.topics[0] != "metadata.changed" {
		t.Fatalf("expected metadata.changed event, got %+v", bus.topics)
	}

	// 验证各表已成功写入
	var rtAfter domain.SystemRuntimeSettings
	_, _ = storage.QueryFirst(ctx, b.Reader(), &rtAfter, `Id = 1`)
	if !rtAfter.StreamHeadBufferEnabled || rtAfter.ProxyRequestTimeoutSeconds != 180 || rtAfter.CircuitBreakerFailureThreshold != 3 {
		t.Fatalf("unexpected settings after apply: %+v", rtAfter)
	}
	var siteAfter domain.Site
	_, _ = storage.QueryFirst(ctx, b.Reader(), &siteAfter, `LOWER(Id)=LOWER(?)`, customSiteID)
	if siteAfter.EndpointPathMode != "versioned-base" || siteAfter.ApiKey != "sk-super-secret-do-not-leak" {
		t.Fatalf("unexpected site after apply: %+v", siteAfter)
	}
	var modelAfter domain.ModelLibraryItem
	_, _ = storage.QueryFirst(ctx, b.Reader(), &modelAfter, `LOWER(Id)=LOWER(?)`, diagModelID)
	if modelAfter.OverrideReasoningEffort != "medium" || modelAfter.CompatibilityProfileId == nil {
		t.Fatalf("unexpected model after apply: %+v", modelAfter)
	}
	var mapAfter domain.SiteModelMapping
	_, _ = storage.QueryFirst(ctx, b.Reader(), &mapAfter, `LOWER(Id)=LOWER(?)`, mapID)
	if mapAfter.MaxConcurrency != 4 {
		t.Fatalf("unexpected mapping after apply: %+v", mapAfter)
	}

	// 4. 查询快照列表
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, AdminPrefix+"/ai-config-snapshots", nil))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), applyResp.Data.Snapshot.SnapshotID) {
		t.Fatalf("list snapshots failed: %d %s", w.Code, w.Body.String())
	}

	// 5. 一键回退快照并验证全部字段精准复原
	revertURL := AdminPrefix + "/ai-config-snapshots/" + applyResp.Data.Snapshot.SnapshotID + "/revert"
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, revertURL, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("revert failed: %d %s", w.Code, w.Body.String())
	}

	var rtRev domain.SystemRuntimeSettings
	_, _ = storage.QueryFirst(ctx, b.Reader(), &rtRev, `Id = 1`)
	if rtRev.StreamHeadBufferEnabled || rtRev.ProxyRequestTimeoutSeconds != 60 || rtRev.CircuitBreakerFailureThreshold != 5 {
		t.Fatalf("settings not reverted: %+v", rtRev)
	}
	var siteRev domain.Site
	_, _ = storage.QueryFirst(ctx, b.Reader(), &siteRev, `LOWER(Id)=LOWER(?)`, customSiteID)
	if siteRev.EndpointPathMode != "standard-root" {
		t.Fatalf("site not reverted: %+v", siteRev)
	}
	var modelRev domain.ModelLibraryItem
	_, _ = storage.QueryFirst(ctx, b.Reader(), &modelRev, `LOWER(Id)=LOWER(?)`, diagModelID)
	if modelRev.OverrideReasoningEffort != "" || modelRev.CompatibilityProfileId != nil {
		t.Fatalf("model not reverted: %+v", modelRev)
	}
	var mapRev domain.SiteModelMapping
	_, _ = storage.QueryFirst(ctx, b.Reader(), &mapRev, `LOWER(Id)=LOWER(?)`, mapID)
	if mapRev.MaxConcurrency != 0 {
		t.Fatalf("mapping not reverted: %+v", mapRev)
	}
	if len(circuitCalls) != 2 || circuitCalls[1] != 5 {
		t.Fatalf("expected UpdateCircuitOptions(5) on revert, got %+v", circuitCalls)
	}

	// 6. 重复回退同一快照必须被拒绝
	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodPost, revertURL, nil))
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "snapshot_already_reverted") {
		t.Fatalf("expected 400 snapshot_already_reverted, got %d %s", w.Code, w.Body.String())
	}
}
