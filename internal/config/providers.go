package config

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

	resilience "github.com/Tributary-ai-services/aether-shared/go-aiqg-resilience"

	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// ProviderEntry is one named upstream vendor (Plan #23 R1). Adding a vendor
// that speaks an OpenAI- or Anthropic-compatible API is one of these in
// `providers.list`, and nothing else:
//
//	providers:
//	  list:
//	    - name: mistral                 # identity: metrics, billing, events, BYOK
//	      kind: openai                  # wire protocol: openai | anthropic
//	      display_name: Mistral
//	      base_url: https://api.mistral.ai/v1
//	      api_key_env: MISTRAL_API_KEY  # or api_key: "..."
//	      models:
//	        - name: mistral-large-latest
//	      pricing:                      # USD per 1K tokens; absent = unpriced
//	        mistral-large-latest: {input_per_1k: 0.002, output_per_1k: 0.006}
//	      capabilities:                 # vendor extensions; compatible default = all off
//	        embeddings: true
//
// The legacy `providers.openai` and `providers.anthropic` keys still work and
// resolve to entries named "openai" and "anthropic" with the first-party
// feature set, so existing configuration loads with identical behaviour.
type ProviderEntry struct {
	Name         string                     `yaml:"name"`
	Kind         string                     `yaml:"kind"`
	DisplayName  string                     `yaml:"display_name"`
	BaseURL      string                     `yaml:"base_url"`
	APIKey       string                     `yaml:"api_key"`
	APIKeyEnv    string                     `yaml:"api_key_env"`
	OrgID        string                     `yaml:"org_id"`
	Timeout      time.Duration              `yaml:"timeout"`
	Models       []types.ModelInfo          `yaml:"models"`
	Pricing      map[string]ModelPrice      `yaml:"pricing"`
	Capabilities providers.FeatureOverrides `yaml:"capabilities"`
	// Hosting is where this endpoint runs (Plan #24 2c, D8): region and the
	// jurisdiction whose law governs it ("US", "CN", or "SELF" for our own
	// hosting). A bundle's provider allowlist matches on it, and endpoints in
	// a default-denied jurisdiction (CN) are refused unless explicitly
	// allowed. Deployment fact, declared here and never by a bundle.
	Hosting resilience.Hosting `yaml:"hosting"`
}

// ModelPrice is a declared per-model rate, USD per 1,000 tokens. Both fields
// are required: a half-declared price is a config error, not a guess.
type ModelPrice struct {
	InputPer1K  *float64 `yaml:"input_per_1k"`
	OutputPer1K *float64 `yaml:"output_per_1k"`
}

// ResolvedProvider is a ProviderEntry after defaults, key lookup and
// validation: what registration actually builds from.
type ResolvedProvider struct {
	Name        string
	Kind        providers.Kind
	DisplayName string
	BaseURL     string
	APIKey      string
	OrgID       string
	Timeout     time.Duration
	Models      []types.ModelInfo
	Features    providers.Features
	// Legacy is true for the entries synthesised from providers.openai /
	// providers.anthropic. Their prices stay in the in-binary pricing table
	// and their models are never marked unpriced, which is what keeps them
	// byte-for-byte unchanged.
	Legacy bool
	// Priced maps model name -> declared rate, for registration into the
	// cost table. Empty for legacy entries.
	Priced map[string][2]float64
	// Hosting is the endpoint's declared location (see ProviderEntry).
	// Legacy openai/anthropic entries are US.
	Hosting resilience.Hosting
}

