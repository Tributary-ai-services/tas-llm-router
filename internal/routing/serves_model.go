package routing

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strings"

	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// Which providers SERVE a model — the one predicate every selection path uses.
//
// The source of truth is each provider's capability card: SupportedModels,
// which is the `models:` list configured for the provider (config.yaml for the
// first-party providers, providers.list / PROVIDERS_FILE for configured ones).
// GET /v1/models is rendered from the same cards, so "the gateway lists it" and
// "the router will send it there" cannot disagree. When the model registry is
// enabled (registry.enabled, default off) aliases are resolved to a canonical
// name BEFORE selection (Route → resolveViaRegistry), so this predicate sees
// the resolved name.
//
// A model matches an entry when it equals the entry's Name or ProviderModelID,
// or when it is a DATED SNAPSHOT of either: the listed id followed by
// -YYYYMMDD or -YYYY-MM-DD (claude-haiku-4-5-20251001, gpt-4o-mini-2024-07-18).
// Vendors accept their own dated ids, and the snapshot of a listed model is
// served by the vendor that lists it; requiring every dated id to be listed
// separately would refuse requests the vendor answers. Nothing else is
// inferred: an undated id is never matched to a dated listing, `-latest` is not
// an alias, and matching is case-sensitive, as vendor model ids are.
//
// A provider with an EMPTY model list is "cannot tell" and counts as serving
// everything — the posture providerServesModel has always had for pins (#151),
// kept so a provider configured without a list is not silently cut off.

var datedSnapshot = regexp.MustCompile(`^-(\d{8}|\d{4}-\d{2}-\d{2})$`)

// modelMatches reports whether model names the listed entry or a dated
// snapshot of it.
func modelMatches(m types.ModelInfo, model string) bool {
	if model == "" {
		return false
	}
	for _, id := range []string{m.Name, m.ProviderModelID} {
		if id == "" {
			continue
		}
		if id == model {
			return true
		}
		if strings.HasPrefix(model, id) && datedSnapshot.MatchString(model[len(id):]) {
			return true
		}
	}
	return false
}

// listsModel reports whether a provider's card names model (exactly or as a
// dated snapshot). Unlike providerServesModel, an empty list does NOT count:
// this is "does this provider claim the model", used to pick a specific
// provider for it.
func listsModel(models []types.ModelInfo, model string) bool {
	for _, m := range models {
		if modelMatches(m, model) {
			return true
		}
	}
	return false
}

// ModelNotServedError is returned when no provider can be sent the request's
// model. Its status follows the gateway's existing semantics:
//
//   - 404 when NO configured provider serves the model at all — the same answer
//     GET /v1/models/{model} gives, and what the OpenAI and Anthropic APIs
//     return for an unknown model. It is the caller's request that cannot be
//     served anywhere, and retrying will not help.
//   - 503 when providers DO serve it but none is usable right now (unhealthy,
//     circuit open, or excluded for this request) — the same status every other
//     "no healthy provider" routing failure has always returned. A retry may
//     succeed.
type ModelNotServedError struct {
	Model string
	// Unavailable lists providers that serve the model but could not be used.
	Unavailable []string
}

func (e *ModelNotServedError) Error() string {
	if len(e.Unavailable) == 0 {
		return fmt.Sprintf("model %s is not served by any configured provider", e.Model)
	}
	return fmt.Sprintf("model %s is served only by %s, which %s not available for this request (unhealthy, circuit open or not permitted)",
		e.Model, strings.Join(e.Unavailable, ", "), map[bool]string{true: "is", false: "are"}[len(e.Unavailable) == 1])
}

// HTTPStatus is the status the gateway answers with.
func (e *ModelNotServedError) HTTPStatus() int {
	if len(e.Unavailable) == 0 {
		return http.StatusNotFound
	}
	return http.StatusServiceUnavailable
}

// splitByModel partitions candidate provider names into those that serve
// model and those that do not, each sorted for stable reasons and ordering.
func (r *Router) splitByModel(candidates []string, model string) (serving, excluded []string) {
	for _, name := range candidates {
		if p, ok := r.providers[name]; ok && providerServesModel(p, model) {
			serving = append(serving, name)
		} else {
			excluded = append(excluded, name)
		}
	}
	sort.Strings(serving)
	sort.Strings(excluded)
	return serving, excluded
}

// servingCandidates is the candidate set a strategy may choose from: healthy
// providers that serve the request's model. When none qualifies it returns a
// ModelNotServedError saying whether the model is served nowhere (404) or only
// by providers unavailable right now (503).
func (r *Router) servingCandidates(ctx context.Context, req *types.ChatRequest) (serving, excluded []string, err error) {
	serving, excluded = r.splitByModel(r.getHealthyProviders(ctx), req.Model)
	if len(serving) > 0 {
		return serving, excluded, nil
	}
	return nil, excluded, r.notServedError(ctx, req.Model)
}

// notServedError names the providers that serve model but were unusable.
func (r *Router) notServedError(ctx context.Context, model string) error {
	all := make([]string, 0, len(r.providers))
	for name := range r.providers {
		all = append(all, name)
	}
	listed, _ := r.splitByModel(all, model)
	return &ModelNotServedError{Model: model, Unavailable: listed}
}

// excludedReason is the routing_reason line for candidates left out because
// they do not serve the model, or "" when none were.
func excludedReason(model string, excluded []string) string {
	if len(excluded) == 0 {
		return ""
	}
	return "not considered (do not serve " + model + "): " + strings.Join(excluded, ", ")
}
