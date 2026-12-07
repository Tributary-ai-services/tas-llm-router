package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"
	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/upstreamkey"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/policy"
)

// AIQG-134: a route rule's fallback.chain and limits were resolved, attached to
// the request and then never applied, because the code that applied them sat
// on handlers nothing called. These tests drive the code every completion
// route actually runs.

// scriptProvider is a provider whose behaviour each test scripts, and which
// records what reached it.
type scriptProvider struct {
	name    string
	models  []types.ModelInfo
	chatErr error
	// streamErr fails StreamCompletion outright (the vendor refused to open).
	streamErr error
	// frames is what an opened stream sends, in order.
	frames []*types.ChatChunk

	mu        sync.Mutex
	calls     int
	models_   []string
	maxTokens []int
	keys      []string
}

func (p *scriptProvider) record(ctx context.Context, req *types.ChatRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls++
	p.models_ = append(p.models_, req.Model)
	mt := 0
	if req.MaxTokens != nil {
		mt = *req.MaxTokens
	}
	p.maxTokens = append(p.maxTokens, mt)
	p.keys = append(p.keys, upstreamkey.For(ctx, p.name))
}

func (p *scriptProvider) n() int { p.mu.Lock(); defer p.mu.Unlock(); return p.calls }

func (p *scriptProvider) GetCapabilities() types.ProviderCapabilities {
	return types.ProviderCapabilities{SupportedModels: p.models}
}
func (p *scriptProvider) GetProviderName() string { return p.name }
func (p *scriptProvider) ChatCompletion(ctx context.Context, req *types.ChatRequest) (*types.ChatResponse, error) {
	p.record(ctx, req)
	if p.chatErr != nil {
		return nil, p.chatErr
	}
	return &types.ChatResponse{
		ID: "r", Object: "chat.completion", Model: req.Model,
		Choices: []types.Choice{{Message: types.Message{Role: "assistant", Content: "from " + p.name}, FinishReason: "stop"}},
	}, nil
}
func (p *scriptProvider) StreamCompletion(ctx context.Context, req *types.ChatRequest) (<-chan *types.ChatChunk, error) {
	p.record(ctx, req)
	if p.streamErr != nil {
		return nil, p.streamErr
	}
	ch := make(chan *types.ChatChunk, len(p.frames))
	for _, f := range p.frames {
		ch <- f
	}
	close(ch)
	return ch, nil
}
func (p *scriptProvider) EstimateCost(*types.ChatRequest) (*types.CostEstimate, error) {
	return &types.CostEstimate{}, nil
}
func (p *scriptProvider) HealthCheck(context.Context) error { return nil }

func textFrame(s string) *types.ChatChunk {
	return &types.ChatChunk{ID: "c", Object: "chat.completion.chunk",
		Choices: []types.ChoiceChunk{{Delta: &types.Message{Role: "assistant", Content: s}}}}
}

func stopFrame() *types.ChatChunk {
	return &types.ChatChunk{ID: "c", Object: "chat.completion.chunk",
		Choices: []types.ChoiceChunk{{Delta: &types.Message{}, FinishReason: "stop"}}}
}

func errFrame(msg string) *types.ChatChunk {
	return &types.ChatChunk{Error: &types.StreamError{Message: msg, Type: "overloaded_error", UpstreamStatus: 529}}
}

var errVendorDown = &types.UpstreamError{Status: 503, Type: "server_error", Message: "upstream exploded"}

// rrRig is a two-provider gateway: "primary" (routed) and "backup" (the tier).
type rrRig struct {
	s       *Server
	primary *scriptProvider
	backup  *scriptProvider
	third   *scriptProvider
}

func newRRRig(t *testing.T, on bool) *rrRig {
	t.Helper()
	lg := logrus.New()
	lg.SetLevel(logrus.PanicLevel)
	rig := &rrRig{
		primary: &scriptProvider{name: "primary", models: []types.ModelInfo{{Name: "small", MaxContextWindow: 50, MaxOutputTokens: 4000}}},
		backup:  &scriptProvider{name: "backup", models: []types.ModelInfo{{Name: "big", MaxContextWindow: 100000, MaxOutputTokens: 8000}}},
		third:   &scriptProvider{name: "third"},
	}
	r := routing.NewRouter(lg)
	r.RegisterProvider("primary", rig.primary)
	r.RegisterProvider("backup", rig.backup)
	r.RegisterProvider("third", rig.third)
	rig.s = &Server{logger: lg, router: r}
	if on {
		rig.s.routeRuleExec = routeRuleSwitch{all: true}
	}
	return rig
}

