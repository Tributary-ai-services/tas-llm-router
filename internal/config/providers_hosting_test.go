package config

import (
	"strings"
	"testing"
)

// Plan #24 2c: hosting is declared per provider, normalised, and validated;
// the built-in providers are US.
func TestResolvedProviders_Hosting(t *testing.T) {
	clearKeys(t)
	t.Setenv("OPENAI_API_KEY", "sk-test")
	cfg, err := LoadConfig(writeYAML(t, `
providers:
  openai:
    api_key: ${OPENAI_API_KEY}
  list:
    - name: dashscope
      kind: openai
      base_url: https://dashscope.example/v1
      api_key: k
      models: [{name: qwen-plus}]
      hosting: {region: cn-beijing, jurisdiction: cn}
    - name: ollama
      kind: openai
      base_url: http://ollama:11434/v1
      api_key: ollama
      models: [{name: "qwen2.5:0.5b"}]
      hosting: {jurisdiction: SELF}
`))
	if err != nil {
		t.Fatal(err)
	}
	rps, err := cfg.ResolvedProviders()
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, rp := range rps {
		got[rp.Name] = rp.Hosting.Jurisdiction + "|" + rp.Hosting.Region
	}
	want := map[string]string{"openai": "US|", "dashscope": "CN|cn-beijing", "ollama": "SELF|"}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s hosting = %q, want %q", k, got[k], v)
		}
	}
}

func TestResolvedProviders_BadJurisdiction(t *testing.T) {
	clearKeys(t)
	_, err := LoadConfig(writeYAML(t, `
providers:
  list:
    - name: v
      kind: openai
      base_url: https://v.example/v1
      api_key: k
      models: [{name: m}]
      hosting: {jurisdiction: China}
`))
	if err == nil || !strings.Contains(err.Error(), "hosting.jurisdiction") {
		t.Fatalf("err = %v, want a hosting.jurisdiction error", err)
	}
}
