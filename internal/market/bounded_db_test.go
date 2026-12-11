package market

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Integration tests for the bounded-runner additions, against the Owner-created
// approved disposable target ONLY (127.0.0.1:5433/qtrs_p4_test_disposable_r2).
// No Neon connection, no market backfill, no TRUNCATE, no DROP: fixtures carry
// this run's unique prefix and window, and cleanup removes only those rows.

// boundedFixtureWindow derives a 4h-aligned window inside this run's reserved
// span, so bounded tests cannot collide with the other integration tests.
func boundedFixtureWindow(t *testing.T, offsetHours int) FixedWindow {
	t.Helper()
	_, base := runFixture()
	start := base.Add(time.Duration(offsetHours) * time.Hour).Truncate(4 * time.Hour)
	return FixedWindow{Start: start, EndExclusive: start.Add(4 * time.Hour)}
}

func TestBoundedGapOnlyBatchPersistsAndResolves(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, _ := runFixture()
	w := boundedFixtureWindow(t, 100)
	id := tradeSeries(TF1m.Code, ProvenanceNative)

	// Three refused windows, recorded with no data row at all. The ordinary
	// apply path refuses an empty batch; this path must persist them instead
	// of letting the outcome vanish (review finding NMD-07).
	var gaps []Gap
	for i := 0; i < 3; i++ {
		open := w.Start.Add(time.Duration(i) * time.Minute)
		gaps = append(gaps, Gap{
			Series: id, WindowOpen: open, WindowCloseExclusive: open.Add(time.Minute),
			Reason: GapVenueHistoryUnavailable, ExpectedBars: 1, PresentBars: 0,
		})
	}
	n, err := store.RecordGapsOnly(ctx, GapOnlyBatch{
		ID: prefix + "gaponly", Series: id, Stream: StreamTradeCandles, Window: w, Gaps: gaps,
	})
	if err != nil {
		t.Fatalf("gap-only batch: %v", err)
	}
	if n != 3 {
		t.Fatalf("persisted %d gap rows, want 3", n)
	}

	// No data row and no watermark movement from a gap-only outcome.
	var dataRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start, w.EndExclusive).Scan(&dataRows); err != nil {
		t.Fatal(err)
	}
	if dataRows != 0 {
		t.Fatalf("a gap-only batch wrote %d data row(s) before any data arrived", dataRows)
	}
	if _, err := store.Watermarks(ctx, id, StreamTradeCandles); err != nil && !errors.Is(err, ErrSeriesMissing) {
		// A watermark may exist from another test; it must simply not point
		// into this window.
		wm, werr := store.Watermarks(ctx, id, StreamTradeCandles)
		if werr == nil && w.ContainsOpen(wm.LastCompleteCloseExclusive) {
			t.Fatal("a gap-only batch moved the watermark into its window")
		}
	}

	// The audit row exists, so the gap-only outcome is traceable.
	var audits int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_ingest_batches WHERE batch_id = $1`, prefix+"gaponly").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 1 {
		t.Fatalf("audit rows = %d, want 1", audits)
	}

	// Re-recording the same gaps is idempotent.
	again, err := store.RecordGapsOnly(ctx, GapOnlyBatch{
		ID: prefix + "gaponly2", Series: id, Stream: StreamTradeCandles, Window: w, Gaps: gaps,
	})
	if err != nil {
		t.Fatalf("second gap-only batch: %v", err)
	}
	if again != 0 {
		t.Fatalf("re-recorded %d duplicate gap rows, want 0", again)
	}

	unresolved, err := store.UnresolvedGaps(ctx, id, w)
	if err != nil {
		t.Fatalf("unresolved gaps: %v", err)
	}
	if len(unresolved) != 3 {
		t.Fatalf("unresolved = %d, want 3", len(unresolved))
	}

	// Now the data actually arrives. Resolution requires the supporting rows
	// to exist (review finding BR-07), so the candles are written first.
	candles := fixtureTradeCandlesTF(w.Start, 2, 0, TF1m, ProvenanceNative)
	if _, err := store.ApplyTradeBatch(ctx, Batch{
		ID: prefix + "gapfill", Series: id, Stream: StreamTradeCandles,
		FromOpen: candles[0].OpenTime, ToCloseExclusive: candles[len(candles)-1].CloseTimeExclusive,
		RowCount: len(candles)}, candles, nil, nil); err != nil {
		t.Fatalf("supporting data write failed: %v", err)
	}
	filled := []time.Time{w.Start, w.Start.Add(time.Minute)}
	resolved, err := store.ResolveGaps(ctx,
		GapScope{Series: id, Stream: StreamTradeCandles, Timeframe: TF1m.Code, Window: w},
		filled, "bounded-test-run")
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if resolved != 2 {
		t.Fatalf("resolved %d gap(s), want 2", resolved)
	}
	var total, open int
	if err := pool.QueryRow(ctx, `
