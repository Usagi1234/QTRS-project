package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/testdb"
)

// Integration tests run ONLY against the Owner-approved disposable target
// declared by QTRS_TEST_DB_APPROVED_IDENTITY, through the unmodified
// internal/testdb guard. They never touch Neon, qtrs_dev or qtrs_test.
//
// Fixture isolation: every run picks its own window of synthetic open times
// (far in the future, year 2200+) and tags every batch with a unique run
// prefix. Cleanup deletes ONLY rows inside that window or carrying that
// prefix, so a concurrent or previous run's rows are never removed. There is
// no TRUNCATE, no DROP and no generic delete anywhere in this file.

var (
	runOnce   sync.Once
	runPrefix string
	runBase   time.Time
)

// simpleBaselineIDs holds the identity rows that existed BEFORE this run, as
// snapshotted once by the adopted Reviewer precondition. Cleanup never deletes
// one of them. (ADOPTED: simple-rest-r1-review/store_test_overlay.go, SRT-09.)
var (
	simpleBaselineOnce sync.Once
	simpleBaselineIDs  []int64
)

// runFixture returns this run's unique batch prefix and 4h-aligned base time.
//
// The base is derived from wall-clock seconds since a fixed anchor, so a later
// run always gets a strictly later window. That matters because watermarks are
// monotonic by design: a run with an earlier window would be rejected, which
// is the correct behaviour rather than something to work around.
func runFixture() (string, time.Time) {
	runOnce.Do(func() {
		anchor := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		elapsed := time.Since(anchor)
		if elapsed < 0 {
			elapsed = 0
		}
		// One 4h step per elapsed MINUTE: a later run always gets a strictly
		// later, 4h-aligned window, so runs never share fixture rows or a
		// watermark. Minutes (not seconds) keep the offset inside the int64
		// nanosecond range; the year is synthetic on purpose.
		offset := time.Duration(int64(elapsed/time.Minute)) * 4 * time.Hour
		runBase = time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).Add(offset).UTC()
		runPrefix = fmt.Sprintf("p4r2-%d-", runBase.Unix())
	})
	return runPrefix, runBase
}

func skipUnlessClearance(t *testing.T) {
	t.Helper()
	if os.Getenv(testdb.ApprovedIdentityEnv) == "" || os.Getenv("TEST_DATABASE_URL") == "" {
		t.Skip("disposable-target clearance not present: set TEST_DATABASE_URL and " + testdb.ApprovedIdentityEnv)
	}
}

// requireMigrationPrecondition enforces the Owner gate on history.
//
// Two authorized situations, and nothing else:
//
//  1. FRESH EMPTY disposable database (no schema_migrations and no user table
//     at all): bootstrapping 0001-0003 UNMODIFIED plus 0004 is authorized for
//     this integration round.
//  2. Existing database that already carries history: 0001-0003 must be
//     applied with checksums matching the current files BEFORE Migrator.Up.
//
// Anything else stops: a non-empty database with missing or mismatched
// history is never "repaired" here, and no historical migration is rewritten.
func requireMigrationPrecondition(ctx context.Context, t *testing.T, pool *pgxpool.Pool) string {
	t.Helper()
	// Read-only: Migrator.Status is deliberately NOT used, because its
	// ensureTable step writes.
	var tableExists bool
	if err := pool.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname='public' AND tablename='schema_migrations')`).
		Scan(&tableExists); err != nil {
		t.Fatalf("inspect schema_migrations: %v", err)
	}
	if !tableExists {
		var userTables int
		if err := pool.QueryRow(ctx,
			`SELECT count(*) FROM pg_tables WHERE schemaname='public'`).Scan(&userTables); err != nil {
			t.Fatalf("inspect public schema: %v", err)
		}
		if userTables != 0 {
			t.Fatalf("NOT AUTHORIZED: the clearance target has %d public table(s) but no schema_migrations, "+
				"so its history is unknown. Stopping instead of applying or repairing history.", userTables)
		}
		return "fresh_empty_database_bootstrap"
	}

	required := []string{"0001_phase0_init.sql", "0002_news_intelligence.sql", "0003_notification_outbox.sql"}
	for _, name := range required {
		raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		sum := sha256.Sum256(raw)
		want := hex.EncodeToString(sum[:])

		var got string
		err = pool.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = $1`, name).Scan(&got)
		if errors.Is(err, pgx.ErrNoRows) {
			t.Fatalf("NOT AUTHORIZED TO APPLY HISTORICAL MIGRATIONS: %s is not applied on a non-empty clearance "+
				"target. Stopping instead of applying history.", name)
		}
		if err != nil {
			t.Fatalf("read applied checksum for %s: %v", name, err)
		}
		if got != want {
			t.Fatalf("NOT AUTHORIZED: applied checksum for %s does not match the current file "+
				"(applied %s..., file %s...); stopping instead of rewriting history.",
				name, got[:12], want[:12])
		}
	}
	return "existing_history_verified"
}

