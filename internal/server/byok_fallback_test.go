package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/prometheus/client_golang/prometheus/testutil"
	"github.com/sirupsen/logrus"

	routermetrics "github.com/tributary-ai/llm-router-waf/internal/metrics"
	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/providers/openai"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/upstreamkey"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/credentials"
)

// Plan #23 R4/R5: a request served by a provider other than the routed one
// must call it with THAT provider's key. Before, the routed provider's key rode
// the context unbound, so a fallback sent a tenant's OpenAI key to whichever
// vendor came next — with named providers, to a third party.
//
// These drive real kind-openai providers against httptest vendors that record
// the Authorization header they receive, the real credentials.Resolver against
// an httptest dashboard, and the server's own fallback code.

type fakeVendor struct {
	srv  *httptest.Server
	mu   sync.Mutex
	auth []string
}

func newFakeVendor(t *testing.T, fail bool) *fakeVendor {
	t.Helper()
	v := &fakeVendor{}
	v.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		v.mu.Lock()
		v.auth = append(v.auth, r.Header.Get("Authorization"))
		v.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":{"message":"upstream exploded","type":"server_error"}}`))
			return
		}
		_, _ = w.Write([]byte(`{"id":"c1","object":"chat.completion","created":1,"model":"m",` +
			`"choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}],` +
			`"usage":{"prompt_tokens":3,"completion_tokens":1,"total_tokens":4}}`))
	}))
	t.Cleanup(v.srv.Close)
	return v
}

func (v *fakeVendor) calls() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.auth...)
}

// credsByProvider answers /internal/credentials/resolve per provider name.
func credsByProvider(t *testing.T, byProvider map[string]map[string]any) *credentials.Resolver {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, ok := byProvider[r.URL.Query().Get("provider")]
		if !ok {
			body = map[string]any{"found": false, "allow_shared_fallback": true}
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}))
	t.Cleanup(srv.Close)
	return credentials.NewResolver(srv.URL, "internal-token", time.Minute)
}

func namedOpenAI(name, baseURL, sharedKey string) providers.LLMProvider {
	return openai.NewOpenAIProvider(&openai.OpenAIConfig{
		Name: name, APIKey: sharedKey, BaseURL: baseURL + "/v1",
		Models: []types.ModelInfo{{Name: "m"}},
	}, logrus.New())
}

type fallbackRig struct {
	s       *Server
	routed  providers.LLMProvider
	primary *fakeVendor
	second  *fakeVendor
}

// newFallbackRig registers "openai" (failing) then "mistral" (healthy).
func newFallbackRig(t *testing.T, creds *credentials.Resolver) fallbackRig {
	t.Helper()
	lg := logrus.New()
	lg.SetLevel(logrus.PanicLevel)
	primary, second := newFakeVendor(t, true), newFakeVendor(t, false)
	r := routing.NewRouter(lg)
	a := namedOpenAI("openai", primary.srv.URL, "shared-openai")
	r.RegisterProvider("openai", a)
	r.RegisterProvider("mistral", namedOpenAI("mistral", second.srv.URL, "shared-mistral"))
	// Route-rule execution on, so the chain tests below exercise a rule's
	// chain; request-fallback tests carry no chain and are unaffected.
	s := &Server{logger: lg, router: r, credResolver: creds, routeRuleExec: routeRuleSwitch{all: true}}
	return fallbackRig{s: s, routed: a, primary: primary, second: second}
}

// runBuffered drives the one execution path the buffered handler uses.
func runBuffered(s *Server, ctx context.Context, req *types.ChatRequest, p providers.LLMProvider, md *types.RouterMetadata) (*types.ChatResponse, error) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	return execute(s, r, req, p, md, s.bufferedAttempts())
}

// runExecStream drives the one execution path the streaming handler uses.
func runExecStream(s *Server, ctx context.Context, req *types.ChatRequest, p providers.LLMProvider, md *types.RouterMetadata) (<-chan *types.ChatChunk, error) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	return execute(s, r, req, p, md, s.streamAttempts(s.canFailOver(ctx, req)))
}

