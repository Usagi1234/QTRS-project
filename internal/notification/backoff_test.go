package notification

import (
	"fmt"
	"testing"
	"time"
)

// NextBackoff is jittered, so every assertion is a per-call bound against a
// LITERAL window. The windows below are written out as constants on purpose:
// re-deriving `start * 2^(attempt-1)` inside the test would mirror the
// implementation and could not catch a fault in that formula. No cross-sample
// extremes are compared, so nothing here depends on how the draws happen to
// fall. No DB, no network, no sleeping.

const backoffDraws = 200

// TestNextBackoffLiteralWindows pins the production function to a hand-written
// schedule: doubling from 30s, saturating at the 1h cap, with jitter in the
// upper half of each window. Growth and saturation are both covered here,
// because attempt n+1's window starts exactly where attempt n's ends.
func TestNextBackoffLiteralWindows(t *testing.T) {
	start := 30 * time.Second
	max := time.Hour

	cases := []struct {
		attempt int
		lo, hi  time.Duration
	}{
		{1, 15 * time.Second, 30 * time.Second},
		{2, 30 * time.Second, 60 * time.Second},
		{3, 60 * time.Second, 120 * time.Second},
		{4, 2 * time.Minute, 4 * time.Minute},
		{5, 4 * time.Minute, 8 * time.Minute},
		{6, 8 * time.Minute, 16 * time.Minute},
		{7, 16 * time.Minute, 32 * time.Minute},
		// 2^7 * 30s = 64m > 1h, so the base saturates at the cap from attempt 8 on.
		{8, 30 * time.Minute, 60 * time.Minute},
		{9, 30 * time.Minute, 60 * time.Minute},
		{40, 30 * time.Minute, 60 * time.Minute},
	}

	for _, tc := range cases {
		t.Run(fmt.Sprintf("attempt%d", tc.attempt), func(t *testing.T) {
			for i := 0; i < backoffDraws; i++ {
				got := NextBackoff(tc.attempt, start, max)
				if got < tc.lo || got > tc.hi {
					t.Fatalf("NextBackoff(%d) = %v, want within [%v, %v]", tc.attempt, got, tc.lo, tc.hi)
				}
			}
		})
	}

	// Growth is a consequence of the literal table: consecutive windows touch but
	// never overlap below, so no draw for attempt n+1 can fall under attempt n's
	// floor. Assert that relation on the literals, then confirm the two calls
	// really are bounded by it.
	// Only the pre-saturation pairs are compared: once the base hits the cap the
	// windows legitimately coincide instead of touching.
	for i := 0; i+1 < len(cases) && cases[i+1].hi == 2*cases[i].hi; i++ {
		if cases[i+1].lo < cases[i].hi {
			t.Fatalf("declared windows overlap at attempt %d", cases[i].attempt)
		}
		lower := NextBackoff(cases[i].attempt, start, max)
		upper := NextBackoff(cases[i+1].attempt, start, max)
		if lower > cases[i].hi || upper < cases[i+1].lo {
			t.Fatalf("attempt %d/%d escaped their windows: %v / %v", cases[i].attempt, cases[i+1].attempt, lower, upper)
		}
	}
}

// TestNextBackoffSaturatesAtLowCap uses a second, independent cap so saturation
// is not an artefact of the 1h schedule above. 2^3 * 30s = 4m exceeds the 2m
// cap, so attempt 4 and attempt 40 share one literal window.
func TestNextBackoffSaturatesAtLowCap(t *testing.T) {
	start := 30 * time.Second
	max := 2 * time.Minute
	for _, attempt := range []int{4, 10, 40} {
		for i := 0; i < backoffDraws; i++ {
			got := NextBackoff(attempt, start, max)
			if got < time.Minute || got > 2*time.Minute {
				t.Fatalf("NextBackoff(%d) = %v, want within [1m, 2m]", attempt, got)
			}
		}
	}
}

// TestNextBackoffClampsNonPositiveAttempt pins attempt <= 0 to attempt 1's window.
func TestNextBackoffClampsNonPositiveAttempt(t *testing.T) {
	start := 30 * time.Second
	max := time.Hour
	for _, attempt := range []int{0, -1, -5} {
		for i := 0; i < backoffDraws; i++ {
			got := NextBackoff(attempt, start, max)
			if got < 15*time.Second || got > 30*time.Second {
				t.Fatalf("NextBackoff(%d) = %v, want within [15s, 30s] (attempt 1's window)", attempt, got)
			}
		}
	}
}

// TestNextBackoffFallsBackToDefaults drives the non-positive start/max paths.
func TestNextBackoffFallsBackToDefaults(t *testing.T) {
	if DefaultBackoffStart != 30*time.Second || DefaultBackoffCap != time.Hour {
		t.Fatalf("defaults changed: start=%v cap=%v; update the literal windows below",
			DefaultBackoffStart, DefaultBackoffCap)
	}
	for i := 0; i < backoffDraws; i++ {
		got := NextBackoff(1, 0, 0)
		if got < 15*time.Second || got > 30*time.Second {
			t.Fatalf("NextBackoff(1,0,0) = %v, want within [15s, 30s]", got)
		}
		if neg := NextBackoff(2, -time.Second, -time.Second); neg < 30*time.Second || neg > 60*time.Second {
			t.Fatalf("NextBackoff(2,-1s,-1s) = %v, want within [30s, 60s]", neg)
		}
	}
}
