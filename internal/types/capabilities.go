package types

import "time"

// Provider capabilities and configuration
type ProviderCapabilities struct {
	ProviderName string `json:"provider_name"`
	// ProviderKind is the wire protocol ("openai" | "anthropic"). The name
	// is the vendor's identity; the kind is only which API it speaks.
	ProviderKind string `json:"provider_kind,omitempty"`
	// DisplayName is the human label from the provider entry, if any.
	DisplayName               string        `json:"display_name,omitempty"`
	SupportedModels           []ModelInfo   `json:"supported_models"`
	SupportsFunctions         bool          `json:"supports_functions"`
	SupportsParallelFunctions bool          `json:"supports_parallel_functions"`
	SupportsVision            bool          `json:"supports_vision"`
	SupportsStructuredOutput  bool          `json:"supports_structured_output"`
	SupportsStreaming         bool          `json:"supports_streaming"`
	SupportsAssistants        bool          `json:"supports_assistants"`
	SupportsBatch             bool          `json:"supports_batch"`
	MaxContextWindow          int           `json:"max_context_window"`
	SupportedImageFormats     []string      `json:"supported_image_formats"`
	CostPer1KTokens           CostStructure `json:"cost_per_1k_tokens"`

	// Provider-specific capabilities
	OpenAISpecific    *OpenAICapabilities    `json:"openai_specific,omitempty"`
	AnthropicSpecific *AnthropicCapabilities `json:"anthropic_specific,omitempty"`
}

type ModelInfo struct {
	Name               string `json:"name" yaml:"name"`
	DisplayName        string `json:"display_name" yaml:"display_name"`
	MaxContextWindow   int    `json:"max_context_window" yaml:"max_context_window"`
	MaxOutputTokens    int    `json:"max_output_tokens" yaml:"max_output_tokens"`
	SupportsFunctions  bool   `json:"supports_functions" yaml:"supports_functions"`
	SupportsVision     bool   `json:"supports_vision" yaml:"supports_vision"`
	SupportsStructured bool   `json:"supports_structured_output" yaml:"supports_structured_output"`

	// RestrictedParams marks models whose vendor refuses the classic sampling
	// parameters. BOTH vendors have such a generation, and the restricted set
	// differs, so each provider applies its own rules off this one flag.
	// Measured 2026-10-06, one parameter at a time against each vendor:
	//
	//	OpenAI (gpt-5/5.x/6, o1, o3, o3-mini, o4-mini):
	//	  max_tokens -> 400, use max_completion_tokens
	//	  top_p, frequency_penalty, presence_penalty, stop -> 400 unsupported
	//	  temperature -> only the default 1; seed is fine
	//
	//	Anthropic (opus-4-7/4-8/5/5-5, sonnet-5/5-5, fable-5/5-1):
	//	  temperature, top_p, top_k -> 400 "deprecated for this model"
	//	  stop_sequences and max_tokens -> fine (unlike OpenAI)
	//
	// DECLARED here rather than inferred from the model name: a prefix rule is
	// a guess that silently mis-handles the next family either vendor ships,
	// and this catalog is generated from one table so declaring it is free. An
	// unknown model falls back to the classic set, which is the pre-RT-5
	// behaviour and so cannot regress a model that works today. See RT-5.
	RestrictedParams bool    `json:"restricted_params,omitempty" yaml:"restricted_params"`
	InputCostPer1K   float64 `json:"input_cost_per_1k" yaml:"input_cost_per_1k"`
	OutputCostPer1K  float64 `json:"output_cost_per_1k" yaml:"output_cost_per_1k"`
	// Unpriced marks a model from a named provider entry that declares no
	// price. Set by config resolution, never from YAML: zero cost fields are
	// ambiguous (free vs. unknown), so a price must be declared explicitly.
	Unpriced bool `json:"unpriced,omitempty" yaml:"-"`

	// Provider-specific model info
	ProviderModelID string   `json:"provider_model_id,omitempty" yaml:"provider_model_id"`
	Tags            []string `json:"tags,omitempty" yaml:"tags"`

	// Dynamic model-registry fields (Phase 1, issue #2). All omitempty and
	// additive, so a statically-configured ModelInfo that never touches the
	// registry is unchanged: an empty Status is treated as active (see
	// ModelInfo.IsActive), and the rest default to their zero values.
	Status           ModelStatus `json:"status,omitempty" yaml:"status"`
	LastValidated    time.Time   `json:"last_validated,omitzero" yaml:"last_validated"`
	DeprecationDate  *time.Time  `json:"deprecation_date,omitempty" yaml:"deprecation_date"`
	ReplacementModel string      `json:"replacement_model,omitempty" yaml:"replacement_model"`
	Aliases          []string    `json:"aliases,omitempty" yaml:"aliases"`
}

