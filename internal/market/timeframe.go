package market

import (
	"errors"
	"fmt"
	"time"
)

// Timeframe is a supported candle interval.
//
// Time convention used everywhere in this package:
//   - open_time is UTC and aligned to a whole multiple of the interval since
//     the Unix epoch.
//   - close is stored EXCLUSIVE: close_time_exclusive = open_time + interval.
//   - Binance reports an INCLUSIVE close at open+interval-1ms. That value is
//     normalized exactly once, at ingest, by NormalizeBinanceClose.
type Timeframe struct {
	Code     string
	Duration time.Duration
}

var (
	TF1m  = Timeframe{Code: "1m", Duration: time.Minute}
	TF5m  = Timeframe{Code: "5m", Duration: 5 * time.Minute}
	TF15m = Timeframe{Code: "15m", Duration: 15 * time.Minute}
	TF1h  = Timeframe{Code: "1h", Duration: time.Hour}
	TF4h  = Timeframe{Code: "4h", Duration: 4 * time.Hour}
)

// SupportedTimeframes is the full set this phase persists or derives.
var SupportedTimeframes = []Timeframe{TF1m, TF5m, TF15m, TF1h, TF4h}

// AggregatedTimeframes are the derived timeframes built from native 1m bars.
var AggregatedTimeframes = []Timeframe{TF5m, TF15m, TF1h, TF4h}

var (
	// ErrUnknownTimeframe is returned for an unsupported interval code.
	ErrUnknownTimeframe = errors.New("market: unsupported timeframe")
	// ErrNotAligned is returned when a timestamp is not on an interval boundary.
	ErrNotAligned = errors.New("market: timestamp is not aligned to the timeframe")
	// ErrCloseMismatch is returned when a venue close time is not open+interval-1ms.
	ErrCloseMismatch = errors.New("market: venue close time does not match open+interval-1ms")
	// ErrNotUTC is returned when a non-UTC location is supplied.
	ErrNotUTC = errors.New("market: timestamps must be UTC")
)

// ParseTimeframe resolves a timeframe code.
func ParseTimeframe(code string) (Timeframe, error) {
	for _, tf := range SupportedTimeframes {
		if tf.Code == code {
			return tf, nil
		}
	}
	return Timeframe{}, fmt.Errorf("%w: %q", ErrUnknownTimeframe, code)
}

// BarsPerDay returns how many bars of this timeframe fit in a 24h UTC day.
func (tf Timeframe) BarsPerDay() int64 {
	return int64(24 * time.Hour / tf.Duration)
}

// AlignUTC floors t to the timeframe boundary in UTC.
func AlignUTC(t time.Time, tf Timeframe) time.Time {
	u := t.UTC()
	return time.UnixMilli(u.UnixMilli() - u.UnixMilli()%tf.Duration.Milliseconds()).UTC()
}

// IsAlignedUTC reports whether t is exactly on a timeframe boundary in UTC.
func IsAlignedUTC(t time.Time, tf Timeframe) bool {
	return t.UTC().UnixMilli()%tf.Duration.Milliseconds() == 0
}

// CloseExclusive returns the exclusive close for an aligned open time.
func CloseExclusive(open time.Time, tf Timeframe) (time.Time, error) {
	if !IsAlignedUTC(open, tf) {
		return time.Time{}, fmt.Errorf("%w: open=%s tf=%s", ErrNotAligned, open.UTC().Format(time.RFC3339Nano), tf.Code)
	}
	return open.UTC().Add(tf.Duration), nil
}

// NormalizeBinanceClose converts the venue's inclusive close in milliseconds
// into the exclusive close used by this system, verifying the venue contract
// exactly once. openMs must be aligned; closeMs must equal openMs+dur-1.
func NormalizeBinanceClose(openMs, closeMs int64, tf Timeframe) (openUTC time.Time, closeExclusiveUTC time.Time, err error) {
	durMs := tf.Duration.Milliseconds()
	if openMs%durMs != 0 {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: openMs=%d tf=%s", ErrNotAligned, openMs, tf.Code)
	}
	if closeMs != openMs+durMs-1 {
		return time.Time{}, time.Time{}, fmt.Errorf("%w: openMs=%d closeMs=%d tf=%s", ErrCloseMismatch, openMs, closeMs, tf.Code)
	}
	openUTC = time.UnixMilli(openMs).UTC()
	return openUTC, openUTC.Add(tf.Duration), nil
}

// IsFinalized reports whether a bar with this exclusive close is complete as of
// now. A bar is usable only when its whole window lies in the past; an open or
// partially formed bar is never usable as an input.
func IsFinalized(closeExclusive, now time.Time) bool {
	return !closeExclusive.UTC().After(now.UTC())
}

// RequireUTC rejects a non-UTC time zone to keep storage semantics explicit.
func RequireUTC(t time.Time) error {
	if t.Location() != time.UTC {
		return fmt.Errorf("%w: got %s", ErrNotUTC, t.Location())
	}
	return nil
}

// WindowOpenFor returns the aggregated-window open time that contains the given
// 1m open time.
func WindowOpenFor(oneMinuteOpen time.Time, tf Timeframe) time.Time {
	return AlignUTC(oneMinuteOpen, tf)
}

// ExpectedSourceBars returns how many 1m bars a complete window of tf needs.
func ExpectedSourceBars(tf Timeframe) int {
	return int(tf.Duration / TF1m.Duration)
}
