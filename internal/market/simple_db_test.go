package market

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Integration tests for the REPLACEMENT simple REST backfill path, against the
// Owner-created approved disposable target ONLY
// (127.0.0.1:5433/qtrs_p4_test_disposable_r2).
//
// No Neon connection, no DDL, no migration, no public venue call and no Demo
// network access happens here: the venue is a fake, the opener asserts the
// already-applied 0004 READ-ONLY, fixtures carry this run's unique prefix and
// window, and cleanup removes only this run's own rows. The six pre-existing
// market_series identities and the four schema_migrations rows are preserved.

// openSimpleSession opens ONE connection to the approved disposable target
// through the same prevalidation the CLI uses, and proves the session on it.
func openSimpleSession(t *testing.T, mutate func(*SimpleBackfillConfig)) (context.Context, *pgxpool.Pool, *pgx.Conn, *SimpleSession, *SimpleBackfillConfig) {
	t.Helper()
	skipUnlessClearance(t)
	// The verification pool goes through the unmodified isolation guard.
	ctx, pool := simpleVerifyPool(t)
	requireAppliedMigration(ctx, t, pool, MarketMigrationVersion)

	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	cc, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Skip("TEST_DATABASE_URL is not a parseable DSN")
	}
	cfg := simpleTestConfig()
	cfg.Target.Host, cfg.Target.Port = cc.Host, int(cc.Port)
	cfg.Target.Database, cfg.Target.Role = cc.Database, cc.User
	if mutate != nil {
		mutate(cfg)
	}
	if err := cfg.Validate(); err != nil {
		t.Fatalf("test configuration invalid: %v", err)
	}
	facts, effective, err := PrevalidateSimpleTarget(dsn, cfg)
	if err != nil {
		t.Fatalf("static prevalidation of the approved target failed: %v", err)
	}
	if !facts.MatchesAllowlist {
		t.Fatalf("facts = %+v", facts)
	}
	conn, err := ConnectSimple(ctx, effective, cfg)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	sess, err := ProveSession(ctx, conn, cfg, MarketMigrationSHA256)
	if err != nil {
		cctx, cancel := context.WithTimeout(context.Background(), cfg.Limits.CleanupTimeout)
		_ = conn.Close(cctx)
		cancel()
		t.Fatalf("session proof: %v", err)
	}
	t.Cleanup(func() {
		res := sess.Cleanup(cfg.Limits.CleanupTimeout)
		if !CleanupOK(res) {
			t.Errorf("cleanup did not fully succeed: %v", res)
		}
	})
	return ctx, pool, conn, sess, cfg
}

func simpleVerifyPool(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	ctx, pool, _ := openMarketTestStore(t)
	return ctx, pool
}

// cleanupSimpleFixtures removes ONLY the rows this run created.
//
// ADOPTED from the independent Reviewer safety overlay
// (simple-rest-r1-review/simple_db_test_overlay.go, SRT-09), assertions
// unchanged: the identity rows to remove are derived from THIS run's own batch
// audit rows inside this run's own window, the pre-existing identity IDs
// snapshotted by openMarketTestStore are excluded explicitly, every delete is
// window-bounded, and the unbounded `simple-oi-unavailable-%` delete plus the
// historical created_at cutoff of the r1 helper are gone. No TRUNCATE, no
// DROP, no generic delete.
func cleanupSimpleFixtures(ctx context.Context, t *testing.T, pool *pgxpool.Pool) {
	t.Helper()
	_, base := runFixture()
	to := base.Add(240 * time.Hour)

	var ownIDs []int64
	if err := pool.QueryRow(ctx, `
SELECT COALESCE(array_agg(DISTINCT series_id), ARRAY[]::bigint[])
FROM market_ingest_batches
WHERE batch_id LIKE 'simple-%' AND from_open_utc >= $1 AND from_open_utc < $2
  AND NOT (series_id = ANY($3))`, base, to, simpleBaselineIDs).Scan(&ownIDs); err != nil {
		t.Fatalf("cannot identify own created identity rows: %v", err)
	}
	if _, err := pool.Exec(ctx, `
DELETE FROM market_ingest_batches
WHERE batch_id LIKE 'simple-%' AND from_open_utc >= $1 AND from_open_utc < $2`, base, to); err != nil {
		t.Fatalf("own audit cleanup failed: %v", err)
	}
	if _, err := pool.Exec(ctx, `
DELETE FROM market_sync_watermarks
WHERE last_complete_close_exclusive_utc >= $1 AND last_complete_close_exclusive_utc <= $2`,
		base, to); err != nil {
		t.Fatalf("own checkpoint cleanup failed: %v", err)
	}
	if len(ownIDs) > 0 {
		if _, err := pool.Exec(ctx, `
DELETE FROM market_series s
WHERE s.series_id = ANY($1) AND NOT (s.series_id = ANY($2))
  AND NOT EXISTS (SELECT 1 FROM market_trade_candles x WHERE x.series_id = s.series_id)
  AND NOT EXISTS (SELECT 1 FROM market_mark_candles x WHERE x.series_id = s.series_id)
  AND NOT EXISTS (SELECT 1 FROM market_gaps x WHERE x.series_id = s.series_id)
  AND NOT EXISTS (SELECT 1 FROM market_ingest_batches x WHERE x.series_id = s.series_id)
  AND NOT EXISTS (SELECT 1 FROM market_sync_watermarks x WHERE x.series_id = s.series_id)`,
			ownIDs, simpleBaselineIDs); err != nil {
			t.Fatalf("own identity cleanup failed: %v", err)
		}
	}
}

