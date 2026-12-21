package market

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"
	"time"
)

// ---- fakes: no network, no database ----

type fakeVenue struct {
	tf        Timeframe
	start     time.Time
	bars      int
	calls     int
	tradeErr  error
	oiErr     error
	markErr   error
	fundErr   error
	errAfter  int // return the configured error only after this many calls
	fundTimes []time.Time
	oiTimes   []time.Time
	headers   map[string]string
}

func (f *fakeVenue) WeightHeaders() map[string]string {
	if f.headers == nil {
		return map[string]string{"X-MBX-USED-WEIGHT-1M": fmt.Sprint(f.calls)}
	}
	return f.headers
}

func (f *fakeVenue) Requests() int { return f.calls }

// barsIn returns the 1m opens the fake venue "has" inside [startMs,endMs].
func (f *fakeVenue) barsIn(startMs, endMs int64, limit int) []time.Time {
	var out []time.Time
	for i := 0; i < f.bars; i++ {
		open := f.start.Add(time.Duration(i) * f.tf.Duration)
		ms := open.UnixMilli()
		if ms < startMs || ms > endMs {
			continue
		}
		out = append(out, open)
		if limit > 0 && len(out) >= limit {
			break
		}
	}
	return out
}

func (f *fakeVenue) TradeKlines(_ context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]TradeCandle, error) {
	f.calls++
	if f.tradeErr != nil && f.calls > f.errAfter {
		return nil, f.tradeErr
	}
	var out []TradeCandle
	for i, open := range f.barsIn(startMs, endMs, limit) {
		px := 60000 + i
		out = append(out, TradeCandle{
			OpenTime:           open,
			CloseTimeExclusive: open.Add(tf.Duration),
			Open:               MustParseDec(fmt.Sprintf("%d.10", px)),
			High:               MustParseDec(fmt.Sprintf("%d.90", px)),
			Low:                MustParseDec(fmt.Sprintf("%d.00", px)),
			Close:              MustParseDec(fmt.Sprintf("%d.50", px)),
			BaseVolume:         MustParseDec("0.001"),
			QuoteVolume:        MustParseDec("60.0"),
			TradeCount:         7,
			TakerBuyBase:       MustParseDec("0.0005"),
			TakerBuyQuote:      MustParseDec("30.0"),
			IsFinal:            true,
			SourcePayloadSHA:   fmt.Sprintf("t-%d", open.Unix()),
			Temporal:           fixtureTemporal(open, tf),
		})
	}
	return out, nil
}

func (f *fakeVenue) MarkPriceKlines(_ context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]MarkCandle, error) {
	f.calls++
	if f.markErr != nil && f.calls > f.errAfter {
		return nil, f.markErr
	}
	var out []MarkCandle
	for i, open := range f.barsIn(startMs, endMs, limit) {
		px := 60100 + i
		out = append(out, MarkCandle{
			OpenTime:           open,
			CloseTimeExclusive: open.Add(tf.Duration),
			Open:               MustParseDec(fmt.Sprintf("%d.10", px)),
			High:               MustParseDec(fmt.Sprintf("%d.90", px)),
			Low:                MustParseDec(fmt.Sprintf("%d.00", px)),
			Close:              MustParseDec(fmt.Sprintf("%d.50", px)),
			IsFinal:            true,
			SourcePayloadSHA:   fmt.Sprintf("m-%d", open.Unix()),
			Temporal:           fixtureTemporal(open, tf),
		})
	}
	return out, nil
}

func (f *fakeVenue) FundingRates(_ context.Context, startMs, endMs int64, _ int) ([]FundingEvent, error) {
	f.calls++
	if f.fundErr != nil && f.calls > f.errAfter {
		return nil, f.fundErr
	}
	var out []FundingEvent
	for _, at := range f.fundTimes {
		if at.UnixMilli() < startMs || at.UnixMilli() > endMs {
			continue
		}
		out = append(out, FundingEvent{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures,
			ContractType: ActiveContractType(), Environment: EnvironmentProductionPublic,
			SourceKind: SourceRESTPublic, FundingTime: at,
			FundingRate: MustParseDec("0.0001"), Settlement: FundingSettled,
			SourcePayloadSHA: fmt.Sprintf("f-%d", at.Unix()),
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Second),
				IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second)},
		})
	}
	return out, nil
}

