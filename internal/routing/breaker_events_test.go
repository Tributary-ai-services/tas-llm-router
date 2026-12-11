package routing

import (
	"context"
	"testing"
	"time"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
)

// Breaker visibility: forcing a breaker open must leave a skip on the next
// request, and RecordOutcome must report the opening and closing.

func TestRecordOutcomeReportsOpenThenClose(t *testing.T) {
	r, _ := breakerRouter(t, breaker.Config{ConsecutiveErrors: 2})
	ctx := context.Background()

	if ts := r.RecordOutcome(ctx, "openai", "gpt-4o-mini", breaker.ServerError); len(ts) != 0 {
		t.Fatalf("first error reported %+v", ts)
	}
	ts := r.RecordOutcome(ctx, "OpenAI", "GPT-4o-mini", breaker.ServerError)
	if len(ts) != 2 {
		t.Fatalf("got %d transitions, want provider-wide and model-level: %+v", len(ts), ts)
	}
	if ts[0].Provider != "openai" || ts[0].Model != "" || ts[0].To != breaker.Open || ts[0].From != breaker.Closed {
		t.Fatalf("provider-wide transition %+v", ts[0])
	}
	if ts[1].Model != "gpt-4o-mini" || ts[1].To != breaker.Open || ts[1].Scope != BreakerScopeFleet {
		t.Fatalf("model transition %+v", ts[1])
	}
}

func TestRecordOutcomeReportsCloseAfterProbe(t *testing.T) {
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)
	r := NewRouter(logger)
	r.RegisterProvider("openai", &stubProvider{name: "openai"})
	mem := breaker.NewMemoryStore()
	now := timeAt(0)
	mem.SetClock(func() timeT { return now })
	b := breaker.New(mem, breaker.Config{ConsecutiveErrors: 1, EjectFor: seconds(5)})
	r.SetBreaker(b)
	r.SetBreakerDefaultEnabled(true)
	ctx := context.Background()

	r.RecordOutcome(ctx, "openai", "", breaker.ServerError)
	now = now.Add(seconds(6))
	if ok, st := b.Admit(ctx, "openai"); !ok || st != breaker.HalfOpen {
		t.Fatalf("probe not admitted: %v %v", ok, st)
	}
	ts := r.RecordOutcome(ctx, "openai", "", breaker.Success)
	if len(ts) != 1 || ts[0].From != breaker.HalfOpen || ts[0].To != breaker.Closed {
		t.Fatalf("got %+v, want one half_open→closed", ts)
	}
}

func TestRecordOutcomeSilentWhenBreakerOff(t *testing.T) {
	r, _ := breakerRouter(t, breaker.Config{ConsecutiveErrors: 1})
	r.SetBreakerDefaultEnabled(false)
	if ts := r.RecordOutcome(context.Background(), "openai", "m", breaker.ServerError); ts != nil {
		t.Fatalf("breaker off still reported %+v", ts)
	}
}

// The case B4 could not see: a provider filtered out before any attempt.
func TestRouteRecordsProviderSkipForEjectedCandidate(t *testing.T) {
	r, b := breakerRouter(t, breaker.Config{ConsecutiveErrors: 1})
	ctx := context.Background()
	b.Record(ctx, breaker.Target("openai", ""), breaker.ServerError)
	r.refreshBreakerCache(ctx)

	ctx = WithBreakerSkips(ctx)
	meta, _, err := r.Route(ctx, &types.ChatRequest{Model: "gpt-4o-mini"})
	if err != nil {
		t.Fatalf("route: %v", err)
	}
	if meta.Provider != "anthropic" {
		t.Fatalf("served by %q; the ejected openai should have been skipped", meta.Provider)
	}
	skips := BreakerSkipsFrom(ctx)
	if len(skips) != 1 {
		t.Fatalf("got %d skips, want exactly one (deduplicated across health checks): %+v", len(skips), skips)
	}
	s := skips[0]
	if s.Provider != "openai" || s.Model != "" || s.State != breaker.Open || s.Scope != BreakerScopeFleet {
		t.Fatalf("skip %+v", s)
	}
	if s.Since.IsZero() || s.Reason == "" {
		t.Fatalf("skip must say since when and why: %+v", s)
	}
	// Sealed once read: later routing on a derived context (the judge) cannot
	// add to an event that is already built.
	r.Route(ctx, &types.ChatRequest{Model: "gpt-4o-mini"})
	if again := BreakerSkipsFrom(ctx); len(again) != 1 {
		t.Fatalf("sealed log grew: %+v", again)
	}
}

// The admission check on the final choice is per model.
func TestAdmitRecordsModelSkip(t *testing.T) {
	r, b := breakerRouter(t, breaker.Config{ConsecutiveErrors: 1})
	ctx := context.Background()
	req := &types.ChatRequest{Model: "gpt-4o-mini"}
	b.Record(ctx, breaker.Target("openai", req.Model), breaker.ServerError)

	ctx = WithBreakerSkips(ctx)
	beginSkipLog(ctx, req.Model)
	dec := &RoutingDecision{SelectedProvider: "openai"}
	got, _ := r.admitOrReselect(ctx, req, dec, r.providers["openai"], RoutingStrategySpecific)
	if got.SelectedProvider != "anthropic" {
		t.Fatalf("selected %q", got.SelectedProvider)
	}
	skips := BreakerSkipsFrom(ctx)
	if len(skips) != 1 || skips[0].Provider != "openai" || skips[0].Model != "gpt-4o-mini" {
		t.Fatalf("skips %+v, want openai/gpt-4o-mini", skips)
	}
}

