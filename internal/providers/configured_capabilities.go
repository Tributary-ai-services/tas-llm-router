package providers

import "github.com/tributary-ai/llm-router-waf/internal/types"

// ConfiguredCapabilities is the provider-level capability card of a provider
// added by configuration (a `providers.list` / PROVIDERS_FILE entry), built
// from that entry alone (AIQG-137).
//
// The legacy `openai` and `anthropic` providers keep their hard-wired cards.
// A configured entry used to fall through to the same code, so a `kind:
// openai` Ollama reported OpenAI's GPT-4 price (0.005/0.015), tool use,
// structured output and an `openai_specific` block — none of which it has —
// while its own model entry said $0 and no tools. The kind is only the wire
// protocol; it says nothing about what the vendor behind it supports or costs.
//
// So every field here is derived from what the entry declares:
//
//   - functions / structured output: true only if one of its models declares
//     it (the model entries already carry exactly this);
//   - vision: false, as on the built-in cards (the gateway's request
//     translation carries no image content);
//   - parallel functions: false — nothing in an entry can declare it;
//   - streaming: true — both wires stream, and the gateway relays it;
//   - assistants / batch: from the entry's resolved feature set (its
//     `capabilities` block over the compatible or first-party default);
//   - context window: the largest any of its models declares, else 0;
//   - price: the highest declared input and output rate across its models —
//     an upper bound, so a reader never under-prices the provider — and only
//     when EVERY model is priced. One unpriced model makes the provider
//     unpriced (Unpriced=true, rates 0, no currency): a figure that silently
//     ignored a model of unknown price would be a guess;
//   - no vendor-specific block: those describe the first-party vendor.
func ConfiguredCapabilities(name, displayName string, kind Kind, models []types.ModelInfo, f Features) types.ProviderCapabilities {
	caps := types.ProviderCapabilities{
		ProviderName:          name,
		DisplayName:           displayName,
		ProviderKind:          string(kind),
		SupportedModels:       models,
		SupportsStreaming:     true,
		SupportsAssistants:    f.Assistants,
		SupportsBatch:         f.Batch,
		SupportedImageFormats: []string{},
	}
	priced := len(models) > 0
	var in, out float64
	for _, m := range models {
		caps.SupportsFunctions = caps.SupportsFunctions || m.SupportsFunctions
		caps.SupportsStructuredOutput = caps.SupportsStructuredOutput || m.SupportsStructured
		if m.MaxContextWindow > caps.MaxContextWindow {
			caps.MaxContextWindow = m.MaxContextWindow
		}
		if m.Unpriced {
			priced = false
		}
		in, out = max(in, m.InputCostPer1K), max(out, m.OutputCostPer1K)
	}
	if priced {
		caps.CostPer1KTokens = types.CostStructure{InputCostPer1K: in, OutputCostPer1K: out, Currency: "USD"}
	} else {
		caps.CostPer1KTokens = types.CostStructure{Unpriced: true}
	}
	return caps
}
