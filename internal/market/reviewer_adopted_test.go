package market

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Adopted independent property probes.
//
// PROVENANCE: these ten tests are the independent required-property probes
// from the Reviewer's round-1 harness
// `reviewer_regression_test.go`, SHA-256
// edd37167cdb328875bf0091b1f60bc3d2a4256fa7270d8d1404e1e0e3c9babed,
// supplied with the review report
// `BOUNDED_RUNNER_R1_REVIEW.md`, SHA-256
// df6fdbc78fef206836829dfa710f3fbc6f368e264e5769ea7aabee77ae78592c
// (proof_hashes.json SHA-256
// dfe8b1393c82a1978c407cb721e35de9a69c559a1b0051931e17fca6bf304622).
//
// Eight of them failed against r1, plus two that failed on the authorized
// local disposable database. They are adopted here so the corrected behaviour
// stays pinned by the ORIGINAL assertions. Adaptation is minimal and limited
// to:
//   - Go formatting and names prefixed `TestAdoptedReviewer…`;
//   - the new, scoped `ResolveGaps(ctx, GapScope, …)` signature;
//   - the mandatory journal directory for bounded execution;
//   - permit objects that now must state Replay/Aggregates explicitly.
//
// No assertion was weakened, inverted or deleted. All permit objects are
// synthetic in-memory test data; no execution permit file exists in the
// repository, and no probe opens a Neon connection or a public request.

// BR-02: overlapping reservations must not both spend the same allowance.
func TestAdoptedReviewerOverlappingReservationsRespectCeiling(t *testing.T) {
	b := testBudget()
	b.DataRows = 10
	l, _ := NewLedger(b, "rv-reservations", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
	a, err := l.ReserveDB(DBPlan{DataRows: 8})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.ReserveDB(DBPlan{DataRows: 8})
	if err != nil {
		// Correct behaviour: the second reservation is refused because the
		// first one holds the capacity.
		a.Release(0)
		return
	}
	a.Commit(DBPlan{DataRows: 8})
	c.Commit(DBPlan{DataRows: 8})
	if l.Snapshot().DataRows > b.DataRows {
		t.Fatalf("overlapping reservations committed %d rows against ceiling %d",
			l.Snapshot().DataRows, b.DataRows)
	}
}

// BR-05: a retry must not be issued once the weight allowance is spent.
func TestAdoptedReviewerActualRunnerChargesRetryWeight(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		if hits == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			return
		}
		w.WriteHeader(200)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	pc, err := newTestPublicClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	pc.Sleep = func(context.Context, time.Duration) error { return nil }
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = false
	w := dayWindow(t, "2026-12-01")
	w.EndExclusive = w.Start.Add(4 * time.Hour)
	b := testBudget()
	b.ReservedWeight = 10
	b.MaxBatchRows = 500
	b.MetadataRows = 1000
	r, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: w, RunID: "rv-http", Cfg: cfg, Client: pc, Sink: newFakeSink(),
		Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: t.TempDir(),
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Finish(false) })
	_, _ = r.Run(context.Background())
	u := r.Usage()
	t.Logf("actual HTTP attempts=%d retries=%d precharged weight=%d; transport hits=%d",
		u.HTTPAttempts, u.Retries, u.ReservedWeight, hits)
	if hits > 1 {
		t.Fatal("second 10-weight request issued after sole 10-weight allowance was spent")
	}
}

// BR-01: a restart of a spent run must not be treated as fresh.
func TestAdoptedReviewerNilPriorDoesNotResetSpentRun(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = false
	b := testBudget()
	b.LogicalCalls = 50
	b.HTTPAttempts = 100
	b.ReservedWeight = 2000
	b.MaxBatchRows = 5000
	b.DataRows = 5000
	b.RevisionRows = 5000
	b.MetadataRows = 5000
	b.Queries = 200000
	b.RelationGrowthBytes = 1 << 30
	dir := t.TempDir()
	short := FixedWindow{Start: w.Start, EndExclusive: w.Start.Add(4 * time.Hour)}

	// A first attempt spends part of the allowance, then stops.
	first, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: short, RunID: "rv-restart", Cfg: cfg,
		Client: &fakeVenue{tf: TF1m, start: short.Start, bars: 240}, Sink: newFakeSink(),
		Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: dir,
		Now:   func() time.Time { return short.EndExclusive.Add(time.Hour) },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := first.Run(context.Background()); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	spent := first.Usage()
	if spent.LogicalCalls == 0 {
		t.Fatal("first attempt spent nothing; probe cannot distinguish a reset")
	}
	// Release the writer lock WITHOUT closing: this models an attempt that
	// stopped without finishing cleanly.
	if err := first.Journal().Release(); err != nil {
		t.Fatal(err)
	}

	// The restart supplies NO prior usage at all.
	restarted, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: short, RunID: "rv-restart", Cfg: cfg,
		Client: &fakeVenue{tf: TF1m, start: short.Start, bars: 240}, Sink: newFakeSink(),
		Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: dir,
		Now:   func() time.Time { return short.EndExclusive.Add(time.Hour) },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		// A refusal is also correct behaviour: nothing was reset.
		return
	}
	t.Cleanup(func() { _ = restarted.Finish(false) })
	if restarted.Usage().LogicalCalls == 0 {
		t.Fatal("same spent run/window accepted as fresh with nil prior; no durable first-use proof")
	}
}

