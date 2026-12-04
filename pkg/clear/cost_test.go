package clear

import (
	"math"
	"testing"
)

func intP(v int) *int { return &v }

func TestLookupPricing_Known(t *testing.T) {
	in, out, ok := LookupPricing("openai", "gpt-4o-mini")
	if !ok {
		t.Fatalf("expected gpt-4o-mini to be priced")
	}
	if in != 0.00015 || out != 0.00060 {
		t.Errorf("gpt-4o-mini rates: in=%v out=%v", in, out)
	}
}

// Regression for the empty-CLEAR-chart bug: the Claude 4.x family is
// what TAS actually serves, but the pricing table only knew about the
// 3.x line. Cost dropped to nil on every real request and the
// composite chart never moved.
func TestLookupPricing_Claude4xCovered(t *testing.T) {
	for _, model := range []string{
		"claude-haiku-4-5-20251001",
		"claude-sonnet-4-6",
		"claude-opus-4-6",
	} {
		if _, _, ok := LookupPricing("anthropic", model); !ok {
			t.Errorf("anthropic:%s should be priced (it's in configs/config.yaml)", model)
		}
	}
}

func TestLookupPricing_UnknownReturnsFalse(t *testing.T) {
	for _, c := range []struct{ vendor, model string }{
		{"openai", "gpt-99-imaginary"},
		{"unknown-vendor", "gpt-4o-mini"},
		{"", "gpt-4o-mini"},
		{"openai", ""},
		{"", ""},
	} {
		_, _, ok := LookupPricing(c.vendor, c.model)
		if ok {
			t.Errorf("expected !ok for %q:%q", c.vendor, c.model)
		}
	}
}

func TestDollarCost(t *testing.T) {
	// gpt-4o-mini: input $0.00015/1k, output $0.00060/1k
	// 1000 prompt + 500 completion = $0.00015 + $0.00030 = $0.00045
	cost, ok := DollarCost("openai", "gpt-4o-mini", 1000, 500)
	if !ok {
		t.Fatalf("expected priced")
	}
	want := 0.00045
	if cost < want*0.999 || cost > want*1.001 {
		t.Errorf("DollarCost=%v want=%v", cost, want)
	}

	if _, ok := DollarCost("unknown", "model", 100, 100); ok {
		t.Errorf("unknown model should not price")
	}
}

func TestScoreCost_Curve(t *testing.T) {
	// Boundary checks for the documented curve points using gpt-4o-mini
	// rates ($0.00015 / 1k input). The curve was tightened one decade
	// on 2026-06-06 so realistic LLM costs (~$0.0005) score below 100.
	// cost = prompt_tokens × 0.00015 / 1000.
	//
	//   cost $0.0001  → 100  → need promptTokens ≈ 667
	//   cost $0.001   → 75   → ≈ 6,667
	//   cost $0.01    → 50   → ≈ 66,667
	//   cost $0.10    → 25   → ≈ 666,667
	//   cost $1.00+   → 0    → ≥ 6,666,667
	cases := []struct {
		name   string
		prompt int
		wantLo Score
		wantHi Score
	}{
		{"sub_0001_dollar_clamps_to_100", 100, 100, 100},
		{"around_0001_dollar", 667, 99, 100},
		{"around_001_dollar", 6_667, 74, 76},
		{"around_01_dollar", 66_667, 49, 51},
		{"around_10_cents", 666_667, 24, 26},
		{"around_1_dollar_clamps_to_0", 6_666_667, 0, 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s := scoreCost(Input{
				Vendor:       "openai",
				Model:        "gpt-4o-mini",
				PromptTokens: intP(c.prompt),
				HTTPStatus:   200,
			})
			if s == nil {
				t.Fatalf("score was nil")
			}
			if *s < c.wantLo || *s > c.wantHi {
				t.Errorf("score=%d want in [%d,%d]", *s, c.wantLo, c.wantHi)
			}
		})
	}
}

func TestScoreCost_NilCases(t *testing.T) {
	// HTTPStatus=0 (gateway-blocked) — must skip.
	if s := scoreCost(Input{Vendor: "openai", Model: "gpt-4o-mini", PromptTokens: intP(100), HTTPStatus: 0}); s != nil {
		t.Errorf("HTTPStatus=0 should nil out cost score, got %d", *s)
	}
	// Both token counts nil — must skip.
	if s := scoreCost(Input{Vendor: "openai", Model: "gpt-4o-mini", HTTPStatus: 200}); s != nil {
		t.Errorf("nil token counts should nil out, got %d", *s)
	}
	// Both counts zero — also skip (no usage to score).
	zero := 0
	if s := scoreCost(Input{Vendor: "openai", Model: "gpt-4o-mini", PromptTokens: &zero, CompletionTokens: &zero, HTTPStatus: 200}); s != nil {
		t.Errorf("0+0 tokens should nil out, got %d", *s)
	}
	// Unknown vendor:model — must skip (don't guess).
	if s := scoreCost(Input{Vendor: "openai", Model: "made-up-2026", PromptTokens: intP(1000), HTTPStatus: 200}); s != nil {
		t.Errorf("unknown model should nil out, got %d", *s)
	}
}