// simpleFixtureWindow reserves a 4h-aligned window in this run's own span.
//
// Every offset used by these tests stays inside the 240h span that
// cleanupRunFixtures deletes, so a test can never leave a row behind.
func simpleFixtureWindow(t *testing.T, offsetHours int) FixedWindow {
	t.Helper()
	_, base := runFixture()
	start := base.Add(time.Duration(offsetHours) * time.Hour).Truncate(4 * time.Hour)
	return FixedWindow{Start: start, EndExclusive: start.Add(4 * time.Hour)}
}

// newSimpleEngine builds an engine whose clock is after the fixture window, so
// the synthetic window counts as fully elapsed and final.
func newSimpleEngine(t *testing.T, cfg *SimpleBackfillConfig, w FixedWindow, venue VenueClient) *SimpleBackfill {
	t.Helper()
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return w.EndExclusive.Add(time.Hour) })
	if err != nil {
		t.Fatalf("engine: %v", err)
	}
	eng.SetClient(venue)
	eng.SetSleep(func(context.Context, time.Duration) error { return nil })
	return eng
}

func simpleFakeVenue(w FixedWindow, bars int, oiEvery time.Duration, fundingAt []time.Time) *fakeVenue {
	f := &fakeVenue{tf: TF1m, start: w.Start, bars: bars, fundTimes: fundingAt}
	for at := w.Start; at.Before(w.EndExclusive); at = at.Add(oiEvery) {
		f.oiTimes = append(f.oiTimes, at)
	}
	return f
}

func countIn(ctx context.Context, t *testing.T, pool *pgxpool.Pool, sql string, args ...any) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(ctx, sql, args...).Scan(&n); err != nil {
		t.Fatalf("count query: %v", err)
	}
	return n
}

func TestSimpleSessionProvesIdentityTimeZoneSchemaAndWriterLock(t *testing.T) {
	ctx, _, _, sess, cfg := openSimpleSession(t, nil)
	facts := sess.Facts()
	for _, k := range []string{
		"connected_identity_matches_allowlist", "session_timezone",
		"migration_0004_checksum_matches", "market_tables_present", "cooperating_writer_lock",
	} {
		if facts[k] == "" {
			t.Fatalf("session fact %q is missing: %v", k, facts)
		}
	}
	if facts["session_timezone"] != "UTC" {
		t.Fatalf("session timezone = %q", facts["session_timezone"])
	}

	// A SECOND cooperating writer is refused while the first holds the lock.
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	_, effective, err := PrevalidateSimpleTarget(dsn, cfg)
	if err != nil {
		t.Fatal(err)
	}
	second, err := ConnectSimple(ctx, effective, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), cfg.Limits.CleanupTimeout)
		_ = second.Close(cctx)
		cancel()
	}()
	if _, err := ProveSession(ctx, second, cfg, MarketMigrationSHA256); !errors.Is(err, ErrWriterLockBusy) {
		t.Fatalf("second writer error = %v, want ErrWriterLockBusy", err)
	}
}

