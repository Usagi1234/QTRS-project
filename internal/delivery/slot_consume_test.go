package delivery

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func consumeLedger(t *testing.T, now time.Time) *SlotLedger {
	t.Helper()
	return &SlotLedger{Dir: t.TempDir(), Now: func() time.Time { return now }}
}

// MarkCollecting consumes a claimed handoff exactly once: the first delivery wins and
// every later one is refused, which is the only control for a re-signed replay under a
// new delivery id (class R-b) and for simultaneous deliveries (R-c).
func TestMarkCollectingIsSingleUse(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	ledger := consumeLedger(t, occ)
	key := SlotKeyV2("wf", "BTCUSDT", occ)
	claimed, err := ledger.Claim(key, "inv-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	consumed, err := ledger.MarkCollecting(key, claimed.LeaseOwner, claimed.FenceToken, claimed.ReportID)
	if err != nil {
		t.Fatalf("first consume=%v", err)
	}
	if consumed.State != SlotCollecting {
		t.Fatalf("state=%s want collecting", consumed.State)
	}
	// The collection fence and lease are preserved so staging and recovery still work.
	if consumed.FenceToken != claimed.FenceToken || consumed.LeaseOwner != claimed.LeaseOwner {
		t.Fatalf("consume must not change the collection fence or lease: %+v", consumed)
	}
	if consumed.LeaseUntil == nil {
		t.Fatalf("lease deadline must be preserved")
	}

	_, err = ledger.MarkCollecting(key, claimed.LeaseOwner, claimed.FenceToken, claimed.ReportID)
	if !errors.Is(err, ErrSlotConflict) || !strings.Contains(err.Error(), "handoff_already_consumed") {
		t.Fatalf("second consume=%v want handoff_already_consumed conflict", err)
	}
}

// Fence and owner equality are mandatory: a replay that guesses one field is refused.
func TestMarkCollectingRequiresOwnerFenceAndReportID(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	ledger := consumeLedger(t, occ)
	key := SlotKeyV2("wf", "BTCUSDT", occ)
	claimed, err := ledger.Claim(key, "inv-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.MarkCollecting(key, "inv-other", claimed.FenceToken, claimed.ReportID); err == nil ||
		!strings.Contains(err.Error(), "fence mismatch") {
		t.Fatalf("wrong owner=%v want fence mismatch", err)
	}
	if _, err := ledger.MarkCollecting(key, claimed.LeaseOwner, claimed.FenceToken+1, claimed.ReportID); err == nil ||
		!strings.Contains(err.Error(), "fence mismatch") {
		t.Fatalf("wrong fence=%v want fence mismatch", err)
	}
	if _, err := ledger.MarkCollecting(key, claimed.LeaseOwner, claimed.FenceToken, "rep-forged"); err == nil ||
		!strings.Contains(err.Error(), "report_id mismatch") {
		t.Fatalf("forged report_id=%v want report_id mismatch", err)
	}
	if _, err := ledger.MarkCollecting(key, "", claimed.FenceToken, claimed.ReportID); err == nil {
		t.Fatalf("empty owner must be refused")
	}
	// None of the refusals may have moved the slot.
	rec, err := ledger.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != SlotClaimed {
		t.Fatalf("state=%s want claimed after refusals", rec.State)
	}
}

// Concurrent deliveries: exactly one consume succeeds under the per-key lock.
func TestMarkCollectingConcurrentConsumeExactlyOneWinner(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	ledger := consumeLedger(t, occ)
	key := SlotKeyV2("wf", "BTCUSDT", occ)
	claimed, err := ledger.Claim(key, "inv-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	const racers = 8
	var wg sync.WaitGroup
	var mu sync.Mutex
	wins, conflicts := 0, 0
	for i := 0; i < racers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := ledger.MarkCollecting(key, claimed.LeaseOwner, claimed.FenceToken, claimed.ReportID)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				wins++
			case errors.Is(err, ErrSlotConflict):
				conflicts++
			default:
				t.Errorf("unexpected error=%v", err)
			}
		}()
	}
	wg.Wait()
	if wins != 1 || conflicts != racers-1 {
		t.Fatalf("wins=%d conflicts=%d want 1/%d", wins, conflicts, racers-1)
	}
}

// Downstream transitions still accept a consumed slot: staging and manual recovery work.
func TestMarkCollectingKeepsDownstreamTransitionsWorking(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)

	// staging
	ledger := consumeLedger(t, occ)
	key := SlotKeyV2("wf", "BTCUSDT", occ)
	claimed, err := ledger.Claim(key, "inv-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.MarkCollecting(key, claimed.LeaseOwner, claimed.FenceToken, claimed.ReportID); err != nil {
		t.Fatal(err)
	}
	if err := ledger.MarkStagedPayload(key, claimed.LeaseOwner, claimed.FenceToken, claimed.ReportID,
		"7f83b1657ff1fc53b92dc18148a1d65dfc2d4b1fa3d677284addd200126d9069"); err != nil {
		t.Fatalf("staging after consume=%v", err)
	}
	if rec, err := ledger.Load(key); err != nil || rec.State != SlotStaged {
		t.Fatalf("rec=%+v err=%v want staged", rec, err)
	}

	// manual recovery
	ledger2 := consumeLedger(t, occ)
	claimed2, err := ledger2.Claim(key, "inv-2", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger2.MarkCollecting(key, claimed2.LeaseOwner, claimed2.FenceToken, claimed2.ReportID); err != nil {
		t.Fatal(err)
	}
	if err := ledger2.MarkFailed(key, claimed2.LeaseOwner, claimed2.FenceToken, "verified stopped", "owner-verified"); err != nil {
		t.Fatalf("mark-failed after consume=%v", err)
	}
	if rec, err := ledger2.Load(key); err != nil || rec.State != SlotFailed || !rec.CollectionTerminal {
		t.Fatalf("rec=%+v err=%v want terminal failed", rec, err)
	}
}

// A consumed slot is still an OPEN collection, so the cross-boundary protection that
// halts the cadence keeps working after the consume.
func TestConsumedSlotStillBlocksOtherBoundaries(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	ledger := consumeLedger(t, occ)
	first := SlotKeyV2("wf", "BTCUSDT", occ)
	claimed, err := ledger.Claim(first, "inv-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ledger.MarkCollecting(first, claimed.LeaseOwner, claimed.FenceToken, claimed.ReportID); err != nil {
		t.Fatal(err)
	}
	_, err = ledger.Claim(SlotKeyV2("wf", "BTCUSDT", occ.Add(4*time.Hour)), "inv-2", time.Minute)
	if !errors.Is(err, ErrSlotConflict) || !strings.Contains(err.Error(), "cross_boundary_active") {
		t.Fatalf("claim of a later boundary=%v want cross_boundary_active", err)
	}
}

// Terminal and non-claimed states refuse the consume outright.
func TestMarkCollectingRefusesNonClaimedStates(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	ledger := consumeLedger(t, occ)
	key := SlotKeyV2("wf", "BTCUSDT", occ)

	if _, err := ledger.MarkCollecting(key, "inv-1", 1, ""); err == nil {
		t.Fatalf("a missing record must be refused")
	}
	if err := ledger.MarkGap(key); err != nil {
		t.Fatal(err)
	}
	_, err := ledger.MarkCollecting(key, "inv-1", 1, "")
	if !errors.Is(err, ErrSlotConflict) {
		t.Fatalf("gap state=%v want conflict", err)
	}
}
