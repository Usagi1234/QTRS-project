package market

import (
	"errors"
	"fmt"
	"sort"
	"time"
)

// GapReason classifies why a window could not be produced.
type GapReason string

const (
	GapMissingBars  GapReason = "missing_source_bars"
	GapOpenBar      GapReason = "source_bar_not_finalized"
	GapNonFinalBar  GapReason = "source_bar_marked_non_final"
	GapDuplicateBar GapReason = "duplicate_source_bar"
	// GapVenueHistoryUnavailable records a window the venue itself refuses to
	// serve (observed as HTTP 400 code -1130 for out-of-retention open
	// interest). It is an expected condition, logged rather than fabricated.
	GapVenueHistoryUnavailable GapReason = "venue_history_unavailable"
)

// Gap records a window that was deliberately NOT aggregated, with the reason.
// Gaps are explained, never silently filled.
type Gap struct {
	Series               SeriesIdentity
	WindowOpen           time.Time
	WindowCloseExclusive time.Time
	Reason               GapReason
	ExpectedBars         int
	PresentBars          int
	// MissingOpens lists the exact 1m open times that were absent.
	MissingOpens []time.Time
}

var (
	// ErrAggregationInput is returned for structurally unusable input.
	ErrAggregationInput = errors.New("market: aggregation input is unusable")
	// ErrNotNative1m is returned when the source series is not native 1m.
	ErrNotNative1m = errors.New("market: aggregation requires native 1m source bars")
)