// ModelStatus is a model's availability in the dynamic registry.
type ModelStatus string

const (
	// ModelStatusActive is serviceable now. An empty status is treated as
	// active so statically-configured models need no migration.
	ModelStatusActive ModelStatus = "active"
	// ModelStatusDeprecated still answers but should be migrated off — the
	// registry can surface a ReplacementModel.
	ModelStatusDeprecated ModelStatus = "deprecated"
	// ModelStatusUnavailable no longer answers (removed by the vendor); routing
	// must not select it.
	ModelStatusUnavailable ModelStatus = "unavailable"
)

// IsActive reports whether the model may serve traffic. An empty status counts
// as active — the migration-free default for statically-configured models.
func (m ModelInfo) IsActive() bool {
	return m.Status == "" || m.Status == ModelStatusActive
}

type CostStructure struct {
	InputCostPer1K  float64 `json:"input_cost_per_1k"`
	OutputCostPer1K float64 `json:"output_cost_per_1k"`
	Currency        string  `json:"currency"`
	// Unpriced marks a provider-level price that is not known (AIQG-137): a
	// configured provider with a model whose price was never declared. Zero
	// rates alone are ambiguous (free vs. unknown). Omitted when false, so the
	// built-in cards serialize exactly as before.
	Unpriced bool `json:"unpriced,omitempty"`
}

// Provider-specific capabilities
type OpenAICapabilities struct {
	SupportsJSONSchema        bool     `json:"supports_json_schema"`
	SupportsStrictMode        bool     `json:"supports_strict_mode"`
	SupportsLogProbs          bool     `json:"supports_log_probs"`
	SupportsSeed              bool     `json:"supports_seed"`
	SupportsSystemFingerprint bool     `json:"supports_system_fingerprint"`
	SupportsParallelFunctions bool     `json:"supports_parallel_functions"`
	MaxFunctionCalls          int      `json:"max_function_calls"`
	SupportedResponseFormats  []string `json:"supported_response_formats"`
}

type AnthropicCapabilities struct {
	SupportsSystemMessages bool     `json:"supports_system_messages"`
	MaxSystemMessageLength int      `json:"max_system_message_length"`
	SupportsStopSequences  bool     `json:"supports_stop_sequences"`
	SupportsToolUse        bool     `json:"supports_tool_use"`
	MaxToolCalls           int      `json:"max_tool_calls"`
	SupportedStopSequences []string `json:"supported_stop_sequences"`
}

// Health check types
type HealthStatus struct {
	Status       string `json:"status"` // "healthy", "degraded", "unhealthy"
	ResponseTime int64  `json:"response_time_ms"`
	LastChecked  int64  `json:"last_checked"`
	ErrorMessage string `json:"error_message,omitempty"`
	// Reason is the CLASSIFIED cause of an unhealthy status, from a closed set
	// (credit_exhausted, auth, rate_limited, vendor_unavailable, network,
	// other). Empty when healthy.
	//
	// Separate from ErrorMessage because the two have different audiences and
	// different safety: the message is vendor prose carrying request ids and
	// our account's billing state and stays in logs, while the reason is safe
	// to put on a Prometheus label and in a caller-facing 503 (OPS-55).
	Reason string `json:"reason,omitempty"`
}

// Routing configuration
type RoutingStrategy struct {
	Type               string             `json:"type"` // "cost_optimized", "performance", "round_robin", "weighted"
	Weights            map[string]float64 `json:"weights,omitempty"`
	CostThreshold      float64            `json:"cost_threshold,omitempty"`
	LatencyThreshold   int64              `json:"latency_threshold_ms,omitempty"`
	FailoverEnabled    bool               `json:"failover_enabled"`
	HealthCheckEnabled bool               `json:"health_check_enabled"`
}
