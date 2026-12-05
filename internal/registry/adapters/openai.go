package adapters

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// OpenAIAdapter discovers OpenAI models from the ListModels API, filters to the
// chat-capable ones, and enriches each with pricing/capability data from the
// provider's static config.
type OpenAIAdapter struct {
	// name is the provider key the registry files models under; "openai"
	// unless built WithName for a named OpenAI-compatible vendor.
	name string
	// anyModel drops the gpt-/o-series prefix filter, which only describes
	// OpenAI's own catalogue: a compatible vendor's GET /models lists ids like
	// "mistral-large-latest" or "meta-llama/Llama-3-70b" that it would discard
	// wholesale. The non-chat denylist still applies.
	anyModel bool
	lister   OpenAIModelLister
	static   map[string]types.ModelInfo // model id -> static pricing/caps
	logger   *logrus.Logger
}

var _ ProviderAdapter = (*OpenAIAdapter)(nil)

// NewOpenAIAdapter builds the adapter over a model lister and the provider's
// statically-configured models (used to enrich discovered ids with pricing and
// capabilities that the ListModels API does not return).
func NewOpenAIAdapter(lister OpenAIModelLister, staticModels []types.ModelInfo, logger *logrus.Logger) *OpenAIAdapter {
	if logger == nil {
		logger = logrus.New()
	}
	idx := make(map[string]types.ModelInfo, len(staticModels)*2)
	for _, m := range staticModels {
		if m.Name != "" {
			idx[m.Name] = m
		}
		if m.ProviderModelID != "" {
			idx[m.ProviderModelID] = m
		}
	}
	return &OpenAIAdapter{name: "openai", lister: lister, static: idx, logger: logger}
}

// WithName re-keys the adapter for a named OpenAI-compatible provider (Plan
// #23 R3). firstParty keeps OpenAI's own chat-model prefix filter; a
// compatible vendor's ids are kept unless they hit the non-chat denylist.
func (a *OpenAIAdapter) WithName(name string, firstParty bool) *OpenAIAdapter {
	if name != "" {
		a.name = name
	}
	a.anyModel = !firstParty
	return a
}

func (a *OpenAIAdapter) GetProviderName() string { return a.name }

func (a *OpenAIAdapter) chatCapable(id string) bool {
	if a.anyModel {
		return !isNonChatModel(id)
	}
	return isChatCapableOpenAI(id)
}

// DiscoverModels lists the account's models and returns the chat-capable ones,
// enriched from static config and stamped active/now.
func (a *OpenAIAdapter) DiscoverModels(ctx context.Context) ([]types.ModelInfo, error) {
	ids, err := a.lister.ListModelIDs(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s discover: %w", a.name, err)
	}
	now := time.Now().UTC()
	out := make([]types.ModelInfo, 0, len(ids))
	for _, id := range ids {
		if !a.chatCapable(id) {
			continue
		}
		m, ok := a.static[id]
		if !ok {
			// Discovered but not in config: carry it anyway (routing may still
			// use it) with just the id — pricing/caps stay zero until config or
			// a later enrichment fills them.
			m = types.ModelInfo{Name: id, ProviderModelID: id}
		}
		m.Status = types.ModelStatusActive
		m.LastValidated = now
		out = append(out, m)
	}
	return out, nil
}

// isNonChatModel reports ids that are clearly not chat models (embeddings,
// speech, images, moderation, legacy completions).
func isNonChatModel(id string) bool {
	id = strings.ToLower(id)
	for _, bad := range []string{
		"embed", "whisper", "rerank", "tts", "audio", "realtime", "transcribe",
		"moderation", "dall-e", "image", "babbage", "davinci", "search", "similarity", "edit",
	} {
		if strings.Contains(id, bad) {
			return true
		}
	}
	return false
}

// ValidateModel reports whether the model id appears in the ListModels output.
func (a *OpenAIAdapter) ValidateModel(ctx context.Context, model string) (bool, error) {
	ids, err := a.lister.ListModelIDs(ctx)
	if err != nil {
		return false, fmt.Errorf("%s validate: %w", a.name, err)
	}
	return slices.Contains(ids, model), nil
}

// ResolveAlias resolves a "<family>-latest" alias against the live model list;
// any other input is returned unchanged.
func (a *OpenAIAdapter) ResolveAlias(ctx context.Context, alias string) (string, error) {
	if !strings.HasSuffix(alias, latestSuffix) {
		return alias, nil
	}
	ids, err := a.lister.ListModelIDs(ctx)
	if err != nil {
		return alias, fmt.Errorf("%s resolve alias: %w", a.name, err)
	}
	chat := make([]string, 0, len(ids))
	for _, id := range ids {
		if a.chatCapable(id) {
			chat = append(chat, id)
		}
	}
	if resolved, ok := resolveLatest(alias, chat); ok {
		return resolved, nil
	}
	return alias, nil
}

// isChatCapableOpenAI keeps the chat/completions families and drops the
// non-chat ones the ListModels API also returns (embeddings, audio, image,
// moderation, etc.), which would otherwise pollute the registry.
func isChatCapableOpenAI(id string) bool {
	if isNonChatModel(id) {
		return false
	}
	id = strings.ToLower(id)
	return strings.HasPrefix(id, "gpt-") ||
		strings.HasPrefix(id, "chatgpt-") ||
		strings.HasPrefix(id, "o1") ||
		strings.HasPrefix(id, "o3") ||
		strings.HasPrefix(id, "o4")
}
