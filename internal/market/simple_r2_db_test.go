package market

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Local integration probes for correction round SIMPLE-REST/r2, against the
// Owner-approved disposable target ONLY
// (127.0.0.1:5433/qtrs_p4_test_disposable_r2).
//
// Several probes are ADOPTED from the independent Reviewer harness
// (simple-rest-r1-review/independent_properties_test.go); their assertions are
// replicated unchanged and extended where r2 demands a stronger property. The
// venue is a scripted in-process fake, so no public venue call happens. The
// opener asserts the already-applied 0004 READ-ONLY, this run's fixture span is
// pre-checked empty, and cleanup removes only this run's own rows.

// simpleScriptedVenue returns EXACTLY the records it was given, without
// filtering them against the requested range. That is deliberate: a venue that
// answers with rows outside the requested bounds is precisely the case the
// write boundary must catch (review finding SRT-02).
type simpleScriptedVenue struct {
	trade   []TradeCandle
	mark    []MarkCandle
	funding []FundingEvent
	oi      []OpenInterestObservation

	tradeErr error
	markErr  error
	fundErr  error
	oiErr    error

	calls int
}

func (v *simpleScriptedVenue) TradeKlines(_ context.Context, _ Timeframe, _, _ int64, _ int) ([]TradeCandle, error) {
	v.calls++
	return v.trade, v.tradeErr
}

func (v *simpleScriptedVenue) MarkPriceKlines(_ context.Context, _ Timeframe, _, _ int64, _ int) ([]MarkCandle, error) {
	v.calls++
	return v.mark, v.markErr
}

func (v *simpleScriptedVenue) FundingRates(_ context.Context, _, _ int64, _ int) ([]FundingEvent, error) {
	v.calls++
	return v.funding, v.fundErr
}

func (v *simpleScriptedVenue) OpenInterestHist(_ context.Context, _ string, _, _ int64, _ int) ([]OpenInterestObservation, error) {
	v.calls++
	return v.oi, v.oiErr
}

func (v *simpleScriptedVenue) WeightHeaders() map[string]string { return map[string]string{} }

func (v *simpleScriptedVenue) Requests() int { return v.calls }

func simpleTemporal(at time.Time) Temporal {
	return Temporal{
		SourceEventTime: at, ObservedAt: at.Add(time.Second),
		IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second),
	}
}

func simpleTradeAt(id SeriesIdentity, at time.Time, tf Timeframe) TradeCandle {
	return TradeCandle{
		Series: id, OpenTime: at, CloseTimeExclusive: at.Add(tf.Duration),
		Open: MustParseDec("60000.10"), High: MustParseDec("60000.90"),
		Low: MustParseDec("60000.00"), Close: MustParseDec("60000.25"),
		BaseVolume: MustParseDec("1.5"), QuoteVolume: MustParseDec("90000.0"),
		TradeCount: 10, TakerBuyBase: MustParseDec("0.7"), TakerBuyQuote: MustParseDec("42000.0"),
		IsFinal: true, SourcePayloadSHA: "probe-trade", Temporal: simpleTemporal(at),
	}
}

func simpleMarkAt(id SeriesIdentity, at time.Time, tf Timeframe) MarkCandle {
	return MarkCandle{
		Series: id, OpenTime: at, CloseTimeExclusive: at.Add(tf.Duration),
		Open: MustParseDec("60100.10"), High: MustParseDec("60100.90"),
		Low: MustParseDec("60100.00"), Close: MustParseDec("60100.25"),
		IsFinal: true, SourcePayloadSHA: "probe-mark", Temporal: simpleTemporal(at),
	}
}

func simpleFundingAt(at time.Time, rate string) FundingEvent {
	mark := MustParseDec("60000.0")
	return FundingEvent{
		Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures, ContractType: ActiveContractType(),
		Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
		Settlement: FundingSettled, FundingTime: at, FundingRate: MustParseDec(rate),
		MarkPrice: &mark, SourcePayloadSHA: "probe-funding", Temporal: simpleTemporal(at),
	}
}

