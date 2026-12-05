// Package upstreamkey carries an optional per-request override for the vendor
// API key through context (Plan #14 BYOK). When set, providers use it for the
// outbound vendor call instead of their statically-configured key. Neutral +
// dependency-free so both the server (which sets it) and the providers (which
// read it) can import it without a cycle. The value is a plaintext secret held
// only for the request's lifetime — never logged or persisted.
//
// # A key is bound to the provider it was resolved for
//
// A key on the context is always stored together with the provider NAME it
// belongs to (Plan #23 R4), and a provider only ever reads it through For,
// which returns it only when the names match. Before this, the key rode the
// context unbound, so anything that called a second provider with the same
// context sent it the first provider's key: a request-level fallback, the
// failover chain, and a judge or shadow replay on a different vendor. With two
// first-party vendors that was a 401 at worst. With named providers it would
// hand one customer's OpenAI key to Mistral, so the binding is structural
// rather than something each call site has to remember.
package upstreamkey

import "context"

type ctxKey struct{}

type bound struct {
	vendor string
	key    string
}

// With returns ctx carrying key as the upstream override for the provider
// named vendor. An empty key is a no-op (providers fall back to their
// configured key). An empty vendor is also a no-op: an unbound key is exactly
// what this package exists to prevent.
func With(ctx context.Context, vendor, key string) context.Context {
	if key == "" || vendor == "" {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, bound{vendor: vendor, key: key})
}

// Without returns ctx with no upstream override, for a call that must use the
// provider's configured key (the TAS shared key) even though an earlier step
// put one on the context.
func Without(ctx context.Context) context.Context {
	if _, ok := ctx.Value(ctxKey{}).(bound); !ok {
		return ctx
	}
	return context.WithValue(ctx, ctxKey{}, bound{})
}

// For returns the override key for the provider named vendor, or "" when none
// is set or the key on ctx belongs to a different provider.
func For(ctx context.Context, vendor string) string {
	b, _ := ctx.Value(ctxKey{}).(bound)
	if b.key == "" || b.vendor != vendor {
		return ""
	}
	return b.key
}

// Vendor reports which provider the key on ctx is bound to, or "" when there
// is none. For callers that must decide whether a key has to be re-resolved
// before calling a different provider.
func Vendor(ctx context.Context) string {
	b, _ := ctx.Value(ctxKey{}).(bound)
	if b.key == "" {
		return ""
	}
	return b.vendor
}

// From returns the override key on ctx whatever provider it is bound to, or ""
// when none is set. For tests and diagnostics only: a provider must use For.
func From(ctx context.Context) string {
	b, _ := ctx.Value(ctxKey{}).(bound)
	return b.key
}
