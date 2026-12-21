package middleware

import (
	"context"
	"sync"

	"github.com/tributary-ai/llm-router-waf/internal/workloadfx"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/toolcalls"
)

// Routing carries the routing-layer decision (vendor, model, streaming
// flag) for an in-flight AIQG request. It's a context-scoped mutable
// sidecar — same pattern as instrumentation.TimingCollector — so the
// chat-completion handlers can stamp the decision as it becomes known
// (model from the inbound body, vendor from router.Route, streaming
// from the request body) without having to thread a new ctx through
// every call site.
//
// Concurrent-safe: in practice the stampers all run in the request
// goroutine, but the mutex is cheap and futureproofs against stream
// consumers that might stamp from a different goroutine.
//
// All stamps are first-write-wins (idempotent) so a later code path
// can't accidentally overwrite an earlier decision with a fallback
// guess.
type Routing struct {
	mu                  sync.Mutex
	vendor              string
	model               string
	streaming           bool
	streamSet           bool
	promptTokens        int
	completionTokens    int
	cacheCreationTokens int
	cacheReadTokens     int
	usageSet            bool

	// Gatekeeper findings — counts per severity per direction. The
	// scanRan flag distinguishes "scan ran, no findings" (Healthy
	// Assurance) from "scan didn't run" (no Assurance score at all).
	inboundFindings  map[string]int
	outboundFindings map[string]int
	scanRan          bool

	// Vendor finish_reason — "stop" / "length" / "content_filter" /
	// "tool_calls" / "function_call". Empty string means unset (no
	// vendor response). First-write-wins like the other stampers.
	enforcementMode        string
	enforcementOutcome     string
	enforcementPatterns    []string
	enforcementDirection   string
	scanFindings           []ScanFinding
	findingsTruncated      int
	signalsExcluded        []GateExclusion
	signalsNote            string
	signalLevels           []GateLevel
	affinityHeld           bool
	affinityEpoch          string
	affinityReason         string
	promptCacheMode        string
	promptCacheBreakpoints int
	promptCacheTTL         string
	vendorErrorStatus      int
	vendorErrorType        string
	vendorErrorMessage     string
	outcome                string
	finishReason           string

	// Efficacy sub-metric APPLICABILITY (Plan #17a Tier 2, Phase 0a). Not
	// scores — just whether the caller asked for something a body-derived
	// sub-metric could check: a response schema (structural validity) or a
	// toolset (tool validity).
	//
	// applicabilitySet is the tri-state flag, and it is the point of the
	// exercise. "The caller declared no schema" and "we never looked" are
	// different facts, and conflating them would corrupt the one number this
	// stamp exists to collect — the share of real traffic a sub-metric can
	// apply to at all. Same discipline as streamSet / usageSet / retrySet.
	schemaRequested  bool
	toolsDeclared    bool
	applicabilitySet bool

	// BYOK credential attribution (Plan #14): which key served the vendor
	// call — "upstream_header" | "stored" | "tas_shared" — and the stored
	// credential id (empty unless credentialSource=="stored"). Never the key.
	credentialSource string
	credentialID     string

	// Cross-provider fallback (Plan #23 R5, groundwork for B4's vendor-switch
	// feed). routedVendor is the provider routing first chose, set only when a
	// DIFFERENT provider ended up serving; fallbackFrom lists every provider
	// name that failed (or was skipped) before the one that served, in order.
	routedVendor string
	fallbackFrom []string

	// What was asked for (AIQG-139). requestedModel is the request body's
	// model (StampRequestedModel, else the first StampModel); requestedVendor
	// the first stamped vendor. Neither is ever overwritten by a fallback.
	requestedModel  string
	requestedVendor string
	// fallbackHops: every attempt that did not serve, once a fallback was
	// attempted, same-provider hops included. routingReason: the routing
	// decision's reasons, stamped when execution ends (success or failure).
	fallbackHops  []events.FallbackHop
	routingReason []string
	// Breaker visibility: targets skipped because their breaker was open, and
	// the open/close transitions this request's outcome caused.
	breakerSkips       []events.BreakerSkip
	breakerTransitions []events.BreakerTransition

	// Routing-layer retry metadata for the MVP Reliability proxy.
	// attemptCount=0 means unset; 1 = clean first try.
	attemptCount int
	fallbackUsed bool
	retrySet     bool

	// Auto-classified workflow string (rag / code_generation / etc.)
	// from internal/workflow.Classify. Empty when classification was
	// skipped or returned no match. The events package uses this as a
	// fallback when the TAS-Workflow header was NOT supplied —
	// header value always wins to preserve customer intent.
	workflow string

	// NIST AI RMF characteristic → finding count for this request.
	// Driven by MapPatternToNIST in nist_classifier.go. Keyed by the
	// NIST<Characteristic> constants. Direction-agnostic — Section 5
	// of the Day-1 Report shows the aggregate, not in/out split.
	nistFindings map[string]int

	// Gatekeeper pattern_id → count for this request. Powers the
	// /api/v1/metrics/tags endpoint (which shows "what matchers are
	// firing most often for this tenant"). Direction-agnostic.
	tagFindings map[string]int

	// linked tier (docs/AIQG-AGENT-FLOW-ATTRIBUTION.md §A): tool_call_ids
	// this request echoed back in role=tool messages (the resolve key) and
	// the ids our served response minted (the index key). The middleware
	// resolves echoed→(flow,step) and indexes served→(flow,step) via
	// pkg/aiqg/linkage on response completion.
	echoedToolCallIDs []string
	servedToolCallIDs []string

	// tool-call events (Plan #22 T.5). Stamped only when the tracker is on.
	// servedToolCalls: the calls this response made (id + name).
	// toolResults: tool results first carried by this request (the tool
	// messages after its last assistant message) with their byte size.
	// toolResultScans: what the inbound scan attributed to each result.
	// toolsOffered / toolsSchemaBytes: the request's toolset.
	servedToolCalls  []toolcalls.Call
	toolResults      []toolcalls.Result
	toolResultsOver  int
	toolResultScans  map[string]ToolResultScan
	toolsOffered     []events.OfferedTool
	toolsSchemaBytes int

	// prefix-chaining tier (§A.2): canonical hash of the conversation state
	// this request CONTINUES (its message prefix up to the last assistant
	// turn = the resolve key) and the state serving this response LEAVES
	// (request messages + our reply = the index key). Empty when not
	// applicable (fresh thread / tool-call-only response).
	prefixHash string
	stateHash  string

	// fingerprinted tier (§B): the request's structural signature (sorted
	// tool names + param schemas + config tuple). Empty when the request
	// carries nothing fingerprintable. Combined with (tenant, principal) by
	// the events builder to mint the AgentSurrogateID.
	fingerprint string

	// redaction (G1): number of PII findings redacted from the inbound messages
	// before the vendor call. 0 when redaction is off or found nothing. Surfaced
	// on the event as redaction_applied/redacted_count so a quality regression on
	// a redacting route is attributable.
	redactionCount int

	// scan-once (GK-5a): how the inbound scan used remembered results.
	// scanOnce is true only when the store was consulted successfully, so a
	// false value with findings means "counted the old way, once per turn".
	scanOnce        bool
	scanMessages    int
	scanSkipped     int
	attestationHits int
	scanMs          float64

	// prompt-cache probe (docs/AIQG-PROMPT-CACHE-CONTROL.md §9, P0): canonical
	// hash of the tools+system span a vendor cache breakpoint would cover.
	// Measurement only — the middleware probes it against a TTL'd index to
	// report whether this prefix recurred inside one cache lifetime. Empty when
	// the request has nothing cacheable (no system text, no tools).
	cachePrefixHash string

	// response cache (C1, docs/AIQG-CACHING.md §6): how this request interacted
	// with the exact-match response cache — "hit" (served from cache, vendor not
	// called), "miss" (looked up, stored on the way out), "bypass" (TAS-Cache
	// header or experiment-claimed), or "" (not eligible / cache off). cacheKeyHash
	// is the exact-match key so a hit and its populating miss can be correlated.
	cacheState   string
	cacheKeyHash string

	// cache savings (C2, docs/AIQG-CACHING.md §6): on a hit, the tokens and
	// dollar cost the vendor call WOULD have incurred — priced from the cached
	// entry's token counts. Zero on miss/bypass. This is the avoided-cost metric
	// the Cost report aggregates; distinct from actual (~0) hit cost.
	cacheSavedPromptTokens     int
	cacheSavedCompletionTokens int
	cacheSavedCostUSD          float64

	// C4 semantic-hit observability (docs/AIQG-SEMANTIC-CACHING.md §13): on a
	// cache_state=semantic_hit, the L1 cosine similarity of the served entry and
	// the threshold that admitted it. Both zero for exact hit / miss / bypass.
	// semantic_hit MUST stay distinguishable from hit — one is provably correct,
	// the other probabilistic — so these travel with cache_state.
	cacheSimilarity float64
	cacheThreshold  float64

	// experiments (Phase D): the experiment + variant that claimed this
	// request. Stamped at request time (so the routing override + the event
	// stamp use one decision). Empty when no experiment claimed it.
	experimentID      string
	experimentVariant string

	// SDLC mode A: turn-start flags (booleans, counts, a bucket; no text).
	sdlcTurnStart *events.SDLCTurnStart

	// workload features (D1): the request's structure, captured inline, and
	// the tool names the response called. Read only by the deferred emit,
	// through workloadInputs, so they stay out of RoutingSnapshot.
	workloadCapture *workloadfx.Capture
	calledToolNames []string
}