func tenantCtx() (context.Context, *middleware.Routing) {
	rt := middleware.NewRouting()
	ctx := middleware.WithRouting(context.Background(), rt)
	ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
	middleware.StampVendor(ctx, "openai")
	middleware.StampCredentialSource(ctx, "stored", "cred-openai")
	return upstreamkey.With(ctx, "openai", "sk-openai-tenant"), rt
}

func fallbackReq() *types.ChatRequest {
	return &types.ChatRequest{
		Model:          "m",
		Messages:       []types.Message{{Role: "user", Content: "hi"}},
		FallbackConfig: &types.FallbackConfig{Enabled: true},
	}
}

func TestRequestFallback_UsesTheFallbackProvidersOwnStoredKey(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": true, "api_key": "sk-mistral-tenant", "credential_id": "cred-mistral", "allow_shared_fallback": false},
	}))
	ctx, rt := tenantCtx()
	before := testutil.ToFloat64(routermetrics.ProviderFallbackTotal.WithLabelValues("openai", "mistral", "request_fallback", "served"))

	md := &types.RouterMetadata{Provider: "openai"}
	if _, err := runBuffered(rig.s, ctx, fallbackReq(), rig.routed, md); err != nil {
		t.Fatalf("fallback should have served: %v", err)
	}

	if got := rig.primary.calls(); len(got) != 1 || got[0] != "Bearer sk-openai-tenant" {
		t.Fatalf("routed provider should get the tenant's openai key once, got %v", got)
	}
	got := rig.second.calls()
	if len(got) != 1 || got[0] != "Bearer sk-mistral-tenant" {
		t.Fatalf("mistral must receive the tenant's MISTRAL key, never the openai one; got %v", got)
	}

	snap := rt.Snapshot()
	if snap.Vendor != "mistral" || snap.RoutedVendor != "openai" {
		t.Errorf("event must name the serving provider and keep the routed one: vendor=%q routed=%q", snap.Vendor, snap.RoutedVendor)
	}
	if len(snap.FallbackFrom) != 1 || snap.FallbackFrom[0] != "openai" {
		t.Errorf("fallback_from = %v, want [openai]", snap.FallbackFrom)
	}
	if snap.CredentialSource != "stored" || snap.CredentialID != "cred-mistral" {
		t.Errorf("credential attribution must describe the serving call: %q/%q", snap.CredentialSource, snap.CredentialID)
	}
	if d := testutil.ToFloat64(routermetrics.ProviderFallbackTotal.WithLabelValues("openai", "mistral", "request_fallback", "served")) - before; d != 1 {
		t.Errorf("provider fallback metric moved by %v, want 1", d)
	}
}

func TestRequestFallback_SharedKeyWhenTenantAllowsIt(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": false, "allow_shared_fallback": true},
	}))
	ctx, rt := tenantCtx()
	md := &types.RouterMetadata{Provider: "openai"}
	if _, err := runBuffered(rig.s, ctx, fallbackReq(), rig.routed, md); err != nil {
		t.Fatalf("fallback should have served: %v", err)
	}
	if got := rig.second.calls(); len(got) != 1 || got[0] != "Bearer shared-mistral" {
		t.Fatalf("mistral should be called with its configured (shared) key, got %v", got)
	}
	if snap := rt.Snapshot(); snap.CredentialSource != "tas_shared" || snap.CredentialID != "" {
		t.Errorf("credential source = %q/%q, want tas_shared", snap.CredentialSource, snap.CredentialID)
	}
}