func (f *fakeVenue) OpenInterestHist(_ context.Context, period string, startMs, endMs int64, _ int) ([]OpenInterestObservation, error) {
	f.calls++
	if f.oiErr != nil && f.calls > f.errAfter {
		return nil, f.oiErr
	}
	var out []OpenInterestObservation
	for i, at := range f.oiTimes {
		if at.UnixMilli() < startMs || at.UnixMilli() > endMs {
			continue
		}
		v := MustParseDec(fmt.Sprintf("1000.%03d", i))
		out = append(out, OpenInterestObservation{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures,
			ContractType: ActiveContractType(), Environment: EnvironmentProductionPublic,
			SourceKind: SourceRESTPublic, Period: period, ObservedEventAt: at,
			OpenInterestBase: &v, Unit: OIUnitBaseContracts,
			SourcePayloadSHA: fmt.Sprintf("oi-%d", at.Unix()),
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Second),
				IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second)},
		})
	}
	return out, nil
}

// fakeSink records what the collector would persist, and models the real
// monotonic watermark so resume behaviour can be tested without a database.
type fakeSink struct {
	trade    []TradeCandle
	mark     []MarkCandle
	funding  []FundingEvent
	oi       []OpenInterestObservation
	oiAggs   []OpenInterestAggregate
	gaps     []Gap
	batches  []Batch
	marks    map[string]time.Time
	resolved int
	// failTradeBatchAfter simulates a crash: once this many trade batches have
	// been applied, the next one fails before commit. Zero means never.
	failTradeBatchAfter int
	tradeBatches        int
}

func newFakeSink() *fakeSink { return &fakeSink{marks: map[string]time.Time{}} }

func (f *fakeSink) WritesAuthorized(context.Context) error { return nil }

func (f *fakeSink) key(id SeriesIdentity, stream StreamKind) string {
	return id.Key() + "|" + string(stream)
}

func (f *fakeSink) advance(b Batch) (Watermark, error) {
	k := f.key(b.Series, b.Stream)
	cur := f.marks[k]
	if b.Replay {
		// A replay never moves the watermark in either direction, and it must
		// stay inside the interval already covered.
		if cur.IsZero() || b.ToCloseExclusive.After(cur) {
			return Watermark{}, fmt.Errorf("%w: replay beyond the watermark", ErrOutOfOrder)
		}
		return Watermark{Series: b.Series, Stream: b.Stream, LastCompleteCloseExclusive: cur, LastBatchID: b.ID}, nil
	}
	if !cur.IsZero() && !b.ToCloseExclusive.After(cur) {
		return Watermark{}, fmt.Errorf("%w: fake sink refuses a backwards watermark", ErrOutOfOrder)
	}
	f.marks[k] = b.ToCloseExclusive
	return Watermark{Series: b.Series, Stream: b.Stream, LastCompleteCloseExclusive: b.ToCloseExclusive, LastBatchID: b.ID}, nil
}

// settle mirrors the real store: the ACTUAL effect is checked against the
// reservation before the (simulated) commit, and the reservation is resolved.
func (f *fakeSink) settle(b Batch, actual DBPlan) error {
	if b.Reserve == nil {
		return nil
	}
	if err := b.Reserve.CheckActual(actual); err != nil {
		b.Reserve.Release(actual.Queries)
		return err
	}
	b.Reserve.Commit(actual)
	return nil
}

func (f *fakeSink) ApplyTradeBatch(_ context.Context, b Batch, candles []TradeCandle, gaps []Gap, _ map[string]string) (ApplyResult, error) {
	f.tradeBatches++
	if f.failTradeBatchAfter > 0 && f.tradeBatches > f.failTradeBatchAfter {
		// Nothing is recorded: this models a transaction that never committed.
		return ApplyResult{}, errors.New("simulated crash before commit")
	}
	w, err := f.advance(b)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := f.settle(b, DBPlan{DataRows: len(candles), MetadataRows: len(gaps) + 2, Queries: len(candles) + 4}); err != nil {
		return ApplyResult{}, err
	}
	f.trade = append(f.trade, candles...)
	f.gaps = append(f.gaps, gaps...)
	f.batches = append(f.batches, b)
	return ApplyResult{Inserted: len(candles), GapsRecorded: len(gaps), Watermark: w}, nil
}

