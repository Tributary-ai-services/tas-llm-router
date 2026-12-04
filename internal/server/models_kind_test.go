package server

import (
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// Plan #23 R2: the Anthropic SDK's model list is a question about the wire
// protocol, so a named Anthropic-kind vendor belongs in it and a named
// OpenAI-kind vendor does not -- whatever either is called.
func TestSpeaksAnthropic_FollowsKindNotName(t *testing.T) {
	cases := []struct {
		name string
		pc   types.ProviderCapabilities
		want bool
	}{
		{"legacy anthropic, no kind", types.ProviderCapabilities{ProviderName: "anthropic"}, true},
		{"legacy openai, no kind", types.ProviderCapabilities{ProviderName: "openai"}, false},
		{"named anthropic-kind vendor", types.ProviderCapabilities{ProviderName: "kimi", ProviderKind: "anthropic"}, true},
		{"openai-kind vendor named anthropic", types.ProviderCapabilities{ProviderName: "anthropic", ProviderKind: "openai"}, false},
	}
	for _, tc := range cases {
		if got := speaksAnthropic("", tc.pc); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}
