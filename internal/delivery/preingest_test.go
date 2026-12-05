package delivery

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func bytesSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func boundGatePermit(t *testing.T, spoolDir, reportID string, payload []byte) (*PermitStore, PermitRecord, *SessionStore, LifecycleProbe) {
	t.Helper()
	at := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	store := &PermitStore{SpoolDir: spoolDir, Now: func() time.Time { return at }}
	probe := syntheticLifecycle(4242, "Sat Dec 5 07:00:00 2026", "boot-test", []int{4242})
	token, ok, err := EvaluateLifecycle(probe, "")
	if err != nil || !ok {
		t.Fatal(err)
	}
	clock := NewFakeClock(at)
	sessions := &SessionStore{Dir: filepath.Join(spoolDir, "session"), Clock: clock}
	session, err := sessions.Arm(ArmOptions{
		SessionID: "session-a", AnchorAt: at, Interval: time.Hour,
		Lateness: CompiledLateness, MaxItems: CompiledMaxItems, LifecycleToken: token,
	})
	if err != nil {
		t.Fatal(err)
	}
	want := testPermitRecord(reportID, at)
	want.LifecycleToken = token
	want.Epoch = session.Epoch
	if _, err := store.Issue(want); err != nil {
		t.Fatal(err)
	}
	want.PayloadSHA256 = bytesSHA256(payload)
	if _, err := store.BindPayloadSHA(reportID, want.PayloadSHA256); err != nil {
		t.Fatal(err)
	}
	if err := sessions.MarkOccurrenceAccepted(at); err != nil {
		t.Fatal(err)
	}
	return store, want, sessions, probe
}

func TestValidateFullGateNNDARequiresBoundPermit(t *testing.T) {
	payload := []byte(`{"report_id":"report-nnd","status":"NO_NEW_DATA","items":[]}`)
	permits, want, sessions, probe := boundGatePermit(t, t.TempDir(), "report-nnd", payload)
	err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{
		AllowNNDA: true, Permits: permits, RequirePermit: true,
		RequirePayloadSHA: true, PermitWant: want,
		Sessions: sessions, LifecycleProbe: probe,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{AllowNNDA: true, RequirePermit: true}); !errors.Is(err, ErrPreingestRefuse) {
		t.Fatalf("missing permit store=%v", err)
	}
}

func TestValidateFullGateDryAndFullSites(t *testing.T) {
	payload := []byte(`{"report_id":"report-sites","status":"OK","items":[{"event_id":"event-1"}]}`)
	if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{DryStage: true}); err != nil {
		t.Fatalf("dry-stage gate=%v", err)
	}
	if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{}); !errors.Is(err, ErrPreingestRefuse) {
		t.Fatalf("full gate without verdict=%v", err)
	}
}

func TestValidateFullGateVerdictContract(t *testing.T) {
	dir := t.TempDir()
	payload := []byte(`{"report_id":"report-v","status":"OK","items":[{"event_id":"event-1"},{"event_id":"event-2"}]}`)
	permits, want, sessions, probe := boundGatePermit(t, dir, "report-v", payload)
	verdictPath := filepath.Join(dir, "verdict.json")
	verdict := []byte(`{"report_id":"report-v","items":[{"event_id":"event-1","verification_status":"VERIFIED"},{"event_id":"event-2","verification_status":"UNVERIFIED"}],"status":"OK"}`)
	if err := os.WriteFile(verdictPath, verdict, 0o600); err != nil {
		t.Fatal(err)
	}
	opts := GateOpts{
		VerdictPath: verdictPath, VerdictSHA256: bytesSHA256(verdict),
		Permits: permits, RequirePermit: true, RequirePayloadSHA: true, PermitWant: want,
		Sessions: sessions, LifecycleProbe: probe,
	}
	if err := ValidateFullGate(payload, bytesSHA256(payload), opts); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name    string
		verdict []byte
		path    string
	}{
		{"report_id", []byte(`{"report_id":"other","items":[{"event_id":"event-1"},{"event_id":"event-2"}]}`), verdictPath},
		{"item_set", []byte(`{"report_id":"report-v","items":[{"event_id":"event-1"}]}`), verdictPath},
		{"rejected", []byte(`{"report_id":"report-v","items":[{"event_id":"event-1","verification_status":"REJECTED"},{"event_id":"event-2"}]}`), verdictPath},
		{"unreadable", verdict, filepath.Join(dir, "missing.json")},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			if tc.name != "unreadable" {
				if err := os.WriteFile(path, tc.verdict, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			bad := opts
			bad.VerdictPath = path
			bad.VerdictSHA256 = bytesSHA256(tc.verdict)
			err := ValidateFullGate(payload, bytesSHA256(payload), bad)
			if err == nil {
				t.Fatal("expected refusal")
			}
			if tc.name == "rejected" && !errors.Is(err, ErrVerdictRejected) {
				t.Fatalf("rejected error=%v", err)
			}
		})
	}
}

