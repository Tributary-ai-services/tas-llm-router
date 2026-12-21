package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
)

// Completion execution — the ONE path every completion route takes.
// routing-decision.md §4 (EXECUTE), §5.4 (fallback.chain), §7 step 7 (limits).
//
// # Why this file is shaped the way it is (AIQG-134)
//
// Until AIQG-134 there were two execution paths. The live one
// (handle{Non,}StreamingCompletionWithRetry) knew only the caller's
// request-level fallback_config. The other one carried everything a route rule
// asks for — the fallback chain walk (#153), the step-7 pre-flight limits and
// output caps (#158), and the served-affinity record (#154) — and nothing
// called it. A rule's chain was validated, resolved, attached to the request
// and then never walked, and every test passed because the tests called the
// dead path directly.
//
// So there is now exactly one function that decides how a completion is
// attempted, execute[T], and it is generic over what an attempt returns: a
// buffered *ChatResponse or a stream. Both handlers call it and nothing else
// calls a provider for a served request (fallback_bypass_test.go enforces
// that at source level and drives every completion route end to end).
//
// # Precedence: route-rule chain vs. request fallback_config
//
// When a matched route rule's fallback.chain applies to the request, it
// REPLACES the caller's fallback_config; the two are never combined. The rule
// is the tenant operator's declared plan — named tiers, each with its own
// model, advancing only on the failure classes in fallback.on — while
// fallback_config walks every other registered provider with the caller's
// model on any error. Running the request walk after an exhausted chain would
// silently extend the operator's plan with targets they did not choose, on
// failures they said must not advance, which is the opposite of what
// "resolution decides" (§4) means. The skipped fallback_config is named in
// routing_reason so the event explains it. With no rule chain, fallback_config
// behaves exactly as before.
//
// The caller's retry_config is a different thing — re-attempting the SAME
// target — and still governs the primary attempt in both cases.
//
// # Each attempt is classified twice, on purpose
//
//	breaker.ClassifyError   — should this failure count against the provider?
//	breaker.ClassifyFailure — should this failure move to the next tier?
//
// They disagree constantly, and both disagreements matter. A 429 must not
// eject a healthy vendor, yet another vendor may well have capacity. A context
// overflow is our request being too big for this model — never the provider's
// fault — yet a larger-window tier serves it unchanged, which is the single
// clearest reason chains exist. And a malformed request is neither: every
// provider rejects it identically, so advancing would multiply one client
// error across every vendor and burn the chain to reach the same answer.
//
// # Streaming
//
// Failover is only safe before the first byte reaches the client. A stream
// attempt therefore counts as failed only while nothing has been written: the
// provider refused to open it, or — when there is somewhere to fail over to —
// its first frame was an error or it closed having produced nothing
// (holdFirstChunk). Once a chunk has been handed to the handler the provider
// is committed; a later error frame is relayed as the dialect's error event
// and never triggers a switch.

// attemptFn performs one call against one provider for a served request.
type attemptFn[T any] func(ctx context.Context, req *types.ChatRequest, p providers.LLMProvider, name string) (T, error)

// attempts is how one completion mode calls a provider.
type attempts[T any] struct {
	// withRetry is the routed provider's attempt and each request-level
	// fallback provider's: both honour the caller's retry_config.
	withRetry attemptFn[T]
	// once is a single chain-tier attempt. A tier is a different target, not a
	// retry of the failed one, so it is not retried.
	once attemptFn[T]
}

