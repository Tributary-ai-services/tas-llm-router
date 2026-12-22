package routing

import (
	"context"
	"fmt"
	"math"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
)

// Router handles intelligent request routing to LLM providers
type Router struct {
	providers           map[string]providers.LLMProvider
	providerNames       []string // for round-robin
	roundRobinIndex     int
	healthStatus        map[string]*types.HealthStatus
	healthMu            sync.RWMutex // guards healthStatus (background prober writes while routing reads)
	logger              *logrus.Logger
	lastHealthCheck     time.Time
	healthCheckInterval time.Duration

	// breaker is passive outlier detection over real request outcomes. It is
	// a SECOND, INDEPENDENT input to health, not a replacement for the active
	// probe above: the probe can mark a provider down with no traffic at all,
	// and the breaker can mark it down while the probe still passes (see the
	// breaker package doc — OpenAI's probe is ListModels, which says nothing
	// about whether completions work). A target must satisfy both.
	breaker *breaker.Breaker
	// breakerDefaultEnabled is the gateway-wide default (AIQG_BREAKER_ENABLED)
	// that a per-tenant control folds over. The breaker is now constructed
	// unconditionally, so this — not "is breaker nil" — is what decides whether
	// the breaker acts for a request that carries no tenant control.
	breakerDefaultEnabled bool
	// ejected caches breaker state so candidate filtering — which runs over
	// every provider on every request — does not make a Redis round trip per
	// candidate. Refreshed by the same ticker as the active probe. The
	// authoritative check, including the single-probe half-open gate, is the
	// one Admit call made against the FINAL selection.
	ejected   map[string]breaker.State
	ejectedMu sync.RWMutex

	// dwell is fleet-wide switching hysteresis state (step 5).
	dwell DwellStore

	// hosting is each provider's declared endpoint location (Plan #24 2c).
	hosting hostingTable

	// registry is the dynamic model registry (epic #2). Nil unless configured;
	// when set, Route resolves aliases and falls back off deprecated/unavailable
	// models before selection. A nil registry is the default and leaves routing
	// exactly as before.
	registry ModelRegistry
}

// ModelRegistry is the slice of the model registry the router consults, kept
// minimal so the routing package does not depend on the registry package. All
// reads are served from the registry's in-memory snapshot — no per-request
// vendor call on the hot path.
type ModelRegistry interface {
	// ResolveAliasAny resolves an alias to (model, provider) without a known
	// provider; ok=false when it is not a known alias.
	ResolveAliasAny(alias string) (model, provider string, ok bool)
	// FindProvider returns the provider serving a concrete model name.
	FindProvider(model string) (provider string, ok bool)
	// GetModel returns the model's registry entry (for its cached Status).
	GetModel(provider, model string) (*types.ModelInfo, error)
	// GetFallback returns a serviceable replacement for a model.
	GetFallback(provider, model string) (*types.ModelInfo, error)
}

// SetRegistry wires the model registry. Call once at startup before serving.
func (r *Router) SetRegistry(reg ModelRegistry) { r.registry = reg }

// registryResolution records what the registry did to a request's model, so the
// outcome can be stamped onto RouterMetadata after selection.
type registryResolution struct {
	original       string
	resolved       string // set only when the model actually changed
	fellBack       bool
	fallbackReason string
}

// resolveViaRegistry rewrites req.Model using the registry BEFORE selection:
// it resolves an alias to a concrete model, then, if that model's cached status
// is deprecated/unavailable, substitutes a fallback. A model the registry does
// not know is left untouched, so this only ever affects models the registry has
// actually discovered — traffic for anything else routes exactly as before.
//
// Availability is read from the cached Status (populated by the background sync
// engine), never a per-request vendor call.
func (r *Router) resolveViaRegistry(req *types.ChatRequest) registryResolution {
	res := registryResolution{original: req.Model}
	if r.registry == nil || req.Model == "" {
		return res
	}

	model := req.Model
	var provider string
	var known bool
	if target, p, ok := r.registry.ResolveAliasAny(model); ok {
		model, provider, known = target, p, true
	} else if p, ok := r.registry.FindProvider(model); ok {
		provider, known = p, true
	}
	if !known {
		return res // registry doesn't know this model — unchanged.
	}

	if m, err := r.registry.GetModel(provider, model); err == nil {
		switch m.Status {
		case types.ModelStatusUnavailable:
			// The model will not answer — substitute a serviceable one.
			if fb, ferr := r.registry.GetFallback(provider, model); ferr == nil {
				res.fellBack = true
				res.fallbackReason = "model_unavailable"
				r.logger.WithFields(logrus.Fields{
					"original": model, "fallback": fb.Name,
				}).Warn("registry: model unavailable, using fallback")
				model = fb.Name
			}
		case types.ModelStatusDeprecated:
			// Deprecated models still answer — serve as-is but make the
			// deprecation visible so callers migrate (a ReplacementModel, when
			// set, names the target).
			r.logger.WithFields(logrus.Fields{
				"model": model, "replacement": m.ReplacementModel,
			}).Warn("registry: model is deprecated; consider migrating")
		}
	}

	if model != req.Model {
		r.logger.WithFields(logrus.Fields{"from": req.Model, "to": model}).
			Info("registry: resolved model")
		req.Model = model
		res.resolved = model
	}
	return res
}

// RoutingStrategy defines how to route requests
type RoutingStrategy string

const (
	RoutingStrategyCostOptimized RoutingStrategy = "cost_optimized"
	RoutingStrategyPerformance   RoutingStrategy = "performance"
	RoutingStrategyRoundRobin    RoutingStrategy = "round_robin"
	RoutingStrategySpecific      RoutingStrategy = "specific"
)

// NewRouter creates a new router instance
func NewRouter(logger *logrus.Logger) *Router {
	return &Router{
		providers:           make(map[string]providers.LLMProvider),
		providerNames:       make([]string, 0),
		roundRobinIndex:     0,
		healthStatus:        make(map[string]*types.HealthStatus),
		logger:              logger,
		healthCheckInterval: 30 * time.Second,
		ejected:             make(map[string]breaker.State),
	}
}

// RegisterProvider adds a provider to the router
func (r *Router) RegisterProvider(name string, provider providers.LLMProvider) {
	r.providers[name] = provider
	r.providerNames = append(r.providerNames, name)

	// Initialize health status
	r.healthMu.Lock()
	r.healthStatus[name] = &types.HealthStatus{
		Status:      "unknown",
		LastChecked: 0,
	}
	r.healthMu.Unlock()

	r.logger.WithField("provider", name).Info("Provider registered")
}

// SetHealthCheckInterval overrides the provider health-check cadence. A
// non-positive value is ignored so the default remains in effect.
func (r *Router) SetHealthCheckInterval(d time.Duration) {
	if d > 0 {
		r.healthCheckInterval = d
	}
}

// StartHealthChecks launches a background goroutine that probes every registered
// provider once immediately (so replicas are warm from boot) and then every
// healthCheckInterval thereafter, independent of request traffic.
//
// Without this, provider health was only refreshed lazily inside Route(), so an
// idle replica never probed its providers and reported them as "unknown" ->
// overall "degraded" -> HTTP 503 on /health. With multiple replicas behind a
// Service, that surfaced as ~50% of /health checks returning 503. Call this once
// after all providers are registered.
func (r *Router) StartHealthChecks(ctx context.Context) {
	go func() {
		r.updateHealthStatus(ctx) // warm immediately at startup
		ticker := time.NewTicker(r.healthCheckInterval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				r.updateHealthStatus(ctx)
			}
		}
	}()
}

