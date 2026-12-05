package delivery

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestSlotConcurrentClaimOneWinner(t *testing.T) {
	dir := t.TempDir()
	boundary, err := BangkokSlotBoundary(time.Date(2026, 12, 2, 4, 15, 0, 0, time.FixedZone("ICT", 7*3600)))
	if err != nil {
		t.Fatal(err)
	}
	key := SlotKey{WorkflowID: "wf-race", Asset: "BTCUSDT", BoundaryUTC: boundary}

	for round := 0; round < 100; round++ {
		_ = os.Remove(filepath.Join(dir, key.fileName()))
		_ = os.Remove(filepath.Join(dir, key.fileName()+".lock"))
		_ = os.Remove(filepath.Join(dir, "_ledger.lock"))
		var wg sync.WaitGroup
		wins := make(chan string, 2)
		errs := make(chan error, 2)
		owners := []string{
			filepath.Join("a", strconv.Itoa(round), "x"),
			filepath.Join("b", strconv.Itoa(round), "y"),
		}
		for _, owner := range owners {
			wg.Add(1)
			go func(owner string) {
				defer wg.Done()
				led := &SlotLedger{Dir: dir}
				rec, err := led.Claim(key, owner, time.Minute)
				if err != nil {
					errs <- err
					return
				}
				if rec.ReportID == "" {
					errs <- errEmptyReportID
					return
				}
				wins <- rec.ReportID + "|" + owner
			}(owner)
		}
		wg.Wait()
		close(wins)
		close(errs)
		var winCount, errCount int
		for range wins {
			winCount++
		}
		for range errs {
			errCount++
		}
		if winCount != 1 || errCount != 1 {
			t.Fatalf("round %d: wins=%d errs=%d", round, winCount, errCount)
		}
	}
}

var errEmptyReportID = errString("empty report_id")

type errString string

func (e errString) Error() string { return string(e) }

func TestSlotSameOwnerReclaimRefused(t *testing.T) {
	dir := t.TempDir()
	led := &SlotLedger{Dir: dir}
	key := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	if _, err := led.Claim(key, "run-1", time.Minute); err != nil {
		t.Fatal(err)
	}
	_, err := led.Claim(key, "run-1", time.Minute)
	if !errors.Is(err, ErrSlotConflict) {
		t.Fatalf("expected ErrSlotConflict, got %v", err)
	}
}

func TestSlotExpiredUnprovenLeaseRefused(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	led := &SlotLedger{Dir: dir, Now: func() time.Time { return now }}
	key := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	if _, err := led.Claim(key, "run-a", time.Second); err != nil {
		t.Fatal(err)
	}
	led.Now = func() time.Time { return now.Add(2 * time.Second) }
	_, err := led.Claim(key, "run-b", time.Minute)
	if !errors.Is(err, ErrSlotConflict) {
		t.Fatalf("expected expired_unproven refuse, got %v", err)
	}
}

func TestSlotCrossBoundaryActiveRefused(t *testing.T) {
	dir := t.TempDir()
	led := &SlotLedger{Dir: dir}
	b1 := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)
	b2 := b1.Add(4 * time.Hour)
	k1 := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: b1}
	k2 := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: b2}
	if _, err := led.Claim(k1, "run-1", time.Minute); err != nil {
		t.Fatal(err)
	}
	_, err := led.Claim(k2, "run-2", time.Minute)
	if !errors.Is(err, ErrSlotConflict) {
		t.Fatalf("expected cross_boundary refuse, got %v", err)
	}
}

