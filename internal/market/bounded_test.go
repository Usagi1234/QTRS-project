package market

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Unit tests for the bounded runner, its budget ledger, the execution permit
// and the guard extension. No network and no database: the venue is a local
// httptest server or a fake, and the guard is exercised through pool
// configuration only.

func dayWindow(t *testing.T, day string) FixedWindow {
	t.Helper()
	w, err := ParseFixedWindow(day+"T00:00:00Z", dayAfter(t, day)+"T00:00:00Z")
	if err != nil {
		t.Fatalf("window: %v", err)
	}
	return w
}

func dayAfter(t *testing.T, day string) string {
	t.Helper()
	d, err := time.Parse("2006-01-02", day)
	if err != nil {
		t.Fatalf("day: %v", err)
	}
	return d.AddDate(0, 0, 1).Format("2006-01-02")
}

// ---- window validation (NMD-02: fixed window, not now-minus-days) ----

func TestFixedWindowValidation(t *testing.T) {
	now := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	lim := WindowLimits{Coarsest: TF4h, Max: MaxSmallBackfillWindow, Now: now, FinalityMargin: time.Minute}

	ok := dayWindow(t, "2026-12-01")
	if err := ok.Validate(lim); err != nil {
		t.Fatalf("a complete past UTC day must validate: %v", err)
	}
	if !ok.IsCompleteUTCDay() {
		t.Fatal("window should be recognised as one complete UTC day")
	}

	cases := map[string]struct {
		w    FixedWindow
		want error
	}{
		"inverted": {FixedWindow{Start: ok.EndExclusive, EndExclusive: ok.Start}, ErrWindowEmpty},
		"empty":    {FixedWindow{Start: ok.Start, EndExclusive: ok.Start}, ErrWindowEmpty},
		"misaligned to 4h": {FixedWindow{
			Start:        ok.Start.Add(time.Minute),
			EndExclusive: ok.EndExclusive.Add(time.Minute)}, ErrWindowNotAligned},
		"longer than one day": {FixedWindow{
			Start: ok.Start, EndExclusive: ok.EndExclusive.Add(24 * time.Hour)}, ErrWindowTooLong},
		"not yet complete": {FixedWindow{
			Start:        now.Truncate(24 * time.Hour),
			EndExclusive: now.Truncate(24 * time.Hour).Add(24 * time.Hour)}, ErrWindowNotComplete},
	}
	for name, tc := range cases {
		if err := tc.w.Validate(lim); !errors.Is(err, tc.want) {
			t.Fatalf("%s: got %v, want %v", name, err, tc.want)
		}
	}

	// Non-UTC bounds are refused rather than converted.
	loc := time.FixedZone("UTC+7", 7*3600)
	nonUTC := FixedWindow{Start: ok.Start.In(loc), EndExclusive: ok.EndExclusive.In(loc)}
	if err := nonUTC.Validate(lim); !errors.Is(err, ErrWindowNotUTC) {
		t.Fatalf("non-UTC bounds must be refused, got %v", err)
	}
}

func TestFixedWindowContainmentAndSubdivision(t *testing.T) {
	w := dayWindow(t, "2026-12-01")

	if err := w.RequireBar("bar", w.Start, w.Start.Add(time.Minute)); err != nil {
		t.Fatalf("first bar must be inside: %v", err)
	}
	// A bar whose close runs past the end escapes the window.
	if err := w.RequireBar("bar", w.EndExclusive.Add(-time.Minute), w.EndExclusive.Add(time.Minute)); !errors.Is(err, ErrOutsideWindow) {
		t.Fatal("a bar crossing the end must be refused")
	}
	if err := w.RequireInstant("event", w.EndExclusive); !errors.Is(err, ErrOutsideWindow) {
		t.Fatal("the exclusive end is not inside the window")
	}
	// A checkpoint exactly at the end IS allowed: that is a completed window.
	if err := w.RequireCheckpoint(w.EndExclusive); err != nil {
		t.Fatalf("checkpoint at the window end must be allowed: %v", err)
	}
	if err := w.RequireCheckpoint(w.EndExclusive.Add(time.Millisecond)); !errors.Is(err, ErrOutsideWindow) {
		t.Fatal("a checkpoint past the end must be refused")
	}

	if got := w.ExpectedBars(TF1m); got != 1440 {
		t.Fatalf("expected 1440 one-minute bars, got %d", got)
	}
	chunks := w.Subdivide(TF1m, 1000)
	if len(chunks) != 2 {
		t.Fatalf("1440 bars at 1000 per chunk = 2 chunks, got %d", len(chunks))
	}
	if !chunks[len(chunks)-1].EndExclusive.Equal(w.EndExclusive) {
		t.Fatal("the last chunk must end exactly at the window end, never past it")
	}
}

// ---- endpoint limits and weights (NMD-04) ----

func TestOpenInterestLimitIsNotInheritedFromKlines(t *testing.T) {
	if err := ValidateLimit(PathKlines, 1000); err != nil {
		t.Fatalf("1000 is a valid kline limit: %v", err)
	}
	if err := ValidateLimit(PathOpenInterestHist, 1000); !errors.Is(err, ErrLimitAboveEndpointMaximum) {
		t.Fatalf("forwarding the kline batch limit to open interest must be refused, got %v", err)
	}
	if err := ValidateLimit(PathOpenInterestHist, 500); err != nil {
		t.Fatalf("500 must be accepted for open interest: %v", err)
	}
	if err := ValidateLimit(PathKlines, 1501); !errors.Is(err, ErrLimitAboveEndpointMaximum) {
		t.Fatal("a kline limit above the endpoint maximum must be refused")
	}
}

