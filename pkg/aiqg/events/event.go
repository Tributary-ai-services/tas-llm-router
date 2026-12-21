// Package events defines the AIQG request/response event schema and its
// CloudEvents 1.0 envelope. Per build-vs-reuse §1 placement decision,
// AIQG-specific code lives in pkg/aiqg/* inside tas-llm-router (not in
// a separate repo).
//
// Two event types are emitted per AIQG request:
//   - RequestEnvelope (type=com.tas.aiqg.request.v1) — captured at
//     request open / first inspection.
//   - ResponseEnvelope (type=com.tas.aiqg.response.v1) — captured at
//     response close. Carries the timing snapshot, outcome, CLEAR scores
//     (when scored), and the back-reference to its paired request_event_id.
//
// MVP scope: the gateway emits both events at response-close in a single
// defer (atomic from the request-handler's perspective). Spark/consumers
// pair them by request_event_id. Future slice may split emission across
// the request lifecycle if the consumer side justifies it.
//
// Fields the gateway can populate at MVP today are concrete types. Fields
// that depend on still-unmerged slices (token resolution → tenant_id,
// routing decisions → vendor/model, scorer → clear_*) are pointer types so
// downstream consumers can distinguish "not yet computed" from "computed
// as zero." The schema mirrors aether-shared/data-models/aiqg/
// {request,response}-event.md.
package events

