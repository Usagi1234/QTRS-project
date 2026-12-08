package schedule

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"qtrs/internal/delivery"
)

// syntheticProbe builds a lifecycle probe from fixture strings: no /bin/ps, no /usr/sbin/lsof.
func syntheticProbe(pid int, lstart string) delivery.LifecycleProbe {
	return delivery.ParseSyntheticFixture(
		delivery.NormalizePsLine(pid, 1, lstart, delivery.OpenBotMainExecutable),
		delivery.NormalizeLsofHolders([]int{pid}, delivery.OpenBotMainExecutable),
		"boot-session-fixture",
	)
}

func countJSONFiles(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return 0
		}
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") && !strings.HasPrefix(e.Name(), "_") {
			n++
		}
	}
	return n
}

// Test 4 — a stale lifecycle token denies against the REAL session store: the deny is
// persisted as a durable disarm, and there are zero ledger records, zero permits and
// zero network attempts.
func TestRealPortStaleLifecycleDenyPersistsDisarmAndWritesNothingElse(t *testing.T) {
	sessionDir := t.TempDir()
	ledgerDir := t.TempDir()
	spoolDir := t.TempDir()
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)

	store := &delivery.SessionStore{Dir: sessionDir, Clock: delivery.FuncClock{F: clock.Now}}
	if _, err := store.Arm(delivery.ArmOptions{
		SessionID:      "session-integration",
		AnchorAt:       anchor,
		Interval:       4 * time.Hour,
		Lateness:       15 * time.Minute,
		MaxItems:       1,
		LifecycleToken: "stale-token-from-a-previous-boot",
	}); err != nil {
		t.Fatal(err)
	}

	port := &DeliveryPort{
		Sessions:   store,
		Ledger:     &delivery.SlotLedger{Dir: ledgerDir, Now: clock.Now},
		Permits:    &delivery.PermitStore{SpoolDir: spoolDir, Now: clock.Now},
		Probe:      syntheticProbe(4321, "Sun Dec  6 08:00:00 2026"),
		WorkflowID: "wf-test",
		Asset:      "BTCUSDT",
		Lease:      time.Minute,
	}
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	err := run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt", err)
	}
	if countClass(out, ClassLifecycleDeny) != 1 {
		t.Fatalf("expected one lifecycle deny\n%s", out.String())
	}
	if !strings.Contains(findClass(out, ClassLifecycleDeny), "session_lifecycle_deny") {
		t.Fatalf("deny event must carry the authority error: %s", findClass(out, ClassLifecycleDeny))
	}

	// The durable disarm is mandatory and happens before any ledger or permit call.
	rec, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Armed {
		t.Fatalf("session must be disarmed after a lifecycle deny")
	}
	if rec.DisarmedAt == nil {
		t.Fatalf("disarmed_at must be persisted")
	}
	// Zero scope: ledger records, permits and network attempts.
	if n := countJSONFiles(t, ledgerDir); n != 0 {
		t.Fatalf("ledger records=%d want 0", n)
	}
	if n := countJSONFiles(t, filepath.Join(spoolDir, "permits")); n != 0 {
		t.Fatalf("permits=%d want 0", n)
	}
	if len(sender.requests) != 0 {
		t.Fatalf("network attempts=%d want 0", len(sender.requests))
	}
}

