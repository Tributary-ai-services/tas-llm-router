package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/instrumentation"
)

// AIQG-139: a same-provider chain hop (openai/gpt-3.5-turbo ->
// openai/gpt-4o-mini) left only the served model on both events.

func sameProviderHopView() RoutingView {
	return RoutingView{
		Vendor: "openai", Model: "gpt-4o-mini",
		RequestedModel: "gpt-3.5-turbo", RequestedVendor: "openai",
		FallbackHops: []FallbackHop{{Provider: "openai", Model: "gpt-3.5-turbo",
			Outcome: HopSkippedLimit, Class: "context_overflow"}},
		RoutingReason: []string{"cost-optimized", "fallback tier 1: openai → openai/gpt-4o-mini on context_overflow"},
		AttemptCount:  2, FallbackUsed: true, RetrySet: true,
	}
}

func TestBuild_RecordsWhatWasAskedForAndEveryHop(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqEnv, respEnv := Build(r, AIQGHeadersView{}, sameProviderHopView(), TokenView{}, instrumentation.Snapshot{}, BuildOptions{HTTPStatus: 200})

	if reqEnv.Data.RequestedModel != "gpt-3.5-turbo" || reqEnv.Data.RequestedVendor != "openai" {
		t.Errorf("request event requested = %q/%q", reqEnv.Data.RequestedVendor, reqEnv.Data.RequestedModel)
	}
	d := respEnv.Data
	if d.RequestedModel != "gpt-3.5-turbo" || d.RequestedVendor != "openai" || d.Model != "gpt-4o-mini" {
		t.Errorf("response event requested=%q/%q served=%q", d.RequestedVendor, d.RequestedModel, d.Model)
	}
	if len(d.FallbackHops) != 1 || d.FallbackHops[0].Outcome != HopSkippedLimit {
		t.Errorf("fallback_hops = %+v", d.FallbackHops)
	}
	if d.AttemptCount != 2 || !d.FallbackUsed || len(d.RoutingReason) != 2 {
		t.Errorf("attempt_count=%d fallback_used=%v routing_reason=%v", d.AttemptCount, d.FallbackUsed, d.RoutingReason)
	}
	// A same-provider hop is not a vendor switch.
	if d.RoutedVendor != "" || len(d.FallbackFrom) != 0 {
		t.Errorf("routed_vendor=%q fallback_from=%v", d.RoutedVendor, d.FallbackFrom)
	}

	raw, _ := json.Marshal(d)
	for _, k := range []string{`"requested_model":"gpt-3.5-turbo"`, `"fallback_hops":[{"provider":"openai","model":"gpt-3.5-turbo","outcome":"skipped_limit","class":"context_overflow"}]`, `"attempt_count":2`, `"fallback_used":true`} {
		if !strings.Contains(string(raw), k) {
			t.Errorf("payload missing %s", k)
		}
	}
}

// attempt_count is absent, not 0, when the routing layer never reported it —
// the same condition that leaves Reliability nil.
func TestBuild_AttemptCountAbsentWhenUnreported(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	_, respEnv := Build(r, AIQGHeadersView{}, RoutingView{AttemptCount: 3, FallbackUsed: true}, TokenView{}, instrumentation.Snapshot{}, BuildOptions{HTTPStatus: 200})
	raw, _ := json.Marshal(respEnv.Data)
	for _, k := range []string{"attempt_count", "fallback_used", "fallback_hops", "requested_model", "routing_reason"} {
		if strings.Contains(string(raw), `"`+k+`"`) {
			t.Errorf("%s serialized with nothing to report: %s", k, raw)
		}
	}
}

func TestLogEmitter_PromotesHopsAndRoutingOutcome(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	reqEnv, respEnv := Build(r, AIQGHeadersView{}, sameProviderHopView(), TokenView{}, instrumentation.Snapshot{}, BuildOptions{HTTPStatus: 200})

	cap := &fieldCapture{}
	l := logrus.New()
	l.SetOutput(testWriter{t})
	l.AddHook(cap)
	if err := (&LogEmitter{Logger: l}).Emit(context.Background(), reqEnv, respEnv); err != nil {
		t.Fatal(err)
	}
	reqLine, respLine := cap.entries[0], cap.entries[1]
	requireField(t, reqLine, "requested_model", "gpt-3.5-turbo")
	requireField(t, reqLine, "requested_vendor", "openai")
	requireField(t, respLine, "requested_model", "gpt-3.5-turbo")
	requireField(t, respLine, "requested_vendor", "openai")
	requireField(t, respLine, "fallback_hops", "openai/gpt-3.5-turbo")
	requireField(t, respLine, "attempt_count", 2)
	requireField(t, respLine, "fallback_used", true)
	requireField(t, respLine, "routing_reason", "cost-optimized; fallback tier 1: openai → openai/gpt-4o-mini on context_overflow")
	for _, k := range []string{"routed_vendor", "fallback_from"} {
		if _, ok := respLine[k]; ok {
			t.Errorf("%s promoted for a same-provider hop", k)
		}
	}
}

func TestLogEmitter_NoRoutingOutcomeFieldsWhenAbsent(t *testing.T) {
	cap := &fieldCapture{}
	l := logrus.New()
	l.SetOutput(testWriter{t})
	l.AddHook(cap)
	_ = (&LogEmitter{Logger: l}).Emit(context.Background(), RequestEnvelope{}, ResponseEnvelope{})
	for _, k := range []string{"requested_model", "requested_vendor", "fallback_hops", "attempt_count", "fallback_used", "routing_reason"} {
		if _, ok := cap.entries[1][k]; ok {
			t.Errorf("%s promoted with nothing to report", k)
		}
		if _, ok := cap.entries[0][k]; ok && strings.HasPrefix(k, "requested") {
			t.Errorf("%s on the request line with nothing to report", k)
		}
	}
}
