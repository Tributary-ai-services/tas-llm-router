package routing

import (
	"context"
	"errors"
	"net/http"
	"testing"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/affinity"
)

// Normal selection only considers providers that serve the requested model,
// in every strategy. "cheap" does not serve "shared-model" and is the cheapest
// and first in every order, so a strategy that ignored the model would pick it.

// pricedStub is a stubProvider with a fixed cost estimate.
type pricedStub struct {
	stubProvider
	cost float64
}

func (p *pricedStub) EstimateCost(*types.ChatRequest) (*types.CostEstimate, error) {
	return &types.CostEstimate{TotalCost: p.cost}, nil
}

func servesRouter(t *testing.T) *Router {
	t.Helper()
	lg := logrus.New()
	lg.SetLevel(logrus.FatalLevel)
	r := NewRouter(lg)
	r.RegisterProvider("cheap", &pricedStub{stubProvider: stubProvider{name: "cheap", models: []types.ModelInfo{{Name: "qwen"}}}, cost: 0})
	r.RegisterProvider("alpha", &pricedStub{stubProvider: stubProvider{name: "alpha", models: []types.ModelInfo{{Name: "shared-model"}, {Name: "gpt-4o-mini"}}}, cost: 2})
	r.RegisterProvider("beta", &pricedStub{stubProvider: stubProvider{name: "beta", models: []types.ModelInfo{{Name: "shared-model"}, {Name: "claude-haiku-4-5", ProviderModelID: "claude-haiku-4-5-20251001"}}}, cost: 1})
	r.updateHealthStatus(context.Background())
	return r
}

func TestEveryStrategy_NeverPicksAProviderThatDoesNotServeTheModel(t *testing.T) {
	strategies := []RoutingStrategy{RoutingStrategyCostOptimized, RoutingStrategyPerformance, RoutingStrategyRoundRobin}
	for _, st := range strategies {
		t.Run(string(st), func(t *testing.T) {
			r := servesRouter(t)
			for i := 0; i < 12; i++ { // round-robin cycles; map order is random
				dec, _, err := r.routeByStrategy(context.Background(), &types.ChatRequest{Model: "shared-model"}, st)
				if err != nil {
					t.Fatal(err)
				}
				if dec.SelectedProvider == "cheap" {
					t.Fatalf("%s picked cheap, which does not serve shared-model", st)
				}
				if !reasoningMentions(dec.Reasoning, "not considered (do not serve shared-model): cheap") {
					t.Fatalf("reasoning = %v", dec.Reasoning)
				}
			}
		})
	}
	// Cost still optimises WITHIN the serving set.
	r := servesRouter(t)
	dec, _, _ := r.routeByStrategy(context.Background(), &types.ChatRequest{Model: "shared-model"}, RoutingStrategyCostOptimized)
	if dec.SelectedProvider != "beta" {
		t.Errorf("cheapest serving provider is beta, got %s", dec.SelectedProvider)
	}
}

func TestWeightedSelection_ArmNotServingTheModelIsIneligible(t *testing.T) {
	r := servesRouter(t)
	sel := resilience.Selection{Strategy: resilience.StrategyWeighted, Weights: map[string]int{"cheap": 1000, "alpha": 1}}
	for i, key := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		ctx := WithSelection(context.Background(), sel, resilience.Switching{}, nil, key)
		dec, _, err := r.routeByStrategy(ctx, &types.ChatRequest{Model: "shared-model"}, RoutingStrategyCostOptimized)
		if err != nil {
			t.Fatal(err)
		}
		if dec.SelectedProvider == "cheap" {
			t.Fatalf("run %d: weighted selection picked cheap, which does not serve shared-model", i)
		}
	}
}

func TestExpectedCostSelection_OnlyPricesServingProviders(t *testing.T) {
	r := servesRouter(t)
	sel := resilience.Selection{Strategy: resilience.StrategyExpectedCost}
	ctx := WithSelection(context.Background(), sel, resilience.Switching{}, nil, "k")
	dec, _, err := r.routeByStrategy(ctx, &types.ChatRequest{Model: "shared-model"}, RoutingStrategyCostOptimized)
	if err != nil {
		t.Fatal(err)
	}
	if dec.SelectedProvider == "cheap" {
		t.Fatal("expected_cost picked cheap, which does not serve shared-model")
	}
}

func TestAffinity_StillRefusesAProviderNotServingTheModel(t *testing.T) {
	r := servesRouter(t)
	ctx := WithAffinity(context.Background(), affinity.Decision{Held: true, Target: affinity.Target{Provider: "cheap"}})
	dec := &RoutingDecision{SelectedProvider: "alpha"}
	got, _ := r.applyAffinity(ctx, "shared-model", dec, r.providers["alpha"])
	if got.SelectedProvider != "alpha" {
		t.Fatalf("affinity moved shared-model to %s", got.SelectedProvider)
	}
}