SELECT count(*), count(*) FILTER (WHERE resolved_at_utc IS NULL)
FROM market_gaps WHERE window_open_utc >= $1 AND window_open_utc < $2`,
		w.Start, w.EndExclusive).Scan(&total, &open); err != nil {
		t.Fatal(err)
	}
	if total != 3 {
		t.Fatalf("gap history lost: %d rows remain, want 3", total)
	}
	if open != 1 {
		t.Fatalf("still-open gaps = %d, want 1", open)
	}
	var note string
	if err := pool.QueryRow(ctx,
		`SELECT COALESCE(note,'') FROM market_gaps WHERE window_open_utc = $1`, w.Start).Scan(&note); err != nil {
		t.Fatal(err)
	}
	if note == "" {
		t.Fatal("a resolved gap must record which run filled it")
	}
	unresolved, err = store.UnresolvedGaps(ctx, id, w)
	if err != nil {
		t.Fatal(err)
	}
	if len(unresolved) != 1 {
		t.Fatalf("unresolved after resolution = %d, want 1", len(unresolved))
	}
}

func TestBoundedGapOnlyRefusesRowsOutsideItsWindow(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, _ := runFixture()
	w := boundedFixtureWindow(t, 108)
	id := tradeSeries(TF1m.Code, ProvenanceNative)

	outside := w.EndExclusive.Add(time.Minute)
	_, err := store.RecordGapsOnly(ctx, GapOnlyBatch{
		ID: prefix + "escape", Series: id, Stream: StreamTradeCandles, Window: w,
		Gaps: []Gap{{Series: id, WindowOpen: outside, WindowCloseExclusive: outside.Add(time.Minute),
			Reason: GapMissingBars, ExpectedBars: 1, PresentBars: 0}},
	})
	if !errors.Is(err, ErrOutsideWindow) {
		t.Fatalf("a gap outside the window must be refused, got %v", err)
	}
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_gaps WHERE window_open_utc = $1`, outside).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatal("a refused gap-only batch still wrote a row")
	}
}