// GetProvider returns a provider by name
func (r *Router) GetProvider(name string) (providers.LLMProvider, bool) {
	provider, exists := r.providers[name]
	return provider, exists
}

// ListProviders returns all registered provider names
func (r *Router) ListProviders() []string {
	names := make([]string, len(r.providerNames))
	copy(names, r.providerNames)
	return names
}

// Route selects the best provider for a request with retry and fallback support
func (r *Router) Route(ctx context.Context, req *types.ChatRequest) (*types.RouterMetadata, providers.LLMProvider, error) {
	start := time.Now()

	// Update health status if needed
	if time.Since(r.lastHealthCheck) > r.healthCheckInterval {
		// Use background context for health checks to avoid cancellation when request completes
		go r.updateHealthStatus(context.Background())
		r.lastHealthCheck = time.Now()
	}

	// Under breaker isolation, read this tenant's ejected providers from the
	// store once, up front, and carry the verdict on the context so every
	// per-candidate isProviderHealthy check downstream is a map read rather than
	// a store round-trip. No-op (nil) for the shared path and when the breaker
	// is off, which is the ~all-traffic case.
	if ej := r.computeIsolatedEjected(ctx); ej != nil {
		ctx = WithIsolatedEjected(ctx, ej)
	}

	// Model registry (epic #2): resolve aliases and fall back off
	// deprecated/unavailable models before selection. No-op when no registry is
	// configured or the model is unknown to it.
	regRes := r.resolveViaRegistry(req)

	// Bind the request's breaker-skip log (if the server installed one) to the
	// resolved model, so a provider-level skip is recorded only for a provider
	// that could have served it.
	beginSkipLog(ctx, req.Model)

	// Determine routing strategy
	strategy := r.determineStrategy(req)

	// A resolved route rule may PIN a provider (routing-decision.md §5.2). The
	// pin is preferred over the configured strategy, but is not yet absolute:
	// until ordered fallback chains exist (step 3), failing a request because
	// its pinned provider is momentarily unhealthy would turn a provider blip
	// into a tenant outage. So an unusable pin falls through to normal
	// selection and is recorded as not honoured, rather than erroring.
	decision, provider, err := r.routeWithPin(ctx, req, strategy)
	if err != nil {
		return nil, nil, err
	}

	// A selection that entered a fallback-chain tier names the tier's model.
	// Rewrite the request BEFORE the breaker check and everything after it, so
	// the breaker admits the target actually being sent, limits are checked
	// against it, and the provider receives the model it serves (AIQG-149).
	if decision.SelectedModel != "" && decision.SelectedModel != req.Model {
		decision.Reasoning = append(decision.Reasoning,
			"sent model "+decision.SelectedModel+" to "+decision.SelectedProvider+" (requested "+req.Model+")")
		req.Model = decision.SelectedModel
	}

	// Authoritative breaker check on the FINAL selection. Candidate filtering
	// already used the cached state; this call is what owns the half-open
	// probe, so it happens exactly once per request against exactly one
	// target.
	decision, provider = r.admitOrReselect(ctx, req, decision, provider, strategy)

	// Affinity last: it is an economic preference and must never override the
	// correctness inputs above it.
	decision, provider = r.applyAffinity(ctx, req.Model, decision, provider)

	// Initialize metadata tracking
	metadata := &types.RouterMetadata{
		Provider:       decision.SelectedProvider,
		Model:          req.Model,
		RoutingReason:  decision.Reasoning,
		EstimatedCost:  decision.EstimatedCost,
		ProcessingTime: time.Since(start),
		RequestID:      req.ID,
		AttemptCount:   1,
		FallbackUsed:   false,
		ChainPosition:  decision.ChainPosition,
	}
	// The request left the provider it was aimed at: a per-request customer
	// key belongs to THAT provider and must not follow it here (#291).
	if decision.IntendedProvider != "" && decision.IntendedProvider != decision.SelectedProvider {
		metadata.KeyProvider = decision.IntendedProvider
	}

	// Stamp registry resolution (alias / model fallback) onto the metadata.
	if regRes.resolved != "" || regRes.fellBack {
		metadata.OriginalModel = regRes.original
		metadata.ResolvedModel = regRes.resolved
		if regRes.fellBack {
			metadata.FallbackUsed = true
			metadata.FallbackReason = regRes.fallbackReason
		}
	}

	// Check if retry is configured
	if req.RetryConfig != nil && req.RetryConfig.MaxAttempts > 1 {
		// Perform routing with retry
		metadata, provider, err = r.routeWithRetry(ctx, req, decision, metadata)
		if err != nil {
			return nil, nil, err
		}
	}

	// Check if fallback is configured and we have failures
	if req.FallbackConfig != nil && req.FallbackConfig.Enabled && len(metadata.FailedProviders) > 0 {
		// Attempt fallback if primary provider failed
		metadata, provider, err = r.routeWithFallback(ctx, req, decision, metadata)
		if err != nil {
			return nil, nil, err
		}
	}

	// Update final processing time
	metadata.ProcessingTime = time.Since(start)

	r.logger.WithFields(logrus.Fields{
		"provider":      metadata.Provider,
		"strategy":      strategy,
		"cost":          metadata.EstimatedCost,
		"attempts":      metadata.AttemptCount,
		"fallback_used": metadata.FallbackUsed,
		"duration_ms":   metadata.ProcessingTime.Milliseconds(),
	}).Info("Request routed")

	return metadata, provider, nil
}

// routeWithRetry attempts to route with retry logic
func (r *Router) routeWithRetry(ctx context.Context, req *types.ChatRequest, decision *RoutingDecision, metadata *types.RouterMetadata) (*types.RouterMetadata, providers.LLMProvider, error) {
	provider := r.providers[decision.SelectedProvider]
	maxAttempts := req.RetryConfig.MaxAttempts
	var lastError error

	// Track retry attempts
	var retryDelays []int64
	totalRetryStart := time.Now()

	// Attempt up to maxAttempts times
	for attempt := 1; attempt <= maxAttempts; attempt++ {
		metadata.AttemptCount = attempt

		// For attempts beyond the first, apply backoff delay
		if attempt > 1 {
			delay := r.calculateBackoffDelay(req.RetryConfig, attempt-1)
			retryDelays = append(retryDelays, delay.Milliseconds())

			r.logger.WithFields(logrus.Fields{
				"provider": decision.SelectedProvider,
				"attempt":  attempt,
				"delay_ms": delay.Milliseconds(),
			}).Debug("Retrying request after backoff delay")

			select {
			case <-time.After(delay):
				// Continue with retry
			case <-ctx.Done():
				return nil, nil, fmt.Errorf("request cancelled during retry backoff: %w", ctx.Err())
			}
		}

		// A retry must fit the fleet-wide budget. A per-request attempt cap
		// cannot prevent a retry storm on its own: when a provider degrades,
		// every in-flight request retries at once and the retries become the
		// load that keeps it down.
		if attempt > 1 && r.breakerEnabled(ctx) {
			if !r.breakerFor(ctx).AllowRetry(ctx, r.breakerKeyPrefix(ctx)+breaker.Target(decision.SelectedProvider, req.Model)) {
				lastError = fmt.Errorf("retry budget exhausted for provider %s", decision.SelectedProvider)
				r.logger.WithField("provider", decision.SelectedProvider).
					Warn("Retry suppressed: budget exhausted")
				break
			}
		}

		// Check provider health before retry
		if !r.isProviderHealthy(ctx, decision.SelectedProvider) {
			lastError = r.unhealthyError(decision.SelectedProvider)
			r.logger.WithField("provider", decision.SelectedProvider).Warn("Provider unhealthy during retry")
			continue
		}

		// Attempt would succeed - return provider for actual request
		metadata.RetryDelays = retryDelays
		metadata.TotalRetryTime = time.Since(totalRetryStart).Milliseconds()

		r.logger.WithFields(logrus.Fields{
			"provider":     decision.SelectedProvider,
			"attempt":      attempt,
			"retry_delays": retryDelays,
		}).Info("Retry attempt ready")

		return metadata, provider, nil
	}

	// All retry attempts exhausted
	metadata.FailedProviders = append(metadata.FailedProviders, decision.SelectedProvider)
	return metadata, nil, fmt.Errorf("all retry attempts failed for provider %s: %w", decision.SelectedProvider, lastError)
}

