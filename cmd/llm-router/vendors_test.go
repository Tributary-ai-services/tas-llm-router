package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/config"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/server"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

// fakeOpenAICompatible is a third-party vendor that speaks the OpenAI chat
// protocol. It records every request it receives so a test can assert on
// exactly what reached the wire.
type fakeOpenAICompatible struct {
	mu       sync.Mutex
	bodies   []string
	headers  []http.Header
	paths    []string
	srv      *httptest.Server
	chatHits int
}

func newFakeVendor(t *testing.T) *fakeOpenAICompatible {
	t.Helper()
	f := &fakeOpenAICompatible{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.paths = append(f.paths, r.Method+" "+r.URL.Path)
		f.headers = append(f.headers, r.Header.Clone())
		f.bodies = append(f.bodies, string(body))
		f.mu.Unlock()

		switch {
		case r.URL.Path == "/v1/models":
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"acme-large","object":"model","owned_by":"acme"}]}`)
		case r.URL.Path == "/v1/chat/completions":
			f.mu.Lock()
			f.chatHits++
			f.mu.Unlock()
			var req struct {
				Stream bool `json:"stream"`
			}
			_ = json.Unmarshal(body, &req)
			if req.Stream {
				w.Header().Set("Content-Type", "text/event-stream")
				for _, frame := range []string{
					`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"acme-large","choices":[{"index":0,"delta":{"role":"assistant","content":""}}]}`,
					`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"acme-large","choices":[{"index":0,"delta":{"content":"hello "}}]}`,
					`{"id":"c1","object":"chat.completion.chunk","created":1,"model":"acme-large","choices":[{"index":0,"delta":{"content":"from acme"},"finish_reason":"stop"}]}`,
				} {
					_, _ = io.WriteString(w, "data: "+frame+"\n\n")
				}
				_, _ = io.WriteString(w, "data: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"c1","object":"chat.completion","created":1,"model":"acme-large",
				"choices":[{"index":0,"message":{"role":"assistant","content":"hello from acme"},"finish_reason":"stop"}],
				"usage":{"prompt_tokens":7,"completion_tokens":3,"total_tokens":10}}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeOpenAICompatible) lastChat(t *testing.T) (string, http.Header) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.paths) - 1; i >= 0; i-- {
		if f.paths[i] == "POST /v1/chat/completions" {
			return f.bodies[i], f.headers[i]
		}
	}
	t.Fatal("the vendor received no chat completion")
	return "", nil
}

// gatewayWithThirdVendor boots the real config -> registerProviders -> server
// path with ONE named OpenAI-kind vendor and no legacy slot, and
// returns the gateway's HTTP handler.
func gatewayWithThirdVendor(t *testing.T, vendorURL string) (http.Handler, *routing.Router) {
	h, r, _, _ := bootGateway(t, vendorURL, "")
	return h, r
}

func bootGateway(t *testing.T, vendorURL, extraYAML string) (http.Handler, *routing.Router, *server.Server, *config.Config) {
	t.Helper()
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	t.Setenv("ACME_KEY", "acme-secret")
	clear.ResetConfigPricing()
	t.Cleanup(clear.ResetConfigPricing)

	path := filepath.Join(t.TempDir(), "config.yaml")
	yaml := `
providers:
  list:
    - name: acme
      kind: openai
      display_name: Acme AI
      base_url: ` + vendorURL + `/v1
      api_key_env: ACME_KEY
      models:
        - name: acme-large
          supports_functions: true
      pricing:
        acme-large: {input_per_1k: 0.001, output_per_1k: 0.002}
gatekeeper:
  enabled: false
` + extraYAML
	if err := os.WriteFile(path, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadConfig(path)
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	r := routing.NewRouter(logger)
	if err := registerProviders(r, cfg, logger); err != nil {
		t.Fatalf("registerProviders: %v", err)
	}
	srv, err := server.NewServer(r, cfg.ToServerConfig(), logger)
	if err != nil {
		t.Fatalf("NewServer: %v", err)
	}
	return srv.Handler(), r, srv, cfg
}

func TestThirdVendor_RegisteredUnderItsName(t *testing.T) {
	f := newFakeVendor(t)
	_, r := gatewayWithThirdVendor(t, f.srv.URL)

	p, ok := r.GetProvider("acme")
	if !ok {
		t.Fatalf("acme not registered; have %v", r.ListProviders())
	}
	if p.GetProviderName() != "acme" {
		t.Errorf("identity = %q, want the configured name", p.GetProviderName())
	}
	caps := p.GetCapabilities()
	if caps.ProviderKind != "openai" || caps.DisplayName != "Acme AI" {
		t.Errorf("caps kind/display = %q/%q", caps.ProviderKind, caps.DisplayName)
	}
	if caps.SupportsBatch || caps.SupportsAssistants {
		t.Error("a compatible vendor must not advertise batch/assistants by default")
	}
	// R3: the entry's price is the cost table's price for this name.
	if in, out, ok := clear.LookupPricing("acme", "acme-large"); !ok || in != 0.001 || out != 0.002 {
		t.Errorf("pricing = %v/%v/%v", in, out, ok)
	}
}

func TestThirdVendor_ChatCompletionThroughGateway(t *testing.T) {
	f := newFakeVendor(t)
	h, _ := gatewayWithThirdVendor(t, f.srv.URL)

	body := `{"model":"acme-large","messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, jsonPost("/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "hello from acme") {
		t.Errorf("response did not come from the third vendor: %s", rec.Body.String())
	}
	_, hdr := f.lastChat(t)
	if got := hdr.Get("Authorization"); got != "Bearer acme-secret" {
		t.Errorf("upstream auth = %q, want the entry's own key", got)
	}
}