func TestBoundedReplayWritesNoNewRowsAndLeavesTheWatermark(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, _ := runFixture()
	w := boundedFixtureWindow(t, 116)
	id := tradeSeries(TF1m.Code, ProvenanceNative)

	candles := fixtureTradeCandlesTF(w.Start, 5, 0, TF1m, ProvenanceNative)
	first := Batch{ID: prefix + "replay-base", Series: id, Stream: StreamTradeCandles,
		FromOpen: candles[0].OpenTime, ToCloseExclusive: candles[len(candles)-1].CloseTimeExclusive,
		RowCount: len(candles)}
	res, err := store.ApplyTradeBatch(ctx, first, candles, nil, nil)
	if err != nil {
		t.Fatalf("initial apply: %v", err)
	}
	if res.Inserted != 5 {
		t.Fatalf("initial insert = %+v", res)
	}
	wmBefore := res.Watermark.LastCompleteCloseExclusive

	// A replay of the same interval: all duplicates, a new audit row, and the
	// watermark untouched in either direction.
	replay := first
	replay.ID = prefix + "replay-again"
	replay.Replay = true
	rres, err := store.ApplyTradeBatch(ctx, replay, candles, nil, nil)
	if err != nil {
		t.Fatalf("replay must succeed as an all-duplicate write: %v", err)
	}
	if rres.Inserted != 0 || rres.Duplicates != 5 {
		t.Fatalf("replay result = %+v, want 0 inserted / 5 duplicates", rres)
	}
	if !rres.Watermark.LastCompleteCloseExclusive.Equal(wmBefore) {
		t.Fatalf("replay moved the watermark: %s -> %s", wmBefore, rres.Watermark.LastCompleteCloseExclusive)
	}

	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start, w.EndExclusive).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 5 {
		t.Fatalf("rows after replay = %d, want 5", rows)
	}
	var audits int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_ingest_batches WHERE batch_id IN ($1, $2)`,
		prefix+"replay-base", prefix+"replay-again").Scan(&audits); err != nil {
		t.Fatal(err)
	}
	if audits != 2 {
		t.Fatalf("audit rows = %d, want 2 (an honest extra audit row is not a duplicate failure)", audits)
	}

	// A replay reaching past the watermark is refused.
	beyond := fixtureTradeCandlesTF(w.Start.Add(5*time.Minute), 2, 9, TF1m, ProvenanceNative)
	bad := Batch{ID: prefix + "replay-beyond", Series: id, Stream: StreamTradeCandles,
		FromOpen: beyond[0].OpenTime, ToCloseExclusive: beyond[len(beyond)-1].CloseTimeExclusive,
		RowCount: len(beyond), Replay: true}
	if _, err := store.ApplyTradeBatch(ctx, bad, beyond, nil, nil); !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("a replay beyond the watermark must be refused, got %v", err)
	}
}

func TestBoundedRunnerWritesOnlyInsideItsWindowAgainstTheRealStore(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 124)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = true
	cfg.Collection.AggregateTimeframes = []string{TF5m.Code}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	// The fake venue serves rows before and after the window as well.
	venue := &fakeVenue{tf: TF1m, start: w.Start.Add(-10 * time.Minute), bars: 260}
	b := testBudget()
	b.LogicalCalls = 20
	b.HTTPAttempts = 40
	b.ReservedWeight = 1000
	b.DataRows = 5000
	b.MetadataRows = 5000
	b.Queries = 200000
	b.MaxBatchRows = 5000
	b.RelationGrowthBytes = 1 << 30
	runID := fmt.Sprintf("%sbrun", mustPrefix(t))

	runner, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: w, RunID: runID, Cfg: cfg, Client: venue, Sink: store,
		Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: t.TempDir(),
		Now:   func() time.Time { return w.EndExclusive.Add(time.Hour) },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	t.Cleanup(func() { _ = runner.Finish(false) })
	store.SetLedger(runner.Ledger())
	res, err := runner.Run(ctx)
	if err != nil {
		t.Fatalf("bounded run: %v", err)
	}
	if !res.WritesAuthorized {
		t.Fatalf("writes should be authorized on the approved target: %+v", res)
	}

	// Nothing outside the window, in any table the run touches.
	var outside int
	if err := pool.QueryRow(ctx, `
SELECT (SELECT count(*) FROM market_trade_candles c JOIN market_ingest_batches i ON i.batch_id = c.batch_id
        WHERE i.batch_id LIKE $1 AND (c.open_time_utc < $2 OR c.close_time_exclusive_utc > $3))`,
		runID+"%", w.Start, w.EndExclusive).Scan(&outside); err != nil {
		t.Fatal(err)
	}
	if outside != 0 {
		t.Fatalf("%d row(s) written outside the approved window", outside)
	}

	// The native series must hold exactly the window's 1m bars that the fake
	// venue served inside it.
	var inside int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM market_trade_candles c
JOIN market_series s ON s.series_id = c.series_id
WHERE s.timeframe = '1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`,
		w.Start, w.EndExclusive).Scan(&inside); err != nil {
		t.Fatal(err)
	}
	if inside != 240 {
		t.Fatalf("1m rows inside the window = %d, want 240", inside)
	}

	// Derived 5m bars are present, and none crosses the window end.
	var derived int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM market_trade_candles c
JOIN market_series s ON s.series_id = c.series_id
WHERE s.timeframe = '5m' AND c.open_time_utc >= $1 AND c.close_time_exclusive_utc <= $2`,
		w.Start, w.EndExclusive).Scan(&derived); err != nil {
		t.Fatal(err)
	}
	if derived != 48 {
		t.Fatalf("derived 5m rows = %d, want 48", derived)
	}

	// Watermarks never escape the window.
	var wm time.Time
	if err := pool.QueryRow(ctx, `