func simpleOIAt(at time.Time, period, base string) OpenInterestObservation {
	v := MustParseDec(base)
	return OpenInterestObservation{
		Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures, ContractType: ActiveContractType(),
		Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
		Period: period, ObservedEventAt: at, OpenInterestBase: &v, Unit: OIUnitBaseContracts,
		SourcePayloadSHA: "probe-oi", Temporal: simpleTemporal(at),
	}
}

// simpleOnly narrows a configuration to ONE stream, exactly as the Reviewer
// harness does, so a probe observes nothing but the behaviour under test.
func simpleOnly(c *SimpleBackfillConfig, stream StreamKind) {
	c.Streams.Trade1m = stream == StreamTradeCandles
	c.Streams.Mark1m = stream == StreamMarkCandles
	c.Streams.Funding = stream == StreamFunding
	c.Streams.OpenInterest = stream == StreamOpenInterest
	c.Aggregation.PersistAggregates = false
	c.Aggregation.Timeframes = nil
	c.Limits.MinRequestSpacing = 0
}

func simpleProbeCleanup(t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
}

// --- SRT-02: nothing outside the explicit window is ever persisted --------

// TestAdoptedReviewerSimpleSeriesCannotEscapeExplicitWindow adopts the
// Reviewer's funding and open-interest escape probes and extends them to the
// trade and mark series and to the derived metadata, as r2 requires.
func TestAdoptedReviewerSimpleSeriesCannotEscapeExplicitWindow(t *testing.T) {
	t.Run("funding before from", func(t *testing.T) {
		ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
			simpleOnly(c, StreamFunding)
		})
		simpleProbeCleanup(t, pool)
		w := simpleFixtureWindow(t, 80)
		at := w.Start.Add(-time.Minute)
		eng := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{funding: []FundingEvent{simpleFundingAt(at, "0.0001")}})
		reports, err := eng.Execute(ctx, sess)
		if err != nil {
			t.Fatalf("an out-of-window source row must be discarded, not fail the run: %v", err)
		}
		if n := countIn(ctx, t, pool,
			`SELECT count(*) FROM market_funding_events WHERE funding_time_utc=$1`, at); n > 0 {
			t.Fatalf("persisted %d funding event(s) before explicit [from,to)", n)
		}
		if reports[0].Admission.OutOfWindow != 1 {
			t.Fatalf("the discard was not reported: %+v", reports[0].Admission)
		}
	})

	t.Run("open interest after to", func(t *testing.T) {
		ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
			simpleOnly(c, StreamOpenInterest)
		})
		simpleProbeCleanup(t, pool)
		w := simpleFixtureWindow(t, 88)
		at := w.EndExclusive.Add(5 * time.Minute)
		eng := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{oi: []OpenInterestObservation{
			simpleOIAt(at, "5m", "1000.0"),
		}})
		if _, err := eng.Execute(ctx, sess); err != nil {
			t.Fatalf("an out-of-window source row must be discarded, not fail the run: %v", err)
		}
		if n := countIn(ctx, t, pool,
			`SELECT count(*) FROM market_open_interest_observations WHERE observed_event_at_utc=$1`, at); n > 0 {
			t.Fatalf("persisted %d OI observation(s) after explicit [from,to)", n)
		}
	})

	t.Run("trade before from and mark after to", func(t *testing.T) {
		ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
			simpleOnly(c, StreamTradeCandles)
			c.Streams.Mark1m = true
		})
		simpleProbeCleanup(t, pool)
		w := simpleFixtureWindow(t, 96)
		tradeID, err := cfg.SeriesFor(SeriesKindTrade, "1m", ProvenanceNative)
		if err != nil {
			t.Fatal(err)
		}
		markID, err := cfg.SeriesFor(SeriesKindMark, "1m", ProvenanceNative)
		if err != nil {
			t.Fatal(err)
		}
		before := w.Start.Add(-time.Minute)
		after := w.EndExclusive
		eng := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{
			trade: []TradeCandle{simpleTradeAt(tradeID, before, TF1m), simpleTradeAt(tradeID, w.Start, TF1m)},
			mark:  []MarkCandle{simpleMarkAt(markID, after, TF1m), simpleMarkAt(markID, w.Start, TF1m)},
		})
		if _, err := eng.Execute(ctx, sess); err != nil {
			t.Fatalf("execute: %v", err)
		}
		if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id=c.series_id
