package parity

// G4 收尾：桥接器真实上游冒烟——Anthropic 请求经 A2R 直转桥打真实网关
// /v1/responses，响应经 R2A 转回 Anthropic 格式，验证全链语义自洽。

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"github.com/kaixin1995/AITool/go/plugins/protocols/a2r"
)

func TestRealBridgeA2R(t *testing.T) {
	if os.Getenv("AI_TOOL_REAL_UPSTREAM") != "1" {
		t.Skip("未设置 AI_TOOL_REAL_UPSTREAM")
	}
	base := os.Getenv("AI_TOOL_REAL_BASE")
	key := os.Getenv("AI_TOOL_REAL_KEY")
	model := os.Getenv("AI_TOOL_REAL_MODEL")
	if base == "" || key == "" || model == "" {
		t.Skip("REAL_* 环境变量不全")
	}

	// 1) Anthropic Messages 请求 → Responses 请求（A2R 直转桥）。
	anthropicReq := []byte(`{"model":"ignored","max_tokens":100,"system":"你是一个回声测试器","messages":[{"role":"user","content":[{"type":"text","text":"只回复两个字：好的"}]}]}`)
	responsesReq, err := a2r.AnthropicToResponses(anthropicReq, model, false)
	if err != nil {
		t.Fatalf("A2R 请求转换失败: %v", err)
	}

	// 2) 打真实网关 /v1/responses。
	req, _ := http.NewRequest("POST", base+"/v1/responses", strings.NewReader(string(responsesReq)))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("真实 /v1/responses 请求失败: %v", err)
	}
	defer resp.Body.Close()
	body := readAllString(resp.Body)
	if resp.StatusCode != 200 {
		t.Fatalf("真实 /v1/responses 状态: %d %s", resp.StatusCode, truncated(body, 400))
	}
	var responsesResp map[string]any
	if err := json.Unmarshal([]byte(body), &responsesResp); err != nil {
		t.Fatalf("响应非 JSON: %v\n%s", err, truncated(body, 400))
	}
	if status, _ := responsesResp["status"].(string); status != "completed" && status != "incomplete" {
		t.Fatalf("意外 status: %v", responsesResp["status"])
	}

	// 3) Responses 响应 → Anthropic 响应（R2A 方向）。
	anthropicBody, err := a2r.ConvertResponsesResponseToAnthropic([]byte(body), model, 0, 0, 0, nil)
	if err != nil {
		t.Fatalf("R2A 响应转换失败: %v\n%s", err, truncated(body, 400))
	}
	var anthropicResp struct {
		Type       string `json:"type"`
		Role       string `json:"role"`
		Content    []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
		Usage      struct {
			InputTokens  int64 `json:"input_tokens"`
			OutputTokens int64 `json:"output_tokens"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(anthropicBody, &anthropicResp); err != nil {
		t.Fatalf("Anthropic 响应非 JSON: %v\n%s", err, string(anthropicBody))
	}
	if anthropicResp.Type != "message" || anthropicResp.Role != "assistant" {
		t.Fatalf("Anthropic 响应形态异常: %s", truncated(string(anthropicBody), 300))
	}
	if anthropicResp.StopReason != "end_turn" && anthropicResp.StopReason != "max_tokens" {
		t.Fatalf("意外 stop_reason: %s", anthropicResp.StopReason)
	}
	textFound := false
	for _, block := range anthropicResp.Content {
		if block.Type == "text" && strings.TrimSpace(block.Text) != "" {
			textFound = true
			t.Logf("桥接链路回复: %s", truncated(block.Text, 120))
		}
	}
	if !textFound {
		t.Fatalf("桥接链路无文本内容: %s", truncated(string(anthropicBody), 300))
	}
	if anthropicResp.Usage.InputTokens <= 0 {
		t.Logf("警告：usage input_tokens=%d（上游未回传）", anthropicResp.Usage.InputTokens)
	}
	t.Logf("A2R 真实桥接冒烟 OK: input=%d output=%d stop=%s",
		anthropicResp.Usage.InputTokens, anthropicResp.Usage.OutputTokens, anthropicResp.StopReason)
}