func TestSimpleSessionRefusesWrongSchemaHashAndWrongConnectedIdentity(t *testing.T) {
	skipUnlessClearance(t)
	ctx, pool := simpleVerifyPool(t)
	dsn := strings.TrimSpace(os.Getenv("TEST_DATABASE_URL"))
	cc, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Skip("TEST_DATABASE_URL is not a parseable DSN")
	}
	cfg := simpleTestConfig()
	cfg.Target.Host, cfg.Target.Port = cc.Host, int(cc.Port)
	cfg.Target.Database, cfg.Target.Role = cc.Database, cc.User
	_, effective, err := PrevalidateSimpleTarget(dsn, cfg)
	if err != nil {
		t.Fatal(err)
	}

	before := countIn(ctx, t, pool, `SELECT count(*) FROM market_trade_candles`)

	// Wrong schema checksum: refused READ-ONLY, with no migration attempt.
	conn, err := ConnectSimple(ctx, effective, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ProveSession(ctx, conn, cfg,
		"0000000000000000000000000000000000000000000000000000000000000000")
	if !errors.Is(err, ErrSchemaNotApproved) {
		t.Fatalf("wrong-hash error = %v, want ErrSchemaNotApproved", err)
	}
	cctx, cancel := context.WithTimeout(context.Background(), cfg.Limits.CleanupTimeout)
	_ = conn.Close(cctx)
	cancel()

	// Connected identity that is not the allowlisted one: refused on the live
	// session, after the static check passed, and nothing is written.
	mismatch := *cfg
	mismatch.Target.Database = cfg.Target.Database + "_not_this_one"
	conn2, err := ConnectSimple(ctx, effective, cfg)
	if err != nil {
		t.Fatal(err)
	}
	_, err = ProveSession(ctx, conn2, &mismatch, MarketMigrationSHA256)
	if !errors.Is(err, ErrSessionIdentityMismatch) {
		t.Fatalf("identity error = %v, want ErrSessionIdentityMismatch", err)
	}
	cctx2, cancel2 := context.WithTimeout(context.Background(), cfg.Limits.CleanupTimeout)
	_ = conn2.Close(cctx2)
	cancel2()

	if after := countIn(ctx, t, pool, `SELECT count(*) FROM market_trade_candles`); after != before {
		t.Fatalf("refused sessions wrote rows: %d -> %d", before, after)
	}
}

