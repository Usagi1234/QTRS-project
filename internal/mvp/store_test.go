package mvp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestTheMemoryStoreRecordsTheWholeLifecycle(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()

	if err := s.OpenSession(ctx, "s1", fixedNow, "policy-v1"); err != nil {
		t.Fatalf("OpenSession: %v", err)
	}
	in := Intent{IntentID: "i1", ClientOrderID: "c1", SessionID: "s1", Symbol: "BTCUSDT",
		Side: SideLong, BaseQty: 0.001}
	if err := s.CommitIntent(ctx, in); err != nil {
		t.Fatalf("CommitIntent: %v", err)
	}
	ok, err := s.IntentExists(ctx, "i1")
	if err != nil || !ok {
		t.Fatalf("IntentExists: %v %v", ok, err)
	}
	if ok, _ := s.IntentExists(ctx, "nope"); ok {
		t.Fatal("an unrecorded intent must not be reported as present")
	}
	if err := s.RecordSubmission(ctx, "i1", "c1", fixedNow); err != nil {
		t.Fatalf("RecordSubmission: %v", err)
	}
	if err := s.RecordAcknowledgement(ctx, "i1", OrderAck{OrderID: 1, ClientOrderID: "c1"},
		fixedNow); err != nil {
		t.Fatalf("RecordAcknowledgement: %v", err)
	}
	if err := s.RecordUnknownAcknowledgement(ctx, "c1", "transport error", fixedNow); err != nil {
		t.Fatalf("RecordUnknownAcknowledgement: %v", err)
	}
	if err := s.RecordReconciliation(ctx, "s1", Reconciliation{AtUTC: fixedNow}); err != nil {
		t.Fatalf("RecordReconciliation: %v", err)
	}
	if err := s.RecordEntryDecision(ctx, "s1", Snapshot{}, EntryDecision{Action: ActionLong}); err != nil {
		t.Fatalf("RecordEntryDecision: %v", err)
	}
	if err := s.RecordManageDecision(ctx, "s1", ManageProposal{Action: ActionHold}); err != nil {
		t.Fatalf("RecordManageDecision: %v", err)
	}
	if err := s.RecordAudit(ctx, AuditRecord{SessionID: "s1", Kind: "NOTE"}); err != nil {
		t.Fatalf("RecordAudit: %v", err)
	}
	if err := s.CloseSession(ctx, "s1", fixedNow, true, false); err != nil {
		t.Fatalf("CloseSession: %v", err)
	}

	if len(s.Submissions) != 1 || len(s.Acks) != 1 || len(s.UnknownAcks) != 1 ||
		len(s.Reconciliations) != 1 || len(s.EntryDecisions) != 1 || len(s.ManageDecisions) != 1 {
		t.Fatalf("every record must land: %+v", s)
	}
	kinds := strings.Join(s.AuditKinds(), ",")
	if !strings.Contains(kinds, "NOTE") || !strings.Contains(kinds, "SESSION_CLOSED") {
		t.Fatalf("audit kinds: %s", kinds)
	}
	if ids := s.IntentIDs(); len(ids) != 1 || ids[0] != "i1" {
		t.Fatalf("intent ids: %v", ids)
	}
}

func TestTheStoreFaultInjectorsModelTheAmbiguousCommit(t *testing.T) {
	s := NewMemoryStore()
	ctx := context.Background()
	boom := errors.New("lost the acknowledgement")

	// The write took effect and the acknowledgement was lost: the intent IS
	// visible afterwards, which is what makes the ambiguity resolvable.
	s.FailIntentCommit = boom
	s.IntentVisibleDespiteError = true
	if err := s.CommitIntent(ctx, Intent{IntentID: "i1"}); !errors.Is(err, boom) {
		t.Fatalf("the injected failure must surface: %v", err)
	}
	if ok, _ := s.IntentExists(ctx, "i1"); !ok {
		t.Fatal("the row landed despite the error")
	}

	// The write did not take effect.
	s.IntentVisibleDespiteError = false
	if err := s.CommitIntent(ctx, Intent{IntentID: "i2"}); !errors.Is(err, boom) {
		t.Fatalf("CommitIntent: %v", err)
	}
	if ok, _ := s.IntentExists(ctx, "i2"); ok {
		t.Fatal("nothing landed")
	}

	// And the ambiguity itself can be unresolvable.
	s.FailIntentExists = errors.New("still unreachable")
	if _, err := s.IntentExists(ctx, "i1"); err == nil {
		t.Fatal("an unreadable store must report the failure rather than answering false")
	}
}