// execute performs a completion against the routed provider, applying the
// matched route rule's limits and failover chain when route-rule execution is
// on for this tenant, else the caller's fallback_config.
//
// Returns the last error when every option is exhausted, so the caller reports
// the failure the user actually hit rather than the first one.
func execute[T any](
	s *Server,
	r *http.Request,
	req *types.ChatRequest,
	provider providers.LLMProvider,
	metadata *types.RouterMetadata,
	a attempts[T],
) (T, error) {
	var zero T
	ctx := r.Context()
	// The decision's reasons go on the event however execution ends — a
	// failed request is the one whose reasons matter most (AIQG-139).
	defer func() {
		if metadata != nil {
			middleware.StampRoutingReason(ctx, metadata.RoutingReason)
		}
	}()
	rules := s.routeRulesApply(ctx)
	var chain *routing.Chain
	if rules {
		chain = routing.ChainFrom(ctx)
	}

	var err error
	if rules {
		// Pre-flight limits (step 7). A breach is turned into the SAME failure
		// the chain already acts on rather than returned to the caller,
		// because context overflow is fallback-eligible: a larger-window tier
		// can serve the identical request. Returning an error here would make
		// limits strictly worse than having none — the vendor's own 400 would
		// at least have advanced the chain, while a tidy local rejection would
		// not. Detecting the problem earlier must not mean recovering from it
		// less.
		if b := s.router.CheckLimits(ctx, metadata.Provider, req.Model, req); b != nil {
			s.logger.WithFields(logrus.Fields{
				"provider": b.Provider, "model": b.Model,
				"window": b.Window, "overage": b.Overage,
			}).Warn("Request exceeds the effective context window; treating as context overflow")
			metadata.RoutingReason = append(metadata.RoutingReason, b.Error())
			err = errLimitBreach{b}
		} else if applied, changed := s.router.ApplyOutputCap(ctx, metadata.Provider, req.Model, req); changed {
			// Output caps bound the request rather than refusing it: asking
			// for more output than the tenant permits is still serviceable.
			metadata.RoutingReason = append(metadata.RoutingReason,
				"max_tokens lowered to "+strconv.Itoa(applied)+" by this route's output limit")
		}
	}

	if err == nil {
		out, aerr := a.withRetry(ctx, req, provider, metadata.Provider)
		if aerr == nil {
			s.recordServedAffinity(r, metadata)
			return out, nil
		}
		err = aerr
	}

	requestFallback := req.FallbackConfig != nil && req.FallbackConfig.Enabled
	if chain.Configured() {
		if requestFallback {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"request fallback_config not used: this route rule's fallback.chain takes precedence")
		}
		return walkChain(s, r, req, metadata, chain, err, a.once)
	}
	if requestFallback {
		metadata.FailedProviders = append(metadata.FailedProviders, metadata.Provider)
		return walkRequestFallback(s, r, req, metadata, err, a.withRetry)
	}
	return zero, err
}

// errLimitBreach presents a pre-flight limit breach as a context-overflow
// failure, so the existing classification treats it exactly like the vendor's
// own — one code path, one behaviour.
type errLimitBreach struct{ b *routing.LimitBreach }

func (e errLimitBreach) Error() string {
	// Worded to classify as context_overflow: the classifier reads the
	// message, and a breach that failed to classify would silently stop
	// advancing the chain.
	return "context length exceeded: " + e.b.Error()
}

// stampHop records an attempt that did not serve on the event (AIQG-139). The
// outcome is read off the error: a pre-flight limit breach was never sent.
func stampHop(ctx context.Context, provider, model string, err error) {
	outcome := events.HopFailed
	var lb errLimitBreach
	if errors.As(err, &lb) {
		outcome = events.HopSkippedLimit
	}
	class, _ := breaker.ClassifyFailure(err)
	middleware.StampFallbackHop(ctx, events.FallbackHop{
		Provider: provider, Model: model, Outcome: outcome, Class: string(class),
	})
}

