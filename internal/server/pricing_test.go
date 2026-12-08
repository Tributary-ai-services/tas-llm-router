package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/providers"
	"github.com/tributary-ai/llm-router-waf/internal/routing"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/clear"
)

func pricingCaps() map[string]types.ProviderCapabilities {
	return map[string]types.ProviderCapabilities{
		"anthropic": {ProviderName: "anthropic", SupportedModels: []types.ModelInfo{
			{Name: "claude-haiku-4-5"}, {Name: "claude-opus-5-5"},
		}},
		"openai": {ProviderName: "openai", SupportedModels: []types.ModelInfo{
			{Name: "gpt-4o-mini"}, {Name: "not-in-the-table"},
		}},
		"ollama": {ProviderName: "ollama", ProviderKind: "openai", SupportedModels: []types.ModelInfo{
			{Name: "qwen2.5:0.5b"}, {Name: "mystery", Unpriced: true},
		}},
	}
}

func pricingLookup(rates map[string][2]float64) func(string, string) (float64, float64, bool) {
	return func(v, m string) (float64, float64, bool) {
		r, ok := rates[v+":"+m]
		return r[0], r[1], ok
	}
}

var baseRates = map[string][2]float64{
	"anthropic:claude-haiku-4-5": {0.001, 0.005},
	"anthropic:claude-opus-5-5":  {0.004, 0.02},
	"openai:gpt-4o-mini":         {0.00015, 0.0006},
	"ollama:qwen2.5:0.5b":        {0, 0},
	// "ollama:mystery" is priced here on purpose: the entry's own Unpriced
	// flag must win over any rate the table happens to hold.
	"ollama:mystery": {1, 1},
}

func rowOf(t *testing.T, pl PriceList, provider, model string) ModelPrice {
	t.Helper()
	for _, r := range pl.Models {
		if r.Provider == provider && r.Model == model {
			return r
		}
	}
	t.Fatalf("no row for %s/%s", provider, model)
	return ModelPrice{}
}

func TestPriceList_StatusesAndRates(t *testing.T) {
	pl := buildPriceList(pricingCaps(), pricingLookup(baseRates), time.Unix(0, 0))

	if pl.Object != "price_list" || pl.Currency != "USD" || pl.Unit != "per_1k_tokens" || pl.TableVersion != clear.PricingVersion {
		t.Fatalf("envelope = %+v", pl)
	}
	if len(pl.Models) != 6 {
		t.Fatalf("rows = %d, want 6", len(pl.Models))
	}
	// Sorted provider then model.
	for i := 1; i < len(pl.Models); i++ {
		a, b := pl.Models[i-1], pl.Models[i]
		if a.Provider > b.Provider || (a.Provider == b.Provider && a.Model >= b.Model) {
			t.Fatalf("rows not sorted at %d: %s/%s then %s/%s", i, a.Provider, a.Model, b.Provider, b.Model)
		}
	}

	free := rowOf(t, pl, "ollama", "qwen2.5:0.5b")
	if free.Status != PriceFree || free.Input == nil || *free.Input != 0 || free.Output == nil || *free.Output != 0 {
		t.Errorf("declared 0/0 must be free with 0 rates: %+v", free)
	}
	for _, m := range [][2]string{{"ollama", "mystery"}, {"openai", "not-in-the-table"}} {
		r := rowOf(t, pl, m[0], m[1])
		if r.Status != PriceUnpriced || r.Input != nil || r.Output != nil {
			t.Errorf("%s/%s must be unpriced with null rates, got %+v", m[0], m[1], r)
		}
	}
	p := rowOf(t, pl, "openai", "gpt-4o-mini")
	if p.Status != PricePriced || *p.Input != 0.00015 || *p.Output != 0.0006 {
		t.Errorf("priced row = %+v", p)
	}
	if p.CacheRead != nil || p.CacheWrite != nil {
		t.Errorf("cache rates must be omitted off the first-party anthropic provider: %+v", p)
	}
	opus := rowOf(t, pl, "anthropic", "claude-opus-5-5")
	if opus.CacheRead == nil || *opus.CacheRead != 0.004*0.05 {
		t.Errorf("opus cache read must use its 0.05x multiplier: %+v", opus.CacheRead)
	}
	if opus.CacheWrite == nil || *opus.CacheWrite != 0.004*clear.CacheWriteMultiplier ||
		opus.CacheWrite1h == nil || *opus.CacheWrite1h != 0.004*clear.CacheWrite1hMultiplier {
		t.Errorf("opus cache write rates = %v / %v", opus.CacheWrite, opus.CacheWrite1h)
	}
}

