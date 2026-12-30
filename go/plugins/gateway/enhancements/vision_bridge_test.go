package enhancements

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/kaixin1995/AITool/go/pkg/pluginsdk"
)

func TestVisionBridgeOpenAIAnthropicResponsesAndCache(t *testing.T) {
	ctx := context.Background()
	store := NewSettingsStore("", nil)
	if _, err := store.Save(ctx, GatewayEnhancementOptions{
		KeepAliveSeconds:    15,
		MetricsRetentionDays: 30,
		VisionBridgeEnabled: true,
		VisionRoute:         "gpt-4o-vision",
		VisionTargetRoutes:  []string{"deepseek-text", "glm-text"},
		VisionPrompt:        "extract everything",
	}, nil); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	var visionCalls atomic.Int32
	fakeChat := func(callCtx context.Context, authHeader, sessionID string, body []byte) (int, []byte, error) {
		if !pluginsdk.IsInternalVisionBridge(callCtx) {
			t.Errorf("expected internal vision bridge context marker")
		}
		if !strings.HasPrefix(sessionID, "vision-bridge-") {
			t.Errorf("unexpected session id: %q", sessionID)
		}
		if authHeader != "Bearer sk-user-key" {
			t.Errorf("unexpected auth header: %q", authHeader)
		}
		visionCalls.Add(1)
		var req map[string]any
		_ = json.Unmarshal(body, &req)
		if req["model"] != "gpt-4o-vision" {
			t.Errorf("expected vision model gpt-4o-vision, got %v", req["model"])
		}
		return http.StatusOK, []byte(`{"id":"v1","choices":[{"message":{"content":"图片显示一行报错: NullPointerException"}}]}`), nil
	}

	vb := NewVisionBridge(store, fakeChat, nil)
	now := time.Date(2026, 12, 30, 8, 0, 0, 0, time.UTC)
	vb.Now = func() time.Time { return now }

	// 1. OpenAI Chat Completions: image_url 替换为纯文本，并合并为纯字符串 content，兼容严格纯文本上游
	openaiBody := `{"model":"deepseek-text","messages":[{"role":"user","content":[{"type":"text","text":"帮我看看这个报错"},{"type":"image_url","image_url":{"url":"data:image/png;base64,AAAA"}}]}]}`
	hcOpenAI := &pluginsdk.HookContext{
		RequestID: "req-openai-1",
		Envelope: &pluginsdk.ProxyRequestEnvelope{
			ClientProtocol: pluginsdk.ProtocolOpenAI,
			Model:          "deepseek-text",
			RequestPath:    "/v1/chat/completions",
			RawBody:        []byte(openaiBody),
			Headers:        http.Header{"Authorization": {"Bearer sk-user-key"}},
		},
		Values: map[string]any{},
	}
	rewritten, changed, err := vb.RewriteIfNeeded(ctx, hcOpenAI)
	if err != nil || !changed {
		t.Fatalf("openai rewrite failed: changed=%v err=%v", changed, err)
	}
	if visionCalls.Load() != 1 {
		t.Fatalf("expected 1 vision call, got %d", visionCalls.Load())
	}
	var parsedOpenAI map[string]any
	if err := json.Unmarshal(rewritten, &parsedOpenAI); err != nil {
		t.Fatalf("unmarshal rewritten openai: %v", err)
	}
	msgs := parsedOpenAI["messages"].([]any)
	msg0 := msgs[0].(map[string]any)
	contentStr, ok := msg0["content"].(string)
	if !ok || !strings.Contains(contentStr, "帮我看看这个报错") || !strings.Contains(contentStr, "[图片内容识别]") || !strings.Contains(contentStr, "NullPointerException") {
		t.Fatalf("expected collapsed plain-text content with vision description, got %#v", msg0["content"])
	}
	if strings.Contains(string(rewritten), "image_url") {
		t.Fatalf("rewritten body must not contain image_url: %s", string(rewritten))
	}

	// 2. 多轮对话重发同一张图：应命中 30 分钟缓存，不再调用识图模型
	rewritten2, changed2, err2 := vb.RewriteIfNeeded(ctx, hcOpenAI)
	if err2 != nil || !changed2 || len(rewritten2) == 0 {
		t.Fatalf("second turn rewrite failed: changed=%v err=%v", changed2, err2)
	}
	if visionCalls.Load() != 1 {
		t.Fatalf("expected cache hit (still 1 vision call), got %d", visionCalls.Load())
	}

	// 3. Anthropic Messages (x-api-key + base64 image block)
	anthBody := `{"model":"deepseek-text","messages":[{"role":"user","content":[{"type":"text","text":"解释一下图"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"BBBB"}}]}]}`
	hcAnth := &pluginsdk.HookContext{
		RequestID: "req-anth-1",
		Envelope: &pluginsdk.ProxyRequestEnvelope{
			ClientProtocol: pluginsdk.ProtocolAnthropic,
			Model:          "deepseek-text",
			RequestPath:    "/v1/messages",
			RawBody:        []byte(anthBody),
			Headers:        http.Header{"X-Api-Key": {"sk-user-key"}},
		},
		Values: map[string]any{},
	}
	rewrittenAnth, changedAnth, errAnth := vb.RewriteIfNeeded(ctx, hcAnth)
	if errAnth != nil || !changedAnth {
		t.Fatalf("anthropic rewrite failed: changed=%v err=%v", changedAnth, errAnth)
	}
	if visionCalls.Load() != 2 {
		t.Fatalf("expected 2 vision calls total, got %d", visionCalls.Load())
	}
	if strings.Contains(string(rewrittenAnth), `"type":"image"`) || !strings.Contains(string(rewrittenAnth), "[图片内容识别]") {
		t.Fatalf("unexpected rewritten anthropic payload: %s", string(rewrittenAnth))
	}

	// 4. OpenAI Responses API (input[].content[].input_image -> input_text)
	respBody := `{"model":"glm-text","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"看图"},{"type":"input_image","image_url":"https://img.example/c.png"}]}]}`
	hcResp := &pluginsdk.HookContext{
		RequestID: "req-resp-1",
		Envelope: &pluginsdk.ProxyRequestEnvelope{
			ClientProtocol: pluginsdk.ProtocolResponses,
			Model:          "glm-text",
			RequestPath:    "/v1/responses",
			RawBody:        []byte(respBody),
			Headers:        http.Header{"Authorization": {"Bearer sk-user-key"}},
		},
		Values: map[string]any{},
	}
	rewrittenResp, changedResp, errResp := vb.RewriteIfNeeded(ctx, hcResp)
	if errResp != nil || !changedResp {
		t.Fatalf("responses rewrite failed: changed=%v err=%v", changedResp, errResp)
	}
	if strings.Contains(string(rewrittenResp), `"input_image"`) || !strings.Contains(string(rewrittenResp), `"input_text"`) || !strings.Contains(string(rewrittenResp), "[图片内容识别]") {
		t.Fatalf("unexpected rewritten responses payload: %s", string(rewrittenResp))
	}

	// 5. 未配置为目标的模型（如本身支持多模态的 gpt-4o）直接跳过，不触发识图
	hcMulti := &pluginsdk.HookContext{
		RequestID: "req-multi-1",
		Envelope: &pluginsdk.ProxyRequestEnvelope{
			ClientProtocol: pluginsdk.ProtocolOpenAI,
			Model:          "gpt-4o",
			RequestPath:    "/v1/chat/completions",
			RawBody:        []byte(openaiBody),
			Headers:        http.Header{"Authorization": {"Bearer sk-user-key"}},
		},
		Values: map[string]any{},
	}
	if _, ch, err := vb.RewriteIfNeeded(ctx, hcMulti); err != nil || ch {
		t.Fatalf("multimodal model not in target list must be skipped: ch=%v err=%v", ch, err)
	}

	// 6. 内部递归调用上下文标记必须跳过，防止死循环
	if _, ch, err := vb.RewriteIfNeeded(pluginsdk.WithInternalVisionBridge(ctx), hcOpenAI); err != nil || ch {
		t.Fatalf("internal vision bridge call must bypass: ch=%v err=%v", ch, err)
	}
}