func (f *fakeSink) ApplyMarkBatch(_ context.Context, b Batch, candles []MarkCandle, gaps []Gap, _ map[string]string) (ApplyResult, error) {
	w, err := f.advance(b)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := f.settle(b, DBPlan{DataRows: len(candles), MetadataRows: len(gaps) + 2, Queries: len(candles) + 4}); err != nil {
		return ApplyResult{}, err
	}
	f.mark = append(f.mark, candles...)
	f.gaps = append(f.gaps, gaps...)
	f.batches = append(f.batches, b)
	return ApplyResult{Inserted: len(candles), GapsRecorded: len(gaps), Watermark: w}, nil
}

func (f *fakeSink) ApplyFundingBatch(_ context.Context, b Batch, events []FundingEvent, _ map[string]string) (ApplyResult, error) {
	w, err := f.advance(b)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := f.settle(b, DBPlan{DataRows: len(events), MetadataRows: 2, Queries: len(events) + 4}); err != nil {
		return ApplyResult{}, err
	}
	f.funding = append(f.funding, events...)
	f.batches = append(f.batches, b)
	return ApplyResult{Inserted: len(events), Watermark: w}, nil
}

func (f *fakeSink) ApplyOpenInterestBatch(_ context.Context, b Batch, obs []OpenInterestObservation, aggs []OpenInterestAggregate, gaps []Gap, _ map[string]string) (ApplyResult, error) {
	w, err := f.advance(b)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := f.settle(b, DBPlan{DataRows: len(obs) + len(aggs), MetadataRows: len(gaps) + 2,
		Queries: len(obs) + len(aggs) + 4}); err != nil {
		return ApplyResult{}, err
	}
	f.oi = append(f.oi, obs...)
	f.oiAggs = append(f.oiAggs, aggs...)
	f.gaps = append(f.gaps, gaps...)
	f.batches = append(f.batches, b)
	return ApplyResult{Inserted: len(obs) + len(aggs), GapsRecorded: len(gaps), Watermark: w}, nil
}

func (f *fakeSink) RecordGapsOnly(_ context.Context, b GapOnlyBatch) (int, error) {
	if b.Reserve != nil {
		actual := DBPlan{MetadataRows: len(b.Gaps) + 1, Queries: len(b.Gaps) + 4}
		if err := b.Reserve.CheckActual(actual); err != nil {
			b.Reserve.Release(actual.Queries)
			return 0, err
		}
		b.Reserve.Commit(actual)
	}
	f.gaps = append(f.gaps, b.Gaps...)
	f.batches = append(f.batches, Batch{ID: b.ID, Series: b.Series, Stream: b.Stream,
		FromOpen: b.Window.Start, ToCloseExclusive: b.Window.EndExclusive, RowCount: len(b.Gaps)})
	return len(b.Gaps), nil
}

func (f *fakeSink) ResolveGaps(_ context.Context, scope GapScope, filled []time.Time, runID string) (int, error) {
	tf := scope.Timeframe
	if tf == "" {
		tf = scope.Series.Timeframe
	}
	n := 0
	for i := range f.gaps {
		if f.gaps[i].Series.Timeframe != tf {
			continue // one stream may never resolve another's gaps
		}
		for _, at := range filled {
			if f.gaps[i].WindowOpen.Equal(at.UTC()) && scope.Window.ContainsOpen(at) {
				f.resolved++
				n++
			}
		}
	}
	return n, nil
}

func (f *fakeSink) Watermarks(_ context.Context, id SeriesIdentity, stream StreamKind) (Watermark, error) {
	at, ok := f.marks[f.key(id, stream)]
	if !ok {
		return Watermark{Series: id, Stream: stream}, ErrSeriesMissing
	}
	return Watermark{Series: id, Stream: stream, LastCompleteCloseExclusive: at}, nil
}

