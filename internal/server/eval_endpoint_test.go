package server

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/credentials"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

// Pins the contract of POST /internal/aiqg/eval/complete (Plan #24 1e), the
// label worker's way of judging through the gateway rather than calling a
// vendor itself.

const evalTestToken = "internal-secret"

// usageProvider is a scriptProvider that reports usage, so spend is countable.
type usageProvider struct {
	scriptProvider
	text string
}

func (p *usageProvider) ChatCompletion(ctx context.Context, req *types.ChatRequest) (*types.ChatResponse, error) {
	p.record(ctx, req)
	if p.chatErr != nil {
		return nil, p.chatErr
	}
	return &types.ChatResponse{
		ID: "r", Object: "chat.completion", Model: req.Model,
		Choices: []types.Choice{{Message: types.Message{Role: "assistant", Content: p.text}, FinishReason: "stop"}},
		Usage:   &types.Usage{PromptTokens: 1000, CompletionTokens: 500, TotalTokens: 1500},
	}, nil
}

type evalRig struct {
	s    *Server
	prov *usageProvider
	em   *captureEmitter
}

func newEvalRig(t *testing.T, creds *credentials.Resolver) *evalRig {
	t.Helper()
	lg := logrus.New()
	lg.SetLevel(logrus.PanicLevel)
	prov := &usageProvider{
		scriptProvider: scriptProvider{name: pricedVendor, models: []types.ModelInfo{{Name: pricedModel, MaxContextWindow: 200000, MaxOutputTokens: 8000}}},
		text:           `{"verdict":"pass"}`,
	}
	r := routing.NewRouter(lg)
	r.RegisterProvider(pricedVendor, prov)
	em := &captureEmitter{}
	s := &Server{logger: lg, router: r,
		evalRunner:    newEvalRunner(r, em, "us-test", creds, lg),
		evalAuthToken: evalTestToken}
	return &evalRig{s: s, prov: prov, em: em}
}

func validEvalBody() map[string]any {
	return map[string]any{
		"tenant_id":       "tenant-1",
		"aiqg_account_id": "acct-1",
		"source_app":      "label-worker",
		"parent_event_id": "resp-evt-9",
		"purpose":         "label_judge",
		"label_model":     "training-localization@1",
		"model":           pricedModel,
		"system":          "You grade translations.",
		"user":            "Source: Range\nTranslation: Autonomie",
	}
}

func (rig *evalRig) do(t *testing.T, auth string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var buf []byte
	switch b := body.(type) {
	case string:
		buf = []byte(b)
	default:
		buf, _ = json.Marshal(b)
	}
	req := httptest.NewRequest(http.MethodPost, evalCompletePath, bytes.NewReader(buf))
	req.Header.Set("Content-Type", "application/json")
	if auth != "" {
		req.Header.Set("Internal-Auth", auth)
	}
	rec := httptest.NewRecorder()
	rig.s.handleEvalComplete(rec, req)
	return rec
}