func TestSlotStaleFenceGapDrainForeignLease(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 12, 2, 1, 0, 0, 0, time.UTC)
	led := &SlotLedger{Dir: dir, Now: func() time.Time { return now }}
	key := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	rec, err := led.Claim(key, "o1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.MarkStagedPayload(key, "o1", rec.FenceToken+1, rec.ReportID, "abc"); err == nil {
		t.Fatal("expected stale fence refusal")
	}
	if err := led.MarkStagedPayload(key, "o1", rec.FenceToken, rec.ReportID, ""); err == nil {
		t.Fatal("expected empty payload_sha256 refusal")
	}
	if err := led.MarkStagedPayload(key, "o1", rec.FenceToken, rec.ReportID, "abc"); err != nil {
		t.Fatal(err)
	}
	d1, err := led.BeginDrain(key, "d1")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := led.BeginDrain(key, "d2"); err == nil {
		t.Fatal("expected foreign active drain lease refusal")
	}
	if err := led.MarkDone(key, "d1", d1.FenceToken); err != nil {
		t.Fatal(err)
	}
	gapKey := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: key.BoundaryUTC.Add(-4 * time.Hour)}
	if err := led.MarkGap(gapKey); err != nil {
		t.Fatal(err)
	}
	if err := led.MarkGap(gapKey); err == nil {
		t.Fatal("gap overwrite must fail")
	}
}

func TestSlotClaimULIDStableAcrossReload(t *testing.T) {
	dir := t.TempDir()
	led := &SlotLedger{Dir: dir}
	key := SlotKey{WorkflowID: "wf2", Asset: "BTCUSDT", BoundaryUTC: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	rec, err := led.Claim(key, "o-unique", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := led.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	if loaded.ReportID != rec.ReportID {
		t.Fatalf("ULID mutated %s vs %s", loaded.ReportID, rec.ReportID)
	}
}

func TestSlotCrossProcessClaimOneWinner(t *testing.T) {
	binDir := t.TempDir()
	bin := filepath.Join(binDir, "slotclaim")
	build := exec.Command("go", "build", "-o", bin, "./testdata/slotclaim")
	build.Dir = "."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("cross-process helper build failed: %v\n%s", err, out)
	}
	boundary := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC).Format(time.RFC3339)
	for round := 0; round < 20; round++ {
		dir := t.TempDir()
		run := func(owner string) (ok bool, reportID string) {
			cmd := exec.Command(bin, dir, "wf-x", "BTCUSDT", boundary, owner)
			out, err := cmd.CombinedOutput()
			if err != nil {
				return false, ""
			}
			var rec SlotRecord
			if json.Unmarshal(out, &rec) != nil {
				return false, ""
			}
			return true, rec.ReportID
		}
		type result struct {
			ok bool
			id string
		}
		ch := make(chan result, 2)
		for _, owner := range []string{"proc-a-" + string(rune('A'+round%10)), "proc-b-" + string(rune('A'+round%10))} {
			go func(owner string) {
				ok, id := run(owner)
				ch <- result{ok: ok, id: id}
			}(owner)
		}
		wins := 0
		var id string
		for i := 0; i < 2; i++ {
			r := <-ch
			if !r.ok {
				continue
			}
			wins++
			if id == "" {
				id = r.id
			} else if id != r.id {
				t.Fatalf("round %d: conflicting ULIDs", round)
			}
		}
		if wins != 1 {
			t.Fatalf("round %d: expected exactly one winner, got %d", round, wins)
		}
	}
}