// AggregateTradeCandles builds finalized windows of tf from native 1m trade
// bars. Rules enforced:
//
//   - only native 1m production-public bars may be used as input;
//   - a window is emitted only when every expected 1m bar is present, final
//     and finalized relative to now;
//   - partially covered windows produce a Gap, never a bar;
//   - the output is marked provenance=derived and keeps the source identity;
//   - volume is summed exactly (no float), open/close taken from the first and
//     last bar by time, high/low as exact max/min.
//
// Availability of a derived bar is the maximum availability of its inputs, so a
// point-in-time reader can never see a derived bar earlier than its sources.
func AggregateTradeCandles(src []TradeCandle, tf Timeframe, now time.Time) ([]TradeCandle, []Gap, error) {
	if tf.Code == TF1m.Code {
		return nil, nil, fmt.Errorf("%w: 1m is the native series, not an aggregate", ErrAggregationInput)
	}
	if len(src) == 0 {
		return nil, nil, nil
	}

	var series SeriesIdentity
	for i, c := range src {
		if c.Series.Timeframe != TF1m.Code || c.Series.Provenance != ProvenanceNative {
			return nil, nil, fmt.Errorf("%w: bar %d is %s/%s", ErrNotNative1m, i, c.Series.Timeframe, c.Series.Provenance)
		}
		if c.Series.SeriesKind != SeriesKindTrade {
			return nil, nil, fmt.Errorf("%w: bar %d is not a trade bar", ErrAggregationInput, i)
		}
		if err := c.Validate(); err != nil {
			return nil, nil, fmt.Errorf("%w: bar %d: %v", ErrAggregationInput, i, err)
		}
		if i == 0 {
			series = c.Series
			continue
		}
		if c.Series.Key() != series.Key() {
			return nil, nil, fmt.Errorf("%w: mixed series in input", ErrAggregationInput)
		}
	}

	out := SeriesIdentity{
		Exchange: series.Exchange, MarketType: series.MarketType, Symbol: series.Symbol,
		ContractType: series.ContractType, SeriesKind: SeriesKindTrade, Timeframe: tf.Code,
		Environment: series.Environment, SourceKind: series.SourceKind, Provenance: ProvenanceDerived,
	}
	if err := out.Validate(); err != nil {
		return nil, nil, err
	}

	sorted := make([]TradeCandle, len(src))
	copy(sorted, src)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].OpenTime.Before(sorted[j].OpenTime) })

	buckets := map[int64][]TradeCandle{}
	seen := map[int64]map[int64]bool{}
	dupWindows := map[int64]bool{}
	for _, c := range sorted {
		w := WindowOpenFor(c.OpenTime, tf).UnixMilli()
		if seen[w] == nil {
			seen[w] = map[int64]bool{}
		}
		if seen[w][c.OpenTime.UTC().UnixMilli()] {
			dupWindows[w] = true
			continue
		}
		seen[w][c.OpenTime.UTC().UnixMilli()] = true
		buckets[w] = append(buckets[w], c)
	}

	windows := make([]int64, 0, len(buckets))
	for w := range buckets {
		windows = append(windows, w)
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i] < windows[j] })

	expected := ExpectedSourceBars(tf)
	candles := make([]TradeCandle, 0, len(windows))
	gaps := make([]Gap, 0)

	for _, w := range windows {
		bars := buckets[w]
		windowOpen := time.UnixMilli(w).UTC()
		windowClose := windowOpen.Add(tf.Duration)

		if dupWindows[w] {
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapDuplicateBar, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		}
		if !IsFinalized(windowClose, now) {
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapOpenBar, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		}
		if len(bars) != expected {
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapMissingBars, ExpectedBars: expected, PresentBars: len(bars),
				MissingOpens: missingOpens(windowOpen, tf, bars)})
			continue
		}
		nonFinal := false
		for _, b := range bars {
			if !b.IsFinal || !IsFinalized(b.CloseTimeExclusive, now) {
				nonFinal = true
				break
			}
		}
		if nonFinal {
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapNonFinalBar, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		}

		sort.Slice(bars, func(i, j int) bool { return bars[i].OpenTime.Before(bars[j].OpenTime) })
		agg := TradeCandle{
			Series:             out,
			OpenTime:           windowOpen,
			CloseTimeExclusive: windowClose,
			Open:               bars[0].Open,
			Close:              bars[len(bars)-1].Close,
			High:               bars[0].High,
			Low:                bars[0].Low,
			IsFinal:            true,
			Revision:           0,
		}
		var baseVol, quoteVol, takerBase, takerQuote []Dec
		var count int64
		availability := bars[0].Temporal.AvailabilityAt
		observed := bars[0].Temporal.ObservedAt
		for _, b := range bars {
			agg.High = MaxDec(agg.High, b.High)
			agg.Low = MinDec(agg.Low, b.Low)
			baseVol = append(baseVol, b.BaseVolume)
			quoteVol = append(quoteVol, b.QuoteVolume)
			takerBase = append(takerBase, b.TakerBuyBase)
			takerQuote = append(takerQuote, b.TakerBuyQuote)
			count += b.TradeCount
			if b.Temporal.AvailabilityAt.After(availability) {
				availability = b.Temporal.AvailabilityAt
			}
			if b.Temporal.ObservedAt.After(observed) {
				observed = b.Temporal.ObservedAt
			}
		}
		agg.BaseVolume = SumDec(baseVol)
		agg.QuoteVolume = SumDec(quoteVol)
		agg.TakerBuyBase = SumDec(takerBase)
		agg.TakerBuyQuote = SumDec(takerQuote)
		agg.TradeCount = count
		agg.Temporal = Temporal{
			SourceEventTime: windowClose,
			ObservedAt:      observed,
			IngestedAt:      now.UTC(),
			AvailabilityAt:  availability,
		}
		if err := agg.Validate(); err != nil {
			return nil, nil, fmt.Errorf("aggregated %s window %s: %w", tf.Code, windowOpen.Format(time.RFC3339), err)
		}
		candles = append(candles, agg)
	}
	return candles, gaps, nil
}

