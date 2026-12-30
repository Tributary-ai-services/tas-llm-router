package tokenvault

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestDatabunker_RealServer runs the vault client against a real Databunker.
//
// Skipped unless TOKENVAULT_TEST_DATABUNKER_URL and
// TOKENVAULT_TEST_DATABUNKER_TOKEN (the root token) are set. First run
// 2026-12-30 against Databunker 0.8.45 built from source on PostgreSQL 16,
// with the config in aether-shared k8s-shared-infrastructure/databunker.yaml.
func TestDatabunker_RealServer(t *testing.T) {
	base, token := os.Getenv("TOKENVAULT_TEST_DATABUNKER_URL"), os.Getenv("TOKENVAULT_TEST_DATABUNKER_TOKEN")
	if base == "" || token == "" {
		t.Skip("TOKENVAULT_TEST_DATABUNKER_URL / _TOKEN not set")
	}
	ctx := context.Background()
	v, err := NewDatabunker(base, token, 5*time.Second)
	require.NoError(t, err)

	// A token id nothing else has used, so the test can be re-run.
	tenant := "it-tenant"
	id := ID([]byte(time.Now().Format(time.RFC3339Nano)+"-integration-key"), tenant, "alice@example.com")
	value := "alice+\"quoted\"@example.com"

	_, found, err := v.Get(ctx, tenant, id)
	require.NoError(t, err)
	assert.False(t, found, "a token that was never stored is not found, and that is not an error")

	require.NoError(t, v.Put(ctx, tenant, id, "email", value))
	got, found, err := v.Get(ctx, tenant, id)
	require.NoError(t, err)
	require.True(t, found)
	assert.Equal(t, value, got)

	// The same token id under another tenant is a different record.
	_, found, err = v.Get(ctx, "it-other-tenant", id)
	require.NoError(t, err)
	assert.False(t, found)

	// A second process storing the same token: no error, value unchanged.
	v2, _ := NewDatabunker(base, token, 5*time.Second)
	require.NoError(t, v2.Put(ctx, tenant, id, "email", "something else"))
	got, _, _ = v.Get(ctx, tenant, id)
	assert.Equal(t, value, got, "an existing token keeps its first value")

	// A wrong root token is an error on read and on write, never "not found"
	// followed by a silent success.
	bad, _ := NewDatabunker(base, "00000000-0000-0000-0000-000000000000", 5*time.Second)
	_, _, err = bad.Get(ctx, tenant, id)
	require.Error(t, err)
	err = bad.Put(ctx, tenant, ID([]byte("another-integration-key-000"), tenant, "x"), "email", "bob@example.com")
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "bob@example.com")
}