// requireAppliedMigration asserts read-only that a migration is applied with
// the checksum of the current file. It never writes and never bootstraps.
func requireAppliedMigration(ctx context.Context, t *testing.T, pool *pgxpool.Pool, name string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	sum := sha256.Sum256(raw)
	want := hex.EncodeToString(sum[:])
	var got string
	err = pool.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version = $1`, name).Scan(&got)
	if errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("NOT AUTHORIZED: %s is not applied on the clearance target and this suite does not "+
			"apply migrations; apply it separately under its own approval", name)
	}
	if err != nil {
		t.Fatalf("read applied checksum for %s: %v", name, err)
	}
	if got != want {
		t.Fatalf("NOT AUTHORIZED: applied checksum for %s (%s...) differs from the current file (%s...)",
			name, got[:12], want[:12])
	}
}

func openMarketTestStore(t *testing.T) (context.Context, *pgxpool.Pool, *Store) {
	t.Helper()
	skipUnlessClearance(t)
	ctx, cancel, pool := testdb.MustOpenIsolatedPoolForTest(t, 90*time.Second)
	t.Cleanup(cancel)
	t.Cleanup(pool.Close)

	mode := requireMigrationPrecondition(ctx, t, pool)
	t.Logf("migration precondition: %s", mode)

	// NO migration is applied by the test opener (review finding BR-08 /
	// §2 of the final review: r2 still called Migrator.Up here, whose
	// ensureTable issues CREATE TABLE IF NOT EXISTS). The approved 0004 is
	// already applied on the authorized target, so this is a READ-ONLY
	// assertion of its version and checksum.
	requireAppliedMigration(ctx, t, pool, "0004_market_data.sql")

	// ADOPTED from the independent Reviewer safety overlay
	// (simple-rest-r1-review/store_test_overlay.go, SRT-09), assertions
	// unchanged: BEFORE any test mutates anything, this run's own 240h fixture
	// span must be EMPTY in every data table, and the pre-existing identity
	// rows are snapshotted so cleanup can never remove one of them. A
	// non-empty span means rows belong to someone else and nothing is
	// authorized to touch them.
	simpleBaselineOnce.Do(func() {
		_, base := runFixture()
		for _, pair := range [][2]string{
			{"market_trade_candles", "open_time_utc"},
			{"market_mark_candles", "open_time_utc"},
			{"market_funding_events", "funding_time_utc"},
			{"market_open_interest_observations", "observed_event_at_utc"},
			{"market_open_interest_aggregates", "window_open_utc"},
			{"market_gaps", "window_open_utc"},
			{"market_candle_corrections", "open_time_utc"},
		} {
			var n int
			if err := pool.QueryRow(ctx, fmt.Sprintf(
				"SELECT count(*) FROM %s WHERE %s >= $1 AND %s < $2", pair[0], pair[1], pair[1]),
				base, base.Add(240*time.Hour)).Scan(&n); err != nil || n != 0 {
				t.Fatalf("own fixture span is not empty in %s (n=%d err=%v); no mutation authorized", pair[0], n, err)
			}
		}
		if err := pool.QueryRow(ctx,
			"SELECT array_agg(series_id ORDER BY series_id) FROM market_series").Scan(&simpleBaselineIDs); err != nil ||
			len(simpleBaselineIDs) != 6 {
			t.Fatalf("expected six existing identity IDs, got %d (err=%v)", len(simpleBaselineIDs), err)
		}
	})

	store := NewStore(pool, StoreOptions{
		WritesEnabled:    true,
		ApprovedIdentity: os.Getenv(testdb.ApprovedIdentityEnv),
	})
	if store.TargetClass() != TargetApprovedDisposableTest {
		t.Fatalf("clearance target classified as %q", store.TargetClass())
	}
	if err := store.WritesAuthorized(ctx); err != nil {
		t.Fatalf("database-side write authorization failed: %v", err)
	}
	return ctx, pool, store
}

// cleanupRunFixtures removes only what this run created.
func cleanupRunFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	prefix, base := runFixture()
	from := base
	to := base.Add(240 * time.Hour)
	like := prefix + "%"

	stmts := []struct {
		sql  string
		args []any
	}{
		{`DELETE FROM market_candle_corrections WHERE open_time_utc >= $1 AND open_time_utc < $2`, []any{from, to}},
		{`DELETE FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`, []any{from, to}},
		{`DELETE FROM market_mark_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`, []any{from, to}},
		{`DELETE FROM market_funding_events WHERE funding_time_utc >= $1 AND funding_time_utc < $2`, []any{from, to}},
		{`DELETE FROM market_open_interest_observations WHERE observed_event_at_utc >= $1 AND observed_event_at_utc < $2`, []any{from, to}},
		{`DELETE FROM market_open_interest_aggregates WHERE window_open_utc >= $1 AND window_open_utc < $2`, []any{from, to}},
		{`DELETE FROM market_gaps WHERE window_open_utc >= $1 AND window_open_utc < $2`, []any{from, to}},
		{`DELETE FROM market_ingest_batches WHERE batch_id LIKE $1`, []any{like}},
		// Watermarks created by this run only: they point inside this run's
		// window, which no other run can occupy.
		{`DELETE FROM market_sync_watermarks WHERE last_complete_close_exclusive_utc >= $1 AND last_complete_close_exclusive_utc < $2`, []any{from, to}},
	}
	for _, s := range stmts {
		if _, err := pool.Exec(ctx, s.sql, s.args...); err != nil {
			// Fail closed: report, do not widen the cleanup.
			t.Errorf("cleanup statement failed (fixtures preserved, no expanded cleanup attempted): %v", err)
			return
		}
	}
	// market_series rows are intentionally NOT deleted: they are shared
	// identity rows, and dropping them would break foreign keys for anything
	// another run might still hold.
}

func tradeSeries(tf string, prov Provenance) SeriesIdentity {
	return SeriesIdentity{
		Exchange: ExchangeBinance, MarketType: MarketTypeUSDMFutures,
		Symbol: ActiveSymbol(), ContractType: ActiveContractType(),
		SeriesKind: SeriesKindTrade, Timeframe: tf,
		Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic, Provenance: prov,
	}
}

func markSeries(tf string, prov Provenance) SeriesIdentity {
	id := tradeSeries(tf, prov)
	id.SeriesKind = SeriesKindMark
	return id
}

func fixtureTemporal(openTime time.Time, tf Timeframe) Temporal {
	closeExcl := openTime.Add(tf.Duration)
	return Temporal{
		SourceEventTime: closeExcl,
		ObservedAt:      closeExcl.Add(time.Second),
		IngestedAt:      closeExcl.Add(2 * time.Second),
		AvailabilityAt:  closeExcl.Add(time.Second),
	}
}

// fixtureTradeCandlesTF builds n consecutive bars of the given timeframe.
// Each integration test uses its OWN timeframe, so the tests exercise several
// series and do not share one watermark.
func fixtureTradeCandlesTF(base time.Time, n int, priceOffset int, tf Timeframe, prov Provenance) []TradeCandle {
	out := make([]TradeCandle, 0, n)
	for i := 0; i < n; i++ {
		open := base.Add(time.Duration(i) * tf.Duration)
		px := 60000 + priceOffset + i
		c := TradeCandle{
			Series:             tradeSeries(tf.Code, prov),
			OpenTime:           open,
			CloseTimeExclusive: open.Add(tf.Duration),
			Open:               MustParseDec(fmt.Sprintf("%d.10", px)),
			High:               MustParseDec(fmt.Sprintf("%d.90", px)),
			Low:                MustParseDec(fmt.Sprintf("%d.00", px)),
			Close:              MustParseDec(fmt.Sprintf("%d.50", px)),
			BaseVolume:         MustParseDec("0.001"),
			QuoteVolume:        MustParseDec("60.000000000001"),
			TradeCount:         int64(10 + i),
			TakerBuyBase:       MustParseDec("0.0005"),
			TakerBuyQuote:      MustParseDec("30.0"),
			IsFinal:            true,
			SourcePayloadSHA:   fmt.Sprintf("sha-%d", open.Unix()),
			Temporal:           fixtureTemporal(open, tf),
		}
		out = append(out, c)
	}
	return out
}

// fixtureTradeCandles keeps the 1m shorthand used by the unit tests.
func fixtureTradeCandles(base time.Time, n int, priceOffset int) []TradeCandle {
	return fixtureTradeCandlesTF(base, n, priceOffset, TF1m, ProvenanceNative)
}

func fixtureMarkCandles(base time.Time, n int) []MarkCandle {
	out := make([]MarkCandle, 0, n)
	for i := 0; i < n; i++ {
		open := base.Add(time.Duration(i) * time.Minute)
		px := 60010 + i
		out = append(out, MarkCandle{
			Series:             markSeries(TF1m.Code, ProvenanceNative),
			OpenTime:           open,
			CloseTimeExclusive: open.Add(time.Minute),
			Open:               MustParseDec(fmt.Sprintf("%d.10", px)),
			High:               MustParseDec(fmt.Sprintf("%d.80", px)),
			Low:                MustParseDec(fmt.Sprintf("%d.00", px)),
			Close:              MustParseDec(fmt.Sprintf("%d.40", px)),
			IsFinal:            true,
			SourcePayloadSHA:   fmt.Sprintf("mark-sha-%d", open.Unix()),
			Temporal:           fixtureTemporal(open, TF1m),
		})
	}
	return out
}

func tradeBatch(prefix string, candles []TradeCandle) Batch {
	return Batch{
		ID:               prefix + "trade-" + fmt.Sprint(candles[0].OpenTime.Unix()),
		Series:           candles[0].Series,
		Stream:           StreamTradeCandles,
		FromOpen:         candles[0].OpenTime,
		ToCloseExclusive: candles[len(candles)-1].CloseTimeExclusive,
		RowCount:         len(candles),
	}
}

// TestMigration0004IsAppliedAndStructurallyIntact verifies the applied schema
// READ-ONLY. It deliberately does NOT run the migrator: applying or re-applying
// a migration is outside this suite's authorization, and the idempotency of
// 0004 was already demonstrated and recorded under its own approval
// (migration receipt 16f4fb72…).
func TestMigration0004IsAppliedAndStructurallyIntact(t *testing.T) {
	ctx, pool, _ := openMarketTestStore(t)

	requireAppliedMigration(ctx, t, pool, "0004_market_data.sql")
	for _, name := range []string{
		"0001_phase0_init.sql", "0002_news_intelligence.sql", "0003_notification_outbox.sql",
	} {
		requireAppliedMigration(ctx, t, pool, name)
	}
	var applied int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
		t.Fatal(err)
	}
	if applied != 4 {
		t.Fatalf("applied migrations = %d, want the 4 already recorded", applied)
	}

	wanted := []string{
		"market_series", "market_trade_candles", "market_mark_candles",
		"market_candle_corrections", "market_funding_events",
		"market_open_interest_observations", "market_open_interest_aggregates",
		"market_sync_watermarks", "market_gaps", "market_ingest_batches",
	}
	for _, table := range wanted {
		var exists bool
		if err := pool.QueryRow(ctx,
			`SELECT EXISTS (SELECT 1 FROM pg_tables WHERE schemaname='public' AND tablename=$1)`, table).
			Scan(&exists); err != nil {
			t.Fatalf("check %s: %v", table, err)
		}
		if !exists {
			t.Fatalf("migration 0004 did not create %s", table)
		}
	}

	// The mark table must have no volume-shaped column at all.
	var markVolumeCols int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM information_schema.columns
WHERE table_name='market_mark_candles'
  AND (column_name LIKE '%volume%' OR column_name LIKE '%trade_count%' OR column_name LIKE '%taker%')`).
		Scan(&markVolumeCols); err != nil {
		t.Fatalf("inspect mark columns: %v", err)
	}
	if markVolumeCols != 0 {
		t.Fatalf("mark candle table exposes %d volume-shaped columns", markVolumeCols)
	}

	// No inexact numeric type anywhere in the market schema.
	var inexact int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM information_schema.columns
