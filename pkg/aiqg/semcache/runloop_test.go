package semcache

import "testing"

// runLoop starts l and makes the test wait for it to exit before the test is
// over. `go loop.Run(t.Context())` alone leaked the goroutine past the test:
// t.Context() is cancelled when the test ends, but a sample already being
// processed still reads the package-level timeNow, which the next test
// (TestMemoryStore_TTLAndPurge) overwrites — a data race under -race that
// failed the package intermittently. t.Context() is cancelled just before
// Cleanup functions run, so waiting here always terminates.
func runLoop(t *testing.T, l *Loop) {
	t.Helper()
	done := make(chan struct{})
	go func() {
		defer close(done)
		l.Run(t.Context())
	}()
	t.Cleanup(func() { <-done })
}