func TestTheRecordingDraftIsAdditiveOnlyAndOutsideTheAppliedMigrations(t *testing.T) {
	const draft = "../../migrations/drafts/0005_demo_mvp_draft.sql"
	raw, err := os.ReadFile(draft)
	if err != nil {
		t.Fatalf("the recording draft must exist: %v", err)
	}
	// Comments explain what the draft must never do, so they are stripped
	// before the statements themselves are checked.
	var stmts []string
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		stmts = append(stmts, line)
	}
	body := strings.Join(stmts, "\n")
	upper := strings.ToUpper(body)

	// Additive only: nothing may change or remove a pre-existing object.
	for _, forbidden := range []string{
		"DROP ", "ALTER ", "TRUNCATE", "DELETE FROM", "UPDATE ", "INSERT INTO", "GRANT ", "REVOKE ",
	} {
		if strings.Contains(upper, forbidden) {
			t.Fatalf("the draft must be additive only, but contains %q", strings.TrimSpace(forbidden))
		}
	}
	if !strings.Contains(upper, "CREATE TABLE IF NOT EXISTS") {
		t.Fatal("the draft creates tables")
	}
	// It must not touch the market-data plane.
	if strings.Contains(body, "market_") {
		t.Fatal("Demo execution data must never be written into the public market-data tables")
	}
	// Every table it creates is namespaced to the Demo plane.
	for _, line := range strings.Split(body, "\n") {
		l := strings.TrimSpace(line)
		if !strings.HasPrefix(strings.ToUpper(l), "CREATE TABLE IF NOT EXISTS ") {
			continue
		}
		name := strings.Fields(l)[5]
		if !strings.HasPrefix(name, "demo_") {
			t.Fatalf("table %q must be namespaced demo_", name)
		}
	}

	// And the migrator cannot reach it: it is not in the applied directory.
	entries, err := os.ReadDir("../../migrations/sql")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	var applied []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".sql") {
			applied = append(applied, e.Name())
		}
	}
	if len(applied) != 4 {
		t.Fatalf("the applied migration set must stay at the 4 approved files, found %v", applied)
	}
	for _, name := range applied {
		if strings.Contains(name, "demo_mvp") {
			t.Fatalf("the Demo MVP draft must not sit in the applied directory: %s", name)
		}
	}
	if _, err := os.Stat(filepath.Join("../../migrations/sql", filepath.Base(draft))); err == nil {
		t.Fatal("a copy of the draft must not exist in the applied directory")
	}
}

func TestNothingInThisPackageReferencesTheCancelledBackfillWriter(t *testing.T) {
	// The cancelled simple backfill WRITER, and the market collector's own
	// storage path, must not become the Demo MVP's persistence route: this
	// package records through its own Recorder port.
	//
	// The READ side of the market package is a different thing and is reused
	// deliberately: market_rest.go drives market.PublicClient for public,
	// credential-free kline, mark, funding and open-interest reads, which are
	// already reviewed and already bounded. Re-implementing a second public
	// REST client to satisfy a blanket import ban would add an untested
	// duplicate, not safety. The ban below is therefore on the writing
	// symbols, which is what the finding was actually about.
	forbidden := []string{
		`"qtrs/internal/storage"`,
		"market.NewStore", "market.Store{", "market.NewCollector", "market.Collector",
		"market.NewJournal", "market.Journal",
	}
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatalf("read dir: %v", err)
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		raw, err := os.ReadFile(e.Name())
		if err != nil {
			t.Fatalf("read %s: %v", e.Name(), err)
		}
		for _, bad := range forbidden {
			if strings.Contains(string(raw), bad) {
				t.Fatalf("%s references %s: the cancelled backfill writer and the collector's storage "+
					"path are not the Demo MVP's persistence route", e.Name(), bad)
			}
		}
	}
}