func chainTo(provider, model string, on ...resilience.FailureClass) *resilience.Fallback {
	if len(on) == 0 {
		on = []resilience.FailureClass{resilience.FailureVendorError, resilience.FailureRateLimited, resilience.FailureContextOverflow}
	}
	return &resilience.Fallback{Chain: []resilience.ChainEntry{{Provider: provider, Model: model}}, On: on}
}

// ruleCtx is a request context carrying a tenant, an AIQG sidecar and the
// chain/limits a matched rule would attach.
func ruleCtx(fb *resilience.Fallback, lim resilience.Limits) (context.Context, *middleware.Routing) {
	rt := middleware.NewRouting()
	ctx := middleware.WithRouting(context.Background(), rt)
	ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
	middleware.StampVendor(ctx, "primary")
	if fb != nil {
		ctx = routing.WithChain(ctx, routing.NewChain(fb, nil))
	}
	ctx = routing.WithLimits(ctx, lim)
	return ctx, rt
}

func chatReq(stream bool) *types.ChatRequest {
	return &types.ChatRequest{Model: "small", Stream: stream, Messages: []types.Message{{Role: "user", Content: "hi"}}}
}

func md() *types.RouterMetadata { return &types.RouterMetadata{Provider: "primary", Model: "small"} }

func reasonsContain(md *types.RouterMetadata, sub string) bool {
	for _, r := range md.RoutingReason {
		if strings.Contains(r, sub) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Non-streaming.
// ---------------------------------------------------------------------------

func TestRouteRuleChain_AppliedOnNonStreaming(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	ctx, rt := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	m := md()
	resp, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, m)
	if err != nil {
		t.Fatalf("the rule's chain should have served: %v", err)
	}
	if got := resp.Choices[0].Message.Content; got != "from backup" {
		t.Fatalf("served by %v", got)
	}
	if rig.backup.models_[0] != "big" {
		t.Errorf("a tier must be called with ITS model, got %q", rig.backup.models_[0])
	}
	if !m.FallbackUsed || m.Provider != "backup" || m.Model != "big" || m.AttemptCount != 1 {
		t.Errorf("metadata = %+v", m)
	}
	snap := rt.Snapshot()
	if snap.Vendor != "backup" || snap.Model != "big" || snap.RoutedVendor != "primary" ||
		len(snap.FallbackFrom) != 1 || snap.FallbackFrom[0] != "primary" {
		t.Errorf("event must name the served provider/model and the hop: vendor=%q model=%q routed=%q from=%v",
			snap.Vendor, snap.Model, snap.RoutedVendor, snap.FallbackFrom)
	}
}

func TestRouteRuleChain_NotWalkedOnAClientError(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = &types.UpstreamError{Status: 400, Type: "invalid_request_error", Message: "bad request: messages malformed"}
	ctx, _ := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	m := md()
	if _, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, m); err == nil {
		t.Fatal("a client error must not be rescued by the chain")
	}
	if rig.backup.n() != 0 {
		t.Fatal("every provider rejects a malformed request identically; the tier must not be burned")
	}
	if !reasonsContain(m, "client error") {
		t.Errorf("the decision must say why the chain did not engage: %v", m.RoutingReason)
	}
}

// ---------------------------------------------------------------------------
// Streaming.
// ---------------------------------------------------------------------------

func collect(t *testing.T, ch <-chan *types.ChatChunk) []*types.ChatChunk {
	t.Helper()
	var out []*types.ChatChunk
	for c := range ch {
		out = append(out, c)
	}
	return out
}

func TestRouteRuleChain_StreamingRefusedToOpen(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.streamErr = errVendorDown
	rig.backup.frames = []*types.ChatChunk{textFrame("hello"), stopFrame()}
	ctx, rt := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	m := md()
	ch, err := runExecStream(rig.s, ctx, chatReq(true), rig.primary, m)
	if err != nil {
		t.Fatalf("the tier should have opened the stream: %v", err)
	}
	if got := collect(t, ch); len(got) != 2 {
		t.Fatalf("got %d frames from the tier, want 2", len(got))
	}
	if snap := rt.Snapshot(); snap.Vendor != "backup" || snap.RoutedVendor != "primary" {
		t.Errorf("vendor=%q routed=%q", snap.Vendor, snap.RoutedVendor)
	}
}

