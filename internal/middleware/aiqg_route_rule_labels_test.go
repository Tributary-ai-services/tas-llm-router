package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	matcher "github.com/Tributary-ai-services/aether-shared/go-aiqg-matcher"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/policy"
)

// fakeDashboard stands in for aiqg-dashboard-be's POST /internal/policy/resolve
// with one locale-group route rule, evaluated by the shared matcher exactly as
// the dashboard evaluates it: a labels rule is considered only for a caller
// that declares labels_supplied.
type fakeDashboard struct {
	mu     sync.Mutex
	bodies []map[string]any
}

const localeRuleMatcher = `{"labels":{"locale":["en-CA","es-US","fr-CA"]}}`

func (f *fakeDashboard) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Model          string            `json:"model"`
		WorkflowType   string            `json:"workflow_type"`
		SourceApp      string            `json:"source_app"`
		Path           string            `json:"path"`
		Labels         map[string]string `json:"labels"`
		LabelsSupplied bool              `json:"labels_supplied"`
	}
	raw := map[string]any{}
	dec := json.NewDecoder(r.Body)
	if err := dec.Decode(&raw); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	b, _ := json.Marshal(raw)
	_ = json.Unmarshal(b, &body)
	f.mu.Lock()
	f.bodies = append(f.bodies, raw)
	f.mu.Unlock()

	m, err := matcher.Parse(json.RawMessage(localeRuleMatcher))
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	resp := map[string]any{"bundle_id": "", "bundle_name": "(default)", "source": "default"}
	if body.LabelsSupplied && m.Matches(matcher.Attrs{
		Model: body.Model, WorkflowType: body.WorkflowType, SourceApp: body.SourceApp,
		Path: body.Path, Labels: body.Labels,
	}) {
		resp["target"] = map[string]string{"provider": "anthropic", "model": "claude-haiku-4-5", "source": "route_rule"}
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// targetProbe stands in for the completion handler: it re-resolves at routing
// time, exactly as server.go does, and records the target each resolve left.
type targetProbe struct {
	atReceipt *policy.Target
	atRouting *policy.Target
}

func (p *targetProbe) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.atReceipt = ResolvedTarget(r.Context())
	ResolveBundleForRouting(r.Context(), "claude-sonnet-4-5", "", r.URL.Path)
	p.atRouting = ResolvedTarget(r.Context())
	w.WriteHeader(http.StatusOK)
}

func runRouteRuleLabelled(t *testing.T, labels []string) (*fakeDashboard, *targetProbe) {
	t.Helper()
	dash := &fakeDashboard{}
	srv := httptest.NewServer(dash)
	t.Cleanup(srv.Close)
	pr, err := policy.NewDashboardResolver(srv.URL, "secret")
	if err != nil {
		t.Fatal(err)
	}
	probe := &targetProbe{}
	mw := NewAIQG(AIQGConfig{Strict: true, Logger: silentLogger(), Resolver: acceptAllResolver{}, PolicyResolver: pr})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc123")
	req.Header.Set("Authorization", "Bearer sk-customer")
	for _, l := range labels {
		req.Header.Add("TAS-Labels", l)
	}
	rec := httptest.NewRecorder()
	mw(probe).ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("code=%d body=%s", rec.Code, rec.Body.String())
	}
	return dash, probe
}

// TAS-Labels: locale=fr-CA reaches the resolver on both resolves and gets the
// locale-group rule; de-DE does not.
func TestAIQG_RouteRuleSelectsLocaleGroup(t *testing.T) {
	dash, probe := runRouteRuleLabelled(t, []string{"locale=fr-CA; channel=app"})
	for name, tg := range map[string]*policy.Target{"receipt": probe.atReceipt, "routing": probe.atRouting} {
		if tg == nil || tg.Model != "claude-haiku-4-5" || tg.Source != "route_rule" {
			t.Fatalf("%s: fr-CA should get the locale-group rule, got %+v", name, tg)
		}
	}
	if len(dash.bodies) != 2 {
		t.Fatalf("want a receipt and a routing resolve, got %d", len(dash.bodies))
	}
	for i, b := range dash.bodies {
		if b["labels_supplied"] != true {
			t.Fatalf("resolve %d: labels_supplied=%v", i, b["labels_supplied"])
		}
		l, _ := b["labels"].(map[string]any)
		if l["locale"] != "fr-CA" || l["channel"] != "app" {
			t.Fatalf("resolve %d: labels=%v", i, b["labels"])
		}
	}

	_, probe = runRouteRuleLabelled(t, []string{"locale=de-DE"})
	if probe.atReceipt != nil || probe.atRouting != nil {
		t.Fatalf("de-DE must not get the locale-group rule: receipt=%+v routing=%+v", probe.atReceipt, probe.atRouting)
	}

	// target_locale wins over locale, '_' and case are ignored.
	_, probe = runRouteRuleLabelled(t, []string{"locale=de-DE", "target_locale=FR_ca"})
	if probe.atRouting == nil {
		t.Fatal("target_locale=FR_ca is fr-CA and wins over locale=de-DE")
	}
}

// A request with no TAS-Labels still declares labels_supplied, so the resolver
// can tell "carried none" from "caller cannot say" — and it matches no labels
// rule.
func TestAIQG_RouteRuleNoLabels(t *testing.T) {
	dash, probe := runRouteRuleLabelled(t, nil)
	if probe.atReceipt != nil || probe.atRouting != nil {
		t.Fatalf("an unlabelled request matched a labels rule: %+v %+v", probe.atReceipt, probe.atRouting)
	}
	for i, b := range dash.bodies {
		if b["labels_supplied"] != true {
			t.Fatalf("resolve %d: labels_supplied=%v", i, b["labels_supplied"])
		}
		if _, ok := b["labels"]; ok {
			t.Fatalf("resolve %d: labels sent for an unlabelled request: %v", i, b["labels"])
		}
	}
}