// NewRouting returns an empty Routing. Attach to ctx via WithRouting.
func NewRouting() *Routing {
	return &Routing{}
}

// RoutingSnapshot is the marshalable read-only view returned by
// Routing.Snapshot. Construction is the only thread-safe way to read
// the underlying fields.
type RoutingSnapshot struct {
	Vendor    string
	Model     string
	Streaming bool
	// StreamingSet distinguishes "explicitly stamped streaming=false"
	// from "never stamped" — the events package uses this to decide
	// whether to fall back to its URL-query heuristic.
	StreamingSet bool

	// Token usage from the vendor response. UsageSet distinguishes
	// "vendor returned 0 tokens" (which is legitimate for some
	// finish_reason=content_filter responses) from "vendor never
	// returned a usage block" (the events package emits the former
	// as `prompt_tokens: 0`, the latter omits the field).
	PromptTokens        int
	CompletionTokens    int
	CacheCreationTokens int
	CacheReadTokens     int
	UsageSet            bool

	// Gatekeeper scan results, severity-count maps per direction.
	// ScanRan distinguishes "scan ran, no findings" from "scan never
	// ran" — the latter means Assurance scoring is skipped entirely.
	InboundFindings  map[string]int
	OutboundFindings map[string]int
	ScanRan          bool

	// Vendor finish_reason captured from the response. Empty when
	// the vendor never returned one (gateway-blocked, streaming
	// truncation).
	FinishReason string

	// PromptCacheMode / PromptCacheBreakpoints: what was APPLIED and how many
	// breakpoints actually reached the vendor.
	PromptCacheMode        string
	PromptCacheBreakpoints int
	PromptCacheTTL         string
	VendorErrorStatus      int
	VendorErrorType        string
	VendorErrorMessage     string
	Outcome                string

	// Efficacy sub-metric applicability (Plan #17a T2 Phase 0a).
	// ApplicabilitySet=false means never stamped — the event omits both flags
	// rather than publishing a false that was never observed.
	SchemaRequested  bool
	ToolsDeclared    bool
	ApplicabilitySet bool

	// Affinity outcome: whether it held, which epoch, and why not when it did
	// not.
	AffinityHeld         bool
	AffinityEpoch        string
	AffinityReason       string
	EnforcementMode      string
	EnforcementOutcome   string
	EnforcementPatterns  []string
	EnforcementDirection string
	ScanFindings         []ScanFinding
	FindingsTruncated    int
	SignalsExcluded      []GateExclusion
	SignalsNote          string
	SignalLevels         []GateLevel

	// BYOK credential attribution (Plan #14). Never the key.
	CredentialSource string
	CredentialID     string

	// Cross-provider fallback (Plan #23 R5). Empty unless a provider other
	// than the routed one served. Provider NAMES, never kinds.
	RoutedVendor string
	FallbackFrom []string

	// AIQG-139: what was asked for, every hop that did not serve, and the
	// routing decision's reasons.
	RequestedModel  string
	RequestedVendor string
	FallbackHops    []events.FallbackHop
	RoutingReason   []string

	BreakerSkips       []events.BreakerSkip
	BreakerTransitions []events.BreakerTransition

	// Routing-layer retry signals (from types.RouterMetadata).
	// RetrySet distinguishes "router didn't surface metadata" (no
	// score) from "1 attempt, no fallback" (Healthy score).
	AttemptCount int
	FallbackUsed bool
	RetrySet     bool

	// Auto-classified workflow from internal/workflow.Classify.
	// Empty when not classified; events.Build uses this as a
	// fallback when the TAS-Workflow header wasn't sent.
	Workflow string

	// NIST AI RMF characteristic → finding count for this request.
	// Direction-agnostic aggregate; Day-1 Report Section 5 renders
	// these per-characteristic. Nil when no findings.
	NISTFindings map[string]int

	// Gatekeeper pattern_id → count for this request. Nil when no
	// findings. Drives /api/v1/metrics/tags.
	TagFindings map[string]int

	// linked tier: tool_call_ids this request echoed (role=tool) and the
	// ids our served response minted. Nil when none.
	EchoedToolCallIDs []string
	ServedToolCallIDs []string

	// tool-call events (Plan #22 T.5); see the Routing fields.
	ServedToolCalls  []toolcalls.Call
	ToolResults      []toolcalls.Result
	ToolResultsOver  int
	ToolResultScans  map[string]ToolResultScan
	ToolsOffered     []events.OfferedTool
	ToolsSchemaBytes int

	// prefix-chaining tier (§A.2): resolve key (prefix of the incoming
	// request) and index key (state left by serving this response). Empty
	// when not applicable.
	PrefixHash string
	StateHash  string

	// fingerprinted tier (§B): the request's structural signature. Empty
	// when nothing fingerprintable.
	Fingerprint string

	// redaction (G1): count of PII findings redacted inbound. 0 = none.
	RedactionCount int

	// scan-once (GK-5a).
	ScanOnce        bool
	ScanMessages    int
	ScanSkipped     int
	AttestationHits int
	ScanMs          float64

	// prompt-cache probe (P0): hash of the tools+system span a vendor cache
	// breakpoint would cover. Empty when nothing is cacheable.
	CachePrefixHash string

	// response cache (C1): hit / miss / bypass / "" and the exact-match key.
	CacheState   string
	CacheKeyHash string

	// cache savings (C2): tokens + dollars a hit avoided. Zero on miss/bypass.
	CacheSavedPromptTokens     int
	CacheSavedCompletionTokens int
	CacheSavedCostUSD          float64

	// C4 semantic-hit similarity + admitting threshold. Zero unless semantic_hit.
	CacheSimilarity float64
	CacheThreshold  float64

	// experiments (Phase D): claiming experiment + variant. Empty when none.
	ExperimentID      string
	ExperimentVariant string

	// SDLC mode A turn-start flags. Nil unless stamped.
	SDLCTurnStart *events.SDLCTurnStart
}