// routeWithFallback attempts fallback to alternative providers
func (r *Router) routeWithFallback(ctx context.Context, req *types.ChatRequest, originalDecision *RoutingDecision, metadata *types.RouterMetadata) (*types.RouterMetadata, providers.LLMProvider, error) {
	// Build fallback chain based on configuration
	var fallbackChain []string

	if len(req.FallbackConfig.PreferredChain) > 0 {
		// Use client-specified fallback chain
		fallbackChain = req.FallbackConfig.PreferredChain
	} else {
		// Use automatically built fallback chain
		fallbackChain = originalDecision.FallbackChain
	}

	// Filter fallback chain based on configuration
	fallbackChain = r.filterFallbackChain(fallbackChain, req, originalDecision)

	if len(fallbackChain) == 0 {
		return metadata, nil, fmt.Errorf("no suitable fallback providers available")
	}

	r.logger.WithFields(logrus.Fields{
		"original_provider": originalDecision.SelectedProvider,
		"fallback_chain":    fallbackChain,
	}).Info("Attempting fallback routing")

	// Try each fallback provider
	for _, providerName := range fallbackChain {
		// Skip if provider already failed
		if contains(metadata.FailedProviders, providerName) {
			continue
		}

		// Check health
		if !r.isProviderHealthy(ctx, providerName) {
			r.logger.WithField("provider", providerName).Debug("Skipping unhealthy fallback provider")
			metadata.FailedProviders = append(metadata.FailedProviders, providerName)
			continue
		}

		provider := r.providers[providerName]

		// Check feature compatibility
		if req.FallbackConfig.RequireSameFeatures && !r.supportsRequiredFeatures(provider, req) {
			r.logger.WithField("provider", providerName).Debug("Fallback provider doesn't support required features")
			continue
		}

		// Check cost constraints
		if req.FallbackConfig.MaxCostIncrease != nil {
			costEst, err := provider.EstimateCost(req)
			if err == nil {
				costIncrease := (costEst.TotalCost - originalDecision.EstimatedCost) / originalDecision.EstimatedCost
				if costIncrease > *req.FallbackConfig.MaxCostIncrease {
					r.logger.WithFields(logrus.Fields{
						"provider":      providerName,
						"cost_increase": costIncrease,
						"max_allowed":   *req.FallbackConfig.MaxCostIncrease,
					}).Debug("Fallback provider exceeds cost threshold")
					continue
				}
			}
		}

		// Fallback provider is suitable
		metadata.Provider = providerName
		metadata.FallbackUsed = true
		metadata.RoutingReason = append(metadata.RoutingReason, fmt.Sprintf("Fallback to %s", providerName))

		r.logger.WithFields(logrus.Fields{
			"original_provider": originalDecision.SelectedProvider,
			"fallback_provider": providerName,
		}).Info("Fallback routing successful")

		return metadata, provider, nil
	}

	return metadata, nil, fmt.Errorf("all fallback providers failed or unavailable")
}

// calculateBackoffDelay calculates retry delay based on backoff strategy
func (r *Router) calculateBackoffDelay(config *types.RetryConfig, attempt int) time.Duration {
	var delay time.Duration

	switch config.BackoffType {
	case "exponential":
		// Exponential backoff: baseDelay * 2^attempt
		multiplier := math.Pow(2, float64(attempt))
		delay = time.Duration(float64(config.BaseDelay) * multiplier)
	case "linear":
		// Linear backoff: baseDelay * attempt
		delay = time.Duration(int64(config.BaseDelay) * int64(attempt))
	default:
		// Default to exponential
		multiplier := math.Pow(2, float64(attempt))
		delay = time.Duration(float64(config.BaseDelay) * multiplier)
	}

	// Cap delay at MaxDelay
	if config.MaxDelay > 0 && delay > config.MaxDelay {
		delay = config.MaxDelay
	}

	return delay
}

// filterFallbackChain filters fallback providers based on configuration
func (r *Router) filterFallbackChain(chain []string, req *types.ChatRequest, originalDecision *RoutingDecision) []string {
	var filtered []string

	for _, providerName := range chain {
		// Skip if provider doesn't exist
		if _, exists := r.providers[providerName]; !exists {
			continue
		}

		// Skip original provider
		if providerName == originalDecision.SelectedProvider {
			continue
		}

		// Fallback keeps the request's model, so only a provider serving it
		// can take the request (AIQG-149).
		if !r.ServesModel(providerName, req.Model) {
			continue
		}

		filtered = append(filtered, providerName)
	}

	return filtered
}

// contains checks if a string slice contains a value
func contains(slice []string, value string) bool {
	for _, item := range slice {
		if item == value {
			return true
		}
	}
	return false
}

// determineStrategy decides which routing strategy to use
func (r *Router) determineStrategy(req *types.ChatRequest) RoutingStrategy {
	// Check for specific model request first
	if r.isSpecificProviderRequested(req.Model) {
		return RoutingStrategySpecific
	}

	// Use optimization preference if specified
	switch req.OptimizeFor {
	case types.OptimizeCost:
		return RoutingStrategyCostOptimized
	case types.OptimizePerformance:
		return RoutingStrategyPerformance
	default:
		return RoutingStrategyCostOptimized // Default to cost optimization
	}
}

// isSpecificProviderRequested checks if exactly one registered provider
// advertises the requested model in its capabilities.
func (r *Router) isSpecificProviderRequested(model string) bool {
	matchCount := 0
	for _, provider := range r.providers {
		if listsModel(provider.GetCapabilities().SupportedModels, model) {
			matchCount++
		}
	}
	return matchCount == 1
}

// getProviderForModel returns the registered provider that advertises
// the requested model in its capabilities.
func (r *Router) getProviderForModel(model string) (string, bool) {
	for name, provider := range r.providers {
		if listsModel(provider.GetCapabilities().SupportedModels, model) {
			return name, true
		}
	}
	return "", false
}

// providerServesModel reports whether prov advertises model in its
// capabilities, using the same Name/ProviderModelID match as
// getProviderForModel. An EMPTY model list is treated as "cannot tell" and
// returns true: some provider configs leave SupportedModels unpopulated and
// rely on passthrough, and a pin must not be dropped on the basis of a list
// that was never filled in — that would regress working pins rather than fix
// the opaque-500 case (#151), which is specifically a NON-empty list that
// excludes the model.
// ServesModel reports whether the named provider serves model (true for a
// provider that declares no model list). A path that changes the provider but
// cannot change the model — the caller's fallback_config — must only move a
// request to a provider for which this holds (AIQG-149).
func (r *Router) ServesModel(provider, model string) bool {
	p, ok := r.providers[provider]
	return ok && providerServesModel(p, model)
}

