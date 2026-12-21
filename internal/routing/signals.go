package routing

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
)

// Quality gating — routing-decision.md §5.8, step 6.
//
// # Why this runs BEFORE selection, not inside it
//
// Gates FILTER the candidate set; cost and latency choose among the survivors.
// That ordering is the whole design, and it is what makes the gate a real guard
// on step 5's expected_cost — which optimises for fewer output tokens, not
// better answers, and will happily prefer a model that replies badly in half the
// words.
//
// A quality TERM inside the cost function would simply be traded against: a
// large enough price advantage would buy its way past any weight. A FLOOR
// cannot be. Lexicographic ordering means there is never a 1:1
// dollar-versus-quality trade to argue about — a candidate either clears the
// floor or it does not.
//
// # Dimensions, never composite
//
// Gates read efficacy and assurance directly. Composite renormalises over
// whichever dimensions were present and is dominated by cost — a model scoring
// 100 on every quality dimension lands at 67 composite. Routing on it would
// mean a dashboard weighting change silently re-routes production traffic.

// signalsKey carries the rule's floors and the measured evidence.
type signalsKey struct{}

type signalsCtx struct {
	Signals resilience.Signals
	Quality []resilience.QualitySignal
}

// WithSignals returns a context carrying quality floors and their evidence.
func WithSignals(ctx context.Context, sig resilience.Signals, quality []resilience.QualitySignal) context.Context {
	if sig.IsZero() {
		return ctx
	}
	return context.WithValue(ctx, signalsKey{}, signalsCtx{Signals: sig, Quality: quality})
}

// SignalsFrom returns the request's quality gating.
func SignalsFrom(ctx context.Context) (resilience.Signals, []resilience.QualitySignal, bool) {
	s, ok := ctx.Value(signalsKey{}).(signalsCtx)
	if !ok {
		return resilience.Signals{}, nil, false
	}
	return s.Signals, s.Quality, true
}

// ExcludedCandidate records a candidate the gate removed, for the event.
type ExcludedCandidate struct {
	Provider  string
	Model     string
	Dimension string
	Reason    string
}

// gateCandidates filters a candidate set by the rule's quality floors.
//
// Returns the survivors and what was removed. The exclusions are returned
// rather than merely logged because "candidate excluded by signals" has to be a
// first-class outcome on the event: a model quietly vanishing from
// consideration, with the request still succeeding on another, is invisible
// otherwise — and it is exactly the kind of change someone needs to see when
// asking why their traffic moved.
//
// NEVER RETURNS AN EMPTY SET. If every candidate fails, the gate yields and
// records that it did. A quality control that removes the last provider takes
// the service down to avoid a possible quality problem, which is a worse
// outcome than the one it prevents — and unlike constraints, a quality floor is
// a judgement about aggregate past behaviour rather than a rule about what is
// permitted.
func gateCandidates(ctx context.Context, candidates []string, modelFor func(string) string, workflow string) ([]string, []ExcludedCandidate, string) {
	kept, excluded, note, _ := gate(ctx, candidates, modelFor, workflow)
	return kept, excluded, note
}

// GateLevel records which evidence level a cell-aware gate read for a model
// (Plan #24 2a), and why it fell past the more specific ones. Only recorded
// when the rule names cell_from_labels.
type GateLevel struct {
	Model          string
	Level          string // cell | locale_tier | workflow
	CellKey        string
	Samples        int
	Efficacy       float64
	JudgedSamples  int
	EfficacyJudged float64
	// Fallback says why more specific levels were passed over, e.g.
	// "cell: 3 samples against a floor of 30". Empty when the cell was used.
	Fallback string
}