func TestSlotMarkFailedTerminalUnblocksFutureBoundary(t *testing.T) {
	dir := t.TempDir()
	led := &SlotLedger{Dir: dir}
	b1 := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)
	b2 := b1.Add(4 * time.Hour)
	k1 := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: b1}
	k2 := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: b2}
	rec, err := led.Claim(k1, "run-a", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := led.Claim(k2, "run-b", time.Minute); err == nil {
		t.Fatal("cross-boundary must block while open")
	}
	if err := led.MarkFailed(k1, "wrong", rec.FenceToken, "SU", "ev"); err == nil {
		t.Fatal("wrong owner must not mutate")
	}
	loaded, _ := led.Load(k1)
	if loaded.State != SlotClaimed {
		t.Fatalf("mutated on bad fence: %s", loaded.State)
	}
	if err := led.MarkFailed(k1, "run-a", rec.FenceToken, "SOURCE_UNAVAILABLE", "   "); err == nil {
		t.Fatal("blank evidence must not mutate")
	}
	loaded, _ = led.Load(k1)
	if loaded.State != SlotClaimed || loaded.FailedOwner != "" || loaded.FailureEvidence != "" {
		t.Fatalf("blank evidence mutated: %+v", loaded)
	}
	if err := led.MarkFailed(k1, "run-a", rec.FenceToken+1, "SOURCE_UNAVAILABLE", "researcher:done"); err == nil {
		t.Fatal("bad fence must not mutate")
	}
	if err := led.MarkFailed(k1, "run-a", rec.FenceToken, "SOURCE_UNAVAILABLE", "researcher:done"); err != nil {
		t.Fatal(err)
	}
	failed, _ := led.Load(k1)
	if failed.State != SlotFailed || !failed.CollectionTerminal {
		t.Fatalf("%+v", failed)
	}
	if failed.FailedOwner != "run-a" || failed.FailureReason != "SOURCE_UNAVAILABLE" || failed.FailureEvidence != "researcher:done" {
		t.Fatalf("audit fields missing: %+v", failed)
	}
	if failed.LeaseOwner != "" {
		t.Fatalf("lease must clear after fail: %+v", failed)
	}
	if err := led.MarkFailed(k1, "run-a", failed.FenceToken, "again", "x"); err == nil {
		t.Fatal("failed immutable")
	}
	if _, err := led.Claim(k1, "run-c", time.Minute); err == nil {
		t.Fatal("same failed slot unreclaimable")
	}
	if _, err := led.Claim(k2, "run-d", time.Minute); err != nil {
		t.Fatalf("future boundary after terminal failed: %v", err)
	}
}

func TestSlotCrossProcessSameOwnerRefused(t *testing.T) {
	binDir := t.TempDir()
	bin := filepath.Join(binDir, "slotclaim")
	build := exec.Command("go", "build", "-o", bin, "./testdata/slotclaim")
	build.Dir = "."
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v\n%s", err, out)
	}
	dir := t.TempDir()
	boundary := time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC).Format(time.RFC3339)
	cmd1 := exec.Command(bin, dir, "wf-s", "BTCUSDT", boundary, "same-owner")
	if out, err := cmd1.CombinedOutput(); err != nil {
		t.Fatalf("first claim: %v\n%s", err, out)
	}
	cmd2 := exec.Command(bin, dir, "wf-s", "BTCUSDT", boundary, "same-owner")
	if _, err := cmd2.CombinedOutput(); err == nil {
		t.Fatal("same-owner second process must fail")
	}
}

func TestMarkStagedForbiddenWithoutPayloadSha(t *testing.T) {
	dir := t.TempDir()
	led := &SlotLedger{Dir: dir}
	key := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	rec, err := led.Claim(key, "o1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.MarkStaged(key, "o1", rec.FenceToken, rec.ReportID); err == nil {
		t.Fatal("MarkStaged without sha must fail")
	}
}

func TestBeginDrainRefuseEmptyPayloadSha(t *testing.T) {
	dir := t.TempDir()
	led := &SlotLedger{Dir: dir}
	key := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: time.Date(2026, 12, 1, 17, 0, 0, 0, time.UTC)}
	rec, err := led.Claim(key, "o1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := led.MarkStagedPayload(key, "o1", rec.FenceToken, rec.ReportID, "deadbeef"); err != nil {
		t.Fatal(err)
	}
	loaded, err := led.Load(key)
	if err != nil {
		t.Fatal(err)
	}
	loaded.PayloadSHA256 = ""
	raw, err := json.MarshalIndent(loaded, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(led.path(key), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := led.BeginDrain(key, "d1"); err == nil {
		t.Fatal("expected begin-drain refusal for empty payload_sha256")
	}
}

func TestSlotV1V2FileNamesCannotCollide(t *testing.T) {
	at := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	v1 := SlotKey{WorkflowID: "wf", Asset: "BTCUSDT", BoundaryUTC: at}
	v2 := SlotKeyV2("wf", "BTCUSDT", at)
	if v1.String() == v2.String() || v1.fileName() == v2.fileName() {
		t.Fatalf("v1/v2 collision: v1=%q v2=%q", v1.fileName(), v2.fileName())
	}
	if !strings.HasPrefix(v2.String(), "v2|") {
		t.Fatalf("v2 key lacks namespace: %q", v2.String())
	}
}
