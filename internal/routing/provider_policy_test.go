package routing

import (
	"context"
	"errors"
	"testing"

	"github.com/sirupsen/logrus"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// policyRouter has the same open-weights model on a China-hosted endpoint
// (dashscope) and a US one (together), plus our own host and openai.
func policyRouter(t *testing.T, withUS bool) *Router {
	t.Helper()
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)
	r := NewRouter(logger)
	qwen := []types.ModelInfo{{Name: "qwen-plus"}}
	r.RegisterProvider("dashscope", &stubProvider{name: "dashscope", models: qwen})
	r.SetHosting("dashscope", resilience.Hosting{Region: "cn-beijing", Jurisdiction: "CN"})
	if withUS {
		r.RegisterProvider("together", &stubProvider{name: "together", models: qwen})
		r.SetHosting("together", resilience.Hosting{Region: "us-east-1", Jurisdiction: "US"})
	}
	r.RegisterProvider("openai", &stubProvider{name: "openai", models: []types.ModelInfo{{Name: "gpt-4o-mini"}}})
	r.SetHosting("openai", resilience.Hosting{Jurisdiction: "US"})
	r.updateHealthStatus(context.Background())
	return r
}

// The plan's done-when (router half): a rule sending zh-Hans to a
// China-hosted endpoint is refused, while the same model on a US provider is
// allowed — with no bundle policy at all, because default-deny is the
// gateway's rule.
func TestChinaHostedPinRefusedSameModelOnUSAllowed(t *testing.T) {
	r := policyRouter(t, true)
	req := &types.ChatRequest{Model: "qwen-plus"}

	dec, _, err := r.routeWithPin(WithPinnedProvider(context.Background(), "dashscope"), req, RoutingStrategyCostOptimized)
	if err != nil {
		t.Fatal(err)
	}
	if dec.SelectedProvider != "together" {
		t.Fatalf("selected %q; the China-hosted pin must be refused and the US host used", dec.SelectedProvider)
	}
	if !reasoningMentions(dec.Reasoning, "jurisdiction CN") {
		t.Fatalf("reasoning %v does not say why the pin was refused", dec.Reasoning)
	}

	dec, _, err = r.routeWithPin(WithPinnedProvider(context.Background(), "together"), req, RoutingStrategyCostOptimized)
	if err != nil || dec.SelectedProvider != "together" {
		t.Fatalf("US-hosted pin: dec=%+v err=%v, want honoured", dec, err)
	}
}

// With nowhere permitted to go, the request fails as provider_not_allowed
// rather than reaching the denied endpoint.
func TestNothingPermittedFailsProviderNotAllowed(t *testing.T) {
	r := policyRouter(t, false)
	_, _, err := r.routeWithPin(WithPinnedProvider(context.Background(), "dashscope"),
		&types.ChatRequest{Model: "qwen-plus"}, RoutingStrategyCostOptimized)
	if !errors.Is(err, ErrProviderNotAllowed) {
		t.Fatalf("err = %v, want ErrProviderNotAllowed", err)
	}
}

// Strategy alone (no pin, no chain) must not pick the China-hosted endpoint.
func TestStrategyNeverPicksDefaultDenied(t *testing.T) {
	r := policyRouter(t, false)
	_, _, err := r.routeWithPin(context.Background(), &types.ChatRequest{Model: "qwen-plus"}, RoutingStrategyCostOptimized)
	if !errors.Is(err, ErrProviderNotAllowed) {
		t.Fatalf("err = %v, want ErrProviderNotAllowed", err)
	}
}

// An explicit allow entry naming the jurisdiction opens it; a model-only
// entry does not.
func TestBundleAllowanceMustNameTheJurisdiction(t *testing.T) {
	r := policyRouter(t, true)
	req := &types.ChatRequest{Model: "qwen-plus"}
	pin := func(p *resilience.ProviderPolicy) string {
		ctx := WithChain(WithPinnedProvider(context.Background(), "dashscope"), (*Chain)(nil).WithProviders(p))
		dec, _, err := r.routeWithPin(ctx, req, RoutingStrategyCostOptimized)
		if err != nil {
			t.Fatal(err)
		}
		return dec.SelectedProvider
	}
	if got := pin(&resilience.ProviderPolicy{Allow: []resilience.ProviderEntry{{Model: "qwen*"}}}); got == "dashscope" {
		t.Fatal("a model-only allow entry opened a China-hosted endpoint")
	}
	if got := pin(&resilience.ProviderPolicy{Allow: []resilience.ProviderEntry{{Vendor: "dashscope", Jurisdiction: "CN", Model: "qwen*"}}}); got != "dashscope" {
		t.Fatalf("explicit CN allowance: selected %q, want dashscope", got)
	}
}

// A fallback tier to a refused endpoint is skipped like a constraint-denied one.
func TestRefusedTierIsSkipped(t *testing.T) {
	r := policyRouter(t, true)
	c := NewChain(fb(
		resilience.ChainEntry{Provider: "dashscope", Model: "qwen-plus"},
		resilience.ChainEntry{Provider: "together", Model: "qwen-plus"},
	), nil)
	_, tier, ok := r.Tier(c, 1)
	if !ok || tier.Provider != "together" {
		t.Fatalf("tier = %+v ok=%v, want dashscope skipped for together", tier, ok)
	}
}

// A bundle's allowlist refuses what it does not list, with a deny winning.
func TestBundleAllowlistAndDeny(t *testing.T) {
	r := policyRouter(t, true)
	c := (*Chain)(nil).WithProviders(&resilience.ProviderPolicy{
		Allow: []resilience.ProviderEntry{{Jurisdiction: "US"}},
		Deny:  []resilience.ProviderEntry{{Vendor: "openai"}},
	})
	if ok, _ := r.allowedBy(c, "together", "qwen-plus"); !ok {
		t.Fatal("together is US and allowed")
	}
	if ok, why := r.allowedBy(c, "openai", "gpt-4o-mini"); ok {
		t.Fatal("deny must win over the US allowance")
	} else if why == "" {
		t.Fatal("a refusal must carry its reason")
	}
	if ok, _ := r.allowedBy(c, "unknownhost", "m"); ok {
		t.Fatal("undeclared hosting is not on a jurisdiction allowlist")
	}
}

// WithChain must keep a chain that carries only a provider policy.
func TestWithChainKeepsProviderOnlyChain(t *testing.T) {
	c := (*Chain)(nil).WithProviders(&resilience.ProviderPolicy{Deny: []resilience.ProviderEntry{{Vendor: "x"}}})
	if ChainFrom(WithChain(context.Background(), c)) == nil {
		t.Fatal("a provider-only chain was dropped")
	}
}
