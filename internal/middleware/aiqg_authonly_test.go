package middleware

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

func authOnlyResolver() tokens.Resolver {
	return tokens.NewMapResolver([]tokens.ConfigToken{
		{Token: "tas_qg_live_good", TenantID: "t1", AIQGAccountID: "a1"},
	})
}

// SEC-18: the model list must demand a gateway token on the strict ingress and
// must not run the completion pipeline for the callers that have one.
func TestAIQGAuthOnly(t *testing.T) {
	cases := []struct {
		name       string
		strict     bool
		resolver   tokens.Resolver
		header     map[string]string
		wantCode   int
		wantCalled bool
	}{
		{"strict, no credentials", true, authOnlyResolver(), nil, http.StatusUnauthorized, false},
		{"strict, TAS-Auth valid", true, authOnlyResolver(), map[string]string{"TAS-Auth": "tas_qg_live_good"}, http.StatusOK, true},
		{"strict, SDK Bearer slot valid", true, authOnlyResolver(), map[string]string{"Authorization": "Bearer tas_qg_live_good"}, http.StatusOK, true},
		{"strict, x-api-key slot valid", true, authOnlyResolver(), map[string]string{"X-Api-Key": "tas_qg_live_good"}, http.StatusOK, true},
		{"strict, unknown token", true, authOnlyResolver(), map[string]string{"TAS-Auth": "tas_qg_live_nope"}, http.StatusUnauthorized, false},
		{"strict, vendor key is not our token", true, authOnlyResolver(), map[string]string{"Authorization": "Bearer sk-abc"}, http.StatusUnauthorized, false},
		{"strict, no resolver fails closed", true, nil, map[string]string{"TAS-Auth": "tas_qg_live_good"}, http.StatusUnauthorized, false},
		{"internal, no credentials passes through", false, authOnlyResolver(), nil, http.StatusOK, true},
		{"internal, unknown token still rejected", false, authOnlyResolver(), map[string]string{"TAS-Auth": "tas_qg_live_nope"}, http.StatusUnauthorized, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			next := &echoHandler{}
			mw := NewAIQGAuthOnly(AIQGConfig{Strict: tc.strict, Logger: silentLogger(), Resolver: tc.resolver})
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			for k, v := range tc.header {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			mw(next).ServeHTTP(rec, req)

			if tc.wantCalled != next.called {
				t.Fatalf("downstream called = %v, want %v (status %d)", next.called, tc.wantCalled, rec.Code)
			}
			if !tc.wantCalled && rec.Code != tc.wantCode {
				t.Fatalf("status = %d, want %d", rec.Code, tc.wantCode)
			}
			if tc.wantCalled && next.requestSeen != nil && next.requestSeen.Header.Get("TAS-Auth") != req.Header.Get("TAS-Auth") {
				t.Fatal("auth-only must not rewrite request headers")
			}
		})
	}
}

// The point of not reusing NewAIQG: no AIQG state is attached to the request.
func TestAIQGAuthOnly_AttachesNoPipelineState(t *testing.T) {
	next := &echoHandler{}
	mw := NewAIQG(AIQGConfig{Strict: true, Logger: silentLogger(), Resolver: authOnlyResolver()})
	lite := NewAIQGAuthOnly(AIQGConfig{Strict: true, Logger: silentLogger(), Resolver: authOnlyResolver()})

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("TAS-Auth", "tas_qg_live_good")
	mw(next).ServeHTTP(httptest.NewRecorder(), req)
	if !next.headersOK {
		t.Fatal("control: the full middleware should attach AIQG headers to the context")
	}

	next2 := &echoHandler{}
	req2 := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req2.Header.Set("TAS-Auth", "tas_qg_live_good")
	lite(next2).ServeHTTP(httptest.NewRecorder(), req2)
	if !next2.called {
		t.Fatal("authenticated request must reach the handler")
	}
	if next2.headersOK {
		t.Fatal("auth-only must not attach AIQG pipeline state to the context")
	}
}
