package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qtrs/internal/delivery"
)

// End-to-end offline reproduction of the Phase-3 failure and its correction,
// through the real production adapter (delivery.BuildCanonicalReport ->
// intel.ValidateAndNormalize -> intel.VerifyEventID). No network, no database,
// no spool/slot/session mutation.
//
// Fixture: fixtures/news/event_id_mismatch_run8c817e87.upstream.json is a
// byte-identical copy of the retained upstream payload of failed run
// 8c817e87-111e-4b8a-a4a6-e286ade86cb0 (report 01M970P6JJTB9BX6GKXSPXM2X3),
// SHA-256 fa8fe5e66298dc90b6f1574a453a5717caa48b842fd806505847dec3b4a0687e.
func TestRetainedRun8c817e87QuarantinesAndIsFixedByDerivation(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(root, "fixtures", "news", "event_id_mismatch_run8c817e87.upstream.json"))
	if err != nil {
		t.Fatal(err)
	}
	assets, err := delivery.LoadAssetsRegistry(filepath.Join(root, "configs", "assets.yaml"))
	if err != nil {
		t.Fatal(err)
	}

	// 1. The retained payload reproduces the exact observed failure.
	before, err := delivery.BuildCanonicalReport(raw, assets, false)
	if err != nil {
		t.Fatal(err)
	}
	if before.Status != "quarantined_local" {
		t.Fatalf("retained payload did not quarantine: status=%q", before.Status)
	}
	if !strings.Contains(before.Reason, "event_id_mismatch") {
		t.Fatalf("quarantine reason = %q, want it to mention event_id_mismatch", before.Reason)
	}

	// 2. Deterministic derivation clears it, with validation unchanged.
	derived, results, mismatched, err := DeriveUpstreamEventIDs(raw)
	if err != nil {
		t.Fatal(err)
	}
	if mismatched != 1 || len(results) != 1 || results[0].Match {
		t.Fatalf("unexpected derivation outcome: mismatched=%d results=%+v", mismatched, results)
	}
	after, err := delivery.BuildCanonicalReport(derived, assets, false)
	if err != nil {
		t.Fatal(err)
	}
	if after.Status == "quarantined_local" {
		t.Fatalf("derived payload still quarantines: %s", after.Reason)
	}
	if after.ReportID != "01M970P6JJTB9BX6GKXSPXM2X3" {
		t.Fatalf("report_id changed: %q", after.ReportID)
	}
}
