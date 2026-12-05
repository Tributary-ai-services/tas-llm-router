package routing

import (
	"context"
	"testing"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
)

// Plan #23 R5: provider names from route rules (pins, chain tiers, weights)
// are matched against the router's configured, lower-case names, so a rule
// written as "Mistral" reaches the provider named "mistral".

func TestPinIsNormalised(t *testing.T) {
	ctx := WithPinnedProvider(context.Background(), "  Mistral ")
	if got := PinnedProviderFrom(ctx); got != "mistral" {
		t.Fatalf("pin = %q, want mistral", got)
	}
}

func TestChainTiersAreNormalisedWithoutMutatingTheRule(t *testing.T) {
	f := &resilience.Fallback{Chain: []resilience.ChainEntry{{Provider: "Mistral", Model: "m"}}}
	c := NewChain(f, nil)
	if got := c.fallback.Chain[0].Provider; got != "mistral" {
		t.Fatalf("tier provider = %q", got)
	}
	if f.Chain[0].Provider != "Mistral" {
		t.Fatal("the caller's fallback must not be mutated")
	}
}

func TestSelectionWeightsAreNormalised(t *testing.T) {
	sel := resilience.Selection{Strategy: resilience.StrategyWeighted, Weights: map[string]int{"Mistral": 3, "openai": 1}}
	ctx := WithSelection(context.Background(), sel, resilience.Switching{}, nil, "k")
	got, _ := SelectionFrom(ctx)
	if got.Selection.Weights["mistral"] != 3 || got.Selection.Weights["openai"] != 1 {
		t.Fatalf("weights = %v", got.Selection.Weights)
	}
	if _, ok := sel.Weights["Mistral"]; !ok {
		t.Fatal("the caller's selection must not be mutated")
	}
}
