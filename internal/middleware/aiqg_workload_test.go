package middleware

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/tributary-ai/llm-router-waf/internal/types"
	"github.com/tributary-ai/llm-router-waf/internal/workloadfx"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/events"
)

// The handler captures the request and stamps usage and called tools; the
// deferred emit builds data.workload_features from them.
func TestAIQG_WorkloadFeaturesOnResponseEvent(t *testing.T) {
	em := &events.MemoryEmitter{}
	fx := workloadfx.New(workloadfx.Config{}, silentLogger())
	mw := NewAIQG(AIQGConfig{Logger: silentLogger(), Emitter: em, WorkloadFeatures: fx})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_abc")
	mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		StampWorkloadCapture(r.Context(), fx.Capture(&types.ChatRequest{
			Messages: []types.Message{{Role: "user", Content: "PROMPT-TEXT"}},
			Tools:    []types.Tool{{Function: types.Function{Name: "Bash"}}},
		}))
		StampTokenUsage(r.Context(), 40, 12, 0, 0)
		StampFinishReason(r.Context(), "tool_calls")
		StampCalledToolNames(r.Context(), []string{"Bash"})
		w.WriteHeader(http.StatusOK)
	})).ServeHTTP(httptest.NewRecorder(), req)

	require.Len(t, em.Responses(), 1)
	wf := em.Responses()[0].Data.WorkloadFeatures
	require.NotNil(t, wf)
	assert.Equal(t, 1, wf.MessageCount)
	assert.Equal(t, 1, wf.CalledToolCount)
	assert.Equal(t, []string{"Bash"}, wf.CalledTools)
	assert.Equal(t, 40, wf.InputTokens)

	raw, err := json.Marshal(em.Responses()[0].Data)
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"workload_features":{`)
	assert.False(t, strings.Contains(string(raw), "PROMPT-TEXT"))
}

// Off (nil stamper), or no capture stamped: the field is absent.
func TestAIQG_WorkloadFeaturesAbsentWhenOff(t *testing.T) {
	for name, fx := range map[string]*workloadfx.Stamper{"off": nil, "no capture": workloadfx.New(workloadfx.Config{}, silentLogger())} {
		em := &events.MemoryEmitter{}
		mw := NewAIQG(AIQGConfig{Logger: silentLogger(), Emitter: em, WorkloadFeatures: fx})
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("TAS-Auth", "tas_qg_live_abc")
		mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			StampCalledToolNames(r.Context(), []string{"Bash"})
			w.WriteHeader(http.StatusOK)
		})).ServeHTTP(httptest.NewRecorder(), req)
		require.Len(t, em.Responses(), 1, name)
		assert.Nil(t, em.Responses()[0].Data.WorkloadFeatures, name)
	}
}