// The real port claims exactly once through the authority, and the handoff carries the
// live session epoch and the ledger's own report_id / lease_owner / fence_token.
func TestRealPortClaimProducesAuthoritativeHandoffIdentity(t *testing.T) {
	sessionDir := t.TempDir()
	ledgerDir := t.TempDir()
	spoolDir := t.TempDir()
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)

	probe := syntheticProbe(9876, "Sun Dec  6 08:30:00 2026")
	live, ok, err := delivery.EvaluateLifecycle(probe, "")
	if err != nil {
		t.Fatal(err)
	}
	_ = ok
	store := &delivery.SessionStore{Dir: sessionDir, Clock: delivery.FuncClock{F: clock.Now}}
	armed, err := store.Arm(delivery.ArmOptions{
		SessionID:      "session-integration-ok",
		AnchorAt:       anchor,
		Interval:       4 * time.Hour,
		Lateness:       15 * time.Minute,
		MaxItems:       1,
		LifecycleToken: live,
	})
	if err != nil {
		t.Fatal(err)
	}

	port := &DeliveryPort{
		Sessions:   store,
		Ledger:     &delivery.SlotLedger{Dir: ledgerDir, Now: clock.Now},
		Permits:    &delivery.PermitStore{SpoolDir: spoolDir, Now: clock.Now},
		Probe:      probe,
		WorkflowID: "wf-test",
		Asset:      "BTCUSDT",
		Lease:      time.Minute,
	}
	waiter := &fakeWaiter{clock: clock, maxSteps: 1}
	sender := &fakeSender{responses: []Response{{Status: 202}}}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	if err := run(t, loop, waiter); err != nil {
		t.Fatalf("Run=%v", err)
	}
	if len(sender.requests) != 1 {
		t.Fatalf("sends=%d want 1", len(sender.requests))
	}
	body := string(sender.requests[0].Body)
	ledgerRec, err := port.Ledger.Load(delivery.SlotKeyV2("wf-test", "BTCUSDT", anchor))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`"report_id":"` + ledgerRec.ReportID + `"`,
		`"lease_owner":"` + ledgerRec.LeaseOwner + `"`,
		`"run_mode":"live"`,
		`"live_collection":true`,
		`"key_version":"v2"`,
		`"session_id":"session-integration-ok"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("handoff body missing %s: %s", want, body)
		}
	}
	if !strings.Contains(body, `"session_epoch":`) || strings.Contains(body, `"session_epoch":0`) {
		t.Fatalf("handoff must carry a non-zero session_epoch: %s", body)
	}
	if armed.Epoch == 0 {
		t.Fatalf("armed epoch must be non-zero")
	}
	// Exactly one permit was issued at claim time, before any send.
	if n := countJSONFiles(t, filepath.Join(spoolDir, "permits")); n != 1 {
		t.Fatalf("permits=%d want 1", n)
	}
}

// Test 15 (end to end against the real ledger) — a slot left `claimed` at an earlier
// boundary blocks the next occurrence, which the loop reports as a loud halt with a
// complete pre-filled recovery command that it never executes.
func TestRealLedgerStuckSlotHaltsNextOccurrence(t *testing.T) {
	sessionDir := t.TempDir()
	ledgerDir := t.TempDir()
	spoolDir := t.TempDir()
	anchor := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock := newFakeClock(anchor)
	ledger := &delivery.SlotLedger{Dir: ledgerDir, Now: clock.Now}

	// A stuck claim from the previous boundary: claimed, never consumed, never terminal.
	stuck := anchor.Add(-4 * time.Hour)
	stuckRec, err := ledger.Claim(delivery.SlotKeyV2("wf-test", "BTCUSDT", stuck), "inv-previous", time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	probe := syntheticProbe(5555, "Sun Dec  6 08:45:00 2026")
	live, _, err := delivery.EvaluateLifecycle(probe, "")
	if err != nil {
		t.Fatal(err)
	}
	store := &delivery.SessionStore{Dir: sessionDir, Clock: delivery.FuncClock{F: clock.Now}}
	if _, err := store.Arm(delivery.ArmOptions{
		SessionID: "session-stuck", AnchorAt: anchor, Interval: 4 * time.Hour,
		Lateness: 15 * time.Minute, MaxItems: 1, LifecycleToken: live,
	}); err != nil {
		t.Fatal(err)
	}

	port := &DeliveryPort{
		Sessions: store, Ledger: ledger,
		Permits:    &delivery.PermitStore{SpoolDir: spoolDir, Now: clock.Now},
		Probe:      probe,
		WorkflowID: "wf-test", Asset: "BTCUSDT", Lease: time.Minute,
	}
	waiter := &fakeWaiter{clock: clock, maxSteps: 2}
	sender := &fakeSender{}
	out := &strings.Builder{}
	loop := testLoop(clock, waiter, port, sender, out, Options{Anchor: anchor})

	err = run(t, loop, waiter)
	if !errors.Is(err, ErrHalt) {
		t.Fatalf("Run=%v want ErrHalt", err)
	}
	line := findClass(out, ClassCrossBoundaryHalt)
	if line == "" {
		t.Fatalf("expected a cross-boundary halt\n%s", out.String())
	}
	for _, want := range []string{
		"blocking_boundary=" + stuck.Format(time.RFC3339),
		"inv-previous",
		"--fence 1",
		"slot mark-failed",
	} {
		if !strings.Contains(line, want) {
			t.Fatalf("halt event missing %q: %s", want, line)
		}
	}
	if len(sender.requests) != 0 {
		t.Fatalf("a halt must send nothing")
	}
	// The scheduler must NEVER recover on its own: the stuck slot is untouched.
	after, err := ledger.Load(delivery.SlotKeyV2("wf-test", "BTCUSDT", stuck))
	if err != nil {
		t.Fatal(err)
	}
	if after.State != delivery.SlotClaimed || after.CollectionTerminal || after.FenceToken != stuckRec.FenceToken {
		t.Fatalf("stuck slot was modified: %+v", after)
	}
}
