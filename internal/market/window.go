package market

import (
	"errors"
	"fmt"
	"time"
)

// FixedWindow is an explicit, closed-open UTC interval [Start, EndExclusive).
//
// It exists because the general collector derives its start from "now minus
// days" and may advance past it from a stored watermark (review finding
// NMD-02). A bounded run must instead operate on one interval that the Owner
// chose, where nothing — no record, no derived bar, no gap, no checkpoint —
// may fall outside the interval.
type FixedWindow struct {
	Start        time.Time
	EndExclusive time.Time
}

var (
	// ErrWindowNotUTC is returned when a bound is not expressed in UTC.
	ErrWindowNotUTC = errors.New("market: window bounds must be UTC")
	// ErrWindowEmpty is returned when the interval is empty or inverted.
	ErrWindowEmpty = errors.New("market: window end must be after its start")
	// ErrWindowNotAligned is returned when a bound is not aligned to the
	// coarsest timeframe the run will aggregate.
	ErrWindowNotAligned = errors.New("market: window bounds are not aligned to the coarsest timeframe")
	// ErrWindowNotComplete is returned when the interval has not fully
	// elapsed, so some of its bars cannot be final yet.
	ErrWindowNotComplete = errors.New("market: window has not completely elapsed")
	// ErrWindowTooLong is returned when the interval exceeds the limit the
	// caller allows (one complete UTC day for the approved small backfill).
	ErrWindowTooLong = errors.New("market: window is longer than the configured maximum")
	// ErrOutsideWindow is returned when a record, bar, gap or checkpoint would
	// fall outside the approved window.
	ErrOutsideWindow = errors.New("market: value falls outside the approved window")
)

// MaxSmallBackfillWindow is the longest interval the approved small backfill
// may cover: exactly one complete UTC day. Code accepts a longer window so it
// can be validated and planned, but execution of a longer one is not
// authorized by any permit this build can produce.
const MaxSmallBackfillWindow = 24 * time.Hour

// ParseFixedWindow parses two RFC3339 instants into a window.
func ParseFixedWindow(from, toExclusive string) (FixedWindow, error) {
	start, err := time.Parse(time.RFC3339, from)
	if err != nil {
		return FixedWindow{}, fmt.Errorf("%w: cannot parse start: %v", ErrWindowNotUTC, err)
	}
	end, err := time.Parse(time.RFC3339, toExclusive)
	if err != nil {
		return FixedWindow{}, fmt.Errorf("%w: cannot parse end: %v", ErrWindowNotUTC, err)
	}
	return FixedWindow{Start: start.UTC(), EndExclusive: end.UTC()}, nil
}

// WindowLimits bounds what a window may be.
type WindowLimits struct {
	// Coarsest is the largest timeframe the run aggregates. Both bounds must
	// be aligned to it, so no derived bar can be produced from a partially
	// covered window.
	Coarsest Timeframe
	// Max is the longest interval allowed. Zero means "no explicit maximum",
	// which is only acceptable for validation, never for execution.
	Max time.Duration
	// Now is the reference instant for completeness, and FinalityMargin is
	// subtracted from it, exactly as the collector's finality cutoff does.
	Now            time.Time
	FinalityMargin time.Duration
}

// Validate checks the window against the limits. It never adjusts a bound:
// a caller that supplies a misaligned or incomplete window is told, not
// silently corrected.
func (w FixedWindow) Validate(lim WindowLimits) error {
	if w.Start.Location() != time.UTC || w.EndExclusive.Location() != time.UTC {
		return ErrWindowNotUTC
	}
	if !w.EndExclusive.After(w.Start) {
		return fmt.Errorf("%w: start=%s end=%s", ErrWindowEmpty,
			w.Start.Format(time.RFC3339), w.EndExclusive.Format(time.RFC3339))
	}
	tf := lim.Coarsest
	if tf.Duration <= 0 {
		tf = TF1m
	}
	if !IsAlignedUTC(w.Start, tf) || !IsAlignedUTC(w.EndExclusive, tf) {
		return fmt.Errorf("%w: tf=%s start=%s end=%s", ErrWindowNotAligned, tf.Code,
			w.Start.Format(time.RFC3339), w.EndExclusive.Format(time.RFC3339))
	}
	if lim.Max > 0 && w.Duration() > lim.Max {
		return fmt.Errorf("%w: %s > %s", ErrWindowTooLong, w.Duration(), lim.Max)
	}
	if !lim.Now.IsZero() {
		cutoff := lim.Now.UTC().Add(-lim.FinalityMargin)
		if w.EndExclusive.After(cutoff) {
			return fmt.Errorf("%w: end=%s is after the finality cutoff %s", ErrWindowNotComplete,
				w.EndExclusive.Format(time.RFC3339), cutoff.Format(time.RFC3339))
		}
	}
	return nil
}