func TestRequestFallback_BYOKOnlySkipsAProviderWithNoKey(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": false, "allow_shared_fallback": false},
	}))
	ctx, rt := tenantCtx()
	before := testutil.ToFloat64(routermetrics.ProviderFallbackTotal.WithLabelValues("openai", "mistral", "request_fallback", "skipped_byok"))

	md := &types.RouterMetadata{Provider: "openai"}
	if _, err := runBuffered(rig.s, ctx, fallbackReq(), rig.routed, md); err == nil {
		t.Fatal("with the only fallback skipped, the request must fail")
	}
	if got := rig.second.calls(); len(got) != 0 {
		t.Fatalf("a BYOK-only tenant's request must never reach a provider on the shared key; got %v", got)
	}
	if snap := rt.Snapshot(); snap.Vendor != "openai" || snap.RoutedVendor != "" {
		t.Errorf("nothing else served, so the event keeps the routed vendor: %+v", snap.Vendor)
	}
	if d := testutil.ToFloat64(routermetrics.ProviderFallbackTotal.WithLabelValues("openai", "mistral", "request_fallback", "skipped_byok")) - before; d != 1 {
		t.Errorf("skip metric moved by %v, want 1", d)
	}
}

func TestRequestFallback_PerRequestHeaderKeyStaysWithTheRoutedProvider(t *testing.T) {
	// The TAS-Upstream-Authorization key was resolved for openai. Mistral has
	// no stored key and the tenant allows the shared key, so mistral must get
	// the shared key — never the caller's per-request openai key.
	rig := newFallbackRig(t, credsByProvider(t, nil))
	ctx, _ := tenantCtx()
	ctx = upstreamkey.With(ctx, "openai", "sk-from-header")
	md := &types.RouterMetadata{Provider: "openai"}
	if _, err := runBuffered(rig.s, ctx, fallbackReq(), rig.routed, md); err != nil {
		t.Fatalf("fallback should have served: %v", err)
	}
	if got := rig.second.calls(); len(got) != 1 || got[0] != "Bearer shared-mistral" {
		t.Fatalf("got %v, want the shared mistral key", got)
	}
}

func TestStreamingFallback_UsesTheFallbackProvidersOwnKey(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": true, "api_key": "sk-mistral-tenant", "credential_id": "cred-mistral"},
	}))
	ctx, rt := tenantCtx()
	req := fallbackReq()
	req.Stream = true
	md := &types.RouterMetadata{Provider: "openai"}
	// The fake vendor answers with JSON, not SSE; what is asserted is which key
	// reached it, which is decided before the body is read.
	// Since AIQG-134 a stream with a failover option is held until its first
	// frame, so mistral's non-SSE reply reads as a stream that failed before
	// the first byte and the request fails; the key is still what is asserted.
	ch, err := runExecStream(rig.s, ctx, req, rig.routed, md)
	if err == nil {
		drain(ch)
	}
	for _, a := range rig.second.calls() {
		if a != "Bearer sk-mistral-tenant" {
			t.Fatalf("mistral received %q; it must only ever receive its own key", a)
		}
	}
	if err == nil {
		if snap := rt.Snapshot(); snap.Vendor != "mistral" {
			t.Errorf("vendor = %q after a served streaming fallback", snap.Vendor)
		}
	}
}

func TestChainWalk_TierOnAnotherProviderGetsItsOwnKey(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": true, "api_key": "sk-mistral-tenant", "credential_id": "cred-mistral"},
	}))
	ctx, rt := tenantCtx()
	// "Mistral" as an operator might type it: the router's key is "mistral".
	ctx = routing.WithChain(ctx, routing.NewChain(&resilience.Fallback{
		Chain: []resilience.ChainEntry{{Provider: "Mistral", Model: "m2"}},
		On:    []resilience.FailureClass{resilience.FailureVendorError},
	}, nil))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)

	md := &types.RouterMetadata{Provider: "openai", Model: "m"}
	if _, err := execute(rig.s, r, &types.ChatRequest{Model: "m", Messages: []types.Message{{Role: "user", Content: "hi"}}}, rig.routed, md, rig.s.bufferedAttempts()); err != nil {
		t.Fatalf("the chain's mistral tier should have served: %v", err)
	}
	if got := rig.second.calls(); len(got) != 1 || got[0] != "Bearer sk-mistral-tenant" {
		t.Fatalf("tier provider received %v, want its own stored key", got)
	}
	snap := rt.Snapshot()
	if snap.Vendor != "mistral" || snap.Model != "m2" || snap.RoutedVendor != "openai" {
		t.Errorf("event = vendor %q model %q routed %q; want mistral/m2 routed openai", snap.Vendor, snap.Model, snap.RoutedVendor)
	}
}