WHERE s.timeframe='1m' AND c.open_time_utc=$1`, before); n > 0 {
			t.Fatalf("persisted %d trade candle(s) before explicit [from,to)", n)
		}
		if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_mark_candles c JOIN market_series s ON s.series_id=c.series_id
WHERE s.timeframe='1m' AND c.open_time_utc=$1`, after); n > 0 {
			t.Fatalf("persisted %d mark candle(s) at or after the exclusive end", n)
		}
		// Derived metadata must not escape either: no audit row and no
		// checkpoint may claim a bound outside the explicit window.
		if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_ingest_batches
WHERE batch_id LIKE 'simple-%' AND (from_open_utc < $1 OR to_close_exclusive_utc > $2)`,
			w.Start, w.EndExclusive); n > 0 {
			t.Fatalf("%d batch audit row(s) record a window outside [from,to)", n)
		}
		if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_sync_watermarks
WHERE last_complete_close_exclusive_utc > $1 AND last_complete_close_exclusive_utc <= $2`,
			w.EndExclusive, w.EndExclusive.Add(240*time.Hour)); n > 0 {
			t.Fatalf("%d checkpoint(s) moved past the exclusive window end", n)
		}
	})
}

// --- SRT-02/03: duplicate periods are not coverage ------------------------

// TestAdoptedReviewerSimpleDuplicateOIIsNotCompleteCoverage adopts the
// Reviewer's probe and adds the stored-row and gap-row consequences.
func TestAdoptedReviewerSimpleDuplicateOIIsNotCompleteCoverage(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamOpenInterest)
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 104)
	venue := &simpleScriptedVenue{}
	for i := 0; i < 48; i++ {
		venue.oi = append(venue.oi, simpleOIAt(w.Start, "5m", "1000.0"))
	}
	eng := newSimpleEngine(t, cfg, w, venue)
	reports, err := eng.Execute(ctx, sess)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	stored := countIn(ctx, t, pool, `
SELECT count(*) FROM market_open_interest_observations
WHERE observed_event_at_utc >= $1 AND observed_event_at_utc < $2`, w.Start, w.EndExclusive)
	if reports[0].Coverage == "COMPLETE" {
		t.Fatalf("coverage=%s present=%d expected=%d but only %d unique observations persisted",
			reports[0].Coverage, reports[0].Present, reports[0].ExpectedWindows, stored)
	}
	if stored != 1 {
		t.Fatalf("stored %d observations from 48 copies of one timestamp", stored)
	}
	if reports[0].Present != 1 || reports[0].MissingWindows != 47 {
		t.Fatalf("report = present %d missing %d, want 1 and 47", reports[0].Present, reports[0].MissingWindows)
	}
	unresolved := countIn(ctx, t, pool, `
SELECT count(*) FROM market_gaps
WHERE window_open_utc >= $1 AND window_open_utc < $2 AND resolved_at_utc IS NULL`, w.Start, w.EndExclusive)
	if unresolved != 47 {
		t.Fatalf("%d unresolved gap row(s), want 47 truthful period-level gaps", unresolved)
	}
}

// --- SRT-03: a partial repair resolves only what it supplied -------------

