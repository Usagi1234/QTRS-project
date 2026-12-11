package market

import "fmt"

// Row and storage estimation for the Phase 4 backfill.
//
// Every number below is derived here from the stated inputs, not copied from a
// brief: the arithmetic is reproduced in tests. Storage figures are BANDS with
// stated assumptions, not measurements, until they are measured on the
// approved disposable database. No monetary price is asserted anywhere.

// BackfillPlan describes a proposed backfill without executing it.
type BackfillPlan struct {
	Days int
	// PersistAggregates records whether derived timeframes are stored or
	// computed on read.
	PersistAggregates bool
	// BothSeries records whether both trade and mark series are collected.
	BothSeries bool
	// OIDays is the open-interest horizon actually available (<= 30 observed).
	OIDays int
	// OIPeriodMinutes is the open-interest sampling period.
	OIPeriodMinutes int
}

// RowEstimate is the computed row count breakdown.
type RowEstimate struct {
	TradeCandles1m   int64
	MarkCandles1m    int64
	Base1mTotal      int64
	AggregateRows    map[string]int64
	AggregateTotal   int64
	OpenInterestRows int64
	FundingRows      int64 // unknown: reported as -1 until observed
	GrandTotal       int64
	Notes            []string
}

// EstimateRows computes row counts for a plan.
func EstimateRows(p BackfillPlan) RowEstimate {
	out := RowEstimate{AggregateRows: map[string]int64{}, FundingRows: -1}
	barsPerDay1m := TF1m.BarsPerDay() // 1440
	out.TradeCandles1m = int64(p.Days) * barsPerDay1m
	if p.BothSeries {
		out.MarkCandles1m = int64(p.Days) * barsPerDay1m
	}
	out.Base1mTotal = out.TradeCandles1m + out.MarkCandles1m

	seriesCount := int64(1)
	if p.BothSeries {
		seriesCount = 2
	}
	if p.PersistAggregates {
		for _, tf := range AggregatedTimeframes {
			perSeries := int64(p.Days) * tf.BarsPerDay()
			out.AggregateRows[tf.Code] = perSeries * seriesCount
			out.AggregateTotal += perSeries * seriesCount
		}
	} else {
		out.Notes = append(out.Notes, "aggregated timeframes are derived on read, so they add no stored rows")
	}

	if p.OIDays > 0 && p.OIPeriodMinutes > 0 {
		perDay := int64(24 * 60 / p.OIPeriodMinutes)
		out.OpenInterestRows = int64(p.OIDays) * perDay
	}

	out.GrandTotal = out.Base1mTotal + out.AggregateTotal + out.OpenInterestRows
	out.Notes = append(out.Notes,
		"funding row count is UNKNOWN until the actual event schedule is observed; no 8-hour cadence is assumed")
	return out
}

// StorageBand is an estimated size range with its assumptions.
type StorageBand struct {
	LowBytes    int64
	HighBytes   int64
	Assumptions []string
}

// EstimateStorage converts a row estimate into a storage band.
//
// Assumed per-row widths are deliberately coarse and stated: a candle row
// carries one FK, two timestamptz window bounds, four NUMERIC prices, four
// NUMERIC volume-like values, one bigint, five timestamptz audit columns, a
// 64-character SHA-256 hex string and short text fields. PostgreSQL adds a
// 23-byte tuple header plus alignment, and the indexes declared in
// migration 0004 add their own entries.
func EstimateStorage(r RowEstimate) StorageBand {
	const (
		candleRowLow  = 220 // tight packing, short numerics
		candleRowHigh = 420 // wider numerics, longer text, more padding
		oiRowLow      = 160
		oiRowHigh     = 300
		// Per-row index overhead for the primary key, the partial unique
		// index and the as-of index declared in 0004.
		indexPerRowLow  = 90
		indexPerRowHigh = 190
	)
	candleRows := r.Base1mTotal + r.AggregateTotal
	low := candleRows*(candleRowLow+indexPerRowLow) + r.OpenInterestRows*(oiRowLow+indexPerRowLow)
	high := candleRows*(candleRowHigh+indexPerRowHigh) + r.OpenInterestRows*(oiRowHigh+indexPerRowHigh)
	return StorageBand{
		LowBytes:  low,
		HighBytes: high,
		Assumptions: []string{
			"candle row payload assumed 220–420 B including the 23-byte tuple header and alignment",
			"index overhead assumed 90–190 B per row for the primary key, the partial current-revision unique index and the as-of index",
			"open-interest observation row assumed 160–300 B",
			"revisions and corrections are excluded: they add rows only when the venue restates data, which has not been observed yet",
			"WAL volume during backfill is additional and is of the same order as the inserted data plus index maintenance; it is not included in these figures",
			"these are ARITHMETIC BANDS, not measurements; measure on the approved disposable database before quoting any figure to the Owner",
		},
	}
}

// String renders a human-readable summary of an estimate.
func (r RowEstimate) String() string {
	return fmt.Sprintf("1m trade=%d 1m mark=%d base=%d aggregates=%d oi=%d funding=unknown total=%d",
		r.TradeCandles1m, r.MarkCandles1m, r.Base1mTotal, r.AggregateTotal, r.OpenInterestRows, r.GrandTotal)
}