func TestWeightsArePrechargedConservativelyWhileUnverified(t *testing.T) {
	// Every row is marked unverified in this round, so every charge must be
	// the endpoint's worst case rather than an optimistic tier.
	for _, path := range []string{PathKlines, PathMarkPriceKlines} {
		w, conservative, err := WeightFor(path, 100)
		if err != nil {
			t.Fatalf("%s: %v", path, err)
		}
		if !conservative {
			t.Fatalf("%s: an unverified table must charge conservatively", path)
		}
		max, _ := MaxWeightOf(path)
		if w != max {
			t.Fatalf("%s: charged %d, want the worst case %d", path, w, max)
		}
	}
	for _, spec := range EndpointTable() {
		if spec.Verified {
			t.Fatalf("%s claims verification that this round did not perform", spec.Path)
		}
		if strings.TrimSpace(spec.Note) == "" {
			t.Fatalf("%s must carry its caveat", spec.Path)
		}
	}
}

// ---- budget ledger (NMD-04) ----

func testBudget() Budget {
	return Budget{
		LogicalCalls: 4, HTTPAttempts: 6, Retries: 2, ReservedWeight: 40,
		WallClock: time.Minute, ConnectTimeout: 5 * time.Second, StatementTimeout: 5 * time.Second,
		DataRows: 100, RevisionRows: 10, MetadataRows: 50, Queries: 500, MaxBatchRows: 50,
		RelationGrowthBytes: 1 << 20, BytesPerDataRow: 400, BytesPerMetadataRow: 250,
	}
}

func TestZeroBudgetIsInvalidInBoundedMode(t *testing.T) {
	// A zero ceiling must never mean "unlimited" (the defect NMD-04 found).
	b := testBudget()
	b.LogicalCalls = 0
	if err := b.Validate(); !errors.Is(err, ErrBudgetInvalid) {
		t.Fatalf("zero logical_calls must be invalid, got %v", err)
	}
	b = testBudget()
	b.ReservedWeight = 0
	if err := b.Validate(); !errors.Is(err, ErrBudgetInvalid) {
		t.Fatalf("zero reserved_weight must be invalid, got %v", err)
	}
	b = testBudget()
	b.HTTPAttempts = b.LogicalCalls - 1
	if err := b.Validate(); !errors.Is(err, ErrBudgetInvalid) {
		t.Fatal("http_attempts below logical_calls must be invalid")
	}
}

func TestLedgerCountsCallsAttemptsRetriesAndWeightSeparately(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	l, err := NewLedger(testBudget(), "run-1", dayWindow(t, "2026-12-01"), nil, now)
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if _, _, err := l.ReserveCall(PathKlines, 1000); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if err := l.ReserveAttempt(PathKlines, 1000, false); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	if err := l.ReserveAttempt(PathKlines, 1000, true); err != nil {
		t.Fatalf("retry attempt: %v", err)
	}
	u := l.Snapshot()
	if u.LogicalCalls != 1 || u.HTTPAttempts != 2 || u.Retries != 1 {
		t.Fatalf("usage = %+v: one logical call must not hide two attempts", u)
	}
	// Each attempt pays its own weight: two kline attempts at the worst-case
	// tier cost 20, not 10 (review finding BR-05).
	if u.ReservedWeight != 20 {
		t.Fatalf("weight = %d, want 20 for two worst-case kline attempts", u.ReservedWeight)
	}

	// The retry budget is its own ceiling.
	_ = l.ReserveAttempt(PathKlines, 1000, true)
	if err := l.ReserveAttempt(PathKlines, 1000, true); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("exceeding the retry ceiling must stop the run, got %v", err)
	}
}

func TestLedgerRefusesWhenWeightCeilingWouldBeCrossed(t *testing.T) {
	b := testBudget()
	b.ReservedWeight = 15 // room for one worst-case kline call only
	l, err := NewLedger(b, "run-2", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
	if err != nil {
		t.Fatalf("ledger: %v", err)
	}
	if _, _, err := l.ReserveCall(PathKlines, 1000); err != nil {
		t.Fatalf("first call: %v", err)
	}
	if err := l.ReserveAttempt(PathKlines, 1000, false); err != nil {
		t.Fatalf("first attempt: %v", err)
	}
	// The sole 10-weight allowance is spent, so no further attempt may issue.
	if err := l.ReserveAttempt(PathKlines, 1000, true); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("a retry on a spent weight budget must be refused, got %v", err)
	}
}