// Snapshot returns a read-only view of the current routing state.
// Finding maps are copied so the caller can mutate without racing
// future stamps.
func (r *Routing) Snapshot() RoutingSnapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return RoutingSnapshot{
		Vendor:                     r.vendor,
		Model:                      r.model,
		Streaming:                  r.streaming,
		StreamingSet:               r.streamSet,
		PromptTokens:               r.promptTokens,
		CompletionTokens:           r.completionTokens,
		CacheCreationTokens:        r.cacheCreationTokens,
		CacheReadTokens:            r.cacheReadTokens,
		UsageSet:                   r.usageSet,
		InboundFindings:            copyCounts(r.inboundFindings),
		OutboundFindings:           copyCounts(r.outboundFindings),
		ScanRan:                    r.scanRan,
		FinishReason:               r.finishReason,
		EnforcementMode:            r.enforcementMode,
		EnforcementOutcome:         r.enforcementOutcome,
		EnforcementPatterns:        r.enforcementPatterns,
		EnforcementDirection:       r.enforcementDirection,
		ScanFindings:               append([]ScanFinding(nil), r.scanFindings...),
		FindingsTruncated:          r.findingsTruncated,
		SignalsExcluded:            r.signalsExcluded,
		SignalsNote:                r.signalsNote,
		SignalLevels:               append([]GateLevel(nil), r.signalLevels...),
		AffinityHeld:               r.affinityHeld,
		AffinityEpoch:              r.affinityEpoch,
		AffinityReason:             r.affinityReason,
		PromptCacheMode:            r.promptCacheMode,
		PromptCacheBreakpoints:     r.promptCacheBreakpoints,
		PromptCacheTTL:             r.promptCacheTTL,
		VendorErrorStatus:          r.vendorErrorStatus,
		VendorErrorType:            r.vendorErrorType,
		VendorErrorMessage:         r.vendorErrorMessage,
		Outcome:                    r.outcome,
		SchemaRequested:            r.schemaRequested,
		ToolsDeclared:              r.toolsDeclared,
		ApplicabilitySet:           r.applicabilitySet,
		CredentialSource:           r.credentialSource,
		CredentialID:               r.credentialID,
		RoutedVendor:               r.routedVendor,
		FallbackFrom:               append([]string(nil), r.fallbackFrom...),
		RequestedModel:             r.requestedModel,
		RequestedVendor:            r.requestedVendor,
		FallbackHops:               append([]events.FallbackHop(nil), r.fallbackHops...),
		BreakerSkips:               append([]events.BreakerSkip(nil), r.breakerSkips...),
		BreakerTransitions:         append([]events.BreakerTransition(nil), r.breakerTransitions...),
		RoutingReason:              append([]string(nil), r.routingReason...),
		AttemptCount:               r.attemptCount,
		FallbackUsed:               r.fallbackUsed,
		RetrySet:                   r.retrySet,
		Workflow:                   r.workflow,
		NISTFindings:               copyCounts(r.nistFindings),
		TagFindings:                copyCounts(r.tagFindings),
		EchoedToolCallIDs:          append([]string(nil), r.echoedToolCallIDs...),
		ServedToolCallIDs:          append([]string(nil), r.servedToolCallIDs...),
		ServedToolCalls:            append([]toolcalls.Call(nil), r.servedToolCalls...),
		ToolResults:                append([]toolcalls.Result(nil), r.toolResults...),
		ToolResultsOver:            r.toolResultsOver,
		ToolResultScans:            r.toolResultScans,
		ToolsOffered:               append([]events.OfferedTool(nil), r.toolsOffered...),
		ToolsSchemaBytes:           r.toolsSchemaBytes,
		PrefixHash:                 r.prefixHash,
		StateHash:                  r.stateHash,
		Fingerprint:                r.fingerprint,
		RedactionCount:             r.redactionCount,
		ScanOnce:                   r.scanOnce,
		ScanMessages:               r.scanMessages,
		ScanSkipped:                r.scanSkipped,
		AttestationHits:            r.attestationHits,
		ScanMs:                     r.scanMs,
		CachePrefixHash:            r.cachePrefixHash,
		CacheState:                 r.cacheState,
		CacheKeyHash:               r.cacheKeyHash,
		CacheSavedPromptTokens:     r.cacheSavedPromptTokens,
		CacheSavedCompletionTokens: r.cacheSavedCompletionTokens,
		CacheSavedCostUSD:          r.cacheSavedCostUSD,
		CacheSimilarity:            r.cacheSimilarity,
		CacheThreshold:             r.cacheThreshold,
		ExperimentID:               r.experimentID,
		ExperimentVariant:          r.experimentVariant,
		SDLCTurnStart:              r.sdlcTurnStart,
	}
}

