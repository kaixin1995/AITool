package gemini

import (
	"encoding/json"
	"testing"
)

func TestOpenAIToGeminiNestedReasoningAndNone(t *testing.T) {
	// 1. Nested reasoning.effort="high" sets thinkingBudget=16000 (or thinkingLevel=high on gemini-3/4).
	highReq := `{"model":"gemini-2.5-pro","reasoning":{"effort":"high"},"messages":[{"role":"user","content":"solve"}]}`
	highOut, err := BuildGeminiInnerFromOpenAI([]byte(highReq), "gemini-2.5-pro")
	if err != nil {
		t.Fatal(err)
	}
	var mHigh map[string]any
	if err := json.Unmarshal(highOut, &mHigh); err != nil {
		t.Fatal(err)
	}
	gcHigh, _ := mHigh["generationConfig"].(map[string]any)
	tcHigh, _ := gcHigh["thinkingConfig"].(map[string]any)
	if tcHigh == nil || int(tcHigh["thinkingBudget"].(float64)) != 16000 || tcHigh["includeThoughts"] != true {
		t.Fatalf("expected thinkingBudget=16000 from nested reasoning.effort, got %+v", tcHigh)
	}

	// 2. reasoning_effort="none" disables thinking (thinkingBudget=0, includeThoughts=false), NOT 32768!
	noneReq := `{"model":"gemini-2.5-flash","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`
	noneOut, err := BuildGeminiInnerFromOpenAI([]byte(noneReq), "gemini-2.5-flash")
	if err != nil {
		t.Fatal(err)
	}
	var mNone map[string]any
	if err := json.Unmarshal(noneOut, &mNone); err != nil {
		t.Fatal(err)
	}
	gcNone, _ := mNone["generationConfig"].(map[string]any)
	tcNone, _ := gcNone["thinkingConfig"].(map[string]any)
	if tcNone == nil || int(tcNone["thinkingBudget"].(float64)) != 0 || tcNone["includeThoughts"] != false {
		t.Fatalf("expected thinking disabled for reasoning_effort=none, got %+v", tcNone)
	}
}