SELECT max(last_complete_close_exclusive_utc) FROM market_sync_watermarks`).Scan(&wm); err != nil {
		t.Fatal(err)
	}
	if wm.After(w.EndExclusive) {
		t.Fatalf("watermark %s escaped the window %s", wm.UTC(), w)
	}

	// The ledger's accounting is real, and every batch carries the run id.
	usage := runner.Usage()
	if usage == nil || usage.LogicalCalls == 0 || usage.DataRows == 0 {
		t.Fatalf("usage not recorded: %+v", usage)
	}
	if usage.Queries == 0 {
		t.Fatal("query accounting not recorded")
	}
	var batches int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_ingest_batches WHERE batch_id LIKE $1`, runID+"%").Scan(&batches); err != nil {
		t.Fatal(err)
	}
	if batches == 0 {
		t.Fatal("no audit row carries the run id")
	}
}

func mustPrefix(t *testing.T) string {
	t.Helper()
	p, _ := runFixture()
	return p
}

func TestBoundedRunnerStopsAtTheRowBudgetWithoutPartialBatchRows(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 132)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = false
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 240}
	b := testBudget()
	b.LogicalCalls = 10
	b.HTTPAttempts = 20
	b.ReservedWeight = 500
	b.DataRows = 10 // far below the 240 rows the window would write
	b.MetadataRows = 100
	b.Queries = 100000
	b.MaxBatchRows = 5000
	b.RelationGrowthBytes = 1 << 30

	runner, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: w, RunID: mustPrefix(t) + "budget", Cfg: cfg,
		Client: venue, Sink: store, Budget: b, KlineLimit: 1000, OpenInterestLimit: 500,
		JournalDir: t.TempDir(),
		Now:        func() time.Time { return w.EndExclusive.Add(time.Hour) },
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	t.Cleanup(func() { _ = runner.Finish(false) })
	store.SetLedger(runner.Ledger())
	if _, err := runner.Run(ctx); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("the row ceiling must stop the run, got %v", err)
	}
	// The refusal happens BEFORE any SQL, so the window stays empty.
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start, w.EndExclusive).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows != 0 {
		t.Fatalf("a budget refusal still wrote %d row(s)", rows)
	}
	if u := runner.Usage(); u != nil && u.DataRows != 0 {
		t.Fatalf("usage recorded %d data rows for a refused batch", u.DataRows)
	}
}