WHERE table_name LIKE 'market_%'
  AND data_type IN ('real', 'double precision', 'money')`).Scan(&inexact); err != nil {
		t.Fatalf("inspect numeric types: %v", err)
	}
	if inexact != 0 {
		t.Fatalf("market schema has %d inexact numeric columns", inexact)
	}
}

func TestApplyTradeBatchIsIdempotentAndAtomic(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()

	candles := fixtureTradeCandles(base, 5, 0)
	b := tradeBatch(prefix, candles)

	first, err := store.ApplyTradeBatch(ctx, b, candles, nil, map[string]string{"X-MBX-USED-WEIGHT-1M": "3"})
	if err != nil {
		t.Fatalf("first apply: %v", err)
	}
	if first.Inserted != 5 || first.Duplicates != 0 || first.Corrections != 0 {
		t.Fatalf("first apply = %+v", first)
	}
	if !first.Watermark.LastCompleteCloseExclusive.Equal(b.ToCloseExclusive) {
		t.Fatalf("watermark = %s, want %s", first.Watermark.LastCompleteCloseExclusive, b.ToCloseExclusive)
	}

	// Re-applying the identical batch inserts nothing and is rejected for the
	// watermark, because it would not move forward.
	second, err := store.ApplyTradeBatch(ctx, b, candles, nil, nil)
	if !errors.Is(err, ErrOutOfOrder) {
		t.Fatalf("re-applying the same window must be refused as out of order, got %v (%+v)", err, second)
	}
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		base, base.Add(time.Hour)).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 5 {
		t.Fatalf("row count after replay = %d, want 5", rows)
	}

	// A contiguous next batch advances the watermark.
	next := fixtureTradeCandles(base.Add(5*time.Minute), 5, 100)
	nb := tradeBatch(prefix, next)
	third, err := store.ApplyTradeBatch(ctx, nb, next, nil, nil)
	if err != nil {
		t.Fatalf("contiguous apply: %v", err)
	}
	if third.Inserted != 5 {
		t.Fatalf("contiguous apply = %+v", third)
	}
	if !third.Watermark.LastCompleteCloseExclusive.Equal(nb.ToCloseExclusive) {
		t.Fatal("watermark did not advance with the contiguous batch")
	}
}

func TestRolledBackBatchLeavesNoSeriesOrWatermark(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()

	// A 4h mark series that no other test uses: if the failed batch leaked a
	// series row, this count would be 1.
	candles := fixtureMarkCandles(base.Add(30*time.Minute), 2)
	for i := range candles {
		candles[i].Series = markSeries(TF4h.Code, ProvenanceDerived)
	}
	b := Batch{
		ID:               prefix + "mark-bad",
		Series:           markSeries(TF4h.Code, ProvenanceDerived),
		Stream:           StreamMarkCandles,
		FromOpen:         candles[0].OpenTime,
		ToCloseExclusive: candles[len(candles)-1].CloseTimeExclusive,
		RowCount:         len(candles),
	}
	if _, err := store.ApplyMarkBatch(ctx, b, candles, nil, nil); err == nil {
		t.Fatal("a 1m-aligned candle in a 4h series must be rejected")
	}

	var series int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM market_series
WHERE series_kind='mark' AND timeframe='4h'`).Scan(&series); err != nil {
		t.Fatalf("count series: %v", err)
	}
	if series != 0 {
		t.Fatalf("a failed batch left %d orphan series row(s)", series)
	}
	var batches int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_ingest_batches WHERE batch_id = $1`, b.ID).Scan(&batches); err != nil {
		t.Fatalf("count batches: %v", err)
	}
	if batches != 0 {
		t.Fatal("a failed batch left an audit row behind")
	}
}

func TestCorrectionCreatesRevisionAndKeepsHistory(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()
	win := base.Add(2 * time.Hour)

	// Own series (5m) so this test has its own watermark.
	first := fixtureTradeCandlesTF(win, 2, 0, TF5m, ProvenanceDerived)
	b1 := tradeBatch(prefix, first)
	if _, err := store.ApplyTradeBatch(ctx, b1, first, nil, nil); err != nil {
		t.Fatalf("initial apply: %v", err)
	}

	// Same windows, changed payload, later batch window so the watermark can
	// still advance: the correction path must supersede, not overwrite.
	corrected := fixtureTradeCandlesTF(win, 3, 0, TF5m, ProvenanceDerived)
	corrected[1].High = MustParseDec("61000.00")
	corrected[1].Close = MustParseDec("60999.99")
	corrected[1].TradeCount = 4242
	b2 := tradeBatch(prefix+"c-", corrected)
	res, err := store.ApplyTradeBatch(ctx, b2, corrected, nil, nil)
	if err != nil {
		t.Fatalf("correction apply: %v", err)
	}
	if res.Corrections != 1 {
		t.Fatalf("expected exactly one correction, got %+v", res)
	}
	if res.Duplicates != 1 {
		t.Fatalf("unchanged window must count as duplicate, got %+v", res)
	}

	var revisions int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc = $1`,
		corrected[1].OpenTime).Scan(&revisions); err != nil {
		t.Fatalf("count revisions: %v", err)
	}
	if revisions != 2 {
		t.Fatalf("history not preserved: %d revisions for the corrected window", revisions)
	}
	var corrRows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_candle_corrections WHERE open_time_utc = $1 AND series_kind='trade'`,
		corrected[1].OpenTime).Scan(&corrRows); err != nil {
		t.Fatalf("count corrections: %v", err)
	}
	if corrRows != 1 {
		t.Fatalf("correction history rows = %d, want 1", corrRows)
	}
	var current string
	if err := pool.QueryRow(ctx,
		`SELECT close_price::text FROM market_trade_candles WHERE open_time_utc = $1 AND superseded_at_utc IS NULL`,
		corrected[1].OpenTime).Scan(&current); err != nil {
		t.Fatalf("read current revision: %v", err)
	}
	if got, want := MustParseDec(current), MustParseDec("60999.99"); !EqualDec(got, want) {
		t.Fatalf("current revision close = %s, want %s", got, want)
	}
}

func TestSnapshotRespectsAsOfAcrossAllSeries(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()
	win := base.Add(4 * time.Hour)

	trade := fixtureTradeCandlesTF(win, 5, 0, TF15m, ProvenanceDerived)
	if _, err := store.ApplyTradeBatch(ctx, tradeBatch(prefix, trade), trade, nil, nil); err != nil {
		t.Fatalf("apply trade: %v", err)
	}
	mark := fixtureMarkCandles(win, 5)
	mb := Batch{ID: prefix + "mark", Series: mark[0].Series, Stream: StreamMarkCandles,
		FromOpen: mark[0].OpenTime, ToCloseExclusive: mark[len(mark)-1].CloseTimeExclusive, RowCount: len(mark)}
	if _, err := store.ApplyMarkBatch(ctx, mb, mark, nil, nil); err != nil {
		t.Fatalf("apply mark: %v", err)
	}

	// as-of BEFORE availability: nothing is visible.
	early := trade[0].Temporal.AvailabilityAt.Add(-time.Second)
	snap, err := store.TradeCandlesAsOf(ctx, tradeSeries(TF15m.Code, ProvenanceDerived), win, win.Add(24*time.Hour), early)
	if err != nil {
		t.Fatalf("trade snapshot: %v", err)
	}
	if len(snap.Candles) != 0 {
		t.Fatalf("as-of before availability returned %d candles", len(snap.Candles))
	}
	if snap.StalenessSeconds != -1 {
		t.Fatalf("empty snapshot staleness = %d, want -1", snap.StalenessSeconds)
	}

	// as-of AFTER availability: all five visible, with units stated.
	late := trade[len(trade)-1].Temporal.AvailabilityAt.Add(time.Minute)
	snap, err = store.TradeCandlesAsOf(ctx, tradeSeries(TF15m.Code, ProvenanceDerived), win, win.Add(24*time.Hour), late)
	if err != nil {
		t.Fatalf("trade snapshot: %v", err)
	}
	if len(snap.Candles) != 5 {
		t.Fatalf("visible candles = %d, want 5", len(snap.Candles))
	}
	if snap.Units.BaseVolume != "BTC" || snap.Units.Price != "USDT per BTC" {
		t.Fatalf("units not reported: %+v", snap.Units)
	}
	if snap.StalenessSeconds < 0 {
		t.Fatalf("staleness = %d", snap.StalenessSeconds)
	}
	// Exact decimals survive the round trip.
	if got := snap.Candles[0].QuoteVolume.String(); got != "60.000000000001" {
		t.Fatalf("quote volume round trip = %s", got)
	}

	msnap, err := store.MarkCandlesAsOf(ctx, markSeries(TF1m.Code, ProvenanceNative), win, win.Add(24*time.Hour), late)
	if err != nil {
		t.Fatalf("mark snapshot: %v", err)
	}
	if len(msnap.Candles) != 5 {
		t.Fatalf("visible mark candles = %d, want 5", len(msnap.Candles))
	}
	if msnap.Units.BaseVolume != "" {
		t.Fatalf("a mark snapshot must not report a volume unit: %+v", msnap.Units)
	}

	// Requesting a mark series from the trade reader is refused outright.
	if _, err := store.TradeCandlesAsOf(ctx, markSeries(TF1m.Code, ProvenanceNative), win, win.Add(24*time.Hour), late); err == nil {
		t.Fatal("trade reader must refuse a mark series")
	}
	_ = pool
}

func TestFundingAndOpenInterestPersistAndRead(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()
	win := base.Add(8 * time.Hour)

	// --- funding: actual events, observed intervals, no 8h assumption ---
	mk := func(at time.Time, rate string) FundingEvent {
		return FundingEvent{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures,
			ContractType: ActiveContractType(), Environment: EnvironmentProductionPublic,
			SourceKind: SourceRESTPublic, FundingTime: at,
			FundingRate: MustParseDec(rate), Settlement: FundingSettled,
			SourcePayloadSHA: fmt.Sprintf("f-%d", at.Unix()),
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Second),
				IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second)},
		}
	}
	events := ObserveFundingIntervals([]FundingEvent{
		mk(win, "0.000100000000000001"),
		mk(win.Add(7*time.Hour+59*time.Minute+59*time.Second), "-0.000050000000000002"),
	})
	fundingAnchor := tradeSeries(TF4h.Code, ProvenanceDerived)
	fb := Batch{ID: prefix + "funding", Series: fundingAnchor, Stream: StreamFunding,
		FromOpen: events[0].FundingTime, ToCloseExclusive: events[len(events)-1].FundingTime.Add(time.Millisecond),
		RowCount: len(events)}
	fres, err := store.ApplyFundingBatch(ctx, fb, events, nil)
	if err != nil {
		t.Fatalf("apply funding: %v", err)
	}
	if fres.Inserted != 2 {
		t.Fatalf("funding insert = %+v", fres)
	}
	// Replaying the same events inserts nothing new (dedupe by identity).
	fb2 := fb
	fb2.ID = prefix + "funding-replay"
	fb2.ToCloseExclusive = fb.ToCloseExclusive.Add(time.Millisecond)
	fres2, err := store.ApplyFundingBatch(ctx, fb2, events, nil)
	if err != nil {
		t.Fatalf("replay funding: %v", err)
	}
	if fres2.Inserted != 0 || fres2.Duplicates != 2 {
		t.Fatalf("funding replay = %+v, want 0 inserted / 2 duplicates", fres2)
	}

	asOf := events[1].Temporal.AvailabilityAt.Add(time.Minute)
	fsnap, err := store.FundingEventsAsOf(ctx, ActiveSymbol(), win, win.Add(24*time.Hour), asOf)
	if err != nil {
		t.Fatalf("funding snapshot: %v", err)
	}
	if len(fsnap.Events) != 2 {
		t.Fatalf("funding events visible = %d, want 2", len(fsnap.Events))
	}
	if len(fsnap.IntervalSecondsObserved) != 1 || fsnap.IntervalSecondsObserved[0] != 28799 {
		t.Fatalf("observed intervals = %v, want [28799]", fsnap.IntervalSecondsObserved)
	}
	if fsnap.Events[1].FundingRate.String() != "-0.000050000000000002" {
		t.Fatalf("funding rate round trip = %s", fsnap.Events[1].FundingRate.String())
	}

	// --- open interest: observations and aggregates, units explicit ---
	oiBase := win.Add(12 * time.Hour)
	var obs []OpenInterestObservation
	for i := 0; i < 3; i++ {
		at := oiBase.Add(time.Duration(i) * 5 * time.Minute)
		v := MustParseDec(fmt.Sprintf("1234.%03d", i))
		obs = append(obs, OpenInterestObservation{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures,
			ContractType: ActiveContractType(), Environment: EnvironmentProductionPublic,
			SourceKind: SourceRESTPublic, Period: TF5m.Code, ObservedEventAt: at,
			OpenInterestBase: &v, Unit: OIUnitBaseContracts,
			SourcePayloadSHA: fmt.Sprintf("oi-%d", at.Unix()),
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Second),
				IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second)},
		})
	}
	// The 15m window must be fully elapsed before it can be aggregated.
	aggAsOf := oiBase.Add(45 * time.Minute)
	aggs, _, err := AggregateOpenInterest(obs, TF15m, aggAsOf)
	if err != nil {
		t.Fatalf("aggregate open interest: %v", err)
	}
	if len(aggs) == 0 {
		t.Fatal("expected at least one derived aggregate")
	}
	ob := Batch{ID: prefix + "oi", Series: fundingAnchor, Stream: StreamOpenInterest,
		FromOpen: obs[0].ObservedEventAt, ToCloseExclusive: obs[len(obs)-1].ObservedEventAt.Add(5 * time.Minute),
		RowCount: len(obs) + len(aggs)}
	ores, err := store.ApplyOpenInterestBatch(ctx, ob, obs, aggs, nil, nil)
	if err != nil {
		t.Fatalf("apply open interest: %v", err)
	}
	if ores.Inserted != 3+len(aggs) {
		t.Fatalf("open interest insert = %+v (aggregates %d)", ores, len(aggs))
	}

	// A batch mixing units is refused rather than silently combined.
	mixed := append([]OpenInterestObservation{}, obs...)
	q := MustParseDec("99.5")
	mixed = append(mixed, OpenInterestObservation{
		Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures,
		ContractType: ActiveContractType(), Environment: EnvironmentProductionPublic,
		SourceKind: SourceRESTPublic, Period: TF5m.Code,
		ObservedEventAt: oiBase.Add(15 * time.Minute), OpenInterestQuote: &q,
		Unit: OIUnitQuoteUSDT, SourcePayloadSHA: "oi-mixed",
		Temporal: Temporal{SourceEventTime: oiBase, ObservedAt: oiBase.Add(time.Second),
			IngestedAt: oiBase.Add(2 * time.Second), AvailabilityAt: oiBase.Add(time.Second)},
	})
	mb := ob
	mb.ID = prefix + "oi-mixed"
	if _, err := store.ApplyOpenInterestBatch(ctx, mb, mixed, nil, nil, nil); !errors.Is(err, ErrUnitMismatch) {
		t.Fatalf("mixed units must be refused, got %v", err)
	}

	oiAsOf := obs[len(obs)-1].Temporal.AvailabilityAt.Add(time.Minute)
	osnap, err := store.OpenInterestAsOf(ctx, ActiveSymbol(), TF5m.Code, OIUnitBaseContracts,
		oiBase, oiBase.Add(time.Hour), oiAsOf)
	if err != nil {
		t.Fatalf("open interest snapshot: %v", err)
	}
	if len(osnap.Observations) != 3 {
		t.Fatalf("observations visible = %d, want 3", len(osnap.Observations))
	}
	if osnap.Units.OpenInterest != "BTC (base contracts)" {
		t.Fatalf("unit not reported: %+v", osnap.Units)
	}

	// Aggregates live in their own table and are always derived.
	asnap, err := store.OpenInterestAggregatesAsOf(ctx, ActiveSymbol(), TF15m.Code, OIUnitBaseContracts,
		aggs[0].WindowOpen, aggs[0].WindowOpen.Add(time.Hour), aggAsOf.Add(time.Hour))
	if err != nil {
		t.Fatalf("aggregate snapshot: %v", err)
	}
	if len(asnap.Aggregates) == 0 {
		t.Fatal("no aggregates visible")
	}
	for _, a := range asnap.Aggregates {
		if a.Provenance != ProvenanceDerived {
			t.Fatalf("aggregate provenance = %q, want derived", a.Provenance)
		}
	}
	_ = pool
}

func TestGapsAreRecordedWithReasons(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()
	win := base.Add(16 * time.Hour)

	candles := fixtureTradeCandlesTF(win, 3, 0, TF1h, ProvenanceDerived)
	id := candles[0].Series
	gaps := []Gap{
		{Series: id, WindowOpen: win.Add(3 * time.Hour), WindowCloseExclusive: win.Add(4 * time.Hour),
			Reason: GapMissingBars, ExpectedBars: 1, PresentBars: 0},
		{Series: withTimeframe(id, TF5m.Code), WindowOpen: win.Add(5 * time.Hour),
			WindowCloseExclusive: win.Add(6 * time.Hour),
			Reason:               GapVenueHistoryUnavailable, ExpectedBars: 12, PresentBars: 0},
	}
	res, err := store.ApplyTradeBatch(ctx, tradeBatch(prefix, candles), candles, gaps, nil)
	if err != nil {
		t.Fatalf("apply with gaps: %v", err)
	}
	if res.GapsRecorded != 2 {
		t.Fatalf("gaps recorded = %d, want 2", res.GapsRecorded)
	}

	stored, err := store.Gaps(ctx, id, win, win.Add(24*time.Hour))
	if err != nil {
		t.Fatalf("read gaps: %v", err)
	}
	seen := map[GapReason]bool{}
	for _, g := range stored {
		seen[g.Reason] = true
	}
	if !seen[GapMissingBars] || !seen[GapVenueHistoryUnavailable] {
		t.Fatalf("gap reasons stored = %v", seen)
	}
	// Recording the same gap again is a no-op, not a duplicate row.
	// This batch starts after a recorded gap: the advance is allowed because
	// the intervening span is explained, and the gap rows are not duplicated.
	later := fixtureTradeCandlesTF(win.Add(3*time.Hour), 2, 7, TF1h, ProvenanceDerived)
	res2, err := store.ApplyTradeBatch(ctx, tradeBatch(prefix+"g2-", later), later, gaps, nil)
	if err != nil {
		t.Fatalf("second apply: %v", err)
	}
	if res2.GapsRecorded != 0 {
		t.Fatalf("duplicate gaps recorded = %d, want 0", res2.GapsRecorded)
	}
	_ = pool
}

func TestConcurrentBatchesNeverMoveTheWatermarkBackwards(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()
	win := base.Add(20 * time.Hour)

	// Two batches for the SAME series and stream, applied concurrently: the
	// earlier window must never win. Whatever the interleaving, the stored
	// watermark must equal the later batch's end.
	early := fixtureTradeCandlesTF(win, 3, 0, TF4h, ProvenanceDerived)
	late := fixtureTradeCandlesTF(win.Add(12*time.Hour), 3, 50, TF4h, ProvenanceDerived)
	eb := tradeBatch(prefix+"conc-early-", early)
	lb := tradeBatch(prefix+"conc-late-", late)

	var wg sync.WaitGroup
	errs := make([]error, 2)
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, errs[0] = store.ApplyTradeBatch(ctx, lb, late, nil, nil)
	}()
	go func() {
		defer wg.Done()
		_, errs[1] = store.ApplyTradeBatch(ctx, eb, early, nil, nil)
	}()
	wg.Wait()

	// At least one must succeed; a loser is rejected with a precise error.
	if errs[0] != nil && errs[1] != nil {
		t.Fatalf("both concurrent batches failed: %v / %v", errs[0], errs[1])
	}
	for _, err := range errs {
		if err != nil && !errors.Is(err, ErrOutOfOrder) && !errors.Is(err, ErrNotContiguous) &&
			!errors.Is(err, ErrWatermarkBackwards) {
			t.Fatalf("unexpected concurrent failure: %v", err)
		}
	}

	var stored time.Time
	if err := pool.QueryRow(ctx, `