// A model served by exactly one provider goes to it (the specific strategy),
// including its dated snapshots and its ProviderModelID.
func TestSnapshotsAndProviderIDsResolveToTheListingProvider(t *testing.T) {
	r := servesRouter(t)
	cases := map[string]string{
		"gpt-4o-mini":               "alpha",
		"gpt-4o-mini-2024-07-18":    "alpha", // dated snapshot, YYYY-MM-DD
		"claude-haiku-4-5":          "beta",
		"claude-haiku-4-5-20251001": "beta", // the listed ProviderModelID
		"claude-haiku-4-5-20260101": "beta", // dated snapshot, YYYYMMDD
		"qwen":                      "cheap",
	}
	for model, want := range cases {
		req := &types.ChatRequest{Model: model}
		st := r.determineStrategy(req)
		dec, _, err := r.routeByStrategy(context.Background(), req, st)
		if err != nil {
			t.Fatalf("%s: %v", model, err)
		}
		if dec.SelectedProvider != want {
			t.Errorf("%s → %s, want %s (strategy %s)", model, dec.SelectedProvider, want, st)
		}
	}
}

func TestModelMatching_IsNotLoose(t *testing.T) {
	m := types.ModelInfo{Name: "gpt-4o-mini"}
	for _, model := range []string{"gpt-4o", "gpt-4o-mini-latest", "gpt-4o-mini-2024-07", "gpt-4o-mini-extra", "GPT-4O-MINI", "gpt-4o-mini20240718", ""} {
		if modelMatches(m, model) {
			t.Errorf("%q must not match gpt-4o-mini", model)
		}
	}
	if modelMatches(types.ModelInfo{Name: "gpt-4o-mini-2024-07-18"}, "gpt-4o-mini") {
		t.Error("an undated id must not match a dated listing")
	}
}

func TestNoProviderServesTheModel_Is404(t *testing.T) {
	for _, st := range []RoutingStrategy{RoutingStrategyCostOptimized, RoutingStrategyPerformance, RoutingStrategyRoundRobin} {
		r := servesRouter(t)
		_, _, err := r.routeByStrategy(context.Background(), &types.ChatRequest{Model: "nobody-serves-this"}, st)
		var mn *ModelNotServedError
		if !errors.As(err, &mn) || mn.HTTPStatus() != http.StatusNotFound {
			t.Fatalf("%s: err = %v, want a 404 ModelNotServedError", st, err)
		}
		if mn.Error() != "model nobody-serves-this is not served by any configured provider" {
			t.Errorf("message = %q", mn.Error())
		}
	}
}

func TestServingProvidersAllUnavailable_Is503(t *testing.T) {
	lg := logrus.New()
	lg.SetLevel(logrus.FatalLevel)
	r := NewRouter(lg)
	r.RegisterProvider("cheap", &stubProvider{name: "cheap", models: []types.ModelInfo{{Name: "qwen"}}})
	r.RegisterProvider("alpha", &stubProvider{name: "alpha", models: []types.ModelInfo{{Name: "shared-model"}}, healthErr: errors.New("down")})
	r.RegisterProvider("beta", &stubProvider{name: "beta", models: []types.ModelInfo{{Name: "shared-model"}}, healthErr: errors.New("down")})
	r.updateHealthStatus(context.Background())
	_, _, err := r.routeByStrategy(context.Background(), &types.ChatRequest{Model: "shared-model"}, RoutingStrategyCostOptimized)
	var mn *ModelNotServedError
	if !errors.As(err, &mn) || mn.HTTPStatus() != http.StatusServiceUnavailable {
		t.Fatalf("err = %v, want a 503 ModelNotServedError", err)
	}
	if len(mn.Unavailable) != 2 || mn.Unavailable[0] != "alpha" || mn.Unavailable[1] != "beta" {
		t.Errorf("unavailable = %v", mn.Unavailable)
	}
}

// A pin that does not serve the model and has no chain is not silently
// rerouted to something that does not serve it either: with no serving
// provider the request fails with the stated reason.
func TestPinNotServingTheModel_NoServingProvider_IsAnError(t *testing.T) {
	r := servesRouter(t)
	ctx := WithPinnedProvider(context.Background(), "cheap")
	_, _, err := r.Route(ctx, &types.ChatRequest{Model: "nobody-serves-this"})
	var mn *ModelNotServedError
	if !errors.As(err, &mn) || mn.HTTPStatus() != http.StatusNotFound {
		t.Fatalf("err = %v", err)
	}
	// With a serving provider, the escape is recorded on the decision.
	meta, _, err := r.Route(ctx, &types.ChatRequest{Model: "shared-model"})
	if err != nil {
		t.Fatal(err)
	}
	if meta.Provider == "cheap" || !reasoningMentions(meta.RoutingReason, "pinned provider cheap does not serve model shared-model") {
		t.Fatalf("provider %s reasons %v", meta.Provider, meta.RoutingReason)
	}
}
