package middleware

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/experiments"
)

// staticExperiments is a Loader returning a fixed list for every tenant.
type staticExperiments struct{ exps []experiments.Experiment }

func (s staticExperiments) ActiveForTenant(context.Context, string) ([]experiments.Experiment, error) {
	return s.exps, nil
}

// routingProbe stands in for the chat-completion handler: it resolves the
// experiment at routing time, exactly as server.go does, and records the
// decision.
type routingProbe struct {
	called   bool
	decision *experiments.Decision
}

func (p *routingProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.called = true
	p.decision = ResolveExperimentForRouting(r.Context(), "claude-sonnet-4-5", "", r.URL.Path)
	w.WriteHeader(http.StatusOK)
}

// A locale-group cohort as aiqg-dashboard-be stores it: the group's member
// locales, resolved when the experiment was created.
func localeGroupResolver(t *testing.T) *experiments.Resolver {
	t.Helper()
	var e experiments.Experiment
	raw := `{"id":"exp-locale","tenant_id":"t1","status":"dry_run",
	  "cohort":{"labels":{"locale":["de-DE","fr-CA"]}},
	  "assignment":{"key_source":"request"},
	  "guardrails":{"max_traffic_pct":100,"shadow_eval_pct":100},
	  "variants":[{"key":"control","weight":100},{"key":"candidate","weight":0,"override":{"model":"claude-haiku-4-5"}}]}`
	if err := json.Unmarshal([]byte(raw), &e); err != nil {
		t.Fatal(err)
	}
	return experiments.NewResolver(staticExperiments{exps: []experiments.Experiment{e}}, time.Minute)
}

func runLabelled(t *testing.T, res *experiments.Resolver, labels []string) (*httptest.ResponseRecorder, *routingProbe) {
	t.Helper()
	probe := &routingProbe{}
	mw := NewAIQG(AIQGConfig{Strict: true, Logger: silentLogger(), Resolver: acceptAllResolver{}, Experiments: res})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc123")
	req.Header.Set("Authorization", "Bearer sk-customer")
	for _, l := range labels {
		req.Header.Add("TAS-Labels", l)
	}
	rec := httptest.NewRecorder()
	mw(probe).ServeHTTP(rec, req)
	return rec, probe
}

func TestAIQG_LocaleLabelLandsInLabelsCohort(t *testing.T) {
	res := localeGroupResolver(t)

	rec, probe := runLabelled(t, res, []string{"locale=de-DE; channel=app"})
	if rec.Code != http.StatusOK || !probe.called {
		t.Fatalf("code=%d called=%v", rec.Code, probe.called)
	}
	if probe.decision == nil || probe.decision.ExperimentID != "exp-locale" || probe.decision.Variant != "control" {
		t.Fatalf("TAS-Labels: locale=de-DE should land in the locale cohort, got %+v", probe.decision)
	}
	if probe.decision.Apply {
		t.Fatal("a dry_run shadow cohort must not reroute")
	}

	// Repeated header, comma-folded, target_locale spelling, odd case.
	_, probe = runLabelled(t, res, []string{"channel=app", "target_locale=FR_ca"})
	if probe.decision == nil || probe.decision.ExperimentID != "exp-locale" {
		t.Fatalf("target_locale=FR_ca should land, got %+v", probe.decision)
	}
}

func TestAIQG_NoLocaleLabelStaysOutOfLabelsCohort(t *testing.T) {
	res := localeGroupResolver(t)
	for name, labels := range map[string][]string{
		"no header":     nil,
		"other label":   {"channel=app"},
		"other locale":  {"locale=ko-US"},
		"language only": {"locale=de"},
	} {
		rec, probe := runLabelled(t, res, labels)
		if rec.Code != http.StatusOK || !probe.called {
			t.Fatalf("%s: code=%d", name, rec.Code)
		}
		if probe.decision != nil {
			t.Fatalf("%s: request landed in the locale cohort: %+v", name, probe.decision)
		}
	}
}

// A malformed TAS-Labels header is a 400 before routing: the request never
// reaches the cohort matcher, so it cannot land in a cohort.
func TestAIQG_MalformedLabelsNeverReachCohort(t *testing.T) {
	res := localeGroupResolver(t)
	for _, h := range []string{"locale", "Locale=de-DE", "locale=de-DE; locale=fr-CA", "locale="} {
		rec, probe := runLabelled(t, res, []string{h})
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("%q: code=%d want 400", h, rec.Code)
		}
		if probe.called {
			t.Fatalf("%q: downstream ran for a malformed header", h)
		}
	}
}