// TestAdoptedReviewerSimplePartialOIRepairCannotResolveWholeRefusedSpan
// adopts the Reviewer's probe and adds the exact counts plus the complete
// repair case.
func TestAdoptedReviewerSimplePartialOIRepairCannotResolveWholeRefusedSpan(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamOpenInterest)
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 112)

	refused := &simpleScriptedVenue{oiErr: &VenueError{Status: 400, Code: -1130}}
	if _, err := newSimpleEngine(t, cfg, w, refused).Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	gaps := countIn(ctx, t, pool, `
SELECT count(*) FROM market_gaps
WHERE window_open_utc >= $1 AND window_open_utc < $2 AND resolved_at_utc IS NULL`, w.Start, w.EndExclusive)
	if gaps != 48 {
		t.Fatalf("a refused 48-period span recorded %d gap row(s), want 48", gaps)
	}

	one := &simpleScriptedVenue{oi: []OpenInterestObservation{simpleOIAt(w.Start, "5m", "1000.0")}}
	r, err := newSimpleEngine(t, cfg, w, one).Execute(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	unresolved := countIn(ctx, t, pool, `
SELECT count(*) FROM market_gaps
WHERE window_open_utc >= $1 AND window_open_utc < $2 AND resolved_at_utc IS NULL`, w.Start, w.EndExclusive)
	if unresolved == 0 {
		t.Fatalf("all refused-span gaps resolved after only %d/%d OI periods repaired; missing=%d",
			r[0].Present, r[0].ExpectedWindows, r[0].MissingWindows)
	}
	// Exactly the 47 periods this repair did NOT supply remain open. A period
	// can carry one row per distinct reason (a venue refusal and a later
	// ordinary absence are different observations), so the meaningful count is
	// the number of distinct unresolved period windows.
	openWindows := countIn(ctx, t, pool, `
SELECT count(DISTINCT window_open_utc) FROM market_gaps
WHERE window_open_utc >= $1 AND window_open_utc < $2 AND resolved_at_utc IS NULL`, w.Start, w.EndExclusive)
	if openWindows != 47 {
		t.Fatalf("%d distinct unresolved period window(s) after a 1/48 repair, want 47", openWindows)
	}
	if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_gaps WHERE window_open_utc=$1 AND resolved_at_utc IS NULL`, w.Start); n != 0 {
		t.Fatalf("the repaired period still has %d unresolved gap row(s)", n)
	}
	// No gap row is ever deleted: the resolved one is still there, marked.
	total := countIn(ctx, t, pool, `
SELECT count(*) FROM market_gaps WHERE window_open_utc >= $1 AND window_open_utc < $2`,
		w.Start, w.EndExclusive)
	if total < 48 {
		t.Fatalf("gap history shrank to %d rows; history must be preserved", total)
	}

	// A complete repair resolves every period properly, with no false proof
	// from another stream.
	full := &simpleScriptedVenue{}
	for at := w.Start; at.Before(w.EndExclusive); at = at.Add(5 * time.Minute) {
		full.oi = append(full.oi, simpleOIAt(at, "5m", "1000.0"))
	}
	rep, err := newSimpleEngine(t, cfg, w, full).Execute(ctx, sess)
	if err != nil {
		t.Fatal(err)
	}
	if rep[0].Coverage != "COMPLETE" || rep[0].Present != 48 {
		t.Fatalf("after a full repair coverage=%s present=%d", rep[0].Coverage, rep[0].Present)
	}
	stillOpen := countIn(ctx, t, pool, `
SELECT count(*) FROM market_gaps
WHERE window_open_utc >= $1 AND window_open_utc < $2 AND resolved_at_utc IS NULL`, w.Start, w.EndExclusive)
	if stillOpen != 0 {
		t.Fatalf("%d gap row(s) remain unresolved after a complete OI repair", stillOpen)
	}
}

// --- SRT-04: identity conflict is not an unchanged duplicate -------------

// TestAdoptedReviewerSimpleChangedFundingIsNotAnUnchangedDuplicate adopts the
// Reviewer's probe and adds the identical-rerun NO-OP and the stored revision.
func TestAdoptedReviewerSimpleChangedFundingIsNotAnUnchangedDuplicate(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamFunding)
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 120)
	at := w.Start.Add(time.Hour)

	first := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{funding: []FundingEvent{simpleFundingAt(at, "0.0001")}})
	if _, err := first.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if first.Totals().NewRecords != 1 {
		t.Fatalf("first run stored %d new record(s), want 1", first.Totals().NewRecords)
	}

	// An identical rerun is a NO-OP.
	same := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{funding: []FundingEvent{simpleFundingAt(at, "0.0001")}})
	if _, err := same.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if same.Totals().Duplicates != 1 || same.Totals().NewRecords != 0 || same.Totals().Corrections != 0 {
		t.Fatalf("identical rerun totals = %+v", same.Totals())
	}

	// A CHANGED settled value is a correction, never an unchanged duplicate.
	changed := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{funding: []FundingEvent{simpleFundingAt(at, "0.0002")}})
	if _, err := changed.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if changed.Totals().Duplicates > 0 && changed.Totals().Capped() == 0 {
		t.Fatal("changed settled funding rate silently classified unchanged duplicate; no correction or explicit refusal")
	}
	if changed.Totals().Corrections != 1 {
		t.Fatalf("changed funding totals = %+v, want exactly one correction", changed.Totals())
	}
	var current string
	if err := pool.QueryRow(ctx, `
SELECT funding_rate::text FROM market_funding_events
WHERE funding_time_utc=$1 AND superseded_at_utc IS NULL`, at).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if !sameDec(current, MustParseDec("0.0002")) {
		t.Fatalf("current funding rate = %s, want the corrected 0.0002", current)
	}
	// History is preserved: the old revision is superseded, not overwritten.
	superseded := countIn(ctx, t, pool, `
SELECT count(*) FROM market_funding_events WHERE funding_time_utc=$1 AND superseded_at_utc IS NOT NULL`, at)
	if superseded != 1 {
		t.Fatalf("%d superseded funding revision(s), want 1 preserved", superseded)
	}
}

func TestSimpleChangedOpenInterestObservationBecomesARevision(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamOpenInterest)
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 128)
	at := w.Start

	first := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{oi: []OpenInterestObservation{simpleOIAt(at, "5m", "1000.0")}})
	if _, err := first.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	same := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{oi: []OpenInterestObservation{simpleOIAt(at, "5m", "1000.0")}})
	if _, err := same.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if same.Totals().Duplicates != 1 || same.Totals().Corrections != 0 {
		t.Fatalf("identical rerun totals = %+v", same.Totals())
	}
	changed := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{oi: []OpenInterestObservation{simpleOIAt(at, "5m", "2000.0")}})
	if _, err := changed.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	if changed.Totals().Corrections != 1 || changed.Totals().Duplicates != 0 {
		t.Fatalf("changed observation totals = %+v, want one correction and no duplicate", changed.Totals())
	}
	var current string
	if err := pool.QueryRow(ctx, `
SELECT open_interest_base::text FROM market_open_interest_observations
WHERE observed_event_at_utc=$1 AND superseded_at_utc IS NULL`, at).Scan(&current); err != nil {
		t.Fatal(err)
	}
	if !sameDec(current, MustParseDec("2000.0")) {
		t.Fatalf("current observation = %s, want 2000.0", current)
	}
	if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_open_interest_observations
WHERE observed_event_at_utc=$1 AND superseded_at_utc IS NOT NULL`, at); n != 1 {
		t.Fatalf("%d superseded observation(s), want 1 preserved", n)
	}
}

