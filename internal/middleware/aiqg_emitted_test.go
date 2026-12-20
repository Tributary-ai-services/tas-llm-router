package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/linkage"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

// The hook must report the flow the response EVENT carries, for every tier of
// the precedence: header, traceparent, and the linked tier that is only known
// in the deferred path.
func TestAIQG_OnEventEmitted_ReportsEffectiveFlow(t *testing.T) {
	resolver := tokens.NewMapResolver([]tokens.ConfigToken{
		{Token: "tas_qg_live_abc", TenantID: "t1", AIQGAccountID: "a1"},
	})
	em := &events.MemoryEmitter{}
	mw := NewAIQG(AIQGConfig{Logger: silentLogger(), Resolver: resolver, Emitter: em,
		Linkage: linkage.NewMemoryStore()})

	serve := func(hdr map[string]string, stamp func(ctx context.Context)) (EmittedEvent, bool, string) {
		var got EmittedEvent
		var registered, fired bool
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if stamp != nil {
				stamp(r.Context())
			}
			registered = OnEventEmitted(r.Context(), func(ev EmittedEvent) { got, fired = ev, true })
			// Not fired yet: the event is built after the handler returns.
			assert.False(t, fired, "hook fired before the handler returned")
			w.WriteHeader(http.StatusOK)
		})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("TAS-Auth", "tas_qg_live_abc")
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mw(h).ServeHTTP(rec, req)
		require.True(t, registered, "hook set must be on the request context under the middleware")
		require.True(t, fired, "deferred emit must fire the hook")
		return got, fired, rec.Header().Get("TAS-Response-Event-Id")
	}
	lastFlow := func() string {
		resps := em.Responses()
		ac := resps[len(resps)-1].Data.AgentContext
		if ac == nil {
			return ""
		}
		return ac.FlowID
	}

	t.Run("header", func(t *testing.T) {
		ev, _, id := serve(map[string]string{"TAS-Flow-Id": "flow-hdr"}, nil)
		assert.Equal(t, "flow-hdr", ev.FlowID)
		assert.Equal(t, lastFlow(), ev.FlowID)
		assert.Equal(t, id, ev.ResponseEventID)
	})
	t.Run("traceparent", func(t *testing.T) {
		ev, _, _ := serve(map[string]string{"traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}, nil)
		assert.Equal(t, "4bf92f3577b34da6a3ce929d0e0e4736", ev.FlowID)
		assert.Equal(t, lastFlow(), ev.FlowID)
	})
	t.Run("linked", func(t *testing.T) {
		// Turn 1 serves a tool call with no flow header, so it anchors a flow
		// on its own event id; turn 2 echoes it and links into that flow.
		_, _, rootID := serve(nil, func(ctx context.Context) { StampServedToolCalls(ctx, []string{"toolu_Z"}) })
		ev, _, _ := serve(nil, func(ctx context.Context) { StampEchoedToolCalls(ctx, []string{"toolu_Z"}) })
		assert.Equal(t, rootID, ev.FlowID, "linked request carries the root's flow")
		assert.Equal(t, lastFlow(), ev.FlowID)
	})
	t.Run("none", func(t *testing.T) {
		ev, _, _ := serve(nil, nil)
		assert.Equal(t, "", ev.FlowID)
		assert.Equal(t, lastFlow(), ev.FlowID)
	})
}

func TestOnEventEmitted_OutsideMiddlewareReportsFalse(t *testing.T) {
	called := false
	assert.False(t, OnEventEmitted(context.Background(), func(EmittedEvent) { called = true }))
	assert.False(t, called)
}

func TestOnEventEmitted_RegisteredAfterFireRunsImmediately(t *testing.T) {
	ctx, fire := WithEmittedHooksForTest(context.Background())
	fire(EmittedEvent{FlowID: "f1"})
	fire(EmittedEvent{FlowID: "f2"}) // second fire is ignored
	var got string
	assert.True(t, OnEventEmitted(ctx, func(ev EmittedEvent) { got = ev.FlowID }))
	assert.Equal(t, "f1", got)
}
