package market

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Offline probes for correction round SIMPLE-REST/r2.
//
// Several of these are ADOPTED from the independent Reviewer harness
// (simple-rest-r1-review/independent_properties_test.go). Adopted assertions
// are replicated as they were written, never weakened, and extended where r2
// requires a stronger property. Nothing here opens a database connection or
// calls a public venue: the only network is a loopback stub.

// --- SRT-01: one allowlisted dial target, no fallback ----------------------

// TestAdoptedReviewerSimpleRejectsForeignHostFallbackBeforeDial is the
// Reviewer's probe, kept verbatim in its assertion: a keyword DSN that carries
// a second host must never produce an effective configuration with fallback
// targets. The r1 code accepted it because it only matched the FIRST host.
func TestAdoptedReviewerSimpleRejectsForeignHostFallbackBeforeDial(t *testing.T) {
	cfg := simpleTestConfig()
	cfg.Target.Host = "ep-allowed.aws.neon.tech"
	cfg.Target.Port = 5432
	cfg.Target.Database = "db"
	cfg.Target.Role = "role"
	cfg.Target.RequireNeonDirectTLS = true
	dsn := "host=ep-allowed.aws.neon.tech,ep-other.aws.neon.tech port=5432 user=role " +
		"password=synthetic dbname=db sslmode=verify-full"
	facts, effective, err := PrevalidateSimpleTarget(dsn, cfg)
	if err != nil {
		// Refused before any dial: this is the required behaviour.
		if !errors.Is(err, ErrTargetNotAllowlisted) {
			t.Fatalf("refusal must be the allowlist class, got %v", err)
		}
		return
	}
	cc, e := pgx.ParseConfig(effective)
	if e != nil {
		t.Fatal("test setup parse failed")
	}
	if len(cc.Fallbacks) > 0 {
		t.Fatalf("static allowlist accepted %d fallback targets; first-host-match=%t",
			len(cc.Fallbacks), facts.MatchesAllowlist)
	}
}

// TestSimpleRefusesEveryMultiHostForm covers the synthetic forms a multi-host
// or fallback target can arrive in, with NO external dial: keyword host lists,
// keyword hostaddr lists, a URL host list, and a port list. Each must be
// refused by the static check, before a socket exists.
func TestSimpleRefusesEveryMultiHostForm(t *testing.T) {
	cases := map[string]string{
		"keyword host list": "host=127.0.0.1,10.0.0.9 port=5433 user=qtrs_p4_test_runner_r2 " +
			"dbname=qtrs_p4_test_disposable_r2 sslmode=disable",
		"keyword hostaddr list": "host=127.0.0.1 hostaddr=127.0.0.1,10.0.0.9 port=5433 " +
			"user=qtrs_p4_test_runner_r2 dbname=qtrs_p4_test_disposable_r2 sslmode=disable",
		"url host list": "postgres://qtrs_p4_test_runner_r2:pw@127.0.0.1:5433,10.0.0.9:5433/" +
			"qtrs_p4_test_disposable_r2?sslmode=disable",
		"keyword port list": "host=127.0.0.1 port=5433,5434 user=qtrs_p4_test_runner_r2 " +
			"dbname=qtrs_p4_test_disposable_r2 sslmode=disable",
	}
	for name, dsn := range cases {
		t.Run(name, func(t *testing.T) {
			cfg := simpleTestConfig()
			if _, _, err := PrevalidateSimpleTarget(dsn, cfg); !errors.Is(err, ErrTargetNotAllowlisted) {
				t.Fatalf("error = %v, want ErrTargetNotAllowlisted", err)
			}
		})
	}
}

// TestSimpleSingleTargetFactIsProvenNotAssumed checks that the approved,
// single-host form is accepted AND reports the fact it proved.
func TestSimpleSingleTargetFactIsProvenNotAssumed(t *testing.T) {
	cfg := simpleTestConfig()
	dsn := "postgres://qtrs_p4_test_runner_r2:pw@127.0.0.1:5433/qtrs_p4_test_disposable_r2?sslmode=disable"
	facts, effective, err := PrevalidateSimpleTarget(dsn, cfg)
	if err != nil {
		t.Fatalf("the approved single target must be accepted: %v", err)
	}
	if !facts.SingleDialTarget || !facts.MatchesAllowlist {
		t.Fatalf("facts = %+v", facts)
	}
	cc, err := pgx.ParseConfig(effective)
	if err != nil {
		t.Fatal(err)
	}
	if len(cc.Fallbacks) != 0 {
		t.Fatalf("effective configuration carries %d fallback target(s)", len(cc.Fallbacks))
	}
}