// The vendor accepted the connection and its FIRST frame was an error. Nothing
// has reached the client, so this is still safe to fail over from.
func TestRouteRuleChain_StreamingFirstFrameErrorFailsOverBeforeTheFirstByte(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.frames = []*types.ChatChunk{errFrame("Overloaded")}
	rig.backup.frames = []*types.ChatChunk{textFrame("hello"), stopFrame()}
	ctx, _ := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	m := md()
	ch, err := runExecStream(rig.s, ctx, chatReq(true), rig.primary, m)
	if err != nil {
		t.Fatalf("a first-frame error should have advanced the chain: %v", err)
	}
	got := collect(t, ch)
	if len(got) != 2 || got[0].Choices[0].Delta.Content != "hello" {
		t.Fatalf("the client must see only the tier's stream, got %d frames", len(got))
	}
	if m.Provider != "backup" {
		t.Errorf("served by %q", m.Provider)
	}
}

// Once a byte could have reached the client the provider is committed: a later
// error is relayed, never switched.
func TestRouteRuleChain_NeverSwitchesMidStream(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.frames = []*types.ChatChunk{textFrame("partial"), errFrame("Overloaded")}
	rig.backup.frames = []*types.ChatChunk{textFrame("hello"), stopFrame()}
	ctx, rt := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	m := md()
	ch, err := runExecStream(rig.s, ctx, chatReq(true), rig.primary, m)
	if err != nil {
		t.Fatalf("the routed stream started cleanly: %v", err)
	}
	got := collect(t, ch)
	if len(got) != 2 || got[0].Choices[0].Delta.Content != "partial" || got[1].Error == nil {
		t.Fatalf("the routed stream must be relayed as-is, error frame included; got %d frames", len(got))
	}
	if rig.backup.n() != 0 {
		t.Fatal("a provider was switched mid-stream")
	}
	if m.FallbackUsed || m.Provider != "primary" {
		t.Errorf("metadata claims a fallback: %+v", m)
	}
	if snap := rt.Snapshot(); snap.RoutedVendor != "" || snap.Vendor != "primary" {
		t.Errorf("event claims a fallback: vendor=%q routed=%q", snap.Vendor, snap.RoutedVendor)
	}
}

// Through the real handler: the SSE body must carry only the tier's frames,
// and the router headers must name the tier.
func TestRouteRuleChain_StreamingHandlerWritesOnlyTheServingStream(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.frames = []*types.ChatChunk{errFrame("Overloaded")}
	rig.backup.frames = []*types.ChatChunk{textFrame("hello from backup"), stopFrame()}
	ctx, _ := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	rig.s.handleStreamingCompletion(rec, r, chatReq(true), rig.primary, md())
	body := rec.Body.String()
	if rec.Code != http.StatusOK || !strings.Contains(body, "hello from backup") || strings.Contains(body, "Overloaded") {
		t.Fatalf("status %d body %q", rec.Code, body)
	}
	if rec.Header().Get("X-TAS-Router-Provider") != "backup" || rec.Header().Get("X-TAS-Router-Fallback-Used") != "true" {
		t.Errorf("headers = %v", rec.Header())
	}
}

// With nowhere to fail over to, a stream is not held: behaviour is exactly as
// before AIQG-134, including relaying a first-frame error in-band.
func TestStreaming_NoFailoverOptionIsNotHeld(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.frames = []*types.ChatChunk{errFrame("Overloaded")}
	ctx, _ := ruleCtx(nil, resilience.Limits{})
	ch, err := runExecStream(rig.s, ctx, chatReq(true), rig.primary, md())
	if err != nil {
		t.Fatalf("an opened stream is the handler's to relay: %v", err)
	}
	if got := collect(t, ch); len(got) != 1 || got[0].Error == nil {
		t.Fatalf("got %d frames", len(got))
	}
}

// ---------------------------------------------------------------------------
// Limits and output caps.
// ---------------------------------------------------------------------------

func longReq() *types.ChatRequest {
	r := chatReq(false)
	r.Messages[0].Content = strings.Repeat("x", 4*500) // ~500 tokens; "small" holds 50
	return r
}

