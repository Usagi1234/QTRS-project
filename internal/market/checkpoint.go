package market

import (
	"errors"
	"fmt"
	"time"
)

// StreamKind names one ingest stream for watermark purposes.
type StreamKind string

const (
	StreamTradeCandles StreamKind = "trade_candles"
	StreamMarkCandles  StreamKind = "mark_candles"
	StreamFunding      StreamKind = "funding_events"
	StreamOpenInterest StreamKind = "open_interest"
)

// Watermark is the resumable position of one stream.
//
// LastCompleteCloseExclusive is the exclusive close of the last window proven
// complete. A restart resumes from exactly this instant, so no bar is skipped
// and no bar is double-counted. The watermark advances only together with the
// batch that justified it (see Checkpoint.Advance and the storage transaction).
type Watermark struct {
	Series                     SeriesIdentity
	Stream                     StreamKind
	LastCompleteCloseExclusive time.Time
	LastBatchID                string
	UpdatedAt                  time.Time
}

var (
	// ErrOutOfOrder is returned when a batch would move a watermark backwards.
	ErrOutOfOrder = errors.New("market: batch is out of order for this watermark")
	// ErrNotContiguous is returned when a batch does not start at the watermark.
	ErrNotContiguous = errors.New("market: batch does not continue from the watermark")
	// ErrEmptyBatch is returned when a batch carries no usable rows.
	ErrEmptyBatch = errors.New("market: batch is empty")
	// ErrBackoffExhausted is returned when the bounded retry budget is spent.
	ErrBackoffExhausted = errors.New("market: retry budget exhausted")
)

// Batch is a set of finalized candles that advance one watermark atomically.
type Batch struct {
	ID               string
	Series           SeriesIdentity
	Stream           StreamKind
	FromOpen         time.Time
	ToCloseExclusive time.Time
	RowCount         int
	// Replay marks a deliberate bounded re-read of an interval that is
	// already covered by the watermark. A replay batch writes its rows
	// idempotently (so the expected result is all duplicates) and records its
	// own audit row, but it does NOT touch the watermark: it may not advance
	// it and it may not move it backwards.
	Replay bool
	// Reserve is the budget reservation this batch writes under. When set,
	// the store re-checks the batch's ACTUAL effect against the ceilings
	// inside the transaction, before committing, and settles the reservation
	// with the real numbers (review finding BR-02). A nil value means no
	// ledger is attached, which only happens outside bounded execution.
	Reserve *Reservation
	// ResolveGapOpens are window opens this batch repairs. Resolution happens
	// in the SAME transaction as the data that proves the repair, scoped to
	// this batch's stream, series kind and timeframe (review finding BR-07).
	ResolveGapOpens []time.Time
	// OpenInterestPeriod is the venue period for an open-interest batch. Gap
	// rows for that stream carry it as their timeframe, so resolution must
	// match on it rather than on the anchor series timeframe.
	OpenInterestPeriod string
}

// Checkpoint validates and advances a watermark.
type Checkpoint struct {
	Current Watermark
	// AllowGapAdvance permits resuming past a recorded, explained gap. It is
	// false by default so that a silent skip cannot happen.
	AllowGapAdvance bool
}

// Advance validates the batch against the current watermark and returns the
// new watermark. It never mutates state on error, so a failed batch leaves the
// resumable position untouched.
func (cp Checkpoint) Advance(b Batch) (Watermark, error) {
	if b.RowCount <= 0 {
		return cp.Current, ErrEmptyBatch
	}
	if b.Series.Key() != cp.Current.Series.Key() || b.Stream != cp.Current.Stream {
		return cp.Current, fmt.Errorf("%w: batch belongs to a different series or stream", ErrOutOfOrder)
	}
	if !cp.Current.LastCompleteCloseExclusive.IsZero() {
		if !b.ToCloseExclusive.After(cp.Current.LastCompleteCloseExclusive) {
			return cp.Current, fmt.Errorf("%w: batch ends at %s, watermark already at %s", ErrOutOfOrder,
				b.ToCloseExclusive.UTC().Format(time.RFC3339), cp.Current.LastCompleteCloseExclusive.UTC().Format(time.RFC3339))
		}
		if b.FromOpen.After(cp.Current.LastCompleteCloseExclusive) && !cp.AllowGapAdvance {
			return cp.Current, fmt.Errorf("%w: batch starts at %s, watermark at %s", ErrNotContiguous,
				b.FromOpen.UTC().Format(time.RFC3339), cp.Current.LastCompleteCloseExclusive.UTC().Format(time.RFC3339))
		}
	}
	next := cp.Current
	next.LastCompleteCloseExclusive = b.ToCloseExclusive.UTC()
	next.LastBatchID = b.ID
	next.UpdatedAt = time.Now().UTC()
	return next, nil
}

// ResumeFrom returns the open time a restart should request next.
func (w Watermark) ResumeFrom(backfillStart time.Time) time.Time {
	if w.LastCompleteCloseExclusive.IsZero() {
		return backfillStart.UTC()
	}
	return w.LastCompleteCloseExclusive.UTC()
}

// BackoffPolicy bounds reconnect and retry behaviour. It never bypasses a
// venue limit: an auto-ban (418) and a firewall block (403) are terminal.
type BackoffPolicy struct {
	Base       time.Duration
	Max        time.Duration
	MaxAttempt int
}

// DefaultBackoff is the policy used by the collector.
func DefaultBackoff() BackoffPolicy {
	return BackoffPolicy{Base: time.Second, Max: 30 * time.Second, MaxAttempt: 5}
}

// Next returns the wait before the given attempt (0-based), honouring an
// explicit server hint when present.
func (p BackoffPolicy) Next(attempt int, serverHint time.Duration) (time.Duration, error) {
	if attempt >= p.MaxAttempt {
		return 0, ErrBackoffExhausted
	}
	d := p.Base << uint(attempt)
	if serverHint > 0 {
		d = serverHint
	}
	if d > p.Max {
		d = p.Max
	}
	return d, nil
}

// Terminal reports whether an error must stop the affected path outright
// rather than being retried.
func Terminal(err error) bool {
	return errors.Is(err, ErrIPBanned) || errors.Is(err, ErrWAFBlocked) ||
		errors.Is(err, ErrPathNotAllowed) || errors.Is(err, ErrHostNotAllowed) ||
		errors.Is(err, ErrRedirectRefused) || errors.Is(err, ErrCredentialOnPublicPath)
}

// DetectGaps returns the missing 1m windows between from (inclusive) and
// toExclusive, given the open times actually present.
func DetectGaps(present []time.Time, from, toExclusive time.Time, tf Timeframe) []time.Time {
	have := map[int64]bool{}
	for _, t := range present {
		have[t.UTC().UnixMilli()] = true
	}
	missing := []time.Time{}
	for t := AlignUTC(from, tf); t.Before(toExclusive); t = t.Add(tf.Duration) {
		if !have[t.UnixMilli()] {
			missing = append(missing, t)
		}
	}
	return missing
}