// gate is gateCandidates plus the evidence level read per model.
func gate(ctx context.Context, candidates []string, modelFor func(string) string, workflow string) ([]string, []ExcludedCandidate, string, []GateLevel) {
	sig, quality, ok := SignalsFrom(ctx)
	if !ok || sig.IsZero() || len(candidates) == 0 {
		return candidates, nil, "", nil
	}
	idx := indexQuality(quality)
	cellAware := len(sig.CellFromLabels) > 0

	var kept []string
	var excluded []ExcludedCandidate
	var levels []GateLevel
	levelSeen := map[string]bool{}
	abstained := 0
	for _, provider := range candidates {
		model := modelFor(provider)
		var q resilience.QualitySignal
		var found bool
		if cellAware {
			var lv GateLevel
			q, found, lv = idx.lookupLevel(sig, model, workflow)
			if k := strings.ToLower(model); !levelSeen[k] {
				levelSeen[k] = true
				levels = append(levels, lv)
			}
		} else {
			q, found = idx.lookup(model, workflow)
		}
		res := sig.Gate(q, found)
		if res.Eligible {
			kept = append(kept, provider)
			if res.Reason != "" {
				abstained++
			}
			continue
		}
		excluded = append(excluded, ExcludedCandidate{
			Provider: provider, Model: model,
			Dimension: res.Dimension, Reason: res.Reason,
		})
	}

	if len(kept) == 0 {
		return candidates, nil, "quality gates would have excluded every candidate; gate yielded rather than fail the request", levels
	}
	note := ""
	if abstained > 0 && len(excluded) == 0 {
		// Distinguishes "everything passed" from "we could not judge" — they
		// look identical on the event otherwise, and only one of them is
		// evidence that the gate is working.
		note = "quality gate abstained on " + strconv.Itoa(abstained) + " candidate(s): insufficient evidence"
	}
	return kept, excluded, note, levels
}

// qualityIndex looks up aggregates by (model, workflow).
type qualityIndex struct {
	rows map[string]resilience.QualitySignal
	// cell and tier hold the request-scoped rows the resolver sends for a
	// rule naming cell_from_labels, keyed by model. The resolver sends only
	// the request's own cell and tier, so no key matching happens here.
	cell map[string]resilience.QualitySignal
	tier map[string]resilience.QualitySignal
}

func indexQuality(rows []resilience.QualitySignal) *qualityIndex {
	idx := &qualityIndex{
		rows: make(map[string]resilience.QualitySignal, len(rows)),
		cell: map[string]resilience.QualitySignal{},
		tier: map[string]resilience.QualitySignal{},
	}
	for _, r := range rows {
		m := strings.ToLower(strings.TrimSpace(r.Model))
		switch r.Level {
		case resilience.LevelCell:
			idx.cell[m] = r
		case resilience.LevelLocaleTier:
			idx.tier[m] = r
		default:
			idx.rows[qualityKey(r.Model, r.Workflow)] = r
		}
	}
	return idx
}

// lookupLevel reads cell → locale tier → workflow, taking the first level whose
// evidence clears the sample floor. Chosen by evidence, never by score: a thin,
// flattering cell must not outvote a well-measured workflow figure.
func (q *qualityIndex) lookupLevel(sig resilience.Signals, model, workflow string) (resilience.QualitySignal, bool, GateLevel) {
	m := strings.ToLower(strings.TrimSpace(model))
	var passed []string
	for _, c := range []struct {
		level string
		rows  map[string]resilience.QualitySignal
	}{{resilience.LevelCell, q.cell}, {resilience.LevelLocaleTier, q.tier}} {
		r, ok := c.rows[m]
		switch {
		case !ok:
			passed = append(passed, c.level+": no measurements")
		case r.Stale:
			passed = append(passed, c.level+": measurements are stale")
		case !sig.Sufficient(r):
			passed = append(passed, fmt.Sprintf("%s: %d samples against a floor of %d", c.level, r.Samples, sig.MinSamplesOrDefault()))
		default:
			return r, true, levelOf(model, c.level, r, strings.Join(passed, "; "))
		}
	}
	r, found := q.lookup(model, workflow)
	lv := levelOf(model, resilience.LevelWorkflow, r, strings.Join(passed, "; "))
	if !found {
		lv.CellKey = ""
	}
	return r, found, lv
}

func levelOf(model, level string, r resilience.QualitySignal, fallback string) GateLevel {
	return GateLevel{Model: model, Level: level, CellKey: r.CellKey, Samples: r.Samples,
		Efficacy: r.Efficacy, JudgedSamples: r.JudgedSamples, EfficacyJudged: r.EfficacyJudged, Fallback: fallback}
}

func qualityKey(model, workflow string) string {
	return strings.ToLower(strings.TrimSpace(model)) + "\x00" + strings.ToLower(strings.TrimSpace(workflow))
}

// lookup prefers the workflow-specific aggregate and falls back to the
// workflow-agnostic one, for the same reason verbosity does: workflow is
// optional on a request, and a tenant that never sets it would otherwise have
// no evidence at all.
func (q *qualityIndex) lookup(model, workflow string) (resilience.QualitySignal, bool) {
	if workflow != "" {
		if r, ok := q.rows[qualityKey(model, workflow)]; ok {
			return r, true
		}
	}
	r, ok := q.rows[qualityKey(model, "")]
	return r, ok
}
