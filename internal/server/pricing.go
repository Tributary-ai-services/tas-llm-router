package server

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

// GET /v1/pricing — the gateway's merged price list, with a version
// (model-fit.md §4.6, model-selection-lab.md BE-9).
//
// # Why a separate endpoint
//
// /v1/capabilities already carries input_cost_per_1k / output_cost_per_1k per
// model, and /v1/models must keep the exact shape the stock SDKs expect. What
// neither has is a VERSION: a cost delta computed today has to be recomputable
// later and attributable to the prices that produced it, and prices move. So
// this endpoint is the price list only, plus a stable identifier for it.
//
// # Where the prices come from
//
// The rows are the models the gateway serves (each provider's advertised
// catalogue, the same set /v1/capabilities lists). Each row's rate is what the
// gateway's own cost accounting uses — clear.LookupPricing, which reads a
// PROVIDERS_FILE / providers.list entry's declared price first and the
// in-binary table second. That is the merged price list: an Ollama entry that
// declares 0/0 is "free" here, exactly as it is billed.
//
// # Unpriced is not free
//
// A model is "unpriced" when its entry declares no price (ModelInfo.Unpriced)
// or when the accounting has no rate for it. Its rates are JSON null, never 0:
// zero rates are ambiguous (free vs. unknown), and a reader that summed a null
// as 0 would invent a saving. "free" is reserved for a declared 0/0.
//
// # The version
//
// `version` is a content hash of the rows (provider, model, status and every
// rate) and the currency: "pl-" + the first 16 hex characters of SHA-256 over
// a canonical, sorted rendering. It is a pure function of the prices, so two
// replicas with the same config report the same version, a restart does not
// change it, and any rate change — a PROVIDERS_FILE edit, a new model, or an
// in-binary table update — does. generated_at and table_version are NOT
// hashed: the first changes every request and the second can stay the same
// while a config entry's price moves, which is exactly the case a version
// exists to catch.
//
// Unwrapped like /v1/capabilities: provider metadata, no TAS-* auth. Not on
// the public gateway's Exact-path allowlist; the dashboard reads it in-cluster.

// priceListVersionPrefix marks a content-hash price version, so it can never
// be mistaken for clear.PricingVersion's date stamp.
const priceListVersionPrefix = "pl-"

// PriceStatus is a row's price state.
type PriceStatus string

const (
	PricePriced   PriceStatus = "priced"
	PriceFree     PriceStatus = "free"     // declared 0/0, e.g. a self-hosted model
	PriceUnpriced PriceStatus = "unpriced" // no declared price: rates are null
)

// ModelPrice is one model's row. Rates are USD per 1,000 tokens; nil (JSON
// null) means the gateway has no price for it, which is never the same as 0.
type ModelPrice struct {
	Provider string      `json:"provider"`
	Model    string      `json:"model"`
	Status   PriceStatus `json:"status"`
	Input    *float64    `json:"input_per_1k"`
	Output   *float64    `json:"output_per_1k"`
	// Cache rates are published only for the first-party Anthropic provider,
	// whose cache multipliers (pkg/clear, sourced from Anthropic's pricing
	// page) are what they are derived from. Omitted elsewhere: a multiplier
	// copied onto another vendor would be a guess.
	CacheRead    *float64 `json:"cache_read_per_1k,omitempty"`
	CacheWrite   *float64 `json:"cache_write_per_1k,omitempty"`
	CacheWrite1h *float64 `json:"cache_write_1h_per_1k,omitempty"`
}

// PriceList is the GET /v1/pricing body.
type PriceList struct {
	Object   string `json:"object"` // "price_list"
	Version  string `json:"version"`
	Currency string `json:"currency"`
	Unit     string `json:"unit"` // "per_1k_tokens"
	// TableVersion is the in-binary rate table's own stamp
	// (clear.PricingVersion). Informational: Version is the identifier.
	TableVersion string       `json:"table_version"`
	GeneratedAt  time.Time    `json:"generated_at"`
	Models       []ModelPrice `json:"models"`
}