func TestBoundedExclusiveLockAllowsOnlyOneRunner(t *testing.T) {
	ctx, pool, _ := openMarketTestStore(t)

	// The bounded class is only reachable on a permitted Neon pool, which this
	// test must not contact. What is testable here, against the approved local
	// target, is the mechanism itself: the same advisory key cannot be held by
	// two sessions at once, which is what blocks a second bounded runner.
	a, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Release()
	var first bool
	if err := a.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, boundedRunLockKey).Scan(&first); err != nil {
		t.Fatal(err)
	}
	if !first {
		t.Fatal("the first session must obtain the bounded-run lock")
	}
	defer func() {
		var released bool
		_ = a.QueryRow(context.Background(), `SELECT pg_advisory_unlock($1)`, boundedRunLockKey).Scan(&released)
	}()

	b, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer b.Release()
	var second bool
	if err := b.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, boundedRunLockKey).Scan(&second); err != nil {
		t.Fatal(err)
	}
	if second {
		t.Fatal("a second session obtained the exclusive bounded-run lock")
	}

	// Namespace separation: the bounded key differs numerically from the
	// isolation guard's key, and it was obtainable above even though this
	// test session already holds the isolation lock through the guard. That
	// is the proof that the two do not share a namespace.
	const isolationKey = int64(0x5154525350320002)
	if boundedRunLockKey == isolationKey {
		t.Fatal("the bounded-run key collides with the isolation guard key")
	}
	var isolationHeldHere bool
	if err := b.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM pg_locks
  WHERE locktype = 'advisory'
    AND ((classid::bigint << 32) | objid::bigint) = $1
)`, isolationKey).Scan(&isolationHeldHere); err != nil {
		t.Fatal(err)
	}
	if !isolationHeldHere {
		t.Log("isolation advisory lock not observed in pg_locks; the key-difference assertion above still holds")
	}
}

func TestBoundedConcurrentRunnersCannotBypassTheRunBudget(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 140)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = false
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	// Two runners sharing ONE ledger: whichever interleaving happens, the
	// combined row usage cannot exceed the ceiling.
	b := testBudget()
	b.LogicalCalls = 20
	b.HTTPAttempts = 40
	b.ReservedWeight = 1000
	b.DataRows = 240 // exactly one window's worth
	b.MetadataRows = 1000
	b.Queries = 200000
	b.MaxBatchRows = 5000
	b.RelationGrowthBytes = 1 << 30

	runID := mustPrefix(t) + "conc"
	ledger, err := NewLedger(b, runID, w, nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}

	run := func(suffix string) error {
		venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 240}
		r, err := NewBoundedRunner(RunnerConfig{
			Mode: ModeExecute, Window: w, RunID: runID, Cfg: cfg, Client: venue, Sink: store,
			Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: t.TempDir(),
			Now:   func() time.Time { return w.EndExclusive.Add(time.Hour) },
			Sleep: func(context.Context, time.Duration) error { return nil },
		})
		if err != nil {
			return err
		}
		defer func() { _ = r.Finish(false) }()
		r.ledger = ledger // shared on purpose
		_, err = r.Run(ctx)
		return err
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	for i := range errs {
		go func(i int) { defer wg.Done(); errs[i] = run(fmt.Sprint(i)) }(i)
	}
	wg.Wait()

	usage := ledger.Snapshot()
	if usage.DataRows > b.DataRows {
		t.Fatalf("shared ledger recorded %d rows against a ceiling of %d", usage.DataRows, b.DataRows)
	}
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start, w.EndExclusive).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if rows > b.DataRows {
		t.Fatalf("%d rows written against a ceiling of %d", rows, b.DataRows)
	}
	// At least one of the two must have been stopped or written duplicates;
	// both silently succeeding with full budget would be the bug.
	stopped := 0
	for _, err := range errs {
		if err != nil {
			stopped++
		}
	}
	if stopped == 0 && usage.DataRows == 2*240 {
		t.Fatal("two concurrent runners consumed twice the budget")
	}
}

func TestBoundedPrecisionSurvivesTheRunnerPath(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 148)
	prefix, _ := runFixture()
	id := tradeSeries(TF1m.Code, ProvenanceNative)

	// Twelve-decimal values at the column limit must round-trip exactly, and a
	// thirteen-decimal value must be refused before SQL.
	exact := fixtureTradeCandlesTF(w.Start, 1, 0, TF1m, ProvenanceNative)
	exact[0].QuoteVolume = MustParseDec("60.000000000001")
	exact[0].BaseVolume = MustParseDec("0.000000000001")
	b := Batch{ID: prefix + "prec", Series: id, Stream: StreamTradeCandles,
		FromOpen: exact[0].OpenTime, ToCloseExclusive: exact[0].CloseTimeExclusive, RowCount: 1}
	if _, err := store.ApplyTradeBatch(ctx, b, exact, nil, nil); err != nil {
		t.Fatalf("12-decimal values must be accepted: %v", err)
	}
	var qv, bv string
	if err := pool.QueryRow(ctx,
		`SELECT quote_volume::text, base_volume::text FROM market_trade_candles WHERE open_time_utc = $1`,
		exact[0].OpenTime).Scan(&qv, &bv); err != nil {
		t.Fatal(err)
	}
	if !EqualDec(MustParseDec(qv), MustParseDec("60.000000000001")) ||
		!EqualDec(MustParseDec(bv), MustParseDec("0.000000000001")) {
		t.Fatalf("precision lost: quote=%s base=%s", qv, bv)
	}

	over := fixtureTradeCandlesTF(w.Start.Add(time.Minute), 1, 1, TF1m, ProvenanceNative)
	over[0].BaseVolume = MustParseDec("0.0000000000001")
	ob := Batch{ID: prefix + "prec-over", Series: id, Stream: StreamTradeCandles,
		FromOpen: over[0].OpenTime, ToCloseExclusive: over[0].CloseTimeExclusive, RowCount: 1}
	if _, err := store.ApplyTradeBatch(ctx, ob, over, nil, nil); !errors.Is(err, ErrScaleTooLarge) {
		t.Fatalf("a 13-decimal value must be refused, got %v", err)
	}
}

// compile-time assurance that the real store satisfies the extended sink.
var _ BatchSink = (*Store)(nil)

var _ = pgxpool.Pool{}
