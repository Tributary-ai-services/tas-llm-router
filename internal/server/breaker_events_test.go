package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/prometheus/client_golang/prometheus/testutil"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
)

// Breaker visibility end to end through the server: a failing attempt that
// trips the breaker leaves the opening on ITS event; the next request is
// steered away and its event carries the skip; the recovery probe's event
// carries the close.

func breakerRig(t *testing.T) (*rrRig, *breaker.MemoryStore) {
	t.Helper()
	rig := newRRRig(t, false)
	rig.backup.models = []types.ModelInfo{{Name: "small"}}
	mem := breaker.NewMemoryStore()
	rig.s.router.SetBreaker(breaker.New(mem, breaker.Config{ConsecutiveErrors: 1}))
	rig.s.router.SetBreakerDefaultEnabled(true)
	return rig, mem
}

func TestBreakerTripAndSkipReachTheEvent(t *testing.T) {
	rig, _ := breakerRig(t)
	rig.primary.chatErr = errVendorDown
	before := testutil.ToFloat64(routermetrics.BreakerTransitionsTotal.WithLabelValues("primary", "model", "open", "fleet"))

	// Request 1: primary fails with a 5xx and trips the breaker.
	ctx, rt := ruleCtx(nil, resilience.Limits{})
	if _, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, md()); err == nil {
		t.Fatal("primary fails and nothing else is configured; the request must fail")
	}
	ts := rt.Snapshot().BreakerTransitions
	if len(ts) != 2 {
		t.Fatalf("breaker_transitions = %+v, want provider-wide and model-level openings", ts)
	}
	for _, tr := range ts {
		if tr.Provider != "primary" || tr.From != "closed" || tr.To != "open" || tr.Reason == "" || tr.At.IsZero() || tr.EjectedUntil.IsZero() || tr.Scope != "fleet" {
			t.Errorf("transition %+v", tr)
		}
	}
	if ts[1].Model != "small" {
		t.Errorf("model-level transition names %q", ts[1].Model)
	}
	if got := testutil.ToFloat64(routermetrics.BreakerTransitionsTotal.WithLabelValues("primary", "model", "open", "fleet")) - before; got != 1 {
		t.Errorf("llm_router_breaker_transitions_total moved by %v, want 1", got)
	}

	// Let one health pass run: it is what marks the providers probed and
	// refreshes the ejection cache candidate filtering reads. Without waiting
	// for it, Route's own lazy health check races the selection.
	hctx, stop := context.WithCancel(context.Background())
	defer stop()
	rig.s.router.StartHealthChecks(hctx)
	deadline := time.Now().Add(5 * time.Second)
	for rig.s.router.ProviderHealthy(hctx, "primary") || !rig.s.router.ProviderHealthy(hctx, "backup") {
		if time.Now().After(deadline) {
			t.Fatal("health pass never saw primary ejected and backup healthy")
		}
		time.Sleep(10 * time.Millisecond)
	}

		// Request 2: routing refuses primary before any attempt. Same wiring as
	// handleChatCompletion: a skip log on the context, stamped at the end.
	ctx2, rt2 := ruleCtx(nil, resilience.Limits{})
	ctx2 = routing.WithBreakerSkips(ctx2)
	meta, _, err := rig.s.router.Route(ctx2, &types.ChatRequest{Model: "small"})
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if meta.Provider == "primary" {
		t.Fatal("the ejected provider was selected")
	}
	stampBreakerSkips(ctx2)
	skips := rt2.Snapshot().BreakerSkips
	if len(skips) == 0 {
		t.Fatal("no breaker_skips on the steered request's event")
	}
	found := false
	for _, s := range skips {
		if s.Provider == "primary" && s.State == "open" && s.Scope == "fleet" && s.Reason != "" && !s.Since.IsZero() {
			found = true
		}
	}
	if !found {
		t.Errorf("breaker_skips = %+v, want primary open with reason and since", skips)
	}
	if hops := rt2.Snapshot().FallbackHops; len(hops) != 0 {
		t.Errorf("a skip is not a failover hop: %+v", hops)
	}
}

func TestBreakerCloseReachesTheProbeEvent(t *testing.T) {
	rig := newRRRig(t, false)
	mem := breaker.NewMemoryStore()
	clock := timeAtS(0)
	mem.SetClock(func() timeT { return clock })
	rig.s.router.SetBreaker(breaker.New(mem, breaker.Config{ConsecutiveErrors: 1, EjectFor: secs(5)}))
	rig.s.router.SetBreakerDefaultEnabled(true)

	rig.primary.chatErr = errVendorDown
	ctx, _ := ruleCtx(nil, resilience.Limits{})
	runBuffered(rig.s, ctx, chatReq(false), rig.primary, md())

	clock = clock.Add(secs(6))
	// The probe: admitted half-open, and this time the vendor answers.
	ctx2, _ := ruleCtx(nil, resilience.Limits{})
	rig.s.router.Breaker().Admit(ctx2, breaker.Target("primary", ""))
	rig.s.router.Breaker().Admit(ctx2, breaker.Target("primary", "small"))
	rig.primary.chatErr = nil
	ctx3, rt3 := ruleCtx(nil, resilience.Limits{})
	if _, err := runBuffered(rig.s, ctx3, chatReq(false), rig.primary, md()); err != nil {
		t.Fatalf("probe: %v", err)
	}
	ts := rt3.Snapshot().BreakerTransitions
	if len(ts) != 2 || ts[0].From != "half_open" || ts[0].To != "closed" || ts[1].To != "closed" {
		t.Fatalf("probe event breaker_transitions = %+v, want two half_open→closed", ts)
	}
}

// The wire shape the feed reads, and that it carries no request content.
func TestBreakerFieldsWireShape(t *testing.T) {
	d := events.ResponseEvent{
		BreakerSkips:       []events.BreakerSkip{{Provider: "openai", State: "open", Reason: "5 consecutive server errors", Scope: "fleet"}},
		BreakerTransitions: []events.BreakerTransition{{Provider: "openai", Model: "gpt-4o", From: "closed", To: "open", At: timeAtS(0)}},
	}
	b, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, want := range []string{`"breaker_skips":[{"provider":"openai","state":"open","reason":"5 consecutive server errors","scope":"fleet"}]`, `"breaker_transitions":[{"provider":"openai","model":"gpt-4o","from":"closed","to":"open","at":"`} {
		if !strings.Contains(s, want) {
			t.Errorf("wire form missing %s\n%s", want, s)
		}
	}
	if strings.Contains(s, "since") || strings.Contains(s, "ejected_until") {
		t.Errorf("zero times must be omitted: %s", s)
	}
	empty, _ := json.Marshal(events.ResponseEvent{})
	if strings.Contains(string(empty), "breaker") {
		t.Errorf("an untouched request must carry no breaker fields: %s", empty)
	}
}

type timeT = time.Time

func timeAtS(s int64) time.Time { return time.Unix(1_800_000_000+s, 0) }
func secs(n int) time.Duration  { return time.Duration(n) * time.Second }