func TestRouteRuleLimits_RefuseWithoutCallingTheVendor(t *testing.T) {
	rig := newRRRig(t, true)
	ctx, _ := ruleCtx(nil, resilience.Limits{})
	_, err := runBuffered(rig.s, ctx, longReq(), rig.primary, md())
	if err == nil {
		t.Fatal("a request over the window must be refused")
	}
	if rig.primary.n() != 0 {
		t.Fatal("the vendor was called with a request that cannot fit")
	}
	status, msg := rig.s.upstreamFailure(httptest.NewRequest(http.MethodPost, "/", nil), err, "Completion failed")
	if status != http.StatusBadRequest || !strings.Contains(msg, "tokens over") {
		t.Errorf("a limit refusal is the caller's 400 naming the overage, got %d %q", status, msg)
	}
}

func TestRouteRuleLimits_OverflowAdvancesToALargerWindowTier(t *testing.T) {
	rig := newRRRig(t, true)
	ctx, _ := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	m := md()
	if _, err := runBuffered(rig.s, ctx, longReq(), rig.primary, m); err != nil {
		t.Fatalf("the larger-window tier should have served: %v", err)
	}
	if rig.primary.n() != 0 || rig.backup.n() != 1 {
		t.Fatalf("primary=%d backup=%d", rig.primary.n(), rig.backup.n())
	}
}

func TestRouteRuleLimits_OutputCapApplied(t *testing.T) {
	rig := newRRRig(t, true)
	ctx, _ := ruleCtx(nil, resilience.Limits{MaxOutputTokens: 300})
	req := chatReq(false)
	req.MaxTokens = intPtr(2000)
	m := md()
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, m); err != nil {
		t.Fatal(err)
	}
	if rig.primary.maxTokens[0] != 300 {
		t.Fatalf("vendor received max_tokens=%d, want the route's 300", rig.primary.maxTokens[0])
	}
	if !reasonsContain(m, "max_tokens lowered to 300") {
		t.Errorf("reasons = %v", m.RoutingReason)
	}
}

// ---------------------------------------------------------------------------
// The rollout switch, and rules that do not apply.
// ---------------------------------------------------------------------------

func TestRouteRuleExecution_OffMeansTodaysBehaviour(t *testing.T) {
	rig := newRRRig(t, false)
	rig.primary.chatErr = errVendorDown
	ctx, _ := ruleCtx(chainTo("backup", "big"), resilience.Limits{MaxOutputTokens: 1})
	req := chatReq(false)
	req.MaxTokens = intPtr(2000)
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, md()); err == nil {
		t.Fatal("with the switch off a rule's chain must not be walked")
	}
	if rig.backup.n() != 0 {
		t.Fatal("tier called with route-rule execution off")
	}
	if rig.primary.maxTokens[0] != 2000 {
		t.Errorf("limits applied with the switch off: max_tokens=%d", rig.primary.maxTokens[0])
	}
}

func TestRouteRuleExecution_PerTenantSwitch(t *testing.T) {
	sw := newRouteRuleSwitch(AIQGRouteRuleExecutionConfig{Tenants: []string{" tenant-1 ", ""}})
	if !sw.appliesTo("tenant-1") || sw.appliesTo("tenant-2") || sw.appliesTo("") {
		t.Fatalf("per-tenant switch wrong: %+v", sw)
	}
	if !newRouteRuleSwitch(AIQGRouteRuleExecutionConfig{Enabled: true}).appliesTo("") {
		t.Fatal("the global switch must cover every request")
	}
	if newRouteRuleSwitch(AIQGRouteRuleExecutionConfig{}).appliesTo("tenant-1") {
		t.Fatal("the default must be off")
	}
}

// A disabled rule is filtered by aiqg-dashboard-be's resolver
// (matchRouteRule skips !Enabled), so what reaches the gateway is a
// resolution with no chain and no limits. That must change nothing.
func TestRouteRuleExecution_NoMatchedRuleIsInert(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	ctx := middleware.WithResolvedRoutingForTest(context.Background(), policy.Resolution{Source: "default"})
	ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
	if fb, _ := middleware.ResolvedFallback(ctx); fb != nil {
		ctx = routing.WithChain(ctx, routing.NewChain(fb, nil))
	}
	if _, err := runBuffered(rig.s, ctx, chatReq(false), rig.primary, md()); err == nil {
		t.Fatal("no rule, no chain: the failure must surface")
	}
	if rig.backup.n()+rig.third.n() != 0 {
		t.Fatal("a provider was tried with no rule in force")
	}
}

// ---------------------------------------------------------------------------
// Precedence.
// ---------------------------------------------------------------------------

