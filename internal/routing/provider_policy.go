package routing

import (
	"context"
	"errors"
	"strings"
	"sync"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
)

// Provider allowlist enforcement — Plan #24 2c, decision D8.
//
// A bundle's spec.providers (resilience.ProviderPolicy) arrives on the
// resolution and rides the request's Chain beside the tenant's constraints.
// Hosting — where each endpoint runs — is the gateway's own declaration, from
// provider config, held here on the Router.
//
// Every path that can choose a provider asks Allowed: the rule's pin, the
// strategy's pick, selection candidates, affinity, chain tiers and the
// caller's request-level fallback. That is the same set of places tenant
// constraints already bind, and for the same reason: a control enforced on
// some paths is a control with a bypass.
//
// Default-deny (CN) applies with no chain on the context at all, because it
// is the gateway's rule, not a bundle's: a request that resolved nothing must
// not be able to reach an endpoint a bundle would have had to open on purpose.

// ErrProviderNotAllowed is returned when every provider that could serve a
// request is refused by the provider policy or the tenant's constraints. The
// server maps it to 403 provider_not_allowed.
var ErrProviderNotAllowed = errors.New("provider_not_allowed")

type hostingTable struct {
	mu sync.RWMutex
	m  map[string]resilience.Hosting
}

// SetHosting records where a registered provider's endpoint runs.
func (r *Router) SetHosting(name string, h resilience.Hosting) {
	r.hosting.mu.Lock()
	defer r.hosting.mu.Unlock()
	if r.hosting.m == nil {
		r.hosting.m = map[string]resilience.Hosting{}
	}
	r.hosting.m[NormalizeProviderName(name)] = h
}

// HostingOf returns a provider's declared hosting; zero when undeclared.
func (r *Router) HostingOf(name string) resilience.Hosting {
	r.hosting.mu.RLock()
	defer r.hosting.mu.RUnlock()
	return r.hosting.m[NormalizeProviderName(name)]
}

// Allowed reports whether this request may be sent to provider for model, and
// why not when it may not. It folds the tenant's constraints and the
// resolved bundle's provider policy carried on ctx with the gateway's
// default-deny.
func (r *Router) Allowed(ctx context.Context, provider, model string) (bool, string) {
	return r.allowedBy(ChainFrom(ctx), provider, model)
}

func (r *Router) allowedBy(c *Chain, provider, model string) (bool, string) {
	if c != nil && c.constraints != nil && c.constraints.Denies(provider) {
		return false, provider + " is denied by tenant constraints"
	}
	var p *resilience.ProviderPolicy
	if c != nil {
		p = c.providers
	}
	return p.Decide(provider, model, r.HostingOf(provider))
}

// WithProviders attaches a bundle's provider policy to the chain. A nil chain
// yields a new one carrying only the policy.
func (c *Chain) WithProviders(p *resilience.ProviderPolicy) *Chain {
	if p.IsZero() {
		return c
	}
	if c == nil {
		c = &Chain{}
	}
	c.providers = p
	return c
}

// ProviderPolicy returns the chain's bundle policy, or nil.
func (c *Chain) ProviderPolicy() *resilience.ProviderPolicy {
	if c == nil {
		return nil
	}
	return c.providers
}

// notAllowedError wraps ErrProviderNotAllowed with the reason that refused
// the last candidate, so the message names what to change.
type notAllowedError struct{ why string }

func (e *notAllowedError) Error() string {
	return "provider_not_allowed: no permitted provider can serve this request: " + strings.TrimSpace(e.why)
}
func (e *notAllowedError) Unwrap() error { return ErrProviderNotAllowed }

// NotAllowed builds an ErrProviderNotAllowed carrying why.
func NotAllowed(why string) error { return &notAllowedError{why: why} }