func errCode(t *testing.T, rec *httptest.ResponseRecorder) (string, map[string]string) {
	t.Helper()
	var out struct {
		Error map[string]string `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("error body not JSON: %q", rec.Body.String())
	}
	return out.Error["code"], out.Error
}

func TestEvalComplete_Auth(t *testing.T) {
	cases := []struct {
		name string
		auth string
		want int
	}{
		{"missing", "", http.StatusUnauthorized},
		{"wrong", "not-the-token", http.StatusUnauthorized},
		{"prefix of the token", evalTestToken[:4], http.StatusUnauthorized},
		{"right", evalTestToken, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newEvalRig(t, nil)
			rec := rig.do(t, tc.auth, validEvalBody())
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d (%s)", rec.Code, tc.want, rec.Body.String())
			}
			if tc.want == http.StatusUnauthorized {
				if code, _ := errCode(t, rec); code != "internal_auth" {
					t.Errorf("code = %q, want internal_auth", code)
				}
				if rig.prov.n() != 0 {
					t.Error("an unauthenticated request must not reach a vendor")
				}
			}
		})
	}
}

func TestEvalComplete_Validation(t *testing.T) {
	with := func(k string, v any) map[string]any {
		b := validEvalBody()
		if v == nil {
			delete(b, k)
		} else {
			b[k] = v
		}
		return b
	}
	cases := []struct {
		name string
		body any
	}{
		{"not json", "{nope"},
		{"missing tenant_id", with("tenant_id", nil)},
		{"blank tenant_id", with("tenant_id", "  ")},
		{"missing parent_event_id", with("parent_event_id", nil)},
		{"missing purpose", with("purpose", nil)},
		{"unknown purpose", with("purpose", "judge")},
		{"missing model", with("model", nil)},
		{"missing user", with("user", nil)},
		{"negative max_tokens", with("max_tokens", -1)},
		{"max_tokens over cap", with("max_tokens", 4097)},
		{"body over 1 MiB", with("user", strings.Repeat("x", 1<<20))},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rig := newEvalRig(t, nil)
			rec := rig.do(t, evalTestToken, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
			}
			if code, _ := errCode(t, rec); code != "invalid_request" {
				t.Errorf("code = %q, want invalid_request", code)
			}
			if rig.prov.n() != 0 {
				t.Error("an invalid request must not reach a vendor")
			}
		})
	}
}

func TestEvalComplete_MaxTokensDefaultAndPassThrough(t *testing.T) {
	for _, tc := range []struct {
		in   any
		want int
	}{{nil, 1024}, {0, 1024}, {300, 300}, {4096, 4096}} {
		rig := newEvalRig(t, nil)
		b := validEvalBody()
		if tc.in != nil {
			b["max_tokens"] = tc.in
		}
		if rec := rig.do(t, evalTestToken, b); rec.Code != http.StatusOK {
			t.Fatalf("max_tokens %v: status %d", tc.in, rec.Code)
		}
		if got := rig.prov.maxTokens[0]; got != tc.want {
			t.Errorf("max_tokens %v: vendor saw %d, want %d", tc.in, got, tc.want)
		}
	}
}

func TestEvalComplete_VendorExcludedMakesNoCall(t *testing.T) {
	for _, excl := range [][]string{{"anthropic"}, {"openai", "ANTHROPIC"}, {" Anthropic "}} {
		rig := newEvalRig(t, nil)
		b := validEvalBody()
		b["exclude_vendors"] = excl
		rec := rig.do(t, evalTestToken, b)
		if rec.Code != http.StatusConflict {
			t.Fatalf("exclude %v: status = %d, want 409 (%s)", excl, rec.Code, rec.Body.String())
		}
		code, e := errCode(t, rec)
		if code != "vendor_excluded" || e["vendor"] != "anthropic" {
			t.Errorf("exclude %v: error = %v", excl, e)
		}
		if rig.prov.n() != 0 {
			t.Errorf("exclude %v: vendor was called %d times, want 0", excl, rig.prov.n())
		}
		if len(rig.em.resps) != 0 {
			t.Errorf("exclude %v: no call, so no eval event", excl)
		}
	}
	// A different vendor excluded does not block this one.
	rig := newEvalRig(t, nil)
	b := validEvalBody()
	b["exclude_vendors"] = []string{"openai"}
	if rec := rig.do(t, evalTestToken, b); rec.Code != http.StatusOK {
		t.Fatalf("excluding another vendor: status %d", rec.Code)
	}
}

func TestEvalComplete_SuccessMetersAndEmitsSynthetic(t *testing.T) {
	spendBefore := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathLabelJudge))
	judgeSpendBefore := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathJudge))

	rig := newEvalRig(t, nil)
	rec := rig.do(t, evalTestToken, validEvalBody())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
	}
	var out evalCompleteResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Text != `{"verdict":"pass"}` || out.Vendor != pricedVendor || out.Model != pricedModel {
		t.Errorf("response = %+v", out)
	}
	if out.Usage.PromptTokens != 1000 || out.Usage.CompletionTokens != 500 {
		t.Errorf("usage = %+v", out.Usage)
	}
	if rig.prov.n() != 1 {
		t.Fatalf("vendor calls = %d, want 1", rig.prov.n())
	}

	inRate, outRate, ok := clear.LookupPricing(pricedVendor, pricedModel)
	if !ok {
		t.Fatalf("no pricing for %s:%s", pricedVendor, pricedModel)
	}
	want := inRate + 0.5*outRate
	if got := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathLabelJudge)) - spendBefore; math.Abs(got-want) > epsilon {
		t.Errorf("label_judge spend delta = %v, want %v", got, want)
	}
	if got := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathJudge)) - judgeSpendBefore; math.Abs(got) > epsilon {
		t.Errorf("label-judge spend leaked into the judge path: %v", got)
	}

	if len(rig.em.resps) != 1 {
		t.Fatalf("eval events = %d, want 1", len(rig.em.resps))
	}
	d := rig.em.resps[0].Data
	if !d.Synthetic || d.SyntheticReason != events.SyntheticGatewayEval {
		t.Errorf("event must be synthetic gateway_eval: %v/%q", d.Synthetic, d.SyntheticReason)
	}
	if d.TenantID != "tenant-1" || d.AIQGAccountID != "acct-1" || d.SourceApp != "label-worker" {
		t.Errorf("attribution = %q/%q/%q", d.TenantID, d.AIQGAccountID, d.SourceApp)
	}
	if d.AgentContext == nil || d.AgentContext.ParentStepID != "resp-evt-9" {
		t.Errorf("parent_step_id must be the judged response event: %+v", d.AgentContext)
	}
	if d.Labels["label_model"] != "training-localization@1" || d.Labels["eval_purpose"] != "label_judge" {
		t.Errorf("labels = %v", d.Labels)
	}
	if d.Vendor != pricedVendor || d.Model != pricedModel {
		t.Errorf("event vendor/model = %q/%q", d.Vendor, d.Model)
	}
}

func TestEvalComplete_BYOKSkip(t *testing.T) {
	creds := credResolverFor(t, http.StatusOK, map[string]any{"found": false, "allow_shared_fallback": false})
	rig := newEvalRig(t, creds)
	rec := rig.do(t, evalTestToken, validEvalBody())
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 (%s)", rec.Code, rec.Body.String())
	}
	if code, _ := errCode(t, rec); code != "byok_skipped" {
		t.Errorf("code = %q, want byok_skipped", code)
	}
	if rig.prov.n() != 0 {
		t.Error("a BYOK-only tenant with no key must not be judged on the shared key")
	}
}

func TestEvalComplete_StoredBYOKKeyIsUsed(t *testing.T) {
	creds := credResolverFor(t, http.StatusOK, map[string]any{"found": true, "api_key": "sk-tenant", "allow_shared_fallback": false})
	rig := newEvalRig(t, creds)
	if rec := rig.do(t, evalTestToken, validEvalBody()); rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if got := rig.prov.keys[0]; got != "sk-tenant" {
		t.Errorf("vendor key = %q, want the tenant's own", got)
	}
}

func TestEvalComplete_VendorFailureIs502(t *testing.T) {
	rig := newEvalRig(t, nil)
	rig.prov.chatErr = errors.New("upstream exploded")
	rec := rig.do(t, evalTestToken, validEvalBody())
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", rec.Code)
	}
	if code, _ := errCode(t, rec); code != "judge_call_failed" {
		t.Errorf("code = %q", code)
	}
}

func TestEvalComplete_RouteFailureIs502(t *testing.T) {
	rig := newEvalRig(t, nil)
	b := validEvalBody()
	b["model"] = "no-such-model"
	rec := rig.do(t, evalTestToken, b)
	if rec.Code != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502 (%s)", rec.Code, rec.Body.String())
	}
	if rig.prov.n() != 0 {
		t.Error("unroutable model must not reach a vendor")
	}
}

// Mounted only when the token is configured.
func TestEvalComplete_MountedOnlyWithToken(t *testing.T) {
	for _, tc := range []struct {
		name  string
		token string
		want  int
	}{{"no token", "", http.StatusNotFound}, {"token", evalTestToken, http.StatusUnauthorized}} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newEvalRig(t, nil)
			if tc.token == "" {
				rig.s.evalRunner, rig.s.evalAuthToken = nil, ""
			}
			h := rig.s.setupRoutes()
			req := httptest.NewRequest(http.MethodPost, evalCompletePath, strings.NewReader("{}"))
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

// Plan #24 3b: the bake-off's candidate and judge calls.

func bakeoffBody(purpose string) map[string]any {
	b := validEvalBody()
	delete(b, "parent_event_id")
	b["purpose"] = purpose
	b["run_id"] = "run-42"
	b["source_app"] = "aiqg-bakeoff"
	return b
}

func TestEvalComplete_BakeoffPurposes(t *testing.T) {
	for _, p := range []string{"bakeoff_candidate", "bakeoff_judge"} {
		t.Run(p, func(t *testing.T) {
			before := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathBakeoff))
			ljBefore := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathLabelJudge))
			rig := newEvalRig(t, nil)
			rec := rig.do(t, evalTestToken, bakeoffBody(p))
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
			}
			if got := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathBakeoff)) - before; got <= 0 {
				t.Errorf("bakeoff spend delta = %v, want > 0", got)
			}
			if got := testutil.ToFloat64(metrics.UnbilledSpendUSDTotal.WithLabelValues(metrics.SpendPathLabelJudge)) - ljBefore; math.Abs(got) > epsilon {
				t.Errorf("bake-off spend leaked into label_judge: %v", got)
			}
			if len(rig.em.resps) != 1 {
				t.Fatalf("eval events = %d, want 1", len(rig.em.resps))
			}
			d := rig.em.resps[0].Data
			if !d.Synthetic {
				t.Error("a bake-off call must be synthetic, never tenant traffic")
			}
			if d.Labels["evidence_tier"] != "bakeoff" || d.Labels["bakeoff_run_id"] != "run-42" || d.Labels["eval_purpose"] != p {
				t.Errorf("labels = %v", d.Labels)
			}
		})
	}
	t.Run("run_id required", func(t *testing.T) {
		rig := newEvalRig(t, nil)
		b := bakeoffBody("bakeoff_candidate")
		delete(b, "run_id")
		rec := rig.do(t, evalTestToken, b)
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400", rec.Code)
		}
		if rig.prov.n() != 0 {
			t.Error("no vendor call on a bad request")
		}
	})
}

func TestEvalComplete_ProviderAllowlist(t *testing.T) {
	t.Run("denied vendor makes no call", func(t *testing.T) {
		rig := newEvalRig(t, nil)
		b := bakeoffBody("bakeoff_candidate")
		b["providers"] = map[string]any{"deny": []map[string]string{{"vendor": pricedVendor}}}
		rec := rig.do(t, evalTestToken, b)
		if rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403 (%s)", rec.Code, rec.Body.String())
		}
		if code, _ := errCode(t, rec); code != "provider_not_allowed" {
			t.Errorf("code = %q", code)
		}
		if rig.prov.n() != 0 || len(rig.em.resps) != 0 {
			t.Errorf("a refused call must cost nothing: calls=%d events=%d", rig.prov.n(), len(rig.em.resps))
		}
	})
	t.Run("allowed vendor is served", func(t *testing.T) {
		rig := newEvalRig(t, nil)
		b := bakeoffBody("bakeoff_candidate")
		b["providers"] = map[string]any{"allow": []map[string]string{{"vendor": pricedVendor}}}
		if rec := rig.do(t, evalTestToken, b); rec.Code != http.StatusOK {
			t.Fatalf("status = %d (%s)", rec.Code, rec.Body.String())
		}
	})
	t.Run("invalid policy is 400", func(t *testing.T) {
		rig := newEvalRig(t, nil)
		b := bakeoffBody("bakeoff_candidate")
		b["providers"] = map[string]any{"allow": []map[string]string{{}}}
		if rec := rig.do(t, evalTestToken, b); rec.Code != http.StatusBadRequest {
			t.Fatalf("status = %d, want 400 (%s)", rec.Code, rec.Body.String())
		}
	})
	t.Run("label judge obeys it too", func(t *testing.T) {
		rig := newEvalRig(t, nil)
		b := validEvalBody()
		b["providers"] = map[string]any{"deny": []map[string]string{{"vendor": pricedVendor}}}
		if rec := rig.do(t, evalTestToken, b); rec.Code != http.StatusForbidden {
			t.Fatalf("status = %d, want 403", rec.Code)
		}
	})
}
