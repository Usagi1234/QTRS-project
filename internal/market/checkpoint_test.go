package market

import (
	"errors"
	"testing"
	"time"
)

func testSeries(t *testing.T) SeriesIdentity {
	t.Helper()
	s, err := NewPublicSeries(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCheckpointAdvancesOnlyForward(t *testing.T) {
	series := testSeries(t)
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	cp := Checkpoint{Current: Watermark{Series: series, Stream: StreamTradeCandles,
		LastCompleteCloseExclusive: start.Add(10 * time.Minute)}}

	// Contiguous forward batch: accepted.
	ok := Batch{ID: "b1", Series: series, Stream: StreamTradeCandles,
		FromOpen: start.Add(10 * time.Minute), ToCloseExclusive: start.Add(20 * time.Minute), RowCount: 10}
	next, err := cp.Advance(ok)
	if err != nil {
		t.Fatalf("forward batch rejected: %v", err)
	}
	if !next.LastCompleteCloseExclusive.Equal(start.Add(20 * time.Minute)) {
		t.Fatalf("watermark = %s", next.LastCompleteCloseExclusive)
	}
	if next.LastBatchID != "b1" {
		t.Fatalf("batch id not recorded: %q", next.LastBatchID)
	}

	// Replay of an already-consumed window: rejected as out of order.
	replay := Batch{ID: "b0", Series: series, Stream: StreamTradeCandles,
		FromOpen: start, ToCloseExclusive: start.Add(10 * time.Minute), RowCount: 10}
	if _, err := cp.Advance(replay); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("replayed batch must be rejected, got %v", err)
	}

	// Forward jump leaving an unexplained hole: rejected unless explicitly allowed.
	jump := Batch{ID: "b2", Series: series, Stream: StreamTradeCandles,
		FromOpen: start.Add(30 * time.Minute), ToCloseExclusive: start.Add(40 * time.Minute), RowCount: 10}
	if _, err := cp.Advance(jump); !errors.Is(err, ErrNotContiguous) {
		t.Fatalf("non-contiguous batch must be rejected, got %v", err)
	}
	permissive := cp
	permissive.AllowGapAdvance = true
	if _, err := permissive.Advance(jump); err != nil {
		t.Fatalf("explicit gap advance should be allowed: %v", err)
	}

	// Empty batch must never move the watermark.
	if _, err := cp.Advance(Batch{ID: "b3", Series: series, Stream: StreamTradeCandles,
		FromOpen: start.Add(10 * time.Minute), ToCloseExclusive: start.Add(20 * time.Minute)}); !errors.Is(err, ErrEmptyBatch) {
		t.Fatalf("empty batch must be rejected, got %v", err)
	}

	// Wrong stream must be rejected.
	if _, err := cp.Advance(Batch{ID: "b4", Series: series, Stream: StreamFunding,
		FromOpen: start.Add(10 * time.Minute), ToCloseExclusive: start.Add(20 * time.Minute), RowCount: 1}); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("cross-stream batch must be rejected, got %v", err)
	}
}

func TestResumeFromWatermarkOrBackfillStart(t *testing.T) {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	var fresh Watermark
	if got := fresh.ResumeFrom(start); !got.Equal(start) {
		t.Fatalf("a fresh stream must resume at the backfill start, got %s", got)
	}
	w := Watermark{LastCompleteCloseExclusive: start.Add(6 * time.Hour)}
	if got := w.ResumeFrom(start); !got.Equal(start.Add(6 * time.Hour)) {
		t.Fatalf("resume point = %s", got)
	}
}

func TestCrashLeavesWatermarkUnchanged(t *testing.T) {
	// Advance returns a NEW watermark and never mutates the receiver, so a
	// process that dies before persisting keeps the old resume point.
	series := testSeries(t)
	start := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	cp := Checkpoint{Current: Watermark{Series: series, Stream: StreamTradeCandles,
		LastCompleteCloseExclusive: start}}
	before := cp.Current.LastCompleteCloseExclusive

	_, err := cp.Advance(Batch{ID: "b1", Series: series, Stream: StreamTradeCandles,
		FromOpen: start, ToCloseExclusive: start.Add(time.Hour), RowCount: 60})
	if err != nil {
		t.Fatal(err)
	}
	if !cp.Current.LastCompleteCloseExclusive.Equal(before) {
		t.Fatal("Advance must not mutate the in-memory watermark; persistence is the only commit point")
	}
}

func TestBackoffIsBoundedAndHonoursServerHint(t *testing.T) {
	p := BackoffPolicy{Base: time.Second, Max: 4 * time.Second, MaxAttempt: 3}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}
	for i, w := range want {
		got, err := p.Next(i, 0)
		if err != nil {
			t.Fatalf("attempt %d: %v", i, err)
		}
		if got != w {
			t.Fatalf("attempt %d wait = %s, want %s", i, got, w)
		}
	}
	if _, err := p.Next(3, 0); !errors.Is(err, ErrBackoffExhausted) {
		t.Fatalf("budget must be finite, got %v", err)
	}
	// A server hint is honoured but still capped.
	if got, _ := p.Next(0, 2*time.Second); got != 2*time.Second {
		t.Fatalf("server hint ignored: %s", got)
	}
	if got, _ := p.Next(0, time.Minute); got != 4*time.Second {
		t.Fatalf("server hint must be capped at Max, got %s", got)
	}
}

func TestTerminalErrorsAreNotRetryable(t *testing.T) {
	for _, err := range []error{ErrIPBanned, ErrWAFBlocked, ErrPathNotAllowed, ErrHostNotAllowed,
		ErrRedirectRefused, ErrCredentialOnPublicPath} {
		if !Terminal(err) {
			t.Fatalf("%v must be terminal", err)
		}
	}
	for _, err := range []error{ErrRateLimited, ErrVenuePayload, ErrResponseTooLarge} {
		if Terminal(err) {
			t.Fatalf("%v must stay retryable or at least non-terminal by policy", err)
		}
	}
}

func TestDetectGapsListsMissingWindows(t *testing.T) {
	start := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	present := []time.Time{start, start.Add(time.Minute), start.Add(3 * time.Minute)}
	missing := DetectGaps(present, start, start.Add(5*time.Minute), TF1m)
	if len(missing) != 2 {
		t.Fatalf("expected 2 missing windows, got %v", missing)
	}
	if !missing[0].Equal(start.Add(2*time.Minute)) || !missing[1].Equal(start.Add(4*time.Minute)) {
		t.Fatalf("missing windows = %v", missing)
	}
	if got := DetectGaps(present, start, start, TF1m); len(got) != 0 {
		t.Fatalf("empty range must report no gaps, got %v", got)
	}
}

func TestOutOfOrderArrivalsAreOrderedBeforeUse(t *testing.T) {
	// The aggregator sorts its input, so a reconnect that replays bars in a
	// shuffled order still produces the same bar.
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)
	shuffled := []TradeCandle{src[3], src[0], src[4], src[2], src[1]}
	now := windowStart.Add(time.Hour)

	a, _, err := AggregateTradeCandles(src, TF5m, now)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := AggregateTradeCandles(shuffled, TF5m, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != 1 || len(b) != 1 {
		t.Fatalf("expected one bar each, got %d and %d", len(a), len(b))
	}
	if a[0].Open.String() != b[0].Open.String() || a[0].Close.String() != b[0].Close.String() ||
		!EqualDec(a[0].BaseVolume, b[0].BaseVolume) {
		t.Fatal("out-of-order arrival changed the aggregated bar")
	}
}