// BR-04: a non-verify-full TLS pool must not reach the permitted class.
func TestAdoptedReviewerRejectsInsecureTLSClass(t *testing.T) {
	const dsn = "postgres://u:synthetic@ep-synthetic.aws.neon.tech:5432/qtrsdb?sslmode=require"
	w := dayWindow(t, "2026-12-01")
	sha := strings.Repeat("a", 64)
	p := validPermit(t, w, sha, "ep-synthetic.aws.neon.tech:5432/qtrsdb/u")
	pool := mustPoolConfig(t, dsn)
	if pool.Config().ConnConfig.TLSConfig == nil {
		t.Fatal("test setup lacks TLS")
	}
	t.Logf("synthetic TLS InsecureSkipVerify=%t ServerNamePresent=%t",
		pool.Config().ConnConfig.TLSConfig.InsecureSkipVerify,
		pool.Config().ConnConfig.TLSConfig.ServerName != "")
	if NewStore(pool, StoreOptions{Permit: p, ConfigSHA256: sha, Window: w}).TargetClass() == TargetNeonBounded {
		t.Fatal("non-verify-full TLS pool upgraded to permitted Neon class without dialing")
	}
}

// BR-04: a pooler endpoint must not reach the permitted class.
func TestAdoptedReviewerRejectsPoolerClass(t *testing.T) {
	const dsn = "postgres://u:synthetic@ep-synthetic-pooler.aws.neon.tech:5432/qtrsdb?sslmode=verify-full"
	w := dayWindow(t, "2026-12-01")
	sha := strings.Repeat("a", 64)
	p := validPermit(t, w, sha, "ep-synthetic-pooler.aws.neon.tech:5432/qtrsdb/u")
	if NewStore(mustPoolConfig(t, dsn), StoreOptions{Permit: p, ConfigSHA256: sha, Window: w}).TargetClass() == TargetNeonBounded {
		t.Fatal("pooler target upgraded despite required direct-endpoint scope")
	}
}

// BR-03: a foreign run prefix, a forbidden replay and a forbidden derived
// series must all be refused.
func TestAdoptedReviewerBatchBindsExactRunAndReplayAndAggregateChoice(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	p := validPermit(t, w, strings.Repeat("a", 64), "ep-synthetic.aws.neon.tech:5432/db/u")
	p.ReplayAllowed = false
	p.PersistAggregates = false
	s := &Store{opts: StoreOptions{Permit: p}}
	b := Batch{
		ID: p.RunID + "OTHER" + BatchIDSeparator + "trade", Series: tradeSeries(TF5m.Code, ProvenanceDerived),
		Stream: StreamTradeCandles, FromOpen: w.Start, ToCloseExclusive: w.EndExclusive,
		RowCount: 1, Replay: true,
	}
	if err := s.bindBatchToPermit(b); err == nil {
		t.Fatal("foreign run prefix + forbidden replay + forbidden derived series all accepted by binding")
	}
	// Each condition must also be refused on its own.
	for name, mutate := range map[string]func(*Batch){
		"foreign run": func(x *Batch) {
			x.Series = tradeSeries(TF1m.Code, ProvenanceNative)
			x.Replay = false
		},
		"forbidden replay": func(x *Batch) {
			x.ID = BatchIDFor(p.RunID, "trade", TF1m.Code, 1, true)
			x.Series = tradeSeries(TF1m.Code, ProvenanceNative)
			x.Replay = true
		},
		"forbidden derived": func(x *Batch) {
			x.ID = BatchIDFor(p.RunID, "trade", TF5m.Code, 1, false)
			x.Replay = false
			x.Series = tradeSeries(TF5m.Code, ProvenanceDerived)
		},
	} {
		probe := b
		mutate(&probe)
		if err := s.bindBatchToPermit(probe); err == nil {
			t.Fatalf("%s was accepted by binding", name)
		}
	}
}