// --- SRT-05: a positive statement bound can never become unlimited --------

func TestSimpleStatementBoundRoundsUpAndNeverBecomesZero(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want int64
	}{
		{500 * time.Microsecond, 1},
		{1 * time.Microsecond, 1},
		{1500 * time.Microsecond, 2},
		{30 * time.Second, 30000},
	}
	for _, c := range cases {
		got, err := statementBoundMS(c.in)
		if err != nil {
			t.Fatalf("%s: %v", c.in, err)
		}
		if got != c.want {
			t.Fatalf("%s became SET LOCAL statement_timeout=%d, want %d", c.in, got, c.want)
		}
		if got == 0 {
			t.Fatalf("%s became UNLIMITED", c.in)
		}
	}
	if _, err := statementBoundMS(0); !errors.Is(err, ErrStatementBoundUnsupported) {
		t.Fatalf("zero bound error = %v", err)
	}
}

func TestSimpleWithOpCancelsOnlyAfterTheCallReturns(t *testing.T) {
	var inner context.Context
	err := withOp(context.Background(), 50*time.Millisecond, func(c context.Context) error {
		inner = c
		if err := c.Err(); err != nil {
			return fmt.Errorf("deadline already expired inside the operation: %w", err)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if inner.Err() == nil {
		t.Fatal("the operation context was not cancelled after the call returned")
	}
	if _, ok := inner.Deadline(); !ok {
		t.Fatal("the operation ran without a deadline")
	}
}

// --- SRT-07: commit-outcome classification --------------------------------

// TestAdoptedReviewerSimpleEOFCommitIsUnknown is the Reviewer's probe.
func TestAdoptedReviewerSimpleEOFCommitIsUnknown(t *testing.T) {
	if !isLostAckError(io.EOF) {
		t.Fatal("plain io.EOF after COMMIT is not classified UNKNOWN")
	}
}

func TestSimpleCommitOutcomeClassificationUsesTypedErrors(t *testing.T) {
	unknown := map[string]error{
		"plain EOF":          io.EOF,
		"wrapped EOF":        fmt.Errorf("commit: %w", io.EOF),
		"unexpected EOF":     io.ErrUnexpectedEOF,
		"net closed":         fmt.Errorf("write: %w", net.ErrClosed),
		"connection reset":   fmt.Errorf("write: %w", syscall.ECONNRESET),
		"broken pipe":        fmt.Errorf("write: %w", syscall.EPIPE),
		"op error timeout":   &net.OpError{Op: "write", Err: syscall.ETIMEDOUT},
		"context deadline":   context.DeadlineExceeded,
		"context cancelled":  context.Canceled,
		"opaque driver text": errors.New("conn busy"),
	}
	for name, err := range unknown {
		if !isLostAckError(err) {
			t.Errorf("%s: classified as a PROVEN failure; the outcome is not provable", name)
		}
	}
	proven := map[string]error{
		"server rejection": &pgconn.PgError{Code: "40001", Message: "could not serialize access"},
		"wrapped server rejection": fmt.Errorf("commit: %w",
			&pgconn.PgError{Code: "23505", Message: "duplicate key value"}),
	}
	for name, err := range proven {
		if isLostAckError(err) {
			t.Errorf("%s: an explicit PostgreSQL rejection proves the transaction did not commit", name)
		}
	}
}

// --- SRT-06: spacing at the common pre-Do boundary ------------------------

// TestAdoptedReviewerSimpleMinimumSpacingCoversStreamTransitions is the
// Reviewer's probe: the funding -> open-interest transition must still respect
// the configured minimum spacing.
func TestAdoptedReviewerSimpleMinimumSpacingCoversStreamTransitions(t *testing.T) {
	var at []time.Time
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		at = append(at, time.Now())
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	cfg := simpleTestConfig()
	cfg.Streams.Trade1m, cfg.Streams.Mark1m = false, false
	cfg.Aggregation.PersistAggregates = false
	cfg.Aggregation.Timeframes = nil
	cfg.Limits.MinRequestSpacing = 100 * time.Millisecond
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	eng, err := NewSimpleBackfill(cfg, FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	pc, err := NewLoopbackVenueClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	eng.SetClient(pc)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	eng.Instrument(ctx)
	if _, err := eng.Execute(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if len(at) < 2 {
		t.Fatal("control did not issue both funding and OI calls")
	}
	if delta := at[1].Sub(at[0]); delta < cfg.Limits.MinRequestSpacing {
		t.Fatalf("funding -> OI Do spacing=%s, configured minimum=%s", delta, cfg.Limits.MinRequestSpacing)
	}
	if eng.HTTPUsage().SpacingWaits == 0 {
		t.Fatal("no pre-Do spacing wait was recorded")
	}
	if !eng.NoProvenSession() {
		t.Fatal("the engine wrote without a proven session")
	}
}

// TestSimpleSpacingWaitsAreMeasuredNotFixed proves the property without
// depending on wall-clock precision: the recorded waits are what is actually
// missing since the previous Do, there is NO wait before the first Do, and a
// sub-millisecond configuration never produces a 100ms wait.
func TestSimpleSpacingWaitsAreMeasuredNotFixed(t *testing.T) {
	for _, spacing := range []time.Duration{100 * time.Millisecond, 333 * time.Microsecond} {
		t.Run(spacing.String(), func(t *testing.T) {
			var waits []time.Duration
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`[]`))
			}))
			defer srv.Close()
			cfg := simpleTestConfig()
			cfg.Streams.Trade1m, cfg.Streams.Mark1m = false, false
			cfg.Aggregation.PersistAggregates = false
			cfg.Aggregation.Timeframes = nil
			cfg.Limits.MinRequestSpacing = spacing
			from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
			eng, err := NewSimpleBackfill(cfg, FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}, nil)
			if err != nil {
				t.Fatal(err)
			}
			pc, err := NewLoopbackVenueClient(srv.URL)
			if err != nil {
				t.Fatal(err)
			}
			eng.SetClient(pc)
			// The wait is recorded instead of slept, so the assertion is on the
			// decision rather than on scheduler timing.
			eng.SetSleep(func(_ context.Context, d time.Duration) error {
				waits = append(waits, d)
				return nil
			})
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			eng.Instrument(ctx)
			if _, err := eng.Execute(ctx, nil); err != nil {
				t.Fatal(err)
			}
			for _, w := range waits {
				if w > spacing {
					t.Fatalf("waited %s for a configured minimum of %s", w, spacing)
				}
				if w <= 0 {
					t.Fatalf("recorded a non-positive wait %s", w)
				}
			}
			if spacing < time.Millisecond {
				for _, w := range waits {
					if w >= 100*time.Millisecond {
						t.Fatalf("a %s minimum produced a %s wait", spacing, w)
					}
				}
			}
		})
	}
}

