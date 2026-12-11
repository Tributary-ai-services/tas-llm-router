package breaker

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// Breaker visibility: Record must report the opening and the closing, exactly
// once each, in both stores — the event pipeline writes one record per report.

func TestMemoryStoreReportsTripAndRestore(t *testing.T) {
	m := NewMemoryStore()
	now := time.Unix(1_800_000_000, 0)
	m.SetClock(func() time.Time { return now })
	b := New(m, Config{ConsecutiveErrors: 3, EjectFor: 30 * time.Second})
	ctx := context.Background()

	for i := 0; i < 2; i++ {
		if tr := b.Record(ctx, "openai", ServerError); tr.Changed() {
			t.Fatalf("error %d reported a transition before the threshold: %+v", i+1, tr)
		}
	}
	tr := b.Record(ctx, "openai", ServerError)
	if !tr.Changed() || tr.From != Closed || tr.To != Open || tr.Target != "openai" {
		t.Fatalf("third error: got %+v, want closed→open", tr)
	}
	if tr.Reason == "" || !tr.EjectedUntil.Equal(now.Add(30*time.Second)) {
		t.Fatalf("trip must carry its reason and ejection end: %+v", tr)
	}
	// An error arriving while already open is not a second trip.
	if tr := b.Record(ctx, "openai", ServerError); tr.Changed() {
		t.Fatalf("error while open reported %+v", tr)
	}

	now = now.Add(31 * time.Second)
	if ok, st := b.Admit(ctx, "openai"); !ok || st != HalfOpen {
		t.Fatalf("after ejection: admit=%v state=%v, want the half-open probe", ok, st)
	}
	tr = b.Record(ctx, "openai", Success)
	if tr.From != HalfOpen || tr.To != Closed {
		t.Fatalf("probe success: got %+v, want half_open→closed", tr)
	}
}

func TestMemoryStoreReportsReEjection(t *testing.T) {
	m := NewMemoryStore()
	now := time.Unix(1_800_000_000, 0)
	m.SetClock(func() time.Time { return now })
	b := New(m, Config{ConsecutiveErrors: 1, EjectFor: time.Second})
	ctx := context.Background()
	b.Record(ctx, "anthropic/claude", ServerError)
	now = now.Add(2 * time.Second)
	b.Admit(ctx, "anthropic/claude")
	if tr := b.Record(ctx, "anthropic/claude", ServerError); tr.From != HalfOpen || tr.To != Open {
		t.Fatalf("probe failure: got %+v, want half_open→open", tr)
	}
}

func redisBreaker(t *testing.T, cfg Config) (*Breaker, *RedisStore, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	rdb := redis.NewClient(&redis.Options{Addr: mr.Addr()})
	t.Cleanup(func() { _ = rdb.Close() })
	s := NewRedisStore(rdb)
	return New(s, cfg), s, mr
}

func TestRedisStoreReportsTripAndRestore(t *testing.T) {
	b, _, mr := redisBreaker(t, Config{ConsecutiveErrors: 2, EjectFor: 30 * time.Second})
	ctx := context.Background()

	if tr := b.Record(ctx, "openai/gpt-4o", ServerError); tr.Changed() {
		t.Fatalf("first error reported %+v", tr)
	}
	tr := b.Record(ctx, "openai/gpt-4o", ServerError)
	if tr.From != Closed || tr.To != Open || tr.Reason == "" || tr.EjectedUntil.IsZero() {
		t.Fatalf("second error: got %+v, want closed→open with reason and end", tr)
	}
	if ok, _ := b.Admit(ctx, "openai/gpt-4o"); ok {
		t.Fatal("tripped target admitted")
	}

	mr.FastForward(31 * time.Second) // :open's TTL is the ejection
	if ok, st := b.Admit(ctx, "openai/gpt-4o"); !ok || st != HalfOpen {
		t.Fatalf("after ejection: admit=%v state=%v, want the probe", ok, st)
	}
	tr = b.Record(ctx, "openai/gpt-4o", Success)
	if tr.From != HalfOpen || tr.To != Closed {
		t.Fatalf("probe success: got %+v, want half_open→closed", tr)
	}
	// A second request finishing in the same half-open window — admitted
	// before the trip — must not report the restore again.
	if tr := b.Record(ctx, "openai/gpt-4o", Success); tr.Changed() {
		t.Fatalf("second success after restore reported %+v", tr)
	}
}

// Of several replicas tripping the same target, one reports it; an error run
// arriving while already open neither re-trips nor extends the ejection.
func TestRedisStoreTripIsReportedOnce(t *testing.T) {
	b, _, mr := redisBreaker(t, Config{ConsecutiveErrors: 1, EjectFor: 30 * time.Second})
	ctx := context.Background()
	if tr := b.Record(ctx, "openai", ServerError); tr.To != Open {
		t.Fatalf("trip not reported: %+v", tr)
	}
	ttl := mr.TTL("aiqg:brk:openai:open")
	mr.FastForward(10 * time.Second)
	if tr := b.Record(ctx, "openai", ServerError); tr.Changed() {
		t.Fatalf("error while open reported a second trip: %+v", tr)
	}
	if got := mr.TTL("aiqg:brk:openai:open"); got >= ttl {
		t.Fatalf("error while open extended the ejection: ttl %v → %v", ttl, got)
	}
}

func TestRedisStoreReportsReEjection(t *testing.T) {
	b, _, mr := redisBreaker(t, Config{ConsecutiveErrors: 1, EjectFor: 5 * time.Second})
	ctx := context.Background()
	b.Record(ctx, "openai", ServerError)
	mr.FastForward(6 * time.Second)
	b.Admit(ctx, "openai")
	if tr := b.Record(ctx, "openai", ServerError); tr.From != HalfOpen || tr.To != Open {
		t.Fatalf("probe failure: got %+v, want half_open→open", tr)
	}
}