func providerServesModel(prov providers.LLMProvider, model string) bool {
	models := prov.GetCapabilities().SupportedModels
	if len(models) == 0 {
		return true
	}
	return listsModel(models, model)
}

// routeByStrategy routes the request using the specified strategy
func (r *Router) routeByStrategy(ctx context.Context, req *types.ChatRequest, strategy RoutingStrategy) (*RoutingDecision, providers.LLMProvider, error) {
	dec, prov, err := r.routeByStrategyInner(ctx, req, strategy)
	// Say which providers were never candidates because they do not serve
	// the model, so "why not X" is answered on the event, not in the code.
	if err == nil && dec != nil {
		if line := excludedReason(req.Model, r.providersNotServing(req.Model)); line != "" {
			dec.Reasoning = append(dec.Reasoning, line)
		}
	}
	return dec, prov, err
}

// providersNotServing lists every registered provider that does not serve
// model, sorted.
func (r *Router) providersNotServing(model string) []string {
	all := make([]string, 0, len(r.providers))
	for name := range r.providers {
		all = append(all, name)
	}
	_, excluded := r.splitByModel(all, model)
	return excluded
}

func (r *Router) routeByStrategyInner(ctx context.Context, req *types.ChatRequest, strategy RoutingStrategy) (*RoutingDecision, providers.LLMProvider, error) {
	// A matched rule may replace the configured strategy for this request.
	// Checked first, and falls through untouched when no rule asked — a rule
	// that does not request a new strategy must behave exactly as before.
	if dec, prov, handled := r.routeBySelection(ctx, req, WorkflowFrom(ctx)); handled {
		return dec, prov, nil
	}
	switch strategy {
	case RoutingStrategySpecific:
		return r.routeToSpecificProvider(ctx, req)
	case RoutingStrategyCostOptimized:
		return r.routeByCost(ctx, req)
	case RoutingStrategyPerformance:
		return r.routeByPerformance(ctx, req)
	case RoutingStrategyRoundRobin:
		return r.routeRoundRobin(ctx, req)
	default:
		return r.routeByCost(ctx, req)
	}
}

// routeToSpecificProvider routes to a provider based on model name
func (r *Router) routeToSpecificProvider(ctx context.Context, req *types.ChatRequest) (*RoutingDecision, providers.LLMProvider, error) {
	providerName, found := r.getProviderForModel(req.Model)
	if !found {
		return nil, nil, &ModelNotServedError{Model: req.Model}
	}

	provider := r.providers[providerName]

	// Check if provider is healthy
	if !r.isProviderHealthy(ctx, providerName) {
		return nil, nil, r.unhealthyError(providerName)
	}

	// Get cost estimate
	costEst, err := provider.EstimateCost(req)
	if err != nil {
		r.logger.WithError(err).Warnf("Failed to estimate cost for %s", providerName)
		costEst = &types.CostEstimate{TotalCost: 0}
	}

	decision := &RoutingDecision{
		SelectedProvider:     providerName,
		Reasoning:            []string{fmt.Sprintf("Specific model requested: %s", req.Model)},
		EstimatedCost:        costEst.TotalCost,
		EstimatedLatency:     r.estimateLatency(providerName),
		FeatureCompatibility: r.checkFeatureCompatibility(provider, req),
		FallbackChain:        r.buildFallbackChain(ctx, providerName, req),
		RoutingContext:       r.buildRoutingContext("specific", req, []string{providerName}),
	}

	return decision, provider, nil
}

// routeByCost routes to the most cost-effective provider
func (r *Router) routeByCost(ctx context.Context, req *types.ChatRequest) (*RoutingDecision, providers.LLMProvider, error) {
	// Only providers that serve the model are candidates (a strategy that
	// priced or timed a provider for a model it does not serve chose a 404).
	candidates, _, err := r.servingCandidates(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	// Filter providers by feature requirements
	candidates = r.filterByFeatures(candidates, req)
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("no providers support required features")
	}

	// Get cost estimates for all candidates
	type candidateWithCost struct {
		name     string
		provider providers.LLMProvider
		cost     float64
		estimate *types.CostEstimate
	}

	var costsAndProviders []candidateWithCost

	for _, name := range candidates {
		provider := r.providers[name]
		costEst, err := provider.EstimateCost(req)
		if err != nil {
			r.logger.WithError(err).Warnf("Failed to estimate cost for %s", name)
			continue
		}

		costsAndProviders = append(costsAndProviders, candidateWithCost{
			name:     name,
			provider: provider,
			cost:     costEst.TotalCost,
			estimate: costEst,
		})
	}

	if len(costsAndProviders) == 0 {
		return nil, nil, fmt.Errorf("could not estimate costs for any provider")
	}

	// Sort by cost (ascending)
	sort.Slice(costsAndProviders, func(i, j int) bool {
		return costsAndProviders[i].cost < costsAndProviders[j].cost
	})

	// Select the cheapest
	selected := costsAndProviders[0]

	// Build reasoning
	reasoning := []string{
		fmt.Sprintf("Cost-optimized routing selected %s", selected.name),
		fmt.Sprintf("Estimated cost: $%.6f", selected.cost),
	}

	if len(costsAndProviders) > 1 {
		next := costsAndProviders[1]
		savings := next.cost - selected.cost
		reasoning = append(reasoning, fmt.Sprintf("Saves $%.6f vs %s", savings, next.name))
	}

	// Build cost comparison data
	costComparison := make(map[string]float64)
	for _, candidate := range costsAndProviders {
		costComparison[candidate.name] = candidate.cost
	}

	decision := &RoutingDecision{
		SelectedProvider:     selected.name,
		Reasoning:            reasoning,
		EstimatedCost:        selected.cost,
		EstimatedLatency:     r.estimateLatency(selected.name),
		FeatureCompatibility: r.checkFeatureCompatibility(selected.provider, req),
		FallbackChain:        r.buildFallbackChain(ctx, selected.name, req),
		RoutingContext:       r.buildRoutingContextWithCosts("cost_optimized", req, candidates, costComparison),
	}

	return decision, selected.provider, nil
}

// routeByPerformance routes to the fastest provider
func (r *Router) routeByPerformance(ctx context.Context, req *types.ChatRequest) (*RoutingDecision, providers.LLMProvider, error) {
	// Only providers that serve the model are candidates (a strategy that
	// priced or timed a provider for a model it does not serve chose a 404).
	candidates, _, err := r.servingCandidates(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	// Filter providers by feature requirements
	candidates = r.filterByFeatures(candidates, req)
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("no providers support required features")
	}

	// Select the candidate with the lowest estimated latency
	selected := candidates[0]
	bestLatency := r.estimateLatency(selected)
	for _, name := range candidates[1:] {
		if lat := r.estimateLatency(name); lat < bestLatency {
			bestLatency = lat
			selected = name
		}
	}

	provider := r.providers[selected]

	// Get cost estimate
	costEst, err := provider.EstimateCost(req)
	if err != nil {
		r.logger.WithError(err).Warnf("Failed to estimate cost for %s", selected)
		costEst = &types.CostEstimate{TotalCost: 0}
	}

	// Build performance comparison data
	performanceComparison := make(map[string]time.Duration)
	for _, name := range candidates {
		performanceComparison[name] = r.estimateLatency(name)
	}

	decision := &RoutingDecision{
		SelectedProvider:     selected,
		Reasoning:            []string{fmt.Sprintf("Performance-optimized routing selected %s", selected)},
		EstimatedCost:        costEst.TotalCost,
		EstimatedLatency:     r.estimateLatency(selected),
		FeatureCompatibility: r.checkFeatureCompatibility(provider, req),
		FallbackChain:        r.buildFallbackChain(ctx, selected, req),
		RoutingContext:       r.buildRoutingContextWithPerformance("performance", req, candidates, performanceComparison),
	}

	return decision, provider, nil
}