import (
	"time"

	workload "github.com/Tributary-ai-services/aether-shared/go-aiqg-workload"

	"github.com/tributary-ai/llm-router-waf/internal/instrumentation"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

// CloudEvents 1.0 type identifiers. Bump the suffix when the data shape
// changes in a breaking way; non-breaking additions don't require a bump
// (consumers ignore unknown fields).
const (
	TypeRequest  = "com.tas.aiqg.request.v1"
	TypeResponse = "com.tas.aiqg.response.v1"

	SpecVersion     = "1.0"
	DataContentType = "application/json"

	// Source URI matches Gatekeeper's urn:tas:service:<name> scheme so
	// every TAS service that emits CloudEvents shares one URI namespace.
	Source = "urn:tas:service:tas-llm-router"
)

// RequestEnvelope wraps a RequestEvent in a CloudEvents 1.0 envelope.
// Marshalled JSON matches the structured-mode binding (§3.5 of the
// CloudEvents 1.0 spec).
type RequestEnvelope struct {
	SpecVersion     string       `json:"specversion"`
	Type            string       `json:"type"`
	Source          string       `json:"source"`
	ID              string       `json:"id"`
	Time            time.Time    `json:"time"`
	Subject         string       `json:"subject,omitempty"`
	DataContentType string       `json:"datacontenttype"`
	Data            RequestEvent `json:"data"`
}

// ResponseEnvelope wraps a ResponseEvent in a CloudEvents 1.0 envelope.
type ResponseEnvelope struct {
	SpecVersion     string        `json:"specversion"`
	Type            string        `json:"type"`
	Source          string        `json:"source"`
	ID              string        `json:"id"`
	Time            time.Time     `json:"time"`
	Subject         string        `json:"subject,omitempty"`
	DataContentType string        `json:"datacontenttype"`
	Data            ResponseEvent `json:"data"`
}

// RequestEvent mirrors aether-shared/data-models/aiqg/request-event.md §2.1.
// Only fields populatable from the gateway today are concrete; the rest
// are optional and omitted from JSON when unset.
type RequestEvent struct {
	// Identity & linkage
	RequestEventID string `json:"request_event_id"`
	TenantID       string `json:"tenant_id,omitempty"`         // filled by token-resolver slice
	AIQGAccountID  string `json:"aiqg_account_id,omitempty"`   // filled by token-resolver slice
	TASAuthTokenID string `json:"tas_auth_token_id,omitempty"` // filled by token-resolver slice

	// Request basics (populatable today)
	ReceivedAt      time.Time `json:"received_at"`
	Endpoint        string    `json:"endpoint"`
	Method          string    `json:"method"`
	SourceIP        string    `json:"source_ip,omitempty"`
	SourceApp       string    `json:"source_app,omitempty"`
	ClientRequestID string    `json:"client_request_id,omitempty"`
	Region          string    `json:"region,omitempty"`

	// Routing (filled by router slice). Vendor/Model name the call that
	// SERVED; a fallback restamps them.
	Vendor    string `json:"vendor,omitempty"`
	Model     string `json:"model,omitempty"`
	Streaming bool   `json:"streaming"`

	// What was asked for (AIQG-139): the request body's model, before any
	// experiment override or fallback, and the provider routing chose for the
	// first attempt. Differ from Vendor/Model exactly when something else
	// served — which a same-provider chain hop otherwise erases.
	RequestedModel  string `json:"requested_model,omitempty"`
	RequestedVendor string `json:"requested_vendor,omitempty"`

	// Mode
	IsAIQGMode bool `json:"is_aiqg_mode"`

	// Headers reflected
	DryRun        bool     `json:"dry_run"`
	TraceReturned bool     `json:"trace_returned"`
	Workflow      string   `json:"workflow,omitempty"`
	PolicyNames   []string `json:"policy_names,omitempty"`
	PolicyBundle  string   `json:"policy_bundle,omitempty"`

	// Correlation to response (always populated when emitted as a pair)
	CorrelatedResponseEventID string `json:"correlated_response_event_id,omitempty"`

	// Versioning
	ScoringVersion string `json:"scoring_version"`
	GatewayVersion string `json:"gateway_version"`
	LifecycleState string `json:"lifecycle_state"`

	// Identity attribution (additive) — see AgentContext.
	AgentContext *AgentContext `json:"agent_context,omitempty"`

	// SDLC mode A turn-start flags (additive) — see SDLCTurnStart. Nil
	// unless mode A is enabled globally AND for this tenant AND the request
	// starts a human turn.
	SDLCTurnStart *SDLCTurnStart `json:"sdlc_turn_start,omitempty"`

	// Labels are the caller's TAS-Labels pairs, a flat string→string object.
	Labels map[string]string `json:"labels,omitempty"`
}

// AgentContext is the self-asserted identity attribution for a request:
// the cross-app user/agent/flow keys lifted from the W3C `baggage` and
// TAS-Agent-* / `traceparent` headers, plus the AIQG token for the
// principal tier. Additive and optional — nil when nothing resolved.
// See docs/AIQG-AGENT-FLOW-ATTRIBUTION.md. The emitter promotes the
// non-empty fields to top-level Loki labels so dashboards can group by
// user_id / agent_id / flow_id without parsing the payload.
type AgentContext struct {
	AgentID        string `json:"agent_id,omitempty"`        // TAS-Agent-Id
	AgentName      string `json:"agent_name,omitempty"`      // TAS-Agent-Name
	AgentVersion   string `json:"agent_version,omitempty"`   // TAS-Agent-Version
	UserID         string `json:"user_id,omitempty"`         // baggage user.id (pseudonymous)
	ConversationID string `json:"conversation_id,omitempty"` // TAS-Conversation-Id or baggage session.id
	FlowID         string `json:"flow_id,omitempty"`         // TAS-Flow-Id or traceparent trace-id
	PrincipalID    string `json:"principal_id,omitempty"`    // AIQG token source_app / token id
	ClientIP       string `json:"client_ip,omitempty"`       // gated client IP (raw/truncated/off per ip_capture_mode)
	IdentitySource string `json:"identity_source,omitempty"` // baggage|asserted|otel|trace|linked|fingerprinted|principal|transport|unattributed

	// Flow-step topology (the `linked` tier, docs/AIQG-AGENT-FLOW-ATTRIBUTION.md
	// §A). StepID is this event's step (= response_event_id). ParentStepID and
	// the linked FlowID are set when this request echoed a tool_call_id we
	// served — proving it's the next step of that flow. FlowStepSeq is the
	// 1-based order within the flow (0 = unknown).
	StepID       string `json:"step_id,omitempty"`
	ParentStepID string `json:"parent_step_id,omitempty"`
	FlowStepSeq  int    `json:"flow_step_seq,omitempty"`

	// AgentSurrogateID is the inferred agent-type fingerprint (the
	// `fingerprinted` tier, docs/AIQG-AGENT-FLOW-ATTRIBUTION.md §B): a
	// per-(tenant, principal) hash of the request's toolset + config tuple.
	// Programmatic callers leak a stable identity through the tools they
	// declare and the sampling config they pin, even with zero headers.
	// Always set when the request carries a fingerprintable structure
	// (tools / response_format / stop), so an asserted-vs-inferred mismatch
	// can be surfaced (§E). When no stronger tier resolved, it also fills
	// AgentID and IdentitySource becomes "fingerprinted".
	AgentSurrogateID string `json:"agent_surrogate_id,omitempty"`

	// Attribution drift (Axis-1, Plan #8 Phase 2 — classification-drift.md §3).
	// Declared-vs-inferred cross-source comparison, recorded even when one side
	// wins the ladder (the disagreement is the product). All additive/omitempty.
	//   AgentDeclared — declared agent id (OTel gen_ai.agent.id or TAS-Agent-Id)
	//   AgentInferred — the fingerprinted surrogate (always computed when derivable)
	//   AgentDrift    — *bool tri-state: true iff a declared agent is present AND
	//                   the gateway attributed a different agent via a
	//                   stronger-than-fingerprint tier; nil = no declared signal
	//   DriftSource   — which declared channel drove the comparison: otel|tas_asserted|none
	AgentDeclared string `json:"agent_declared,omitempty"`
	AgentInferred string `json:"agent_inferred,omitempty"`
	AgentDrift    *bool  `json:"agent_drift,omitempty"`
	DriftSource   string `json:"drift_source,omitempty"`
}

// ResponseEvent mirrors aether-shared/data-models/aiqg/response-event.md §2.2.
type ResponseEvent struct {
	// Identity & linkage
	ResponseEventID string `json:"response_event_id"`
	RequestEventID  string `json:"request_event_id"`
	TenantID        string `json:"tenant_id,omitempty"`
	AIQGAccountID   string `json:"aiqg_account_id,omitempty"`
	// Plan #22 P1: which token authenticated the request, and whose it is.
	// On the request event too, but the aggregator reads response events
	// only, so they are stamped here (response-event.md 1.2.0).
	TASAuthTokenID string `json:"tas_auth_token_id,omitempty"`
	TokenOwnerSub  string `json:"token_owner_sub,omitempty"`

	// Routing attribution — denormalized from the request's routing
	// decision so the response event is self-describing: per-vendor and
	// per-model cost/token dashboards read these directly off the
	// response stream, and they survive a lost request event (see
	// response-event.md KI-2). Same values as the paired RequestEvent.
	Vendor    string `json:"vendor,omitempty"`
	Model     string `json:"model,omitempty"`
	Workflow  string `json:"workflow,omitempty"`   // CLEAR workflow_type — denormalized so the response stream carries the type dimension for per-type rollups (TimescaleDB)
	SourceApp string `json:"source_app,omitempty"` // calling app — denormalized like vendor/model/workflow so the response stream carries the source dimension

	// Labels are the caller's TAS-Labels pairs (flat string→string), stored
	// by the aggregator at raw->'data'->'labels'. Own namespace: a label
	// never overwrites a built-in field.
	Labels map[string]string `json:"labels,omitempty"`

	// Classification drift (Axis-1, Plan #8 Phase 2 — classification-drift.md §3).
	// `Workflow` above is the EFFECTIVE type (precedence winner); these record the
	// declared and inferred inputs so declared-vs-inferred disagreement is queryable.
	//   WorkflowDeclared   — declared type (TAS-Workflow assertion or mapped OTel op-name); "" when none/fallthrough
	//   WorkflowDeclaredOp — raw gen_ai.operation.name as received (kept even on fallthrough)
	//   WorkflowInferred   — heuristic Classify() result (always computed)
	//   WorkflowDrift      — *bool tri-state: true iff declared and inferred both present and differ; nil = no declared signal
	//   OTelMapVersion     — version of the op-name→workflow map (interpret historical drift)
	WorkflowDeclared   string `json:"workflow_declared,omitempty"`
	WorkflowDeclaredOp string `json:"workflow_declared_op,omitempty"`
	WorkflowInferred   string `json:"workflow_inferred,omitempty"`
	WorkflowDrift      *bool  `json:"workflow_drift,omitempty"`
	OTelMapVersion     string `json:"otel_map_version,omitempty"`

	// Experiment attribution (Phase D). Set when an experiment claimed this
	// request (dry_run or running); the Spark scope_type='experiment_variant'
	// rollup keys per-variant metrics off these. Empty for untouched traffic.
	ExperimentID      string `json:"experiment_id,omitempty"`
	ExperimentVariant string `json:"experiment_variant,omitempty"`

	// Outcome
	CompleteAt      time.Time `json:"complete_at"`
	Status          string    `json:"status"` // success | vendor_error | gateway_error | policy_blocked | client_disconnect | timeout
	HTTPStatus      int       `json:"http_status"`
	FinishReason    string    `json:"finish_reason,omitempty"`
	VendorRequestID string    `json:"vendor_request_id,omitempty"`

	// Prompt-cache control (docs/AIQG-PROMPT-CACHE-CONTROL.md). Both describe
	// the OUTCOME, not the intent: Mode is what was actually applied, and
	// Breakpoints is how many actually reached the vendor.
	//
	// Breakpoints is the field that matters. A route whose operator believes
	// caching is on while every request carries zero breakpoints is the exact
	// silent failure this feature exists to end — it produces no error and no
	// cache reads, just full price — and it is invisible unless the count is
	// recorded per request.
	PromptCacheMode        string `json:"prompt_cache_mode,omitempty"`
	PromptCacheBreakpoints int    `json:"prompt_cache_breakpoints,omitempty"`
	// PromptCacheTTL is the cache-write TTL that reached the vendor ("1h",
	// "5m", or absent when no breakpoint named one). Promoted, not merely
	// carried: it is the one field that explains why a cache_creation cost is
	// 2x rather than 1.25x, and a cost nobody can explain is the defect this
	// whole line of work exists to end.
	PromptCacheTTL string `json:"prompt_cache_ttl,omitempty"`
	// The vendor's own account of a refusal. Present only on failure.
	// UpstreamStatus is what the VENDOR returned, deliberately separate from
	// HTTPStatus (what we returned to the caller): a deterministic vendor 400
	// surfaced as our 500 is precisely the confusion AIQG-50 records, and
	// keeping both lets a reader see the translation rather than guess at it.
	UpstreamStatus int    `json:"upstream_status,omitempty"`
	ErrorType      string `json:"error_type,omitempty"`
	ErrorMessage   string `json:"error_message,omitempty"`

	// Provider affinity (routing-decision.md §5.5). AffinityEpoch identifies
	// the span over which the vendor cache can stay warm; AffinityReason says
	// why affinity did not hold, which is the actionable half — an edited
	// system prompt and an idle gap look identical in a hit-rate chart and
	// call for opposite responses.
	// Synthetic marks traffic that is not real customer usage — probes, smoke
	// tests, demo generators. It exists because measurement-driven routing is
	// only as good as the events behind it: measured over 30 days, every
	// gpt-4o-mini event in production came from gateway verification probes
	// averaging three output tokens against a real ~48, which would have
	// priced the model ~16x cheaper than reality.
	//
	// SyntheticReason distinguishes traffic that DECLARED itself from traffic
	// matched by the interim source-app denylist, so the denylist's
	// contribution can be watched as it shrinks.
	Synthetic       bool   `json:"synthetic,omitempty"`
	SyntheticReason string `json:"synthetic_reason,omitempty"`

	// SignalsExcluded records candidates a quality gate removed, each with the
	// dimension that caused it. A first-class outcome rather than a log line: a
	// model quietly vanishing from consideration, while the request succeeds on
	// another, is invisible otherwise.
	//
	// SignalsNote records an abstention — the gate could not judge — which is a
	// different fact from every candidate passing.
	SignalsExcluded []ExcludedCandidate `json:"signals_excluded,omitempty"`
	SignalsNote     string              `json:"signals_note,omitempty"`
	// SignalLevels records, per model, which evidence level a cell-aware gate
	// read — cell, locale_tier or workflow — with that level's figure and why
	// any more specific level was passed over (Plan #24 2a). Present only when
	// the rule names cell_from_labels.
	SignalLevels []SignalLevel `json:"signal_levels,omitempty"`

	AffinityHeld   bool   `json:"affinity_held,omitempty"`
	AffinityEpoch  string `json:"affinity_epoch,omitempty"`
	AffinityReason string `json:"affinity_reason,omitempty"`

	// BYOK credential attribution (Plan #14): which key served the vendor call
	// — upstream_header | stored | tas_shared — and the stored credential id
	// (present only when credential_source=stored). NEVER the key. omitempty.
	CredentialSource string `json:"credential_source,omitempty"`
	CredentialID     string `json:"credential_id,omitempty"`

	// Cross-provider fallback (Plan #23 R5; groundwork for B4's "traffic moved
	// to vendor X" feed). Present only when a provider OTHER than the one
	// routing chose served this response; then Vendor/Model above name the
	// provider that served (and that cost is priced against), RoutedVendor
	// names the one routing chose, and FallbackFrom lists, in order, every
	// provider NAME that failed or was skipped before it. Additive, omitempty:
	// a response served by its routed provider is byte-identical to before.
	RoutedVendor string   `json:"routed_vendor,omitempty"`
	FallbackFrom []string `json:"fallback_from,omitempty"`

	// What was asked for (AIQG-139); same values as on the RequestEvent.
	RequestedModel  string `json:"requested_model,omitempty"`
	RequestedVendor string `json:"requested_vendor,omitempty"`

	// FallbackHops lists every attempt that did NOT serve, in order, once a
	// fallback was attempted — same-provider hops included, which
	// RoutedVendor/FallbackFrom deliberately do not record (they mean "the
	// vendor changed", and B4's vendor-switch feed reads them that way).
	// Present on a failed request too, so an exhausted chain says how far it
	// got. AIQG-139.
	FallbackHops []FallbackHop `json:"fallback_hops,omitempty"`

	// Breaker visibility (B4 follow-up). BreakerSkips lists every target this
	// request was NOT sent to because its circuit breaker was open — the
	// steering that happens before any attempt, which FallbackHops cannot see
	// because nothing was attempted. BreakerTransitions lists the breaker
	// state changes this request's own outcome caused (opened or closed).
	// Both omitempty: a request the breaker did not touch is unchanged. Only
	// breaker-generated text, never request content.
	BreakerSkips       []BreakerSkip       `json:"breaker_skips,omitempty"`
	BreakerTransitions []BreakerTransition `json:"breaker_transitions,omitempty"`

	// Routing-layer outcome (AIQG-139). AttemptCount/FallbackUsed have long
	// driven the Reliability score but were never serialized; RoutingReason is
	// the decision's own explanation (strategy reasoning, then one line per
	// chain tier taken or skipped). All omitempty.
	AttemptCount  int      `json:"attempt_count,omitempty"`
	FallbackUsed  bool     `json:"fallback_used,omitempty"`
	RoutingReason []string `json:"routing_reason,omitempty"`

	// Streaming telemetry (from timing snapshot)
	Streamed          bool `json:"streamed"`
	ChunkCount        int  `json:"chunk_count"`
	ContentChunkCount int  `json:"content_chunk_count"`

	// Efficacy sub-metric applicability (Plan #17a Tier 2, Phase 0a): did the
	// caller ask for a response schema, or declare a toolset. Pointers because
	// "declared nothing" and "never observed" are different facts and the
	// applicability RATE is what these exist to measure — a false that was
	// never looked for would bias it downward. Both omitted together when the
	// routing sidecar was never stamped.
	SchemaRequested *bool `json:"schema_requested,omitempty"`
	ToolsDeclared   *bool `json:"tools_declared,omitempty"`

	// Offered toolset (Plan #22 T.5, design §9.5 "Never called"). Emitted
	// only when gateway tool-call events are on. tools_schema_bytes is the
	// total size of the request's tool definitions: the input cost of
	// offering them, on every request. tools_offered lists each tool once
	// per toolset per tenant per hour (per replica) — the gateway rows for
	// aiqg.tool_catalogue (server_id NULL, observed_by 'gateway').
	ToolsSchemaBytes *int          `json:"tools_schema_bytes,omitempty"`
	ToolsOffered     []OfferedTool `json:"tools_offered,omitempty"`

	// Embedded timing block — see event-timestamps.md
	EventTimestamps instrumentation.Snapshot `json:"event_timestamps"`

	// Embedded token-accounting block — see token-accounting.md.
	// Omitted when the vendor returned no usage data (UsageSet=false
	// on the routing snapshot) — distinct from "0 tokens used".
	TokenAccounting *TokenAccounting `json:"token_accounting,omitempty"`

	// Compact Gatekeeper scan summary. Full tag_set integration is a
	// later slice; for MVP this carries the per-severity counts +
	// derived worst severity so dashboards can slice Assurance scoring
	// by direction. Omitted when no scan ran (e.g. internal pass-
	// through traffic or Gatekeeper-disabled deployments).
	Assurance *AssuranceSummary `json:"assurance,omitempty"`

	// Redaction (G1): whether inbound PII redaction rewrote the prompt before
	// the vendor call, and how many findings were redacted. Omitted when
	// redaction is off or found nothing. Lets a quality regression on a
	// redacting route be attributed to redaction rather than the model.
	RedactionApplied bool `json:"redaction_applied,omitempty"`
	RedactedCount    int  `json:"redacted_count,omitempty"`

	// Scan-once (Plan #22 GK-5a). When scan_once is true, the inbound
	// Assurance counts on this event are counted ONCE per (tenant, content,
	// pattern): a finding in a message resent from an earlier turn is not
	// counted again. Before GK-5a (and whenever scan_once is false) every
	// turn re-counted the whole history. scan_messages is how many messages
	// were eligible, scan_skipped how many were not rescanned because they
	// were remembered clean, attestation_hits how many were remembered at
	// all, scan_ms the time spent scanning.
	ScanOnce        bool    `json:"scan_once,omitempty"`
	ScanMessages    int     `json:"scan_messages,omitempty"`
	ScanSkipped     int     `json:"scan_skipped,omitempty"`
	AttestationHits int     `json:"attestation_hits,omitempty"`
	ScanMs          float64 `json:"scan_ms,omitempty"`

	// Response cache (C1, docs/AIQG-CACHING.md §6): how the request interacted
	// with the exact-match cache — "hit" (vendor not called), "miss", "bypass",
	// or omitted when the cache didn't participate. cache_key_hash correlates a
	// hit with the miss that populated it. On a hit, vendor cost/latency ≈ 0;
	// dashboards split hit/miss so "as-served" and "true vendor" cost both show.
	CacheState   string `json:"cache_state,omitempty"`
	CacheKeyHash string `json:"cache_key_hash,omitempty"`

	// Cache savings (C2, §6): on a hit, the tokens and dollar cost the vendor
	// call would have incurred (priced from the cached entry). This is the
	// avoided-cost the Cost report aggregates — the CFO value prop — and is
	// distinct from the actual hit cost (~0, vendor not called). Omitted on
	// miss/bypass.
	CacheSavedPromptTokens     int     `json:"cache_saved_prompt_tokens,omitempty"`
	CacheSavedCompletionTokens int     `json:"cache_saved_completion_tokens,omitempty"`
	CacheSavedCostUSD          float64 `json:"cache_saved_cost_usd,omitempty"`

	// C4 semantic-hit observability (§13): similarity of the served entry and the
	// threshold that admitted it. Present only on cache_state=semantic_hit.
	CacheSimilarity float64 `json:"cache_similarity,omitempty"`
	CacheThreshold  float64 `json:"cache_threshold,omitempty"`

	// CLEAR scores — populated by pkg/clear.Compute(). A nil *Scores
	// (rather than a *Scores with all-nil dimension fields) means the
	// scorer wasn't run at all, which today only happens on the noop
	// path; once events.Build always invokes the scorer this should be
	// non-nil on every emitted response event.
	CLEAR *clear.Scores `json:"clear_scores,omitempty"`

	// Versioning
	ScoringVersion string `json:"scoring_version"`
	GatewayVersion string `json:"gateway_version"`

	// ResolvedPolicyBundle is the bundle aiqg-dashboard-be's
	// /internal/policy/resolve picked for this request (Phase 4.0).
	// Always populated — nil/empty would defeat the "every request
	// resolves to exactly one bundle" guarantee. When source="default"
	// the bundle ID is empty and bundle name is "(default)", and the
	// (Stage 4.1+) enforcement engine treats this as observe-only.
	ResolvedPolicyBundle *ResolvedPolicyBundle `json:"resolved_policy_bundle,omitempty"`

	// Identity attribution (additive) — see AgentContext.
	AgentContext *AgentContext `json:"agent_context,omitempty"`

	// SDLC mode A turn-start flags, denormalized from the request like
	// AgentContext so the response stream (the one mode B reads) carries
	// them. Same pointer, same nil rule.
	SDLCTurnStart *SDLCTurnStart `json:"sdlc_turn_start,omitempty"`

	// WorkloadFeatures is the settled structural feature vector of this
	// request and its response (go-aiqg-workload EventFeatures, wire
	// "ef-1"): counts, buckets, flags, ratios and called tool names, never
	// text. Built in the deferred emit after the response is written
	// (internal/workloadfx); aiqg-dashboard-be classifies the event into a
	// workload class from it at read time (model-selection-lab.md §10a, D1).
	// Nil when stamping is off or tripped, and on events from gateways that
	// predate it; a reader counts those as not classified.
	WorkloadFeatures *workload.EventFeatures `json:"workload_features,omitempty"`
}

// SDLCTurnStart is the inline (mode A) tag for a request that starts a human
// turn: what the prompt and the agent message it replies to look like, as
// booleans, counts and one length bucket. It carries NO text and NO turn act.
// The turn-act axis has not graduated (tas-session-corpus
// DESIGN-continuous-labeling.md §3, "P1 result": 50% exact agreement on the
// held-out control turns against an 85% lower-bound bar), so a provisional act
// is deliberately absent rather than emitted with a low confidence.
//
// Fields mirror go-aiqg-workload TurnStartFlags one for one; a test in
// internal/sdlctag fails if the two drift. Every field must stay a bool, an
// int or a closed enum: TestSDLCTurnStartCarriesNoText enforces it.
type SDLCTurnStart struct {
	ExtractorVersion string `json:"extractor_version"` // workload.TurnStartExtractorVersion, e.g. "ts-1"
	PromptLen        string `json:"prompt_len"`        // tiny | short | medium | long
	HasPrev          bool   `json:"has_prev"`
	// Truncated: an input exceeded the gateway's read cap, so flags were set
	// from the prompt's head and the previous message's tail.
	Truncated bool `json:"truncated,omitempty"`

	StartsApproval bool `json:"starts_approval"`
	StartsNegation bool `json:"starts_negation"`
	SelectionReply bool `json:"selection_reply"`
	HasQuestion    bool `json:"has_question"`
	Imperative     bool `json:"imperative"`
	CorrectionCue  bool `json:"correction_cue"`
	VerifyCue      bool `json:"verify_cue"`
	StatusCue      bool `json:"status_cue"`
	InfoCue        bool `json:"info_cue"`

	PrevEndsQuestion bool `json:"prev_ends_question"`
	PrevExplicitAsk  bool `json:"prev_explicit_ask"`
	PrevOffersChoice bool `json:"prev_offers_choice"`
	PrevStatusList   bool `json:"prev_status_list"`

	TicketIDsPrompt int `json:"ticket_ids_prompt"`
	TicketIDsPrev   int `json:"ticket_ids_prev"`
}

// ResolvedPolicyBundle mirrors the dashboard-be ResolveResponse shape.
// The middleware fills this in after calling the resolver; the emitter
// promotes the fields to top-level logrus labels (resolved_policy_bundle_id
// + resolved_policy_bundle_name + resolved_policy_bundle_source) so LogQL
// can aggregate without parsing the embedded payload.
type ResolvedPolicyBundle struct {
	BundleID   string `json:"bundle_id"`
	BundleName string `json:"bundle_name"`
	Source     string `json:"source"` // "explicit" | "tenant_active" | "default"
}

// TokenAccounting carries the vendor-reported token counts and the
// gateway-computed dollar costs. Mirrors aether-shared/data-models/aiqg/
// token-accounting.md.
//
// Dollar costs are zero when the vendor:model pair isn't in the
// pkg/clear pricing table — distinct from "request used zero tokens"
// (in which case the *Tokens fields are zero too). The
// ModelPricingVersion stamps the pricing-table revision used so a
// Spark re-score job can identify rows scored under stale rates.
type TokenAccounting struct {
	PromptTokens        int     `json:"prompt_tokens"`
	CompletionTokens    int     `json:"completion_tokens"`
	TotalTokens         int     `json:"total_tokens"`
	InputCostUSD        float64 `json:"input_cost_usd"`
	OutputCostUSD       float64 `json:"output_cost_usd"`
	TotalCostUSD        float64 `json:"total_cost_usd"`
	ModelPricingVersion string  `json:"model_pricing_version,omitempty"`
	// Unpriced is true when the vendor:model has no known price, so the
	// dollar fields above are ABSENT information, not $0. Additive and
	// omitempty: a priced event serialises exactly as before, and a consumer
	// that predates the field still sees the old zeros (plus, as before, no
	// model_pricing_version). Plan #23 R3.
	Unpriced bool `json:"unpriced,omitempty"`

	// --- Cache-aware accounting (Anthropic prompt caching) ---
	// Additive + omitempty; populated only when the vendor reported cache
	// tokens. PromptTokens above is uncached input only (matches the vendor's
	// input_tokens); cache tokens are billed separately — creation at
	// CacheWriteMultiplier (1.25×) and read at CacheReadMultiplier (0.10×) of
	// the input rate. CacheAwareTotalCostUSD is the true billed cost
	// (uncached·1.0 + creation·1.25 + read·0.10 + output); TotalCostUSD stays
	// the legacy uncached-input+output figure for backward compatibility.
	// See pkg/clear/cost.go CacheAwareCost + AIQG_CACHING_PRIMER.md §3.
	CacheCreationTokens    int     `json:"cache_creation_tokens,omitempty"`
	CacheReadTokens        int     `json:"cache_read_tokens,omitempty"`
	CacheCreationCostUSD   float64 `json:"cache_creation_cost_usd,omitempty"`
	CacheReadCostUSD       float64 `json:"cache_read_cost_usd,omitempty"`
	CacheAwareTotalCostUSD float64 `json:"cache_aware_total_cost_usd,omitempty"`

	// --- Cost decomposition (CLEAR v0.2, Contract v1 — projected) ---
	// All additive + omitempty; populated only for priced traffic when
	// the decomposer runs. See pkg/clear/cost_decomposer.go and
	// aether-shared/data-models/aiqg/token-accounting.md.
	ActualCostUSD    float64 `json:"actual_cost_usd,omitempty"`    // billed total (invariant denominator); = TotalCostUSD in v1
	ActualCostSource string  `json:"actual_cost_source,omitempty"` // "vendor_usage" | "computed"
	ReductionMode    string  `json:"reduction_mode,omitempty"`     // always "projected" in v1

	// Direct payload waste — projected basis. The bare DirectPayloadWaste*
	// are the documented alias (= projected) kept for the existing CHECK +
	// dashboards (relabel "projected" in UI).
	ProjectedDirectPayloadWasteTokens int     `json:"projected_direct_payload_waste_tokens,omitempty"`
	ProjectedDirectPayloadWasteUSD    float64 `json:"projected_direct_payload_waste_usd,omitempty"`
	DirectPayloadWasteTokens          int     `json:"direct_payload_waste_tokens,omitempty"`
	DirectPayloadWasteUSD             float64 `json:"direct_payload_waste_usd,omitempty"`

	// Per-method projected reductions + confidence.
	ProjectedReductionRelevanceUSD        float64 `json:"projected_reduction_relevance_usd,omitempty"`
	ProjectedReductionRelevanceConfidence string  `json:"projected_reduction_relevance_confidence,omitempty"`
	ProjectedReductionSLMUSD              float64 `json:"projected_reduction_slm_usd,omitempty"`
	ProjectedReductionSLMConfidence       string  `json:"projected_reduction_slm_confidence,omitempty"`
	ProjectedReductionCombinedUSD         float64 `json:"projected_reduction_combined_usd,omitempty"`

	InducedOutputWasteEstimatedUSD float64  `json:"induced_output_waste_estimated_usd,omitempty"` // 0 in v1
	GenuinePostModelWasteUSD       float64  `json:"genuine_post_model_waste_usd,omitempty"`
	GatewayAddressablePct          float64  `json:"gateway_addressable_pct,omitempty"`
	ContextEfficiencyRatio         *float64 `json:"context_efficiency_ratio,omitempty"` // pointer: 0.0 vs absent

	// --- Measured reduction (Contract v2 — Phase 2 shadow/active) ---
	// Populated only when the real Gatekeeper extractor ran on this
	// request (reduction_mode = shadow|active). Empty under Contract v1
	// (projected). The execution slice fills these; the contract is
	// defined here so emitter/consumers/docs are ready. See
	// aether-shared/data-models/aiqg/extraction-policy.md.
	ReductionSampled                   bool    `json:"reduction_sampled,omitempty"` // request was in the shadow sample
	ActualDirectPayloadReductionTokens int     `json:"actual_direct_payload_reduction_tokens,omitempty"`
	ActualDirectPayloadReductionUSD    float64 `json:"actual_direct_payload_reduction_usd,omitempty"`
	ActualReductionRelevanceUSD        float64 `json:"actual_reduction_relevance_usd,omitempty"`
	ActualReductionSLMUSD              float64 `json:"actual_reduction_slm_usd,omitempty"`
	// Quality deltas vs the un-reduced baseline (shadow eval). Pointers
	// to distinguish "measured 0 change" from "not measured".
	ReductionEfficacyDelta  *float64 `json:"reduction_efficacy_delta,omitempty"`
	ReductionAssuranceDelta *float64 `json:"reduction_assurance_delta,omitempty"`
}

// AssuranceSummary is the lightweight per-event view of Gatekeeper
// scan output. The full tag_set + per-NIST-characteristic breakdown
// belongs on its own embedded sub-document (deferred slice — see
// aether-shared/data-models/aiqg/tag-set.md). This summary keeps the
// event payload small while still letting Spark/dashboards segment
// by severity and direction.
//
// InboundCount / OutboundCount are total finding counts per direction.
// They always emit (no `omitempty`) — zero is a meaningful value
// ("scan ran, found nothing") and dashboards need a concrete number
// to aggregate. The per-severity maps stay omitempty so a clean scan
// doesn't bloat the event payload with empty objects.
type AssuranceSummary struct {
	InboundCount  int `json:"inbound_count"`
	OutboundCount int `json:"outbound_count"`
	// Findings carries per-finding audit detail: where each pattern matched,
	// a masked preview, and whether it was acted on. Counts above remain the
	// authoritative totals; this is the evidence behind them.
	// Enforcement records what policy decided and in which mode. The mode is
	// not optional context: "blocked" and "would_block" are only
	// distinguishable together, and an outcome without its mode is unreadable.
	EnforcementMode     string   `json:"enforcement_mode,omitempty"`
	EnforcementOutcome  string   `json:"enforcement_outcome,omitempty"`
	EnforcementPatterns []string `json:"enforcement_patterns,omitempty"`

	Findings          []Finding `json:"findings,omitempty"`
	FindingsTruncated int       `json:"findings_truncated,omitempty"`

	InboundFindings  map[string]int `json:"inbound_findings,omitempty"`
	OutboundFindings map[string]int `json:"outbound_findings,omitempty"`
	WorstSeverity    string         `json:"worst_severity,omitempty"`
	// NISTFindings buckets findings by NIST AI RMF characteristic
	// (secure_resilient / privacy_enhanced / valid_reliable / safe).
	// Computed from per-finding pattern IDs via
	// middleware.MapPatternToNIST. Drives the Day-1 Report
	// Trustworthiness section. omitempty when no findings.
	NISTFindings map[string]int `json:"nist_findings,omitempty"`

	// TagFindings buckets findings by Gatekeeper pattern_id
	// (aiqg-role-claim, pii-email, …). Drives /api/v1/metrics/tags
	// — "what matchers are firing most often for this tenant".
	// omitempty when no findings.
	TagFindings map[string]int `json:"tag_findings,omitempty"`
}

// Status enum values for ResponseEvent.Status.
const (
	StatusSuccess          = "success"
	StatusVendorError      = "vendor_error"
	StatusGatewayError     = "gateway_error"
	StatusPolicyBlocked    = "policy_blocked"
	StatusClientDisconnect = "client_disconnect"
	StatusTimeout          = "timeout"
)

// Lifecycle state enum values for RequestEvent.LifecycleState.
const (
	LifecycleReceived           = "received"
	LifecycleValidated          = "validated"
	LifecyclePolicyResolved     = "policy_resolved"
	LifecycleForwarded          = "forwarded"
	LifecyclePairedWithResponse = "paired_with_response"
	LifecycleArchived           = "archived"
)

// StatusFromHTTP maps an HTTP status code to the spec's status enum.
// Heuristic, used when the gateway doesn't have a more specific signal
// (e.g. policy_blocked is set by the policy layer; client_disconnect by
// the response writer).
func StatusFromHTTP(code int) string {
	switch {
	case code == 0:
		// 0 means we never wrote a response — gateway blocked before forwarding.
		return StatusGatewayError
	case code >= 200 && code < 400:
		return StatusSuccess
	case code == 504, code == 408:
		return StatusTimeout
	case code >= 400 && code < 500:
		return StatusGatewayError
	default:
		return StatusVendorError
	}
}

// ExcludedCandidate is a routing candidate removed by a quality gate.
// SignalLevel is the evidence level a cell-aware quality gate read for a model.
type SignalLevel struct {
	Model          string  `json:"model"`
	Level          string  `json:"level"`
	CellKey        string  `json:"cell_key,omitempty"`
	Samples        int     `json:"samples"`
	Efficacy       float64 `json:"efficacy,omitempty"`
	JudgedSamples  int     `json:"judged_samples,omitempty"`
	EfficacyJudged float64 `json:"efficacy_judged,omitempty"`
	Fallback       string  `json:"fallback,omitempty"`
}

type ExcludedCandidate struct {
	Provider  string `json:"provider"`
	Model     string `json:"model,omitempty"`
	Dimension string `json:"dimension"`
	Reason    string `json:"reason,omitempty"`
}

// FallbackHop is one attempt that did not serve the request (AIQG-139).
type FallbackHop struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	// Outcome is HopFailed, HopSkippedLimit or HopSkippedBYOK.
	Outcome string `json:"outcome"`
	// Class is the failure class that moved routing on (vendor_error,
	// rate_limited, context_overflow, timeout, ...). Empty when not classified.
	Class string `json:"class,omitempty"`
}

