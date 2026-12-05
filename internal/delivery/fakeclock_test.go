package delivery

import (
	"sync"
	"testing"
	"time"
)

// FakeClock is the deterministic clock used by the StageC package tests.
type FakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func NewFakeClock(now time.Time) *FakeClock {
	return &FakeClock{now: now.UTC()}
}

func (c *FakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *FakeClock) Set(now time.Time) {
	c.mu.Lock()
	c.now = now.UTC()
	c.mu.Unlock()
}

func (c *FakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func TestFakeClockDeterministicAndUTC(t *testing.T) {
	local := time.Date(2026, 12, 5, 14, 0, 0, 0, time.FixedZone("ICT", 7*60*60))
	clock := NewFakeClock(local)
	if got := clock.Now(); got.Location() != time.UTC || !got.Equal(local) {
		t.Fatalf("Now=%v", got)
	}
	clock.Advance(15 * time.Minute)
	if got := clock.Now(); !got.Equal(local.Add(15 * time.Minute)) {
		t.Fatalf("advanced Now=%v", got)
	}
	clock.Set(local.Add(-time.Hour))
	if got := clock.Now(); !got.Equal(local.Add(-time.Hour)) {
		t.Fatalf("set Now=%v", got)
	}
}

func TestFuncClockUsesInjectedTime(t *testing.T) {
	want := time.Date(2026, 12, 5, 14, 1, 2, 0, time.FixedZone("ICT", 7*60*60))
	if got := (FuncClock{F: func() time.Time { return want }}).Now(); !got.Equal(want) || got.Location() != time.UTC {
		t.Fatalf("FuncClock.Now=%v", got)
	}
}
