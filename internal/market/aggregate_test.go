package market

import (
	"errors"
	"testing"
	"time"
)

var windowStart = time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)

func native1mSeries(t *testing.T) SeriesIdentity {
	t.Helper()
	s, err := NewPublicSeries(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func make1m(t *testing.T, series SeriesIdentity, offsetMin int, o, h, l, c, vol string, final bool) TradeCandle {
	t.Helper()
	open := windowStart.Add(time.Duration(offsetMin) * time.Minute)
	closeExcl := open.Add(TF1m.Duration)
	return TradeCandle{
		Series: series, OpenTime: open, CloseTimeExclusive: closeExcl,
		Open: MustParseDec(o), High: MustParseDec(h), Low: MustParseDec(l), Close: MustParseDec(c),
		BaseVolume: MustParseDec(vol), QuoteVolume: MustParseDec("1000.0"),
		TradeCount: 10, TakerBuyBase: MustParseDec("0.5"), TakerBuyQuote: MustParseDec("500.0"),
		IsFinal: final,
		Temporal: Temporal{SourceEventTime: closeExcl, ObservedAt: closeExcl,
			IngestedAt: closeExcl, AvailabilityAt: closeExcl},
	}
}

func fullFiveMinutes(t *testing.T, series SeriesIdentity) []TradeCandle {
	t.Helper()
	return []TradeCandle{
		make1m(t, series, 0, "100.0", "105.0", "99.0", "104.0", "0.001", true),
		make1m(t, series, 1, "104.0", "110.0", "103.0", "109.0", "0.002", true),
		make1m(t, series, 2, "109.0", "109.5", "95.0", "96.0", "0.003", true),
		make1m(t, series, 3, "96.0", "101.0", "96.0", "100.0", "0.004", true),
		make1m(t, series, 4, "100.0", "102.0", "97.0", "98.0", "0.005", true),
	}
}

func TestAggregateCompleteWindow(t *testing.T) {
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)
	now := windowStart.Add(10 * time.Minute)

	got, gaps, err := AggregateTradeCandles(src, TF5m, now)
	if err != nil {
		t.Fatalf("AggregateTradeCandles: %v", err)
	}
	if len(gaps) != 0 {
		t.Fatalf("unexpected gaps: %+v", gaps)
	}
	if len(got) != 1 {
		t.Fatalf("expected 1 aggregated bar, got %d", len(got))
	}
	bar := got[0]
	if !bar.OpenTime.Equal(windowStart) || !bar.CloseTimeExclusive.Equal(windowStart.Add(5*time.Minute)) {
		t.Fatalf("window = %s..%s", bar.OpenTime, bar.CloseTimeExclusive)
	}
	if bar.Open.String() != "100.0" || bar.Close.String() != "98.0" {
		t.Fatalf("open/close = %s/%s, want 100.0/98.0", bar.Open.String(), bar.Close.String())
	}
	if bar.High.String() != "110.0" || bar.Low.String() != "95.0" {
		t.Fatalf("high/low = %s/%s, want 110.0/95.0", bar.High.String(), bar.Low.String())
	}
	// 0.001+0.002+0.003+0.004+0.005 = 0.015 exactly.
	if !EqualDec(bar.BaseVolume, MustParseDec("0.015")) {
		t.Fatalf("summed base volume = %s, want 0.015", bar.BaseVolume.String())
	}
	if bar.TradeCount != 50 {
		t.Fatalf("trade count = %d, want 50", bar.TradeCount)
	}
	if bar.Series.Provenance != ProvenanceDerived {
		t.Fatalf("aggregated bar must be marked derived, got %s", bar.Series.Provenance)
	}
	if bar.Series.Timeframe != TF5m.Code {
		t.Fatalf("aggregated timeframe = %s", bar.Series.Timeframe)
	}
	// Availability must not precede the latest source availability.
	wantAvail := src[len(src)-1].Temporal.AvailabilityAt
	if bar.Temporal.AvailabilityAt.Before(wantAvail) {
		t.Fatalf("derived availability %s precedes source availability %s",
			bar.Temporal.AvailabilityAt, wantAvail)
	}
}

func TestAggregateRefusesIncompleteWindow(t *testing.T) {
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)
	src = append(src[:2], src[3:]...) // drop the 03:02 bar
	now := windowStart.Add(10 * time.Minute)

	got, gaps, err := AggregateTradeCandles(src, TF5m, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("a window with a missing source bar must not produce a bar, got %d", len(got))
	}
	if len(gaps) != 1 || gaps[0].Reason != GapMissingBars {
		t.Fatalf("expected one missing-bars gap, got %+v", gaps)
	}
	if gaps[0].ExpectedBars != 5 || gaps[0].PresentBars != 4 {
		t.Fatalf("gap counts = %d/%d", gaps[0].PresentBars, gaps[0].ExpectedBars)
	}
	if len(gaps[0].MissingOpens) != 1 || !gaps[0].MissingOpens[0].Equal(windowStart.Add(2*time.Minute)) {
		t.Fatalf("missing opens = %v", gaps[0].MissingOpens)
	}
}