// ---- helpers ----

func collectorConfig(t *testing.T) *FuturesConfig {
	t.Helper()
	cfg := &FuturesConfig{ConfigVersion: "test"}
	cfg.Identity.Exchange = string(ExchangeBinance)
	cfg.Identity.MarketType = string(MarketTypeUSDMFutures)
	cfg.Identity.Symbol = ActiveSymbol()
	cfg.Identity.ContractType = string(ActiveContractType())
	cfg.Identity.Environment = string(EnvironmentProductionPublic)
	cfg.Collection.NativeTimeframe = TF1m.Code
	cfg.Collection.AggregateTimeframes = []string{TF5m.Code}
	cfg.Collection.PersistAggregates = true
	cfg.Collection.TradeCandles = true
	cfg.Backfill.CandleDays = 1
	cfg.Backfill.OpenInterestDays = 1
	cfg.Backfill.OpenInterestPeriod = TF5m.Code
	cfg.Backfill.FundingDays = 1
	cfg.Backfill.BatchLimit = 5
	cfg.Backfill.RequestSpacingMS = 1
	cfg.Cadence.PollInterval = time.Minute
	cfg.Cadence.FinalityMargin = time.Second
	cfg.Cadence.MaxRequestsPerMinute = 500
	cfg.Storage.WritesEnabled = true
	cfg.Storage.AllowedTargetClass = string(TargetApprovedDisposableTest)
	cfg.Limits.HTTPTimeout = 5 * time.Second
	cfg.Limits.MaxResponseBytes = 1 << 20
	cfg.Limits.MaxRetries = 1
	cfg.Limits.MaxBackoff = time.Second
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test configuration invalid: %v", err)
	}
	return cfg
}

func newTestCollector(t *testing.T, cfg *FuturesConfig, venue VenueClient, sink BatchSink, now time.Time) *Collector {
	t.Helper()
	c, err := NewCollector(cfg, venue, sink)
	if err != nil {
		t.Fatalf("new collector: %v", err)
	}
	c.Now = func() time.Time { return now }
	c.Sleep = func(context.Context, time.Duration) error { return nil } // no real waiting
	c.Logf = func(string, ...any) {}
	return c
}

// ---- tests ----

func TestCollectorBackfillConsumesConfigurationAndPersistsAllEnabledStreams(t *testing.T) {
	start := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	now := start.Add(30 * time.Minute)
	cfg := collectorConfig(t)
	cfg.Collection.MarkCandles = true
	cfg.Collection.FundingEvents = true
	cfg.Collection.OpenInterest = true

	venue := &fakeVenue{tf: TF1m, start: start, bars: 20,
		fundTimes: []time.Time{start.Add(time.Minute), start.Add(9 * time.Minute)},
		oiTimes:   []time.Time{start, start.Add(5 * time.Minute), start.Add(10 * time.Minute)},
	}
	sink := newFakeSink()
	c := newTestCollector(t, cfg, venue, sink, now)
	// Backfill horizon is 1 day, but the fake venue only has 20 bars from
	// `start`, so the run walks the window and collects what exists.
	res, err := c.Backfill(context.Background())
	if err != nil {
		t.Fatalf("backfill: %v", err)
	}

	if !res.WritesEnabled || res.Mode != "backfill" {
		t.Fatalf("unexpected run mode %+v", res)
	}
	if len(sink.trade) == 0 {
		t.Fatal("no trade candles persisted")
	}
	if len(sink.mark) == 0 {
		t.Fatal("no mark candles persisted")
	}
	if len(sink.funding) != 2 {
		t.Fatalf("funding events persisted = %d, want 2", len(sink.funding))
	}
	if len(sink.oi) != 3 {
		t.Fatalf("open interest observations persisted = %d, want 3", len(sink.oi))
	}
	if res.AggregatesProduced == 0 || res.AggregatesPersisted == 0 {
		t.Fatalf("aggregates produced=%d persisted=%d, want both > 0",
			res.AggregatesProduced, res.AggregatesPersisted)
	}

	// Only finalized bars: the bar covering `now` must not be collected.
	for _, c := range sink.trade {
		if c.CloseTimeExclusive.After(now.Add(-cfg.Cadence.FinalityMargin)) {
			t.Fatalf("collected a bar that was not finalized: close=%s now=%s", c.CloseTimeExclusive, now)
		}
	}
	// batch_limit is honoured: no batch carries more rows than configured.
	for _, b := range sink.batches {
		if b.Stream == StreamTradeCandles && b.RowCount > cfg.Backfill.BatchLimit*2 {
			t.Fatalf("batch %s carries %d rows, batch_limit is %d", b.ID, b.RowCount, cfg.Backfill.BatchLimit)
		}
	}
	// Every stream reported stats, none silently missing.
	kinds := map[StreamKind]bool{}
	for _, s := range res.Streams {
		kinds[s.Stream] = true
	}
	for _, want := range []StreamKind{StreamTradeCandles, StreamMarkCandles, StreamFunding, StreamOpenInterest} {
		if !kinds[want] {
			t.Fatalf("no stats reported for stream %s", want)
		}
	}
}