// StampSDLCTurnStart records the mode A turn-start flags for this request.
// First-write-wins; nil (mode A off, tenant not enabled, not a turn start, or
// the tagger tripped) is a no-op, so the event omits the field.
func StampSDLCTurnStart(ctx context.Context, ts *events.SDLCTurnStart) {
	if ts == nil {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.sdlcTurnStart == nil {
		r.sdlcTurnStart = ts
	}
}

// StampEchoedToolCalls records the tool_call_ids this request echoed back in
// role=tool messages — the linked-tier resolve key. Append semantics (a
// request can carry several tool results).
func StampEchoedToolCalls(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.echoedToolCallIDs = append(r.echoedToolCallIDs, ids...)
}

// StampServedToolCalls records the tool_call_ids our response minted — the
// linked-tier index key (a future request echoing them links to this step).
func StampServedToolCalls(ctx context.Context, ids []string) {
	if len(ids) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.servedToolCallIDs = append(r.servedToolCallIDs, ids...)
}

// ToolResultScan is what the inbound scan attributed to one tool result:
// countable findings by pattern id, and whether scan-once skipped it.
type ToolResultScan struct {
	Findings map[string]int
	Skipped  bool
}

// StampToolCallsMade records the calls (id + name) this response made, for
// tool-call events. Append semantics. No-op outside AIQG.
func StampToolCallsMade(ctx context.Context, calls []toolcalls.Call) {
	if len(calls) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.servedToolCalls = append(r.servedToolCalls, calls...)
}

// StampToolResults records the tool results this request carried for the
// first time, and how many more it carried past the collection cap. Append
// semantics. No-op outside AIQG.
func StampToolResults(ctx context.Context, results []toolcalls.Result, overflow int) {
	if len(results) == 0 && overflow == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolResults = append(r.toolResults, results...)
	r.toolResultsOver += overflow
}

// StampToolResultScans records the inbound scan's per-tool-result findings,
// keyed by tool_call_id. Last write wins. No-op outside AIQG.
func StampToolResultScans(ctx context.Context, scans map[string]ToolResultScan) {
	if len(scans) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.toolResultScans = scans
}

// StampToolsOffered records the request's toolset: each tool's name and
// definition size, and the total. First write wins. No-op outside AIQG.
func StampToolsOffered(ctx context.Context, tools []events.OfferedTool, totalBytes int) {
	if len(tools) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.toolsOffered == nil {
		r.toolsOffered = tools
		r.toolsSchemaBytes = totalBytes
	}
}

// StampPrefixHash records the canonical hash of the conversation state this
// request continues (its message prefix up to the last assistant turn) — the
// prefix-chaining resolve key. First-write-wins; empty is a no-op.
func StampPrefixHash(ctx context.Context, hash string) {
	if hash == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prefixHash == "" {
		r.prefixHash = hash
	}
}

// StampCachePrefixHash records the canonical hash of the tools+system span a
// vendor prompt-cache breakpoint would cover (docs/AIQG-PROMPT-CACHE-CONTROL.md
// §9, P0). Measurement only — nothing derived from it reaches the vendor.
// First-write-wins; empty is a no-op (nothing cacheable in this request).
func StampCachePrefixHash(ctx context.Context, hash string) {
	if hash == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cachePrefixHash == "" {
		r.cachePrefixHash = hash
	}
}

// StampCacheState records how the request interacted with the C1 response cache
// ("hit" / "miss" / "bypass"). First-write-wins so a hit isn't later overwritten
// by a store path; empty is a no-op.
func StampCacheState(ctx context.Context, state string) {
	if state == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cacheState == "" {
		r.cacheState = state
	}
}

// StampCacheKeyHash records the exact-match response-cache key for this request
// so a hit and the miss that populated it can be correlated in the event stream.
// First-write-wins; empty is a no-op.
func StampCacheKeyHash(ctx context.Context, hash string) {
	if hash == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cacheKeyHash == "" {
		r.cacheKeyHash = hash
	}
}

// StampCacheSavings records the tokens and dollar cost a cache hit avoided (C2,
// docs/AIQG-CACHING.md §6), priced from the cached entry. First-write-wins.
func StampCacheSavings(ctx context.Context, promptTokens, completionTokens int, costUSD float64) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cacheSavedPromptTokens == 0 && r.cacheSavedCompletionTokens == 0 && r.cacheSavedCostUSD == 0 {
		r.cacheSavedPromptTokens = promptTokens
		r.cacheSavedCompletionTokens = completionTokens
		r.cacheSavedCostUSD = costUSD
	}
}