// BR-01: a prior usage record must never grant negative credit.
func TestAdoptedReviewerPriorUsageCannotBeNegativeCredit(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	prior := &Usage{RunID: "rv-credit", Window: w.String(), DataRows: -1000, ReservedWeight: -1000}
	if _, err := NewLedger(testBudget(), "rv-credit", w, prior, time.Now().UTC()); err == nil {
		t.Fatal("negative prior usage accepted as budget credit")
	}
}

// BR-06: the shipped collector configuration must still collect open interest.
func TestAdoptedReviewerDefaultCollectorOILimitStillWorks(t *testing.T) {
	cfg := collectorConfig(t)
	cfg.Collection.TradeCandles = false
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = true
	cfg.Backfill.BatchLimit = 1000
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	// Loopback transport only: no public request is made.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("limit"); got != "500" {
			t.Errorf("open interest requested limit=%s, want the endpoint maximum 500", got)
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	pc, err := newTestPublicClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}

	// The real collector, with the real PublicClient, over loopback.
	coll, err := NewCollector(cfg, pc, nil)
	if err != nil {
		t.Fatalf("collector: %v", err)
	}
	coll.Now = func() time.Time { return time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC) }
	coll.Sleep = func(context.Context, time.Duration) error { return nil }
	coll.RequestBudget = 2
	if _, err := coll.Backfill(context.Background()); err != nil && !strings.Contains(err.Error(), "budget") {
		t.Fatalf("existing shipped collector passes shared 1000 limit to OI and now fails locally: %v", err)
	}
	if pc.Requests() == 0 {
		t.Fatal("the collector issued no open-interest request at all")
	}
}

// BR-02 (DB): a zero revision ceiling must stop a correction before it commits.
func TestAdoptedReviewerRevisionBudgetBlocksRealStoreCorrection(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 156)
	w.EndExclusive = w.Start.Add(5 * time.Minute)
	prefix, _ := runFixture()
	id := tradeSeries(TF1m.Code, ProvenanceNative)
	rows := fixtureTradeCandlesTF(w.Start, 5, 1000, TF1m, ProvenanceNative)
	if _, err := store.ApplyTradeBatch(ctx, Batch{
		ID: prefix + "revision-base", Series: id, Stream: StreamTradeCandles,
		FromOpen: w.Start, ToCloseExclusive: w.EndExclusive, RowCount: 5}, rows, nil, nil); err != nil {
		t.Fatalf("fixture setup failed: %v", err)
	}
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.PersistAggregates = false
	b := testBudget()
	b.RevisionRows = 0
	b.Queries = 200000
	b.MetadataRows = 1000
	r, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeReplay, Window: w, RunID: prefix + "revision-budget", Cfg: cfg,
		Client: &fakeVenue{tf: TF1m, start: w.Start, bars: 5}, Sink: store, Budget: b,
		KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: t.TempDir(),
		Now:   func() time.Time { return w.EndExclusive.Add(time.Hour) },
		Sleep: func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Finish(false) })
	store.SetLedger(r.Ledger())
	_, err = r.Run(ctx)
	u := r.Usage()
	t.Logf("run_error=%v inserted=%d correction_revisions=%d ceiling=%d",
		err, u.DataRows, u.RevisionRows, b.RevisionRows)
	var revisions int
	if qerr := pool.QueryRow(ctx,
		`SELECT count(*) FROM market_candle_corrections WHERE open_time_utc >= $1 AND open_time_utc < $2`,
		w.Start, w.EndExclusive).Scan(&revisions); qerr != nil {
		t.Fatal("verification query failed")
	}
	if revisions > 0 {
		t.Fatalf("committed %d correction records despite zero allowed revision rows", revisions)
	}
}

