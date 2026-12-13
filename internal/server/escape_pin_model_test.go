package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/upstreamkey"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/breaker"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/policy"
)

// AIQG-149: when a pinned provider cannot be used and routing enters the rule's
// fallback chain BEFORE any attempt, the tier's model must travel with the
// tier's provider. It did not: the caller's model went to the tier's provider,
// which 404'd, while routing_reason said "entered fallback chain at tier 1
// (ollama/qwen2.5:0.5b)". Found by the 2026-12-12 breaker live proof.

// escapeRig: "primary" serves small, "backup" serves only big, and the rule
// pins primary with a one-tier chain to backup/big.
func escapeRig(t *testing.T) *rrRig {
	t.Helper()
	rig := newRRRig(t, true)
	// newRRRig's "third" would serve anything (no model list); leave it out so
	// nothing but the chain can take the request.
	r := routing.NewRouter(rig.s.logger)
	r.RegisterProvider("primary", rig.primary)
	r.RegisterProvider("backup", rig.backup)
	rig.s.router = r
	rig.third = nil
	return rig
}

// tripPrimary opens primary's provider-wide breaker and waits for the health
// pass that refreshes the ejection cache candidate filtering reads.
func tripPrimary(t *testing.T, rig *rrRig) {
	t.Helper()
	rig.s.router.SetBreaker(breaker.New(breaker.NewMemoryStore(), breaker.Config{ConsecutiveErrors: 1, EjectFor: time.Minute}))
	rig.s.router.SetBreakerDefaultEnabled(true)
	rig.s.router.RecordOutcome(context.Background(), "primary", "small", breaker.ServerError)
	hctx, stop := context.WithCancel(context.Background())
	t.Cleanup(stop)
	rig.s.router.StartHealthChecks(hctx)
	deadline := time.Now().Add(5 * time.Second)
	for rig.s.router.ProviderHealthy(hctx, "primary") || !rig.s.router.ProviderHealthy(hctx, "backup") {
		if time.Now().After(deadline) {
			t.Fatal("health pass never saw primary ejected and backup healthy")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func pinnedCtx(pin string, fb *resilience.Fallback) (context.Context, *middleware.Routing) {
	ctx := middleware.WithResolvedRoutingForTest(context.Background(), policy.Resolution{
		Source:   "route_rule",
		Target:   &policy.Target{Provider: pin},
		Fallback: fb,
	})
	ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
	rt := middleware.NewRouting()
	return middleware.WithRouting(ctx, rt), rt
}

func serve(t *testing.T, s *Server, ctx context.Context, body string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)).WithContext(ctx)
	s.handleChatCompletion(rec, r)
	return rec
}

func anyReason(reasons []string, sub string) bool {
	for _, r := range reasons {
		if strings.Contains(r, sub) {
			return true
		}
	}
	return false
}

// The live-proof reproduction: pinned provider's breaker open → tier 1 on
// another provider AND another model → that provider receives the tier's model,
// and the event says so. Streaming and non-streaming.
func TestEscapedPin_BreakerOpen_TierGetsItsOwnModel(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "buffered", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := escapeRig(t)
			rig.backup.frames = []*types.ChatChunk{textFrame("from backup"), stopFrame()}
			tripPrimary(t, rig)
			ctx, rt := pinnedCtx("primary", chainTo("backup", "big"))
			body := `{"model":"small","messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"small","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			rec := serve(t, rig.s, ctx, body)
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from backup") {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			if rig.primary.n() != 0 {
				t.Fatalf("the ejected pin was called %d times", rig.primary.n())
			}
			if len(rig.backup.models_) != 1 || rig.backup.models_[0] != "big" {
				t.Fatalf("the tier's provider must be sent the tier's model, got %v", rig.backup.models_)
			}
			snap := rt.Snapshot()
			if snap.Vendor != "backup" || snap.Model != "big" || snap.RequestedModel != "small" {
				t.Errorf("event vendor=%q model=%q requested_model=%q", snap.Vendor, snap.Model, snap.RequestedModel)
			}
			if !anyReason(snap.RoutingReason, "entered fallback chain at tier 1 (backup/big)") ||
				!anyReason(snap.RoutingReason, "sent model big to backup (requested small)") {
				t.Errorf("routing_reason = %v", snap.RoutingReason)
			}
			found := false
			for _, s := range snap.BreakerSkips {
				if s.Provider == "primary" && s.State == "open" {
					found = true
				}
			}
			if !found {
				t.Errorf("breaker_skips = %+v, want primary open", snap.BreakerSkips)
			}
			if len(snap.FallbackHops) != 0 {
				t.Errorf("nothing was attempted and failed, so there is no hop: %+v", snap.FallbackHops)
			}
		})
	}
}

// Same provider, another model: a pin that cannot serve the requested model
// enters a tier on the SAME provider; the provider is sent the tier's model.
func TestEscapedPin_SameProviderTier_SendsTheTiersModel(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "buffered", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := escapeRig(t)
			rig.primary.models = []types.ModelInfo{{Name: "small"}, {Name: "small2"}}
			rig.primary.frames = []*types.ChatChunk{textFrame("from primary"), stopFrame()}
			ctx, rt := pinnedCtx("primary", chainTo("primary", "small2"))
			body := `{"model":"legacy","messages":[{"role":"user","content":"hi"}]}`
			if stream {
				body = `{"model":"legacy","stream":true,"messages":[{"role":"user","content":"hi"}]}`
			}
			rec := serve(t, rig.s, ctx, body)
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			if len(rig.primary.models_) != 1 || rig.primary.models_[0] != "small2" {
				t.Fatalf("primary must be sent the tier's model, got %v", rig.primary.models_)
			}
			snap := rt.Snapshot()
			if snap.Vendor != "primary" || snap.Model != "small2" || snap.RequestedModel != "legacy" {
				t.Errorf("event vendor=%q model=%q requested_model=%q", snap.Vendor, snap.Model, snap.RequestedModel)
			}
		})
	}
}

// A failure on the tier routing already entered resumes the walk at the NEXT
// tier, and the hop records the model that was actually sent.
func TestEscapedPin_TierFailureResumesAfterIt(t *testing.T) {
	rig := escapeRig(t)
	rig.backup.chatErr = errVendorDown
	thirdP := &scriptProvider{name: "spare", models: []types.ModelInfo{{Name: "huge"}}}
	rig.s.router.RegisterProvider("spare", thirdP)
	tripPrimary(t, rig)
	fb := &resilience.Fallback{
		Chain: []resilience.ChainEntry{{Provider: "backup", Model: "big"}, {Provider: "spare", Model: "huge"}},
		On:    []resilience.FailureClass{resilience.FailureVendorError},
	}
	ctx, rt := pinnedCtx("primary", fb)
	rec := serve(t, rig.s, ctx, `{"model":"small","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if rig.backup.n() != 1 {
		t.Errorf("tier 1 must be tried exactly once, was %d", rig.backup.n())
	}
	if len(thirdP.models_) != 1 || thirdP.models_[0] != "huge" {
		t.Errorf("tier 2 got %v", thirdP.models_)
	}
	hops := rt.Snapshot().FallbackHops
	if len(hops) != 1 || hops[0].Provider != "backup" || hops[0].Model != "big" {
		t.Errorf("fallback_hops = %+v, want backup/big", hops)
	}
}

// The caller's fallback_config keeps the caller's model, so it must never move
// the request to a provider that cannot serve it.
func TestRequestFallback_SkipsAProviderThatDoesNotServeTheModel(t *testing.T) {
	rig := escapeRig(t)
	rig.primary.chatErr = errVendorDown
	ctx, _ := ruleCtx(nil, resilience.Limits{})
	req := chatReq(false)
	req.FallbackConfig = &types.FallbackConfig{Enabled: true}
	m := md()
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, m); err == nil {
		t.Fatal("no other provider serves small; the request must fail")
	}
	if rig.backup.n() != 0 {
		t.Fatalf("backup does not serve small and was called %d times", rig.backup.n())
	}
	if !reasonsContain(m, "skipped fallback to backup: it does not serve small") {
		t.Errorf("reasons = %v", m.RoutingReason)
	}
}