func TestAggregateRefusesOpenWindow(t *testing.T) {
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)
	// now is inside the window: it is not finalized yet.
	now := windowStart.Add(3 * time.Minute)

	got, gaps, err := AggregateTradeCandles(src, TF5m, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatal("an unfinished window must never be aggregated")
	}
	if len(gaps) != 1 || gaps[0].Reason != GapOpenBar {
		t.Fatalf("expected an open-window gap, got %+v", gaps)
	}
}

func TestAggregateRefusesNonFinalSourceBar(t *testing.T) {
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)
	src[4].IsFinal = false
	now := windowStart.Add(10 * time.Minute)

	got, gaps, err := AggregateTradeCandles(src, TF5m, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatal("a window containing a non-final source bar must not be aggregated")
	}
	if len(gaps) != 1 || gaps[0].Reason != GapNonFinalBar {
		t.Fatalf("expected a non-final gap, got %+v", gaps)
	}
}

func TestAggregateRefusesDuplicateSourceBar(t *testing.T) {
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)
	src = append(src, src[0]) // duplicate 03:00
	now := windowStart.Add(10 * time.Minute)

	got, gaps, err := AggregateTradeCandles(src, TF5m, now)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatal("a duplicated source bar must not be silently deduplicated into a bar")
	}
	if len(gaps) != 1 || gaps[0].Reason != GapDuplicateBar {
		t.Fatalf("expected a duplicate gap, got %+v", gaps)
	}
}

func TestAggregateRejectsDerivedOrForeignInput(t *testing.T) {
	series := native1mSeries(t)
	src := fullFiveMinutes(t, series)

	derived := src
	derived[0].Series.Provenance = ProvenanceDerived
	if _, _, err := AggregateTradeCandles(derived, TF5m, windowStart.Add(time.Hour)); !errors.Is(err, ErrNotNative1m) {
		t.Fatalf("derived input must be rejected, got %v", err)
	}

	if _, _, err := AggregateTradeCandles(fullFiveMinutes(t, series), TF1m, windowStart.Add(time.Hour)); !errors.Is(err, ErrAggregationInput) {
		t.Fatalf("aggregating to 1m must be rejected, got %v", err)
	}
}