// cachePricedProvider names the provider whose cache rates are published.
const cachePricedProvider = "anthropic"

// buildPriceList renders the price list from the served catalogue. lookup is
// clear.LookupPricing in production; a parameter so tests can pin rates.
func buildPriceList(caps map[string]types.ProviderCapabilities, lookup func(vendor, model string) (float64, float64, bool), now time.Time) PriceList {
	type key struct{ p, m string }
	seen := map[key]bool{}
	rows := []ModelPrice{}
	for name, pc := range caps {
		provider := pc.ProviderName
		if provider == "" {
			provider = name
		}
		for _, m := range pc.SupportedModels {
			if m.Name == "" || seen[key{provider, m.Name}] {
				continue
			}
			seen[key{provider, m.Name}] = true
			rows = append(rows, priceRow(provider, m, lookup))
		}
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Provider != rows[j].Provider {
			return rows[i].Provider < rows[j].Provider
		}
		return rows[i].Model < rows[j].Model
	})
	pl := PriceList{
		Object:       "price_list",
		Currency:     "USD",
		Unit:         "per_1k_tokens",
		TableVersion: clear.PricingVersion,
		GeneratedAt:  now.UTC(),
		Models:       rows,
	}
	pl.Version = priceListVersion(pl.Currency, rows)
	return pl
}

func priceRow(provider string, m types.ModelInfo, lookup func(vendor, model string) (float64, float64, bool)) ModelPrice {
	row := ModelPrice{Provider: provider, Model: m.Name, Status: PriceUnpriced}
	if m.Unpriced {
		return row
	}
	in, out, ok := lookup(provider, m.Name)
	if !ok {
		// The catalogue lists it but the accounting cannot price it: the
		// gateway would bill it as unpriced, so it is unpriced here too.
		return row
	}
	row.Input, row.Output = ptrF(in), ptrF(out)
	if in == 0 && out == 0 {
		row.Status = PriceFree
	} else {
		row.Status = PricePriced
	}
	if provider == cachePricedProvider && row.Status == PricePriced {
		row.CacheRead = ptrF(in * clear.CacheReadMultiplierFor(provider, m.Name))
		row.CacheWrite = ptrF(in * clear.CacheWriteMultiplier)
		row.CacheWrite1h = ptrF(in * clear.CacheWrite1hMultiplier)
	}
	return row
}

// priceListVersion hashes a canonical rendering of the rows. Rows must already
// be sorted; the rendering is one tab-separated line per row, with a null rate
// written as "-" so it can never collide with a 0.
func priceListVersion(currency string, rows []ModelPrice) string {
	var b strings.Builder
	b.WriteString("currency\t")
	b.WriteString(currency)
	b.WriteByte('\n')
	for _, r := range rows {
		for _, f := range []string{
			r.Provider, r.Model, string(r.Status),
			fmtRate(r.Input), fmtRate(r.Output),
			fmtRate(r.CacheRead), fmtRate(r.CacheWrite), fmtRate(r.CacheWrite1h),
		} {
			b.WriteString(f)
			b.WriteByte('\t')
		}
		b.WriteByte('\n')
	}
	sum := sha256.Sum256([]byte(b.String()))
	return priceListVersionPrefix + hex.EncodeToString(sum[:])[:16]
}

func fmtRate(v *float64) string {
	if v == nil {
		return "-"
	}
	return strconv.FormatFloat(*v, 'g', -1, 64)
}

func ptrF(v float64) *float64 { return &v }

// handlePricing serves GET /v1/pricing.
func (s *Server) handlePricing(w http.ResponseWriter, r *http.Request) {
	pl := buildPriceList(s.router.GetCapabilities(), clear.LookupPricing, time.Now())
	w.Header().Set("Content-Type", "application/json")
	// The version doubles as a strong validator: it is a hash of the body
	// minus generated_at.
	w.Header().Set("ETag", `"`+pl.Version+`"`)
	_ = json.NewEncoder(w).Encode(pl)
}