// StampCacheSemantic records the L1 similarity + admitting threshold of a served
// semantic hit (docs/AIQG-SEMANTIC-CACHING.md §13). First-write-wins.
func StampCacheSemantic(ctx context.Context, similarity, threshold float64) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.cacheSimilarity == 0 {
		r.cacheSimilarity = similarity
		r.cacheThreshold = threshold
	}
}

// StampStateHash records the canonical hash of the conversation state serving
// this response leaves behind (request messages + our reply) — the
// prefix-chaining index key. First-write-wins; empty is a no-op.
func StampStateHash(ctx context.Context, hash string) {
	if hash == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.stateHash == "" {
		r.stateHash = hash
	}
}

// StampExperiment records the experiment + variant that claimed this request
// (Phase D). First-write-wins; empty experiment id is a no-op.
func StampExperiment(ctx context.Context, experimentID, variant string) {
	if experimentID == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.experimentID == "" {
		r.experimentID = experimentID
		r.experimentVariant = variant
	}
}

// StampFingerprint records the request's structural signature for the
// fingerprinted tier (§B). First-write-wins; empty is a no-op.
func StampFingerprint(ctx context.Context, fp string) {
	if fp == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.fingerprint == "" {
		r.fingerprint = fp
	}
}

// StampRedaction records the number of PII findings redacted from the inbound
// messages (G1). First-write-wins; count<=0 is a no-op.
// StampInboundScan records how the inbound scan ran (GK-5a scan-once).
func StampInboundScan(ctx context.Context, scanOnce bool, messages, skipped, hits int, ms float64) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scanOnce = scanOnce
	r.scanMessages = messages
	r.scanSkipped = skipped
	r.attestationHits = hits
	r.scanMs = ms
}

func StampRedaction(ctx context.Context, count int) {
	if count <= 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.redactionCount == 0 {
		r.redactionCount = count
	}
}