SELECT w.last_complete_close_exclusive_utc
FROM market_sync_watermarks w
JOIN market_series s ON s.series_id = w.series_id
WHERE s.series_kind='trade' AND s.timeframe='4h' AND w.stream_kind='trade_candles'`).Scan(&stored); err != nil {
		t.Fatalf("read watermark: %v", err)
	}
	if stored.UTC().Before(lb.ToCloseExclusive) {
		t.Fatalf("watermark %s is behind the later batch end %s", stored.UTC(), lb.ToCloseExclusive)
	}

	// Data is never skipped: whichever batch committed, its rows are present,
	// and a subsequent contiguous batch still applies.
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		win, win.Add(36*time.Hour)).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows < 3 {
		t.Fatalf("committed rows = %d, want at least 3", rows)
	}
}

func TestStoreNeverCreatesSchemaImplicitlyAndRefusesBadRows(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	prefix, base := runFixture()

	// A non-final bar is refused.
	candles := fixtureTradeCandles(base.Add(24*time.Hour), 2, 0)
	candles[1].IsFinal = false
	if _, err := store.ApplyTradeBatch(ctx, tradeBatch(prefix+"nf-", candles), candles, nil, nil); err == nil {
		t.Fatal("a non-final bar must be refused")
	}

	// A candle whose series does not match the batch is refused.
	mismatch := fixtureTradeCandles(base.Add(25*time.Hour), 2, 0)
	b := tradeBatch(prefix+"mm-", mismatch)
	mismatch[1].Series = tradeSeries(TF5m.Code, ProvenanceDerived)
	if _, err := store.ApplyTradeBatch(ctx, b, mismatch, nil, nil); err == nil {
		t.Fatal("a mismatched series must be refused")
	}

	// A value that NUMERIC(38,12) would round is refused before SQL sees it.
	over := fixtureTradeCandles(base.Add(26*time.Hour), 1, 0)
	over[0].BaseVolume = MustParseDec("0.0000000000001") // 13 decimals
	if _, err := store.ApplyTradeBatch(ctx, tradeBatch(prefix+"prec-", over), over, nil, nil); !errors.Is(err, ErrScaleTooLarge) {
		t.Fatalf("over-scale value must be refused with ErrScaleTooLarge, got %v", err)
	}

	// Reading a series that was never registered reports it, never creates it.
	unknown := markSeries(TF4h.Code, ProvenanceDerived)
	if _, err := store.Watermarks(ctx, unknown, StreamMarkCandles); !errors.Is(err, ErrSeriesMissing) {
		t.Fatalf("unregistered series must be reported missing, got %v", err)
	}
	var rows int
	if err := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_series WHERE series_kind='mark' AND timeframe='4h'`).Scan(&rows); err != nil {
		t.Fatalf("count series: %v", err)
	}
	if rows != 0 {
		t.Fatal("a read created a series row")
	}
}