// TestSimpleChangedOIAggregateFailsClosedAsUnsupported proves the disclosed
// capability limit: market_open_interest_aggregates has NO revision column, so
// a changed derived value is refused with a typed error instead of being
// overwritten or counted as an unchanged duplicate. No migration is created
// and 0004 is not modified.
func TestSimpleChangedOIAggregateFailsClosedAsUnsupported(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamOpenInterest)
		c.Aggregation.PersistAggregates = true
		c.Aggregation.Timeframes = []string{"5m"}
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 136)
	at := w.Start

	first := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{oi: []OpenInterestObservation{simpleOIAt(at, "5m", "1000.0")}})
	if _, err := first.Execute(ctx, sess); err != nil {
		t.Fatal(err)
	}
	beforeAgg := countIn(ctx, t, pool, `
SELECT count(*) FROM market_open_interest_aggregates WHERE window_open_utc=$1`, at)
	if beforeAgg != 1 {
		t.Fatalf("first run stored %d aggregate row(s), want 1", beforeAgg)
	}

	changed := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{oi: []OpenInterestObservation{simpleOIAt(at, "5m", "2000.0")}})
	_, err := changed.Execute(ctx, sess)
	if !errors.Is(err, ErrSourceChangedUnsupported) {
		t.Fatalf("error = %v, want ErrSourceChangedUnsupported", err)
	}
	// Nothing was overwritten, and the refused batch is atomic: the aggregate
	// still holds its original value and no second row appeared.
	var stored string
	var rows int
	if err := pool.QueryRow(ctx, `
SELECT count(*), max(first_value::text) FROM market_open_interest_aggregates WHERE window_open_utc=$1`,
		at).Scan(&rows, &stored); err != nil {
		t.Fatal(err)
	}
	if rows != 1 || !sameDec(stored, MustParseDec("1000.0")) {
		t.Fatalf("aggregate rows=%d value=%s: the stored derived value must be untouched", rows, stored)
	}
	if changed.Totals().Duplicates > 0 {
		t.Fatalf("a changed derived aggregate was counted as a duplicate: %+v", changed.Totals())
	}
	// The observation revision from the same run is kept: the refusal is
	// per-batch, and earlier committed batches are never rolled back.
	if n := countIn(ctx, t, pool, `
SELECT count(*) FROM market_open_interest_observations WHERE observed_event_at_utc=$1`, at); n != 2 {
		t.Fatalf("%d observation rows, want the original plus its revision", n)
	}
}

