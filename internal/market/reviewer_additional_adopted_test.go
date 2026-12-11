package market

// Adopted ADDITIONAL independent property probes (round 2).
//
// PROVENANCE: taken from the Reviewer's round-2 harness
// `reviewer_additional_test.go`, SHA-256
// ce9362b717a5142de3f2f240be83de5c16b96149d89dc9066264e8b0f6eb5ede,
// supplied with `BOUNDED_RUNNER_R2_FINAL_REVIEW.md`, SHA-256
// 07fb865fcd582d34bfb2515f2a8f49ee44d31ff20aacb12b427e3a8940d541c3
// (proof_hashes.json SHA-256
// 90d78268bee274377a964eb3c6bb836fdad63638db16d001e880a352ccca2643).
//
// All seven failed against r2 and are adopted here with their ASSERTIONS
// UNCHANGED, so the corrected behaviour stays pinned. Adaptation is limited to
// gofmt formatting and the journal phase argument where the API now requires
// it. Nothing was weakened, inverted or deleted. Permits are synthetic test
// data; no permit file, Neon connection, public request or real backfill is
// involved.

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"
)

func rvR2Config(t *testing.T, run string, dir string) RunnerConfig {
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.PersistAggregates = false
	w := dayWindow(t, "2026-12-01")
	w.EndExclusive = w.Start.Add(4 * time.Hour)
	b := testBudget()
	b.DataRows = 1000
	b.MetadataRows = 1000
	b.MaxBatchRows = 2000
	b.Queries = 10000
	return RunnerConfig{Mode: ModeExecute, Window: w, RunID: run, Cfg: cfg, Client: &fakeVenue{tf: TF1m, start: w.Start, bars: 240}, Sink: newFakeSink(), Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, JournalDir: dir, Sleep: func(context.Context, time.Duration) error { return nil }}
}

func TestR2ApprovedReplayReusesCumulativeJournal(t *testing.T) {
	cfg := rvR2Config(t, "rv-approved-replay", t.TempDir())
	p := validPermit(t, cfg.Window, strings.Repeat("a", 64), "ep-synthetic.aws.neon.tech:5432/db/u")
	p.RunID = cfg.RunID
	p.ReplayAllowed = true
	p.PersistAggregates = false
	p.Budget = cfg.Budget
	cfg.Permit = p
	r, err := NewBoundedRunner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(context.Background()); err != nil {
		_ = r.Finish(false)
		t.Fatal(err)
	}
	used := r.Usage().LogicalCalls
	if err := r.Finish(true); err != nil {
		t.Fatal(err)
	}
	cfg.Mode = ModeReplay
	replay, err := NewBoundedRunner(cfg)
	if err != nil {
		t.Fatalf("approved replay after completed execute refused instead of carrying %d spent calls: %v", used, err)
	}
	defer replay.Finish(false)
	if replay.Usage().LogicalCalls < used {
		t.Fatal("replay reset cumulative usage")
	}
}