func TestObservedWeightHeadersAreTreatedAsIPCumulative(t *testing.T) {
	l, _ := NewLedger(testBudget(), "run-3", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
	if _, _, err := l.ReserveCall(PathKlines, 1000); err != nil {
		t.Fatal(err)
	}
	if err := l.ReserveAttempt(PathKlines, 1000, false); err != nil {
		t.Fatal(err)
	}
	// A header far above our own pre-charge but inside the slack is recorded,
	// not subtracted into a per-run figure.
	if err := l.ObserveWeightHeaders(map[string]string{"X-MBX-USED-WEIGHT-1M": "35"}); err != nil {
		t.Fatalf("plausible cumulative header: %v", err)
	}
	u := l.Snapshot()
	if u.ObservedWeightMax != 35 {
		t.Fatalf("observed max = %d", u.ObservedWeightMax)
	}
	if u.ReservedWeight != 10 {
		t.Fatalf("pre-charge must stay independent of the header, got %d", u.ReservedWeight)
	}
	// Implausibly far above the pre-charge plus slack: accounting mismatch.
	if err := l.ObserveWeightHeaders(map[string]string{"X-MBX-USED-WEIGHT-1M": "100000"}); !errors.Is(err, ErrWeightAccountingMismatch) {
		t.Fatalf("a wildly inconsistent header must abort, got %v", err)
	}
}

func TestRetryAfterIsNeverShortenedAndStopsPastTheDeadline(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b := testBudget()
	b.WallClock = 30 * time.Second
	l, _ := NewLedger(b, "run-4", dayWindow(t, "2026-12-01"), nil, now)

	// A server hint longer than the local cap must be honoured in full.
	wait, err := l.RetryDelay(10*time.Second, 2*time.Second, now)
	if err != nil {
		t.Fatalf("retry delay: %v", err)
	}
	if wait != 10*time.Second {
		t.Fatalf("wait = %s, want the server hint of 10s, never the shorter local cap", wait)
	}
	// A hint beyond the remaining deadline stops the run instead of retrying.
	if _, err := l.RetryDelay(60*time.Second, time.Second, now); !errors.Is(err, ErrRetryHintBeyondDeadline) {
		t.Fatalf("a hint past the deadline must stop the run, got %v", err)
	}
}

func TestDeadlineAndDBReservationAccounting(t *testing.T) {
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b := testBudget()
	b.WallClock = time.Minute
	l, _ := NewLedger(b, "run-5", dayWindow(t, "2026-12-01"), nil, now)

	if err := l.CheckDeadline(now.Add(30 * time.Second)); err != nil {
		t.Fatalf("inside the deadline: %v", err)
	}
	if err := l.CheckDeadline(now.Add(2 * time.Minute)); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatal("past the wall-clock ceiling must stop the run")
	}

	// A batch larger than MaxBatchRows is refused before any SQL.
	if _, err := l.ReserveDB(DBPlan{DataRows: 1000}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatal("a batch above max_batch_rows must be refused")
	}

	// A released reservation does not consume row budget, only the queries
	// the failed attempt issued.
	rsv, err := l.ReserveDB(DBPlan{DataRows: 10, MetadataRows: 2, Queries: 5})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	for i := 0; i < 3; i++ {
		if err := l.ChargeIssuedStatement("exec"); err != nil {
			t.Fatal(err)
		}
	}
	rsv.Release(3)
	u := l.Snapshot()
	if u.DataRows != 0 || u.MetadataRows != 0 {
		t.Fatalf("a rolled-back batch must not consume row budget: %+v", u)
	}
	if u.Queries != 3 {
		t.Fatalf("queries actually issued = %d, want 3", u.Queries)
	}

	// A committed reservation records what the transaction really wrote.
	rsv2, err := l.ReserveDB(DBPlan{DataRows: 10, MetadataRows: 2, Queries: 5})
	if err != nil {
		t.Fatalf("reserve: %v", err)
	}
	rsv2.Commit(DBPlan{DataRows: 7, RevisionRows: 1, MetadataRows: 2, Queries: 5})
	u = l.Snapshot()
	if u.DataRows != 7 || u.RevisionRows != 1 || u.MetadataRows != 2 {
		t.Fatalf("committed usage = %+v", u)
	}
	if u.Queries != 3 {
		t.Fatalf("queries = %d: a commit must not charge queries again", u.Queries)
	}
	if u.EstimatedBytes != int64(8)*b.BytesPerDataRow+int64(2)*b.BytesPerMetadataRow {
		t.Fatalf("estimated bytes = %d", u.EstimatedBytes)
	}
	// Double resolution is a no-op, so accounting cannot be inflated.
	rsv2.Commit(DBPlan{DataRows: 100})
	if l.Snapshot().DataRows != 7 {
		t.Fatal("a reservation must only be resolved once")
	}
}

func TestContinuationRefusesUnknownOrForeignPriorUsage(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	prior := &Usage{RunID: "other-run", Window: w.String(), LogicalCalls: 2}
	if _, err := NewLedger(testBudget(), "run-6", w, prior, time.Now().UTC()); !errors.Is(err, ErrAmbiguousContinuation) {
		t.Fatalf("prior usage from another run must be refused, got %v", err)
	}
	prior = &Usage{RunID: "run-6", Window: "[other window)", LogicalCalls: 2}
	if _, err := NewLedger(testBudget(), "run-6", w, prior, time.Now().UTC()); !errors.Is(err, ErrAmbiguousContinuation) {
		t.Fatalf("prior usage from another window must be refused, got %v", err)
	}
	// A matching record carries usage forward instead of resetting the caps.
	prior = &Usage{RunID: "run-6", Window: w.String(), LogicalCalls: 3, HTTPAttempts: 4, ReservedWeight: 20, DataRows: 5}
	l, err := NewLedger(testBudget(), "run-6", w, prior, time.Now().UTC())
	if err != nil {
		t.Fatalf("matching continuation: %v", err)
	}
	u := l.Snapshot()
	if u.LogicalCalls != 3 || u.HTTPAttempts != 4 || u.ReservedWeight != 20 || u.DataRows != 5 {
		t.Fatalf("carried usage = %+v", u)
	}
	if _, _, err := l.ReserveCall(PathKlines, 1000); err != nil {
		t.Fatalf("one more call should still fit: %v", err)
	}
	if _, _, err := l.ReserveCall(PathKlines, 1000); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatal("carried usage must still count against the ceiling")
	}
}

// ---- execution permit (NMD-01) ----

func validPermit(t *testing.T, w FixedWindow, configSHA, fingerprint string) *ExecutionPermit {
	t.Helper()
	return &ExecutionPermit{
		ApprovalID: "card-test", RunID: "run-x",
		IssuedUTC:         time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC),
		ExpiresUTC:        time.Date(2026, 12, 6, 0, 0, 0, 0, time.UTC),
		TargetFingerprint: fingerprint, TargetClassAllowed: TargetNeonBounded,
		WindowStartUTC: w.Start, WindowEndExclusiveUTC: w.EndExclusive,
		ConfigSHA256:    configSHA,
		MigrationSHA256: strings.Repeat("a", 64), MigrationVersion: "0004_market_data.sql",
		Budget:           testBudget(),
		Streams:          []StreamKind{StreamTradeCandles},
		ManualInvocation: true,
	}
}