func TestPricingVersionPresent(t *testing.T) {
	if PricingVersion == "" {
		t.Fatalf("PricingVersion must not be empty — re-score jobs filter on it")
	}
}

// Compute end-to-end now populates Cost when inputs are present.
func TestCompute_PopulatesCostAndComposite(t *testing.T) {
	s := Compute(Input{
		EndToEndMs:       ptr64(2500), // under rag SLA → Latency=100
		Workflow:         "rag",
		HTTPStatus:       200,
		Vendor:           "openai",
		Model:            "gpt-4o-mini",
		PromptTokens:     intP(1000),
		CompletionTokens: intP(500),
	})
	if s.Latency == nil || *s.Latency != 100 {
		t.Errorf("Latency=%v want=100", s.Latency)
	}
	if s.Cost == nil {
		t.Fatalf("Cost nil despite vendor/model/tokens")
	}
	// 1k+0.5k for gpt-4o-mini = $0.00045. Under the tightened
	// 2026-06-06 curve this maps to Score ≈ 83 (Healthy band but
	// no longer pinned to 100). Old curve placed this at 100.
	if *s.Cost < 75 || *s.Cost > 95 {
		t.Errorf("Cost=%d, expected ~83 (Healthy band but below 100) for $0.00045 request", *s.Cost)
	}
	if s.Composite == nil {
		t.Fatalf("Composite nil")
	}
	// Composite is now (Latency=100 + Cost≈83) / 2 ≈ 91. Healthy
	// but visible signal — the chart will actually move when this
	// dimension shifts.
	if *s.Composite < 85 || *s.Composite > 95 {
		t.Errorf("Composite=%d want ~91 (Healthy band)", *s.Composite)
	}
}

// AIQG-41: the cache-read multiplier is per model, not a constant.
//
// Source: Anthropic's pricing page, read 2026-10-06 — cache hits are 0.1x base
// input, EXCEPT 0.05x on Opus 5.5 and 0.025x on Fable 5.1 / Mythos 5.1. Both
// exception families are in our own table, so the old flat 0.1x overstated
// Opus 5.5 reads by 2x and Fable 5.1 by 4x — on agent traffic, where cache
// reads are most of the input bill.
//
// Asserted against the page's ABSOLUTE published figures rather than against
// the multiplier, so this test fails if either the multiplier or the base rate
// drifts. A test that re-derives the number from the same constant it is
// checking proves only that arithmetic works.
func TestCacheReadPricing_PerModelAgainstPublishedRates(t *testing.T) {
	cases := []struct {
		vendor, model string
		readPerMTok   float64 // what the vendor publishes
	}{
		{"anthropic", "claude-opus-5-5", 0.20},
		{"anthropic", "claude-fable-5-1", 0.25},
		{"anthropic", "claude-haiku-4-5-20251001", 0.10},
		{"anthropic", "claude-sonnet-5-5", 0.20}, // $2/MTok x 0.10
	}
	for _, c := range cases {
		// One million cache-read tokens, nothing else.
		got := CacheAwareCost(c.vendor, c.model, 0, 0, 1_000_000, 0, true)
		if !got.Priced {
			t.Errorf("%s: not priced — the model is missing from the table", c.model)
			continue
		}
		if math.Abs(got.CacheReadUSD-c.readPerMTok) > 1e-9 {
			t.Errorf("%s: cache read for 1M tokens = $%.4f, vendor publishes $%.2f",
				c.model, got.CacheReadUSD, c.readPerMTok)
		}
	}
}

// An unknown model keeps the standard multiplier: a missing row may overstate a
// saving, never invent one.
func TestCacheReadMultiplier_UnknownModelFallsBackToStandard(t *testing.T) {
	if m := CacheReadMultiplierFor("anthropic", "claude-not-in-our-catalog"); m != CacheReadMultiplier {
		t.Errorf("unknown model multiplier = %v, want the standard %v", m, CacheReadMultiplier)
	}
	if m := CacheReadMultiplierFor("anthropic", "claude-opus-5-5"); m != 0.05 {
		t.Errorf("opus-5-5 multiplier = %v, want 0.05", m)
	}
}

// Plan #23 R3: a configured entry's price is authoritative for its own vendor
// name, a 0/0 declaration is a real (free) price, and an undeclared model
// stays unpriced.
func TestRegisterPricing(t *testing.T) {
	ResetConfigPricing()
	t.Cleanup(ResetConfigPricing)

	if _, _, ok := LookupPricing("vllm", "qwen"); ok {
		t.Fatal("undeclared model must be unpriced")
	}
	RegisterPricing("vllm", "qwen", 0, 0)
	if in, out, ok := LookupPricing("vllm", "qwen"); !ok || in != 0 || out != 0 {
		t.Errorf("declared free model = %v/%v/%v, want priced at 0", in, out, ok)
	}
	RegisterPricing("mistral", "large", 0.002, 0.006)
	if c, ok := DollarCost("mistral", "large", 1000, 1000); !ok || c < 0.0079 || c > 0.0081 {
		t.Errorf("DollarCost = %v/%v", c, ok)
	}
	// The built-in table is untouched for the legacy names.
	if _, _, ok := LookupPricing("openai", "gpt-4o"); !ok {
		t.Error("built-in pricing lost")
	}
}