// routeRoundRobin routes using round-robin strategy
func (r *Router) routeRoundRobin(ctx context.Context, req *types.ChatRequest) (*RoutingDecision, providers.LLMProvider, error) {
	// Only providers that serve the model are candidates (a strategy that
	// priced or timed a provider for a model it does not serve chose a 404).
	candidates, _, err := r.servingCandidates(ctx, req)
	if err != nil {
		return nil, nil, err
	}

	// Filter providers by feature requirements
	candidates = r.filterByFeatures(candidates, req)
	if len(candidates) == 0 {
		return nil, nil, fmt.Errorf("no providers support required features")
	}

	// Select next provider in round-robin fashion
	selected := candidates[r.roundRobinIndex%len(candidates)]
	r.roundRobinIndex++

	provider := r.providers[selected]

	// Get cost estimate
	costEst, err := provider.EstimateCost(req)
	if err != nil {
		r.logger.WithError(err).Warnf("Failed to estimate cost for %s", selected)
		costEst = &types.CostEstimate{TotalCost: 0}
	}

	decision := &RoutingDecision{
		SelectedProvider:     selected,
		Reasoning:            []string{fmt.Sprintf("Round-robin routing selected %s", selected)},
		EstimatedCost:        costEst.TotalCost,
		EstimatedLatency:     r.estimateLatency(selected),
		FeatureCompatibility: r.checkFeatureCompatibility(provider, req),
		FallbackChain:        r.buildFallbackChain(ctx, selected, req),
		RoutingContext:       r.buildRoutingContext("round_robin", req, candidates),
	}

	return decision, provider, nil
}

// getHealthyProviders returns a list of healthy provider names
func (r *Router) getHealthyProviders(ctx context.Context) []string {
	var healthy []string
	for name := range r.providers {
		if r.isProviderHealthy(ctx, name) {
			healthy = append(healthy, name)
		}
	}
	return healthy
}

// unhealthyError is the error a caller sees when a provider is not healthy.
//
// It names the CLASSIFIED reason. The old message was `provider anthropic is
// not healthy`, which reads as "Anthropic is down" -- and on 2026-10-05 the
// truth was that our own prepaid account had no credit, while the upstream body
// saying so exactly was captured on HealthStatus and used nowhere. The first
// ten minutes of that incident were spent looking at the wrong system.
//
// The classified reason only, never the vendor's raw text: this message can
// reach the public edge, and the raw text carries request ids, workspace ids
// and our billing state.
func (r *Router) unhealthyError(providerName string) error {
	r.healthMu.RLock()
	var reason string
	if st, ok := r.healthStatus[providerName]; ok && st != nil {
		reason = st.Reason
	}
	r.healthMu.RUnlock()
	if reason == "" {
		return fmt.Errorf("provider %s is not healthy", providerName)
	}
	return fmt.Errorf("provider %s is not healthy (%s): %s",
		providerName, reason, humanHealthReason(reason))
}

// isProviderHealthy reports whether a provider may be considered as a
// candidate. Both inputs must agree: the active probe (is the vendor
// reachable) and the passive breaker (are real requests to it succeeding).
//
// A provider ejected by the breaker is excluded here so it is never SELECTED,
// which is different from being admitted — see admit(), which owns the
// half-open probe and is called once against the final choice.
func (r *Router) isProviderHealthy(ctx context.Context, name string) bool {
	if r.isEjected(ctx, name) {
		return false
	}
	r.healthMu.RLock()
	status, exists := r.healthStatus[name]
	r.healthMu.RUnlock()
	if !exists {
		return false
	}

	// Consider provider healthy if status is "healthy" or "unknown" (untested)
	return status.Status == "healthy" || status.Status == "unknown"
}

// ProviderHealthy is the exported form of the router's health verdict, for
// callers outside this package that must respect health before proposing a
// provider — notably affinity, which must never offer an ejected target.
func (r *Router) ProviderHealthy(ctx context.Context, name string) bool {
	return r.isProviderHealthy(ctx, name)
}

// isEjected reports the breaker verdict for a provider on THIS request.
//
// Three cases, in order:
//   - the request's effective breaker is off → not filtered at all. This is
//     what keeps a cooldown-off (or force-off) tenant unaffected by another
//     tenant's failures, and why nothing changes when no tenant runs cooldown.
//   - isolation on → read the tenant's own verdict, computed once at the top of
//     Route (a map read, not a per-candidate store round-trip).
//   - shared (default) → read the fleet-wide background cache, as before.
func (r *Router) isEjected(ctx context.Context, name string) bool {
	if !r.breakerEnabled(ctx) {
		return false
	}
	var ejected bool
	if r.breakerIsolated(ctx) {
		ejected = IsolatedEjectedFrom(ctx)[name]
	} else {
		r.ejectedMu.RLock()
		ejected = r.ejected[breaker.Target(name, "")] == breaker.Open
		r.ejectedMu.RUnlock()
	}
	if ejected {
		// Filtered out of the candidate set before any attempt: the case that
		// used to leave no trace on the event at all.
		r.noteBreakerSkip(ctx, name, "", breaker.Open)
	}
	return ejected
}

// SetBreaker attaches passive outlier detection. Safe to call with nil, which
// leaves the router on active health checks alone.
func (r *Router) SetBreaker(b *breaker.Breaker) { r.breaker = b }

// SetBreakerDefaultEnabled records the gateway-wide default a per-tenant
// control folds over. Set once at construction from AIQG_BREAKER_ENABLED.
func (r *Router) SetBreakerDefaultEnabled(enabled bool) { r.breakerDefaultEnabled = enabled }

// BreakerDefaultEnabled reports the gateway-wide default — the third term of
// the per-request gate (see breakerEnabled). This, not "is the breaker
// constructed", is what decides whether ejection acts for a request carrying no
// tenant control, so it is what a fleet-wide status surface must report.
func (r *Router) BreakerDefaultEnabled() bool { return r.breakerDefaultEnabled }

// breakerEnabled reports whether the breaker should act for THIS request: the
// breaker must be constructed (a store attached) AND the effective flag — the
// tenant control folded over the gateway default — must be on. A request with
// no tenant control uses the default, so behaviour is unchanged from before
// per-tenant controls existed.
func (r *Router) breakerEnabled(ctx context.Context) bool {
	return r.breaker != nil && r.breaker.Enabled() &&
		ControlsFrom(ctx).BreakerEnabledOr(r.breakerDefaultEnabled)
}

// breakerIsolated reports whether THIS request keys the breaker per tenant.
// Isolation defaults off (shared, fleet-wide) — there is no env default to fold
// over, it is purely a per-tenant opt-in — and needs a resolved tenant to key on.
func (r *Router) breakerIsolated(ctx context.Context) bool {
	return ControlsFrom(ctx).BreakerIsolatedOr(false) && BreakerTenantFrom(ctx) != ""
}

