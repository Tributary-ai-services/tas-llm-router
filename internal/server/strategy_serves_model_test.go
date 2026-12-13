package server

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/types"
)

// Normal (unpinned) routing sends a model only to a provider that serves it,
// and a model nobody serves is a 404 with the stated reason — streaming and
// buffered alike. newRRRig: primary serves small, backup serves big, third
// declares no list.
func TestUnpinnedRouting_OnlyServingProviders(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := map[bool]string{false: "buffered", true: "stream"}[stream]
		t.Run(name, func(t *testing.T) {
			rig := escapeRig(t) // primary(small) + backup(big), no catch-all
			rig.backup.frames = []*types.ChatChunk{textFrame("from backup"), stopFrame()}
			rt := middleware.NewRouting()
			ctx := middleware.WithRouting(middleware.WithResolvedTenantForTest(context.Background(), "tenant-1"), rt)
			sf := ""
			if stream {
				sf = `"stream":true,`
			}
			rec := serve(t, rig.s, ctx, `{"model":"big",`+sf+`"messages":[{"role":"user","content":"hi"}]}`)
			if rec.Code != http.StatusOK || rig.primary.n() != 0 || len(rig.backup.models_) != 1 {
				t.Fatalf("status %d primary=%d backup=%v body %s", rec.Code, rig.primary.n(), rig.backup.models_, rec.Body.String())
			}

			rec = serve(t, rig.s, ctx, `{"model":"nobody-serves-this",`+sf+`"messages":[{"role":"user","content":"hi"}]}`)
			if rec.Code != http.StatusNotFound {
				t.Fatalf("unserved model: status %d body %s", rec.Code, rec.Body.String())
			}
			var body struct {
				Error struct{ Message string } `json:"error"`
			}
			_ = json.Unmarshal(rec.Body.Bytes(), &body)
			if body.Error.Message != "Routing failed: model nobody-serves-this is not served by any configured provider" {
				t.Fatalf("message = %q", body.Error.Message)
			}
			if rig.primary.n() != 0 || len(rig.backup.models_) != 1 {
				t.Fatal("an unserved model must reach no provider")
			}
		})
	}
}

// The only provider serving the model is ejected: the specific strategy's
// existing 503 naming it — never a move to a provider that does not serve it.
func TestUnpinnedRouting_ServingProviderEjected_Is503(t *testing.T) {
	rig := escapeRig(t)
	tripPrimary(t, rig)
	ctx := middleware.WithResolvedTenantForTest(context.Background(), "tenant-1")
	rec := serve(t, rig.s, ctx, `{"model":"small","messages":[{"role":"user","content":"hi"}]}`)
	if rec.Code != http.StatusServiceUnavailable || !anyReason([]string{rec.Body.String()}, "provider primary is not healthy") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	if len(rig.backup.models_) != 0 {
		t.Fatalf("backup does not serve small but was sent %v", rig.backup.models_)
	}
}
