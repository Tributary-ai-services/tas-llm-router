package anthropic

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// extendedRequest carries every Anthropic extension the gate controls.
func extendedRequest() *types.ChatRequest {
	return &types.ChatRequest{
		Model:     "compat-model",
		MaxTokens: ip(4096),
		Betas:     []string{"context-1m-2025-08-07"},
		Thinking:  &types.ThinkingConfig{Type: "enabled", BudgetTokens: 2048},
		Tools: []types.Tool{{Type: "function",
			Function:     types.Function{Name: "lookup", Parameters: map[string]any{"type": "object"}},
			CacheControl: &types.CacheControl{Type: "ephemeral"}}},
		Messages: []types.Message{
			{Role: "system", Content: "be brief", CacheControl: &types.CacheControl{Type: "ephemeral", TTL: "1h"}},
			{Role: "user", Content: []types.ContentPart{{Type: "text", Text: "hi", CacheControl: &types.CacheControl{Type: "ephemeral"}}}},
			{Role: "assistant", Content: []types.ContentPart{{Type: "thinking", Thinking: "secret", Signature: "sig"}, {Type: "text", Text: "ok"}}},
			{Role: "user", Content: "again"},
		},
	}
}

type wireCapture struct {
	body, beta string
	calls      int
}

func captureServer(t *testing.T, c *wireCapture) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.calls++
		c.body, c.beta = string(b), r.Header.Get("anthropic-beta")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"compat-model",
			"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn",
			"usage":{"input_tokens":5,"output_tokens":2}}`))
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A named Anthropic-COMPATIBLE vendor with the default (conservative) feature
// set: cache_control, thinking, signed thinking blocks and anthropic-beta must
// all stay off the wire.
func TestGate_CompatibleVendorGetsNoExtensions(t *testing.T) {
	var c wireCapture
	srv := captureServer(t, &c)
	f := providers.CompatibleFeatures()
	p := NewAnthropicProvider(&AnthropicConfig{
		APIKey: "k", BaseURL: srv.URL, Name: "kimi", Features: &f,
		Models: []types.ModelInfo{{Name: "compat-model", ProviderModelID: "compat-model"}},
	}, logrus.New())

	req := extendedRequest()
	before := extendedRequest()
	if _, err := p.ChatCompletion(context.Background(), req); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if c.calls != 1 {
		t.Fatalf("calls = %d", c.calls)
	}
	for _, forbidden := range []string{"cache_control", "thinking", "budget_tokens", "signature", "secret"} {
		if strings.Contains(c.body, forbidden) {
			t.Errorf("%q reached a vendor that did not declare it: %s", forbidden, c.body)
		}
	}
	if c.beta != "" {
		t.Errorf("anthropic-beta = %q, want none", c.beta)
	}
	// The caller's request must be untouched: fallback may replay it against a
	// provider that does support these.
	if !reflect.DeepEqual(req, before) {
		t.Error("gateRequest mutated the caller's request")
	}
	if p.GetProviderName() != "kimi" || p.GetCapabilities().ProviderName != "kimi" {
		t.Errorf("identity = %q", p.GetProviderName())
	}
}

// The legacy first-party provider (no Name, no Features) still sends every
// extension, byte for byte as before.
func TestGate_FirstPartyKeepsExtensions(t *testing.T) {
	var c wireCapture
	srv := captureServer(t, &c)
	p := NewAnthropicProvider(&AnthropicConfig{
		APIKey: "k", BaseURL: srv.URL,
		Models: []types.ModelInfo{{Name: "compat-model", ProviderModelID: "compat-model"}},
	}, logrus.New())
	if _, err := p.ChatCompletion(context.Background(), extendedRequest()); err != nil {
		t.Fatalf("complete: %v", err)
	}
	for _, want := range []string{"cache_control", `"ttl":"1h"`, "budget_tokens", "signature"} {
		if !strings.Contains(c.body, want) {
			t.Errorf("first-party lost %q: %s", want, c.body)
		}
	}
	if c.beta != "context-1m-2025-08-07" {
		t.Errorf("anthropic-beta = %q", c.beta)
	}
	if p.GetProviderName() != "anthropic" {
		t.Errorf("legacy name = %q", p.GetProviderName())
	}
}

// Capabilities are independent: a vendor that declares prompt caching only
// gets cache_control and nothing else.
func TestGate_PerFeature(t *testing.T) {
	var c wireCapture
	srv := captureServer(t, &c)
	f := providers.Features{PromptCaching: true}
	p := NewAnthropicProvider(&AnthropicConfig{
		APIKey: "k", BaseURL: srv.URL, Name: "partial", Features: &f,
		Models: []types.ModelInfo{{Name: "compat-model", ProviderModelID: "compat-model"}},
	}, logrus.New())
	if _, err := p.ChatCompletion(context.Background(), extendedRequest()); err != nil {
		t.Fatalf("complete: %v", err)
	}
	if !strings.Contains(c.body, "cache_control") {
		t.Errorf("declared prompt caching was stripped: %s", c.body)
	}
	if strings.Contains(c.body, "budget_tokens") || strings.Contains(c.body, "signature") {
		t.Errorf("undeclared reasoning was sent: %s", c.body)
	}
	if c.beta != "" {
		t.Errorf("undeclared betas were sent: %q", c.beta)
	}
}

func TestGate_UnchangedRequestIsNotCopied(t *testing.T) {
	f := providers.CompatibleFeatures()
	p := &AnthropicProvider{config: &AnthropicConfig{Features: &f}}
	req := &types.ChatRequest{Model: "m", Messages: []types.Message{{Role: "user", Content: "hi"}}}
	if got := p.gateRequest(req); got != req {
		t.Error("a request with nothing to strip should be returned as-is")
	}
}

func TestEstimateCost_UnpricedIsAnError(t *testing.T) {
	p := &AnthropicProvider{config: &AnthropicConfig{Name: "kimi",
		Models: []types.ModelInfo{{Name: "m", Unpriced: true}}}}
	if _, err := p.EstimateCost(&types.ChatRequest{Model: "m"}); err == nil ||
		!strings.Contains(err.Error(), providers.ErrUnpriced.Error()) {
		t.Errorf("err = %v, want ErrUnpriced", err)
	}
}
