package server

import (
	"context"
	"net/http/httptest"
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/content"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

type recPublisher struct{ got []content.Message }

func (r *recPublisher) Publish(m content.Message) bool { r.got = append(r.got, m); return true }
func (r *recPublisher) Close() error                   { return nil }

func locCtx(labels map[string]string) context.Context {
	ctx := tokens.WithToken(context.Background(), &tokens.Token{TenantID: "t1", SourceApp: "ev-demo"})
	ctx = middleware.WithRouting(ctx, middleware.NewRouting())
	middleware.StampVendor(ctx, "anthropic")
	middleware.StampModel(ctx, "claude-haiku-4-5")
	middleware.StampFinishReason(ctx, "stop")
	return middleware.WithRequestLabels(ctx, labels)
}

func locReq() *types.ChatRequest {
	return &types.ChatRequest{Messages: []types.Message{
		{Role: "system", Content: "You are a translator."},
		{Role: "user", Content: "Translate into fr-CA:\n\nCharge port"},
		{Role: "assistant", Content: "Port de recharge"},
		{Role: "user", Content: "Translate into fr-CA:\n\nRange"},
	}}
}

func locResp(text string) *types.ChatResponse {
	return &types.ChatResponse{Choices: []types.Choice{{Message: types.Message{Role: "assistant", Content: text}}}}
}

func newTestPublisher() (*contentPublisher, *recPublisher) {
	rp := &recPublisher{}
	return &contentPublisher{pub: rp, selector: content.Selector{UseCasePrefixes: []string{"loc."}}}, rp
}

func TestContentPublishesSelectedExchange(t *testing.T) {
	cp, rp := newTestPublisher()
	w := httptest.NewRecorder()
	w.Header().Set("TAS-Response-Event-Id", "resp-1")
	labels := map[string]string{"use_case": "loc.training.course-text", "target_locale": "fr-CA"}

	cp.maybePublish(locCtx(labels), w, locReq(), locResp("Autonomie"))

	if len(rp.got) != 1 {
		t.Fatalf("published %d messages, want 1", len(rp.got))
	}
	m := rp.got[0]
	if m.ResponseEventID != "resp-1" || m.TenantID != "t1" || m.SourceApp != "ev-demo" {
		t.Fatalf("identity wrong: %+v", m)
	}
	if m.LastUser != "Translate into fr-CA:\n\nRange" {
		t.Fatalf("last_user = %q, want the LAST user message", m.LastUser)
	}
	if m.System != "You are a translator." || m.Output != "Autonomie" {
		t.Fatalf("text wrong: system=%q output=%q", m.System, m.Output)
	}
	if m.Vendor != "anthropic" || m.Model != "claude-haiku-4-5" || m.FinishReason != "stop" {
		t.Fatalf("routing fields wrong: %+v", m)
	}
	if m.Labels["target_locale"] != "fr-CA" || m.Streamed {
		t.Fatalf("labels/streamed wrong: %+v", m)
	}
}

func TestContentSkips(t *testing.T) {
	loc := map[string]string{"use_case": "loc.product.ui-strings"}
	cases := []struct {
		name string
		ctx  context.Context
		id   string
		resp *types.ChatResponse
	}{
		{"not selected", locCtx(map[string]string{"use_case": "sdlc.review"}), "r", locResp("x")},
		{"no labels", locCtx(nil), "r", locResp("x")},
		{"no event id", locCtx(loc), "", locResp("x")},
		{"not attributed", middleware.WithRequestLabels(context.Background(), loc), "r", locResp("x")},
		{"empty output", locCtx(loc), "r", locResp("  ")},
		{"nil response", locCtx(loc), "r", nil},
	}
	for _, c := range cases {
		cp, rp := newTestPublisher()
		w := httptest.NewRecorder()
		if c.id != "" {
			w.Header().Set("TAS-Response-Event-Id", c.id)
		}
		cp.maybePublish(c.ctx, w, locReq(), c.resp)
		if len(rp.got) != 0 {
			t.Errorf("%s: published %d, want 0", c.name, len(rp.got))
		}
	}
}

func TestContentStream(t *testing.T) {
	loc := map[string]string{"use_case": "loc.training.video-subtitles"}
	w := httptest.NewRecorder()
	w.Header().Set("TAS-Response-Event-Id", "resp-s")

	cp, rp := newTestPublisher()
	buf := newStreamBuffer(0)
	buf.b.WriteString("Sous-titre")
	cp.maybePublishStream(locCtx(loc), w, locReq(), buf)
	if len(rp.got) != 1 || !rp.got[0].Streamed || rp.got[0].Output != "Sous-titre" {
		t.Fatalf("stream publish = %+v", rp.got)
	}

	cp, rp = newTestPublisher()
	dead := newStreamBuffer(0)
	dead.b.WriteString("Sous-")
	dead.markIncomplete()
	cp.maybePublishStream(locCtx(loc), w, locReq(), dead)
	if len(rp.got) != 0 {
		t.Fatal("a stream that died mid-flight was published")
	}
}

func TestContentNilSafe(t *testing.T) {
	var cp *contentPublisher
	cp.maybePublish(context.Background(), httptest.NewRecorder(), locReq(), locResp("x"))
	cp.maybePublishStream(context.Background(), httptest.NewRecorder(), locReq(), nil)
	cp.close()
}

func TestContentConfigActive(t *testing.T) {
	if (AIQGContentConfig{Topic: "t"}).active() {
		t.Error("a topic with no use-case prefix must be off")
	}
	if (AIQGContentConfig{UseCasePrefixes: []string{"loc."}}).active() {
		t.Error("prefixes with no topic must be off")
	}
	if !(AIQGContentConfig{Topic: "t", UseCasePrefixes: []string{"loc."}}).active() {
		t.Error("topic + prefix should be on")
	}
}

// Plan #24 1e: the message carries the response event's effective flow id,
// which is only known once the middleware has built the event — so under the
// middleware the publish waits for it.
func TestContentPublishCarriesEffectiveFlowID(t *testing.T) {
	cp, rp := newTestPublisher()
	w := httptest.NewRecorder()
	w.Header().Set("TAS-Response-Event-Id", "resp-flow")
	labels := map[string]string{"use_case": "loc.training.course-text"}
	ctx, fire := middleware.WithEmittedHooksForTest(locCtx(labels))

	cp.maybePublish(ctx, w, locReq(), locResp("Autonomie"))
	if len(rp.got) != 0 {
		t.Fatalf("published before the event was built: %d", len(rp.got))
	}
	fire(middleware.EmittedEvent{ResponseEventID: "resp-flow", FlowID: "flow-42"})

	if len(rp.got) != 1 {
		t.Fatalf("published %d messages, want 1", len(rp.got))
	}
	if rp.got[0].FlowID != "flow-42" {
		t.Errorf("flow_id = %q, want flow-42", rp.got[0].FlowID)
	}
}

// Outside the middleware there is no event to agree with: publish now, no flow.
func TestContentPublishWithoutMiddlewareHasNoFlowID(t *testing.T) {
	cp, rp := newTestPublisher()
	w := httptest.NewRecorder()
	w.Header().Set("TAS-Response-Event-Id", "resp-2")
	cp.maybePublish(locCtx(map[string]string{"use_case": "loc.x"}), w, locReq(), locResp("Autonomie"))
	if len(rp.got) != 1 || rp.got[0].FlowID != "" {
		t.Fatalf("got %+v, want one message with no flow_id", rp.got)
	}
}
