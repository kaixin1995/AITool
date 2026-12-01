package upstream_reference

import "testing"

func TestRejectDuplicatesAllowsEqualScalarValuesAcrossKeys(t *testing.T) {
	payload := `{"service_tier":"auto","tool_choice":"auto","nested":{"a":"dupval","b":"dupval"},"arr":["x","x"]}`
	if _, err := parseStrict(payload); err != nil {
		t.Fatalf("valid JSON with shared scalar values rejected: %v", err)
	}
	if _, err := parseStrict(`{"service_tier":"auto","service_tier":"default"}`); err == nil {
		t.Fatal("duplicate object key must be rejected")
	}
	if _, err := parseStrict(`{"nested":{"k":1,"k":2}}`); err == nil {
		t.Fatal("nested duplicate object key must be rejected")
	}
}
