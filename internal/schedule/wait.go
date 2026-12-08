// Package schedule implements the deterministic local occurrence scheduler.
//
// Design authority: QTRS-P3-GO-SCHEDULER-DESIGN-001 R2 (packet
// dd4f01ab9c07811d0aa80df80c2f5d2f7efc1032b28874a96685d29f6c340fe1) with Reviewer
// conditions C-1..C-4 (review aa2d308678c43055eae6e0d13f3a1d5e77cb46c029e7e757ed3d0a7bfb37061b).
//
// Invariants enforced here:
//   - no model/LLM is involved in timekeeping, waiting, status or correlation;
//   - loop.go never calls time.Sleep, time.NewTimer or time.Ticker directly: every
//     wait goes through Waiter, so tests control waiting and never consume real time;
//   - waits are bounded (MaxWaitStep) and the deadline is re-derived from the fixed
//     anchor after each step, which is what makes sleep/wake handling correct.
package schedule

import (
	"context"
	"time"
)

// MaxWaitStep bounds a single wait. A long wall-clock timer must never be armed to
// reach the next grid point: a timer armed before a macOS sleep does not reliably
// account for the sleep interval, so the loop waits in short steps and re-reads the
// clock against a stored absolute deadline.
const MaxWaitStep = 60 * time.Second

// Waiter is the wait seam. The production implementation uses a real timer; tests
// inject a fake driven by a fake clock.
type Waiter interface {
	// Wait blocks for at most d, returning ctx.Err() if the context ends first.
	Wait(ctx context.Context, d time.Duration) error
}

// RealWaiter waits on the wall clock. It is the only production timer in this package
// and deliberately lives outside loop.go.
type RealWaiter struct{}

// Wait implements Waiter.
func (RealWaiter) Wait(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		default:
			return nil
		}
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// clampWait reduces d to MaxWaitStep and never returns a negative duration.
func clampWait(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	if d > MaxWaitStep {
		return MaxWaitStep
	}
	return d
}