func copyCounts(in map[string]int) map[string]int {
	if in == nil {
		return nil
	}
	out := make(map[string]int, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

type routingCtxKey struct{}

var routingKey = routingCtxKey{}

// WithRouting attaches a Routing to ctx. The Path A middleware does
// this on AIQG-mode requests; non-AIQG requests carry no Routing and
// every Stamp* helper below no-ops.
func WithRouting(ctx context.Context, r *Routing) context.Context {
	return context.WithValue(ctx, routingKey, r)
}

// RoutingFromContext returns the Routing attached to ctx, or nil.
// Callers stamping fields should prefer the package-level Stamp*
// helpers below — they handle the nil case.
func RoutingFromContext(ctx context.Context) *Routing {
	if ctx == nil {
		return nil
	}
	r, _ := ctx.Value(routingKey).(*Routing)
	return r
}

// StampVendor records the chosen provider's name (e.g. "openai",
// "anthropic"). Called by the completion handlers after router.Route
// returns the selected provider. First write wins.
func StampVendor(ctx context.Context, vendor string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.vendor == "" {
		r.vendor = vendor
	}
	if r.requestedVendor == "" {
		r.requestedVendor = vendor
	}
}

// StampCredentialSource records which key served the vendor call (Plan #14
// BYOK): "upstream_header" | "stored" | "tas_shared", plus the stored
// credential id (empty otherwise). Never the key itself. First write wins.
func StampCredentialSource(ctx context.Context, source, credentialID string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.credentialSource == "" {
		r.credentialSource = source
		r.credentialID = credentialID
	}
}

// StampFallbackServed records that a provider OTHER than the routed one served
// the request (Plan #23 R5). Unlike the first-write-wins stamps above it
// overwrites: the vendor, model and credential source on the event must
// describe the call that actually produced the response, because cost is
// priced and billed against them. Before this, a fallback response was priced
// against the provider that had just failed.
//
// from lists the provider names that failed or were skipped, in order; the
// routed vendor (the first stamped) is kept as RoutedVendor. model may be ""
// when the fallback kept the caller's model. When served equals the stamped
// vendor only the model is restamped, so a same-provider tier is not reported
// as a switch.
func StampFallbackServed(ctx context.Context, served, model string, from []string, credentialSource, credentialID string) {
	r := RoutingFromContext(ctx)
	if r == nil || served == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.vendor == served {
		// Same provider, another model (a chain tier may do that): the model
		// is what changed, so it is the only thing restamped.
		if model != "" {
			r.model = model
		}
		return
	}
	if r.routedVendor == "" {
		r.routedVendor = r.vendor
	}
	r.vendor = served
	if model != "" {
		r.model = model
	}
	r.fallbackFrom = append([]string(nil), from...)
	if credentialSource != "" {
		r.credentialSource = credentialSource
		r.credentialID = credentialID
	}
}

// StampWorkflow records the auto-classified workflow string (rag,
// code_generation, etc.) for the request. Always loses to the
// TAS-Workflow header — the events.Build path prefers the header
// value when set. First write wins. Empty string is a no-op so the
// classifier can call this unconditionally without overwriting a
// later, better-informed classification.
func StampWorkflow(ctx context.Context, workflow string) {
	if workflow == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workflow == "" {
		r.workflow = workflow
	}
}

// StampModel records the vendor-side model identifier requested
// (e.g. "gpt-4o-mini", "claude-3-7-sonnet-20250219"). Called by the
// completion handlers after they decode the inbound JSON body. First
// write wins.
func StampModel(ctx context.Context, model string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.model == "" {
		r.model = model
	}
	if r.requestedModel == "" {
		r.requestedModel = model
	}
}

// StampRoutedModel records the model routing actually sent, overwriting the
// caller's model stamped at ingress. Used when routing changed the model before
// any attempt (a fallback-chain tier, AIQG-149); requested_model is untouched.
// Empty is a no-op.
func StampRoutedModel(ctx context.Context, model string) {
	r := RoutingFromContext(ctx)
	if r == nil || model == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.model = model
}

// StampRequestedModel records the model the caller asked for, before an
// experiment override swaps it (AIQG-139). First write wins and it is never
// restamped, so it survives every fallback. Paths that never call it get the
// first StampModel value instead. Empty is a no-op.
func StampRequestedModel(ctx context.Context, model string) {
	if model == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.requestedModel == "" {
		r.requestedModel = model
	}
}

// StampFallbackHop appends one attempt that did not serve (AIQG-139): called
// once a fallback is under way, for the routed attempt and for every tier or
// fallback provider that failed or was skipped, in order. Same-provider hops
// included — that is the point.
func StampFallbackHop(ctx context.Context, hop events.FallbackHop) {
	r := RoutingFromContext(ctx)
	if r == nil || hop.Provider == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.fallbackHops = append(r.fallbackHops, hop)
}

// StampBreakerSkips records the targets this request was not sent to because
// their breaker was open. Overwrites: the server stamps the routing layer's
// complete list once, when the handler ends.
func StampBreakerSkips(ctx context.Context, skips []events.BreakerSkip) {
	r := RoutingFromContext(ctx)
	if r == nil || len(skips) == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.breakerSkips = append([]events.BreakerSkip(nil), skips...)
}

// StampBreakerTransition appends a breaker open/close this request's outcome
// caused, in the order the attempts reported them.
func StampBreakerTransition(ctx context.Context, t events.BreakerTransition) {
	r := RoutingFromContext(ctx)
	if r == nil || t.Provider == "" || t.To == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.breakerTransitions = append(r.breakerTransitions, t)
}

// StampRoutingReason records the routing decision's reasons (AIQG-139).
// Overwrites: execution stamps the final list once, when it ends.
func StampRoutingReason(ctx context.Context, reasons []string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.routingReason = append([]string(nil), reasons...)
}

// StampStreaming records whether the inbound request asked for a
// streamed response. Unlike Vendor/Model where "" means "not set",
// streaming has a meaningful false value, so we track set-ness
// separately via StreamingSet. First call wins.
func StampStreaming(ctx context.Context, streaming bool) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.streamSet {
		r.streaming = streaming
		r.streamSet = true
	}
}

// StampTokenUsage records the vendor-reported token counts.
//
// The first call establishes the usage block, including an all-zero one, so the
// event distinguishes "vendor returned 0 tokens" from "vendor never returned a
// usage block" (that is what usageSet is for, and why zero is a valid stamp).
// Every later call may only RAISE an individual field.
//
// Per-field rather than first-write-wins, because no single chunk of an
// Anthropic stream carries the whole truth: the first usage-bearing chunk is
// message_start, which reports the input and cache counts with output_tokens: 0,
// and the authoritative output count arrives on the closing chunk. Latching the
// whole block on the first stamp therefore discarded every streamed output count
// (AIQG-47); replacing the whole block on the last would have been just as wrong
// had the closing chunk omitted a field, and on this traffic the cache counts it
// would have dropped are ~95% of the bill.
//
// Raising rather than overwriting-if-non-zero makes this order-independent: a
// count can only grow within one request, so max() is both safe against a chunk
// that under-reports and incapable of under-reporting cost itself.
func StampTokenUsage(ctx context.Context, promptTokens, completionTokens, cacheCreationTokens, cacheReadTokens int) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.usageSet {
		r.promptTokens = promptTokens
		r.completionTokens = completionTokens
		r.cacheCreationTokens = cacheCreationTokens
		r.cacheReadTokens = cacheReadTokens
		r.usageSet = true
		return
	}
	r.promptTokens = max(r.promptTokens, promptTokens)
	r.completionTokens = max(r.completionTokens, completionTokens)
	r.cacheCreationTokens = max(r.cacheCreationTokens, cacheCreationTokens)
	r.cacheReadTokens = max(r.cacheReadTokens, cacheReadTokens)
}

// StampEnforcement records what policy decided and in which mode.
//
// Mode travels with the outcome because "blocked" and "would have blocked" are
// only distinguishable together — an outcome without its mode is unreadable.
func StampEnforcement(ctx context.Context, mode, outcome string, patterns []string, direction string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.enforcementMode = mode
	// The strongest outcome across directions wins: a request allowed inbound
	// and blocked outbound was blocked.
	if outcomeRank(outcome) >= outcomeRank(r.enforcementOutcome) {
		r.enforcementOutcome = outcome
		r.enforcementPatterns = patterns
		r.enforcementDirection = direction
	}
}

