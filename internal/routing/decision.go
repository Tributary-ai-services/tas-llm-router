package routing

import (
	"time"
)

// RoutingDecision contains information about a routing decision
type RoutingDecision struct {
	// The selected provider name
	SelectedProvider string `json:"selected_provider"`

	// Human-readable reasoning for the decision
	Reasoning []string `json:"reasoning"`

	// Cost and performance estimates
	EstimatedCost    float64       `json:"estimated_cost"`
	EstimatedLatency time.Duration `json:"estimated_latency"`

	// Feature compatibility matrix
	FeatureCompatibility map[string]bool `json:"feature_compatibility"`

	// Fallback providers that could handle this request
	FallbackChain []string `json:"fallback_chain"`

	// Additional routing context
	RoutingContext RoutingContext `json:"routing_context"`

	// SelectedModel is the model the selected provider must be sent, when it
	// differs from the request's. Set when selection entered a route rule's
	// fallback chain (escapePin): a tier names its own model, and sending the
	// caller's model to the tier's provider is the AIQG-149 bug — the provider
	// 404s while the routing reason says the request moved. Route rewrites
	// req.Model from it. Empty = the request's model.
	SelectedModel string `json:"selected_model,omitempty"`

	// ChainPosition is the 1-based fallback-chain tier the selection already
	// entered (0 = none), so a later failure resumes the walk after it rather
	// than retrying the same tier.
	ChainPosition int `json:"-"`

	// IntendedProvider is the provider routing wanted before something moved
	// the request elsewhere — an unusable pin, a denied vendor, an open
	// breaker, or affinity. Empty when the request goes where it was aimed. A
	// customer's per-request key was sent for THIS provider and must never be
	// handed to the one the request was moved to (#291).
	IntendedProvider string `json:"-"`
}

// divertedFrom records that the request is leaving provider for another, unless
// an earlier step already recorded where it was first aimed.
func (d *RoutingDecision) divertedFrom(provider string) {
	if d != nil && d.IntendedProvider == "" && provider != "" {
		d.IntendedProvider = provider
	}
}

// RoutingContext contains additional context about the routing decision
type RoutingContext struct {
	// Strategy used for routing
	Strategy string `json:"strategy"`

	// Request features that influenced routing
	RequestFeatures []string `json:"request_features"`

	// Provider health scores at time of routing
	ProviderHealth map[string]string `json:"provider_health"`

	// Alternative providers that were considered
	ConsideredProviders []string `json:"considered_providers"`

	// Routing decision timestamp
	Timestamp time.Time `json:"timestamp"`

	// Cost comparison data
	CostComparison map[string]float64 `json:"cost_comparison,omitempty"`

	// Performance comparison data
	PerformanceComparison map[string]time.Duration `json:"performance_comparison,omitempty"`
}