// An ejected vendor that never offered the requested model was not a vendor
// this request was steered away from.
func TestNoSkipForProviderThatCannotServeTheModel(t *testing.T) {
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)
	r := NewRouter(logger)
	r.RegisterProvider("openai", &stubProvider{name: "openai", models: []types.ModelInfo{{Name: "gpt-4o-mini"}}})
	r.RegisterProvider("anthropic", &stubProvider{name: "anthropic", models: []types.ModelInfo{{Name: "claude-haiku-4-5"}}})
	r.updateHealthStatus(context.Background())
	b := breaker.New(breaker.NewMemoryStore(), breaker.Config{ConsecutiveErrors: 1})
	r.SetBreaker(b)
	r.SetBreakerDefaultEnabled(true)
	ctx := context.Background()
	b.Record(ctx, breaker.Target("openai", ""), breaker.ServerError)
	r.refreshBreakerCache(ctx)

	ctx = WithBreakerSkips(ctx)
	if _, _, err := r.Route(ctx, &types.ChatRequest{Model: "claude-haiku-4-5"}); err != nil {
		t.Fatalf("route: %v", err)
	}
	if skips := BreakerSkipsFrom(ctx); len(skips) != 0 {
		t.Fatalf("recorded a skip of a provider that does not serve the model: %+v", skips)
	}
}

// Without a log on the context (judge, replay) routing records nothing.
func TestNoSkipLogNoRecord(t *testing.T) {
	r, b := breakerRouter(t, breaker.Config{ConsecutiveErrors: 1})
	ctx := context.Background()
	b.Record(ctx, breaker.Target("openai", ""), breaker.ServerError)
	r.refreshBreakerCache(ctx)
	r.Route(ctx, &types.ChatRequest{Model: "gpt-4o-mini"})
	if BreakerSkipsFrom(ctx) != nil {
		t.Fatal("skips appeared without a log")
	}
}

// Under isolation the scope says so and the store key's tenant prefix is not
// leaked into the record.
func TestIsolatedSkipAndTransitionAreTenantScoped(t *testing.T) {
	r, _ := breakerRouter(t, breaker.Config{ConsecutiveErrors: 1})
	on := true
	ctx := WithControls(context.Background(), &resilience.Controls{BreakerIsolated: &on})
	ctx = WithBreakerTenant(ctx, "tenant-a")

	ts := r.RecordOutcome(ctx, "openai", "", breaker.ServerError)
	if len(ts) != 1 || ts[0].Provider != "openai" || ts[0].Scope != BreakerScopeTenant {
		t.Fatalf("isolated transition %+v", ts)
	}
	ctx = WithBreakerSkips(ctx)
	if _, _, err := r.Route(ctx, &types.ChatRequest{Model: "gpt-4o-mini"}); err != nil {
		t.Fatal(err)
	}
	skips := BreakerSkipsFrom(ctx)
	if len(skips) != 1 || skips[0].Provider != "openai" || skips[0].Scope != BreakerScopeTenant || skips[0].Reason == "" {
		t.Fatalf("isolated skip %+v", skips)
	}
	// Another tenant is unaffected and sees nothing.
	other := WithBreakerSkips(WithBreakerTenant(WithControls(context.Background(), &resilience.Controls{BreakerIsolated: &on}), "tenant-b"))
	r.Route(other, &types.ChatRequest{Model: "gpt-4o-mini"})
	if s := BreakerSkipsFrom(other); len(s) != 0 {
		t.Fatalf("tenant-b saw tenant-a's isolated ejection: %+v", s)
	}
}

type timeT = time.Time

func timeAt(s int64) time.Time    { return time.Unix(1_800_000_000+s, 0) }
func seconds(n int) time.Duration { return time.Duration(n) * time.Second }

// With nowhere else to go the request proceeds to the ejected target, which
// was therefore not skipped and must not be reported as if it were.
func TestNoSkipWhenEjectedTargetProceeds(t *testing.T) {
	logger := logrus.New()
	logger.SetLevel(logrus.FatalLevel)
	r := NewRouter(logger)
	r.RegisterProvider("openai", &stubProvider{name: "openai"})
	r.updateHealthStatus(context.Background())
	b := breaker.New(breaker.NewMemoryStore(), breaker.Config{ConsecutiveErrors: 1})
	r.SetBreaker(b)
	r.SetBreakerDefaultEnabled(true)
	req := &types.ChatRequest{Model: "gpt-4o-mini"}
	b.Record(context.Background(), breaker.Target("openai", req.Model), breaker.ServerError)

	ctx := WithBreakerSkips(context.Background())
	beginSkipLog(ctx, req.Model)
	got, _ := r.admitOrReselect(ctx, req, &RoutingDecision{SelectedProvider: "openai"}, r.providers["openai"], RoutingStrategySpecific)
	if got.SelectedProvider != "openai" {
		t.Fatalf("selected %q", got.SelectedProvider)
	}
	if s := BreakerSkipsFrom(ctx); len(s) != 0 {
		t.Fatalf("proceeding to the ejected target recorded a skip: %+v", s)
	}
}
