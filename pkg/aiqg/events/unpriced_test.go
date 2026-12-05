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
