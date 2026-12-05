package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/providers"
)

// tokenCounter returns the provider that should count tokens for model: one
// that implements exact counting AND declares the count_tokens feature
// (Plan #23 R2 -- an Anthropic-compatible vendor that merely speaks the
// Messages protocol usually has no count endpoint, and must not be sent one).
// A provider that serves the model is preferred; otherwise the first capable
// provider in registration order, which is the pre-named-provider behaviour.
func (s *Server) tokenCounter(model string) providers.TokenCounter {
	var first providers.TokenCounter
	for _, name := range s.router.ListProviders() {
		p, ok := s.router.GetProvider(name)
		if !ok {
			continue
		}
		tc, ok := p.(providers.TokenCounter)
		if !ok || !providers.FeaturesOf(p).CountTokens {
			continue
		}
		if model != "" && servesModel(p, model) {
			return tc
		}
		if first == nil {
			first = tc
		}
	}
	return first
}

// servesModel reports whether p declares model (by name or provider id).
func servesModel(p providers.LLMProvider, model string) bool {
	for _, m := range p.GetCapabilities().SupportedModels {
		if m.Name == model || m.ProviderModelID == model {
			return true
		}
	}
	return false
}

// handleCountTokens serves the native Anthropic POST /v1/messages/count_tokens.
// It parses the Anthropic body (max_tokens NOT required for counting), applies
// the BYOK upstream key, and returns {"input_tokens": N} from the vendor's exact
// count endpoint. Wrapped in AIQG for auth; a stock Anthropic SDK's
// client.messages.count_tokens() works against it.
func (s *Server) handleCountTokens(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		s.writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", "could not read request body")
		return
	}
	chatReq, err := parseAnthropicToChatRequest(body, false)
	if err != nil {
		s.writeAnthropicError(w, http.StatusBadRequest, "invalid_request_error", err.Error())
		return
	}

	tc := s.tokenCounter(chatReq.Model)
	if tc == nil {
		s.writeAnthropicError(w, http.StatusNotImplemented, "api_error", "no configured provider supports token counting")
		return
	}
	vendor := tc.GetProviderName()
	middleware.StampVendor(r.Context(), vendor)
	middleware.StampModel(r.Context(), chatReq.Model)

	if nr := s.applyBYOKKey(w, r, vendor); nr == nil {
		return
	} else {
		r = nr
	}

	n, err := tc.CountTokens(r.Context(), chatReq)
	if err != nil {
		s.writeAnthropicError(w, http.StatusBadGateway, "api_error", fmt.Sprintf("count_tokens failed: %v", err))
		return
	}

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]int{"input_tokens": n})
}