// walkChain advances a route rule's failover chain after an initial failure.
func walkChain[T any](
	s *Server,
	r *http.Request,
	req *types.ChatRequest,
	metadata *types.RouterMetadata,
	chain *routing.Chain,
	err error,
	once attemptFn[T],
) (T, error) {
	var zero T
	ctx := r.Context()
	routed := metadata.Provider
	// The routed attempt becomes a hop only once a tier is actually taken: a
	// chain that never engages is not a fallback.
	routedHopPending := true
	// Routing may already have entered the chain (an unusable pin starts at a
	// tier, AIQG-149). Resume after that tier: retrying it would send the
	// identical request to the target that just failed.
	for pos := metadata.ChainPosition + 1; ; pos++ {
		if ctx.Err() != nil {
			// The caller has gone. ClassifyFailure reads "context canceled" as
			// a timeout, which would otherwise walk every tier against a dead
			// context.
			return zero, err
		}
		class, eligible := breaker.ClassifyFailure(err)
		if !eligible {
			// Our error, not the provider's. Say so on the decision so the
			// event explains why a configured chain did not engage — silence
			// here reads as the chain being broken.
			metadata.RoutingReason = append(metadata.RoutingReason,
				"fallback not attempted: the failure is a client error, which every provider would reject identically")
			return zero, err
		}
		if !chain.Advances(class) {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"fallback not attempted: "+string(class)+" is not in this rule's fallback.on")
			return zero, err
		}
		next, tier, ok := s.router.Tier(chain, pos)
		if !ok {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"fallback chain exhausted after "+string(class))
			return zero, err
		}
		// Tier skips denied and unconfigured entries, so the walk resumes
		// after the tier it actually returned.
		pos = tier.Position

		// Every hop is recorded, same-provider ones included: a chain moving
		// openai/gpt-3.5-turbo to openai/gpt-4o-mini is not a vendor switch,
		// but it is a fallback, and it used to leave no trace (AIQG-139).
		if routedHopPending {
			stampHop(ctx, routed, req.Model, err)
			routedHopPending = false
		}

		s.logger.WithFields(logrus.Fields{
			"from":     metadata.Provider,
			"to":       tier.Provider,
			"model":    tier.Model,
			"position": tier.Position,
			"class":    string(class),
		}).Warn("Falling back to the next chain tier")

		// The event must record HOW FAR the chain walked and WHY, not merely
		// that a fallback happened. "Which tier served this, and what drove it
		// there" is the question an operator asks afterwards.
		metadata.FailedProviders = append(metadata.FailedProviders, metadata.Provider)
		metadata.FallbackUsed = true
		metadata.RoutingReason = append(metadata.RoutingReason,
			"fallback tier "+strconv.Itoa(tier.Position)+": "+metadata.Provider+" → "+tier.Provider+"/"+tier.Model+" on "+string(class))

		// A chain tier always names its own model — carrying the caller's
		// forward would reproduce the failure that reached the chain, which is
		// exactly why the contract requires it.
		req.Model = tier.Model
		metadata.Provider, metadata.Model = tier.Provider, tier.Model
		metadata.AttemptCount++

		// Re-check limits against the new tier: the whole point of advancing
		// on a context overflow is that a different model has a different
		// window, so a tier that also cannot fit must be skipped rather than
		// attempted.
		if b := s.router.CheckLimits(ctx, tier.Provider, tier.Model, req); b != nil {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"skipped tier "+strconv.Itoa(tier.Position)+": "+b.Error())
			err = errLimitBreach{b}
			stampHop(ctx, tier.Provider, tier.Model, err)
			continue
		}
		s.router.ApplyOutputCap(ctx, tier.Provider, tier.Model, req)

		// A tier on another provider gets that provider's own key (Plan #23
		// R4). A BYOK-only tenant with no key for it skips the tier rather
		// than spending the shared key it declared off-limits.
		tctx, kd := s.keyForFallback(ctx, tier.Provider)
		if kd.refused {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"skipped tier "+strconv.Itoa(tier.Position)+": BYOK-only account with no stored "+tier.Provider+" key")
			if tier.Provider != routed {
				// The counter is cross-provider; a same-provider tier is not a
				// switch.
				routermetrics.ObserveProviderFallback(routed, tier.Provider, fallbackPathChain, "skipped_byok")
			}
			middleware.StampFallbackHop(ctx, events.FallbackHop{
				Provider: tier.Provider, Model: tier.Model, Outcome: events.HopSkippedBYOK,
			})
			// Keep the previous failure: the chain advances on ITS class.
			continue
		}

		out, aerr := once(tctx, req, next, tier.Provider)
		if aerr == nil {
			recordFallbackServed(ctx, routed, tier.Provider, tier.Model, fallbackPathChain,
				metadata.FailedProviders, kd)
			// Recorded from the tier that actually served, not the one we
			// intended: sticking the next turn to a provider that just failed
			// would be worse than no affinity at all.
			s.recordServedAffinity(r, metadata)
			return out, nil
		}
		err = aerr
		stampHop(ctx, tier.Provider, tier.Model, err)
	}
}

