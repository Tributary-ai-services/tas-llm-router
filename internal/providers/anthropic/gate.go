package anthropic

import (
	"strings"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/metrics"
)

// gateRequest returns req with every Anthropic extension this provider has
// not declared removed, so it is never sent upstream (Plan #23 R2). A vendor
// that merely speaks the Anthropic Messages protocol rarely implements prompt
// caching or extended thinking, and an unknown field there is a 400 at best.
//
// The caller's request is never mutated: it may be replayed against another
// provider by fallback, and that provider may support what this one does not.
// A request that needs no change is returned as-is, so the first-party path
// pays nothing for this.
//
// Each withheld item is counted on aiqg_param_dropped_total under this
// provider's NAME, which is its identity.
func (p *AnthropicProvider) gateRequest(req *types.ChatRequest) *types.ChatRequest {
	if req == nil {
		return nil
	}
	f := p.Features()
	vendor := p.GetProviderName()
	if !needsGate(req, f.PromptCaching, f.Reasoning) {
		return req
	}
	drop := func(param string) { metrics.ParamDroppedTotal.WithLabelValues(vendor, param).Inc() }

	// gateCC returns the control to keep: nil when caching is off, and with an
	// unrecognised TTL cleared (counted here, under the right name, rather than
	// deep in the renderer under the legacy one).
	gateCC := func(cc *types.CacheControl) *types.CacheControl {
		if cc == nil {
			return nil
		}
		if !f.PromptCaching {
			drop("cache_control")
			return nil
		}
		if cc.TTL != "" && !validCacheTTL(cc.TTL) {
			drop("cache_control_ttl")
			c := *cc
			c.TTL = ""
			return &c
		}
		return cc
	}

	out := *req
	if !f.Reasoning && out.Thinking != nil {
		drop("thinking")
		out.Thinking = nil
	}

	out.Messages = make([]types.Message, len(req.Messages))
	for i, m := range req.Messages {
		m.CacheControl = gateCC(m.CacheControl)
		if !f.Reasoning && len(m.Reasoning) > 0 {
			drop("thinking_block")
			m.Reasoning = nil
		}
		if parts, ok := m.Content.([]types.ContentPart); ok {
			kept := make([]types.ContentPart, 0, len(parts))
			for _, part := range parts {
				if !f.Reasoning && (part.Type == "thinking" || part.Type == "redacted_thinking") {
					drop("thinking_block")
					continue
				}
				part.CacheControl = gateCC(part.CacheControl)
				kept = append(kept, part)
			}
			m.Content = kept
		}
		out.Messages[i] = m
	}

	if len(req.Tools) > 0 {
		out.Tools = make([]types.Tool, len(req.Tools))
		for i, t := range req.Tools {
			t.CacheControl = gateCC(t.CacheControl)
			out.Tools[i] = t
		}
	}
	return &out
}

func validCacheTTL(ttl string) bool {
	switch strings.ToLower(ttl) {
	case "5m", "1h":
		return true
	}
	return false
}

// needsGate reports whether req carries anything gateRequest would change.
func needsGate(req *types.ChatRequest, caching, reasoning bool) bool {
	ccNeeds := func(cc *types.CacheControl) bool {
		return cc != nil && (!caching || (cc.TTL != "" && !validCacheTTL(cc.TTL)))
	}
	if !reasoning && req.Thinking != nil {
		return true
	}
	for _, m := range req.Messages {
		if ccNeeds(m.CacheControl) || (!reasoning && len(m.Reasoning) > 0) {
			return true
		}
		if parts, ok := m.Content.([]types.ContentPart); ok {
			for _, part := range parts {
				if ccNeeds(part.CacheControl) {
					return true
				}
				if !reasoning && (part.Type == "thinking" || part.Type == "redacted_thinking") {
					return true
				}
			}
		}
	}
	for _, t := range req.Tools {
		if ccNeeds(t.CacheControl) {
			return true
		}
	}
	return false
}