func TestSimpleNoSpacingWaitBeforeTheFirstDo(t *testing.T) {
	cfg := simpleTestConfig()
	cfg.Limits.MinRequestSpacing = time.Hour
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	eng, err := NewSimpleBackfill(cfg, FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	slept := 0
	eng.SetSleep(func(context.Context, time.Duration) error { slept++; return nil })
	if err := eng.spaceBeforeDo(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slept != 0 {
		t.Fatalf("waited %d time(s) before the very first request", slept)
	}
	if err := eng.spaceBeforeDo(context.Background()); err != nil {
		t.Fatal(err)
	}
	if slept != 1 {
		t.Fatalf("second request waits = %d, want 1", slept)
	}
}

func TestSimpleSpacingWaitIsCancelable(t *testing.T) {
	cfg := simpleTestConfig()
	cfg.Limits.MinRequestSpacing = time.Hour
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	eng, err := NewSimpleBackfill(cfg, FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := eng.spaceBeforeDo(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := eng.spaceBeforeDo(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

// --- SRT-02: canonical keys and honest coverage ---------------------------

func TestSimpleCanonicalOIKeepsOneRowPerPeriodAndReportsDiscards(t *testing.T) {
	cfg := simpleTestConfig()
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w := FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return w.EndExclusive.Add(time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	ptf := TF5m
	var in []OpenInterestObservation
	mk := func(at time.Time) OpenInterestObservation {
		v := MustParseDec("1000.5")
		return OpenInterestObservation{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures, ContractType: ActiveContractType(),
			Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
			Period: "5m", ObservedEventAt: at, OpenInterestBase: &v, Unit: OIUnitBaseContracts,
			SourcePayloadSHA: "oi", Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Second),
				IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second)},
		}
	}
	for i := 0; i < 48; i++ { // 48 copies of ONE timestamp
		in = append(in, mk(w.Start))
	}
	in = append(in, mk(w.EndExclusive.Add(5*time.Minute))) // after the window
	in = append(in, mk(w.Start.Add(-5*time.Minute)))       // before the window
	in = append(in, mk(w.Start.Add(2*time.Minute)))        // not on a 5m boundary

	out, adm := eng.canonicalOIObservations(in, w, ptf)
	if len(out) != 1 {
		t.Fatalf("admitted %d observations from 48 copies of one period", len(out))
	}
	if adm.Returned != 51 || adm.Admitted != 1 || adm.DuplicateKeys != 47 ||
		adm.OutOfWindow != 2 || adm.Misaligned != 1 {
		t.Fatalf("admission = %+v", adm)
	}
	if adm.Discarded() != 50 {
		t.Fatalf("discarded = %d, want 50", adm.Discarded())
	}
	// Coverage must come from the unique expected period set.
	present := []time.Time{w.Start}
	if n := len(missingOpensIn(w, ptf, present)); n != 47 {
		t.Fatalf("missing periods = %d, want 47", n)
	}
	if got := coverageOf(w.ExpectedBars(ptf), 1, 47, false, false); got != "PARTIAL" {
		t.Fatalf("coverage = %s, want PARTIAL", got)
	}
}

func TestSimpleCanonicalCandlesSortDedupAndDropOutOfWindow(t *testing.T) {
	cfg := simpleTestConfig()
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w := FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return w.EndExclusive.Add(time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	mk := func(at time.Time) TradeCandle {
		return TradeCandle{
			Series: SeriesIdentity{Exchange: ExchangeBinance, MarketType: MarketTypeUSDMFutures,
				Symbol: ActiveSymbol(), ContractType: ActiveContractType(), SeriesKind: SeriesKindTrade,
				Timeframe: "1m", Environment: EnvironmentProductionPublic, Provenance: ProvenanceNative},
			OpenTime: at, CloseTimeExclusive: at.Add(time.Minute),
			Open: MustParseDec("1.0"), High: MustParseDec("2.0"), Low: MustParseDec("0.5"),
			Close: MustParseDec("1.5"), BaseVolume: MustParseDec("1"), QuoteVolume: MustParseDec("1"),
			TradeCount: 1, TakerBuyBase: MustParseDec("0.5"), TakerBuyQuote: MustParseDec("0.5"),
			IsFinal: true, SourcePayloadSHA: "x",
			Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Minute),
				IngestedAt: at.Add(2 * time.Minute), AvailabilityAt: at.Add(time.Minute)},
		}
	}
	in := []TradeCandle{
		mk(w.Start.Add(2 * time.Minute)),
		mk(w.Start),
		mk(w.Start), // duplicate key
		mk(w.Start.Add(time.Minute)),
		mk(w.EndExclusive), // the exclusive end is OUTSIDE the window
		mk(w.Start.Add(-time.Minute)),
	}
	out, adm := eng.canonicalTradeCandles(in, w, TF1m)
	if len(out) != 3 {
		t.Fatalf("admitted %d candles, want 3", len(out))
	}
	for i := 1; i < len(out); i++ {
		if !out[i-1].OpenTime.Before(out[i].OpenTime) {
			t.Fatal("admitted candles are not in canonical order")
		}
	}
	if adm.DuplicateKeys != 1 || adm.OutOfWindow != 2 {
		t.Fatalf("admission = %+v", adm)
	}
}

func TestSimpleContiguousProgressStopsAtTheFirstHole(t *testing.T) {
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	limit := from.Add(5 * time.Minute)
	p := presenceSet{}
	p.add(from)
	p.add(from.Add(time.Minute))
	p.add(from.Add(3 * time.Minute)) // a hole at minute 2
	got := contiguousVerifiedClose(from, TF1m, limit, p)
	if want := from.Add(2 * time.Minute); !got.Equal(want) {
		t.Fatalf("verified close = %s, want %s", got, want)
	}
	empty := contiguousVerifiedClose(from, TF1m, limit, presenceSet{})
	if !empty.IsZero() {
		t.Fatalf("verified close with nothing present = %s, want zero", empty)
	}
}

func TestSimpleWriteBoundaryRefusesAnOutOfWindowRecord(t *testing.T) {
	cfg := simpleTestConfig()
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w := FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return w.EndExclusive.Add(time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	id, err := cfg.SeriesFor(SeriesKindTrade, "1m", ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	at := w.EndExclusive // outside: the close is exclusive
	v := MustParseDec("1000")
	b := simpleBatch{
		id: "simple-probe", series: id, stream: StreamOpenInterest, period: "5m",
		fromOpen: w.Start, toClose: w.EndExclusive,
		oi: []OpenInterestObservation{{
			Symbol: ActiveSymbol(), MarketType: MarketTypeUSDMFutures, ContractType: ActiveContractType(),
			Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
			Period: "5m", ObservedEventAt: at, OpenInterestBase: &v, Unit: OIUnitBaseContracts,
			SourcePayloadSHA: "oi", Temporal: Temporal{SourceEventTime: at, ObservedAt: at.Add(time.Second),
				IngestedAt: at.Add(2 * time.Second), AvailabilityAt: at.Add(time.Second)},
		}},
	}
	if err := eng.admit(b); !errors.Is(err, ErrRecordRejectedAtWriteBoundary) {
		t.Fatalf("error = %v, want ErrRecordRejectedAtWriteBoundary", err)
	}
	// The window header itself is never widened to make the row fit.
	if !eng.window.EndExclusive.Equal(w.EndExclusive) {
		t.Fatal("the batch window was mutated")
	}
}

func TestSimpleWriteBoundaryRefusesACheckpointBeyondTheWindow(t *testing.T) {
	cfg := simpleTestConfig()
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w := FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}
	eng, err := NewSimpleBackfill(cfg, w, func() time.Time { return w.EndExclusive.Add(time.Hour) })
	if err != nil {
		t.Fatal(err)
	}
	id, err := cfg.SeriesFor(SeriesKindTrade, "1m", ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	b := simpleBatch{
		id: "simple-probe", series: id, stream: StreamTradeCandles,
		fromOpen: w.Start, toClose: w.EndExclusive,
		verifiedClose: w.EndExclusive.Add(time.Minute),
	}
	if err := eng.admit(b); !errors.Is(err, ErrRecordRejectedAtWriteBoundary) {
		t.Fatalf("error = %v, want ErrRecordRejectedAtWriteBoundary", err)
	}
}

// --- SRT-03: period-level gaps --------------------------------------------

func TestSimpleRefusedSpanProducesOneGapPerPeriod(t *testing.T) {
	cfg := simpleTestConfig()
	from := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	w := FixedWindow{Start: from, EndExclusive: from.Add(4 * time.Hour)}
	id, err := cfg.SeriesFor(SeriesKindTrade, "5m", ProvenanceNative)
	if err != nil {
		t.Fatal(err)
	}
	gaps := missingGapsFor(id, TF5m, w.Start, w.EndExclusive, presenceSet{}, GapVenueHistoryUnavailable)
	if len(gaps) != 48 {
		t.Fatalf("recorded %d gap row(s) for a refused 48-period span, want 48", len(gaps))
	}
	for i, g := range gaps {
		if g.ExpectedBars != 1 || g.PresentBars != 0 {
			t.Fatalf("gap %d = %+v: a period-level gap expects exactly one bar", i, g)
		}
		if !g.WindowCloseExclusive.Equal(g.WindowOpen.Add(5 * time.Minute)) {
			t.Fatalf("gap %d spans more than one period", i)
		}
	}
	// One supplied period can only resolve its own row.
	present := presenceSet{}
	present.add(w.Start)
	after := missingGapsFor(id, TF5m, w.Start, w.EndExclusive, present, GapMissingBars)
	if len(after) != 47 {
		t.Fatalf("after one repaired period %d gap row(s) remain, want 47", len(after))
	}
}