// walkRequestFallback tries the caller's request-level fallback_config: every
// other registered provider, with the caller's model, each with its own key.
func walkRequestFallback[T any](
	s *Server,
	r *http.Request,
	req *types.ChatRequest,
	metadata *types.RouterMetadata,
	routedErr error,
	try attemptFn[T],
) (T, error) {
	var zero T
	ctx := r.Context()
	routed := metadata.Provider
	// The routed attempt becomes a hop once another provider is actually
	// tried or skipped (AIQG-139). Request fallback keeps the caller's model.
	engaged := false
	engage := func() {
		if !engaged {
			stampHop(ctx, routed, req.Model, routedErr)
			engaged = true
		}
	}
	// Constraints bind every path, not only the rule's chain: a tenant that
	// denies a vendor must never reach it because a caller asked for
	// fallback. Read straight from the context, independent of the
	// route-rule execution switch, because constraints are compliance and
	// the switch only gates the rule's own chain and limits.
	for _, name := range s.requestFallbackProviders(metadata) {
		if contains(metadata.FailedProviders, name) {
			continue
		}
		if !routing.ChainFrom(ctx).AllowedTarget(name) {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"skipped fallback to "+name+": denied by this tenant's routing constraints")
			continue
		}
		if ok, why := s.router.Allowed(ctx, name, req.Model); !ok {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"skipped fallback to "+name+": "+why)
			continue
		}
		provider, exists := s.router.GetProvider(name)
		if !exists {
			continue
		}
		// fallback_config carries the caller's model to every provider, so a
		// provider that does not serve it would only 404. Skipped and said so,
		// never attempted (AIQG-149).
		if !s.router.ServesModel(name, req.Model) {
			metadata.RoutingReason = append(metadata.RoutingReason,
				"skipped fallback to "+name+": it does not serve "+req.Model)
			continue
		}

		// Each provider gets its own key decision (Plan #23 R4): the routed
		// provider's key is never sent to this one.
		pctx, kd := s.keyForFallback(ctx, name)
		engage()
		if kd.refused {
			s.skipFallbackBYOK(metadata, routed, name, fallbackPathRequest)
			middleware.StampFallbackHop(ctx, events.FallbackHop{
				Provider: name, Model: req.Model, Outcome: events.HopSkippedBYOK,
			})
			continue
		}

		s.logger.WithField("fallback_provider", name).Info("Trying fallback provider")

		out, err := try(pctx, req, provider, name)
		if err == nil {
			metadata.Provider = name
			metadata.FallbackUsed = true
			metadata.RoutingReason = append(metadata.RoutingReason, fmt.Sprintf("Fallback to %s", name))
			recordFallbackServed(ctx, routed, name, "", fallbackPathRequest, metadata.FailedProviders, kd)
			s.recordServedAffinity(r, metadata)
			return out, nil
		}

		metadata.FailedProviders = append(metadata.FailedProviders, name)
		stampHop(ctx, name, req.Model, err)
	}

	return zero, fmt.Errorf("all fallback providers failed")
}

// requestFallbackProviders lists every registered provider other than the one
// that just failed, in the router's order.
func (s *Server) requestFallbackProviders(metadata *types.RouterMetadata) []string {
	var out []string
	for _, p := range s.router.ListProviders() {
		if p != metadata.Provider {
			out = append(out, p)
		}
	}
	return out
}