// Unpriced must reach the wire as null, never as 0.
func TestPriceList_UnpricedIsNullOnTheWire(t *testing.T) {
	pl := buildPriceList(pricingCaps(), pricingLookup(baseRates), time.Unix(0, 0))
	b, _ := json.Marshal(rowOf(t, pl, "ollama", "mystery"))
	got := string(b)
	if !strings.Contains(got, `"input_per_1k":null`) || !strings.Contains(got, `"output_per_1k":null`) {
		t.Fatalf("unpriced row = %s", got)
	}
}

func TestPriceListVersion_StableAndContentAddressed(t *testing.T) {
	a := buildPriceList(pricingCaps(), pricingLookup(baseRates), time.Unix(0, 0))
	b := buildPriceList(pricingCaps(), pricingLookup(baseRates), time.Unix(1e9, 0))
	if a.Version != b.Version {
		t.Fatalf("version depends on generated_at: %s vs %s", a.Version, b.Version)
	}
	if !strings.HasPrefix(a.Version, "pl-") || len(a.Version) != len("pl-")+16 {
		t.Fatalf("version shape = %q", a.Version)
	}

	changed := map[string][2]float64{}
	for k, v := range baseRates {
		changed[k] = v
	}
	changed["openai:gpt-4o-mini"] = [2]float64{0.00015, 0.0007}
	if c := buildPriceList(pricingCaps(), pricingLookup(changed), time.Unix(0, 0)); c.Version == a.Version {
		t.Fatal("a rate change must change the version")
	}

	// A free model becoming unpriced (0 -> null) must change it: the hash
	// renders null as "-" so it cannot collide with 0.
	delete(changed, "ollama:qwen2.5:0.5b")
	changed["openai:gpt-4o-mini"] = baseRates["openai:gpt-4o-mini"]
	if c := buildPriceList(pricingCaps(), pricingLookup(changed), time.Unix(0, 0)); c.Version == a.Version {
		t.Fatal("free -> unpriced must change the version")
	}

	// A new model must change it.
	caps := pricingCaps()
	o := caps["openai"]
	o.SupportedModels = append(o.SupportedModels, types.ModelInfo{Name: "gpt-4o"})
	caps["openai"] = o
	if c := buildPriceList(caps, pricingLookup(baseRates), time.Unix(0, 0)); c.Version == a.Version {
		t.Fatal("a new model must change the version")
	}
}

// End to end through the route: a configured provider's declared price
// (RegisterPricing, as PROVIDERS_FILE entries are registered) is what the
// endpoint serves, and the ETag is the version.
func TestHandlePricing_ServesMergedTable(t *testing.T) {
	clear.ResetConfigPricing()
	t.Cleanup(clear.ResetConfigPricing)
	clear.RegisterPricing("ollama", "qwen2.5:0.5b", 0, 0)

	lg := logrus.New()
	lg.SetLevel(logrus.PanicLevel)
	r := routing.NewRouter(lg)
	r.RegisterProvider("ollama", &capsOnlyProvider{caps: providers.ConfiguredCapabilities(
		"ollama", "Ollama", providers.KindOpenAI,
		[]types.ModelInfo{{Name: "qwen2.5:0.5b"}, {Name: "unpriced-one", Unpriced: true}},
		providers.Features{})})
	s := &Server{logger: lg, router: r}

	w := httptest.NewRecorder()
	s.handlePricing(w, httptest.NewRequest(http.MethodGet, "/v1/pricing", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d", w.Code)
	}
	var pl PriceList
	if err := json.Unmarshal(w.Body.Bytes(), &pl); err != nil {
		t.Fatal(err)
	}
	if w.Header().Get("ETag") != `"`+pl.Version+`"` {
		t.Errorf("ETag %q, version %q", w.Header().Get("ETag"), pl.Version)
	}
	if got := rowOf(t, pl, "ollama", "qwen2.5:0.5b"); got.Status != PriceFree {
		t.Errorf("ollama qwen = %+v, want free", got)
	}
	if got := rowOf(t, pl, "ollama", "unpriced-one"); got.Status != PriceUnpriced || got.Input != nil {
		t.Errorf("unpriced-one = %+v", got)
	}
}

// capsOnlyProvider is the slice of LLMProvider the pricing route reads.
type capsOnlyProvider struct {
	providers.LLMProvider
	caps types.ProviderCapabilities
}

func (p *capsOnlyProvider) GetCapabilities() types.ProviderCapabilities { return p.caps }
func (p *capsOnlyProvider) GetProviderName() string                     { return p.caps.ProviderName }
