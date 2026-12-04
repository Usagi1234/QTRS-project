package delivery_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Proposed black-box checks against the rebuilt qtrs binary (run only after approved build).
// Prep does not execute these.

func TestFixtureExpectShaRefuseMismatch_Proposed(t *testing.T) {
	bin := os.Getenv("QTRS_TEST_BIN")
	if bin == "" {
		t.Skip("QTRS_TEST_BIN not set")
	}
	dir := t.TempDir()
	up := filepath.Join(dir, "up.json")
	if err := os.WriteFile(up, []byte(`{"schema_version":"openbot_intel_report.v1","status":"NO_NEW_DATA","items":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bin, "deliver", "--upstream", up, "--report-id", "01TESTREPORT000000000000001", "--spool-dir", dir, "--dry-stage", "--expect-sha256", strings.Repeat("0", 64))
	out, err := cmd.CombinedOutput()
	if err == nil {
		t.Fatalf("expected mismatch refusal, got ok: %s", out)
	}
	if !strings.Contains(string(out), "expect-sha256 mismatch") {
		t.Fatalf("unexpected output: %s", out)
	}
}

func TestDeliverDryStageStdoutLineParse_Proposed(t *testing.T) {
	t.Skip("requires env+assets registry; assert stdout matches staged report_id= sha256= state= status=")
}
