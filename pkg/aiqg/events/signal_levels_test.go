package events

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/instrumentation"
)

// Plan #24 2a: the level a cell-aware gate read rides on the response event.
func TestBuild_CarriesSignalLevels(t *testing.T) {
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	view := RoutingView{Vendor: "openai", Model: "gpt-4o-mini", SignalLevels: []SignalLevel{{
		Model: "gpt-4o-mini", Level: "cell", CellKey: "target_locale=fr-CA|content_type=course_text", Samples: 40, Efficacy: 97.5,
	}}}
	_, resp := Build(r, AIQGHeadersView{}, view, TokenView{}, instrumentation.Snapshot{}, BuildOptions{HTTPStatus: 200})
	raw, _ := json.Marshal(resp.Data)
	want := `"signal_levels":[{"model":"gpt-4o-mini","level":"cell","cell_key":"target_locale=fr-CA|content_type=course_text","samples":40,"efficacy":97.5}]`
	if !strings.Contains(string(raw), want) {
		t.Fatalf("payload missing %s\n%s", want, raw)
	}
	_, resp = Build(r, AIQGHeadersView{}, RoutingView{Vendor: "openai"}, TokenView{}, instrumentation.Snapshot{}, BuildOptions{HTTPStatus: 200})
	raw, _ = json.Marshal(resp.Data)
	if strings.Contains(string(raw), "signal_levels") {
		t.Fatal("signal_levels must be absent when no cell-aware gate ran")
	}
}
