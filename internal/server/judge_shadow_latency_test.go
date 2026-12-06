package server

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/tributary-ai/llm-router-waf/internal/instrumentation"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/judge"
)

// Shadow replay latency (model-selection-lab.md BE-4).
//
// The Lab shows a shadow comparison's speed beside its cost and preference.
// Both arms' latencies ride the same judge_pairwise row, and each is omitted
// when it was not measured: a row without them (every row written before this
// change) must read as "no latency", never as an instant answer.

func TestRecordPairwiseCarriesBothArmsLatency(t *testing.T) {
	rec, got := captureRecorder(t)
	rr := replayResult{
		Text: "variant answer", Model: "gpt-5.4-mini", FinishReason: "stop",
		Usage:     &types.Usage{PromptTokens: 400, CompletionTokens: 120},
		LatencyMs: 812,
	}
	ctrl := controlArm{Usage: &types.Usage{PromptTokens: 400, CompletionTokens: 150}, LatencyMs: 1430}
	pw := judge.PairwiseResult{VariantPreference: 0.5, Winner: "tie", RubricVersion: "v1"}

	if err := rec.recordPairwise(context.Background(), "t1", "evt1", "exp1", "candidate", "single_turn_qa", pw, rr, ctrl); err != nil {
		t.Fatalf("recordPairwise: %v", err)
	}
	sb := shadowBlock(t, <-got)
	if sb["variant_latency_ms"] != float64(812) {
		t.Errorf("variant_latency_ms = %v, want 812", sb["variant_latency_ms"])
	}
	if sb["control_latency_ms"] != float64(1430) {
		t.Errorf("control_latency_ms = %v, want 1430", sb["control_latency_ms"])
	}
	// The economics are unchanged by the new fields.
	if sb["variant_output_tokens"] != float64(120) || sb["control_output_tokens"] != float64(150) {
		t.Errorf("token fields changed: %v", sb)
	}
}

func TestRecordPairwiseOmitsUnmeasuredLatency(t *testing.T) {
	rec, got := captureRecorder(t)
	rr := replayResult{Text: "answer", Model: "gpt-5.4-mini", FinishReason: "stop"} // LatencyMs 0
	pw := judge.PairwiseResult{VariantPreference: 1, Winner: "variant", RubricVersion: "v1"}

	if err := rec.recordPairwise(context.Background(), "t1", "evt1", "exp1", "candidate", "rag", pw, rr, controlArm{}); err != nil {
		t.Fatalf("recordPairwise: %v", err)
	}
	sb := shadowBlock(t, <-got)
	for _, f := range []string{"variant_latency_ms", "control_latency_ms"} {
		if _, ok := sb[f]; ok {
			t.Errorf("%s present although nothing was measured — absent and zero are different facts", f)
		}
	}
}

func TestControlLatencyMs(t *testing.T) {
	if got := controlLatencyMs(nil, time.Now()); got != 0 {
		t.Errorf("nil collector: got %d, want 0 (not measured)", got)
	}

	// No forward stamped: the vendor was never called, nothing to measure.
	c := instrumentation.NewCollector()
	if got := controlLatencyMs(c, time.Now()); got != 0 {
		t.Errorf("unstamped forward: got %d, want 0", got)
	}

	// Non-streamed: forward → the judge hook (now).
	ctx := instrumentation.WithCollector(context.Background(), c)
	instrumentation.StampForwarded(ctx)
	fwd := *c.Snapshot().RequestForwardedAt
	if got := controlLatencyMs(c, fwd.Add(1500*time.Millisecond)); got != 1500 {
		t.Errorf("non-streamed: got %d, want 1500", got)
	}

	// Streamed: forward → last chunk, whatever time the hook runs at.
	instrumentation.StampLastChunk(ctx)
	last := *c.Snapshot().LastChunkAt
	want := last.Sub(fwd).Milliseconds()
	if got := controlLatencyMs(c, last.Add(time.Hour)); got != want {
		t.Errorf("streamed: got %d, want %d (forward to last chunk, not to the hook)", got, want)
	}

	// A clock that runs backwards must not produce a negative latency.
	c2 := instrumentation.NewCollector()
	ctx2 := instrumentation.WithCollector(context.Background(), c2)
	instrumentation.StampForwarded(ctx2)
	if got := controlLatencyMs(c2, (*c2.Snapshot().RequestForwardedAt).Add(-time.Second)); got != 0 {
		t.Errorf("negative interval: got %d, want 0", got)
	}
}

func TestTimedCallMeasuresAndPassesThrough(t *testing.T) {
	v, ms, err := timedCall(func() (int, error) {
		time.Sleep(20 * time.Millisecond)
		return 7, nil
	})
	if err != nil || v != 7 {
		t.Fatalf("timedCall returned (%d, %v), want (7, nil)", v, err)
	}
	if ms < 20 {
		t.Errorf("latency = %dms, want >= 20", ms)
	}

	// An instant call still reads as measured (>= 1), never as unmeasured 0.
	_, ms, _ = timedCall(func() (int, error) { return 0, nil })
	if ms < 1 {
		t.Errorf("instant call latency = %d, want >= 1", ms)
	}

	boom := errors.New("boom")
	if _, _, err := timedCall(func() (int, error) { return 0, boom }); !errors.Is(err, boom) {
		t.Errorf("error not passed through: %v", err)
	}
}
