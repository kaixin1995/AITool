package a2r

import (
	"encoding/json"
	"testing"
)

func TestResponsesToAnthropicEffortNormalizationAndNone(t *testing.T) {
	// 1. reasoning.effort="none" must NOT enable thinking or emit output_config.
	noneReq := `{"model":"claude","input":"hi","temperature":0.5,"reasoning":{"effort":"none"}}`
	noneOut, err := ResponsesToAnthropic([]byte(noneReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var mNone map[string]any
	if err := json.Unmarshal(noneOut, &mNone); err != nil {
		t.Fatal(err)
	}
	if _, has := mNone["thinking"]; has {
		t.Fatalf("effort=none must not inject thinking: %s", noneOut)
	}
	if _, has := mNone["output_config"]; has {
		t.Fatalf("effort=none must not inject output_config: %s", noneOut)
	}

	// 2. reasoning.effort="xhigh" maps to output_config.effort="max", enables thinking, and strips temperature/top_p.
	xhighReq := `{"model":"claude","input":"deep","max_output_tokens":16384,"temperature":0.7,"top_p":0.9,"reasoning":{"effort":"xhigh"}}`
	xhighOut, err := ResponsesToAnthropic([]byte(xhighReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var mX map[string]any
	if err := json.Unmarshal(xhighOut, &mX); err != nil {
		t.Fatal(err)
	}
	oc, _ := mX["output_config"].(map[string]any)
	if oc == nil || oc["effort"] != "max" {
		t.Fatalf("expected output_config.effort=max, got %+v", mX["output_config"])
	}
	if _, has := mX["temperature"]; has {
		t.Fatalf("expected temperature stripped when thinking enabled: %s", xhighOut)
	}
	if _, has := mX["top_p"]; has {
		t.Fatalf("expected top_p stripped when thinking enabled: %s", xhighOut)
	}

	// 3. reasoning.effort="ultra" maps to output_config.effort="max" and budget_tokens=16384 (never raw "ultra").
	ultraReq := `{"model":"claude","input":"deepest","max_output_tokens":32768,"reasoning":{"effort":"ultra"}}`
	ultraOut, err := ResponsesToAnthropic([]byte(ultraReq), "claude", false)
	if err != nil {
		t.Fatal(err)
	}
	var mU map[string]any
	if err := json.Unmarshal(ultraOut, &mU); err != nil {
		t.Fatal(err)
	}
	ocU, _ := mU["output_config"].(map[string]any)
	thU, _ := mU["thinking"].(map[string]any)
	if ocU == nil || ocU["effort"] != "max" {
		t.Fatalf("expected ultra mapped to output_config.effort=max, got %+v", mU["output_config"])
	}
	if thU == nil || int(thU["budget_tokens"].(float64)) != 16384 {
		t.Fatalf("expected ultra mapped to budget_tokens=16384, got %+v", mU["thinking"])
	}
}
