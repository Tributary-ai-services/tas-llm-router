package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

// AIQG-137: a config-added provider's provider-level capability card is built
// from its own entry. A `kind: openai` Ollama used to report OpenAI's GPT-4
// price (0.005/0.015), tool use, structured output and an openai_specific
// block, while its model entry correctly said $0 and no tools. Driven through
// the real config -> registerProviders -> server path and read back off the
// two endpoints that expose the card.
func TestConfiguredProvider_CardComesFromItsOwnEntry(t *testing.T) {
	// Through PROVIDERS_FILE, the way the live Ollama entry is added.
	pf := filepath.Join(t.TempDir(), "providers.yaml")
	if err := os.WriteFile(pf, []byte(`list:
  - name: ollama
    kind: openai
    display_name: Ollama
    base_url: http://ollama.invalid:11434/v1
    api_key: ollama
    models:
      - name: "qwen2.5:0.5b"
        max_context_window: 32768
    pricing:
      "qwen2.5:0.5b": {input_per_1k: 0, output_per_1k: 0}
  - name: mystery
    kind: anthropic
    base_url: http://mystery.invalid/v1
    api_key: k
    models:
      - name: m1
`), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PROVIDERS_FILE", pf)
	f := newFakeVendor(t)
	h, _, _, _ := bootGateway(t, f.srv.URL, "")

	type card struct {
		SupportsFunctions        bool            `json:"supports_functions"`
		SupportsStructuredOutput bool            `json:"supports_structured_output"`
		SupportsStreaming        bool            `json:"supports_streaming"`
		MaxContextWindow         int             `json:"max_context_window"`
		OpenAISpecific           json.RawMessage `json:"openai_specific"`
		AnthropicSpecific        json.RawMessage `json:"anthropic_specific"`
		Cost                     struct {
			In       float64 `json:"input_cost_per_1k"`
			Out      float64 `json:"output_cost_per_1k"`
			Currency string  `json:"currency"`
			Unpriced bool    `json:"unpriced"`
		} `json:"cost_per_1k_tokens"`
	}
	get := func(path string, into any) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s = %d: %s", path, w.Code, w.Body.String())
		}
		if err := json.Unmarshal(w.Body.Bytes(), into); err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
	}

	var all struct {
		Capabilities map[string]card `json:"capabilities"`
	}
	get("/v1/capabilities", &all)
	var one struct {
		Capabilities card `json:"capabilities"`
	}
	get("/v1/providers/ollama", &one)

	for where, c := range map[string]card{"/v1/capabilities": all.Capabilities["ollama"], "/v1/providers/ollama": one.Capabilities} {
		if c.Cost.In != 0 || c.Cost.Out != 0 || c.Cost.Currency != "USD" || c.Cost.Unpriced {
			t.Errorf("%s: ollama price = %+v, want its declared 0/0 USD", where, c.Cost)
		}
		if c.SupportsFunctions || c.SupportsStructuredOutput {
			t.Errorf("%s: ollama claims tools=%v structured=%v; its model declares neither", where, c.SupportsFunctions, c.SupportsStructuredOutput)
		}
		if len(c.OpenAISpecific) != 0 {
			t.Errorf("%s: ollama carries OpenAI's vendor block: %s", where, c.OpenAISpecific)
		}
		if !c.SupportsStreaming || c.MaxContextWindow != 32768 {
			t.Errorf("%s: streaming=%v window=%d", where, c.SupportsStreaming, c.MaxContextWindow)
		}
	}

	// A model with no declared price makes the provider unpriced, never a
	// borrowed figure; an anthropic-kind entry no more inherits Anthropic's
	// card than an openai-kind one inherits OpenAI's.
	m := all.Capabilities["mystery"]
	if !m.Cost.Unpriced || m.Cost.In != 0 || m.Cost.Out != 0 {
		t.Errorf("mystery price = %+v, want unpriced", m.Cost)
	}
	if m.SupportsFunctions || len(m.AnthropicSpecific) != 0 {
		t.Errorf("mystery inherited Anthropic's card: tools=%v block=%s", m.SupportsFunctions, m.AnthropicSpecific)
	}

	// The entry that DOES declare tools keeps them.
	if !all.Capabilities["acme"].SupportsFunctions {
		t.Error("acme's model declares supports_functions; the provider card lost it")
	}
	if c := all.Capabilities["acme"].Cost; c.In != 0.001 || c.Out != 0.002 {
		t.Errorf("acme price = %+v, want its own 0.001/0.002", c)
	}
}
