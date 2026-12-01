package zhipuquota

import "testing"

func TestParseTokenTiersAndUnitClassification(t *testing.T) {
	raw := `{
		"success": true,
		"data": {
			"level": "GLM Coding Plan Max",
			"limits": [
				{ "type": "TOKENS_LIMIT", "unit": 6, "number": 7, "percentage": 42.5, "nextResetTime": 1779999000000 },
				{ "type": "TOKENS_LIMIT", "unit": 3, "number": 5, "percentage": "12.5", "nextResetTime": 1780000000000 },
				{ "type": "TIME_LIMIT", "percentage": 7.0 }
			]
		}
	}`
	res := Parse(raw)
	if res == nil {
		t.Fatal("expected parse result")
	}
	if res.Level == nil || *res.Level != "GLM Coding Plan Max" {
		t.Fatalf("unexpected level: %+v", res.Level)
	}
	if len(res.Windows) != 3 {
		t.Fatalf("expected 3 windows, got %d", len(res.Windows))
	}
	if res.Windows[0].ID != FiveHourWindowID || res.Windows[0].UsedPercent != 12.5 {
		t.Fatalf("unexpected 5h window: %+v", res.Windows[0])
	}
	if res.Windows[1].ID != WeeklyWindowID || res.Windows[1].UsedPercent != 42.5 {
		t.Fatalf("unexpected weekly window: %+v", res.Windows[1])
	}
	if res.Windows[2].ID != McpMonthWindowID || !res.Windows[2].IsAside || res.Windows[2].UsedPercent != 7.0 {
		t.Fatalf("unexpected mcp window: %+v", res.Windows[2])
	}
}

func TestParseFallbackOrderAndKeyRefusal(t *testing.T) {
	fallbackRaw := `{"success":true,"data":{"limits":[
		{"type":"TOKENS_LIMIT","percentage":30,"nextResetTime":1780000000000},
		{"type":"TOKENS_LIMIT","percentage":5}
	]}}`
	res := Parse(fallbackRaw)
	if res == nil || len(res.Windows) != 2 {
		t.Fatalf("expected 2 fallback windows: %+v", res)
	}
	if res.Windows[0].ID != FiveHourWindowID || res.Windows[0].UsedPercent != 5 {
		t.Fatalf("expected no-reset item in 5h slot, got %+v", res.Windows[0])
	}
	if res.Windows[1].ID != WeeklyWindowID || res.Windows[1].UsedPercent != 30 {
		t.Fatalf("expected timed item in weekly slot, got %+v", res.Windows[1])
	}

	errRaw := `{"success":false,"code":"1002","msg":"API key expired"}`
	errRes := Parse(errRaw)
	if errRes == nil || errRes.Error == nil || *errRes.Error != "API key expired" || !errRes.IsKeyRefusal() {
		t.Fatalf("expected key refusal error, got %+v", errRes)
	}

	if !MatchesBaseURL("https://open.bigmodel.cn/api/paas/v4") || ResolveQuotaBase("https://open.bigmodel.cn/api/paas/v4") != "https://open.bigmodel.cn" {
		t.Fatal("bigmodel host routing mismatch")
	}
	if !MatchesBaseURL("https://api.z.ai/api/anthropic") || ResolveQuotaBase("https://api.z.ai/api/anthropic") != "https://api.z.ai" {
		t.Fatal("z.ai host routing mismatch")
	}
}