// attemptOnce performs one buffered provider call and records its outcome
// against passive outlier detection.
//
// Classification matters as much as recording: a 404 for a model this provider
// does not serve is OUR error, and counting it against the provider would let
// one bad route rule eject a healthy vendor for every tenant on the gateway
// (tas-llm-router#151).
func (s *Server) attemptOnce(ctx context.Context, req *types.ChatRequest, provider providers.LLMProvider, name string) (*types.ChatResponse, error) {
	resp, err := provider.ChatCompletion(ctx, req)
	s.noteBreakerTransitions(ctx, s.router.RecordOutcome(ctx, name, req.Model, breaker.ClassifyError(err)))
	if err != nil {
		s.logger.WithError(err).WithField("provider", name).Error("Chat completion failed")
	}
	return resp, err
}

// attemptCompletionWithRetry performs completion with retry logic for a single provider
func (s *Server) attemptCompletionWithRetry(ctx context.Context, req *types.ChatRequest, provider providers.LLMProvider, providerName string, retryConfig *types.RetryConfig) (*types.ChatResponse, error) {
	maxAttempts := 1
	if retryConfig != nil {
		maxAttempts = retryConfig.MaxAttempts
		if maxAttempts < 1 {
			maxAttempts = 1
		}
	}

	var lastError error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		// Apply backoff delay for retries
		if attempt > 1 && retryConfig != nil {
			delay := s.calculateRetryDelay(retryConfig, attempt-1)
			s.logger.WithFields(logrus.Fields{
				"provider": providerName,
				"attempt":  attempt,
				"delay_ms": delay.Milliseconds(),
			}).Debug("Retrying completion after backoff")

			select {
			case <-time.After(delay):
				// Continue with retry
			case <-ctx.Done():
				return nil, fmt.Errorf("request cancelled during retry: %w", ctx.Err())
			}
		}

		// Attempt completion
		resp, err := provider.ChatCompletion(ctx, req)
		s.noteBreakerTransitions(ctx, s.router.RecordOutcome(ctx, providerName, req.Model, breaker.ClassifyError(err)))
		if err == nil {
			return resp, nil
		}

		lastError = err
		s.logger.WithFields(logrus.Fields{
			"provider": providerName,
			"attempt":  attempt,
			"error":    err.Error(),
		}).Warn("Completion attempt failed")

		// Check if error is retryable
		if retryConfig != nil && !s.isRetryableError(err, retryConfig) {
			s.logger.WithField("provider", providerName).Debug("Error not retryable, stopping retries")
			break
		}
	}

	return nil, lastError
}

// bufferedAttempts is how a non-streaming completion calls a provider.
func (s *Server) bufferedAttempts() attempts[*types.ChatResponse] {
	return attempts[*types.ChatResponse]{
		withRetry: func(ctx context.Context, req *types.ChatRequest, p providers.LLMProvider, name string) (*types.ChatResponse, error) {
			return s.attemptCompletionWithRetry(ctx, req, p, name, req.RetryConfig)
		},
		once: s.attemptOnce,
	}
}

// streamAttempts is how a streaming completion calls a provider. hold makes an
// attempt wait for the first frame before it counts as started, so a stream
// that fails before producing anything can still fail over; it is set only
// when there is somewhere to fail over to, which keeps a stream with no
// failover option byte-for-byte what it was.
func (s *Server) streamAttempts(hold bool) attempts[<-chan *types.ChatChunk] {
	open := func(ctx context.Context, req *types.ChatRequest, p providers.LLMProvider, name string) (<-chan *types.ChatChunk, error) {
		chunks, err := p.StreamCompletion(ctx, req)
		if err != nil {
			s.logger.WithError(err).WithField("provider", name).Warn("Streaming attempt failed before the first byte")
			return nil, err
		}
		if !hold {
			return chunks, nil
		}
		return holdFirstChunk(ctx, chunks)
	}
	return attempts[<-chan *types.ChatChunk]{withRetry: open, once: open}
}

