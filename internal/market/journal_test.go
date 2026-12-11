package market

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Durable journal, crash points, atomic budget boundaries, live-lock loss and
// end-to-end error sanitization (review findings BR-01, BR-02, BR-04, BR-09).
// No process is really killed and no Neon connection is used: crash points are
// synthetic, exactly as the correction scope requires.

func testIdentity(t *testing.T, runID string) RunIdentity {
	t.Helper()
	w := dayWindow(t, "2026-12-01")
	return RunIdentity{
		RunID: runID, ApprovalID: "card-journal", TargetFingerprint: "ep-x.aws.neon.tech:5432/db/role",
		ConfigSHA256: strings.Repeat("c", 64), MigrationSHA256: strings.Repeat("d", 64),
		Window: w, Streams: []StreamKind{StreamTradeCandles}, Budget: testBudget(),
	}
}

func TestJournalFirstUseIsExclusiveAndDeterministic(t *testing.T) {
	dir := t.TempDir()
	id := testIdentity(t, "j-first")
	now := time.Now().UTC()

	j, first, err := OpenJournal(dir, id, PhaseExecute, now)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if !first {
		t.Fatal("the first open must report first use")
	}
	// The path is derived from the identity, so a restart finds it without
	// being told (review finding BR-01).
	if j.Path() != JournalPathFor(dir, id) {
		t.Fatalf("path %q is not the deterministic path", j.Path())
	}
	if _, err := os.Stat(j.Path()); err != nil {
		t.Fatalf("journal file missing: %v", err)
	}

	// A second writer is refused while the lock is held.
	if _, _, err := OpenJournal(dir, id, PhaseExecute, now); !errors.Is(err, ErrJournalBusy) {
		t.Fatalf("second writer must be refused, got %v", err)
	}
	if err := j.Release(); err != nil {
		t.Fatalf("release: %v", err)
	}

	// Reopening the same identity is NOT first use, and carries the record.
	j2, first2, err := OpenJournal(dir, id, PhaseExecute, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer func() { _ = j2.Release() }()
	if first2 {
		t.Fatal("reopening an existing record must not report first use")
	}
	if j2.Record().Sequence < 1 {
		t.Fatal("sequence not restored")
	}
}

func TestJournalRefusesForeignCorruptAndNegativeRecords(t *testing.T) {
	dir := t.TempDir()
	id := testIdentity(t, "j-validate")
	j, _, err := OpenJournal(dir, id, PhaseExecute, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	path := j.Path()
	if err := j.Release(); err != nil {
		t.Fatal(err)
	}

	load := func(t *testing.T) JournalRecord {
		t.Helper()
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var rec JournalRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		return rec
	}
	save := func(t *testing.T, rec JournalRecord, rechecksum bool) {
		t.Helper()
		if rechecksum {
			rec.Checksum = rec.computeChecksum()
		}
		body, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(body, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	// Corrupt: checksum no longer matches the payload.
	rec := load(t)
	rec.Totals.DataRows = 999
	save(t, rec, false)
	if _, _, err := OpenJournal(dir, id, PhaseExecute, time.Now()); !errors.Is(err, ErrJournalCorrupt) {
		t.Fatalf("a tampered record must be refused, got %v", err)
	}

	// Foreign: belongs to another target.
	rec = load(t)
	rec.Totals.DataRows = 0
	rec.TargetFingerprint = "ep-other.aws.neon.tech:5432/db/role"
	save(t, rec, true)
	if _, _, err := OpenJournal(dir, id, PhaseExecute, time.Now()); !errors.Is(err, ErrJournalForeign) {
		t.Fatalf("a foreign record must be refused, got %v", err)
	}

	// Negative: usage can never be credit.
	rec = load(t)
	rec.TargetFingerprint = id.TargetFingerprint
	rec.Totals.DataRows = -5
	save(t, rec, true)
	if _, _, err := OpenJournal(dir, id, PhaseExecute, time.Now()); !errors.Is(err, ErrJournalNegative) {
		t.Fatalf("a negative record must be refused, got %v", err)
	}

	// Stale: a sequence below one is not a valid record.
	rec = load(t)
	rec.Totals.DataRows = 0
	rec.Sequence = 0
	save(t, rec, true)
	if _, _, err := OpenJournal(dir, id, PhaseExecute, time.Now()); !errors.Is(err, ErrJournalNegative) {
		t.Fatalf("a zero sequence must be refused, got %v", err)
	}
}

func TestJournalCrashPointsFailClosed(t *testing.T) {
	dir := t.TempDir()
	id := testIdentity(t, "j-crash")
	now := time.Now().UTC()

	// SYNTHETIC CRASH POINT 1: after reserving work, before settling it. The
	// process "dies" here, so the record keeps work in flight and the lock
	// file is left behind.
	j, _, err := OpenJournal(dir, id, PhaseExecute, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Reserve(JournalTotals{HTTPAttempts: 1, ReservedWeight: 10}, time.Second, now); err != nil {
		t.Fatal(err)
	}
	// A leftover lock is itself an ambiguity, so it is refused first.
	if _, _, err := OpenJournal(dir, id, PhaseExecute, now); !errors.Is(err, ErrJournalBusy) {
		t.Fatalf("a leftover lock must be refused, got %v", err)
	}
	// Model an operator removing the stale lock but NOT the record.
	if err := j.Release(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenJournal(dir, id, PhaseExecute, now); !errors.Is(err, ErrJournalCrashAmbiguous) {
		t.Fatalf("in-flight work must fail closed, got %v", err)
	}

	// SYNTHETIC CRASH POINT 2: the SQL committed and the journal settled, but
	// the optional usage-out file was never written. That is recoverable: the
	// journal is the authority, so the usage is still there.
	dir2 := t.TempDir()
	id2 := testIdentity(t, "j-crash-2")
	j2, _, err := OpenJournal(dir2, id2, PhaseExecute, now)
	if err != nil {
		t.Fatal(err)
	}
	reserved := JournalTotals{DataRows: 5, Queries: 9}
	if err := j2.Reserve(reserved, 2*time.Second, now); err != nil {
		t.Fatal(err)
	}
	if err := j2.Settle(reserved, reserved, 2*time.Second, now); err != nil {
		t.Fatal(err)
	}
	if err := j2.Release(); err != nil {
		t.Fatal(err)
	}
	j3, first, err := OpenJournal(dir2, id2, PhaseExecute, now.Add(time.Minute))
	if err != nil {
		t.Fatalf("a settled record must be reusable: %v", err)
	}
	defer func() { _ = j3.Release() }()
	if first {
		t.Fatal("this is not first use")
	}
	restored := j3.RestoredUsage(id2.RunID, id2.Window.String())
	if restored.DataRows != 5 || restored.Queries != 9 {
		t.Fatalf("restored usage = %+v, want the settled totals", restored)
	}
	if restored.Elapsed != 2*time.Second {
		t.Fatalf("restored elapsed = %s, want 2s: a restart must not get fresh time", restored.Elapsed)
	}
}

func TestJournalClosedRunCannotExecuteAgain(t *testing.T) {
	dir := t.TempDir()
	id := testIdentity(t, "j-closed")
	now := time.Now().UTC()
	j, _, err := OpenJournal(dir, id, PhaseExecute, now)
	if err != nil {
		t.Fatal(err)
	}
	if err := j.Close(time.Second, now); err != nil {
		t.Fatalf("close: %v", err)
	}
	if err := j.Release(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := OpenJournal(dir, id, PhaseExecute, now.Add(time.Hour)); !errors.Is(err, ErrRunAlreadyCompleted) {
		t.Fatalf("a completed execute must not run again, got %v", err)
	}
	// The single approved replay MAY follow, in the same journal, carrying
	// the same cumulative allowance (review finding BR-01).
	replay, first, err := OpenJournal(dir, id, PhaseReplay, now.Add(time.Hour))
	if err != nil {
		t.Fatalf("the approved replay must be allowed after a completed execute: %v", err)
	}
	if first {
		t.Fatal("the replay is not first use")
	}
	if err := replay.Close(time.Second, now.Add(2*time.Hour)); err != nil {
		t.Fatalf("close replay: %v", err)
	}
	if err := replay.Release(); err != nil {
		t.Fatal(err)
	}
	// A second replay is refused, and so is another execute.
	if _, _, err := OpenJournal(dir, id, PhaseReplay, now.Add(3*time.Hour)); !errors.Is(err, ErrReplayAlreadyDone) {
		t.Fatalf("a second replay must be refused, got %v", err)
	}
	if _, _, err := OpenJournal(dir, id, PhaseExecute, now.Add(3*time.Hour)); !errors.Is(err, ErrRunAlreadyCompleted) {
		t.Fatalf("execute after a sealed run must be refused, got %v", err)
	}
	// A replay may be the first use of its own journal: an operator may
	// re-read a window an earlier run wrote. Only a SECOND replay or a repeat
	// execute is refused.
	freshDir := t.TempDir()
	fresh, first, err := OpenJournal(freshDir, testIdentity(t, "j-no-exec"), PhaseReplay, now)
	if err != nil {
		t.Fatalf("a standalone replay must be allowed as first use: %v", err)
	}
	if !first {
		t.Fatal("a fresh journal must report first use")
	}
	if err := fresh.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestJournalRestoredUsageCannotExceedTheBudget(t *testing.T) {
	dir := t.TempDir()
	id := testIdentity(t, "j-overbudget")
	now := time.Now().UTC()
	j, _, err := OpenJournal(dir, id, PhaseExecute, now)
	if err != nil {
		t.Fatal(err)
	}
	over := JournalTotals{DataRows: id.Budget.DataRows + 1}
	if err := j.Reserve(over, 0, now); err != nil {
		t.Fatal(err)
	}
	if err := j.Settle(over, over, 0, now); err != nil {
		t.Fatal(err)
	}
	restored := j.RestoredUsage(id.RunID, id.Window.String())
	if _, err := NewLedger(id.Budget, id.RunID, id.Window, restored, now); !errors.Is(err, ErrJournalOverBudget) {
		t.Fatalf("restored usage above a ceiling must refuse further work, got %v", err)
	}
	if err := j.Release(); err != nil {
		t.Fatal(err)
	}
}

func TestJournalPersistsUsageBeforeTheWorkItPaysFor(t *testing.T) {
	dir := t.TempDir()
	id := testIdentity(t, "j-order")
	now := time.Now().UTC()
	j, _, err := OpenJournal(dir, id, PhaseExecute, now)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Release() }()

	l, err := NewLedger(id.Budget, id.RunID, id.Window, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	l.AttachJournal(j)
	if !l.HasJournal() {
		t.Fatal("journal not attached")
	}
	if err := l.ReserveAttempt(PathKlines, 1000, false); err != nil {
		t.Fatal(err)
	}
	// Read the file from disk: the attempt and its weight must already be
	// durable, before any request could have been issued.
	raw, err := os.ReadFile(j.Path())
	if err != nil {
		t.Fatal(err)
	}
	var rec JournalRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Totals.HTTPAttempts != 1 || rec.Totals.ReservedWeight != 10 {
		t.Fatalf("durable totals = %+v, want one attempt at weight 10", rec.Totals)
	}
	if rec.Checksum != rec.computeChecksum() {
		t.Fatal("persisted checksum does not match the payload")
	}
	if fi, err := os.Stat(j.Path()); err != nil {
		t.Fatal(err)
	} else if fi.Mode().Perm() != 0o600 {
		t.Fatalf("journal mode = %v, want 0600", fi.Mode().Perm())
	}
	// No temp file is left behind by the atomic replace.
	if _, err := os.Stat(j.Path() + ".tmp"); !os.IsNotExist(err) {
		t.Fatal("a temp file was left behind by the atomic replace")
	}
	if filepath.Dir(j.Path()) != dir {
		t.Fatal("journal written outside its directory")
	}
}

// ---- BR-02: atomic boundaries at and near zero ----

func TestDisjointConcurrentReservationsCannotOverspend(t *testing.T) {
	// The Reviewer's deterministic probe uses 8+8 against 10. This is the
	// concurrent form of the same property, with disjoint writers.
	b := testBudget()
	b.DataRows = 10
	l, _ := NewLedger(b, "disjoint", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())

	type outcome struct {
		rsv *Reservation
		err error
	}
	results := make(chan outcome, 2)
	for i := 0; i < 2; i++ {
		go func() {
			rsv, err := l.ReserveDB(DBPlan{DataRows: 8})
			results <- outcome{rsv, err}
		}()
	}
	granted := 0
	for i := 0; i < 2; i++ {
		o := <-results
		if o.err == nil {
			granted++
			o.rsv.Commit(DBPlan{DataRows: 8})
		}
	}
	if granted != 1 {
		t.Fatalf("%d of 2 disjoint reservations were granted against a ceiling of 10", granted)
	}
	if got := l.Snapshot().DataRows; got > b.DataRows {
		t.Fatalf("committed %d rows against a ceiling of %d", got, b.DataRows)
	}
}

func TestZeroAndBoundaryCeilingsRefuseBeforeWork(t *testing.T) {
	cases := map[string]func(b *Budget){
		"zero revisions": func(b *Budget) { b.RevisionRows = 0 },
		"zero metadata":  func(b *Budget) { b.MetadataRows = 0 },
		"zero queries":   func(b *Budget) { b.Queries = 0 },
	}
	for name, mutate := range cases {
		b := testBudget()
		mutate(&b)
		// A zero ceiling is only invalid for the ones that must be positive;
		// revisions may legitimately be zero.
		err := b.Validate()
		switch name {
		case "zero revisions":
			if err != nil {
				t.Fatalf("%s: a zero revision ceiling is legitimate: %v", name, err)
			}
			l, _ := NewLedger(b, "zero-rev", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
			if _, rerr := l.ReserveDB(DBPlan{RevisionRows: 1}); !errors.Is(rerr, ErrBudgetExceeded) {
				t.Fatalf("%s: a revision against a zero ceiling must be refused, got %v", name, rerr)
			}
		default:
			if !errors.Is(err, ErrBudgetInvalid) {
				t.Fatalf("%s: must be invalid, got %v", name, err)
			}
		}
	}

	// Exactly at the boundary is allowed; one more is not.
	b := testBudget()
	b.DataRows = 5
	l, _ := NewLedger(b, "boundary", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
	rsv, err := l.ReserveDB(DBPlan{DataRows: 5})
	if err != nil {
		t.Fatalf("exactly at the ceiling must be allowed: %v", err)
	}
	rsv.Commit(DBPlan{DataRows: 5})
	if _, err := l.ReserveDB(DBPlan{DataRows: 1}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("one row past the ceiling must be refused, got %v", err)
	}
}

func TestRollbackKeepsSpentQueriesAndFreesRowHold(t *testing.T) {
	b := testBudget()
	b.DataRows = 10
	b.Queries = 20
	l, _ := NewLedger(b, "rollback", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
	rsv, err := l.ReserveDB(DBPlan{DataRows: 8, Queries: 12})
	if err != nil {
		t.Fatal(err)
	}
	// Seven statements were actually issued, each charged as it went out.
	for i := 0; i < 7; i++ {
		if err := l.ChargeIssuedStatement("exec"); err != nil {
			t.Fatalf("statement %d: %v", i, err)
		}
	}
	// The transaction then failed and rolled back.
	rsv.Release(7)
	u := l.Snapshot()
	if u.DataRows != 0 {
		t.Fatalf("a rolled-back batch consumed %d data rows", u.DataRows)
	}
	if u.Queries != 7 {
		t.Fatalf("queries = %d, want the 7 actually issued (a rollback refunds nothing)", u.Queries)
	}
	if fl := l.InFlight(); fl.DataRows != 0 || fl.Queries != 0 {
		t.Fatalf("in-flight hold not released: %+v", fl)
	}
	// The freed capacity is usable again.
	if _, err := l.ReserveDB(DBPlan{DataRows: 8, Queries: 5}); err != nil {
		t.Fatalf("freed capacity must be reusable: %v", err)
	}
}

func TestActualEffectCheckRefusesWithinAReservation(t *testing.T) {
	b := testBudget()
	b.RevisionRows = 0
	l, _ := NewLedger(b, "actual", dayWindow(t, "2026-12-01"), nil, time.Now().UTC())
	rsv, err := l.ReserveDB(DBPlan{DataRows: 3, Queries: 10})
	if err != nil {
		t.Fatal(err)
	}
	// The transaction discovered that five corrections would occur.
	if err := rsv.CheckActual(DBPlan{DataRows: 3, RevisionRows: 5, Queries: 12}); !errors.Is(err, ErrBudgetExceeded) {
		t.Fatalf("an over-budget actual effect must be refused before commit, got %v", err)
	}
	// Within the ceilings it passes and records the real numbers.
	if err := rsv.CheckActual(DBPlan{DataRows: 2, Queries: 11}); err != nil {
		t.Fatalf("an in-budget actual effect must pass: %v", err)
	}
	rsv.Commit(DBPlan{DataRows: 2, Queries: 11})
	u := l.Snapshot()
	// Rows come from the actual effect; queries are charged per issued
	// statement, not by the commit, so they stay at zero here.
	if u.DataRows != 2 || u.Queries != 0 {
		t.Fatalf("usage = %+v, want 2 data rows and no commit-charged queries", u)
	}
}

// ---- BR-09: end-to-end sanitization through the runner and the report ----

// leakySink returns driver-style errors that embed connection identity.
type leakySink struct {
	fakeSink
	err error
}

func (l *leakySink) ApplyTradeBatch(context.Context, Batch, []TradeCandle, []Gap, map[string]string) (ApplyResult, error) {
	return ApplyResult{}, l.err
}

func TestRunnerReportNeverCarriesConnectionIdentity(t *testing.T) {
	const leak = `failed to connect to ` +
		"`host=ep-secret-12345678.aws.neon.tech user=qtrs_owner database=qtrsdb` " +
		`(10.1.2.3:5432): password authentication failed for user "qtrs_owner": s3cr3tP@ss`
	w := shortWindow(t)
	now := w.EndExclusive.Add(time.Hour)
	cfg := boundedConfig(t)
	cfg.Collection.MarkCandles = false
	cfg.Collection.FundingEvents = false
	cfg.Collection.OpenInterest = false
	cfg.Collection.PersistAggregates = false

	sink := &leakySink{fakeSink: *newFakeSink(), err: errors.New(leak)}
	venue := &fakeVenue{tf: TF1m, start: w.Start, bars: 240}
	r := newBoundedTestRunner(t, cfg, w, venue, sink, ModeExecute, now)

	res, err := r.Run(context.Background())
	if err == nil {
		t.Fatal("the leaky sink should have failed the run")
	}
	// The typed error is still available for programmatic handling.
	if !strings.Contains(err.Error(), "qtrs_owner") {
		t.Log("note: the raw error no longer carries identity, which is also acceptable")
	}
	// What a report or the CLI shows must be sanitized.
	for _, needle := range []string{"s3cr3tP@ss", "qtrs_owner", "neon.tech", "10.1.2.3", "qtrsdb", "password"} {
		if strings.Contains(res.StopCause, needle) {
			t.Fatalf("stop_cause leaked %q: %q", needle, res.StopCause)
		}
		for _, note := range res.Notes {
			if strings.Contains(note, needle) {
				t.Fatalf("a report note leaked %q", needle)
			}
		}
	}
	if res.StopCause == "" {
		t.Fatal("the report must still state a cause")
	}
	if msg := SafeErrorMessage(errors.New(leak)); strings.Contains(msg, "qtrs_owner") {
		t.Fatalf("SafeErrorMessage leaked identity: %q", msg)
	}
	// A package sentinel is rendered verbatim, because it is a fixed string.
	if got := SafeErrorMessage(ErrBudgetExceeded); got != ErrBudgetExceeded.Error() {
		t.Fatalf("sentinel rendering = %q", got)
	}
	// Typed detection still works through the wrapper.
	wrapped := errors.Join(ErrBoundedLockLost, errors.New(leak))
	if !errors.Is(wrapped, ErrBoundedLockLost) {
		t.Fatal("typed detection lost")
	}
	if msg := SafeErrorMessage(wrapped); strings.Contains(msg, "neon.tech") {
		t.Fatalf("joined error leaked: %q", msg)
	}
}

// ---- BR-04: live lock ownership, proven with the local mechanism only ----

func TestBoundedWriteRefusesWhenTheLockSessionIsGone(t *testing.T) {
	ctx, _, store := openMarketTestStore(t)

	// The bounded class needs a permitted Neon pool, which this test must not
	// contact. What is testable locally is the ownership check itself: a store
	// in bounded class with no live lock connection must refuse to begin a
	// write rather than reuse cached authorization.
	w := dayWindow(t, "2026-12-01")
	sha := strings.Repeat("e", 64)
	permit := validPermit(t, w, sha, "ep-x.aws.neon.tech:5432/db/role")
	synthetic := &Store{
		pool:  store.pool,
		opts:  StoreOptions{WritesEnabled: true, Permit: permit, ConfigSHA256: sha, Window: w},
		class: TargetNeonBounded,
	}
	// authOnce is deliberately set: this models exactly the dangerous case
	// the review described, where proof was cached and the lock session died.
	synthetic.authOnce = true
	synthetic.boundedConn = nil

	if _, err := synthetic.beginWrite(ctx); !errors.Is(err, ErrBoundedLockLost) {
		t.Fatalf("a write without a live lock session must be refused, got %v", err)
	}

	// With a live connection that does NOT hold the key, the check must also
	// refuse: holding a connection is not holding the lock.
	conn, err := store.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	synthetic.boundedConn = conn
	if _, err := synthetic.beginWrite(ctx); !errors.Is(err, ErrBoundedLockLost) {
		t.Fatalf("a connection without the advisory key must be refused, got %v", err)
	}

	// Taking the key on that very connection makes the write path legal.
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, boundedRunLockKey).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	if !locked {
		t.Fatal("could not take the bounded key for the positive control")
	}
	defer func() {
		var released bool
		_ = conn.QueryRow(context.Background(), `SELECT pg_advisory_unlock($1)`, boundedRunLockKey).Scan(&released)
	}()
	tx, err := synthetic.beginWrite(ctx)
	if err != nil {
		t.Fatalf("a live lock holder must be able to begin a write: %v", err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatalf("rollback: %v", err)
	}
}