func TestPermitRefusesEveryMismatch(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const fp = "ep-demo-1.aws.neon.tech:5432/qtrsdb/qtrsrole"
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)

	p := validPermit(t, w, sha, fp)
	if err := p.Authorize(now, sha, w, fp); err != nil {
		t.Fatalf("a matching permit must authorize: %v", err)
	}

	if err := p.Authorize(now, strings.Repeat("b", 64), w, fp); !errors.Is(err, ErrPermitMismatch) {
		t.Fatal("a different configuration hash must be refused")
	}
	other := FixedWindow{Start: w.Start.Add(-24 * time.Hour), EndExclusive: w.Start}
	if err := p.Authorize(now, sha, other, fp); !errors.Is(err, ErrPermitMismatch) {
		t.Fatal("a different window must be refused")
	}
	if err := p.Authorize(now, sha, w, "ep-other.aws.neon.tech:5432/qtrsdb/qtrsrole"); !errors.Is(err, ErrPermitMismatch) {
		t.Fatal("a different target must be refused")
	}
	if err := p.Authorize(time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC), sha, w, fp); !errors.Is(err, ErrPermitExpired) {
		t.Fatal("an expired permit must be refused")
	}

	// Structural refusals.
	bad := validPermit(t, w, sha, fp)
	bad.ManualInvocation = false
	if err := bad.Validate(); !errors.Is(err, ErrPermitInvalid) {
		t.Fatal("a permit usable without manual invocation must be refused")
	}
	bad = validPermit(t, w, sha, fp)
	bad.TargetClassAllowed = TargetApprovedDisposableTest
	if err := bad.Validate(); !errors.Is(err, ErrPermitInvalid) {
		t.Fatal("a permit must only unlock the bounded Neon class")
	}
	bad = validPermit(t, w, sha, fp)
	bad.WindowEndExclusiveUTC = w.EndExclusive.Add(24 * time.Hour)
	if err := bad.Validate(); !errors.Is(err, ErrPermitInvalid) {
		t.Fatal("a permit window longer than one UTC day must be refused")
	}
	bad = validPermit(t, w, sha, fp)
	bad.Budget.ReservedWeight = 0
	if err := bad.Validate(); !errors.Is(err, ErrBudgetInvalid) {
		t.Fatal("a permit with an unlimited ceiling must be refused")
	}
	var nilPermit *ExecutionPermit
	if err := nilPermit.Validate(); !errors.Is(err, ErrNoPermit) {
		t.Fatal("a nil permit must report ErrNoPermit")
	}
}

// ---- guard extension: default deny, no label spoofing (NMD-01) ----

func TestNeonStaysRefusedWithoutAMatchingPermit(t *testing.T) {
	ctx := context.Background()
	const neonDSN = "postgres://u:pw@ep-demo-12345678.us-east-2.aws.neon.tech:5432/qtrsdb?sslmode=verify-full"
	w := dayWindow(t, "2026-12-01")
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

	// No permit: unchanged behaviour, refused before any connection.
	s := NewStore(mustPoolConfig(t, neonDSN), StoreOptions{WritesEnabled: true, ConfigSHA256: sha, Window: w})
	if s.TargetClass() != TargetNeonCloud {
		t.Fatalf("class without a permit = %q, want %q", s.TargetClass(), TargetNeonCloud)
	}
	if err := s.WritesAuthorized(ctx); !errors.Is(err, ErrNeonWritesNotAuthorized) {
		t.Fatalf("Neon must stay refused without a permit, got %v", err)
	}

	// A permit for a DIFFERENT target does not upgrade this pool.
	wrong := validPermit(t, w, sha, "ep-somewhere-else.aws.neon.tech:5432/qtrsdb/qtrsrole")
	s = NewStore(mustPoolConfig(t, neonDSN), StoreOptions{
		WritesEnabled: true, ConfigSHA256: sha, Window: w, Permit: wrong})
	if s.TargetClass() != TargetNeonCloud {
		t.Fatalf("a permit for another target must not upgrade the class, got %q", s.TargetClass())
	}
	if err := s.WritesAuthorized(ctx); !errors.Is(err, ErrNeonWritesNotAuthorized) {
		t.Fatalf("got %v", err)
	}

	// A matching permit reaches the bounded class, but writes must still be
	// enabled, and the database proof still has to pass afterwards.
	fp := TargetFingerprintOf("ep-demo-12345678.us-east-2.aws.neon.tech", 5432, "qtrsdb", "u")
	right := validPermit(t, w, sha, fp)
	s = NewStore(mustPoolConfig(t, neonDSN), StoreOptions{ConfigSHA256: sha, Window: w, Permit: right})
	if s.TargetClass() != TargetNeonBounded {
		t.Fatalf("a matching permit must reach the bounded class, got %q", s.TargetClass())
	}
	if err := s.WritesAuthorized(ctx); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("writes must still be explicitly enabled, got %v", err)
	}

	// Enabled plus matching permit, but a mismatched config hash still fails
	// before any connection is opened.
	s = NewStore(mustPoolConfig(t, neonDSN), StoreOptions{
		WritesEnabled: true, ConfigSHA256: strings.Repeat("c", 64), Window: w, Permit: right,
		Now: func() time.Time { return time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC) }})
	if err := s.WritesAuthorized(ctx); !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("a configuration hash mismatch must refuse, got %v", err)
	}
}

func TestPlaintextNeonPoolIsNotUpgradedByAPermit(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	dsn := "postgres://u:pw@ep-demo-12345678.us-east-2.aws.neon.tech:5432/qtrsdb?sslmode=disable"
	fp := TargetFingerprintOf("ep-demo-12345678.us-east-2.aws.neon.tech", 5432, "qtrsdb", "u")
	s := NewStore(mustPoolConfig(t, dsn), StoreOptions{
		WritesEnabled: true, ConfigSHA256: sha, Window: w, Permit: validPermit(t, w, sha, fp)})
	if s.TargetClass() == TargetNeonBounded {
		t.Fatal("a plaintext Neon pool must not reach the bounded class")
	}
	if err := s.WritesAuthorized(context.Background()); err == nil {
		t.Fatal("a plaintext Neon pool must be refused")
	}
}

