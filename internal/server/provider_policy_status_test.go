package server

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/tributary-ai/llm-router-waf/internal/routing"
)

// A provider-policy refusal is a decision, not an outage: 403, never 503.
func TestRoutingFailureStatus_ProviderNotAllowed(t *testing.T) {
	err := fmt.Errorf("route: %w", routing.NotAllowed("dashscope is hosted in jurisdiction CN"))
	if got := routingFailureStatus(err); got != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", got)
	}
}