func TestPrecedence_RuleChainReplacesRequestFallback(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	rig.backup.chatErr = errVendorDown // the chain's only tier fails too
	ctx, _ := ruleCtx(chainTo("backup", "big"), resilience.Limits{})
	req := chatReq(false)
	req.FallbackConfig = &types.FallbackConfig{Enabled: true}
	m := md()
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, m); err == nil {
		t.Fatal("chain exhausted: the request must fail rather than wander into fallback_config")
	}
	if rig.third.n() != 0 {
		t.Fatal("fallback_config extended the operator's chain to a provider it did not name")
	}
	if !reasonsContain(m, "request fallback_config not used") {
		t.Errorf("the event must say fallback_config was overridden: %v", m.RoutingReason)
	}
}

func TestPrecedence_RequestFallbackWhenNoRuleChain(t *testing.T) {
	rig := newRRRig(t, true)
	rig.primary.chatErr = errVendorDown
	ctx, _ := ruleCtx(nil, resilience.Limits{})
	req := chatReq(false)
	req.FallbackConfig = &types.FallbackConfig{Enabled: true}
	m := md()
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, m); err != nil {
		t.Fatalf("fallback_config should serve when no rule chain applies: %v", err)
	}
	if !m.FallbackUsed || m.Provider == "primary" {
		t.Errorf("metadata = %+v", m)
	}
}

func TestRequestFallback_HonoursTenantConstraints(t *testing.T) {
	rig := newRRRig(t, false) // constraints bind regardless of the switch
	rig.primary.chatErr = errVendorDown
	ctx, _ := ruleCtx(nil, resilience.Limits{})
	ctx = routing.WithChain(ctx, routing.NewChain(nil, &resilience.Constraints{DenyVendors: []string{"backup", "third"}}))
	req := chatReq(false)
	req.FallbackConfig = &types.FallbackConfig{Enabled: true}
	m := md()
	if _, err := runBuffered(rig.s, ctx, req, rig.primary, m); err == nil {
		t.Fatal("every alternative is denied; the request must fail")
	}
	if rig.backup.n()+rig.third.n() != 0 {
		t.Fatal("request fallback reached a vendor the tenant denies")
	}
	if !reasonsContain(m, "denied by this tenant's routing constraints") {
		t.Errorf("reasons = %v", m.RoutingReason)
	}
}

// ---------------------------------------------------------------------------
// BYOK on the streaming chain (the buffered cases are in byok_fallback_test).
// ---------------------------------------------------------------------------

func TestRouteRuleChain_StreamingBYOKKeyNeverCrossesProviders(t *testing.T) {
	rig := newFallbackRig(t, credsByProvider(t, map[string]map[string]any{
		"mistral": {"found": false, "allow_shared_fallback": false},
	}))
	ctx, _ := tenantCtx()
	ctx = routing.WithChain(ctx, routing.NewChain(&resilience.Fallback{
		Chain: []resilience.ChainEntry{{Provider: "mistral", Model: "m2"}},
		On:    []resilience.FailureClass{resilience.FailureVendorError},
	}, nil))
	req := &types.ChatRequest{Model: "m", Stream: true, Messages: []types.Message{{Role: "user", Content: "hi"}}}
	m := &types.RouterMetadata{Provider: "openai", Model: "m"}
	if _, err := runExecStream(rig.s, ctx, req, rig.routed, m); err == nil {
		t.Fatal("the only tier is BYOK-skipped, so the stream must fail")
	}
	if got := rig.second.calls(); len(got) != 0 {
		t.Fatalf("a BYOK-only tenant's stream reached mistral: %v", got)
	}
	if !reasonsContain(m, "skipped tier 1: BYOK-only account with no stored mistral key") {
		t.Errorf("reasons = %v", m.RoutingReason)
	}
}

// ---------------------------------------------------------------------------
// The bypass guard.
// ---------------------------------------------------------------------------

