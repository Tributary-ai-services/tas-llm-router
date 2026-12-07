package providers

import (
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

func TestConfiguredCapabilities_PriceIsTheHighestDeclaredRate(t *testing.T) {
	c := ConfiguredCapabilities("v", "V", KindOpenAI, []types.ModelInfo{
		{Name: "a", InputCostPer1K: 0.001, OutputCostPer1K: 0.004, MaxContextWindow: 8000},
		{Name: "b", InputCostPer1K: 0.002, OutputCostPer1K: 0.003, MaxContextWindow: 128000, SupportsStructured: true},
	}, Features{Batch: true})
	if c.CostPer1KTokens != (types.CostStructure{InputCostPer1K: 0.002, OutputCostPer1K: 0.004, Currency: "USD"}) {
		t.Errorf("cost = %+v, want the upper bound 0.002/0.004 USD", c.CostPer1KTokens)
	}
	if c.MaxContextWindow != 128000 || !c.SupportsStructuredOutput || c.SupportsFunctions {
		t.Errorf("window=%d structured=%v functions=%v", c.MaxContextWindow, c.SupportsStructuredOutput, c.SupportsFunctions)
	}
	if !c.SupportsBatch || c.SupportsAssistants {
		t.Errorf("features not taken from the entry: batch=%v assistants=%v", c.SupportsBatch, c.SupportsAssistants)
	}
	if c.OpenAISpecific != nil || c.AnthropicSpecific != nil || c.SupportsVision || c.SupportsParallelFunctions {
		t.Error("a configured card must not claim first-party vendor features")
	}
}

func TestConfiguredCapabilities_OneUnpricedModelMakesItUnpriced(t *testing.T) {
	c := ConfiguredCapabilities("v", "", KindAnthropic, []types.ModelInfo{
		{Name: "a", InputCostPer1K: 0.001, OutputCostPer1K: 0.002},
		{Name: "b", Unpriced: true},
	}, Features{})
	if c.CostPer1KTokens != (types.CostStructure{Unpriced: true}) {
		t.Errorf("cost = %+v, want unpriced", c.CostPer1KTokens)
	}
}