func TestSimpleExecuteWritesTheExactWindowForAllFourStreamsAndRerunIsANoop(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Limits.KlineLimit = 100
		c.Limits.OpenInterestLimit = 50
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	w := simpleFixtureWindow(t, 150)
	fundingAt := []time.Time{w.Start.Add(time.Hour)}
	venue := simpleFakeVenue(w, 240, 5*time.Minute, fundingAt)

	eng := newSimpleEngine(t, cfg, w, venue)
	streams, err := eng.Execute(ctx, sess)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if len(streams) != 4 {
		t.Fatalf("streams reported = %d, want 4", len(streams))
	}

	// Exact data window: 240 one-minute bars per candle kind, 48 five-minute
	// open-interest observations, and the one funding event the venue had.
	trade := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`,
		w.Start, w.EndExclusive)
	mark := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_mark_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`,
		w.Start, w.EndExclusive)
	oi := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_open_interest_observations WHERE observed_event_at_utc >= $1 AND observed_event_at_utc < $2`,
		w.Start, w.EndExclusive)
	funding := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_funding_events WHERE funding_time_utc >= $1 AND funding_time_utc < $2`,
		w.Start, w.EndExclusive)
	if trade != 240 || mark != 240 || oi != 48 || funding != 1 {
		t.Fatalf("native rows trade=%d mark=%d oi=%d funding=%d, want 240/240/48/1", trade, mark, oi, funding)
	}

	// Nothing outside the window, in either direction.
	outside := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start.Add(-4*time.Hour), w.Start)
	outside += countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.EndExclusive, w.EndExclusive.Add(4*time.Hour))
	if outside != 0 {
		t.Fatalf("%d row(s) were written outside the requested window", outside)
	}

	// Aggregation across PAGES: the window was fetched in 100-bar pages, so a
	// 4h bar can only exist if complete windows were assembled across them.
	for _, c := range []struct {
		tf   string
		want int
	}{{"5m", 48}, {"15m", 16}, {"1h", 4}, {"4h", 1}} {
		got := countIn(ctx, t, pool,
			`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
			 WHERE s.timeframe=$1 AND c.open_time_utc >= $2 AND c.open_time_utc < $3`,
			c.tf, w.Start, w.EndExclusive)
		if got != c.want {
			t.Fatalf("trade %s aggregates = %d, want %d", c.tf, got, c.want)
		}
	}
	oiAgg := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_open_interest_aggregates WHERE window_open_utc >= $1 AND window_open_utc < $2`,
		w.Start, w.EndExclusive)
	if oiAgg != 69 {
		t.Fatalf("open-interest aggregates = %d, want 69 (48+16+4+1)", oiAgg)
	}

	// Decimals survive exactly, with no float rounding anywhere.
	var openPx, closePx string
	if err := pool.QueryRow(ctx,
		`SELECT c.open_price::text, c.close_price::text FROM market_trade_candles c
		 JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc = $1 AND c.superseded_at_utc IS NULL`, w.Start).Scan(&openPx, &closePx); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(openPx, "60000.10") || !strings.HasPrefix(closePx, "60000.50") {
		t.Fatalf("exact decimals were not preserved: open=%q close=%q", openPx, closePx)
	}

	// The row cap counted every new record exactly once.
	totals := eng.Totals()
	want := 240 + 240 + 48 + 1 + (69 * 2) + 69
	if totals.Capped() != want {
		t.Fatalf("capped rows = %d, want %d", totals.Capped(), want)
	}
	if totals.Duplicates != 0 || totals.Corrections != 0 {
		t.Fatalf("first run reported duplicates=%d corrections=%d", totals.Duplicates, totals.Corrections)
	}

	// Checkpoints advanced to verified progress.
	var wmTrade time.Time
	if err := pool.QueryRow(ctx,
		`SELECT max(last_complete_close_exclusive_utc) FROM market_sync_watermarks
		 WHERE stream_kind='trade_candles' AND last_complete_close_exclusive_utc <= $1`, w.EndExclusive).Scan(&wmTrade); err != nil {
		t.Fatal(err)
	}
	if !wmTrade.Equal(w.EndExclusive) {
		t.Fatalf("trade checkpoint = %s, want %s", wmTrade, w.EndExclusive)
	}

	// ---- NORMAL RERUN: the same command, the same window ----
	venue2 := simpleFakeVenue(w, 240, 5*time.Minute, fundingAt)
	eng2 := newSimpleEngine(t, cfg, w, venue2)
	if _, err := eng2.Execute(ctx, sess); err != nil {
		t.Fatalf("rerun: %v", err)
	}
	t2 := eng2.Totals()
	if t2.NewRecords != 0 || t2.Corrections != 0 {
		t.Fatalf("rerun wrote new rows: %+v", t2)
	}
	if t2.Duplicates == 0 {
		t.Fatal("rerun reported no duplicates, so it did not actually re-check the window")
	}
	if got := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`,
		w.Start, w.EndExclusive); got != 240 {
		t.Fatalf("rerun changed the row count to %d", got)
	}
}