// --- SRT-05: a sub-millisecond bound never disables the timeout ----------

// TestAdoptedReviewerSimpleSubMillisecondStatementBoundCannotDisableTimeout is
// the Reviewer's probe, extended with the exact rendered bound.
func TestAdoptedReviewerSimpleSubMillisecondStatementBoundCannotDisableTimeout(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamTradeCandles)
		c.Limits.StatementTimeout = 500 * time.Microsecond
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 144)
	id, err := cfg.SeriesFor(SeriesKindTrade, "1m", ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	eng := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{
		trade: []TradeCandle{simpleTradeAt(id, w.Start, TF1m)},
	})
	var shown string
	var elapsed time.Duration
	eng.txProbe = func(qctx context.Context, tx pgx.Tx) error {
		if err := tx.QueryRow(qctx, `SHOW statement_timeout`).Scan(&shown); err != nil {
			return err
		}
		start := time.Now()
		_, err := tx.Exec(qctx, `SELECT pg_sleep(0.03)`)
		elapsed = time.Since(start)
		if err != nil {
			return err
		}
		return errors.New("probe stops its own transaction after observing the timeout")
	}
	_, _ = eng.Execute(ctx, sess)
	if shown == "0" && elapsed > cfg.Limits.StatementTimeout {
		t.Fatalf("accepted positive timeout=%s became SET LOCAL statement_timeout=%s; statement ran %s",
			cfg.Limits.StatementTimeout, shown, elapsed)
	}
	if shown != "" && shown != "1ms" {
		t.Fatalf("SET LOCAL statement_timeout rendered as %q, want the conservative round-up 1ms", shown)
	}
}

// TestSimpleRowIterationIsBoundedByAClientDeadline proves the client deadline
// covers the WHOLE operation including row iteration and Scan, so a blocking
// read cannot hang past the bound even if the server never answers.
func TestSimpleRowIterationIsBoundedByAClientDeadline(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		simpleOnly(c, StreamTradeCandles)
		c.Limits.StatementTimeout = 150 * time.Millisecond
	})
	simpleProbeCleanup(t, pool)
	w := simpleFixtureWindow(t, 152)
	id, err := cfg.SeriesFor(SeriesKindTrade, "1m", ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	eng := newSimpleEngine(t, cfg, w, &simpleScriptedVenue{
		trade: []TradeCandle{simpleTradeAt(id, w.Start, TF1m)},
	})
	var probeErr error
	var took time.Duration
	eng.txProbe = func(qctx context.Context, tx pgx.Tx) error {
		start := time.Now()
		rows, err := tx.Query(qctx, `SELECT pg_sleep(5)`)
		if err == nil {
			// The deadline must also apply while the rows are iterated.
			for rows.Next() {
			}
			err = rows.Err()
			rows.Close()
		}
		took, probeErr = time.Since(start), err
		return errors.New("probe stops its own transaction")
	}
	_, _ = eng.Execute(ctx, sess)
	if probeErr == nil {
		t.Fatal("a 5s statement finished inside a 150ms bound")
	}
	if took > 3*time.Second {
		t.Fatalf("the blocking read took %s; it was not bounded", took)
	}
}