func outcomeRank(o string) int {
	switch o {
	case "blocked":
		return 4
	case "would_block":
		return 3
	case "redacted":
		return 2
	case "would_redact":
		return 1
	default:
		return 0
	}
}

// ScanFinding is one detected pattern with its audit detail.
//
// Declared here rather than imported from events, for the same anti-cycle
// reason as GateExclusion and RoutingSnapshot: this package must not depend on
// the event schema. Converted once, in routingView.
//
// The matched VALUE is deliberately absent. Gatekeeper provides a masked
// preview and a hash precisely so an audit trail can be specific without
// becoming the leak it documents.
type ScanFinding struct {
	PatternID    string
	Severity     string
	Direction    string
	FieldPath    string
	Offset       int
	Length       int
	ValuePreview string
	ValueHash    string
	Confidence   float64
	Redacted     bool
	Frameworks   []string
}

// StampScanFindings appends per-finding audit detail, capped.
//
// Counts are stamped separately and stay authoritative; this is the evidence
// behind them, and truncation is recorded rather than silent.
func StampScanFindings(ctx context.Context, findings []ScanFinding, cap int) {
	if len(findings) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, f := range findings {
		if len(r.scanFindings) >= cap {
			r.findingsTruncated++
			continue
		}
		r.scanFindings = append(r.scanFindings, f)
	}
}

// GateExclusion is a candidate a quality gate removed.
//
// Declared here rather than imported from events for the same anti-cycle reason
// as RoutingSnapshot: this package must not depend on the event schema.
// Conversion happens once, in routingView.
type GateExclusion struct {
	Provider  string
	Model     string
	Dimension string
	Reason    string
}

// StampSignals records which candidates a quality gate removed, and any
// abstention note.
//
// Stamped as structured entries rather than a message so the UI can render the
// dimension per candidate: "excluded by signals" is never the whole answer.
func StampSignals(ctx context.Context, excluded []GateExclusion, note string) {
	if len(excluded) == 0 && note == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signalsExcluded, r.signalsNote = excluded, note
}

// GateLevel is the evidence level a cell-aware gate read for a model (Plan #24
// 2a). Declared here for the same anti-cycle reason as GateExclusion.
type GateLevel struct {
	Model, Level, CellKey  string
	Samples, JudgedSamples int
	Efficacy               float64
	EfficacyJudged         float64
	Fallback               string
}

// StampSignalLevels records which evidence level each model was gated on.
func StampSignalLevels(ctx context.Context, levels []GateLevel) {
	if len(levels) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.signalLevels = levels
}

// StampAffinity records whether provider affinity held, which epoch the
// request belonged to, and — when it did not hold — why.
//
// The reason is the point. "Affinity broke" is not actionable; "the system
// prompt changed" and "the conversation went idle past the TTL" are, and they
// call for completely different responses — one points at a deploy, the other
// at traffic shape.
func StampAffinity(ctx context.Context, held bool, epoch, reason string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.affinityHeld = held
	r.affinityEpoch = epoch
	r.affinityReason = reason
}

// StampPromptCache records what prompt-cache mode was actually APPLIED and how
// many breakpoints actually reach the vendor.
//
// Outcome, not intent, on purpose. A route whose operator believes caching is
// on while the request carries zero breakpoints is precisely the silent failure
// this feature exists to end, and it is only visible if the event reports what
// happened rather than what was asked for.
// ttl is the strongest TTL any surviving breakpoint asks for ("1h", "5m" or
// ""). It rides here rather than on the token stamp because it is a property of
// the REQUEST, known before the vendor answers, and because the cost model
// needs it: a 1h cache write is 2x input against 1.25x for 5m.
func StampPromptCache(ctx context.Context, mode string, breakpoints int, ttl string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.promptCacheMode = mode
	r.promptCacheBreakpoints = breakpoints
	r.promptCacheTTL = ttl
}

// StampOutcome records an explicit response status, overriding the one the
// event would otherwise derive from the HTTP status code.
//
// It exists because a STREAMED failure is invisible to that derivation. The
// handler writes 200 and the SSE headers before the first chunk, so a stream
// that dies halfway still has http_status 200 -- and StatusFromHTTP(200) is
// `success`. A mid-stream vendor death was therefore recorded as a SUCCESSFUL
// request, with only finish_reason="error" hinting otherwise, and that figure
// feeds CLEAR Reliability and Efficacy, which gate routing. A gateway that
// reports failures as successes corrupts the numbers the gate reads.
//
// Explicit rather than inferred from VendorErrorStatus being set: a request
// that failed one provider and then SUCCEEDED on fallback would read as a
// failure under that inference. Only a terminal outcome should call this.
//
// First-write-wins: the first terminal outcome is the one that ended the
// request.
func StampOutcome(ctx context.Context, status string) {
	r := RoutingFromContext(ctx)
	if r == nil || status == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.outcome == "" {
		r.outcome = status
	}
}

// StampVendorError records what the VENDOR said when it refused, so the
// response event can explain itself.
//
// AIQG-50: an event reading `status: vendor_error, http_status: 500,
// finish_reason: ""` carried no error text, no upstream status and no vendor
// code, while the cause sat in a log line with no request_event_id, no model
// and no flow_id -- logged, and structurally impossible to join to the event it
// explained. Putting it on the event makes it attributable by construction
// rather than by hoping two records can be correlated on a timestamp.
//
// First-write-wins: the first refusal is the one that ended the request.
func StampVendorError(ctx context.Context, status int, errType, message string) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.vendorErrorMessage == "" && r.vendorErrorStatus == 0 {
		r.vendorErrorStatus = status
		r.vendorErrorType = errType
		r.vendorErrorMessage = message
	}
}