func TestSimpleRowCapRollsBackTheWholeBatchAndKeepsEarlierCommits(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
		c.Limits.KlineLimit = 100
		// One page of 100 fits; the second would reach 200.
		c.Limits.MaxDataRowsPerRun = 150
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	w := simpleFixtureWindow(t, 160)
	venue := simpleFakeVenue(w, 240, time.Hour, nil)

	eng := newSimpleEngine(t, cfg, w, venue)
	_, err := eng.Execute(ctx, sess)
	if !errors.Is(err, ErrRowCapExceeded) {
		t.Fatalf("execute error = %v, want ErrRowCapExceeded", err)
	}

	// Earlier committed batches remain; the offending batch left nothing at
	// all — no data rows, no audit row, no checkpoint for it, no gap rows.
	rows := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`,
		w.Start, w.EndExclusive)
	if rows != 100 {
		t.Fatalf("rows after the cap = %d, want the 100 from the single committed batch", rows)
	}
	audits := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_ingest_batches WHERE from_open_utc >= $1 AND from_open_utc < $2`,
		w.Start, w.EndExclusive)
	if audits != 1 {
		t.Fatalf("audit rows = %d, want 1 (the rolled-back batch wrote none)", audits)
	}
	// The rolled-back batch left no checkpoint of its own. (The watermark row
	// is per series and is shared with this run's other fixtures, so the
	// assertion is that nothing points at the discarded batch's end, not that
	// the watermark sits at a particular instant.)
	discarded := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_sync_watermarks
		 WHERE stream_kind='trade_candles' AND last_complete_close_exclusive_utc = $1`,
		w.Start.Add(200*time.Minute))
	if discarded != 0 {
		t.Fatal("a checkpoint survived from the rolled-back batch")
	}
	if eng.Totals().Capped() != 100 {
		t.Fatalf("counted rows = %d, want 100: a rolled-back batch must not be counted", eng.Totals().Capped())
	}
}

func TestSimpleCorrectionIsAppendOnlyAndCountsAsOneRow(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
		c.Limits.KlineLimit = 100
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	w := simpleFixtureWindow(t, 170)
	venue := simpleFakeVenue(w, 10, time.Hour, nil)
	eng := newSimpleEngine(t, cfg, w, venue)
	if _, err := eng.Execute(ctx, sess); err != nil {
		t.Fatalf("first run: %v", err)
	}
	if eng.Totals().NewRecords != 10 {
		t.Fatalf("first run rows = %d, want 10", eng.Totals().NewRecords)
	}

	// The venue now reports a DIFFERENT close for the same bar.
	corrected := &correctingVenue{fakeVenue: simpleFakeVenue(w, 10, time.Hour, nil)}
	eng2 := newSimpleEngine(t, cfg, w, corrected)
	if _, err := eng2.Execute(ctx, sess); err != nil {
		t.Fatalf("correction run: %v", err)
	}
	tot := eng2.Totals()
	if tot.Corrections != 1 {
		t.Fatalf("corrections = %d, want exactly 1", tot.Corrections)
	}
	if tot.NewRecords != 0 {
		t.Fatalf("a correction was ALSO counted as a new record: %+v", tot)
	}
	if tot.Capped() != 1 {
		t.Fatalf("capped rows = %d, want 1: a correction is one row, never two", tot.Capped())
	}
	// Append-only: the earlier revision is still there, and the audit row too.
	revisions := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc = $1`, w.Start)
	if revisions != 2 {
		t.Fatalf("revisions for the corrected bar = %d, want 2 (append-only)", revisions)
	}
	corrs := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_candle_corrections WHERE open_time_utc = $1`, w.Start)
	if corrs != 1 {
		t.Fatalf("correction audit rows = %d, want 1", corrs)
	}
}

// correctingVenue repeats the fixture window with ONE changed close price.
type correctingVenue struct{ *fakeVenue }

func (c *correctingVenue) TradeKlines(ctx context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]TradeCandle, error) {
	out, err := c.fakeVenue.TradeKlines(ctx, tf, startMs, endMs, limit)
	if err != nil || len(out) == 0 {
		return out, err
	}
	out[0].Close = MustParseDec("60000.25")
	out[0].SourcePayloadSHA = out[0].SourcePayloadSHA + "-rev"
	return out, nil
}

func TestSimpleStatementTimeoutIsBoundedInsideTheTransactionAndNotPersistent(t *testing.T) {
	ctx, pool, conn, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
		c.Limits.KlineLimit = 100
		c.Limits.StatementTimeout = 150 * time.Millisecond
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})

	// The session-level setting before the run, so persistence can be checked.
	var before string
	if err := conn.QueryRow(ctx, `SHOW statement_timeout`).Scan(&before); err != nil {
		t.Fatal(err)
	}

	w := simpleFixtureWindow(t, 180)
	venue := simpleFakeVenue(w, 240, time.Hour, nil)
	eng := newSimpleEngine(t, cfg, w, venue)

	var inTx string
	eng.txProbe = func(pctx context.Context, tx pgx.Tx) error {
		// The bound really is installed inside the transaction...
		if err := tx.QueryRow(pctx, `SHOW statement_timeout`).Scan(&inTx); err != nil {
			return err
		}
		// ...and a statement that exceeds it is actually killed.
		_, err := tx.Exec(pctx, `SELECT pg_sleep(5)`)
		if err == nil {
			return errors.New("a 5 second statement was not killed by the statement timeout")
		}
		return err
	}
	if _, err := eng.Execute(ctx, sess); err == nil {
		t.Fatal("a killed statement must stop the run")
	}
	if inTx != "150ms" {
		t.Fatalf("in-transaction statement_timeout = %q, want 150ms", inTx)
	}
	// Nothing committed from the batch whose statement was killed.
	if got := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE c.open_time_utc >= $1 AND c.open_time_utc < $2`, w.Start, w.EndExclusive); got != 0 {
		t.Fatalf("%d row(s) survived a killed transaction", got)
	}
	// SET LOCAL did not become a persistent session or role change.
	var after string
	if err := conn.QueryRow(ctx, `SHOW statement_timeout`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("statement_timeout persisted beyond the transaction: %q -> %q", before, after)
	}
}