// BreakerSkip is one target a request was not sent to because its breaker was
// open.
type BreakerSkip struct {
	Provider string `json:"provider"`
	// Model is empty when the whole provider was ejected.
	Model string `json:"model,omitempty"`
	// State is the breaker state that refused it: open, or half_open while
	// another request holds the single recovery probe.
	State string `json:"state"`
	// Since is when the ejection began, when the breaker store knows.
	Since  time.Time `json:"since,omitzero"`
	Reason string    `json:"reason,omitempty"`
	// Scope is fleet (the shared breaker, tripped by any tenant's traffic) or
	// tenant (this tenant's isolated breaker).
	Scope string `json:"scope,omitempty"`
}

// BreakerTransition is a breaker opening or closing, recorded on the event of
// the request whose outcome caused it.
type BreakerTransition struct {
	Provider string `json:"provider"`
	// Model is empty for the provider-wide breaker.
	Model string `json:"model,omitempty"`
	// From/To: closed→open (tripped), half_open→open (probe failed, ejected
	// again), half_open→closed (probe succeeded, restored).
	From         string    `json:"from"`
	To           string    `json:"to"`
	Reason       string    `json:"reason,omitempty"`
	At           time.Time `json:"at"`
	EjectedUntil time.Time `json:"ejected_until,omitzero"`
	Scope        string    `json:"scope,omitempty"`
}

// FallbackHop outcomes.
const (
	// HopFailed: the provider was called and the call failed.
	HopFailed = "failed"
	// HopSkippedLimit: not called — the request exceeds the model's context
	// window (a pre-flight limit breach).
	HopSkippedLimit = "skipped_limit"
	// HopSkippedBYOK: not called — a BYOK-only tenant holds no stored key for
	// the provider.
	HopSkippedBYOK = "skipped_byok"
)
