package delivery

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func testPermitRecord(id string, at time.Time) PermitRecord {
	return PermitRecord{
		ReportID:       id,
		SessionID:      "session-a",
		OccurrenceUTC:  at.UTC(),
		FenceToken:     9,
		LifecycleToken: "life-a",
	}
}

func TestPermitIssueBindOnceAndRequire(t *testing.T) {
	now := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	store := &PermitStore{SpoolDir: dir, Now: func() time.Time { return now }}
	want := testPermitRecord("report-a", now)
	issued, err := store.Issue(want)
	if err != nil {
		t.Fatal(err)
	}
	if issued.PayloadSHA256 != "" || !issued.IssuedUTC.Equal(now) {
		t.Fatalf("issued=%+v", issued)
	}
	if _, err := store.RequirePermit(want, true); !errors.Is(err, ErrPermitMissing) {
		t.Fatalf("unbound permit=%v", err)
	}
	clockNow := now.Add(time.Minute)
	store.Now = func() time.Time { return clockNow }
	bound, err := store.BindPayloadSHA(want.ReportID, "sha-a")
	if err != nil {
		t.Fatal(err)
	}
	if bound.PayloadSHA256 != "sha-a" || bound.BoundAtUTC == nil || !bound.BoundAtUTC.Equal(clockNow) {
		t.Fatalf("bound=%+v", bound)
	}
	want.PayloadSHA256 = "sha-a"
	if _, err := store.RequirePermit(want, true); err != nil {
		t.Fatal(err)
	}
	if _, err := store.BindPayloadSHA(want.ReportID, "sha-a"); err != nil {
		t.Fatalf("same binding must be idempotent: %v", err)
	}
	if _, err := store.BindPayloadSHA(want.ReportID, "sha-b"); !errors.Is(err, ErrPermitImmutable) {
		t.Fatalf("changed binding=%v", err)
	}
}

func TestPermitMissingForeignAndDuplicateRefuse(t *testing.T) {
	now := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	store := &PermitStore{SpoolDir: t.TempDir(), Now: func() time.Time { return now }}
	want := testPermitRecord("report-a", now)
	if _, err := store.RequirePermit(want, false); !errors.Is(err, ErrPermitMissing) {
		t.Fatalf("missing=%v", err)
	}
	if _, err := store.Issue(want); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Issue(want); !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("duplicate=%v", err)
	}
	foreign := want
	foreign.SessionID = "session-foreign"
	if _, err := store.RequirePermit(foreign, false); !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("foreign session=%v", err)
	}
	foreign = want
	foreign.FenceToken++
	if _, err := store.RequirePermit(foreign, false); !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("foreign fence=%v", err)
	}
}

func TestPermitFilesStayUnderSpool(t *testing.T) {
	root := t.TempDir()
	spoolDir := filepath.Join(root, "spool")
	store := &PermitStore{SpoolDir: spoolDir}
	rec := testPermitRecord("../../outside", time.Now())
	if _, err := store.Issue(rec); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(filepath.Join(spoolDir, "permits"))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) == 0 {
		t.Fatal("permit was not persisted")
	}
	for _, entry := range entries {
		path := filepath.Join(spoolDir, "permits", entry.Name())
		abs, err := filepath.Abs(path)
		if err != nil {
			t.Fatal(err)
		}
		if !filepath.IsAbs(abs) || filepath.Dir(abs) != filepath.Join(spoolDir, "permits") {
			t.Fatalf("permit escaped spool: %s", abs)
		}
	}
}

func TestPermitDeliverySessionLifecycleExpiryAndRearm(t *testing.T) {
	payload := []byte(`{"report_id":"permit-live","status":"NO_NEW_DATA","items":[]}`)
	store, want, sessions, probe := boundGatePermit(t, t.TempDir(), "permit-live", payload)
	validation := PermitValidation{Sessions: sessions, Probe: probe}
	if _, err := store.RequirePermit(want, true, validation); err != nil {
		t.Fatalf("valid delivery permit=%v", err)
	}

	clock := sessions.Clock.(*FakeClock)
	if _, err := sessions.Disarm(); err != nil {
		t.Fatal(err)
	}
	clock.Advance(CompiledPermitFinishWindow - time.Minute)
	if _, err := store.RequirePermit(want, true, validation); err != nil {
		t.Fatalf("bounded Stop-finish permit=%v", err)
	}
	clock.Advance(2 * time.Minute)
	if _, err := store.RequirePermit(want, true, validation); !errors.Is(err, ErrPermitExpired) {
		t.Fatalf("expired permit=%v", err)
	}

	clock.Set(want.OccurrenceUTC.Add(time.Minute))
	rearmed, err := sessions.Arm(ArmOptions{
		SessionID: want.SessionID, AnchorAt: want.OccurrenceUTC, Interval: time.Hour,
		Lateness: CompiledLateness, MaxItems: CompiledMaxItems, LifecycleToken: want.LifecycleToken,
	})
	if err != nil {
		t.Fatal(err)
	}
	if rearmed.Epoch == want.Epoch {
		t.Fatal("rearm must allocate a fresh epoch")
	}
	if _, err := store.RequirePermit(want, true, validation); !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("stale rearm permit=%v", err)
	}
}

func TestPermitDeliveryForeignLifecycleDisarms(t *testing.T) {
	payload := []byte(`{"report_id":"permit-foreign","status":"NO_NEW_DATA","items":[]}`)
	store, want, sessions, _ := boundGatePermit(t, t.TempDir(), "permit-foreign", payload)
	foreign := syntheticLifecycle(4243, "Sat Dec 5 07:01:00 2026", "boot-test", []int{4243})
	if _, err := store.RequirePermit(want, true, PermitValidation{Sessions: sessions, Probe: foreign}); !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("foreign lifecycle=%v", err)
	}
	rec, err := sessions.Load()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Armed {
		t.Fatal("foreign live lifecycle must disarm")
	}
}