// providerNameRE keeps names safe as metric label values, event fields and
// BYOK keys: lower-case, starts with a letter.
var providerNameRE = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,62}$`)

// ResolvedProviders returns every configured provider, legacy slots first (in
// their historical registration order, openai then anthropic) and then the
// list in file order. It rejects duplicate names, unknown kinds and malformed
// entries with an error that names the entry.
func (c *Config) ResolvedProviders() ([]ResolvedProvider, error) {
	var out []ResolvedProvider
	seen := map[string]string{} // name -> where it was declared

	add := func(rp ResolvedProvider, where string) error {
		if prev, dup := seen[rp.Name]; dup {
			return fmt.Errorf("duplicate provider name %q (%s and %s)", rp.Name, prev, where)
		}
		seen[rp.Name] = where
		out = append(out, rp)
		return nil
	}

	if o := c.Providers.OpenAI; o != nil {
		if err := add(ResolvedProvider{
			Name: "openai", Kind: providers.KindOpenAI, BaseURL: o.BaseURL,
			APIKey: o.APIKey, OrgID: o.OrgID, Timeout: o.Timeout, Models: o.Models,
			Features: providers.NativeFeatures(providers.KindOpenAI), Legacy: true,
			Hosting: legacyHosting,
		}, "providers.openai"); err != nil {
			return nil, err
		}
	}
	if a := c.Providers.Anthropic; a != nil {
		if err := add(ResolvedProvider{
			Name: "anthropic", Kind: providers.KindAnthropic, BaseURL: a.BaseURL,
			APIKey: a.APIKey, Timeout: a.Timeout, Models: a.Models,
			Features: providers.NativeFeatures(providers.KindAnthropic), Legacy: true,
			Hosting: legacyHosting,
		}, "providers.anthropic"); err != nil {
			return nil, err
		}
	}

	for i, e := range c.Providers.List {
		where := fmt.Sprintf("providers.list[%d]", i)
		rp, err := resolveEntry(e, where)
		if err != nil {
			return nil, err
		}
		if err := add(rp, where); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// legacyHosting is the built-in openai and anthropic providers' hosting: both
// are US companies serving from US endpoints.
var legacyHosting = resilience.Hosting{Jurisdiction: "US"}

// validHostingJurisdiction accepts "", "SELF" or an ISO 3166 alpha-2 code.
func validHostingJurisdiction(j string) bool {
	j = strings.TrimSpace(j)
	if j == "" || strings.EqualFold(j, resilience.JurisdictionSelf) {
		return true
	}
	if len(j) != 2 {
		return false
	}
	for _, r := range j {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return false
		}
	}
	return true
}

func resolveEntry(e ProviderEntry, where string) (ResolvedProvider, error) {
	name := strings.TrimSpace(e.Name)
	if name == "" {
		return ResolvedProvider{}, fmt.Errorf("%s: name is required", where)
	}
	if !providerNameRE.MatchString(name) {
		return ResolvedProvider{}, fmt.Errorf("%s: provider name %q must match %s", where, name, providerNameRE)
	}
	where = fmt.Sprintf("%s (%s)", where, name)
	kind, ok := providers.ParseKind(e.Kind)
	if !ok {
		return ResolvedProvider{}, fmt.Errorf("%s: unknown kind %q (want openai or anthropic)", where, e.Kind)
	}

	key := e.APIKey
	if e.APIKeyEnv != "" {
		if v := os.Getenv(e.APIKeyEnv); v != "" {
			key = v
		}
	}
	if key == "" {
		if e.APIKeyEnv != "" {
			return ResolvedProvider{}, fmt.Errorf("%s: api_key_env %s is unset or empty and no api_key is given", where, e.APIKeyEnv)
		}
		return ResolvedProvider{}, fmt.Errorf("%s: api_key or api_key_env is required", where)
	}
	if len(e.Models) == 0 {
		return ResolvedProvider{}, fmt.Errorf("%s: at least one model is required", where)
	}

	timeout := e.Timeout
	if timeout <= 0 {
		timeout = providerRequestTimeout
	}

	models := make([]types.ModelInfo, len(e.Models))
	modelNames := map[string]bool{}
	priced := map[string][2]float64{}
	for i, m := range e.Models {
		if m.Name == "" {
			return ResolvedProvider{}, fmt.Errorf("%s: models[%d] has no name", where, i)
		}
		if m.ProviderModelID == "" {
			m.ProviderModelID = m.Name
		}
		modelNames[m.Name] = true
		if p, ok := e.Pricing[m.Name]; ok {
			if p.InputPer1K == nil || p.OutputPer1K == nil {
				return ResolvedProvider{}, fmt.Errorf("%s: pricing for %s needs both input_per_1k and output_per_1k", where, m.Name)
			}
			if *p.InputPer1K < 0 || *p.OutputPer1K < 0 {
				return ResolvedProvider{}, fmt.Errorf("%s: pricing for %s is negative", where, m.Name)
			}
			m.InputCostPer1K, m.OutputCostPer1K = *p.InputPer1K, *p.OutputPer1K
			priced[m.Name] = [2]float64{m.InputCostPer1K, m.OutputCostPer1K}
		} else if m.InputCostPer1K > 0 || m.OutputCostPer1K > 0 {
			// A non-zero rate on the model itself is unambiguous.
			priced[m.Name] = [2]float64{m.InputCostPer1K, m.OutputCostPer1K}
		} else {
			// Zero rates on the model are ambiguous (free or unknown?), so
			// only an explicit pricing entry can say "free".
			m.Unpriced = true
		}
		models[i] = m
	}
	for model := range e.Pricing {
		if !modelNames[model] {
			return ResolvedProvider{}, fmt.Errorf("%s: pricing names %s, which is not in models", where, model)
		}
	}

	if !validHostingJurisdiction(e.Hosting.Jurisdiction) {
		return ResolvedProvider{}, fmt.Errorf("%s: hosting.jurisdiction %q must be a two-letter country code or %s",
			where, e.Hosting.Jurisdiction, resilience.JurisdictionSelf)
	}
	hosting := resilience.Hosting{
		Region:       strings.TrimSpace(e.Hosting.Region),
		Jurisdiction: strings.ToUpper(strings.TrimSpace(e.Hosting.Jurisdiction)),
	}

	return ResolvedProvider{
		Name: name, Kind: kind, DisplayName: e.DisplayName, BaseURL: e.BaseURL,
		APIKey: key, OrgID: e.OrgID, Timeout: timeout, Models: models,
		Features: e.Capabilities.Apply(providers.DefaultFeatures(kind, e.BaseURL)),
		Priced:   priced,
		Hosting:  hosting,
	}, nil
}
