package core

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestPutSettings_DefaultAiReasoningEffort(t *testing.T) {
	p, _ := newModelsFixture(t)

	// 1. 设置合法思考等级（含大小写归一化）
	rec := call(t, p.putSettings, http.MethodPut, `{"defaultAiReasoningEffort":"HIGH"}`)
	if rec.status != http.StatusOK {
		t.Fatalf("期望 200，得到 %d: %s", rec.status, rec.body)
	}
	getRec := call(t, p.getSettings, http.MethodGet, "")
	if getRec.status != http.StatusOK {
		t.Fatalf("GET settings 失败: %d %s", getRec.status, getRec.body)
	}
	var got struct {
		Data struct {
			DefaultAiReasoningEffort *string `json:"defaultAiReasoningEffort"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(getRec.body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data.DefaultAiReasoningEffort == nil || *got.Data.DefaultAiReasoningEffort != "high" {
		t.Fatalf("期望保存并归一为 high，实际 %v", got.Data.DefaultAiReasoningEffort)
	}

	// 2. 不传该字段时保持原值不被冲掉
	recKeep := call(t, p.putSettings, http.MethodPut, `{"proxyRetryCount":2}`)
	if recKeep.status != http.StatusOK {
		t.Fatalf("局部更新失败: %d %s", recKeep.status, recKeep.body)
	}
	getRec2 := call(t, p.getSettings, http.MethodGet, "")
	got.Data.DefaultAiReasoningEffort = nil
	if err := json.Unmarshal([]byte(getRec2.body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data.DefaultAiReasoningEffort == nil || *got.Data.DefaultAiReasoningEffort != "high" {
		t.Fatalf("未传字段应保留原值 high，实际 %v", got.Data.DefaultAiReasoningEffort)
	}

	// 3. 传空串显式清空（恢复跟随模型/上游默认）
	recClear := call(t, p.putSettings, http.MethodPut, `{"defaultAiReasoningEffort":""}`)
	if recClear.status != http.StatusOK {
		t.Fatalf("清空思考等级失败: %d %s", recClear.status, recClear.body)
	}
	getRec3 := call(t, p.getSettings, http.MethodGet, "")
	if err := json.Unmarshal([]byte(getRec3.body), &got); err != nil {
		t.Fatal(err)
	}
	if got.Data.DefaultAiReasoningEffort != nil {
		t.Fatalf("期望清空为 null，实际 %q", *got.Data.DefaultAiReasoningEffort)
	}

	// 4. 非法值应返回 400
	recInvalid := call(t, p.putSettings, http.MethodPut, `{"defaultAiReasoningEffort":"super-duper"}`)
	if recInvalid.status != http.StatusBadRequest {
		t.Fatalf("非法思考等级期望 400，实际 %d: %s", recInvalid.status, recInvalid.body)
	}
}
