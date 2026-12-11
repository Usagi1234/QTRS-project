package market

import "testing"

func TestRowEstimateArithmeticIsReproducible(t *testing.T) {
	plan := BackfillPlan{Days: 90, PersistAggregates: true, BothSeries: true, OIDays: 30, OIPeriodMinutes: 5}
	got := EstimateRows(plan)

	// 90 days x 1440 one-minute bars = 129,600 per series.
	if got.TradeCandles1m != 129600 {
		t.Fatalf("1m trade rows = %d, want 129600", got.TradeCandles1m)
	}
	if got.MarkCandles1m != 129600 {
		t.Fatalf("1m mark rows = %d, want 129600", got.MarkCandles1m)
	}
	// Both 1m series together: 90 x 1440 x 2 = 259,200.
	if got.Base1mTotal != 259200 {
		t.Fatalf("base 1m total = %d, want 259200", got.Base1mTotal)
	}

	// Aggregates per series per day: 288 + 96 + 24 + 6 = 414.
	// 414 x 90 = 37,260 per series; x2 series = 74,520.
	wantPerTF := map[string]int64{"5m": 288 * 90 * 2, "15m": 96 * 90 * 2, "1h": 24 * 90 * 2, "4h": 6 * 90 * 2}
	for tf, want := range wantPerTF {
		if got.AggregateRows[tf] != want {
			t.Fatalf("%s aggregate rows = %d, want %d", tf, got.AggregateRows[tf], want)
		}
	}
	if got.AggregateTotal != 74520 {
		t.Fatalf("aggregate total = %d, want 74520", got.AggregateTotal)
	}

	// Open interest at 5m for 30 days: 288 x 30 = 8,640.
	if got.OpenInterestRows != 8640 {
		t.Fatalf("open-interest rows = %d, want 8640", got.OpenInterestRows)
	}
	if got.OpenInterestRows > 8640 {
		t.Fatal("open-interest rows must not exceed the 30-day observed availability")
	}

	// Grand total: 259,200 + 74,520 + 8,640 = 342,360.
	if got.GrandTotal != 342360 {
		t.Fatalf("grand total = %d, want 342360", got.GrandTotal)
	}
	// The candle-only figure quoted in the task brief (259,200 + 74,520).
	if got.Base1mTotal+got.AggregateTotal != 333720 {
		t.Fatalf("candle-only total = %d, want 333720", got.Base1mTotal+got.AggregateTotal)
	}

	// Funding stays unknown: no cadence is assumed.
	if got.FundingRows != -1 {
		t.Fatalf("funding rows must be reported as unknown (-1), got %d", got.FundingRows)
	}
}

func TestDerivingAggregatesOnReadRemovesStoredRows(t *testing.T) {
	derive := EstimateRows(BackfillPlan{Days: 90, PersistAggregates: false, BothSeries: true,
		OIDays: 30, OIPeriodMinutes: 5})
	if derive.AggregateTotal != 0 {
		t.Fatalf("read-derived plan must store no aggregate rows, got %d", derive.AggregateTotal)
	}
	if derive.GrandTotal != 259200+8640 {
		t.Fatalf("read-derived grand total = %d, want 267840", derive.GrandTotal)
	}
	persist := EstimateRows(BackfillPlan{Days: 90, PersistAggregates: true, BothSeries: true,
		OIDays: 30, OIPeriodMinutes: 5})
	if persist.GrandTotal <= derive.GrandTotal {
		t.Fatal("persisting aggregates must cost more rows than deriving them")
	}
	saved := persist.GrandTotal - derive.GrandTotal
	if saved != 74520 {
		t.Fatalf("row difference = %d, want 74520", saved)
	}
}

func TestSingleSeriesPlanHalvesBaseRows(t *testing.T) {
	one := EstimateRows(BackfillPlan{Days: 90, PersistAggregates: true, BothSeries: false, OIDays: 30, OIPeriodMinutes: 5})
	if one.MarkCandles1m != 0 {
		t.Fatalf("single-series plan must not count mark rows, got %d", one.MarkCandles1m)
	}
	if one.Base1mTotal != 129600 {
		t.Fatalf("single-series base rows = %d, want 129600", one.Base1mTotal)
	}
	if one.AggregateTotal != 37260 {
		t.Fatalf("single-series aggregate rows = %d, want 37260", one.AggregateTotal)
	}
}

func TestStorageBandIsOrderedAndCarriesAssumptions(t *testing.T) {
	rows := EstimateRows(BackfillPlan{Days: 90, PersistAggregates: true, BothSeries: true, OIDays: 30, OIPeriodMinutes: 5})
	band := EstimateStorage(rows)
	if band.LowBytes <= 0 || band.HighBytes <= band.LowBytes {
		t.Fatalf("band must be a positive ordered range, got %d..%d", band.LowBytes, band.HighBytes)
	}
	if len(band.Assumptions) < 5 {
		t.Fatalf("a storage band must state its assumptions, got %d", len(band.Assumptions))
	}
	// Sanity: the band should land in tens-of-megabytes territory for ~342k
	// rows, not gigabytes, and the test pins that order of magnitude.
	lowMiB := band.LowBytes / (1 << 20)
	highMiB := band.HighBytes / (1 << 20)
	if lowMiB < 50 || highMiB > 1024 {
		t.Fatalf("storage band %d..%d MiB is outside the expected order of magnitude", lowMiB, highMiB)
	}
}

func TestZeroOpenInterestHorizonYieldsNoRows(t *testing.T) {
	got := EstimateRows(BackfillPlan{Days: 1, PersistAggregates: false, BothSeries: false, OIDays: 0, OIPeriodMinutes: 5})
	if got.OpenInterestRows != 0 {
		t.Fatalf("unavailable open-interest history must contribute 0 rows, got %d", got.OpenInterestRows)
	}
	if got.GrandTotal != 1440 {
		t.Fatalf("grand total = %d, want 1440", got.GrandTotal)
	}
}
