// Package experiments implements the gateway side of the AIQG Experiments
// runner (docs/AIQG-EXPERIMENTS-RUNNER.md): it loads a tenant's active
// experiments from aiqg-dashboard-be, matches a request against each cohort,
// and deterministically assigns it to a variant. Assignment is sticky (same
// identity → same variant) and respects max_traffic_pct.
//
// dry_run experiments only get ASSIGNED + stamped on the event (no routing
// change); running experiments additionally carry an Override the router
// applies (Phase 2b). Resolution never fails a request — any error degrades to
// "no assignment" (route normally), mirroring the policy resolver.
package experiments

import (
	"context"
	"encoding/json"
	"fmt"
	matcher "github.com/Tributary-ai-services/aether-shared/go-aiqg-matcher"
	"hash/crc32"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Lifecycle states the gateway acts on. Others are never returned by the
// cache-load endpoint.
const (
	StatusDryRun  = "dry_run"
	StatusRunning = "running"
)

// Variant is one arm. key="control" is the baseline (empty Override).
type Variant struct {
	Key      string          `json:"key"`
	Weight   int             `json:"weight"`
	Override json.RawMessage `json:"override,omitempty"`
}

// Cohort is the eligibility matcher. Empty fields match anything; non-empty
// lists are OR-within / AND-across (a request must satisfy every set field).
// Cohort is the shared traffic matcher. It was a separate implementation whose
// url_path was a SUBSTRING match while the route-rule matcher of the same name
// was an RE2 regex — so the same matcher text selected different traffic on the
// two surfaces. The alias makes divergence impossible rather than unlikely.
//
// The stored JSON shape is unchanged (url_path, source_app, model,
// workflow_type); the shared type additionally accepts vendor and
// customer_header_match, which the experiment loader simply never populates,
// and labels, which it does: ReqAttrs.Labels carries the request's parsed
// TAS-Labels, so a cohort can select a locale group (matcher.GatewayCohort).
//
// url_path is now RE2. Stored cohorts were migrated with QuoteMeta so their
// previous substring behaviour is preserved exactly.
type Cohort = matcher.Matcher

// Assignment controls the sticky key + decorrelation salt.
type Assignment struct {
	KeySource string `json:"key_source,omitempty"` // conversation|user|flow|principal|ip|request
	Salt      string `json:"salt,omitempty"`
}

// Guardrails — only the fields the gateway enforces inline. max_traffic_pct
// caps the eligible share; the rest of a matched cohort is left untouched.
type Guardrails struct {
	MaxTrafficPct *int `json:"max_traffic_pct,omitempty"`

	// ShadowEvalPct (0–100) is how much of this experiment's CONTROL-arm
	// traffic may be pairwise shadow-evaluated: replayed through each variant
	// offline and judged head-to-head, at roughly 2× the cost of the request
	// it shadows (tas-llm-router#184).
	//
	// It lives in Guardrails, beside max_traffic_pct, because it is the same
	// kind of thing — a declared limit on what an experiment may spend of the
	// tenant's money. A shadow replay bills the tenant for an evaluation no
	// request of theirs asked for, so the experiment declaring a rate is what
	// authorizes that spend, and consent becomes explicit by construction
	// rather than inherited from a gateway-wide switch nobody agreed to.
	//
	// nil means the experiment declared nothing and inherits the gateway
	// default; 0 means it explicitly declined.
	ShadowEvalPct *int `json:"shadow_eval_pct,omitempty"`
}

// Experiment mirrors the aiqg-dashboard-be /internal/experiments payload. The
// JSONB config blocks deserialize straight into the typed sub-structs.
type Experiment struct {
	ID         string     `json:"id"`
	TenantID   string     `json:"tenant_id"`
	Status     string     `json:"status"`
	Cohort     Cohort     `json:"cohort"`
	Assignment Assignment `json:"assignment"`
	Guardrails Guardrails `json:"guardrails"`
	Variants   []Variant  `json:"variants"`
	StartsAt   *time.Time `json:"starts_at,omitempty"`
	EndsAt     *time.Time `json:"ends_at,omitempty"`

	// cohortErr is set when the stored cohort did not decode strictly (an
	// unknown field, or a known field of the wrong type). Such an experiment
	// claims NO request. See UnmarshalJSON.
	cohortErr error
}

// UnmarshalJSON decodes the cohort strictly, through matcher.Parse, and marks
// an experiment whose cohort does not decode as claiming nothing.
//
// Default decoding drops a field it does not know. For a cohort that is the
// worst possible failure: a gateway older than the dashboard that wrote the
// cohort would read {"labels": {...}} as {} and claim EVERY request of the
// tenant for an experiment meant for one locale group. A cohort this gateway
// cannot fully read is therefore inert, never universal, the matcher's own
// fail-closed contract. The rest of the payload still decodes, so one bad
// cohort does not take the tenant's other experiments down with it.
func (e *Experiment) UnmarshalJSON(b []byte) error {
	type plain Experiment
	var aux struct {
		plain
		Cohort json.RawMessage `json:"cohort"`
	}
	if err := json.Unmarshal(b, &aux); err != nil {
		return err
	}
	*e = Experiment(aux.plain)
	c, err := matcher.Parse(aux.Cohort)
	if err == nil {
		err = c.Validate()
	}
	if err != nil {
		e.Cohort = Cohort{}
		e.cohortErr = err
		return nil
	}
	e.Cohort = c
	return nil
}

// CohortError is the reason this experiment's cohort was not usable, or nil.
func (e Experiment) CohortError() error { return e.cohortErr }

// Identity is the sticky-key ladder for a request. RequestID is the always-
// present random fallback (so an un-instrumented caller still gets a clean,
// if non-sticky, split).
type Identity struct {
	UserID         string
	ConversationID string
	FlowID         string
	PrincipalID    string
	ClientIP       string
	RequestID      string
}

// ReqAttrs are the request attributes a cohort matches on.
type ReqAttrs struct {
	SourceApp    string
	Model        string
	WorkflowType string
	Path         string
	// Labels are the request's validated TAS-Labels (nil when none were
	// sent). A malformed header is a 400 before routing, so a request that
	// reaches the resolver carries either valid labels or none.
	Labels map[string]string
}

// toMatcherAttrs adapts the gateway's request attributes to the shared
// evaluator. Vendor and Headers are deliberately left empty: the experiment
// resolver does not receive them, and matcher.GatewayCohort records that so a
// cohort constraining them is rejected at write time rather than failing
// silently here.
func (a ReqAttrs) toMatcherAttrs() matcher.Attrs {
	return matcher.Attrs{
		SourceApp:    a.SourceApp,
		Model:        a.Model,
		WorkflowType: a.WorkflowType,
		Path:         a.Path,
		Labels:       a.Labels,
	}
}

// Decision is the assignment outcome. Apply is true only for running
// experiments (dry_run assigns + stamps but the router ignores Override).
type Decision struct {
	ExperimentID string
	Variant      string
	Override     json.RawMessage
	Apply        bool
}

// key picks the sticky key per Assignment.KeySource, falling down the ladder to
// RequestID when the chosen source is empty.
func (a Assignment) key(id Identity) string {
	ladder := []string{id.ConversationID, id.UserID, id.FlowID, id.PrincipalID, id.ClientIP, id.RequestID}
	switch a.KeySource {
	case "user":
		ladder = []string{id.UserID, id.ConversationID, id.FlowID, id.PrincipalID, id.ClientIP, id.RequestID}
	case "flow":
		ladder = []string{id.FlowID, id.ConversationID, id.UserID, id.PrincipalID, id.ClientIP, id.RequestID}
	case "principal":
		ladder = []string{id.PrincipalID, id.ClientIP, id.RequestID}
	case "ip":
		ladder = []string{id.ClientIP, id.RequestID}
	case "request":
		ladder = []string{id.RequestID}
	}
	for _, k := range ladder {
		if k != "" {
			return k
		}
	}
	return id.RequestID
}

// bucket maps (experiment, salt, key) to a stable 0..9999 bucket.
func bucket(expID, salt, key string) int {
	h := crc32.ChecksumIEEE([]byte(expID + ":" + salt + ":" + key))
	return int(h % 10000)
}

// matches reports cohort eligibility. URLPath uses substring containment (a
// conservative stand-in for the route-rule regex; over-matches rather than
// under-matches, consistent with the collision-detection bias).

// withinSchedule reports whether now is inside [StartsAt, EndsAt] (open ends
// when unset).
func (e Experiment) withinSchedule(now time.Time) bool {
	if e.StartsAt != nil && now.Before(*e.StartsAt) {
		return false
	}
	if e.EndsAt != nil && now.After(*e.EndsAt) {
		return false
	}
	return true
}

// assign deterministically maps an identity to a variant within the eligible
// band, or returns nil when the bucket falls outside max_traffic_pct
// ("untouched" — route normally, no stamping). Weights split the eligible band
// (so a 50/50 capped at 10% = 5% control-arm / 5% variant / 90% untouched).
func (e Experiment) assign(id Identity) *Decision {
	if len(e.Variants) == 0 {
		return nil
	}
	maxPct := 100
	if e.Guardrails.MaxTrafficPct != nil {
		maxPct = *e.Guardrails.MaxTrafficPct
	}
	if maxPct <= 0 {
		return nil
	}
	if maxPct > 100 {
		maxPct = 100
	}
	b := bucket(e.ID, e.Assignment.Salt, e.Assignment.key(id))
	band := maxPct * 100 // eligible bucket count out of 10000
	if b >= band {
		return nil // untouched
	}
	pos := b * 10000 / band // rescale into 0..9999 across the eligible band
	cum := 0
	for _, v := range e.Variants {
		cum += v.Weight * 100
		if pos < cum {
			return &Decision{ExperimentID: e.ID, Variant: v.Key, Override: v.Override}
		}
	}
	last := e.Variants[len(e.Variants)-1]
	return &Decision{ExperimentID: e.ID, Variant: last.Key, Override: last.Override}
}

// Loader fetches a tenant's active (dry_run+running) experiments. The HTTP
// implementation hits aiqg-dashboard-be; tests inject a fake.
type Loader interface {
	ActiveForTenant(ctx context.Context, tenantID string) ([]Experiment, error)
}

// Resolver caches each tenant's active experiments (TTL) and assigns requests.
// Cache bounds dashboard load + worst-case staleness on edits.
type Resolver struct {
	loader Loader
	ttl    time.Duration
	mu     sync.Mutex
	cache  map[string]cacheEntry
	now    func() time.Time // injectable for tests
}

type cacheEntry struct {
	experiments []Experiment
	expiresAt   time.Time
}

// NewResolver wraps a Loader with a TTL cache. ttl<=0 defaults to 30s (the
// kill-switch propagation target in §7).
func NewResolver(loader Loader, ttl time.Duration) *Resolver {
	if ttl <= 0 {
		ttl = 30 * time.Second
	}
	return &Resolver{loader: loader, ttl: ttl, cache: map[string]cacheEntry{}, now: time.Now}
}

func (r *Resolver) active(ctx context.Context, tenantID string) []Experiment {
	now := r.now()
	r.mu.Lock()
	if e, ok := r.cache[tenantID]; ok && now.Before(e.expiresAt) {
		exps := e.experiments
		r.mu.Unlock()
		return exps
	}
	r.mu.Unlock()

	exps, err := r.loader.ActiveForTenant(ctx, tenantID)
	if err != nil {
		// Degrade: serve any stale cache, else no experiments. Never fail.
		r.mu.Lock()
		stale := r.cache[tenantID].experiments
		r.mu.Unlock()
		return stale
	}
	r.mu.Lock()
	r.cache[tenantID] = cacheEntry{experiments: exps, expiresAt: now.Add(r.ttl)}
	r.mu.Unlock()
	return exps
}

// Resolve returns the variant decision for a request, or nil when no
// experiment claims it. v1 collision rule: the first matching cohort (by
// dashboard order = created_at) claims the request and it participates in that
// one only — claim-on-match, so a matched-but-untouched bucket still leaves
// other experiments' pools (returns nil = route normally).
func (r *Resolver) Resolve(ctx context.Context, tenantID string, id Identity, attrs ReqAttrs) *Decision {
	if r == nil {
		return nil
	}
	now := r.now()
	for _, e := range r.active(ctx, tenantID) {
		if e.Status != StatusDryRun && e.Status != StatusRunning {
			continue
		}
		if !e.withinSchedule(now) {
			continue
		}
		if e.cohortErr != nil {
			continue // a cohort this gateway cannot read claims nothing
		}
		if !e.Cohort.Matches(attrs.toMatcherAttrs()) {
			continue
		}
		// Cohort matched — this experiment claims the request.
		d := e.assign(id)
		if d == nil {
			return nil // claimed but in the untouched band
		}
		d.Apply = e.Status == StatusRunning
		return d
	}
	return nil
}

// ShadowEvalPlan returns the non-control variants of an active experiment for a
// tenant — the arms a control-arm request is shadow-evaluated against — together
// with that experiment's declared shadow_eval_pct guardrail (nil when it
// declared none, so the caller falls back to the gateway default). Empty/nil
// when the experiment isn't active/known.
//
// The variants and the guardrail come back from ONE lookup deliberately.
// Fetching them separately would mean two reads of a TTL cache that can expire
// between them, so a caller could pair one generation's variants with another
// generation's consent rate — replaying at a rate the experiment no longer
// declares. Returning both from a single read makes that impossible rather
// than merely unlikely.
func (r *Resolver) ShadowEvalPlan(ctx context.Context, tenantID, experimentID string) ([]Variant, *int) {
	if r == nil {
		return nil, nil
	}
	for _, e := range r.active(ctx, tenantID) {
		if e.ID != experimentID {
			continue
		}
		out := make([]Variant, 0, len(e.Variants))
		for _, v := range e.Variants {
			if v.Key != "control" {
				out = append(out, v)
			}
		}
		// Copy the guardrail rather than handing back a pointer into the
		// shared cache entry, which is read concurrently by other tenants'
		// requests. Same reasoning as cloneIntPtr on the replay path.
		var pct *int
		if e.Guardrails.ShadowEvalPct != nil {
			v := *e.Guardrails.ShadowEvalPct
			pct = &v
		}
		return out, pct
	}
	return nil, nil
}

// HTTPLoader loads experiments from aiqg-dashboard-be's internal cache endpoint.
type HTTPLoader struct {
	HTTP              *http.Client
	BaseURL           string
	InternalAuthToken string
}

// NewHTTPLoader builds a loader against the dashboard. Reuses the same base URL
// + Internal-Auth token as the policy resolver.
func NewHTTPLoader(baseURL, internalAuthToken string) *HTTPLoader {
	return &HTTPLoader{
		HTTP:              &http.Client{Timeout: 2 * time.Second},
		BaseURL:           strings.TrimRight(baseURL, "/"),
		InternalAuthToken: internalAuthToken,
	}
}

func (l *HTTPLoader) ActiveForTenant(ctx context.Context, tenantID string) ([]Experiment, error) {
	url := l.BaseURL + "/internal/experiments?tenant=" + tenantID
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Internal-Auth", l.InternalAuthToken)
	resp, err := l.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("experiments load: status %d", resp.StatusCode)
	}
	var body struct {
		Experiments []Experiment `json:"experiments"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&body); err != nil {
		return nil, err
	}
	return body.Experiments, nil
}