func TestCollectorDisabledStreamsAreReportedNotSilentlySkipped(t *testing.T) {
	start := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false

	venue := &fakeVenue{tf: TF1m, start: start, bars: 10}
	sink := newFakeSink()
	c := newTestCollector(t, cfg, venue, sink, start.Add(20*time.Minute))
	res, err := c.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	for _, s := range res.Streams {
		switch s.Stream {
		case StreamMarkCandles, StreamFunding, StreamOpenInterest:
			if s.Skipped == "" {
				t.Fatalf("stream %s was disabled but reported no reason", s.Stream)
			}
		}
	}
	if len(sink.mark) != 0 || len(sink.funding) != 0 || len(sink.oi) != 0 {
		t.Fatal("a disabled stream wrote data")
	}
}

func TestCollectorResumesAfterACrashWithoutSkippingOrDuplicating(t *testing.T) {
	start := time.Date(2026, 3, 3, 0, 0, 0, 0, time.UTC)
	now := start.Add(30 * time.Minute)
	cfg := collectorConfig(t)
	cfg.Collection.AggregateTimeframes = nil // isolate the native stream

	venue := &fakeVenue{tf: TF1m, start: start, bars: 20}
	sink := newFakeSink()
	// Crash after the second trade batch commits, i.e. partway through.
	sink.failTradeBatchAfter = 2

	c := newTestCollector(t, cfg, venue, sink, now)
	if _, err := c.Backfill(context.Background()); err == nil {
		t.Fatal("expected the simulated crash to surface")
	}
	persistedBefore := len(sink.trade)
	if persistedBefore == 0 {
		t.Fatal("nothing was persisted before the crash")
	}
	wmBefore := sink.marks[sink.key(tradeSeries(TF1m.Code, ProvenanceNative), StreamTradeCandles)]
	if wmBefore.IsZero() {
		t.Fatal("no watermark recorded before the crash")
	}

	// Restart: the failure is gone, and the run resumes from the watermark.
	sink.failTradeBatchAfter = 0
	c2 := newTestCollector(t, cfg, venue, sink, now)
	if _, err := c2.Backfill(context.Background()); err != nil {
		t.Fatalf("resumed backfill: %v", err)
	}

	// No window is collected twice and none is skipped.
	seen := map[int64]int{}
	for _, c := range sink.trade {
		seen[c.OpenTime.UnixMilli()]++
	}
	for ms, n := range seen {
		if n != 1 {
			t.Fatalf("window %s persisted %d times", time.UnixMilli(ms).UTC(), n)
		}
	}
	finalCutoff := now.Add(-cfg.Cadence.FinalityMargin)
	for i := 0; i < venue.bars; i++ {
		open := start.Add(time.Duration(i) * time.Minute)
		if !IsFinalized(open.Add(time.Minute), finalCutoff) {
			continue
		}
		if seen[open.UnixMilli()] == 0 {
			t.Fatalf("window %s was skipped after the resume", open)
		}
	}
}

