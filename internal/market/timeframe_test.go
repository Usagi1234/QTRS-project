package market

import (
	"errors"
	"testing"
	"time"
)

func TestTimeframeAlignmentIsUTC(t *testing.T) {
	// A Bangkok-local instant must align to the UTC boundary, not a local one.
	bkk := time.FixedZone("ICT", 7*3600)
	ts := time.Date(2026, 12, 8, 10, 7, 30, 0, bkk) // 03:07:30Z
	got := AlignUTC(ts, TF1h)
	want := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	if !got.Equal(want) {
		t.Fatalf("AlignUTC = %s, want %s", got.Format(time.RFC3339), want.Format(time.RFC3339))
	}
	if got.Location() != time.UTC {
		t.Fatalf("aligned time must carry UTC location, got %s", got.Location())
	}

	for _, tf := range []Timeframe{TF4h, TF1h, TF15m, TF5m, TF1m} {
		if !IsAlignedUTC(AlignUTC(ts, tf), tf) {
			t.Fatalf("aligned %s result is not aligned", tf.Code)
		}
	}
}

func TestCloseIsExclusiveAndBinanceCloseNormalizedOnce(t *testing.T) {
	open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	closeExcl, err := CloseExclusive(open, TF5m)
	if err != nil {
		t.Fatal(err)
	}
	want := time.Date(2026, 12, 8, 3, 5, 0, 0, time.UTC)
	if !closeExcl.Equal(want) {
		t.Fatalf("exclusive close = %s, want %s", closeExcl.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	// Binance reports the inclusive close at open+interval-1ms.
	openMs := open.UnixMilli()
	inclusive := openMs + TF5m.Duration.Milliseconds() - 1
	gotOpen, gotClose, err := NormalizeBinanceClose(openMs, inclusive, TF5m)
	if err != nil {
		t.Fatalf("NormalizeBinanceClose: %v", err)
	}
	if !gotOpen.Equal(open) || !gotClose.Equal(want) {
		t.Fatalf("normalized (%s,%s), want (%s,%s)",
			gotOpen.Format(time.RFC3339Nano), gotClose.Format(time.RFC3339Nano),
			open.Format(time.RFC3339), want.Format(time.RFC3339))
	}

	// A venue close that is not exactly open+interval-1ms is a contract
	// breach and must be rejected rather than silently normalized.
	if _, _, err := NormalizeBinanceClose(openMs, openMs+TF5m.Duration.Milliseconds(), TF5m); !errors.Is(err, ErrCloseMismatch) {
		t.Fatalf("exclusive-looking venue close must be rejected, got %v", err)
	}
	if _, _, err := NormalizeBinanceClose(openMs+1, inclusive, TF5m); !errors.Is(err, ErrNotAligned) {
		t.Fatalf("unaligned open must be rejected, got %v", err)
	}
}

func TestFinalityUsesExclusiveClose(t *testing.T) {
	open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	closeExcl := open.Add(TF5m.Duration)

	if IsFinalized(closeExcl, closeExcl.Add(-time.Millisecond)) {
		t.Fatal("a bar whose window has not elapsed must not be finalized")
	}
	if !IsFinalized(closeExcl, closeExcl) {
		t.Fatal("a bar is finalized exactly at its exclusive close")
	}
	if !IsFinalized(closeExcl, closeExcl.Add(time.Second)) {
		t.Fatal("a bar is finalized after its exclusive close")
	}
}

func TestBarsPerDayAndExpectedSourceBars(t *testing.T) {
	cases := map[Timeframe]int64{TF1m: 1440, TF5m: 288, TF15m: 96, TF1h: 24, TF4h: 6}
	for tf, want := range cases {
		if got := tf.BarsPerDay(); got != want {
			t.Fatalf("%s bars per day = %d, want %d", tf.Code, got, want)
		}
	}
	expect := map[Timeframe]int{TF5m: 5, TF15m: 15, TF1h: 60, TF4h: 240}
	for tf, want := range expect {
		if got := ExpectedSourceBars(tf); got != want {
			t.Fatalf("%s expects %d source bars, want %d", tf.Code, got, want)
		}
	}
}

func TestUnsupportedTimeframeRejected(t *testing.T) {
	for _, code := range []string{"3m", "1d", "", "1s", "2h"} {
		if _, err := ParseTimeframe(code); !errors.Is(err, ErrUnknownTimeframe) {
			t.Fatalf("timeframe %q must be rejected, got %v", code, err)
		}
	}
}
