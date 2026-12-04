package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/providers"
)

func writeYAML(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// clearKeys isolates a test from the developer's / CI's real vendor keys.
func clearKeys(t *testing.T) {
	t.Setenv("OPENAI_API_KEY", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
}

func names(rps []ResolvedProvider) []string {
	var out []string
	for _, rp := range rps {
		out = append(out, rp.Name)
	}
	return out
}

// Legacy: today's configuration (env-only, as the pod runs, and the checked-in
// configs/config.yaml) resolves to exactly the two historical providers, with
// the first-party feature set, the configured models untouched, and nothing
// marked unpriced.
func TestResolvedProviders_Legacy(t *testing.T) {
	for _, path := range []string{"", "../../configs/config.yaml"} {
		t.Run("config="+path, func(t *testing.T) {
			clearKeys(t)
			t.Setenv("OPENAI_API_KEY", "sk-test")
			t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatalf("LoadConfig: %v", err)
			}
			rps, err := cfg.ResolvedProviders()
			if err != nil {
				t.Fatal(err)
			}
			if got := names(rps); !reflect.DeepEqual(got, []string{"openai", "anthropic"}) {
				t.Fatalf("providers = %v, want [openai anthropic]", got)
			}
			o, a := rps[0], rps[1]
			if !o.Legacy || !a.Legacy {
				t.Error("legacy slots must resolve as Legacy entries")
			}
			if o.Kind != providers.KindOpenAI || a.Kind != providers.KindAnthropic {
				t.Errorf("kinds = %s/%s", o.Kind, a.Kind)
			}
			if o.Features != providers.NativeFeatures(providers.KindOpenAI) ||
				a.Features != providers.NativeFeatures(providers.KindAnthropic) {
				t.Error("legacy entries must carry the first-party feature set")
			}
			if !reflect.DeepEqual(o.Models, cfg.Providers.OpenAI.Models) ||
				!reflect.DeepEqual(a.Models, cfg.Providers.Anthropic.Models) {
				t.Error("legacy models must pass through unchanged")
			}
			for _, rp := range rps {
				if len(rp.Priced) != 0 {
					t.Errorf("%s: legacy prices must stay in the in-binary table", rp.Name)
				}
				for _, m := range rp.Models {
					if m.Unpriced {
						t.Errorf("%s/%s marked unpriced on a legacy entry", rp.Name, m.Name)
					}
				}
			}
			if got := cfg.GetEnabledProviders(); !reflect.DeepEqual(got, []string{"openai", "anthropic"}) {
				t.Errorf("GetEnabledProviders = %v", got)
			}
		})
	}
}

func TestResolvedProviders_ListOnly(t *testing.T) {
	clearKeys(t)
	t.Setenv("GROQ_KEY", "gsk-test")
	cfg, err := LoadConfig(writeYAML(t, `
providers:
  list:
    - name: groq
      kind: openai
      display_name: Groq
      base_url: https://api.groq.com/openai/v1
      api_key_env: GROQ_KEY
      models:
        - name: llama-3.3-70b
        - name: free-model
        - name: inline-priced
          input_cost_per_1k: 0.001
          output_cost_per_1k: 0.002
      pricing:
        llama-3.3-70b: {input_per_1k: 0.00059, output_per_1k: 0.00079}
        free-model: {input_per_1k: 0, output_per_1k: 0}
    - name: vllm-local
      kind: anthropic
      base_url: http://vllm.svc:8000
      api_key: none
      models:
        - name: qwen
      capabilities:
        prompt_caching: true
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	rps, err := cfg.ResolvedProviders()
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rps); !reflect.DeepEqual(got, []string{"groq", "vllm-local"}) {
		t.Fatalf("providers = %v (legacy slots without keys must not appear)", got)
	}
	g := rps[0]
	if g.APIKey != "gsk-test" || g.DisplayName != "Groq" || g.Kind != providers.KindOpenAI {
		t.Errorf("groq resolved wrong: %+v", g)
	}
	if g.Features != providers.CompatibleFeatures() {
		t.Errorf("a compatible vendor must default to the conservative set, got %+v", g.Features)
	}
	if g.Timeout != providerRequestTimeout {
		t.Errorf("timeout default = %v", g.Timeout)
	}
	if len(g.Priced) != 3 || g.Priced["free-model"] != [2]float64{0, 0} {
		t.Errorf("priced = %v: an explicit 0/0 is a price, inline non-zero rates count", g.Priced)
	}
	for _, m := range g.Models {
		if m.Unpriced {
			t.Errorf("%s should be priced", m.Name)
		}
	}
	v := rps[1]
	if !v.Features.PromptCaching || v.Features.Reasoning || v.Features.CountTokens {
		t.Errorf("override must set exactly prompt_caching: %+v", v.Features)
	}
	if !v.Models[0].Unpriced {
		t.Error("a model with no price must be marked unpriced, never $0")
	}
	if v.Models[0].ProviderModelID != "qwen" {
		t.Error("provider_model_id defaults to the name")
	}
}

// Mixed: legacy keys and a list coexist; legacy first, then the list. A list
// entry may take over the name "openai" when the file does not set the legacy
// slot, and that entry gets native features because its base_url is OpenAI's.
func TestResolvedProviders_Mixed(t *testing.T) {
	clearKeys(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-test")
	t.Setenv("OPENAI_API_KEY", "sk-test") // would populate the DEFAULTED slot
	cfg, err := LoadConfig(writeYAML(t, `
providers:
  anthropic:
    models:
      - name: claude-haiku-4-5
  list:
    - name: openai
      kind: openai
      api_key_env: OPENAI_API_KEY
      models:
        - name: gpt-4o-mini
    - name: mistral
      kind: openai
      base_url: https://api.mistral.ai/v1
      api_key: m-test
      models:
        - name: mistral-large-latest
`))
	if err != nil {
		t.Fatalf("LoadConfig: %v", err)
	}
	rps, err := cfg.ResolvedProviders()
	if err != nil {
		t.Fatal(err)
	}
	if got := names(rps); !reflect.DeepEqual(got, []string{"anthropic", "openai", "mistral"}) {
		t.Fatalf("providers = %v", got)
	}
	if rps[1].Legacy || rps[1].Features != providers.NativeFeatures(providers.KindOpenAI) {
		t.Errorf("list-entry openai with the default endpoint should be native: %+v", rps[1])
	}
	if rps[2].Features != providers.CompatibleFeatures() {
		t.Errorf("mistral should be compatible: %+v", rps[2].Features)
	}
}

func TestResolvedProviders_Invalid(t *testing.T) {
	cases := []struct {
		name, yaml, want string
	}{
		{"duplicate in list", `
providers:
  list:
    - {name: a, kind: openai, api_key: k, models: [{name: m}]}
    - {name: a, kind: anthropic, api_key: k, models: [{name: m}]}
`, `duplicate provider name "a"`},
		{"duplicate with explicit legacy slot", `
providers:
  openai:
    api_key: k
    models: [{name: m}]
  list:
    - {name: openai, kind: openai, api_key: k, models: [{name: m}]}
`, `duplicate provider name "openai"`},
		{"unknown kind", `
providers:
  list:
    - {name: x, kind: gemini, api_key: k, models: [{name: m}]}
`, `unknown kind "gemini"`},
		{"missing kind", `
providers:
  list:
    - {name: x, api_key: k, models: [{name: m}]}
`, `unknown kind ""`},
		{"missing name", `
providers:
  list:
    - {kind: openai, api_key: k, models: [{name: m}]}
`, "name is required"},
		{"bad name", `
providers:
  list:
    - {name: "My Vendor", kind: openai, api_key: k, models: [{name: m}]}
`, "must match"},
		{"missing key", `
providers:
  list:
    - {name: x, kind: openai, api_key_env: NOPE_UNSET_KEY, models: [{name: m}]}
`, "NOPE_UNSET_KEY is unset"},
		{"no models", `
providers:
  list:
    - {name: x, kind: openai, api_key: k}
`, "at least one model"},
		{"half price", `
providers:
  list:
    - name: x
      kind: openai
      api_key: k
      models: [{name: m}]
      pricing: {m: {input_per_1k: 0.1}}
`, "needs both"},
		{"price for unknown model", `
providers:
  list:
    - name: x
      kind: openai
      api_key: k
      models: [{name: m}]
      pricing: {other: {input_per_1k: 0.1, output_per_1k: 0.1}}
`, "not in models"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clearKeys(t)
			_, err := LoadConfig(writeYAML(t, tc.yaml))
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want containing %q", err, tc.want)
			}
		})
	}
}

func TestResolvedProviders_TimeoutEnvAppliesToList(t *testing.T) {
	clearKeys(t)
	t.Setenv("PROVIDER_REQUEST_TIMEOUT", "42s")
	cfg, err := LoadConfig(writeYAML(t, `
providers:
  list:
    - {name: x, kind: openai, api_key: k, models: [{name: m}]}
`))
	if err != nil {
		t.Fatal(err)
	}
	rps, _ := cfg.ResolvedProviders()
	if rps[0].Timeout.String() != "42s" {
		t.Errorf("timeout = %v", rps[0].Timeout)
	}
}
