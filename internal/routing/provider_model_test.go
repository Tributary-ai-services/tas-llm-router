package routing

import (
	"context"
	"testing"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/affinity"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
)

// AIQG-149: every path that changes the provider must change the model with it,
// or must only move the request to a provider that serves the model it carries.

func servesModelRouter(t *testing.T) *Router {
	t.Helper()
	lg := logrus.New()
	lg.SetLevel(logrus.FatalLevel)
	r := NewRouter(lg)
	r.RegisterProvider("openai", &stubProvider{name: "openai", models: []types.ModelInfo{{Name: "gpt-4o-mini"}}})
	r.RegisterProvider("anthropic", &stubProvider{name: "anthropic", models: []types.ModelInfo{{Name: "claude-haiku"}}})
	r.RegisterProvider("azure", &stubProvider{name: "azure", models: []types.ModelInfo{{Name: "gpt-4o-mini"}}})
	r.updateHealthStatus(context.Background())
	r.SetBreaker(breaker.New(breaker.NewMemoryStore(), breaker.Config{ConsecutiveErrors: 1}))
	r.SetBreakerDefaultEnabled(true)
	return r
}

// The breaker's reselection keeps the model, so it must pick a provider that
// serves it — never one that would 404.
func TestReselect_OnlyToAProviderServingTheModel(t *testing.T) {
	r := servesModelRouter(t)
	ctx := context.Background()
	req := &types.ChatRequest{Model: "gpt-4o-mini"}
	r.breaker.Record(ctx, breaker.Target("openai", req.Model), breaker.ServerError)

	for i := 0; i < 20; i++ { // provider map order is random; anthropic must never win
		dec := &RoutingDecision{SelectedProvider: "openai"}
		got, _ := r.admitOrReselect(ctx, req, dec, r.providers["openai"], RoutingStrategySpecific)
		if got.SelectedProvider != "azure" {
			t.Fatalf("reselected %q; only azure serves %s", got.SelectedProvider, req.Model)
		}
		if got.IntendedProvider != "openai" {
			t.Fatalf("IntendedProvider = %q, want openai", got.IntendedProvider)
		}
	}
}

// Constraints that deny the strategy's choice must not swap in a provider that
// cannot serve the model.
func TestConstrainedStrategy_ReplacementServesTheModel(t *testing.T) {
	r := servesModelRouter(t)
	chain := NewChain(nil, &resilience.Constraints{DenyVendors: []string{"openai"}})
	ctx := WithChain(context.Background(), chain)
	req := &types.ChatRequest{Model: "gpt-4o-mini"}
	for i := 0; i < 20; i++ {
		dec, _, err := r.constrainedStrategy(ctx, req, RoutingStrategySpecific, chain)
		if err != nil {
			t.Fatal(err)
		}
		if dec.SelectedProvider == "anthropic" {
			t.Fatalf("constraints swapped in anthropic, which does not serve %s", req.Model)
		}
		// Empty when the strategy chose azure itself; openai when it chose the
		// denied vendor and was redirected.
		if ip := dec.IntendedProvider; ip != "" && ip != "openai" {
			t.Fatalf("IntendedProvider = %q", dec.IntendedProvider)
		}
	}
}

// An escaped pin selects the tier's provider AND model, and the position.
func TestEscapePin_CarriesTheTiersModelAndPosition(t *testing.T) {
	r := servesModelRouter(t)
	chain := NewChain(&resilience.Fallback{Chain: []resilience.ChainEntry{
		{Provider: "nope", Model: "x"}, // unconfigured: skipped
		{Provider: "anthropic", Model: "claude-haiku"},
	}}, nil)
	ctx := WithPinnedProvider(WithChain(context.Background(), chain), "openai")
	req := &types.ChatRequest{Model: "gpt-4o-mini"}
	dec, _, err := r.escapePin(ctx, req, RoutingStrategySpecific, chain, "pinned provider openai unhealthy")
	if err != nil {
		t.Fatal(err)
	}
	if dec.SelectedProvider != "anthropic" || dec.SelectedModel != "claude-haiku" || dec.ChainPosition != 2 || dec.IntendedProvider != "openai" {
		t.Fatalf("decision = %+v", dec)
	}
	if !reasoningMentions(dec.Reasoning, "entered fallback chain at tier 2 (anthropic/claude-haiku)") {
		t.Errorf("reasoning = %v", dec.Reasoning)
	}
}

// Affinity keeps the model, so it is not honoured toward a provider that does
// not serve it.
func TestAffinity_NotHonouredTowardAProviderNotServingTheModel(t *testing.T) {
	r := servesModelRouter(t)
	ctx := WithAffinity(context.Background(), affinity.Decision{Held: true, Target: affinity.Target{Provider: "anthropic"}})
	dec := &RoutingDecision{SelectedProvider: "openai"}
	got, _ := r.applyAffinity(ctx, "gpt-4o-mini", dec, r.providers["openai"])
	if got.SelectedProvider != "openai" {
		t.Fatalf("affinity moved gpt-4o-mini to %q", got.SelectedProvider)
	}
	if !reasoningMentions(got.Reasoning, "does not serve gpt-4o-mini") {
		t.Errorf("reasoning = %v", got.Reasoning)
	}
}