func TestValidateFullGateVerdictExactEnums(t *testing.T) {
	dir := t.TempDir()
	payload := []byte(`{"report_id":"enum-v","status":"OK","items":[{"event_id":"event-1"}]}`)
	permits, want, sessions, probe := boundGatePermit(t, dir, "enum-v", payload)
	path := filepath.Join(dir, "verdict-enum.json")
	base := GateOpts{
		VerdictPath: path, Permits: permits, RequirePermit: true,
		RequirePayloadSHA: true, PermitWant: want, Sessions: sessions, LifecycleProbe: probe,
	}
	bad := [][]byte{
		[]byte(`{"report_id":"enum-v","items":[{"event_id":"event-1"}]}`),
		[]byte(`{"report_id":"enum-v","items":[{"event_id":"event-1","verification_status":""}]}`),
		[]byte(`{"report_id":"enum-v","items":[{"event_id":"event-1","verification_status":" VERIFIED"}]}`),
		[]byte(`{"report_id":"enum-v","items":[{"event_id":"event-1","verification_status":"PASS"}]}`),
		[]byte(`{"report_id":"enum-v","status":"","items":[{"event_id":"event-1","verification_status":"VERIFIED"}]}`),
		[]byte(`{"report_id":"enum-v","status":"APPROVED","items":[{"event_id":"event-1","verification_status":"VERIFIED"}]}`),
	}
	for i, verdict := range bad {
		if err := os.WriteFile(path, verdict, 0o600); err != nil {
			t.Fatal(err)
		}
		opts := base
		opts.VerdictSHA256 = bytesSHA256(verdict)
		if err := ValidateFullGate(payload, bytesSHA256(payload), opts); !errors.Is(err, ErrPreingestRefuse) {
			t.Fatalf("case %d error=%v", i, err)
		}
	}
}

func TestValidateFullGateCeilingAndTOCTOU(t *testing.T) {
	var b strings.Builder
	b.WriteString(`{"report_id":"too-many","status":"OK","items":[`)
	for i := 0; i < CompiledMaxItems+1; i++ {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`{"event_id":"e`)
		b.WriteByte(byte('0' + i))
		b.WriteString(`"}`)
	}
	b.WriteString(`]}`)
	payload := []byte(b.String())
	if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{DryStage: true}); !errors.Is(err, ErrPreingestRefuse) {
		t.Fatalf("oversized items=%v", err)
	}
	original := []byte(`{"report_id":"r","status":"NO_NEW_DATA","items":[]}`)
	swapped := []byte(`{"report_id":"r","status":"NO_NEW_DATA","items":[],"swapped":true}`)
	if err := RevalidateAcquiredSHA(swapped, bytesSHA256(original)); !errors.Is(err, ErrPreingestRefuse) {
		t.Fatalf("TOCTOU=%v", err)
	}
}
