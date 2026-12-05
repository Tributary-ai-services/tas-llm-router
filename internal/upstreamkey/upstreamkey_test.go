package upstreamkey

import (
	"context"
	"testing"
)

func TestKeyIsBoundToItsProvider(t *testing.T) {
	ctx := With(context.Background(), "openai", "sk-o")
	if got := For(ctx, "openai"); got != "sk-o" {
		t.Fatalf("For(openai) = %q", got)
	}
	if got := For(ctx, "mistral"); got != "" {
		t.Fatalf("a key resolved for openai must never be returned for mistral, got %q", got)
	}
	if Vendor(ctx) != "openai" || From(ctx) != "sk-o" {
		t.Fatalf("Vendor/From = %q/%q", Vendor(ctx), From(ctx))
	}
}

func TestWithRefusesAnUnboundOrEmptyKey(t *testing.T) {
	base := context.Background()
	if ctx := With(base, "", "sk"); ctx != base {
		t.Fatal("an unbound key must not be stored")
	}
	if ctx := With(base, "openai", ""); ctx != base {
		t.Fatal("an empty key is a no-op")
	}
}

func TestWithoutDropsTheKey(t *testing.T) {
	ctx := Without(With(context.Background(), "openai", "sk-o"))
	if For(ctx, "openai") != "" || Vendor(ctx) != "" || From(ctx) != "" {
		t.Fatal("Without must leave no key behind")
	}
	base := context.Background()
	if Without(base) != base {
		t.Fatal("Without on a keyless context is a no-op")
	}
}