func TestThirdVendor_StreamingThroughGateway(t *testing.T) {
	f := newFakeVendor(t)
	h, _ := gatewayWithThirdVendor(t, f.srv.URL)

	body := `{"model":"acme-large","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, jsonPost("/v1/chat/completions", body))
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	out := rec.Body.String()
	if !strings.Contains(out, "hello ") || !strings.Contains(out, "from acme") {
		t.Errorf("stream did not carry the vendor's deltas: %s", out)
	}
	if !strings.Contains(out, "[DONE]") {
		t.Errorf("stream not terminated: %s", out)
	}
	upstream, _ := f.lastChat(t)
	if !strings.Contains(upstream, `"stream":true`) {
		t.Errorf("upstream request was not streaming: %s", upstream)
	}
}

// An Anthropic-shaped request carrying every Anthropic-only extension, routed
// to an OpenAI-kind third vendor: none of it may reach that vendor's wire.
func TestThirdVendor_AnthropicOnlyFeaturesNotSent(t *testing.T) {
	f := newFakeVendor(t)
	h, _ := gatewayWithThirdVendor(t, f.srv.URL)

	body := `{
	  "model": "acme-large",
	  "max_tokens": 64,
	  "system": [{"type":"text","text":"be brief","cache_control":{"type":"ephemeral","ttl":"1h"}}],
	  "thinking": {"type":"enabled","budget_tokens":2048},
	  "tools": [{"name":"lookup","description":"d","input_schema":{"type":"object"},"cache_control":{"type":"ephemeral"}}],
	  "messages": [
	    {"role":"user","content":[{"type":"text","text":"hi","cache_control":{"type":"ephemeral"}}]},
	    {"role":"assistant","content":[{"type":"thinking","thinking":"secret","signature":"sig"},{"type":"text","text":"ok"}]},
	    {"role":"user","content":"again"}
	  ]
	}`
	req := jsonPost("/v1/messages", body)
	req.Header.Set("anthropic-version", "2023-06-01")
	req.Header.Set("anthropic-beta", "context-1m-2025-08-07,interleaved-thinking-2025-05-14")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}

	upstream, hdr := f.lastChat(t)
	for _, forbidden := range []string{"cache_control", "ephemeral", "thinking", "budget_tokens", "signature", "secret"} {
		if strings.Contains(upstream, forbidden) {
			t.Errorf("%q reached an OpenAI-kind vendor: %s", forbidden, upstream)
		}
	}
	if v := hdr.Get("anthropic-beta"); v != "" {
		t.Errorf("anthropic-beta header reached an OpenAI-kind vendor: %q", v)
	}
	if v := hdr.Get("anthropic-version"); v != "" {
		t.Errorf("anthropic-version header reached an OpenAI-kind vendor: %q", v)
	}
}

// count_tokens and embeddings are feature-gated: the named OpenAI-kind vendor
// shares the client type that implements Embeddings, but has not declared it.
func TestThirdVendor_UndeclaredEndpointsNotServed(t *testing.T) {
	f := newFakeVendor(t)
	h, _ := gatewayWithThirdVendor(t, f.srv.URL)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, jsonPost("/v1/embeddings", `{"model":"acme-embed","input":"x"}`))
	if rec.Code != http.StatusNotImplemented {
		t.Errorf("embeddings status = %d, want 501 (no provider declares embeddings)", rec.Code)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, p := range f.paths {
		if strings.Contains(p, "embeddings") {
			t.Errorf("embeddings request reached the vendor: %s", p)
		}
	}
}

func jsonPost(path, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	return r
}

// R3: with the registry enabled, a named OpenAI-kind vendor gets a discovery
// adapter under its own name, and that adapter reads the vendor's own
// GET /models (whose ids an OpenAI prefix filter would have discarded).
func TestThirdVendor_RegistryDiscoversViaVendorModels(t *testing.T) {
	f := newFakeVendor(t)
	_, r, srv, cfg := bootGateway(t, f.srv.URL, "registry:\n  enabled: true\n")
	logger := logrus.New()
	logger.SetOutput(io.Discard)

	engine := setupRegistry(r, srv, cfg, logger)
	if engine == nil {
		t.Fatal("registry not built")
	}
	stats := engine.SyncNow(context.Background())
	st, ok := stats.Providers["acme"]
	if !ok {
		t.Fatalf("no adapter registered under the vendor's name: %+v", stats.Providers)
	}
	if st.Error != "" || st.Discovered != 1 || st.Active != 1 {
		t.Errorf("acme sync = %+v, want the one model from its /models", st)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	hit := false
	for _, p := range f.paths {
		if p == "GET /v1/models" {
			hit = true
		}
	}
	if !hit {
		t.Errorf("vendor's GET /models was never called: %v", f.paths)
	}
}