func TestAggregateMarkCandlesHaveNoVolume(t *testing.T) {
	series, err := NewPublicSeries(SeriesKindMark, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	src := make([]MarkCandle, 0, 5)
	for i := 0; i < 5; i++ {
		open := windowStart.Add(time.Duration(i) * time.Minute)
		src = append(src, MarkCandle{
			Series: series, OpenTime: open, CloseTimeExclusive: open.Add(TF1m.Duration),
			Open: MustParseDec("100.0"), High: MustParseDec("101.0"),
			Low: MustParseDec("99.0"), Close: MustParseDec("100.5"), IsFinal: true,
			Temporal: Temporal{SourceEventTime: open.Add(TF1m.Duration), ObservedAt: open.Add(TF1m.Duration),
				IngestedAt: open.Add(TF1m.Duration), AvailabilityAt: open.Add(TF1m.Duration)},
		})
	}
	got, gaps, err := AggregateMarkCandles(src, TF5m, windowStart.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(gaps) != 0 || len(got) != 1 {
		t.Fatalf("got %d bars, %d gaps", len(got), len(gaps))
	}
	if got[0].Series.SeriesKind != SeriesKindMark || got[0].Series.Provenance != ProvenanceDerived {
		t.Fatalf("unexpected identity: %+v", got[0].Series)
	}
	// The type itself has no volume field, which is the structural guarantee.
}

func TestOpenInterestAggregationKeepsUnitsAndRejectsMixing(t *testing.T) {
	base := func(min int, v string, unit OIUnit) OpenInterestObservation {
		at := windowStart.Add(time.Duration(min) * time.Minute)
		d := MustParseDec(v)
		o := OpenInterestObservation{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures, ContractType: ContractTypePerpetual,
			Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
			Period: "5m", ObservedEventAt: at, Unit: unit,
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at, IngestedAt: at, AvailabilityAt: at},
		}
		if unit == OIUnitBaseContracts {
			o.OpenInterestBase = &d
		} else {
			o.OpenInterestQuote = &d
		}
		return o
	}
	obs := []OpenInterestObservation{
		base(0, "100.5", OIUnitBaseContracts),
		base(5, "120.25", OIUnitBaseContracts),
		base(10, "90.75", OIUnitBaseContracts),
	}
	got, _, err := AggregateOpenInterest(obs, TF15m, windowStart.Add(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("expected one aggregate, got %d", len(got))
	}
	a := got[0]
	if a.Unit != OIUnitBaseContracts || a.ObservationCount != 3 {
		t.Fatalf("unexpected aggregate: %+v", a)
	}
	if a.First.String() != "100.5" || a.Last.String() != "90.75" ||
		a.Min.String() != "90.75" || a.Max.String() != "120.25" {
		t.Fatalf("first/last/min/max = %s/%s/%s/%s", a.First, a.Last, a.Min, a.Max)
	}
	if a.Provenance != ProvenanceDerived {
		t.Fatal("open-interest aggregate must be marked derived")
	}

	mixed := append(obs, base(12, "5000.0", OIUnitQuoteUSDT))
	if _, _, err := AggregateOpenInterest(mixed, TF15m, windowStart.Add(time.Hour)); !errors.Is(err, ErrAggregationInput) {
		t.Fatalf("mixed open-interest units must be rejected, got %v", err)
	}
}

func TestFundingIntervalsAreObservedNotAssumed(t *testing.T) {
	mk := func(h int) FundingEvent {
		at := windowStart.Add(time.Duration(h) * time.Hour)
		return FundingEvent{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures, ContractType: ContractTypePerpetual,
			Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
			FundingTime: at, FundingRate: MustParseDec("0.0001"), Settlement: FundingSettled,
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at, IngestedAt: at, AvailabilityAt: at},
		}
	}
	// Deliberately NOT an 8-hour cadence: 4h then 6h.
	events := ObserveFundingIntervals([]FundingEvent{mk(0), mk(4), mk(10)})
	if events[0].IntervalSincePreviousSeconds != nil {
		t.Fatal("the first event must not claim an interval")
	}
	if got := *events[1].IntervalSincePreviousSeconds; got != 4*3600 {
		t.Fatalf("second interval = %ds, want 14400", got)
	}
	if got := *events[2].IntervalSincePreviousSeconds; got != 6*3600 {
		t.Fatalf("third interval = %ds, want 21600", got)
	}
	for _, e := range events {
		if e.Settlement != FundingSettled {
			t.Fatal("settled history must not be classified as estimated")
		}
	}
}