func TestDisposableTargetPathIsUnchangedByTheExtension(t *testing.T) {
	// The extension must not touch the existing disposable behaviour.
	dsn := "postgres://qtrs_p4_test_runner_r2:pw@127.0.0.1:5433/qtrs_p4_test_disposable_r2?sslmode=disable"
	approved := "127.0.0.1:5433/qtrs_p4_test_disposable_r2/qtrs_p4_test_runner_r2"
	s := NewStore(mustPoolConfig(t, dsn), StoreOptions{ApprovedIdentity: approved})
	if s.TargetClass() != TargetApprovedDisposableTest {
		t.Fatalf("class = %q", s.TargetClass())
	}
	if err := s.WritesAuthorized(context.Background()); !errors.Is(err, ErrWritesDisabled) {
		t.Fatalf("got %v", err)
	}
}

func TestBatchBindingRefusesEverythingOutsideThePermit(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	const sha = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	fp := "ep-demo.aws.neon.tech:5432/qtrsdb/qtrsrole"
	p := validPermit(t, w, sha, fp)
	p.ReplayAllowed = true
	p.PersistAggregates = true
	// An active ledger carrying exactly the approved budget is now required
	// for any bounded write to bind (review finding BR-03).
	ledger, err := NewLedger(p.Budget, p.RunID, w, nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	s := &Store{opts: StoreOptions{Permit: p, ConfigSHA256: sha, Window: w, Ledger: ledger}}

	id := tradeSeries(TF1m.Code, ProvenanceNative)
	good := Batch{ID: BatchIDFor(p.RunID, "trade", TF1m.Code, 1, false), Series: id, Stream: StreamTradeCandles,
		FromOpen: w.Start, ToCloseExclusive: w.Start.Add(time.Hour), RowCount: 1}
	if err := s.bindBatchToPermit(good); err != nil {
		t.Fatalf("a batch inside the permit must bind: %v", err)
	}

	bad := good
	bad.ID = BatchIDFor(p.RunID+"OTHER", "trade", TF1m.Code, 1, false)
	if err := s.bindBatchToPermit(bad); !errors.Is(err, ErrBatchOutsidePermit) {
		t.Fatal("a batch not carrying the permitted run must be refused")
	}
	bad = good
	bad.Stream = StreamFunding
	if err := s.bindBatchToPermit(bad); !errors.Is(err, ErrBatchOutsidePermit) {
		t.Fatal("a stream outside the permit must be refused")
	}
	bad = good
	bad.ToCloseExclusive = w.EndExclusive.Add(time.Minute)
	if err := s.bindBatchToPermit(bad); !errors.Is(err, ErrBatchOutsidePermit) {
		t.Fatal("a batch ending past the window must be refused")
	}
	bad = good
	bad.FromOpen = w.Start.Add(-time.Minute)
	if err := s.bindBatchToPermit(bad); !errors.Is(err, ErrBatchOutsidePermit) {
		t.Fatal("a batch starting before the window must be refused")
	}
	noPermit := &Store{opts: StoreOptions{}}
	if err := noPermit.bindBatchToPermit(good); !errors.Is(err, ErrNoPermit) {
		t.Fatal("binding without a permit must report ErrNoPermit")
	}
	// A permit without an active ledger, and a reservation from a FOREIGN
	// ledger, are both refused.
	noLedger := &Store{opts: StoreOptions{Permit: p, ConfigSHA256: sha, Window: w}}
	if err := noLedger.bindBatchToPermit(good); !errors.Is(err, ErrBatchOutsidePermit) {
		t.Fatalf("a missing active ledger must be refused, got %v", err)
	}
	foreign, err := NewLedger(p.Budget, p.RunID, w, nil, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	rsv, err := foreign.ReserveDB(DBPlan{DataRows: 1})
	if err != nil {
		t.Fatal(err)
	}
	withForeign := good
	withForeign.Reserve = rsv
	if err := s.bindBatchToPermit(withForeign); !errors.Is(err, ErrBatchOutsidePermit) {
		t.Fatalf("a reservation from another ledger must be refused, got %v", err)
	}
}

// ---- error sanitization (NMD-06) ----

func TestSanitizedDBErrorNeverEchoesConnectionIdentity(t *testing.T) {
	secrets := []string{
		"postgres://qtrs_user:s3cr3t@ep-demo-12345678.us-east-2.aws.neon.tech:5432/qtrsdb",
		"password authentication failed for user \"qtrs_user\"",
		"dial tcp 10.1.2.3:5432: connect: connection refused",
		"failed to connect to `host=ep-demo.aws.neon.tech user=qtrs_user database=qtrsdb`",
	}
	for _, raw := range secrets {
		got := sanitizedDBError(errors.New(raw)).Error()
		for _, needle := range []string{"s3cr3t", "qtrs_user", "neon.tech", "10.1.2.3", "qtrsdb", "password"} {
			if strings.Contains(got, needle) {
				t.Fatalf("sanitized error %q leaked %q", got, needle)
			}
		}
		if !strings.HasPrefix(got, "database_error") {
			t.Fatalf("sanitized error %q is not a vetted class", got)
		}
	}
	if sanitizedDBError(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	// A SQLSTATE-carrying error keeps only its code.
	coded := sanitizedDBError(&fakeSQLStateError{code: "42501", msg: "permission denied for table market_trade_candles as qtrs_user"})
	if coded.Error() != "database_error sqlstate=42501" {
		t.Fatalf("coded error = %q", coded.Error())
	}
}

type fakeSQLStateError struct {
	code string
	msg  string
}

func (e *fakeSQLStateError) Error() string    { return e.msg }
func (e *fakeSQLStateError) SQLState() string { return e.code }

// ---- runner behaviour over a fake venue ----

func boundedConfig(t *testing.T) *FuturesConfig {
	t.Helper()
	cfg := collectorConfig(t)
	cfg.Collection.AggregateTimeframes = []string{TF5m.Code}
	cfg.Collection.MarkCandles = true
	cfg.Collection.FundingEvents = true
	cfg.Collection.OpenInterest = true
	cfg.Backfill.OpenInterestPeriod = TF5m.Code
	cfg.Backfill.BatchLimit = 1000
	cfg.Cadence.FinalityMargin = time.Minute
	if err := cfg.Validate(); err != nil {
		t.Fatalf("config: %v", err)
	}
	return cfg
}

func newBoundedTestRunner(t *testing.T, cfg *FuturesConfig, w FixedWindow, venue VenueClient,
	sink BatchSink, mode RunnerMode, now time.Time) *BoundedRunner {
	t.Helper()
	b := testBudget()
	b.LogicalCalls = 50
	b.HTTPAttempts = 100
	b.ReservedWeight = 2000
	b.DataRows = 20000
	b.MetadataRows = 20000
	b.MaxBatchRows = 5000
	b.Queries = 200000
	b.RevisionRows = 1000
	b.RelationGrowthBytes = 1 << 30
	r, err := NewBoundedRunner(RunnerConfig{
		Mode: mode, Window: w, RunID: "run-bounded", Cfg: cfg, Client: venue, Sink: sink,
		Budget: b, KlineLimit: 1000, OpenInterestLimit: 500, FundingLimit: 1000,
		JournalDir: t.TempDir(),
		Now:        func() time.Time { return now },
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	t.Cleanup(func() { _ = r.Finish(false) })
	return r
}

// shortWindow is a 4h-aligned window small enough for a fast fake venue.
func shortWindow(t *testing.T) FixedWindow {
	t.Helper()
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	return FixedWindow{Start: start, EndExclusive: start.Add(4 * time.Hour)}
}

func TestRunnerKeepsEveryRowInsideTheWindow(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false

	// The fake venue deliberately serves bars BEFORE and AFTER the window too.
	venue := &fakeVenue{tf: TF1m, start: w.Start.Add(-30 * time.Minute), bars: 300}
	sink := newFakeSink()
	r := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)

	if _, err := r.Run(context.Background()); err != nil {
		t.Fatalf("run: %v", err)
	}
	if len(sink.trade) == 0 {
		t.Fatal("nothing was written")
	}
	for _, c := range sink.trade {
		if !w.ContainsBar(c.OpenTime, c.CloseTimeExclusive) {
			t.Fatalf("row at %s escaped the window %s", c.OpenTime.Format(time.RFC3339), w)
		}
	}
	for _, b := range sink.batches {
		if b.ToCloseExclusive.After(w.EndExclusive) || b.FromOpen.Before(w.Start) {
			t.Fatalf("batch %s escaped the window", b.ID)
		}
		if !strings.HasPrefix(b.ID, "run-bounded") {
			t.Fatalf("batch %s does not carry the run id", b.ID)
		}
	}
	for _, g := range sink.gaps {
		if !w.ContainsBar(g.WindowOpen, g.WindowCloseExclusive) {
			t.Fatalf("gap at %s escaped the window", g.WindowOpen.Format(time.RFC3339))
		}
	}
	for k, at := range sink.marks {
		if at.After(w.EndExclusive) {
			t.Fatalf("watermark %s for %s escaped the window", at.Format(time.RFC3339), k)
		}
	}
}

func TestRunnerEnumeratesPartialCoverageAndPersistsGaps(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false

	// Only the first hour of the four-hour window is served.
	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 60}
	sink := newFakeSink()
	r := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)

	res, err := r.Run(context.Background())
	if err != nil {
		t.Fatalf("partial coverage must not fail the run: %v", err)
	}
	var avail Availability
	for _, a := range res.Availability {
		if a.Stream == StreamTradeCandles {
			avail = a
		}
	}
	if avail.Expected != 240 {
		t.Fatalf("expected windows = %d, want 240", avail.Expected)
	}
	if avail.Present != 60 {
		t.Fatalf("present = %d, want 60", avail.Present)
	}
	if len(avail.Missing) != 180 {
		t.Fatalf("missing = %d, want 180", len(avail.Missing))
	}
	if avail.Complete {
		t.Fatal("a partially served day must never be reported as complete")
	}
	if len(sink.gaps) != 180 {
		t.Fatalf("persisted gaps = %d, want one per missing window", len(sink.gaps))
	}
}

func TestRunnerReportsStructuredUnavailabilityInsteadOfDroppingAnEmptyBatch(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false

	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 0} // serves nothing
	sink := newFakeSink()
	r := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)

	res, err := r.Run(context.Background())
	if !errors.Is(err, ErrStreamUnavailable) {
		t.Fatalf("an all-empty stream must surface as unavailability, got %v", err)
	}
	if res.Outcome != "STOPPED" {
		t.Fatalf("outcome = %q", res.Outcome)
	}
	found := false
	for _, a := range res.Availability {
		if a.Stream == StreamTradeCandles {
			found = true
			if a.Present != 0 || a.Complete {
				t.Fatalf("availability = %+v", a)
			}
			if len(a.Missing) != a.Expected {
				t.Fatalf("missing %d of expected %d", len(a.Missing), a.Expected)
			}
		}
	}
	if !found {
		t.Fatal("no availability record for the empty stream")
	}
}