// BR-07 (DB): a trade arrival must not resolve an open-interest gap.
func TestAdoptedReviewerTradeCannotResolveOpenInterestGap(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 164)
	prefix, _ := runFixture()
	anchor := tradeSeries(TF1m.Code, ProvenanceNative)
	gap := Gap{Series: withTimeframe(anchor, "5m"), WindowOpen: w.Start,
		WindowCloseExclusive: w.Start.Add(5 * time.Minute),
		Reason:               GapMissingBars, ExpectedBars: 1, PresentBars: 0}
	if n, err := store.RecordGapsOnly(ctx, GapOnlyBatch{
		ID: prefix + "oi-gap", Series: anchor, Stream: StreamOpenInterest,
		Window: w, Gaps: []Gap{gap}}); err != nil || n != 1 {
		t.Fatalf("OI fixture gap setup failed: n=%d err=%v", n, err)
	}
	candles := fixtureTradeCandlesTF(w.Start, 1, 0, TF1m, ProvenanceNative)
	if _, err := store.ApplyTradeBatch(ctx, Batch{
		ID: prefix + "trade-filled", Series: anchor, Stream: StreamTradeCandles,
		FromOpen: w.Start, ToCloseExclusive: w.Start.Add(time.Minute), RowCount: 1},
		candles, nil, nil); err != nil {
		t.Fatalf("trade fixture setup failed: %v", err)
	}
	n, err := store.ResolveGaps(ctx,
		GapScope{Series: anchor, Stream: StreamTradeCandles, Timeframe: TF1m.Code, Window: w},
		[]time.Time{w.Start}, prefix+"trade-resolver")
	if err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("trade/1m arrival resolved %d open-interest/5m gap(s), with no OI observation supplied", n)
	}

	// Positive control: the OI gap resolves only when an actual OI
	// observation for that window exists and the scope is the OI stream.
	v := MustParseDec("1234.5")
	obs := []OpenInterestObservation{{
		Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures,
		ContractType: ActiveContractType(), Environment: EnvironmentProductionPublic,
		SourceKind: SourceRESTPublic, Period: TF5m.Code, ObservedEventAt: w.Start,
		OpenInterestBase: &v, Unit: OIUnitBaseContracts, SourcePayloadSHA: "adopted-oi",
		Temporal: Temporal{SourceEventTime: w.Start, ObservedAt: w.Start.Add(time.Second),
			IngestedAt: w.Start.Add(2 * time.Second), AvailabilityAt: w.Start.Add(time.Second)},
	}}
	if _, err := store.ApplyOpenInterestBatch(ctx, Batch{
		ID: prefix + "oi-filled", Series: anchor, Stream: StreamOpenInterest,
		FromOpen: w.Start, ToCloseExclusive: w.Start.Add(5 * time.Minute), RowCount: 1,
		ResolveGapOpens: []time.Time{w.Start}, OpenInterestPeriod: TF5m.Code},
		obs, nil, nil, nil); err != nil {
		t.Fatalf("open interest repair failed: %v", err)
	}
	var resolved int
	if err := pool.QueryRow(ctx, `
SELECT count(*) FROM market_gaps
WHERE window_open_utc = $1 AND timeframe = '5m' AND resolved_at_utc IS NOT NULL`,
		w.Start).Scan(&resolved); err != nil {
		t.Fatal(err)
	}
	if resolved != 1 {
		t.Fatalf("a genuine open-interest repair resolved %d gap(s), want 1", resolved)
	}
}

// Reviewer cleanup check, adopted: the local target must end clean, with the
// six pre-existing identities and four migrations untouched.
func TestAdoptedReviewerFinalLocalStateIsClean(t *testing.T) {
	ctx, pool, _ := openMarketTestStore(t)
	for _, table := range []string{
		"market_trade_candles", "market_mark_candles", "market_funding_events",
		"market_open_interest_observations", "market_open_interest_aggregates",
		"market_candle_corrections", "market_gaps", "market_ingest_batches",
		"market_sync_watermarks",
	} {
		var n int
		// Table names are fixed test constants, never producer input.
		if err := pool.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil {
			t.Fatal("post-test state query failed")
		}
		t.Logf("post-test %s=%d", table, n)
		if n != 0 {
			t.Errorf("retained row(s) in %s; do not widen cleanup", table)
		}
	}
	var identities, migrations int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM market_series").Scan(&identities); err != nil {
		t.Fatal("identity count failed")
	}
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM schema_migrations").Scan(&migrations); err != nil {
		t.Fatal("migration count failed")
	}
	t.Logf("post-test identities=%d schema_migrations=%d; prior six identity rows never deleted",
		identities, migrations)
	if identities != 6 || migrations != 4 {
		t.Fatal("retained state count changed")
	}
}