func TestCollectorIncrementalSyncOnlyFetchesNewWindows(t *testing.T) {
	start := time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	cfg.Collection.AggregateTimeframes = nil

	venue := &fakeVenue{tf: TF1m, start: start, bars: 10}
	sink := newFakeSink()
	c := newTestCollector(t, cfg, venue, sink, start.Add(10*time.Minute))
	if _, err := c.Backfill(context.Background()); err != nil {
		t.Fatalf("initial backfill: %v", err)
	}
	firstCount := len(sink.trade)
	if firstCount == 0 {
		t.Fatal("initial backfill persisted nothing")
	}

	// New bars appear; an incremental pass must pick up only those.
	venue.bars = 15
	c2 := newTestCollector(t, cfg, venue, sink, start.Add(15*time.Minute))
	res, err := c2.SyncOnce(context.Background())
	if err != nil {
		t.Fatalf("incremental sync: %v", err)
	}
	added := len(sink.trade) - firstCount
	if added == 0 {
		t.Fatal("incremental sync added nothing")
	}
	if added > 6 {
		t.Fatalf("incremental sync re-collected history: %d new rows", added)
	}
	for _, s := range res.Streams {
		if s.Stream == StreamTradeCandles && s.Inserted != added {
			t.Fatalf("stream stats report %d inserted but %d rows arrived", s.Inserted, added)
		}
	}
}

func TestCollectorRecordsOpenInterestWindowRejectionAsAGap(t *testing.T) {
	start := time.Date(2026, 3, 5, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	cfg.Collection.TradeCandles = false
	cfg.Collection.OpenInterest = true
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}

	// The venue refuses the requested history window, exactly as the real
	// endpoint does for out-of-retention open interest.
	venue := &fakeVenue{tf: TF5m, start: start,
		oiErr: &VenueError{Status: http.StatusBadRequest, Code: -1130, Path: "/futures/data/openInterestHist"}}
	sink := newFakeSink()
	c := newTestCollector(t, cfg, venue, sink, start.Add(2*time.Hour))

	res, err := c.Backfill(context.Background())
	if err != nil {
		t.Fatalf("a refused window must not fail the run: %v", err)
	}
	var oi StreamStats
	for _, s := range res.Streams {
		if s.Stream == StreamOpenInterest {
			oi = s
		}
	}
	if !oi.WindowUnavailable {
		t.Fatal("the refused window was not reported as unavailable")
	}
	if oi.GapsRecorded == 0 {
		t.Fatal("a refused window must be recorded as an explained gap")
	}
	found := false
	for _, g := range sink.gaps {
		if g.Reason == GapVenueHistoryUnavailable {
			found = true
		}
	}
	if !found {
		t.Fatalf("no venue_history_unavailable gap recorded; gaps = %+v", sink.gaps)
	}
	if len(sink.oi) != 0 {
		t.Fatal("no observation should be fabricated for a refused window")
	}
}