// Duration is the length of the interval.
func (w FixedWindow) Duration() time.Duration { return w.EndExclusive.Sub(w.Start) }

// IsCompleteUTCDay reports whether the window is exactly one midnight-to-
// midnight UTC day.
func (w FixedWindow) IsCompleteUTCDay() bool {
	if w.Duration() != 24*time.Hour {
		return false
	}
	y, m, d := w.Start.UTC().Date()
	midnight := time.Date(y, m, d, 0, 0, 0, 0, time.UTC)
	return w.Start.UTC().Equal(midnight)
}

// String renders the window for reports.
func (w FixedWindow) String() string {
	return fmt.Sprintf("[%s, %s)", w.Start.UTC().Format(time.RFC3339), w.EndExclusive.UTC().Format(time.RFC3339))
}

// ContainsOpen reports whether a bar open time lies inside the window.
func (w FixedWindow) ContainsOpen(open time.Time) bool {
	t := open.UTC()
	return !t.Before(w.Start) && t.Before(w.EndExclusive)
}

// ContainsInstant reports whether an event instant lies inside the window.
func (w FixedWindow) ContainsInstant(at time.Time) bool { return w.ContainsOpen(at) }

// ContainsBar reports whether a whole bar lies inside the window: the open is
// inside and the exclusive close does not run past the end.
func (w FixedWindow) ContainsBar(open, closeExclusive time.Time) bool {
	return w.ContainsOpen(open) && !closeExclusive.UTC().After(w.EndExclusive)
}

// RequireBar returns ErrOutsideWindow when a bar escapes the window.
func (w FixedWindow) RequireBar(label string, open, closeExclusive time.Time) error {
	if !w.ContainsBar(open, closeExclusive) {
		return fmt.Errorf("%w: %s %s..%s not inside %s", ErrOutsideWindow, label,
			open.UTC().Format(time.RFC3339), closeExclusive.UTC().Format(time.RFC3339), w)
	}
	return nil
}

// RequireInstant returns ErrOutsideWindow when an event escapes the window.
func (w FixedWindow) RequireInstant(label string, at time.Time) error {
	if !w.ContainsInstant(at) {
		return fmt.Errorf("%w: %s %s not inside %s", ErrOutsideWindow, label,
			at.UTC().Format(time.RFC3339), w)
	}
	return nil
}

// RequireCheckpoint returns ErrOutsideWindow when a watermark would escape the
// window. The exclusive end itself is allowed, because a completed window's
// checkpoint sits exactly at its end.
func (w FixedWindow) RequireCheckpoint(at time.Time) error {
	t := at.UTC()
	if t.Before(w.Start) || t.After(w.EndExclusive) {
		return fmt.Errorf("%w: checkpoint %s not inside %s", ErrOutsideWindow,
			t.Format(time.RFC3339), w)
	}
	return nil
}

// ExpectedBars is the number of whole bars of tf inside the window.
func (w FixedWindow) ExpectedBars(tf Timeframe) int {
	if tf.Duration <= 0 {
		return 0
	}
	return int(w.Duration() / tf.Duration)
}

// Subdivide splits the window into consecutive chunks of at most n bars of tf,
// so a fetch loop cannot run past the window end.
func (w FixedWindow) Subdivide(tf Timeframe, barsPerChunk int) []FixedWindow {
	if tf.Duration <= 0 || barsPerChunk <= 0 {
		return nil
	}
	step := time.Duration(barsPerChunk) * tf.Duration
	var out []FixedWindow
	for t := w.Start; t.Before(w.EndExclusive); t = t.Add(step) {
		end := t.Add(step)
		if end.After(w.EndExclusive) {
			end = w.EndExclusive
		}
		out = append(out, FixedWindow{Start: t, EndExclusive: end})
	}
	return out
}