// #291: a customer's per-request key is for the provider routing aimed at.
// When routing moved the request elsewhere, that key must not follow it.
func TestPerRequestKey_NeverFollowsADivertedRequest(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": true, "api_key": "sk-mistral-tenant", "credential_id": "cred-mistral", "allow_shared_fallback": false},
	}))
	base := func() *http.Request {
		ctx := middleware.WithRouting(context.Background(), middleware.NewRouting())
		ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
		ctx = middleware.WithHeaders(ctx, middleware.AIQGHeaders{UpstreamAuthorization: "Bearer sk-customer-openai"})
		return httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	}

	// Not diverted: the customer's key goes to the routed provider, as before.
	r := rig.s.applyBYOKKeyFor(httptest.NewRecorder(), base(), "openai", "")
	if got := upstreamkey.For(r.Context(), "openai"); got != "sk-customer-openai" {
		t.Fatalf("routed provider key = %q", got)
	}

	// Diverted from openai to mistral: mistral gets ITS stored key, never the
	// customer's openai key.
	r = rig.s.applyBYOKKeyFor(httptest.NewRecorder(), base(), "mistral", "openai")
	if r == nil {
		t.Fatal("a stored mistral key exists; the request must proceed")
	}
	if got := upstreamkey.For(r.Context(), "mistral"); got != "sk-mistral-tenant" {
		t.Fatalf("diverted provider key = %q, want its own stored key", got)
	}

	// BYOK-only with no key for the diverted-to provider: refused, never the
	// customer's key and never the shared one.
	rig2 := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": false, "allow_shared_fallback": false},
	}))
	rec := httptest.NewRecorder()
	if r := rig2.s.applyBYOKKeyFor(rec, base(), "mistral", "openai"); r != nil {
		t.Fatalf("BYOK-only with no mistral key must be refused, got key %q", upstreamkey.For(r.Context(), "mistral"))
	}
	if rec.Code != http.StatusPaymentRequired {
		t.Errorf("status %d", rec.Code)
	}
}

// Route marks the diversion so the server can keep the key away (end to end
// through Route, not only the helper).
func TestRoute_MarksTheProviderAKeyBelongsTo(t *testing.T) {
	rig := escapeRig(t)
	tripPrimary(t, rig)
	ctx := routing.WithPinnedProvider(context.Background(), "primary")
	ctx = routing.WithChain(ctx, routing.NewChain(chainTo("backup", "big"), nil))
	req := chatReq(false)
	meta, _, err := rig.s.router.Route(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if meta.Provider != "backup" || meta.Model != "big" || req.Model != "big" || meta.ChainPosition != 1 {
		t.Fatalf("meta provider=%q model=%q req=%q pos=%d", meta.Provider, meta.Model, req.Model, meta.ChainPosition)
	}
	if meta.KeyProvider != "primary" {
		t.Errorf("KeyProvider = %q, want primary", meta.KeyProvider)
	}
}
