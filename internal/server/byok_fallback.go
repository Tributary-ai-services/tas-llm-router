package server

import (
	"context"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/upstreamkey"
)

// BYOK across providers (Plan #23 R4/R5).
//
// A stored credential is keyed by (tenant, provider NAME), so any provider
// configured in providers.list can carry a customer key with no code change.
// What did need changing is that a request can be served by more than one
// provider: the caller's fallback_config walks every other registered
// provider, and a route rule's failover chain walks named tiers. Each of those
// is a different vendor, so each needs its OWN key decision:
//
//   - the key resolved for the routed provider is never sent to another one
//     (upstreamkey binds it to the name; this file re-resolves for the next);
//   - a per-request TAS-Upstream-Authorization key is for the routed provider
//     only, so a fallback provider gets the tenant's stored key for itself, or
//     the shared key where the tenant allows it;
//   - a BYOK-only tenant with no stored key for the fallback provider SKIPS it.
//     Calling it on the shared key would bill TAS for traffic the tenant said
//     must never use it, which is the breach the policy exists to prevent.

// keyDecision is the outcome of resolving a key for one provider.
type keyDecision struct {
	source       string // "stored" | "tas_shared" | "upstream_header" | "" (BYOK not in play)
	credentialID string
	refused      bool // BYOK-only tenant, no stored key: do not call this provider
}

// resolveStoredKey resolves the tenant's stored key for vendor, or the shared
// key when the tenant permits it. The returned ctx carries the stored key bound
// to vendor, or no key at all for the shared path. A resolver error degrades to
// the shared key, as the request path always has.
func (s *Server) resolveStoredKey(ctx context.Context, tenant, vendor string) (context.Context, keyDecision) {
	res, err := s.credResolver.Resolve(ctx, tenant, vendor)
	if err != nil {
		s.logger.WithError(err).WithField("vendor", vendor).
			Warn("BYOK credential resolve failed; using TAS shared key")
		return upstreamkey.Without(ctx), keyDecision{source: "tas_shared"}
	}
	if res.Found {
		return upstreamkey.With(ctx, vendor, res.APIKey), keyDecision{source: "stored", credentialID: res.CredentialID}
	}
	if res.AllowSharedFallback {
		return upstreamkey.Without(ctx), keyDecision{source: "tas_shared"}
	}
	return ctx, keyDecision{refused: true}
}

// keyForFallback returns the context to call fallback provider vendor with.
// It is a no-op when BYOK is not in play (no tenant, or no resolver) and when
// the key on ctx is already bound to vendor. refused means the provider must be
// skipped.
func (s *Server) keyForFallback(ctx context.Context, vendor string) (context.Context, keyDecision) {
	tenant := middleware.ResolvedTenantFromContext(ctx)
	if tenant == "" || s.credResolver == nil {
		return ctx, keyDecision{}
	}
	if upstreamkey.Vendor(ctx) == vendor {
		return ctx, keyDecision{}
	}
	return s.resolveStoredKey(ctx, tenant, vendor)
}

// recordFallbackServed stamps the event and the metric once a fallback has
// served. from is the provider names that failed or were skipped, in order.
//
// A same-provider hop (a chain tier on the routed provider with another model)
// restamps only the model and never counts on llm_router_provider_fallback_total:
// that counter, like routed_vendor/fallback_from, means "the vendor changed".
// The hop itself is on the event as fallback_hops (AIQG-139).
func recordFallbackServed(ctx context.Context, routed, served, model, path string, from []string, d keyDecision) {
	middleware.StampFallbackServed(ctx, served, model, from, d.source, d.credentialID)
	if served == routed {
		return
	}
	routermetrics.ObserveProviderFallback(routed, served, path, "served")
}

// Fallback paths, for the metric's path label.
const (
	fallbackPathRequest = "request_fallback"
	fallbackPathChain   = "chain"
)

// skipFallbackBYOK records a provider passed over because the tenant is
// BYOK-only and holds no key for it. It counts as failed for this request so
// the event lists it, and the reason says why rather than leaving a gap.
func (s *Server) skipFallbackBYOK(metadata *types.RouterMetadata, routed, vendor, path string) {
	metadata.FailedProviders = append(metadata.FailedProviders, vendor)
	metadata.RoutingReason = append(metadata.RoutingReason,
		"skipped fallback to "+vendor+": BYOK-only account with no stored "+vendor+" key")
	routermetrics.ObserveProviderFallback(routed, vendor, path, "skipped_byok")
	s.logger.WithField("fallback_provider", vendor).
		Info("Skipping fallback provider: BYOK-only tenant has no stored key for it")
}