// AggregateMarkCandles builds finalized mark-price windows from native 1m mark
// bars. No volume is produced, because mark candles have no traded volume.
func AggregateMarkCandles(src []MarkCandle, tf Timeframe, now time.Time) ([]MarkCandle, []Gap, error) {
	if tf.Code == TF1m.Code {
		return nil, nil, fmt.Errorf("%w: 1m is the native series, not an aggregate", ErrAggregationInput)
	}
	if len(src) == 0 {
		return nil, nil, nil
	}
	var series SeriesIdentity
	for i, c := range src {
		if c.Series.Timeframe != TF1m.Code || c.Series.Provenance != ProvenanceNative {
			return nil, nil, fmt.Errorf("%w: bar %d is %s/%s", ErrNotNative1m, i, c.Series.Timeframe, c.Series.Provenance)
		}
		if c.Series.SeriesKind != SeriesKindMark {
			return nil, nil, fmt.Errorf("%w: bar %d is not a mark bar", ErrAggregationInput, i)
		}
		if err := c.Validate(); err != nil {
			return nil, nil, fmt.Errorf("%w: bar %d: %v", ErrAggregationInput, i, err)
		}
		if i == 0 {
			series = c.Series
		} else if c.Series.Key() != series.Key() {
			return nil, nil, fmt.Errorf("%w: mixed series in input", ErrAggregationInput)
		}
	}
	out := SeriesIdentity{
		Exchange: series.Exchange, MarketType: series.MarketType, Symbol: series.Symbol,
		ContractType: series.ContractType, SeriesKind: SeriesKindMark, Timeframe: tf.Code,
		Environment: series.Environment, SourceKind: series.SourceKind, Provenance: ProvenanceDerived,
	}
	if err := out.Validate(); err != nil {
		return nil, nil, err
	}

	buckets := map[int64][]MarkCandle{}
	seen := map[int64]map[int64]bool{}
	dupWindows := map[int64]bool{}
	for _, c := range src {
		w := WindowOpenFor(c.OpenTime, tf).UnixMilli()
		if seen[w] == nil {
			seen[w] = map[int64]bool{}
		}
		if seen[w][c.OpenTime.UTC().UnixMilli()] {
			dupWindows[w] = true
			continue
		}
		seen[w][c.OpenTime.UTC().UnixMilli()] = true
		buckets[w] = append(buckets[w], c)
	}
	windows := make([]int64, 0, len(buckets))
	for w := range buckets {
		windows = append(windows, w)
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i] < windows[j] })

	expected := ExpectedSourceBars(tf)
	candles := make([]MarkCandle, 0, len(windows))
	gaps := make([]Gap, 0)
	for _, w := range windows {
		bars := buckets[w]
		windowOpen := time.UnixMilli(w).UTC()
		windowClose := windowOpen.Add(tf.Duration)
		switch {
		case dupWindows[w]:
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapDuplicateBar, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		case !IsFinalized(windowClose, now):
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapOpenBar, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		case len(bars) != expected:
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapMissingBars, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		}
		sort.Slice(bars, func(i, j int) bool { return bars[i].OpenTime.Before(bars[j].OpenTime) })
		nonFinal := false
		for _, b := range bars {
			if !b.IsFinal {
				nonFinal = true
				break
			}
		}
		if nonFinal {
			gaps = append(gaps, Gap{Series: out, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapNonFinalBar, ExpectedBars: expected, PresentBars: len(bars)})
			continue
		}
		agg := MarkCandle{
			Series: out, OpenTime: windowOpen, CloseTimeExclusive: windowClose,
			Open: bars[0].Open, Close: bars[len(bars)-1].Close,
			High: bars[0].High, Low: bars[0].Low, IsFinal: true,
		}
		availability := bars[0].Temporal.AvailabilityAt
		observed := bars[0].Temporal.ObservedAt
		for _, b := range bars {
			agg.High = MaxDec(agg.High, b.High)
			agg.Low = MinDec(agg.Low, b.Low)
			if b.Temporal.AvailabilityAt.After(availability) {
				availability = b.Temporal.AvailabilityAt
			}
			if b.Temporal.ObservedAt.After(observed) {
				observed = b.Temporal.ObservedAt
			}
		}
		agg.Temporal = Temporal{SourceEventTime: windowClose, ObservedAt: observed,
			IngestedAt: now.UTC(), AvailabilityAt: availability}
		if err := agg.Validate(); err != nil {
			return nil, nil, fmt.Errorf("aggregated mark %s window %s: %w", tf.Code, windowOpen.Format(time.RFC3339), err)
		}
		candles = append(candles, agg)
	}
	return candles, gaps, nil
}