func TestSimpleCancelRollsBackAndWritesNothing(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	w := simpleFixtureWindow(t, 190)
	venue := simpleFakeVenue(w, 240, time.Hour, nil)
	eng := newSimpleEngine(t, cfg, w, venue)

	cancelCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := eng.Execute(cancelCtx, sess); err == nil {
		t.Fatal("a cancelled run must not report success")
	}
	if got := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start, w.EndExclusive); got != 0 {
		t.Fatalf("a cancelled run left %d row(s)", got)
	}
	// The cleanup path still works afterwards: the connection is usable and
	// the lock is still held by this session, so t.Cleanup can release it.
	var one int
	if err := pool.QueryRow(ctx, `SELECT 1`).Scan(&one); err != nil || one != 1 {
		t.Fatalf("verification connection unusable after cancel: %v", err)
	}
}

func TestSimpleLostCommitAckIsReportedUnknownAndDataIsRetained(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
		c.Limits.KlineLimit = 100
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	w := simpleFixtureWindow(t, 200)
	venue := simpleFakeVenue(w, 240, time.Hour, nil)
	eng := newSimpleEngine(t, cfg, w, venue)

	// FAKE mechanism only: the transaction really commits and only its
	// acknowledgement is replaced. No fault is injected into Neon, and no real
	// network failure is simulated against a cloud target.
	calls := 0
	eng.commitFault = func() error {
		calls++
		if calls == 2 {
			return errors.New("write tcp 127.0.0.1:5433->127.0.0.1:5433: broken pipe")
		}
		return nil
	}
	_, err := eng.Execute(ctx, sess)
	if !errors.Is(err, ErrUnknownCommitOutcome) {
		t.Fatalf("error = %v, want ErrUnknownCommitOutcome", err)
	}
	if calls != 2 {
		t.Fatalf("the run continued past the unknown outcome: %d commits attempted", calls)
	}
	// Partial data is RETAINED, never cleaned up or retried blindly.
	rows := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_trade_candles c JOIN market_series s ON s.series_id = c.series_id
		 WHERE s.timeframe='1m' AND c.open_time_utc >= $1 AND c.open_time_utc < $2`,
		w.Start, w.EndExclusive)
	if rows != 200 {
		t.Fatalf("rows = %d, want 200 retained (100 acknowledged + 100 whose ack was lost)", rows)
	}
	// The uncertain batch was not counted as committed progress.
	if eng.Totals().Capped() != 100 {
		t.Fatalf("counted rows = %d, want 100: an unknown outcome is not counted as progress",
			eng.Totals().Capped())
	}
}

func TestSimpleGapsAreScopedAndFundingAbsenceIsNotAGap(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Limits.KlineLimit = 100
		c.Limits.OpenInterestLimit = 50
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	w := simpleFixtureWindow(t, 210)
	// The venue has only the first 120 of 240 minutes, refuses open interest
	// outright, and settled NO funding event in this window.
	venue := simpleFakeVenue(w, 120, 5*time.Minute, nil)
	venue.oiErr = &VenueError{Status: 400, Code: -1130}
	venue.oiTimes = nil

	eng := newSimpleEngine(t, cfg, w, venue)
	streams, err := eng.Execute(ctx, sess)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}

	byStream := map[StreamKind]SimpleStreamReport{}
	for _, s := range streams {
		byStream[s.Stream] = s
	}
	if c := byStream[StreamTradeCandles].Coverage; c != "PARTIAL" {
		t.Fatalf("trade coverage = %q, want PARTIAL", c)
	}
	if c := byStream[StreamOpenInterest].Coverage; c != "UNAVAILABLE" {
		t.Fatalf("open-interest coverage = %q, want UNAVAILABLE", c)
	}
	fr := byStream[StreamFunding]
	if fr.Coverage != "UNKNOWN" || fr.ExpectedWindows != 0 {
		t.Fatalf("funding report = %+v, want UNKNOWN with no expected count", fr)
	}
	if !strings.Contains(fr.Note, "NOT a gap") {
		t.Fatalf("funding note must say an absence is not a gap: %q", fr.Note)
	}

	// Gap rows exist for the missing trade minutes, on the TRADE 1m series.
	tradeGaps := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps g JOIN market_series s ON s.series_id = g.series_id
		 WHERE s.series_kind='trade' AND s.timeframe='1m'
		   AND g.window_open_utc >= $1 AND g.window_open_utc < $2`, w.Start, w.EndExclusive)
	if tradeGaps != 120 {
		t.Fatalf("trade gap rows = %d, want 120", tradeGaps)
	}
	// The open-interest refusal is recorded on the TRUE open-interest series
	// (timeframe 5m), never on the trade 1m anchor.
	oiGaps := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps g JOIN market_series s ON s.series_id = g.series_id
		 WHERE s.timeframe='5m' AND g.reason='venue_history_unavailable'
		   AND g.window_open_utc >= $1 AND g.window_open_utc < $2`, w.Start, w.EndExclusive)
	if oiGaps == 0 {
		t.Fatal("the open-interest refusal was not recorded on the open-interest series")
	}
	anchorConfusion := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps g JOIN market_series s ON s.series_id = g.series_id
		 WHERE s.series_kind='trade' AND s.timeframe='1m' AND g.reason='venue_history_unavailable'
		   AND g.window_open_utc >= $1 AND g.window_open_utc < $2`, w.Start, w.EndExclusive)
	if anchorConfusion != 0 {
		t.Fatalf("%d open-interest gap(s) were written onto the trade 1m anchor", anchorConfusion)
	}
	// No funding gap was invented anywhere. Funding bookkeeping is anchored to
	// the trade 1m series, so the only gap rows on it are the 120 missing
	// minutes counted above, and the whole window holds exactly those plus the
	// single open-interest refusal.
	markGaps := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps g JOIN market_series s ON s.series_id = g.series_id
		 WHERE s.series_kind='mark' AND s.timeframe='1m'
		   AND g.window_open_utc >= $1 AND g.window_open_utc < $2`, w.Start, w.EndExclusive)
	allGaps := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps WHERE window_open_utc >= $1 AND window_open_utc < $2`,
		w.Start, w.EndExclusive)
	if markGaps != 120 {
		t.Fatalf("mark gap rows = %d, want 120", markGaps)
	}
	if allGaps != tradeGaps+markGaps+oiGaps {
		t.Fatalf("gap rows in the window = %d, want exactly %d trade + %d mark + %d open-interest and no "+
			"invented funding gap", allGaps, tradeGaps, markGaps, oiGaps)
	}

	// ---- repair by rerunning the SAME window once the venue has the data ----
	full := simpleFakeVenue(w, 240, 5*time.Minute, nil)
	eng2 := newSimpleEngine(t, cfg, w, full)
	if _, err := eng2.Execute(ctx, sess); err != nil {
		t.Fatalf("repair run: %v", err)
	}
	unresolved := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps g JOIN market_series s ON s.series_id = g.series_id
		 WHERE s.series_kind='trade' AND s.timeframe='1m' AND g.resolved_at_utc IS NULL
		   AND g.window_open_utc >= $1 AND g.window_open_utc < $2`, w.Start, w.EndExclusive)
	if unresolved != 0 {
		t.Fatalf("%d trade gap(s) stayed unresolved after the repair rerun", unresolved)
	}
	// The gap rows were RESOLVED, never deleted.
	stillThere := countIn(ctx, t, pool,
		`SELECT count(*) FROM market_gaps g JOIN market_series s ON s.series_id = g.series_id
		 WHERE s.series_kind='trade' AND s.timeframe='1m'
		   AND g.window_open_utc >= $1 AND g.window_open_utc < $2`, w.Start, w.EndExclusive)
	if stillThere != 120 {
		t.Fatalf("gap rows after repair = %d, want the same 120 rows, resolved not deleted", stillThere)
	}
}

func TestSimpleCheckpointNeverMovesBackwardsAndRepairStillHappens(t *testing.T) {
	ctx, pool, _, sess, cfg := openSimpleSession(t, func(c *SimpleBackfillConfig) {
		c.Streams.Mark1m, c.Streams.Funding, c.Streams.OpenInterest = false, false, false
		c.Aggregation.PersistAggregates = false
		c.Aggregation.Timeframes = nil
		c.Limits.KlineLimit = 300
	})
	t.Cleanup(func() {
		cleanupRunFixtures(context.Background(), t, pool)
		cleanupSimpleFixtures(context.Background(), t, pool)
	})
	later := simpleFixtureWindow(t, 220)
	earlier := FixedWindow{Start: later.Start.Add(-4 * time.Hour), EndExclusive: later.Start}

	// The LATER window first, so the watermark already sits at its end.
	engLater := newSimpleEngine(t, cfg, later, simpleFakeVenue(later, 240, time.Hour, nil))
	if _, err := engLater.Execute(ctx, sess); err != nil {
		t.Fatalf("later window: %v", err)
	}
	// Now the EARLIER window, which a watermark-only resume would skip.
	engEarlier := newSimpleEngine(t, cfg, earlier, simpleFakeVenue(earlier, 240, time.Hour, nil))
	if _, err := engEarlier.Execute(ctx, sess); err != nil {
		t.Fatalf("earlier window: %v", err)
	}
	if got := engEarlier.Totals().NewRecords; got != 240 {
		t.Fatalf("the earlier window wrote %d rows, want 240: a trailing watermark must not skip needed work", got)
	}
	var wm time.Time
	if err := pool.QueryRow(ctx,
		`SELECT max(last_complete_close_exclusive_utc) FROM market_sync_watermarks
		 WHERE stream_kind='trade_candles' AND last_complete_close_exclusive_utc <= $1`,
		later.EndExclusive).Scan(&wm); err != nil {
		t.Fatal(err)
	}
	if !wm.Equal(later.EndExclusive) {
		t.Fatalf("checkpoint = %s, want it to stay at the later window end %s", wm, later.EndExclusive)
	}
}

func TestSimpleErrorsNeverEchoTargetMaterial(t *testing.T) {
	// A canary DSN that is never reachable: every refusal must stay vetted.
	const host, user, pass = "canary-host.example.invalid", "canaryuser", "CANARYs3cr3t"
	cfg := simpleTestConfig()
	dsn := fmt.Sprintf("postgres://%s:%s@%s:5433/canarydb?sslmode=disable", user, pass, host)
	_, _, err := PrevalidateSimpleTarget(dsn, cfg)
	if err == nil {
		t.Fatal("the canary target must be refused")
	}
	msg := SafeErrorMessage(err)
	for _, needle := range []string{host, user, pass, "canarydb", "postgres://", "sslmode"} {
		if strings.Contains(msg, needle) {
			t.Fatalf("the safe message echoed %q: %q", needle, msg)
		}
	}
}