// StampFinishReason records the vendor-reported finish_reason on the routing
// sidecar. First-NON-EMPTY-wins: an empty reason is not a stamp at all, so the
// streaming path can call this for every chunk and only the one that actually
// carries a reason lands.
//
// Deliberately NOT the same shape as StampTokenUsage. A finish reason has no
// partial form to merge — one chunk carries it and the rest carry "" — so there
// is nothing to raise. This comment lived 150 lines up, above StampEnforcement,
// for long enough that reading it there produced two wrong diagnoses of AIQG-47
// (both concluding this stamper lost stop_reason the way StampTokenUsage lost
// output tokens, which it never did).
func StampFinishReason(ctx context.Context, reason string) {
	if reason == "" {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.finishReason == "" {
		r.finishReason = reason
	}
}

// StampEfficacyApplicability records whether this request asked for anything a
// body-derived Efficacy sub-metric could check (Plan #17a Tier 2, Phase 0a):
// schemaRequested when the caller set response_format (optionally with a
// json_schema), toolsDeclared when it declared a toolset.
//
// Measurement only — no body is read and nothing is scored. It exists because
// a sub-metric that can never apply is worth nothing however well it
// discriminates, and nothing in the event today records whether a schema was
// ever asked for. The flags also become the denominators for per-sub-metric
// coverage, so a cell measured over schema-declaring traffic is never silently
// compared against one that never asked.
//
// Unlike the other stampers this is NOT first-write-wins: it is called once
// per request, after any experiment override has been applied, so the flags
// describe the config that was actually served. A second call overwrites,
// which is the correct behaviour if a later layer rewrites the request shape.
func StampEfficacyApplicability(ctx context.Context, schemaRequested, toolsDeclared bool) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.schemaRequested = schemaRequested
	r.toolsDeclared = toolsDeclared
	r.applicabilitySet = true
}

// StampRetryMetadata records the routing layer's per-request retry
// outcome — attempt count and whether a cross-provider fallback fired.
// Drives the MVP Reliability score. First-write-wins; subsequent calls
// are ignored so the authoritative end-of-request value sticks.
//
// Calling with attemptCount=0 is treated as a no-op (the routing layer
// didn't surface metadata for this request) so RetrySet stays false
// and Reliability stays nil. Pass attemptCount>=1 once the router
// returns metadata, even if no retries fired (1 = clean first try,
// which scores 100).
func StampRetryMetadata(ctx context.Context, attemptCount int, fallbackUsed bool) {
	if attemptCount <= 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.retrySet {
		r.attemptCount = attemptCount
		r.fallbackUsed = fallbackUsed
		r.retrySet = true
	}
}

// Direction selects which side of the Gatekeeper scan a finding came
// from. Both directions land on the same Routing sidecar and feed the
// per-request Assurance score; dashboards can separate them via the
// embedded AssuranceSummary.
const (
	GatekeeperDirectionInbound  = "inbound"
	GatekeeperDirectionOutbound = "outbound"
)

// StampGatekeeperFindings records the per-severity count of findings
// surfaced by a Gatekeeper scan. Direction selects inbound or outbound;
// passing an empty severityCounts map is treated as "scan ran, no
// findings" — ScanRan flips true so Assurance scores as Healthy=100
// rather than nil-not-scored. Subsequent calls for the same direction
// accumulate (max-per-severity) so multiple scan stages in the same
// direction don't accidentally clobber each other.
func StampGatekeeperFindings(ctx context.Context, direction string, severityCounts map[string]int) {
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.scanRan = true
	target := &r.inboundFindings
	if direction == GatekeeperDirectionOutbound {
		target = &r.outboundFindings
	}
	if *target == nil {
		*target = make(map[string]int, len(severityCounts))
	}
	for sev, count := range severityCounts {
		if count > (*target)[sev] {
			(*target)[sev] = count
		}
	}
}

// StampNISTFindings accumulates per-NIST-characteristic finding
// counts onto the routing sidecar. Direction-agnostic — Section 5
// of the Day-1 Report shows the request-wide aggregate. Counts are
// SUMMED across calls (vs StampGatekeeperFindings which takes the
// max) because inbound+outbound findings of the same characteristic
// are distinct events, not the same event reported twice.
func StampNISTFindings(ctx context.Context, nistCounts map[string]int) {
	if len(nistCounts) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.nistFindings == nil {
		r.nistFindings = make(map[string]int, len(nistCounts))
	}
	for k, v := range nistCounts {
		r.nistFindings[k] += v
	}
}

// StampTagFindings accumulates per-pattern_id finding counts.
// Same SUM semantic as NIST — inbound+outbound counts of the same
// matcher are distinct findings, not the same one reported twice.
func StampTagFindings(ctx context.Context, tagCounts map[string]int) {
	if len(tagCounts) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.tagFindings == nil {
		r.tagFindings = make(map[string]int, len(tagCounts))
	}
	for k, v := range tagCounts {
		r.tagFindings[k] += v
	}
}

// StampWorkloadCapture records the request's structure for the deferred
// workload-feature build. First write wins; nil (stamping off) is a no-op.
func StampWorkloadCapture(ctx context.Context, c *workloadfx.Capture) {
	if c == nil {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.workloadCapture == nil {
		r.workloadCapture = c
	}
}

// StampCalledToolNames records the names of the tool calls the response
// made, streamed or not, whatever the tool-call tracker's switch. Append
// semantics; no-op outside AIQG.
func StampCalledToolNames(ctx context.Context, names []string) {
	if len(names) == 0 {
		return
	}
	r := RoutingFromContext(ctx)
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calledToolNames = append(r.calledToolNames, names...)
}

// workloadInputs returns what the deferred workload-feature build reads.
func (r *Routing) workloadInputs() (*workloadfx.Capture, []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.workloadCapture, append([]string(nil), r.calledToolNames...)
}
