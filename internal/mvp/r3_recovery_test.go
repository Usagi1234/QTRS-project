package mvp

// r3 developer tests for R2-D restart recovery without a database. The SQL
// read-back itself is exercised by the adopted Reviewer SQL test and is
// PENDING_AUTHORIZATION when no isolated target is supplied.

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestR3RecoveredUnknownExitBlocksEntriesUntilResolved(t *testing.T) {
	h := newHarness(t)
	h.eng.SetRecoveredOperations([]UnresolvedIntent{{Operation: OpExit, ClientOrderID: "qtrs-exit-gone"}})
	if h.eng.CurrentGate().NewEntryAllowed {
		t.Fatal("an unresolved recovered exit did not block new entries")
	}
	if len(h.eng.RecoveredOperations()) != 1 {
		t.Fatalf("status does not show the recovered exit: %v", h.eng.RecoveredOperations())
	}
	err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("blocked"))
	if err == nil || !strings.Contains(err.Error(), "before the restart") {
		t.Fatalf("entry with an unresolved recovered exit returned %v", err)
	}
	if len(h.venue.MutatingCalls()) != 0 {
		t.Fatal("an entry was sent while a recovered exit was unresolved")
	}
	// The simulated venue proves absence synchronously, so a COMPLETE
	// reconciliation resolves it.
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if n := len(h.eng.RecoveredOperations()); n != 0 {
		t.Fatalf("%d recovered operation(s) still unresolved after a complete read", n)
	}
}

func TestR3RecoveredProtectionNeedsACompleteRead(t *testing.T) {
	h := newHarness(t)
	h.eng.SetRecoveredOperations([]UnresolvedIntent{{Operation: OpProtection, ClientOrderID: "entry-1-stop"}})
	// position ok, standard ok, conditional FAILS: incomplete, not resolved.
	h.venue.ReadFailures = []error{nil, nil, errors.New("conditional source down")}
	if _, err := h.eng.Reconcile(context.Background()); err == nil {
		t.Fatal("the incomplete read was reported complete")
	}
	if len(h.eng.RecoveredOperations()) != 1 {
		t.Fatal("an incomplete read resolved a recovered protection")
	}
	h.venue.ReadFailures = nil
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(h.eng.RecoveredOperations()) != 0 {
		t.Fatal("a complete read did not resolve the recovered protection")
	}
}

type activeLookupVenue struct{ *SimVenue }

func (v activeLookupVenue) OrderByClientID(context.Context, string) (VenueOrder, bool, error) {
	return VenueOrder{Status: "NEW"}, true, nil
}

func TestR3RecoveredExitStillActiveStaysUnresolved(t *testing.T) {
	h := newHarness(t)
	h.eng.venue = activeLookupVenue{h.venue}
	h.eng.SetRecoveredOperations([]UnresolvedIntent{{Operation: OpExit, ClientOrderID: "qtrs-exit-live"}})
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if len(h.eng.RecoveredOperations()) != 1 {
		t.Fatal("an exit the venue still shows as active was treated as resolved")
	}
}

func TestR3RestoredLatchBindsUntilExchangeChanges(t *testing.T) {
	h := newHarness(t)
	fp := h.eng.exposureFingerprint()
	h.eng.RestoreLatch(LatchExit, fp, "restored", fixedNow)
	if _, ok := h.eng.latched(LatchExit); !ok {
		t.Fatal("a restored latch for the current exchange state does not bind")
	}
	h.eng.RestoreLatch(LatchExit, "LONG|9.00000000", "restored", fixedNow)
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	if _, ok := h.eng.latched(LatchExit); ok {
		t.Fatal("a latch for a different exchange state still binds after a complete read")
	}
}