func TestRunnerRecordsRefusedWindowsAsGapsNotSilence(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.TradeCandles = false
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = true
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	venue := &fakeVenue{tf: TF5m, start: w.Start,
		oiErr: &VenueError{Status: http.StatusBadRequest, Code: -1130, Path: PathOpenInterestHist}}
	sink := newFakeSink()
	r := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)

	res, _ := r.Run(context.Background())
	var avail Availability
	for _, a := range res.Availability {
		if a.Stream == StreamOpenInterest {
			avail = a
		}
	}
	if len(avail.Refused) == 0 {
		t.Fatal("the refused window must be recorded")
	}
	if avail.GapsPersisted == 0 {
		t.Fatalf("a refused window must persist gaps, availability = %+v", avail)
	}
	for _, g := range sink.gaps {
		if g.Reason != GapVenueHistoryUnavailable {
			t.Fatalf("gap reason = %q", g.Reason)
		}
	}
}

func TestFundingAbsenceIsNotAGap(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.TradeCandles = false
	cfg.Collection.MarkCandles = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.FundingEvents = true
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}

	venue := &fakeVenue{tf: TF1m, start: w.Start} // no funding events at all
	sink := newFakeSink()
	r := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)

	res, err := r.Run(context.Background())
	if err != nil {
		t.Fatalf("funding absence must not fail the run: %v", err)
	}
	for _, a := range res.Availability {
		if a.Stream == StreamFunding {
			if a.Expected != 0 {
				t.Fatalf("funding must have no expected window count, got %d", a.Expected)
			}
			if !strings.Contains(a.Note, "absence is not a gap") {
				t.Fatalf("note = %q", a.Note)
			}
		}
	}
	if len(sink.gaps) != 0 {
		t.Fatalf("funding absence recorded %d gap(s)", len(sink.gaps))
	}
}