// breakerKeyPrefix namespaces the breaker's store keys for THIS request:
// "<tenant>/" under isolation, "" (shared) otherwise. The empty prefix keeps
// the default keyspace byte-for-byte what it was before isolation existed.
func (r *Router) breakerKeyPrefix(ctx context.Context) string {
	if r.breakerIsolated(ctx) {
		return BreakerTenantFrom(ctx) + "/"
	}
	return ""
}

// computeIsolatedEjected reads the tenant's ejected providers from the store
// once per request, so the per-candidate isProviderHealthy checks stay map
// reads. Returns nil for the shared path (which uses the fleet-wide cache) or
// when the breaker is off. Bounded by the provider count (a handful).
func (r *Router) computeIsolatedEjected(ctx context.Context) map[string]bool {
	if !r.breakerEnabled(ctx) || !r.breakerIsolated(ctx) {
		return nil
	}
	prefix := r.breakerKeyPrefix(ctx)
	ejected := make(map[string]bool, len(r.providerNames))
	for _, name := range r.providerNames {
		if st, err := r.breaker.Status(ctx, prefix+breaker.Target(name, "")); err == nil && st.State == breaker.Open {
			ejected[name] = true
		}
	}
	return ejected
}

// Breaker returns the attached breaker, or nil.
func (r *Router) Breaker() *breaker.Breaker { return r.breaker }

// refreshBreakerCache repopulates the ejection cache used by candidate
// filtering. Called on the health-check tick so the two health inputs refresh
// together.
func (r *Router) refreshBreakerCache(ctx context.Context) {
	if r.breaker == nil || !r.breaker.Enabled() {
		return
	}
	next := make(map[string]breaker.State, len(r.providerNames))
	for _, name := range r.providerNames {
		st, err := r.breaker.Status(ctx, breaker.Target(name, ""))
		if err != nil {
			continue
		}
		next[breaker.Target(name, "")] = st.State
	}
	r.ejectedMu.Lock()
	r.ejected = next
	r.ejectedMu.Unlock()
}

// RecordOutcome accounts a completed attempt against the breaker. Called by
// the server after the provider call returns, because only the caller knows
// whether the request actually succeeded — the router hands back a provider
// and never sees the result.
//
// Records at BOTH granularities: a vendor-wide outage and a single degraded
// model are different failures needing different responses, and recording only
// one of them makes the other undetectable.
//
// Returns the transitions this outcome caused — at most one per granularity —
// so the caller can put them on the request's event (see BreakerTransition).
func (r *Router) RecordOutcome(ctx context.Context, provider, model string, outcome breaker.Outcome) []BreakerTransition {
	if !r.breakerEnabled(ctx) {
		return nil
	}
	prefix := r.breakerKeyPrefix(ctx)
	br := r.breakerFor(ctx)
	var out []BreakerTransition
	if t := br.Record(ctx, prefix+breaker.Target(provider, ""), outcome); t.Changed() {
		out = append(out, r.transitionFrom(ctx, provider, "", t))
	}
	if model != "" {
		if t := br.Record(ctx, prefix+breaker.Target(provider, model), outcome); t.Changed() {
			out = append(out, r.transitionFrom(ctx, provider, model, t))
		}
	}
	return out
}

// breakerFor returns the breaker to use for this request, applying any
// resilience overrides a matched route rule resolved. Falls back to the
// gateway-wide breaker when no rule set any.
func (r *Router) breakerFor(ctx context.Context) *breaker.Breaker {
	h, b := ResilienceFrom(ctx)
	return r.breaker.Override(h, b)
}

// filterByFeatures filters providers based on required features
func (r *Router) filterByFeatures(candidates []string, req *types.ChatRequest) []string {
	if len(req.RequiredFeatures) == 0 && len(req.Tools) == 0 && len(req.Functions) == 0 {
		return candidates // No special features required
	}

	var compatible []string

	for _, name := range candidates {
		provider := r.providers[name]
		if r.supportsRequiredFeatures(provider, req) {
			compatible = append(compatible, name)
		}
	}

	return compatible
}

// supportsRequiredFeatures checks if a provider supports the required features
func (r *Router) supportsRequiredFeatures(provider providers.LLMProvider, req *types.ChatRequest) bool {
	capabilities := provider.GetCapabilities()

	// Check explicit required features
	for _, feature := range req.RequiredFeatures {
		switch feature {
		case "functions", "function_calling":
			if !capabilities.SupportsFunctions {
				return false
			}
		case "vision":
			if !capabilities.SupportsVision {
				return false
			}
		case "structured_output":
			if !capabilities.SupportsStructuredOutput {
				return false
			}
		case "streaming":
			if !capabilities.SupportsStreaming {
				return false
			}
		case "assistants":
			if !capabilities.SupportsAssistants {
				return false
			}
		case "batch":
			if !capabilities.SupportsBatch {
				return false
			}
		}
	}

	// Check if tools/functions are requested
	if len(req.Tools) > 0 || len(req.Functions) > 0 {
		if !capabilities.SupportsFunctions {
			return false
		}
	}

	// Check multimodal content
	for _, msg := range req.Messages {
		if parts, ok := msg.Content.([]types.ContentPart); ok {
			for _, part := range parts {
				if part.Type == "image_url" {
					if !capabilities.SupportsVision {
						return false
					}
				}
			}
		}
	}

	return true
}

// checkFeatureCompatibility returns feature compatibility status
func (r *Router) checkFeatureCompatibility(provider providers.LLMProvider, req *types.ChatRequest) map[string]bool {
	capabilities := provider.GetCapabilities()

	compatibility := make(map[string]bool)
	compatibility["functions"] = capabilities.SupportsFunctions
	compatibility["vision"] = capabilities.SupportsVision
	compatibility["structured_output"] = capabilities.SupportsStructuredOutput
	compatibility["streaming"] = capabilities.SupportsStreaming
	compatibility["assistants"] = capabilities.SupportsAssistants
	compatibility["batch"] = capabilities.SupportsBatch

	return compatibility
}

// buildFallbackChain creates a fallback chain for the request
func (r *Router) buildFallbackChain(ctx context.Context, primary string, req *types.ChatRequest) []string {
	candidates := r.getHealthyProviders(ctx)
	var fallbacks []string

	for _, name := range candidates {
		if name != primary {
			provider := r.providers[name]
			// A fallback keeps the request's model, so it may only go to a
			// provider that serves it.
			if r.supportsRequiredFeatures(provider, req) && providerServesModel(provider, req.Model) {
				fallbacks = append(fallbacks, name)
			}
		}
	}

	return fallbacks
}

// estimateLatency returns a latency estimate from health-check measurements
// when available, falling back to a default.
func (r *Router) estimateLatency(providerName string) time.Duration {
	r.healthMu.RLock()
	status, exists := r.healthStatus[providerName]
	r.healthMu.RUnlock()
	if exists && status.ResponseTime > 0 {
		return time.Duration(status.ResponseTime) * time.Millisecond
	}
	return 1000 * time.Millisecond
}

// updateHealthStatus performs health checks on all providers
func (r *Router) updateHealthStatus(ctx context.Context) {
	for name, provider := range r.providers {
		start := time.Now()
		err := provider.HealthCheck(ctx)
		duration := time.Since(start)

		status := &types.HealthStatus{
			LastChecked:  time.Now().Unix(),
			ResponseTime: duration.Milliseconds(),
		}

		if err != nil {
			status.Status = "unhealthy"
			status.ErrorMessage = err.Error()
			status.Reason = classifyHealthFailure(err)
			// Error, not Warn. A failed provider health check takes every model
			// that provider serves offline across both routers -- on
			// 2026-10-05 that was every Claude path in TAS, including the
			// production judge, and it logged below error level the whole time
			// (OPS-55).
			r.logger.WithError(err).
				WithField("provider", name).
				WithField("reason", status.Reason).
				Errorf("Health check failed for %s", name)
		} else {
			status.Status = "healthy"
			r.logger.WithField("provider", name).Debug("Health check passed")
		}

		// Lock only for the map write — never while HealthCheck() is in flight.
		r.healthMu.Lock()
		r.healthStatus[name] = status
		r.healthMu.Unlock()
	}
	r.refreshBreakerCache(ctx)
}