// AggregateOpenInterest derives a windowed open-interest statistic from
// observations that all share one unit. It is explicitly not an OHLCV sum.
func AggregateOpenInterest(obs []OpenInterestObservation, tf Timeframe, now time.Time) ([]OpenInterestAggregate, []Gap, error) {
	if len(obs) == 0 {
		return nil, nil, nil
	}
	unit := obs[0].Unit
	for i, o := range obs {
		if err := o.Validate(); err != nil {
			return nil, nil, fmt.Errorf("%w: observation %d: %v", ErrAggregationInput, i, err)
		}
		if o.Unit != unit {
			return nil, nil, fmt.Errorf("%w: mixed open-interest units %q and %q", ErrAggregationInput, string(unit), string(o.Unit))
		}
	}
	pick := func(o OpenInterestObservation) (Dec, bool) {
		if unit == OIUnitBaseContracts && o.OpenInterestBase != nil {
			return *o.OpenInterestBase, true
		}
		if unit == OIUnitQuoteUSDT && o.OpenInterestQuote != nil {
			return *o.OpenInterestQuote, true
		}
		return Dec{}, false
	}
	buckets := map[int64][]OpenInterestObservation{}
	for _, o := range obs {
		w := AlignUTC(o.ObservedEventAt, tf).UnixMilli()
		buckets[w] = append(buckets[w], o)
	}
	windows := make([]int64, 0, len(buckets))
	for w := range buckets {
		windows = append(windows, w)
	}
	sort.Slice(windows, func(i, j int) bool { return windows[i] < windows[j] })

	out := make([]OpenInterestAggregate, 0, len(windows))
	gaps := make([]Gap, 0)
	for _, w := range windows {
		windowOpen := time.UnixMilli(w).UTC()
		windowClose := windowOpen.Add(tf.Duration)
		rows := buckets[w]
		if !IsFinalized(windowClose, now) {
			gaps = append(gaps, Gap{WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapOpenBar, PresentBars: len(rows)})
			continue
		}
		sort.Slice(rows, func(i, j int) bool { return rows[i].ObservedEventAt.Before(rows[j].ObservedEventAt) })
		values := make([]Dec, 0, len(rows))
		availability := rows[0].Temporal.AvailabilityAt
		for _, r := range rows {
			v, ok := pick(r)
			if !ok {
				continue
			}
			values = append(values, v)
			if r.Temporal.AvailabilityAt.After(availability) {
				availability = r.Temporal.AvailabilityAt
			}
		}
		if len(values) == 0 {
			gaps = append(gaps, Gap{WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
				Reason: GapMissingBars, PresentBars: 0})
			continue
		}
		agg := OpenInterestAggregate{
			Symbol: rows[0].Symbol, MarketType: rows[0].MarketType, ContractType: rows[0].ContractType,
			Timeframe: tf.Code, WindowOpen: windowOpen, WindowCloseExclusive: windowClose,
			Unit: unit, ObservationCount: len(values),
			First: values[0], Last: values[len(values)-1], Min: values[0], Max: values[0],
			Provenance: ProvenanceDerived,
			Temporal: Temporal{SourceEventTime: windowClose, ObservedAt: rows[len(rows)-1].Temporal.ObservedAt,
				IngestedAt: now.UTC(), AvailabilityAt: availability},
		}
		for _, v := range values {
			agg.Min = MinDec(agg.Min, v)
			agg.Max = MaxDec(agg.Max, v)
		}
		out = append(out, agg)
	}
	return out, gaps, nil
}

// ObserveFundingIntervals fills IntervalSincePreviousSeconds from the actual
// sequence of events. No 8-hour schedule is assumed; the first event keeps nil.
func ObserveFundingIntervals(events []FundingEvent) []FundingEvent {
	sorted := make([]FundingEvent, len(events))
	copy(sorted, events)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].FundingTime.Before(sorted[j].FundingTime) })
	for i := 1; i < len(sorted); i++ {
		secs := int64(sorted[i].FundingTime.Sub(sorted[i-1].FundingTime) / time.Second)
		sorted[i].IntervalSincePreviousSeconds = &secs
	}
	return sorted
}

func missingOpens(windowOpen time.Time, tf Timeframe, bars []TradeCandle) []time.Time {
	have := map[int64]bool{}
	for _, b := range bars {
		have[b.OpenTime.UTC().UnixMilli()] = true
	}
	out := []time.Time{}
	for i := 0; i < ExpectedSourceBars(tf); i++ {
		t := windowOpen.Add(time.Duration(i) * TF1m.Duration)
		if !have[t.UnixMilli()] {
			out = append(out, t)
		}
	}
	return out
}
