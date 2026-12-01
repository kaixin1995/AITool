package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/kaixin1995/AITool/go/internal/decimal"
)

func buildPriceTestIndex(items ...[2]string) map[string][]PriceSourceEntry {
	index := make(map[string][]PriceSourceEntry)
	for _, it := range items {
		k, p := it[0], it[1]
		index[k] = append(index[k], PriceSourceEntry{
			Key:      k,
			Provider: p,
			Input:    decimal.One,
			Output:   decimal.FromInt(2),
		})
	}
	return index
}

func TestTryMatchPriceSourceContract(t *testing.T) {
	t.Run("exact key matches", func(t *testing.T) {
		idx := buildPriceTestIndex([2]string{"gpt-4o", "openai"})
		e, k, ok := TryMatchPriceSource("gpt-4o", idx)
		if !ok || e.Provider != "openai" || k != "gpt-4o" {
			t.Fatalf("unexpected match: ok=%v key=%q entry=%+v", ok, k, e)
		}
	})

	t.Run("prefixed query matches aggregator suffix key", func(t *testing.T) {
		idx := buildPriceTestIndex([2]string{"azure_ai/gpt-oss-120b", "azure_ai"})
		e, _, ok := TryMatchPriceSource("openai/gpt-oss-120b", idx)
		if !ok || e.Provider != "azure_ai" {
			t.Fatalf("unexpected match: ok=%v entry=%+v", ok, e)
		}
	})

	t.Run("prefixed query prefers same provider on exact key", func(t *testing.T) {
		idx := buildPriceTestIndex([2]string{"openai/gpt-4o", "openai"}, [2]string{"gpt-4o", "azure"})
		e, _, ok := TryMatchPriceSource("openai/gpt-4o", idx)
		if !ok || e.Provider != "openai" {
			t.Fatalf("unexpected match: ok=%v entry=%+v", ok, e)
		}
	})

	t.Run("bare id collision prefers first party provider over resellers", func(t *testing.T) {
		idx := buildPriceTestIndex(
			[2]string{"glm-5.3", "digitalocean"},
			[2]string{"glm-5.3", "vivgrid"},
			[2]string{"glm-5.3", "zai"},
		)
		e, _, ok := TryMatchPriceSource("glm-5.3", idx)
		if !ok || e.Provider != "zai" {
			t.Fatalf("unexpected match: ok=%v entry=%+v", ok, e)
		}
	})

	t.Run("thinking suffix strips to base model", func(t *testing.T) {
		idx := buildPriceTestIndex([2]string{"claude-sonnet-4-6", "anthropic"})
		e, k, ok := TryMatchPriceSource("claude-sonnet-4-6-thinking", idx)
		if !ok || e.Provider != "anthropic" || k != "claude-sonnet-4-6" {
			t.Fatalf("unexpected match: ok=%v key=%q entry=%+v", ok, k, e)
		}
	})

	t.Run("thinking variant with own entry wins over base", func(t *testing.T) {
		idx := buildPriceTestIndex(
			[2]string{"302ai/claude-sonnet-4-6-thinking", "302ai"},
			[2]string{"claude-sonnet-4-6", "anthropic"},
		)
		e, _, ok := TryMatchPriceSource("claude-sonnet-4-6-thinking", idx)
		if !ok || e.Provider != "302ai" {
			t.Fatalf("unexpected match: ok=%v entry=%+v", ok, e)
		}
	})

	t.Run("mini suffix not stripped and unknown false", func(t *testing.T) {
		idx := buildPriceTestIndex([2]string{"gpt-4.1", "openai"})
		if _, _, ok := TryMatchPriceSource("gpt-4.1-mini", idx); ok {
			t.Fatal("gpt-4.1-mini must not strip to gpt-4.1")
		}
		if _, _, ok := TryMatchPriceSource("", idx); ok {
			t.Fatal("empty id must fail")
		}
	})
}

func TestSourceServiceLookupAndUnitScaling(t *testing.T) {
	modelsDev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"anthropic": {
				"models": {
					"claude-sonnet-4-6": {
						"cost": {"input": 3, "output": 15, "cache_read": 0.3, "cache_write": 3.75}
					}
				}
			}
		}`))
	}))
	defer modelsDev.Close()

	litellm := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{
			"gpt-4o": {
				"litellm_provider": "openai",
				"input_cost_per_token": 2.5e-06,
				"output_cost_per_token": "0.00001",
				"cache_read_input_token_cost": 1.25e-06
			}
		}`))
	}))
	defer litellm.Close()

	svc := NewSourceServiceWithURLs(modelsDev.Client(), modelsDev.URL, litellm.URL)
	res := svc.Lookup(context.Background(), []string{"Claude-Sonnet-4-6-thinking", "gpt-4o", "missing-id"})
	if !res.Success || len(res.Sources) != 2 {
		t.Fatalf("lookup failed: %+v", res)
	}
	c, ok := res.Matched["Claude-Sonnet-4-6-thinking"]
	if !ok || !c.Input.EqualTo(decimal.FromInt(3)) || !c.Output.EqualTo(decimal.FromInt(15)) || !c.CacheRead.EqualTo(decimal.MustParse("0.3")) || !c.CacheWrite.EqualTo(decimal.MustParse("3.75")) {
		t.Fatalf("models.dev entry mismatch: %+v", c)
	}
	g, ok := res.Matched["gpt-4o"]
	if !ok || !g.Input.EqualTo(decimal.MustParse("2.5")) || !g.Output.EqualTo(decimal.FromInt(10)) || !g.CacheRead.EqualTo(decimal.MustParse("1.25")) {
		t.Fatalf("LiteLLM scaling mismatch: %+v", g)
	}
	if len(res.Unmatched) != 1 || res.Unmatched[0] != "missing-id" {
		t.Fatalf("unmatched mismatch: %+v", res.Unmatched)
	}

	// Single source down still succeeds with remaining source.
	svcPartial := NewSourceServiceWithURLs(modelsDev.Client(), modelsDev.URL, "http://127.0.0.1:1/bad")
	partial := svcPartial.Lookup(context.Background(), []string{"claude-sonnet-4-6"})
	if !partial.Success || len(partial.Sources) != 1 || partial.Sources[0] != "models.dev" {
		t.Fatalf("single source fallback failed: %+v", partial)
	}
}