// GetHealthStatus returns the health status of all providers
func (r *Router) GetHealthStatus() map[string]*types.HealthStatus {
	r.healthMu.RLock()
	defer r.healthMu.RUnlock()
	status := make(map[string]*types.HealthStatus)
	for name, health := range r.healthStatus {
		// Create a copy to avoid external modification.
		//
		// Field-by-field, so EVERY field of types.HealthStatus must be listed
		// here or it silently reads as its zero value to every caller. Reason
		// was added for OPS-55 and missed exactly that way: the prober logged
		// reason="auth" while the metric published reason="other", because the
		// metric reads this copy. TestGetHealthStatus_CopiesEveryField guards
		// it by reflection rather than by review.
		status[name] = &types.HealthStatus{
			Status:       health.Status,
			ResponseTime: health.ResponseTime,
			LastChecked:  health.LastChecked,
			ErrorMessage: health.ErrorMessage,
			Reason:       health.Reason,
		}
	}
	return status
}

// GetCapabilities returns capabilities of all providers
func (r *Router) GetCapabilities() map[string]types.ProviderCapabilities {
	capabilities := make(map[string]types.ProviderCapabilities)
	for name, provider := range r.providers {
		capabilities[name] = provider.GetCapabilities()
	}
	return capabilities
}

// buildRoutingContext creates a basic routing context
func (r *Router) buildRoutingContext(strategy string, req *types.ChatRequest, candidates []string) RoutingContext {
	return RoutingContext{
		Strategy:            strategy,
		RequestFeatures:     r.extractRequestFeatures(req),
		ProviderHealth:      r.getProviderHealthStatuses(),
		ConsideredProviders: candidates,
		Timestamp:           time.Now(),
	}
}

// buildRoutingContextWithCosts creates routing context with cost comparison data
func (r *Router) buildRoutingContextWithCosts(strategy string, req *types.ChatRequest, candidates []string, costs map[string]float64) RoutingContext {
	context := r.buildRoutingContext(strategy, req, candidates)
	context.CostComparison = costs
	return context
}

// buildRoutingContextWithPerformance creates routing context with performance comparison data
func (r *Router) buildRoutingContextWithPerformance(strategy string, req *types.ChatRequest, candidates []string, performance map[string]time.Duration) RoutingContext {
	context := r.buildRoutingContext(strategy, req, candidates)
	context.PerformanceComparison = performance
	return context
}

// extractRequestFeatures extracts features from the request that influence routing
func (r *Router) extractRequestFeatures(req *types.ChatRequest) []string {
	var features []string

	// Add explicit required features
	features = append(features, req.RequiredFeatures...)

	// Detect implicit features
	if len(req.Tools) > 0 || len(req.Functions) > 0 {
		features = append(features, "function_calling")
	}

	if req.Stream {
		features = append(features, "streaming")
	}

	if req.ResponseFormat != nil {
		features = append(features, "structured_output")
	}

	// Check for vision requirements in messages
	for _, msg := range req.Messages {
		if parts, ok := msg.Content.([]types.ContentPart); ok {
			for _, part := range parts {
				if part.Type == "image_url" {
					features = append(features, "vision")
					break
				}
			}
		}
	}

	return features
}

// getProviderHealthStatuses returns current health status of all providers
func (r *Router) getProviderHealthStatuses() map[string]string {
	r.healthMu.RLock()
	defer r.healthMu.RUnlock()
	healthStatuses := make(map[string]string)
	for name, status := range r.healthStatus {
		healthStatuses[name] = status.Status
	}
	return healthStatuses
}

// routeWithPin honours a context-pinned provider when one is set, usable and
// healthy; otherwise it falls back to the configured strategy.
//
// The fall-through is deliberate and interim — see the call site. When a pin is
// not honoured the reason is written into the decision's Reasoning so the event
// explains itself rather than silently routing elsewhere.
func (r *Router) routeWithPin(ctx context.Context, req *types.ChatRequest, strategy RoutingStrategy) (*RoutingDecision, providers.LLMProvider, error) {
	pin := PinnedProviderFrom(ctx)
	chain := ChainFrom(ctx)

	if pin == "" {
		return r.constrainedStrategy(ctx, req, strategy, chain)
	}

	// A tenant's declared constraints bind at RUN time, not only at write
	// time. Constraints are validated when a rule is saved, but they can be
	// tightened afterwards — and the moment a tenant declares a vendor
	// forbidden, traffic must stop reaching it, including through rules
	// written before the declaration. Enforcing only at write time would leave
	// every pre-existing rule as a standing exception, which is precisely the
	// gap a compliance control cannot have.
	if ok, why := r.allowedBy(chain, pin, req.Model); !ok {
		return r.escapePin(ctx, req, strategy, chain, "pinned provider "+pin+" is not allowed: "+why)
	}

	prov, ok := r.providers[pin]
	if !ok {
		return r.escapePin(ctx, req, strategy, chain, "pinned provider "+pin+" is not configured")
	}
	if !r.isProviderHealthy(ctx, pin) {
		return r.escapePin(ctx, req, strategy, chain, "pinned provider "+pin+" unhealthy")
	}
	// The third way a pin can be unusable: the provider is configured and
	// healthy but does not serve the requested model. provider_override is set
	// independently of model, so a rule can pin a vendor for traffic whose model
	// it cannot answer — and without this check the request routed anyway and
	// surfaced as an opaque upstream 404 → 500 (#151). Degrade like the other
	// two cases so the reason is on the decision, not lost in a bare 500.
	if !providerServesModel(prov, req.Model) {
		return r.escapePin(ctx, req, strategy, chain,
			"pinned provider "+pin+" does not serve model "+req.Model)
	}

	costEst, err := prov.EstimateCost(req)
	dec := &RoutingDecision{
		SelectedProvider: pin,
		Reasoning:        []string{"pinned by route rule: " + pin},
	}
	if err == nil && costEst != nil {
		dec.EstimatedCost = costEst.TotalCost
	}
	return dec, prov, nil
}

