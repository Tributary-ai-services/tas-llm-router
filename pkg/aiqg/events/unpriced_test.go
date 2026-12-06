package events

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

// Plan #23 R3: a vendor:model with no price is recorded as UNPRICED, not as a
// $0 call, and a priced one serialises exactly as it did before the flag.
func TestBuild_UnpricedFlag(t *testing.T) {
	clear.ResetConfigPricing()
	t.Cleanup(clear.ResetConfigPricing)

	unpriced := buildWithApplicability(t, RoutingView{
		Vendor: "acme", Model: "acme-large", UsageSet: true, PromptTokens: 100, CompletionTokens: 10,
	})
	ta := unpriced.Data.TokenAccounting
	if ta == nil || !ta.Unpriced {
		t.Fatalf("unpriced vendor:model must set unpriced=true: %+v", ta)
	}
	b, _ := json.Marshal(ta)
	if !strings.Contains(string(b), `"unpriced":true`) {
		t.Errorf("wire form lacks unpriced: %s", b)
	}

	clear.RegisterPricing("acme", "acme-large", 0.001, 0.002)
	priced := buildWithApplicability(t, RoutingView{
		Vendor: "acme", Model: "acme-large", UsageSet: true, PromptTokens: 1000, CompletionTokens: 1000,
	})
	ta = priced.Data.TokenAccounting
	if ta.Unpriced || ta.TotalCostUSD < 0.0029 || ta.TotalCostUSD > 0.0031 {
		t.Errorf("configured price not applied: %+v", ta)
	}
	b, _ = json.Marshal(ta)
	if strings.Contains(string(b), "unpriced") {
		t.Errorf("a priced event must not carry the key at all: %s", b)
	}
}

// Plan #23 R6: a self-hosted vendor declared at 0/0 (the in-cluster Ollama is
// the first) is PRICED at $0, which is a different fact from unpriced: the
// event carries total_cost_usd 0, a pricing version, no unpriced key, and the
// CLEAR cost score is the free-call maximum rather than absent.
func TestBuild_DeclaredZeroPriceIsPricedNotUnpriced(t *testing.T) {
	clear.ResetConfigPricing()
	t.Cleanup(clear.ResetConfigPricing)
	clear.RegisterPricing("ollama", "qwen2.5:0.5b", 0, 0)

	ev := buildWithApplicability(t, RoutingView{
		Vendor: "ollama", Model: "qwen2.5:0.5b", UsageSet: true, PromptTokens: 1200, CompletionTokens: 300,
	})
	ta := ev.Data.TokenAccounting
	if ta == nil {
		t.Fatal("no token accounting")
	}
	if ta.Unpriced || ta.TotalCostUSD != 0 || ta.InputCostUSD != 0 || ta.OutputCostUSD != 0 {
		t.Errorf("declared 0/0 must be priced at $0: %+v", ta)
	}
	if ta.ModelPricingVersion == "" {
		t.Errorf("a priced event carries the pricing version: %+v", ta)
	}
	b, _ := json.Marshal(ta)
	if strings.Contains(string(b), "unpriced") || !strings.Contains(string(b), `"total_cost_usd":0`) {
		t.Errorf("wire form: %s", b)
	}
	if ev.Data.CLEAR == nil || ev.Data.CLEAR.Cost == nil || float64(*ev.Data.CLEAR.Cost) != 100 {
		t.Errorf("cost score = %+v, want 100 for a free call", ev.Data.CLEAR)
	}
}
