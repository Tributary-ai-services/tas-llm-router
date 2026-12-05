package providers

import (
	"net/url"
	"strings"
)

// Kind is the wire protocol a provider speaks. It decides which client is
// built and which vendor-specific FEATURES may be attempted. It is NOT the
// provider's identity: identity (metrics labels, billing, events, BYOK lookup)
// is the configured provider NAME, and two providers of the same kind -- the
// real OpenAI and a self-hosted vLLM, say -- are distinct vendors that happen
// to share a protocol (Plan #23 track R).
type Kind string

const (
	KindOpenAI    Kind = "openai"
	KindAnthropic Kind = "anthropic"
)

// ParseKind validates a configured kind. The empty string is not a kind.
func ParseKind(s string) (Kind, bool) {
	switch Kind(strings.ToLower(strings.TrimSpace(s))) {
	case KindOpenAI:
		return KindOpenAI, true
	case KindAnthropic:
		return KindAnthropic, true
	}
	return "", false
}

// Features are the vendor-specific extensions a provider may be sent. They are
// the things an "OpenAI-compatible" or "Anthropic-compatible" API is most
// likely NOT to implement, and an unsupported one is a hard 400 at best and a
// silently different answer at worst. A feature that is off is SKIPPED -- never
// sent upstream -- and the skip is counted (aiqg_param_dropped_total).
//
// Which features apply depends on the kind: Betas and CountTokens only mean
// something on the Anthropic wire, Embeddings/Batch/Assistants only on the
// OpenAI one. A flag on the wrong kind is inert.
type Features struct {
	// PromptCaching: cache_control breakpoints are sent upstream (Anthropic).
	PromptCaching bool `json:"prompt_caching"`
	// Reasoning: extended-thinking parameters and signed thinking blocks are
	// sent upstream (Anthropic `thinking`).
	Reasoning bool `json:"reasoning"`
	// Betas: allowlisted `anthropic-beta` header values are forwarded.
	Betas bool `json:"betas"`
	// CountTokens: the vendor's exact count_tokens endpoint may serve
	// POST /v1/messages/count_tokens.
	CountTokens bool `json:"count_tokens"`
	// Embeddings: the vendor may serve POST /v1/embeddings.
	Embeddings bool `json:"embeddings"`
	// Batch: the vendor's batch API is advertised.
	Batch bool `json:"batch"`
	// Assistants: the vendor's assistants API is advertised.
	Assistants bool `json:"assistants"`
}

// NativeFeatures is what the first-party vendor of a kind supports. It is
// exactly what the two hard-wired providers did before named providers
// existed, so the legacy `providers.openai` / `providers.anthropic` entries
// keep their behaviour byte for byte.
func NativeFeatures(k Kind) Features {
	switch k {
	case KindAnthropic:
		return Features{PromptCaching: true, Reasoning: true, Betas: true, CountTokens: true}
	case KindOpenAI:
		return Features{Embeddings: true, Batch: true, Assistants: true}
	}
	return Features{}
}

// CompatibleFeatures is the conservative default for a third-party vendor that
// merely speaks a kind's protocol: plain chat, tools and streaming only. Each
// extension must be switched on explicitly in config, once someone has checked
// that the vendor implements it.
func CompatibleFeatures() Features { return Features{} }

// DefaultFeatures picks native or compatible for a configured entry. An empty
// base_url means the SDK's own default endpoint, i.e. the real vendor, and so
// does the vendor's own public host; anything else is a compatible vendor.
func DefaultFeatures(k Kind, baseURL string) Features {
	if IsFirstPartyEndpoint(k, baseURL) {
		return NativeFeatures(k)
	}
	return CompatibleFeatures()
}

// IsFirstPartyEndpoint reports whether baseURL is the kind's own vendor.
func IsFirstPartyEndpoint(k Kind, baseURL string) bool {
	if strings.TrimSpace(baseURL) == "" {
		return true
	}
	u, err := url.Parse(baseURL)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	switch k {
	case KindOpenAI:
		return host == "api.openai.com"
	case KindAnthropic:
		return host == "api.anthropic.com"
	}
	return false
}

// FeatureOverrides is the config surface for Features: each set field
// replaces the default, an unset one keeps it.
type FeatureOverrides struct {
	PromptCaching *bool `yaml:"prompt_caching" json:"prompt_caching,omitempty"`
	Reasoning     *bool `yaml:"reasoning" json:"reasoning,omitempty"`
	Betas         *bool `yaml:"betas" json:"betas,omitempty"`
	CountTokens   *bool `yaml:"count_tokens" json:"count_tokens,omitempty"`
	Embeddings    *bool `yaml:"embeddings" json:"embeddings,omitempty"`
	Batch         *bool `yaml:"batch" json:"batch,omitempty"`
	Assistants    *bool `yaml:"assistants" json:"assistants,omitempty"`
}

// Apply returns f with every set override applied.
func (o FeatureOverrides) Apply(f Features) Features {
	set := func(dst *bool, v *bool) {
		if v != nil {
			*dst = *v
		}
	}
	set(&f.PromptCaching, o.PromptCaching)
	set(&f.Reasoning, o.Reasoning)
	set(&f.Betas, o.Betas)
	set(&f.CountTokens, o.CountTokens)
	set(&f.Embeddings, o.Embeddings)
	set(&f.Batch, o.Batch)
	set(&f.Assistants, o.Assistants)
	return f
}

// FeatureReporter is implemented by providers that know their feature set.
type FeatureReporter interface {
	Features() Features
}

// KindReporter is implemented by providers that know their wire protocol.
type KindReporter interface {
	ProviderKind() Kind
}

// EndpointReporter is implemented by providers that can say which base URL
// they call (Plan #23 R4). The dashboard uses it to probe a stored BYOK key
// against the vendor that key is for.
type EndpointReporter interface {
	EndpointBaseURL() string
}

// FeaturesOf returns p's feature set. A provider that does not report one (a
// test double, say) is assumed to support whatever optional interfaces it
// implements, which is how the server decided before features existed.
func FeaturesOf(p LLMProvider) Features {
	if fr, ok := p.(FeatureReporter); ok {
		return fr.Features()
	}
	var f Features
	_, f.CountTokens = p.(TokenCounter)
	_, f.Embeddings = p.(EmbeddingProvider)
	if bp, ok := p.(BatchProvider); ok {
		f.Batch = bp.SupportsBatch()
	}
	if ap, ok := p.(AssistantProvider); ok {
		f.Assistants = ap.SupportsAssistants()
	}
	return f
}

// KindOf returns p's wire protocol, falling back to its name for a provider
// that does not report one (the legacy providers' names were their kinds).
func KindOf(p LLMProvider) Kind {
	if kr, ok := p.(KindReporter); ok {
		return kr.ProviderKind()
	}
	if k, ok := ParseKind(p.GetProviderName()); ok {
		return k
	}
	return ""
}
