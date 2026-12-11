package server

import (
	"context"
	"time"

	"github.com/sirupsen/logrus"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
)

// Breaker visibility: the server half of routing/breaker_events.go.
//
// # Why the records ride the response event
//
// The vendor-switch feed (aiqg-dashboard-be, Reports ▸ Speed and uptime) reads
// aiqg.event_metrics.raw->'data', and the only thing that lands there is a
// com.tas.aiqg.response.v1 envelope carrying a tenant_id (the Spark aggregator
// filters on both). A separate "breaker changed" event type would be dropped
// by that filter, would need a new table or a tenant-less row, and a fleet
// breaker has no tenant anyway. So:
//
//   - a skip goes on the event of the request that was steered;
//   - a transition goes on the event of the request whose outcome caused it —
//     the request that tripped the breaker, or the probe that restored it —
//     which is tenant-attributed by construction, so the feed never shows one
//     tenant another tenant's traffic;
//   - the fleet-wide operator view is llm_router_breaker_transitions_total and
//     one Warn log line per transition (Loki), neither of which the feed reads.

// noteBreakerTransitions stamps transitions onto the request's event, counts
// them and logs them.
func (s *Server) noteBreakerTransitions(ctx context.Context, ts []routing.BreakerTransition) {
	for _, t := range ts {
		middleware.StampBreakerTransition(ctx, events.BreakerTransition{
			Provider: t.Provider, Model: t.Model,
			From: string(t.From), To: string(t.To),
			Reason: t.Reason, At: t.At.UTC(), EjectedUntil: utcOrZero(t),
			Scope: t.Scope,
		})
		routermetrics.ObserveBreakerTransition(t.Provider, t.Model, string(t.To), t.Scope)
		s.logger.WithFields(logrus.Fields{
			"breaker_provider": t.Provider,
			"breaker_model":    t.Model,
			"breaker_from":     string(t.From),
			"breaker_to":       string(t.To),
			"breaker_reason":   t.Reason,
			"breaker_scope":    t.Scope,
			"tenant_id":        middleware.ResolvedTenantFromContext(ctx),
		}).Warn("Circuit breaker state changed")
	}
}

func utcOrZero(t routing.BreakerTransition) (out time.Time) {
	if t.EjectedUntil.IsZero() {
		return out
	}
	return t.EjectedUntil.UTC()
}

// stampBreakerSkips copies the routing layer's skips onto the event.
func stampBreakerSkips(ctx context.Context) {
	skips := routing.BreakerSkipsFrom(ctx)
	if len(skips) == 0 {
		return
	}
	out := make([]events.BreakerSkip, len(skips))
	for i, k := range skips {
		out[i] = events.BreakerSkip{
			Provider: k.Provider, Model: k.Model, State: string(k.State),
			Reason: k.Reason, Scope: k.Scope,
		}
		if !k.Since.IsZero() {
			out[i].Since = k.Since.UTC()
		}
	}
	middleware.StampBreakerSkips(ctx, out)
}