// admitOrReselect asks the breaker whether the chosen target may receive this
// request, and picks another provider when it may not.
//
// When the breaker denies and NO alternative exists, the request proceeds
// anyway and says so in the reasoning. That is deliberate: ejection exists to
// shift traffic away from a bad target, and with nowhere to shift it, refusing
// every request is strictly worse than trying a provider that may have
// recovered. Ejection protects a system that has somewhere else to go; it is
// not a kill switch. Once ordered fallback chains land (step 3) the "nowhere
// to go" case becomes rare and this can harden.
func (r *Router) admitOrReselect(ctx context.Context, req *types.ChatRequest, decision *RoutingDecision, provider providers.LLMProvider, strategy RoutingStrategy) (*RoutingDecision, providers.LLMProvider) {
	if !r.breakerEnabled(ctx) || decision == nil {
		return decision, provider
	}
	// A matched route rule may tighten or loosen the thresholds for THIS
	// request. The counters stay shared — see Breaker.Override.
	br := r.breakerFor(ctx)
	target := r.breakerKeyPrefix(ctx) + breaker.Target(decision.SelectedProvider, req.Model)
	ok, state := br.Admit(ctx, target)
	if ok {
		if state == breaker.HalfOpen {
			decision.Reasoning = append(decision.Reasoning,
				"breaker half-open: this request is the single recovery probe for "+target)
		}
		return decision, provider
	}

	// Denied. Look for any other healthy provider. Refused alternatives are
	// noted after the primary, so the event lists the target routing wanted
	// first.
	var refused []string
	var refusedState []breaker.State
	noteRefused := func() {
		for i, n := range refused {
			r.noteBreakerSkip(ctx, n, req.Model, refusedState[i])
		}
	}
	for _, name := range r.providerNames {
		if name == decision.SelectedProvider || !r.isProviderHealthy(ctx, name) {
			continue
		}
		alt, exists := r.providers[name]
		// The reselected provider is sent the request's model unchanged, so
		// it must serve it; any other alternative would 404 and the event
		// would claim a move that never served (AIQG-149).
		if !exists || !providerServesModel(alt, req.Model) {
			continue
		}
		if admitted, st := br.Admit(ctx, r.breakerKeyPrefix(ctx)+breaker.Target(name, req.Model)); !admitted {
			refused, refusedState = append(refused, name), append(refusedState, st)
			continue
		}
		// Recorded only now that the request really goes elsewhere: with no
		// alternative it proceeds to the ejected target, which is then not a
		// skip at all.
		r.noteBreakerSkip(ctx, decision.SelectedProvider, req.Model, state)
		noteRefused()
		r.logger.WithFields(logrus.Fields{
			"ejected": decision.SelectedProvider,
			"chosen":  name,
		}).Warn("Breaker ejected the selected provider; routed to an alternative")
		out := &RoutingDecision{
			SelectedProvider: name,
			SelectedModel:    decision.SelectedModel,
			ChainPosition:    decision.ChainPosition,
			EstimatedCost:    decision.EstimatedCost,
			IntendedProvider: decision.IntendedProvider,
			Reasoning: append(decision.Reasoning,
				"breaker ejected "+decision.SelectedProvider+"; routed to "+name+"/"+req.Model),
		}
		out.divertedFrom(decision.SelectedProvider)
		return out, alt
	}

	noteRefused()
	r.logger.WithField("provider", decision.SelectedProvider).
		Warn("Breaker ejected the selected provider but no alternative is available; proceeding")
	decision.Reasoning = append(decision.Reasoning,
		"breaker ejected "+decision.SelectedProvider+" but no alternative was available; proceeded anyway")
	return decision, provider
}

// escapePin handles a pin that cannot be honoured.
//
// This is the resolution of routing-decision.md open question 2 — is
// provider_override a hard pin or a preference? The answer is now: a pin,
// whose ONLY sanctioned escape is the fallback chain.
//
// When a chain exists, an unusable pin starts at tier 1. That is a real pin:
// the request goes where the operator said it may go, in the order they chose,
// and nowhere else.
//
// When NO chain exists the request still falls through to the configured
// strategy, and that residue is deliberate rather than an oversight. Failing
// outright would turn a momentary provider blip into a tenant outage for every
// rule that has not yet configured failover — punishing operators for not
// having adopted a feature that shipped minutes ago. The escape is recorded on
// the decision either way, so a pin that was not honoured is always visible on
// the event rather than inferred. As chains become the norm this branch should
// narrow to nothing, and can then be made an error.
func (r *Router) escapePin(ctx context.Context, req *types.ChatRequest, strategy RoutingStrategy, chain *Chain, why string) (*RoutingDecision, providers.LLMProvider, error) {
	if chain.Configured() {
		if prov, tier, ok := r.Tier(chain, 1); ok {
			r.logger.WithFields(logrus.Fields{"reason": why, "tier": tier.Provider + "/" + tier.Model}).
				Warn("Pin not honoured; entering the fallback chain")
			// The tier's MODEL travels with its provider (AIQG-149). Route
			// rewrites req.Model from SelectedModel; before that, the caller's
			// model went to the tier's provider, which 404'd while this reason
			// claimed the request had moved.
			dec := &RoutingDecision{
				SelectedProvider: tier.Provider,
				SelectedModel:    tier.Model,
				ChainPosition:    tier.Position,
				Reasoning: []string{why + "; entered fallback chain at tier " + strconv.Itoa(tier.Position) +
					" (" + tier.Provider + "/" + tier.Model + ")"},
			}
			dec.divertedFrom(PinnedProviderFrom(ctx))
			return dec, prov, nil
		}
	}
	dec, prov, err := r.routeByStrategyNoting(ctx, req, strategy, why+"; no usable fallback chain, so used "+string(strategy))
	if dec != nil && dec.SelectedProvider != PinnedProviderFrom(ctx) {
		dec.divertedFrom(PinnedProviderFrom(ctx))
	}
	return dec, prov, err
}

// constrainedStrategy runs normal selection and then refuses a denied
// provider, because a tenant's constraints must bind however the provider was
// chosen — not only when a rule named it explicitly.
func (r *Router) constrainedStrategy(ctx context.Context, req *types.ChatRequest, strategy RoutingStrategy, chain *Chain) (*RoutingDecision, providers.LLMProvider, error) {
	dec, prov, err := r.routeByStrategy(ctx, req, strategy)
	if err != nil || dec == nil {
		return dec, prov, err
	}
	model := req.Model
	if dec.SelectedModel != "" {
		model = dec.SelectedModel
	}
	ok, why := r.allowedBy(chain, dec.SelectedProvider, model)
	if ok {
		return dec, prov, err
	}
	denied := dec.SelectedProvider
	for _, name := range r.providerNames {
		if name == denied || !r.isProviderHealthy(ctx, name) {
			continue
		}
		if alt, _ := r.allowedBy(chain, name, req.Model); !alt {
			continue
		}
		// No model rewrite exists on this path, so the replacement must serve
		// the request's model as-is; one that cannot would 404 (AIQG-149).
		if alt, ok := r.providers[name]; ok && providerServesModel(alt, req.Model) {
			out := &RoutingDecision{
				SelectedProvider: name,
				EstimatedCost:    dec.EstimatedCost,
				Reasoning:        append(dec.Reasoning, "strategy chose "+denied+", which is not allowed ("+why+"); used "+name),
			}
			out.divertedFrom(denied)
			return out, alt, nil
		}
	}
	// Nothing permitted. Unlike an ejection — where proceeding is better than
	// refusing, because the target may have recovered — a constraint says this
	// vendor must never be used. Serving anyway would be the breach the
	// constraint exists to prevent, so this fails.
	return nil, nil, NotAllowed(fmt.Sprintf("strategy selected %s, which is not allowed (%s), and no other provider that serves %s is", denied, why, req.Model))
}

// routeByStrategyNoting routes normally but records why the pin was ignored.
//
// It goes through constrainedStrategy: the pin was usually escaped BECAUSE it
// was not allowed, and plain strategy selection could pick the same provider
// straight back.
func (r *Router) routeByStrategyNoting(ctx context.Context, req *types.ChatRequest, strategy RoutingStrategy, note string) (*RoutingDecision, providers.LLMProvider, error) {
	dec, prov, err := r.constrainedStrategy(ctx, req, strategy, ChainFrom(ctx))
	if err == nil && dec != nil {
		dec.Reasoning = append(dec.Reasoning, note)
	}
	return dec, prov, err
}
