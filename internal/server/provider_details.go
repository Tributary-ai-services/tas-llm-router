package server

import (
	"net/url"
	"sort"

	"github.com/tributary-ai/llm-router-waf/internal/providers"
)

// ProviderDetail describes one configured provider for GET /v1/providers
// (Plan #23 R4). Name is identity — the value BYOK credentials, route rules,
// failover chains, metrics and events all use. Kind is only the wire protocol.
type ProviderDetail struct {
	Name        string `json:"name"`
	Kind        string `json:"kind,omitempty"`
	DisplayName string `json:"display_name,omitempty"`
	// BaseURL is the endpoint the provider calls, with any userinfo, query and
	// fragment removed. For kind openai it includes the version path (…/v1);
	// for kind anthropic it does not, matching each SDK's own convention.
	BaseURL string `json:"base_url,omitempty"`
}

// providerLookup is the slice of the router providerDetails needs.
type providerLookup interface {
	GetProvider(name string) (providers.LLMProvider, bool)
}

// providerDetails returns a detail entry per name, sorted by name.
func providerDetails(r providerLookup, names []string) []ProviderDetail {
	out := make([]ProviderDetail, 0, len(names))
	for _, n := range names {
		p, ok := r.GetProvider(n)
		if !ok {
			continue
		}
		d := ProviderDetail{Name: p.GetProviderName(), Kind: string(providers.KindOf(p))}
		if d.Name == "" {
			d.Name = n
		}
		d.DisplayName = p.GetCapabilities().DisplayName
		if er, ok := p.(providers.EndpointReporter); ok {
			d.BaseURL = sanitizeBaseURL(er.EndpointBaseURL())
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// sanitizeBaseURL strips anything secret-shaped from a base URL before it is
// published: credentials in the userinfo, and the query and fragment, which
// some vendors accept an API key in. An unparsable URL is withheld entirely.
func sanitizeBaseURL(raw string) string {
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}