func TestR2ActualEffectGrowthKeepsConcurrentCapacityReserved(t *testing.T) {
	b := testBudget()
	b.DataRows = 10
	l, _ := NewLedger(b, "rv-growth", dayWindow(t, "2026-12-01"), nil, time.Now())
	a, err := l.ReserveDB(DBPlan{DataRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	c, err := l.ReserveDB(DBPlan{DataRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.CheckActual(DBPlan{DataRows: 8}); err != nil {
		a.Release(0)
		c.Release(0)
		return
	}
	if err := c.CheckActual(DBPlan{DataRows: 8}); err != nil {
		a.Release(0)
		c.Release(0)
		return
	}
	a.Commit(DBPlan{DataRows: 8})
	c.Commit(DBPlan{DataRows: 8})
	if l.Snapshot().DataRows > b.DataRows {
		t.Fatalf("actual-effect checks both passed, then committed %d against ceiling %d", l.Snapshot().DataRows, b.DataRows)
	}
}

type rvFailJournalSink struct {
	fakeSink
	journal *Journal
	t       *testing.T
}

func (s *rvFailJournalSink) ApplyTradeBatch(ctx context.Context, b Batch, rows []TradeCandle, gaps []Gap, h map[string]string) (ApplyResult, error) {
	// Fault injection touches only this test's own journal directory, never DB or production data.
	if err := os.Mkdir(s.journal.Path()+".tmp", 0o700); err != nil {
		s.t.Fatal(err)
	}
	return s.fakeSink.ApplyTradeBatch(ctx, b, rows, gaps, h)
}
func TestR2JournalSettlementFailureStopsCompletion(t *testing.T) {
	cfg := rvR2Config(t, "rv-settle-error", t.TempDir())
	sink := &rvFailJournalSink{fakeSink: *newFakeSink(), t: t}
	cfg.Sink = sink
	r, err := NewBoundedRunner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	sink.journal = r.Journal()
	defer r.Finish(false)
	res, err := r.Run(context.Background())
	rec := r.Journal().Record()
	if err == nil && res.Outcome == "COMPLETED" && !rec.InFlight.isZero() {
		t.Fatalf("COMPLETED despite ignored journal settlement failure; durable in-flight data=%d, volatile used data=%d", rec.InFlight.DataRows, r.Usage().DataRows)
	}
}

func TestR2OIAggregatePayloadRespectsPermitChoice(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	p := validPermit(t, w, strings.Repeat("a", 64), "ep-synthetic.aws.neon.tech:5432/db/u")
	p.Streams = []StreamKind{StreamOpenInterest}
	p.PersistAggregates = false
	s := &Store{class: TargetNeonBounded, opts: StoreOptions{Permit: p}}
	b := Batch{ID: BatchIDFor(p.RunID, "oi", "5m", w.Start.Unix(), false), Series: tradeSeries(TF1m.Code, ProvenanceNative), Stream: StreamOpenInterest, FromOpen: w.Start, ToCloseExclusive: w.EndExclusive, RowCount: 1}
	if err := s.bindBatchToPermit(b); err != nil {
		return
	}
	if err := s.requirePayloadInPermit(b, []payloadRef{{label: "open interest aggregate", open: w.Start, closeExclusive: w.Start.Add(5 * time.Minute)}}); err == nil {
		t.Fatal("OI aggregate payload accepted through native anchor while permit forbids persisted aggregates")
	}
}

func TestR2FundingFullPageDoesNotCertifyCoverage(t *testing.T) {
	cfg := rvR2Config(t, "rv-funding-full-page", t.TempDir())
	cfg.Cfg.Collection.TradeCandles = false
	cfg.Cfg.Collection.FundingEvents = true
	cfg.FundingLimit = 1
	cfg.Client = &fakeVenue{fundTimes: []time.Time{cfg.Window.Start.Add(time.Hour)}}
	r, err := NewBoundedRunner(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Finish(false)
	res, err := r.Run(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range res.Availability {
		if a.Stream == StreamFunding && a.Complete {
			t.Fatalf("full funding page advertised complete=true, aggregate coverage_complete=%t, despite UNKNOWN note", res.CoverageComplete)
		}
	}
}

func TestR2IssuedSQLCannotExceedQueryCeiling(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 176)
	prefix, _ := runFixture()
	b := testBudget()
	b.Queries = 2
	l, err := NewLedger(b, prefix+"query", w, nil, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	r, err := l.ReserveDB(DBPlan{DataRows: 1, MetadataRows: 3, Queries: 1})
	if err != nil {
		t.Fatal(err)
	}
	rows := fixtureTradeCandlesTF(w.Start, 1, 0, TF1m, ProvenanceNative)
	_, err = store.ApplyTradeBatch(ctx, Batch{ID: prefix + "query", Series: rows[0].Series, Stream: StreamTradeCandles, FromOpen: w.Start, ToCloseExclusive: w.Start.Add(time.Minute), RowCount: 1, Reserve: r}, rows, nil, nil)
	t.Logf("query refusal=%v spent queries=%d ceiling=%d", err, l.Snapshot().Queries, b.Queries)
	if l.Snapshot().Queries > b.Queries {
		t.Fatalf("issued %d SQL statements before refusing hard ceiling %d", l.Snapshot().Queries, b.Queries)
	}
}

func TestR2StandaloneResolutionRespectsMetadataBudget(t *testing.T) {
	ctx, pool, store := openMarketTestStore(t)
	t.Cleanup(func() { cleanupRunFixtures(context.Background(), t, pool) })
	w := boundedFixtureWindow(t, 184)
	prefix, _ := runFixture()
	id := tradeSeries(TF1m.Code, ProvenanceNative)
	opens := []time.Time{w.Start, w.Start.Add(time.Minute), w.Start.Add(2 * time.Minute)}
	var gaps []Gap
	for _, open := range opens {
		gaps = append(gaps, Gap{Series: id, WindowOpen: open, WindowCloseExclusive: open.Add(time.Minute), Reason: GapMissingBars, ExpectedBars: 1, PresentBars: 0})
	}
	if _, err := store.RecordGapsOnly(ctx, GapOnlyBatch{ID: prefix + "meta-gaps", Series: id, Stream: StreamTradeCandles, Window: w, Gaps: gaps}); err != nil {
		t.Fatal(err)
	}
	rows := fixtureTradeCandlesTF(w.Start, 3, 0, TF1m, ProvenanceNative)
	if _, err := store.ApplyTradeBatch(ctx, Batch{ID: prefix + "meta-data", Series: id, Stream: StreamTradeCandles, FromOpen: w.Start, ToCloseExclusive: w.Start.Add(3 * time.Minute), RowCount: 3}, rows, nil, nil); err != nil {
		t.Fatal(err)
	}
	b := testBudget()
	b.MetadataRows = 1
	l, _ := NewLedger(b, prefix+"meta", w, nil, time.Now())
	store.SetLedger(l)
	n, err := store.ResolveGaps(ctx, GapScope{Series: id, Stream: StreamTradeCandles, Timeframe: "1m", Window: w}, opens, prefix+"meta-resolve")
	if err == nil && n > 1 {
		t.Fatalf("resolved %d metadata rows under ceiling 1; ledger reports %d", n, l.Snapshot().MetadataRows)
	}
}
