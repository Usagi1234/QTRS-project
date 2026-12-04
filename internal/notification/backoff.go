package notification

import (
	"math"
	"math/rand"
	"time"
)

const (
	DefaultRequestTimeout = 10 * time.Second
	DefaultMaxAttempts    = 5
	DefaultBackoffStart   = 30 * time.Second
	DefaultBackoffCap     = time.Hour
)

// NextBackoff returns jittered exponential backoff for attempt (1-based), capped at max.
func NextBackoff(attempt int, start, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	if start <= 0 {
		start = DefaultBackoffStart
	}
	if max <= 0 {
		max = DefaultBackoffCap
	}
	exp := float64(start) * math.Pow(2, float64(attempt-1))
	if exp > float64(max) {
		exp = float64(max)
	}
	base := time.Duration(exp)
	// Full jitter in [50%, 100%] of base.
	jitter := 0.5 + rand.Float64()*0.5
	out := time.Duration(float64(base) * jitter)
	if out < start/2 {
		out = start / 2
	}
	if out > max {
		out = max
	}
	return out
}