// Every completion route — /v1/chat/completions (buffered and streamed),
// /v1/messages, /v1/responses — must reach the rule's chain. AIQG-134 existed
// because the routes ran a path that did not, while the tests called the one
// that did. This drives the real route handlers end to end; a new route, or a
// handler that calls a provider itself, fails here.
func TestEveryCompletionRouteAppliesTheRouteRuleChain(t *testing.T) {
	routes := []struct {
		name   string
		handle func(s *Server) http.HandlerFunc
		body   string
	}{
		{"chat", func(s *Server) http.HandlerFunc { return s.handleChatCompletion },
			`{"model":"small","messages":[{"role":"user","content":"hi"}]}`},
		{"chat-stream", func(s *Server) http.HandlerFunc { return s.handleChatCompletion },
			`{"model":"small","stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"legacy-completions", func(s *Server) http.HandlerFunc { return s.handleCompletion },
			`{"model":"small","messages":[{"role":"user","content":"hi"}]}`},
		{"messages", func(s *Server) http.HandlerFunc { return s.handleMessages },
			`{"model":"small","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`},
		{"messages-stream", func(s *Server) http.HandlerFunc { return s.handleMessages },
			`{"model":"small","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`},
		{"responses", func(s *Server) http.HandlerFunc { return s.handleResponses },
			`{"model":"small","input":"hi"}`},
		{"responses-stream", func(s *Server) http.HandlerFunc { return s.handleResponses },
			`{"model":"small","input":"hi","stream":true}`},
	}
	for _, tc := range routes {
		t.Run(tc.name, func(t *testing.T) {
			rig := newRRRig(t, true)
			rig.primary.chatErr = errVendorDown
			rig.primary.streamErr = errVendorDown
			rig.backup.frames = []*types.ChatChunk{textFrame("from backup"), stopFrame()}
			ctx := middleware.WithResolvedRoutingForTest(context.Background(), policy.Resolution{
				Source:   "route_rule",
				Target:   &policy.Target{Provider: "primary"},
				Fallback: chainTo("backup", "big"),
			})
			ctx = middleware.WithResolvedTenantForTest(ctx, "tenant-1")
			rt := middleware.NewRouting()
			ctx = middleware.WithRouting(ctx, rt)
			rec := httptest.NewRecorder()
			r := httptest.NewRequest(http.MethodPost, "/v1/x", strings.NewReader(tc.body)).WithContext(ctx)
			tc.handle(rig.s)(rec, r)
			if rig.primary.n() == 0 {
				t.Fatalf("the routed provider was never tried (status %d): %s", rec.Code, rec.Body.String())
			}
			if rig.backup.n() != 1 {
				t.Fatalf("route %s bypassed the rule's chain: backup called %d times (status %d): %s",
					tc.name, rig.backup.n(), rec.Code, rec.Body.String())
			}
			if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "from backup") {
				t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
			}
			// AIQG-139: every route records what was asked for and the hop.
			snap := rt.Snapshot()
			if snap.RequestedModel != "small" || snap.Model != "big" {
				t.Errorf("route %s: requested_model=%q model=%q", tc.name, snap.RequestedModel, snap.Model)
			}
			if len(snap.FallbackHops) != 1 || snap.FallbackHops[0].Provider != "primary" || snap.FallbackHops[0].Model != "small" {
				t.Errorf("route %s: fallback_hops=%+v", tc.name, snap.FallbackHops)
			}
			if len(snap.RoutingReason) == 0 {
				t.Errorf("route %s: routing_reason not recorded", tc.name)
			}
		})
	}
}

// Source-level half of the guard: in this package, only fallback.go may call a
// provider for a served request. judge.go and semjudge.go call providers for
// shadow grading, which is not serving traffic and has no route rule.
func TestOnlyExecuteCallsProvidersForServedRequests(t *testing.T) {
	allowed := map[string]bool{"fallback.go": true, "judge.go": true, "semjudge.go": true}
	files, err := listGoFiles(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if allowed[f] {
			continue
		}
		src, err := readFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(src, "\n") {
			if strings.Contains(line, ".ChatCompletion(") || strings.Contains(line, ".StreamCompletion(") {
				t.Errorf("%s:%d calls a provider directly; served completions must go through execute (fallback.go) "+
					"so route-rule limits and failover apply (AIQG-134): %s", f, i+1, strings.TrimSpace(line))
			}
		}
	}
}

func intPtr(v int) *int { return &v }

// listGoFiles returns the non-test Go files in dir.
func listGoFiles(dir string) ([]string, error) {
	all, err := filepath.Glob(filepath.Join(dir, "*.go"))
	if err != nil {
		return nil, err
	}
	var out []string
	for _, f := range all {
		if !strings.HasSuffix(f, "_test.go") {
			out = append(out, filepath.Base(f))
		}
	}
	return out, nil
}

func readFile(name string) (string, error) {
	b, err := os.ReadFile(name)
	return string(b), err
}
