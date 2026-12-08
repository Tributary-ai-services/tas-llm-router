package server

import (
	"testing"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/prometheus/client_golang/prometheus/testutil"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
)

// AIQG-139: a route-rule chain that moved openai/gpt-3.5-turbo to
// openai/gpt-4o-mini left no trace on the events. Same provider, so
// routed_vendor and fallback_from stayed empty (correctly: no vendor switch),
// and both events carried only the served model. These pin what a
// same-provider hop must now record.

// sameProviderRig: "primary" serves two models, "small" (tiny window) and
// "big".
func sameProviderRig(t *testing.T) *rrRig {
	t.Helper()
	rig := newRRRig(t, true)
	rig.primary.models = []types.ModelInfo{
		{Name: "small", MaxContextWindow: 50, MaxOutputTokens: 4000},
		{Name: "big", MaxContextWindow: 100000, MaxOutputTokens: 8000},
	}
	return rig
}

func fallbackCount(from, to, path, outcome string) float64 {
	return testutil.ToFloat64(routermetrics.ProviderFallbackTotal.WithLabelValues(from, to, path, outcome))
}

func TestSameProviderHop_RecordedOnTheEvent(t *testing.T) {
	rig := sameProviderRig(t)
	rig.primary.chatErr = nil
	ctx, rt := ruleCtx(chainTo("primary", "big"), resilience.Limits{})
	middleware.StampRequestedModel(ctx, "small")
	middleware.StampModel(ctx, "small")
	before := fallbackCount("primary", "primary", fallbackPathChain, "served")

	m := md()
	m.AttemptCount = 1
	// longReq overflows "small"'s 50-token window: the pre-flight limit turns
	// it into a context overflow, which the chain advances on — the shape of
	// the live gpt-3.5-turbo → gpt-4o-mini test.
	if _, err := runBuffered(rig.s, ctx, longReq(), rig.primary, m); err != nil {
		t.Fatalf("the big-window tier should have served: %v", err)
	}
	if got := rig.primary.models_; len(got) != 1 || got[0] != "big" {
		t.Fatalf("primary called with %v, want only the tier's model", got)
	}

	snap := rt.Snapshot()
	if snap.Vendor != "primary" || snap.Model != "big" {
		t.Errorf("served = %s/%s, want primary/big", snap.Vendor, snap.Model)
	}
	if snap.RequestedModel != "small" || snap.RequestedVendor != "primary" {
		t.Errorf("requested = %s/%s, want primary/small", snap.RequestedVendor, snap.RequestedModel)
	}
	// A same-provider hop is not a vendor switch: the vendor-switch fields stay
	// empty so B4's feed does not count it.
	if snap.RoutedVendor != "" || len(snap.FallbackFrom) != 0 {
		t.Errorf("same-provider hop recorded as a vendor switch: routed=%q from=%v", snap.RoutedVendor, snap.FallbackFrom)
	}
	want := []events.FallbackHop{{Provider: "primary", Model: "small", Outcome: events.HopSkippedLimit, Class: "context_overflow"}}
	if len(snap.FallbackHops) != 1 || snap.FallbackHops[0] != want[0] {
		t.Errorf("fallback_hops = %+v, want %+v", snap.FallbackHops, want)
	}
	if !m.FallbackUsed || m.AttemptCount != 2 {
		t.Errorf("fallback_used=%v attempt_count=%d", m.FallbackUsed, m.AttemptCount)
	}
	if len(snap.RoutingReason) == 0 {
		t.Error("routing_reason not recorded")
	}
	// The cross-provider counter must not move for a same-provider hop.
	if got := fallbackCount("primary", "primary", fallbackPathChain, "served") - before; got != 0 {
		t.Errorf("llm_router_provider_fallback_total moved by %v for a same-provider hop", got)
	}
}

func TestCrossProviderHop_RecordsHopsAndTheSwitch(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	ctx, rt := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	middleware.StampRequestedModel(ctx, "small")
	middleware.StampModel(ctx, "small")
	before := fallbackCount("primary", "backup", fallbackPathChain, "served")
	if _, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, md()); err != nil {
		t.Fatalf("chain should have served: %v", err)
	}
	snap := rt.Snapshot()
	if snap.RoutedVendor != "primary" || len(snap.FallbackFrom) != 1 || snap.FallbackFrom[0] != "primary" {
		t.Errorf("vendor switch fields changed shape: routed=%q from=%v", snap.RoutedVendor, snap.FallbackFrom)
	}
	if len(snap.FallbackHops) != 1 || snap.FallbackHops[0] != (events.FallbackHop{Provider: "primary", Model: "small", Outcome: events.HopFailed, Class: "vendor_error"}) {
		t.Errorf("fallback_hops = %+v", snap.FallbackHops)
	}
	if snap.RequestedModel != "small" || snap.Model != "big" {
		t.Errorf("requested=%q served=%q", snap.RequestedModel, snap.Model)
	}
	if got := fallbackCount("primary", "backup", fallbackPathChain, "served") - before; got != 1 {
		t.Errorf("cross-provider counter moved by %v, want 1", got)
	}
}

// A chain that runs out still says how far it got, and why.
func TestExhaustedChain_RecordsEveryHop(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	rig.backup.chatErr = errVendorDown
	ctx, rt := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	if _, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, md()); err == nil {
		t.Fatal("both tiers fail; the request must fail")
	}
	snap := rt.Snapshot()
	if len(snap.FallbackHops) != 2 ||
		snap.FallbackHops[0].Provider != "primary" || snap.FallbackHops[1].Provider != "backup" ||
		snap.FallbackHops[1].Model != "big" || snap.FallbackHops[1].Outcome != events.HopFailed {
		t.Errorf("fallback_hops = %+v", snap.FallbackHops)
	}
	if len(snap.RoutingReason) == 0 {
		t.Error("routing_reason must be recorded on a failed request too")
	}
}

// No fallback configured: a plain failure is not a hop.
func TestNoFallback_NoHops(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	ctx, rt := ruleCtx(nil, resilience.Limits{})
	if _, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, md()); err == nil {
		t.Fatal("expected failure")
	}
	if hops := rt.Snapshot().FallbackHops; len(hops) != 0 {
		t.Errorf("hops recorded with no fallback: %+v", hops)
	}
}

// Request-level fallback_config hops carry the caller's model.
func TestRequestFallback_RecordsHops(t *testing.T) {
	rig := newRRRig(t, false)
	rig.primary.chatErr = errVendorDown
	ctx, rt := ruleCtx(nil, resilience.Limits{})
	req := chatReq(false)
	req.FallbackConfig = &types.FallbackConfig{Enabled: true}
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, md()); err != nil {
		t.Fatalf("request fallback should have served: %v", err)
	}
	hops := rt.Snapshot().FallbackHops
	if len(hops) != 1 || hops[0] != (events.FallbackHop{Provider: "primary", Model: "small", Outcome: events.HopFailed, Class: "vendor_error"}) {
		t.Errorf("fallback_hops = %+v", hops)
	}
}
