package middleware

import (
	"errors"
	"net/http"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

// NewAIQGAuthOnly returns a decorator that applies the AIQG gateway's token
// authentication — and nothing else.
//
// WHY THIS EXISTS (SEC-18)
// GET /v1/models and /v1/models/{model} answered anyone who could reach them,
// publishing the configured model inventory. Wrapping them in NewAIQG would
// authenticate, but NewAIQG is the whole completion pipeline: it opens a
// collector, resolves a policy bundle, probes the prompt cache, assigns
// experiments and emits a response event for the caller's tenant. A model
// list is none of those things, so every catalogue refresh would have written
// a completion-shaped event with no model or tokens into the tenant's
// activity stream and cost-attribution tables.
//
// So this keeps only the front door, with the same semantics as NewAIQG:
//   - the token is read from TAS-Auth, or lifted from the SDK's native slot
//     (Authorization: Bearer / x-api-key) when it carries our tas_qg_live_
//     prefix, so a stock `OpenAI(api_key="tas_qg_live_…").models.list()` works;
//   - Strict (the customer-facing ingress): no token is 401, and so is an
//     unknown one; a strict ingress with no resolver fails closed (#173);
//   - not Strict (the internal ingress): no token passes through untouched,
//     exactly as NewAIQG does, so in-cluster callers are unaffected.
//
// It adds no context values, rewrites no headers and emits no events.
func NewAIQGAuthOnly(cfg AIQGConfig) func(http.Handler) http.Handler {
	if cfg.Logger == nil {
		panic("middleware.NewAIQGAuthOnly: Logger is required")
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			token := r.Header.Get("TAS-Auth")
			if token == "" {
				token, _ = recoverGatewayToken(r)
			}

			if token == "" {
				if cfg.Strict {
					rejectPathA(cfg.Logger, w, r, "TAS-Auth")
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			if cfg.Resolver == nil {
				if cfg.Strict {
					rejectNoResolver(cfg.Logger, w, r)
					return
				}
				next.ServeHTTP(w, r)
				return
			}

			tok, err := cfg.Resolver.Resolve(r.Context(), token)
			switch {
			case errors.Is(err, tokens.ErrTokenNotFound):
				rejectTokenUnknown(cfg.Logger, w, r)
				return
			case errors.Is(err, tokens.ErrTokenSuspended):
				rejectAccountSuspended(cfg.Logger, w, r, tok)
				return
			case err != nil:
				cfg.Logger.WithError(err).WithField("event", "aiqg.token_resolve_error").
					Error("AIQG token resolver returned unexpected error")
				writeResolverError(w, r)
				return
			}

			routermetrics.AuthAttemptsTotal.WithLabelValues("success").Inc()
			next.ServeHTTP(w, r)
		})
	}
}