func TestVisionBridgeValidationRejectsSelfLoopAndMissingRoute(t *testing.T) {
	opts := defaultOptions()
	opts.VisionBridgeEnabled = true
	if err := ValidateOptions(&opts); err == nil {
		t.Fatal("expected error when visionBridgeEnabled=true without visionRoute")
	}
	opts.VisionRoute = "gpt-4o"
	opts.VisionTargetRoutes = []string{"GPT-4O"}
	if err := ValidateOptions(&opts); err == nil {
		t.Fatal("expected error when visionRoute is also in visionTargetRoutes")
	}
	opts.VisionTargetRoutes = []string{"deepseek-v3", "DeepSeek-V3"}
	opts = normalizeSlices(opts)
	if len(opts.VisionTargetRoutes) != 1 || opts.VisionTargetRoutes[0] != "deepseek-v3" {
		t.Fatalf("expected deduplicated visionTargetRoutes, got %+v", opts.VisionTargetRoutes)
	}
	if err := ValidateOptions(&opts); err != nil {
		t.Fatalf("expected valid vision bridge config, got %v", err)
	}
}

func TestVisionBridgeWithBudgetGateDoesNotDeadlock(t *testing.T) {
	ctx := context.Background()
	store := NewSettingsStore("", nil)
	keyID := "22222222-2222-2222-2222-222222222222"
	if _, err := store.Save(ctx, GatewayEnhancementOptions{
		KeepAliveSeconds:     15,
		MetricsRetentionDays: 30,
		Budgets:              []GatewayKeyBudget{{KeyID: keyID, Period: "day", TokenLimit: 1000}},
		VisionBridgeEnabled:  true,
		VisionRoute:          "gpt-4o-vision",
		VisionTargetRoutes:   []string{"deepseek-text"},
	}, nil); err != nil {
		t.Fatalf("save settings: %v", err)
	}

	var hook *LifecycleHook
	gate := NewBudgetGate()
	vb := NewVisionBridge(store, func(callCtx context.Context, authHeader, sessionID string, body []byte) (int, []byte, error) {
		// 模拟进程内 LocalChat 重入同一个 LifecycleHook.OnRequestReceived（同 AccessKeyId）
		innerHC := &pluginsdk.HookContext{
			RequestID: "req-vision-inner",
			Envelope: &pluginsdk.ProxyRequestEnvelope{
				ClientProtocol: pluginsdk.ProtocolOpenAI,
				Model:          "gpt-4o-vision",
				RequestPath:    "/v1/chat/completions",
				RawBody:        body,
			},
			AccessKey: &pluginsdk.AccessKeyInfo{ID: keyID},
			Values:    map[string]any{},
		}
		if dec, gwErr := hook.OnRequestReceived(callCtx, innerHC); dec != pluginsdk.DecisionContinue || gwErr != nil {
			t.Errorf("inner vision call should not be blocked: dec=%v err=%v", dec, gwErr)
		}
		hook.OnRequestFinished(callCtx, innerHC, &pluginsdk.RequestOutcome{Success: true, StatusCode: 200})
		return http.StatusOK, []byte(`{"choices":[{"message":{"content":"budget-safe vision text"}}]}`), nil
	}, nil)

	hook = &LifecycleHook{Settings: store, Gate: gate, Bridge: vb}
	outerHC := &pluginsdk.HookContext{
		RequestID: "req-outer",
		Envelope: &pluginsdk.ProxyRequestEnvelope{
			ClientProtocol: pluginsdk.ProtocolOpenAI,
			Model:          "deepseek-text",
			RequestPath:    "/v1/chat/completions",
			RawBody:        []byte(`{"model":"deepseek-text","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,CCCC"}}]}]}`),
			Headers:        http.Header{"Authorization": {"Bearer sk-budget-key"}},
		},
		AccessKey: &pluginsdk.AccessKeyInfo{ID: keyID},
		Values:    map[string]any{},
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		dec, gwErr := hook.OnRequestReceived(ctx, outerHC)
		if dec != pluginsdk.DecisionContinue || gwErr != nil {
			t.Errorf("outer call failed: dec=%v err=%v", dec, gwErr)
		}
		hook.OnRequestFinished(ctx, outerHC, &pluginsdk.RequestOutcome{Success: true, StatusCode: 200})
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("deadlock detected when VisionBridge re-entered BudgetGate")
	}
	if !strings.Contains(string(outerHC.Envelope.RawBody), "budget-safe vision text") {
		t.Fatalf("expected rewritten body in envelope, got %s", string(outerHC.Envelope.RawBody))
	}
	if gate.InFlight() != 0 {
		t.Fatalf("expected inFlight=0, got %d", gate.InFlight())
	}
}