func TestRunnerRefusesAnInvalidWindowOrLimit(t *testing.T) {
	cfg := boundedConfig(t)
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 10}

	// A window that has not elapsed yet.
	if _, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: FixedWindow{Start: now.Truncate(4 * time.Hour), EndExclusive: now.Truncate(4 * time.Hour).Add(4 * time.Hour)},
		RunID: "r", Cfg: cfg, Client: venue, Budget: testBudget(), JournalDir: t.TempDir(),
		Now: func() time.Time { return now },
	}); !errors.Is(err, ErrWindowNotComplete) {
		t.Fatalf("an incomplete window must be refused, got %v", err)
	}
	// An open-interest limit above the endpoint maximum.
	if _, err := NewBoundedRunner(RunnerConfig{
		Mode: ModePlan, Window: w, RunID: "r", Cfg: cfg, Client: venue,
		OpenInterestLimit: 1000, Now: func() time.Time { return now },
	}); !errors.Is(err, ErrLimitAboveEndpointMaximum) {
		t.Fatalf("an over-maximum open-interest limit must be refused, got %v", err)
	}
	// Execute mode with an unlimited ceiling.
	if _, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: w, RunID: "r", Cfg: cfg, Client: venue,
		Budget: Budget{}, JournalDir: t.TempDir(), Now: func() time.Time { return now },
	}); !errors.Is(err, ErrBudgetInvalid) {
		t.Fatalf("execute mode must require every ceiling, got %v", err)
	}
	// No run id.
	if _, err := NewBoundedRunner(RunnerConfig{
		Mode: ModePlan, Window: w, Cfg: cfg, Client: venue, Now: func() time.Time { return now },
	}); !errors.Is(err, ErrRunnerConfig) {
		t.Fatal("a run id is required")
	}
}

func TestPlanModeTouchesNothingAndReproducesTheRowArithmetic(t *testing.T) {
	cfg := boundedConfig(t)
	cfg.Collection.AggregateTimeframes = []string{TF5m.Code, TF15m.Code, TF1h.Code, TF4h.Code}
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	w := dayWindow(t, "2026-12-01")
	now := w.EndExclusive.Add(24 * time.Hour)
	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 10}

	r, err := NewBoundedRunner(RunnerConfig{
		Mode: ModePlan, Window: w, RunID: "plan-run", Cfg: cfg, Client: venue,
		Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("plan runner: %v", err)
	}
	est := r.EstimateRows()
	if est.TradeCandles1m != 1440 || est.MarkCandles1m != 1440 {
		t.Fatalf("native rows = %d/%d", est.TradeCandles1m, est.MarkCandles1m)
	}
	if est.OpenInterestMax != 288 {
		t.Fatalf("open interest upper bound = %d", est.OpenInterestMax)
	}
	if est.CandleAggregates != 828 {
		t.Fatalf("candle aggregates = %d, want 828", est.CandleAggregates)
	}
	if est.OIAggregates != 414 {
		t.Fatalf("open-interest aggregates = %d, want 414", est.OIAggregates)
	}
	if est.LogicalDataRowsMax != 4410 {
		t.Fatalf("logical data rows = %d, want 4410", est.LogicalDataRowsMax)
	}
	if est.SeriesIdentities != 10 {
		t.Fatalf("series identities = %d, want 10", est.SeriesIdentities)
	}
	if !strings.Contains(est.FundingEvents, "UNKNOWN") {
		t.Fatalf("funding must stay unknown: %q", est.FundingEvents)
	}
	if venue.calls != 0 {
		t.Fatalf("plan mode issued %d venue call(s)", venue.calls)
	}
	res := r.Plan()
	if res.Outcome != "PLAN_ONLY" {
		t.Fatalf("outcome = %q", res.Outcome)
	}
}

func TestRunnerStopsOnCancelledContextWithoutIssuingCalls(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 240}
	r := newBoundedTestRunner(t, cfg, w, venue, newFakeSink(), ModeExecute, now)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Run(ctx); err == nil {
		t.Fatal("a cancelled context must stop the run")
	}
	if venue.calls != 0 {
		t.Fatalf("issued %d call(s) after cancellation", venue.calls)
	}
}

