package edge

import (
	"sync"
	"time"
)

// testClock is a deterministic clock used by tests that exercise TTL or
// availability-window logic. The package-level timeNow variable (declared in
// client.go) is swapped in via overrideTimeNow so production code paths can be
// tested without time.Sleep.
type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func newTestClock(start time.Time) *testClock {
	return &testClock{now: start}
}

// Now returns the current fake time.
func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

// Advance moves the fake clock forward by d.
func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

// overrideTimeNow installs fn as the package-level clock used by isFresh,
// IsAvailable, etc. Returns a restore function the caller must defer to put
// the original time.Now back in place.
func overrideTimeNow(fn func() time.Time) func() {
	prev := timeNow
	timeNow = fn
	return func() { timeNow = prev }
}
