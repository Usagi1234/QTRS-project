package delivery

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

func TestSpoolStageTransitionPreservesBytes(t *testing.T) {
	dir := t.TempDir()
	spool := &Spool{Dir: dir, Now: func() time.Time { return time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC) }}
	payload := []byte(`{"schema_version":"openbot_intel_report.v1","report_id":"01TESTREPORT000000000000001"}`)
	rec, err := spool.Stage("01TESTREPORT000000000000001", payload)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != SpoolPending {
		t.Fatalf("state=%s", rec.State)
	}
	st, err := os.Stat(filepath.Join(dir, "01TESTREPORT000000000000001.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.Mode().Perm()&0o077 != 0 {
		t.Fatalf("file perms too open: %v", st.Mode())
	}
	if err := spool.Transition(rec.ReportID, SpoolPending, SpoolInFlight, func(r *SpoolRecord) { r.Attempts = 1 }); err != nil {
		t.Fatal(err)
	}
	loaded, err := spool.Load(rec.ReportID)
	if err != nil {
		t.Fatal(err)
	}
	if string(loaded.Payload) != string(payload) {
		t.Fatal("payload mutated")
	}
	if loaded.State != SpoolInFlight || loaded.Attempts != 1 {
		t.Fatalf("loaded=%+v", loaded)
	}
}

func TestSlotLedgerClaimStageDrain(t *testing.T) {
	dir := t.TempDir()
	ledger := &SlotLedger{Dir: dir, Now: func() time.Time { return time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC) }}
	boundary, err := BangkokSlotBoundary(time.Date(2026, 12, 1, 8, 30, 0, 0, time.FixedZone("ICT", 7*3600)))
	if err != nil {
		t.Fatal(err)
	}
	key := SlotKey{WorkflowID: "ea00ea6e-ae47-4a45-b339-a14d186dadbf", Asset: "BTCUSDT", BoundaryUTC: boundary}
	rec, err := ledger.Claim(key, "collector-1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if rec.ReportID == "" || len(rec.ReportID) != 26 {
		t.Fatalf("claim must persist ULID report_id, got %q", rec.ReportID)
	}
	if _, err := ledger.Claim(key, "collector-2", time.Minute); err == nil {
		t.Fatal("expected overlapping claim rejection")
	}
	if err := ledger.MarkStagedPayload(key, "collector-1", rec.FenceToken, rec.ReportID, "abc"); err != nil {
		t.Fatal(err)
	}
	drain, err := ledger.BeginDrain(key, "deliver-1")
	if err != nil {
		t.Fatal(err)
	}
	if err := ledger.MarkDone(key, "deliver-1", drain.FenceToken); err != nil {
		t.Fatal(err)
	}
	if err := ledger.MarkGap(SlotKey{WorkflowID: key.WorkflowID, Asset: key.Asset, BoundaryUTC: boundary.Add(-4 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
}

func TestSpoolStageIdempotentAndRefuseOverwrite(t *testing.T) {
	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	payload := []byte(`{"report_id":"01TESTREPORT000000000000099"}`)
	rec, err := spool.Stage("01TESTREPORT000000000000099", payload)
	if err != nil {
		t.Fatal(err)
	}
	again, err := spool.Stage("01TESTREPORT000000000000099", payload)
	if err != nil {
		t.Fatal(err)
	}
	if again.Attempts != rec.Attempts || again.State != SpoolPending {
		t.Fatalf("idempotent stage mutated record: %+v", again)
	}
	if err := spool.Transition(rec.ReportID, SpoolPending, SpoolInFlight, nil); err != nil {
		t.Fatal(err)
	}
	if err := spool.Transition(rec.ReportID, SpoolInFlight, SpoolAccepted, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := spool.Stage(rec.ReportID, payload); err != nil {
		t.Fatal("same hash on accepted should no-op", err)
	}
	loaded, _ := spool.Load(rec.ReportID)
	if loaded.State != SpoolAccepted {
		t.Fatalf("accepted reset to %s", loaded.State)
	}
	if _, err := spool.Stage(rec.ReportID, []byte(`{"other":true}`)); err == nil {
		t.Fatal("different bytes must error")
	}
}

func TestSpoolConcurrentStageDifferentPayloads(t *testing.T) {
	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	id := "01TESTREPORT000000000000088"
	p1 := []byte(`{"a":1}`)
	p2 := []byte(`{"b":2}`)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, p := range [][]byte{p1, p2} {
		wg.Add(1)
		go func(p []byte) {
			defer wg.Done()
			_, err := spool.Stage(id, p)
			errs <- err
		}(p)
	}
	wg.Wait()
	close(errs)
	var okN, errN int
	for e := range errs {
		if e == nil {
			okN++
		} else {
			errN++
		}
	}
	if okN != 1 || errN != 1 {
		t.Fatalf("expected one stage win and one refuse, ok=%d err=%d", okN, errN)
	}
	rec, err := spool.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != SpoolPending {
		t.Fatalf("state=%s", rec.State)
	}
}

func TestSpoolStageVsTransitionAcceptedNoReset(t *testing.T) {
	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	id := "01TESTREPORT000000000000077"
	payload := []byte(`{"ok":true}`)
	if _, err := spool.Stage(id, payload); err != nil {
		t.Fatal(err)
	}
	// Reach accepted via allowed edges only (pending→in_flight→accepted).
	if err := spool.Transition(id, SpoolPending, SpoolInFlight, nil); err != nil {
		t.Fatal(err)
	}
	if err := spool.Transition(id, SpoolInFlight, SpoolAccepted, nil); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, _ = spool.Stage(id, payload)
	}()
	go func() {
		defer wg.Done()
		_ = spool.Transition(id, SpoolAccepted, SpoolPending, nil)
	}()
	wg.Wait()
	rec, err := spool.Load(id)
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != SpoolAccepted {
		t.Fatalf("accepted must not reset, state=%s", rec.State)
	}
}

func TestSpoolTransitionTerminalAndUnknownRefuse(t *testing.T) {
	dir := t.TempDir()
	spool := &Spool{Dir: dir}
	id := "01TESTREPORT000000000000066"
	if _, err := spool.Stage(id, []byte(`{"x":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := spool.Transition(id, SpoolPending, SpoolInFlight, nil); err != nil {
		t.Fatal(err)
	}
	if err := spool.Transition(id, SpoolInFlight, SpoolInFlight, nil); err == nil {
		t.Fatal("in_flight→in_flight must refuse")
	}
	if err := spool.Transition(id, SpoolInFlight, SpoolAccepted, nil); err != nil {
		t.Fatal(err)
	}
	if err := spool.Transition(id, SpoolAccepted, SpoolPending, nil); err == nil {
		t.Fatal("leave accepted must refuse")
	}
	rec, _ := spool.Load(id)
	if rec.State != SpoolAccepted {
		t.Fatalf("mutated to %s", rec.State)
	}
	id2 := "01TESTREPORT000000000000055"
	if _, err := spool.Stage(id2, []byte(`{"y":1}`)); err != nil {
		t.Fatal(err)
	}
	if err := spool.Transition(id2, SpoolPending, SpoolAccepted, nil); err == nil {
		t.Fatal("unknown pending→accepted must refuse")
	}
}

func TestULIDLength(t *testing.T) {
	id, err := NewULID()
	if err != nil {
		t.Fatal(err)
	}
	if len(id) != 26 {
		t.Fatalf("len=%d id=%s", len(id), id)
	}
}