// canFailOver reports whether a failure of the routed provider has anywhere to
// go: a route rule's chain that applies to this request, or the caller's
// fallback_config.
func (s *Server) canFailOver(ctx context.Context, req *types.ChatRequest) bool {
	if req.FallbackConfig != nil && req.FallbackConfig.Enabled {
		return true
	}
	return s.routeRulesApply(ctx) && routing.ChainFrom(ctx).Configured()
}

// errEmptyStream is a stream the vendor opened and closed without one frame.
var errEmptyStream = errors.New("upstream stream closed before producing any output")

// holdFirstChunk waits for a stream's first frame before committing to it.
//
// Nothing has been written to the client while it waits, so a first frame that
// is an error, or a stream that closes empty, is still a pre-first-byte failure
// and safe to fail over from. Any other first frame commits the stream: it is
// handed on, followed by everything after it, and a later error frame is the
// handler's to relay — never a reason to switch provider mid-stream.
func holdFirstChunk(ctx context.Context, chunks <-chan *types.ChatChunk) (<-chan *types.ChatChunk, error) {
	var first *types.ChatChunk
	var ok bool
	select {
	case first, ok = <-chunks:
	case <-ctx.Done():
		go drain(chunks)
		return nil, ctx.Err()
	}
	if !ok {
		return nil, errEmptyStream
	}
	if first.Error != nil {
		go drain(chunks)
		return nil, &types.UpstreamError{
			Status:  first.Error.UpstreamStatus,
			Type:    first.Error.Type,
			Message: first.Error.Message,
		}
	}
	out := make(chan *types.ChatChunk)
	go func() {
		defer close(out)
		select {
		case out <- first:
		case <-ctx.Done():
			drain(chunks)
			return
		}
		for c := range chunks {
			select {
			case out <- c:
			case <-ctx.Done():
				// The handler stopped reading (a terminal error frame, or the
				// client left). The request context ends when the handler
				// returns, so this cannot block past the request.
				drain(chunks)
				return
			}
		}
	}()
	return out, nil
}

// drain consumes a provider stream to its end so the producer goroutine can
// exit.
func drain(chunks <-chan *types.ChatChunk) {
	for range chunks {
	}
}

// recordServedAffinity remembers the provider that actually served, so the next
// turn in this epoch sticks to it. Gated by affinity's own switch inside
// recordAffinity, not by route-rule execution.
func (s *Server) recordServedAffinity(r *http.Request, metadata *types.RouterMetadata) {
	if metadata == nil {
		return
	}
	s.recordAffinity(r, routing.AffinityFrom(r.Context()), metadata.Provider, metadata.Model)
}

// routeRuleSwitch is the AIQG-134 rollout guard: whether a matched route
// rule's fallback.chain and limits are applied to live traffic.
//
// Off by default because turning it on changes traffic for tenants with NO
// rule at all: step-7 limits check every request against the model's
// ADVERTISED window and output ceiling, not only against a rule's caps.
// Constraints (deny_vendors) are NOT gated by it — compliance binds whether or
// not this is on — and neither is affinity, which has its own switch.
type routeRuleSwitch struct {
	all     bool
	tenants map[string]struct{}
}

func newRouteRuleSwitch(c AIQGRouteRuleExecutionConfig) routeRuleSwitch {
	sw := routeRuleSwitch{all: c.Enabled}
	for _, t := range c.Tenants {
		if t = strings.TrimSpace(t); t != "" {
			if sw.tenants == nil {
				sw.tenants = map[string]struct{}{}
			}
			sw.tenants[t] = struct{}{}
		}
	}
	return sw
}

func (sw routeRuleSwitch) appliesTo(tenant string) bool {
	if sw.all {
		return true
	}
	_, ok := sw.tenants[tenant]
	return ok && tenant != ""
}

// routeRulesApply reports whether route-rule execution is on for this request's
// tenant.
func (s *Server) routeRulesApply(ctx context.Context) bool {
	return s.routeRuleExec.appliesTo(middleware.ResolvedTenantFromContext(ctx))
}
