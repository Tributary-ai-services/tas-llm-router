package routing

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
)

// Breaker visibility (B4 follow-up): what the breaker did to THIS request.
//
// Two records, both carried on the request's response event rather than on an
// event of their own, because the response event is the only thing that
// reaches aiqg.event_metrics with a tenant attached (see
// BreakerTransition). The server collects them and stamps the event; this
// package only observes, because it cannot import the middleware.
//
//	BreakerSkip        — a candidate this request did not send to because its
//	                     breaker was open. Before this, a request steered away
//	                     from a tripped vendor BEFORE any attempt left no trace:
//	                     no failover hop, no failed attempt, nothing.
//	BreakerTransition  — the breaker opened or closed, reported on the event of
//	                     the request whose outcome caused it.

// BreakerScope says whose traffic a breaker state belongs to.
const (
	// BreakerScopeFleet: the shared, gateway-wide breaker (the default).
	BreakerScopeFleet = "fleet"
	// BreakerScopeTenant: the tenant's own isolated breaker keyspace.
	BreakerScopeTenant = "tenant"
)

// BreakerSkip is one target not sent to because its breaker was open.
type BreakerSkip struct {
	Provider string
	// Model is empty when the whole provider was ejected (candidate
	// filtering reads the provider-level breaker), and set when one model on
	// it was (the admission check on the final choice is per model).
	Model string
	State breaker.State
	// Since is when the ejection began; zero when the store could not say.
	Since  time.Time
	Reason string
	Scope  string
}

// BreakerTransition is a breaker opening or closing.
type BreakerTransition struct {
	Provider, Model string
	From, To        breaker.State
	Reason          string
	At              time.Time
	EjectedUntil    time.Time
	Scope           string
}

type breakerSkipsKey struct{}

// skipLog collects a request's skips. Mutex-guarded because the background
// judge may route on a context derived from the request's; sealed once read,
// so routing done after the event is built cannot write to it.
type skipLog struct {
	mu     sync.Mutex
	sealed bool
	model  string // the request's model, set by the first Route on this log
	seen   map[string]bool
	out    []BreakerSkip
}

// WithBreakerSkips prepares a request to record breaker skips. Without it,
// routing records nothing — the judge and replay paths route on their own
// contexts and must not write to a user request's event.
func WithBreakerSkips(ctx context.Context) context.Context {
	return context.WithValue(ctx, breakerSkipsKey{}, &skipLog{seen: map[string]bool{}})
}

// BreakerSkipsFrom returns the skips recorded on ctx, in the order routing met
// them, and seals the log.
func BreakerSkipsFrom(ctx context.Context) []BreakerSkip {
	l, _ := ctx.Value(breakerSkipsKey{}).(*skipLog)
	if l == nil {
		return nil
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sealed = true
	return append([]BreakerSkip(nil), l.out...)
}

// beginSkipLog binds the log to the request's model, so a provider-level skip
// is recorded only for a provider that could have served it. Candidate
// filtering checks health before it checks the model, and an ejected vendor
// that never offered this model was not a vendor this request was steered
// away from. First Route wins.
func beginSkipLog(ctx context.Context, model string) {
	l, _ := ctx.Value(breakerSkipsKey{}).(*skipLog)
	if l == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.model == "" {
		l.model = model
	}
}

// noteBreakerSkip records that provider (or provider/model) was not sent to
// because the breaker holds it open. Idempotent per target per request: the
// health check is asked many times per candidate during one selection.
func (r *Router) noteBreakerSkip(ctx context.Context, provider, model string, st breaker.State) {
	l, _ := ctx.Value(breakerSkipsKey{}).(*skipLog)
	if l == nil {
		return
	}
	key := breaker.Target(provider, model)
	l.mu.Lock()
	if l.sealed || l.seen[key] {
		l.mu.Unlock()
		return
	}
	reqModel := l.model
	l.mu.Unlock()

	if model == "" {
		if p, ok := r.providers[provider]; !ok || !providerServesModel(p, reqModel) {
			return
		}
	}
	skip := BreakerSkip{Provider: provider, Model: model, State: st, Scope: r.breakerScope(ctx)}
	// One store read per skipped target per request, and only on the rare
	// path where something is ejected: never on ordinary traffic.
	if r.breaker != nil {
		if s, err := r.breaker.Status(ctx, r.breakerKeyPrefix(ctx)+key); err == nil {
			skip.Since, skip.Reason = s.Since, s.Reason
		}
	}

	l.mu.Lock()
	defer l.mu.Unlock()
	if l.sealed || l.seen[key] {
		return
	}
	l.seen[key] = true
	l.out = append(l.out, skip)
}

func (r *Router) breakerScope(ctx context.Context) string {
	if r.breakerIsolated(ctx) {
		return BreakerScopeTenant
	}
	return BreakerScopeFleet
}

// transitionFrom names a store transition by provider and model, dropping the
// isolation prefix: the event already belongs to the tenant.
func (r *Router) transitionFrom(ctx context.Context, provider, model string, t breaker.Transition) BreakerTransition {
	out := BreakerTransition{
		Provider: strings.ToLower(strings.TrimSpace(provider)),
		From:     t.From, To: t.To,
		Reason: t.Reason, At: t.At, EjectedUntil: t.EjectedUntil,
		Scope: r.breakerScope(ctx),
	}
	if model != "" {
		out.Model = strings.ToLower(strings.TrimSpace(model))
	}
	return out
}