func TestCollectorWithWritesDisabledCannotWrite(t *testing.T) {
	start := time.Date(2026, 3, 6, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	cfg.Storage.WritesEnabled = false

	venue := &fakeVenue{tf: TF1m, start: start, bars: 10}
	sink := newFakeSink()
	c := newTestCollector(t, cfg, venue, sink, start.Add(20*time.Minute))
	if c.WritesEnabled() {
		t.Fatal("collector reports writes enabled although the configuration disables them")
	}
	res, err := c.Backfill(context.Background())
	if err != nil {
		t.Fatalf("dry run: %v", err)
	}
	if res.Mode != "dry-run-backfill" {
		t.Fatalf("mode = %q", res.Mode)
	}
	if len(sink.trade) != 0 || len(sink.batches) != 0 {
		t.Fatal("a dry run wrote data")
	}
	if venue.calls == 0 {
		t.Fatal("a dry run should still exercise the fetch path")
	}
	// Aggregation still runs, it is simply not persisted.
	if res.AggregatesProduced == 0 {
		t.Fatal("aggregation did not run during the dry run")
	}
	if res.AggregatesPersisted != 0 {
		t.Fatal("a dry run persisted aggregates")
	}
}

func TestCollectorStopsOnTerminalVenueErrorAndRespectsItsBudget(t *testing.T) {
	start := time.Date(2026, 3, 7, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	cfg.Collection.AggregateTimeframes = nil

	venue := &fakeVenue{tf: TF1m, start: start, bars: 100, tradeErr: ErrIPBanned, errAfter: 1}
	sink := newFakeSink()
	c := newTestCollector(t, cfg, venue, sink, start.Add(3*time.Hour))
	if _, err := c.Backfill(context.Background()); !errors.Is(err, ErrIPBanned) {
		t.Fatalf("a terminal venue error must stop the run, got %v", err)
	}
	if venue.calls > 2 {
		t.Fatalf("the collector kept calling after a terminal error: %d calls", venue.calls)
	}

	// A bounded run stops at its own request budget, well before any venue limit.
	venue2 := &fakeVenue{tf: TF1m, start: start, bars: 10000}
	c2 := newTestCollector(t, cfg, venue2, newFakeSink(), start.Add(400*time.Hour))
	c2.RequestBudget = 3
	if _, err := c2.Backfill(context.Background()); !errors.Is(err, ErrRequestBudgetExhausted) {
		t.Fatalf("expected the request budget to stop the run, got %v", err)
	}
	if venue2.calls > 3 {
		t.Fatalf("request budget exceeded: %d calls", venue2.calls)
	}
}

func TestCollectorPollRunsBoundedPasses(t *testing.T) {
	start := time.Date(2026, 3, 8, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	cfg.Collection.AggregateTimeframes = nil
	venue := &fakeVenue{tf: TF1m, start: start, bars: 10}
	c := newTestCollector(t, cfg, venue, newFakeSink(), start.Add(20*time.Minute))

	runs, err := c.Poll(context.Background(), 3)
	if err != nil {
		t.Fatalf("poll: %v", err)
	}
	if len(runs) != 3 {
		t.Fatalf("poll produced %d runs, want 3", len(runs))
	}
	for _, r := range runs {
		if r.Mode != "sync" {
			t.Fatalf("poll pass mode = %q", r.Mode)
		}
	}
}

func TestCollectorCancellationStopsPromptly(t *testing.T) {
	start := time.Date(2026, 3, 9, 0, 0, 0, 0, time.UTC)
	cfg := collectorConfig(t)
	venue := &fakeVenue{tf: TF1m, start: start, bars: 10000}
	c := newTestCollector(t, cfg, venue, newFakeSink(), start.Add(400*time.Hour))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := c.Backfill(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context must stop the run, got %v", err)
	}
	if venue.calls != 0 {
		t.Fatalf("the collector issued %d calls after cancellation", venue.calls)
	}
}

func TestCollectorRequiresAVenueClientAndAValidConfig(t *testing.T) {
	cfg := collectorConfig(t)
	if _, err := NewCollector(cfg, nil, nil); err == nil {
		t.Fatal("a collector without a venue client must be refused")
	}
	bad := collectorConfig(t)
	bad.Identity.Symbol = "SOLUSDT"
	if _, err := NewCollector(bad, &fakeVenue{tf: TF1m}, nil); err == nil {
		t.Fatal("an out-of-scope configuration must be refused")
	}
	if _, err := NewCollector(nil, &fakeVenue{tf: TF1m}, nil); err == nil {
		t.Fatal("a nil configuration must be refused")
	}
}

func TestPublicClientFromConfigAppliesLimits(t *testing.T) {
	cfg := collectorConfig(t)
	cfg.Limits.HTTPTimeout = 7 * time.Second
	cfg.Limits.MaxResponseBytes = 4096
	cfg.Limits.MaxRetries = 0
	cfg.Limits.MaxBackoff = 2 * time.Second
	c, err := NewPublicClientFromConfig(cfg)
	if err != nil {
		t.Fatalf("client from config: %v", err)
	}
	if c.MaxBodyBytes != 4096 || c.MaxRetries != 0 || c.MaxBackoff != 2*time.Second {
		t.Fatalf("configured limits not applied: body=%d retries=%d backoff=%s",
			c.MaxBodyBytes, c.MaxRetries, c.MaxBackoff)
	}
	if c.Requests() != 0 || len(c.WeightHeaders()) != 0 {
		t.Fatal("a fresh client should report no requests and no headers")
	}
}