func TestRunnerStopsWhenTheCallBudgetIsSpent(t *testing.T) {
	w := dayWindow(t, "2026-12-01")
	now := w.EndExclusive.Add(24 * time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false

	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 1440}
	b := testBudget()
	b.LogicalCalls = 1 // the day needs two kline chunks at 1000 rows
	b.HTTPAttempts = 4
	b.ReservedWeight = 100
	r, err := NewBoundedRunner(RunnerConfig{
		Mode: ModeExecute, Window: w, RunID: "budget-run", Cfg: cfg, Client: venue,
		Sink: newFakeSink(), Budget: b, KlineLimit: 1000, OpenInterestLimit: 500,
		JournalDir: t.TempDir(),
		Now:        func() time.Time { return now },
		Sleep:      func(context.Context, time.Duration) error { return nil },
	})
	if err != nil {
		t.Fatalf("runner: %v", err)
	}
	if _, err := r.Run(context.Background()); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("the call ceiling must stop the run, got %v", err)
	}
	if venue.calls > 1 {
		t.Fatalf("issued %d call(s) against a ceiling of 1", venue.calls)
	}
}

// ---- instrumented HTTP accounting against a local fake server ----

func TestInstrumentedClientCountsAttemptsAndHonoursRetryAfter(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.Header().Set("X-MBX-USED-WEIGHT-1M", fmt.Sprint(10*hits))
		if hits == 1 {
			w.Header().Set("Retry-After", "2")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	c, err := newTestPublicClient(srv.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b := testBudget()
	b.WallClock = time.Minute
	l, _ := NewLedger(b, "http-run", dayWindow(t, "2026-12-01"), nil, now)

	var waited time.Duration
	c.Sleep = func(context.Context, time.Duration) error { return nil }
	c.OnAttempt = func(path string, limit int, _ int, isRetry bool) error {
		return l.ReserveAttempt(path, limit, isRetry)
	}
	c.OnWeightHeaders = func(_ string, h map[string]string) error { return l.ObserveWeightHeaders(h) }
	c.RetryDelay = func(_ string, hint, local time.Duration) (time.Duration, error) {
		d, err := l.RetryDelay(hint, local, now)
		waited = d
		return d, err
	}
	if _, _, err := l.ReserveCall(PathFundingRate, 1000); err != nil {
		t.Fatal(err)
	}
	if _, err := c.FundingRates(context.Background(), 0, 1, 1000); err != nil {
		t.Fatalf("funding call: %v", err)
	}
	u := l.Snapshot()
	if u.HTTPAttempts != 2 || u.Retries != 1 {
		t.Fatalf("usage = %+v: both attempts must be counted", u)
	}
	if u.ReservedWeight != 2 {
		t.Fatalf("weight = %d, want 2 for two funding attempts at weight 1 each", u.ReservedWeight)
	}
	if waited != 2*time.Second {
		t.Fatalf("waited %s, want the server's 2s hint", waited)
	}
	if u.ObservedWeightMax != 20 {
		t.Fatalf("observed weight = %d, want the latest header value", u.ObservedWeightMax)
	}
}

func TestRetryAfterBeyondDeadlineStopsInsteadOfRetryingEarly(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c, err := newTestPublicClient(srv.URL)
	if err != nil {
		t.Fatalf("client: %v", err)
	}
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	b := testBudget()
	b.WallClock = 30 * time.Second
	l, _ := NewLedger(b, "deadline-run", dayWindow(t, "2026-12-01"), nil, now)

	slept := 0
	c.Sleep = func(context.Context, time.Duration) error { slept++; return nil }
	c.OnAttempt = func(path string, limit int, _ int, isRetry bool) error {
		return l.ReserveAttempt(path, limit, isRetry)
	}
	c.RetryDelay = func(_ string, hint, local time.Duration) (time.Duration, error) {
		return l.RetryDelay(hint, local, now)
	}
	if _, err := c.FundingRates(context.Background(), 0, 1, 1000); !errors.Is(err, ErrRetryHintBeyondDeadline) {
		t.Fatalf("a 600s hint against a 30s deadline must stop the run, got %v", err)
	}
	if slept != 0 {
		t.Fatal("nothing should have been slept before stopping")
	}
}

func TestReplayModeMarksBatchesAndNeverMovesTheWatermark(t *testing.T) {
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = false

	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 240}
	sink := newFakeSink()

	// First, a normal execution establishes the watermark.
	first := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)
	if _, err := first.Run(context.Background()); err != nil {
		t.Fatalf("initial execution: %v", err)
	}
	key := sink.key(tradeSeries(TF1m.Code, ProvenanceNative), StreamTradeCandles)
	wmAfterFirst := sink.marks[key]
	rowsAfterFirst := len(sink.trade)

	// Then a replay of the SAME window: batches are marked, and the fake sink
	// (which refuses any non-advancing watermark) is never asked to move it.
	replay := newBoundedTestRunner(t, cfg, w, venue, sink, ModeReplay, now)
	if _, err := replay.Run(context.Background()); err != nil {
		t.Fatalf("replay must succeed: %v", err)
	}
	if sink.marks[key] != wmAfterFirst {
		t.Fatalf("watermark moved during replay: %s -> %s", wmAfterFirst, sink.marks[key])
	}
	replayBatches := 0
	for _, b := range sink.batches {
		if b.Replay {
			replayBatches++
			if !strings.HasSuffix(b.ID, BatchIDSeparator+"replay") {
				t.Fatalf("replay batch %s is not identifiable", b.ID)
			}
		}
	}
	if replayBatches == 0 {
		t.Fatal("no batch was marked as a replay")
	}
	if len(sink.trade) <= rowsAfterFirst {
		t.Fatal("the replay should still have presented its rows to the sink for idempotent handling")
	}
}