func TestChainWalk_BYOKOnlySkipsTheTier(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": false, "allow_shared_fallback": false},
	}))
	ctx, _ := tenantCtx()
	ctx = routing.WithChain(ctx, routing.NewChain(&resilience.Fallback{
		Chain: []resilience.ChainEntry{{Provider: "mistral", Model: "m2"}},
		On:    []resilience.FailureClass{resilience.FailureVendorError},
	}, nil))
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	md := &types.RouterMetadata{Provider: "openai", Model: "m"}
	if _, err := execute(rig.s, r, &types.ChatRequest{Model: "m", Messages: []types.Message{{Role: "user", Content: "hi"}}}, rig.routed, md, rig.s.bufferedAttempts()); err == nil {
		t.Fatal("the only tier was skipped, so the request must fail")
	}
	if got := rig.second.calls(); len(got) != 0 {
		t.Fatalf("a skipped tier must not be called; got %v", got)
	}
	found := false
	for _, reason := range md.RoutingReason {
		if reason == "skipped tier 1: BYOK-only account with no stored mistral key" {
			found = true
		}
	}
	if !found {
		t.Errorf("the decision must say why the tier was skipped: %v", md.RoutingReason)
	}
}

func TestProviderDetails_NamesKindsAndSanitisedEndpoints(t *testing.T) {
	lg := logrus.New()
	r := routing.NewRouter(lg)
	r.RegisterProvider("openai", openai.NewOpenAIProvider(&openai.OpenAIConfig{}, lg))
	r.RegisterProvider("mistral", openai.NewOpenAIProvider(&openai.OpenAIConfig{
		Name: "mistral", DisplayName: "Mistral", BaseURL: "https://user:secret@api.mistral.ai/v1?key=abc#frag",
	}, lg))
	got := providerDetails(r, r.ListProviders())
	if len(got) != 2 {
		t.Fatalf("got %d details", len(got))
	}
	m := got[0]
	if m.Name != "mistral" || m.Kind != "openai" || m.DisplayName != "Mistral" {
		t.Errorf("mistral detail = %+v", m)
	}
	if m.BaseURL != "https://api.mistral.ai/v1" {
		t.Errorf("base_url must drop userinfo, query and fragment, got %q", m.BaseURL)
	}
	if o := got[1]; o.Name != "openai" || o.BaseURL != "https://api.openai.com/v1" {
		t.Errorf("legacy openai detail = %+v", o)
	}
}

func TestProvider_NeverSendsAKeyBoundToAnotherProvider(t *testing.T) {
	// Defence in depth below the fallback code: any path that calls a
	// provider with a context carrying another provider's key (a judge or
	// shadow replay on a different vendor, say) gets the provider's own
	// configured key, not the stranger's.
	v := newFakeVendor(t, false)
	p := namedOpenAI("mistral", v.srv.URL, "shared-mistral")
	ctx := upstreamkey.With(context.Background(), "openai", "sk-openai-tenant")
	if _, err := p.ChatCompletion(ctx, &types.ChatRequest{Model: "m", Messages: []types.Message{{Role: "user", Content: "hi"}}}); err != nil {
		t.Fatal(err)
	}
	if got := v.calls(); len(got) != 1 || got[0] != "Bearer shared-mistral" {
		t.Fatalf("got %v", got)
	}
}
