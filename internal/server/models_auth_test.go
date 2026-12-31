package server

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/sirupsen/logrus"

	"github.com/tributary-ai/llm-router-waf/internal/middleware"
	"github.com/tributary-ai/llm-router-waf/pkg/aiqg/tokens"
)

// SEC-18: GET /v1/models and /v1/models/{model} published the configured model
// inventory to anyone who could reach them. On the strict ingress they now need
// a gateway token; the route table, not just the middleware, is what must hold.
func TestModelsRoutesRequireGatewayTokenOnStrictIngress(t *testing.T) {
	log := logrus.New()
	log.SetOutput(&discardWriter{})
	cfg := middleware.AIQGConfig{
		Strict: true,
		Logger: log,
		Resolver: tokens.NewMapResolver([]tokens.ConfigToken{
			{Token: "tas_qg_live_good", TenantID: "t1", AIQGAccountID: "a1"},
		}),
	}
	s := &Server{logger: log, aiqgAuthOnly: middleware.NewAIQGAuthOnly(cfg)}
	router := s.setupRoutes()

	for _, path := range []string{"/v1/models", "/v1/models/gpt-4o"} {
		for name, hdr := range map[string]map[string]string{
			"no credentials": nil,
			"unknown token":  {"Authorization": "Bearer tas_qg_live_nope"},
			"vendor key":     {"Authorization": "Bearer sk-abc"},
		} {
			req := httptest.NewRequest(http.MethodGet, path, nil)
			for k, v := range hdr {
				req.Header.Set(k, v)
			}
			rec := httptest.NewRecorder()
			router.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Errorf("GET %s (%s): status = %d, want 401", path, name, rec.Code)
			}
		}
	}
}

// A valid token must get past authentication to the real handler. The handler
// itself needs a provider router this test does not build, so reaching it is
// observed as a panic from that nil dependency, not as a 401.
func TestModelsRoutesAcceptGatewayToken(t *testing.T) {
	log := logrus.New()
	log.SetOutput(&discardWriter{})
	s := &Server{logger: log, aiqgAuthOnly: middleware.NewAIQGAuthOnly(middleware.AIQGConfig{
		Strict: true,
		Logger: log,
		Resolver: tokens.NewMapResolver([]tokens.ConfigToken{
			{Token: "tas_qg_live_good", TenantID: "t1", AIQGAccountID: "a1"},
		}),
	})}
	router := s.setupRoutes()

	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Authorization", "Bearer tas_qg_live_good")
	rec := httptest.NewRecorder()

	reachedHandler := false
	func() {
		defer func() {
			if recover() != nil {
				reachedHandler = true
			}
		}()
		router.ServeHTTP(rec, req)
	}()
	if !reachedHandler && rec.Code == http.StatusUnauthorized {
		t.Fatalf("a valid gateway token was rejected: %s", rec.Body.String())
	}
}

// With AIQG disabled the routes stay exactly as they were — open — so a deploy
// without the AIQG block does not start 401-ing the in-cluster model list.
func TestModelsRoutesOpenWhenAIQGDisabled(t *testing.T) {
	log := logrus.New()
	log.SetOutput(&discardWriter{})
	s := &Server{logger: log}
	router := s.setupRoutes()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	rec := httptest.NewRecorder()
	func() {
		defer func() { _ = recover() }()
		router.ServeHTTP(rec, req)
	}()
	if rec.Code == http.StatusUnauthorized {
		t.Fatal("AIQG disabled must not add authentication to /v1/models")
	}
}

type discardWriter struct{}

func (*discardWriter) Write(p []byte) (int, error) { return len(p), nil }
