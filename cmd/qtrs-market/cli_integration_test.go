package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Integration tests against the ACTUAL compiled binary and its real flags.
//
// Review finding BR-04: r2 was verified only through library methods, while
// the delivered CLI had no journal flag and did not wire the runner/guard/
// ledger lifecycle at all. These tests therefore build the binary and invoke
// its real entrypoint.
//
// They never touch Neon, the public venue, Demo or any real permit: plan mode
// performs no network and no database access, and the execute-mode cases are
// all refusals that happen BEFORE any dial.

// buildCLI compiles the real binary once per test run.
func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "qtrs-market-test")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("building the CLI failed: %v\n%s", err, out)
	}
	return bin
}

// repoRoot is the project root, so the example configuration can be found.
func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Dir(filepath.Dir(wd)) // cmd/qtrs-market -> repo root
}

type cliRun struct {
	stdout string
	stderr string
	code   int
}

func runCLI(t *testing.T, bin string, args ...string) cliRun {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Dir = repoRoot(t)
	var so, se bytes.Buffer
	cmd.Stdout = &so
	cmd.Stderr = &se

	// ADOPTED from the independent Reviewer safety overlay (SRT-09): when a
	// test asks for the REAL approved DSN, it is delivered through an
	// ANONYMOUS PIPE on the child's file descriptor 3 instead of being copied
	// into a temporary file. The secret never touches the filesystem, and it is
	// never placed in argv.
	for i, arg := range cmd.Args {
		if arg != cliDSNPipeSentinel {
			continue
		}
		rd, wr, e := os.Pipe()
		if e != nil {
			t.Fatal("pipe creation failed")
		}
		defer rd.Close()
		if _, e = wr.Write([]byte(os.Getenv("TEST_DATABASE_URL"))); e != nil {
			_ = wr.Close()
			t.Fatal("memory-only DSN pipe failed")
		}
		_ = wr.Close()
		cmd.ExtraFiles = []*os.File{rd}
		cmd.Args[i] = "/dev/fd/3"
	}

	err := cmd.Run()
	code := 0
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running the CLI failed: %v", err)
	}
	return cliRun{stdout: so.String(), stderr: se.String(), code: code}
}

const exampleConfig = "configs/market_backfill_1day.example.yaml"

func TestCLIAcceptsJournalDirFlagAndPlansOffline(t *testing.T) {
	bin := buildCLI(t)
	// The documented flag must exist: r2's binary rejected it outright.
	got := runCLI(t, bin, "bounded-backfill",
		"-config", exampleConfig,
		"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-02T00:00:00Z",
		"-run-id", "cli-plan-test", "-mode", "plan",
		"-journal-dir", t.TempDir())
	if got.code != 0 {
		t.Fatalf("plan mode failed: code=%d stderr=%q", got.code, got.stderr)
	}
	if strings.Contains(got.stderr, "flag provided but not defined") {
		t.Fatalf("the CLI still rejects -journal-dir: %q", got.stderr)
	}
	var rep struct {
		Outcome       string `json:"outcome"`
		PermitPresent bool   `json:"permit_present"`
		ConfigSHA     string `json:"config_sha256"`
		JournalDir    string `json:"journal_dir"`
		Estimate      struct {
			LogicalRows int `json:"logical_data_rows_upper_bound"`
			Identities  int `json:"series_identity_rows"`
			Watermarks  int `json:"watermark_rows_upper_bound"`
			Requests    int `json:"nominal_first_pass_logical_requests"`
			ModelWeight int `json:"model_reserved_weight_unverified_table"`
		} `json:"row_estimate"`
	}
	if err := json.Unmarshal([]byte(got.stdout), &rep); err != nil {
		t.Fatalf("plan output is not the expected JSON: %v", err)
	}
	if rep.Outcome != "PLAN_ONLY" || rep.PermitPresent {
		t.Fatalf("plan report = %+v", rep)
	}
	if len(rep.ConfigSHA) != 64 {
		t.Fatalf("configuration hash missing from the plan: %q", rep.ConfigSHA)
	}
	if rep.Estimate.LogicalRows != 4410 || rep.Estimate.Identities != 10 ||
		rep.Estimate.Watermarks != 12 || rep.Estimate.Requests != 6 || rep.Estimate.ModelWeight != 42 {
		t.Fatalf("plan arithmetic = %+v, want 4410/10/12/6/42", rep.Estimate)
	}
	if rep.JournalDir == "" {
		t.Fatal("the journal directory is not reported")
	}
}

// TestCLIBoundedExecuteAndReplayAreRetiredFailClosed replaces the old
// execute-path refusal test.
//
// NOT_APPLICABLE (Owner decision, SIMPLE-REST/r1): the bounded permit, journal,
// cross-run ledger and replay-authorization requirements were CANCELLED, so the
// old REFUSED_NO_TARGET and REFUSED_NO_JOURNAL outcomes no longer describe any
// supported contract. The old source and its review findings are NOT fixed:
// they are frozen, byte for byte, in the Developer archive recorded in the r1
// report, and the findings remain open and historical.
//
// What this test still asserts — and what the Owner did not cancel — is that
// the retired entrypoint fails CLOSED: it refuses before any configuration
// read, any secret read, any network call and any database connection, and
// there is no force or legacy flag that re-enables it.
func TestCLIBoundedExecuteAndReplayAreRetiredFailClosed(t *testing.T) {
	bin := buildCLI(t)

	// A real-looking but unreachable synthetic DSN, and a readable journal
	// directory: if the retirement were not fail-closed, the run would get as
	// far as reading them.
	dir := t.TempDir()
	dsnFile := filepath.Join(dir, "dsn")
	if err := os.WriteFile(dsnFile,
		[]byte("postgres://u:p@ep-synthetic.aws.neon.tech:5432/db?sslmode=verify-full\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A configuration path that does NOT exist: reaching the loader at all
	// would produce a different, configuration-specific error.
	missingConfig := filepath.Join(dir, "definitely-absent.yaml")

	for _, mode := range []string{"execute", "replay"} {
		got := runCLI(t, bin, "bounded-backfill",
			"-config", missingConfig,
			"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-02T00:00:00Z",
			"-run-id", "cli-retired-"+mode, "-mode", mode,
			"-dsn-file", dsnFile, "-journal-dir", dir)
		if got.code == 0 {
			t.Fatalf("%s must be refused", mode)
		}
		if !strings.Contains(got.stderr, "RETIRED by Owner decision") {
			t.Fatalf("%s was not refused as retired: %q", mode, got.stderr)
		}
		if !strings.Contains(got.stderr, "simple-backfill") {
			t.Fatalf("%s refusal does not name the replacement: %q", mode, got.stderr)
		}
		// Fail-closed ordering: the absent configuration was never read, so no
		// configuration error appears; nothing was dialed; nothing was echoed.
		for _, forbidden := range []string{
			"definitely-absent", "unreadable", "REFUSED_NO_TARGET", "REFUSED_NO_JOURNAL",
			"ep-synthetic", "postgres://", "u:p@", "sslmode",
		} {
			if strings.Contains(got.stdout+got.stderr, forbidden) {
				t.Fatalf("%s: output contains %q, so the refusal was not before that step: %q",
					mode, forbidden, got.stdout+got.stderr)
			}
		}
		// No report is emitted at all, so no journal or usage file is created.
		if got.stdout != "" {
			t.Fatalf("%s emitted a report before refusing: %q", mode, got.stdout)
		}
	}

	// There is no escape hatch.
	for _, flag := range []string{"-force", "-force-legacy", "-legacy", "-allow-retired"} {
		got := runCLI(t, bin, "bounded-backfill", "-mode", "execute", flag)
		if got.code == 0 {
			t.Fatalf("%s must not re-enable the retired path", flag)
		}
	}
}

func TestCLIDoesNotEchoRawParseErrors(t *testing.T) {
	bin := buildCLI(t)

	// An unknown flag must not be reflected back, and neither must a
	// malformed timestamp: r2's binary echoed its canary verbatim.
	const canary = "CANARY-2026-99-99T99:99:99Z"
	unknown := runCLI(t, bin, "bounded-backfill", "-not-a-flag="+canary)
	if unknown.code == 0 {
		t.Fatal("an unknown flag must fail")
	}
	if strings.Contains(unknown.stdout+unknown.stderr, canary) {
		t.Fatalf("the CLI echoed the canary from a parse error: %q", unknown.stderr)
	}
	if !strings.Contains(unknown.stderr, "unknown flag") {
		t.Fatalf("expected a vetted class, got %q", unknown.stderr)
	}

	badWindow := runCLI(t, bin, "bounded-backfill",
		"-config", exampleConfig,
		"-from", canary, "-to", "2026-12-02T00:00:00Z",
		"-run-id", "cli-bad-window", "-mode", "plan",
		"-journal-dir", t.TempDir())
	if badWindow.code == 0 {
		t.Fatal("a malformed window must fail")
	}
	if strings.Contains(badWindow.stdout+badWindow.stderr, canary) {
		t.Fatalf("the CLI echoed the malformed value: %q", badWindow.stderr)
	}
	if !strings.Contains(badWindow.stderr, "error:") {
		t.Fatalf("expected a vetted error line, got %q", badWindow.stderr)
	}
}

func TestCLIPlanRefusesAWindowThatIsNotOneCompleteDay(t *testing.T) {
	bin := buildCLI(t)
	// Longer than the approved maximum.
	tooLong := runCLI(t, bin, "bounded-backfill",
		"-config", exampleConfig,
		"-from", "2026-12-01T00:00:00Z", "-to", "2026-12-03T00:00:00Z",
		"-run-id", "cli-too-long", "-mode", "plan",
		"-journal-dir", t.TempDir())
	if tooLong.code == 0 {
		t.Fatal("a two-day window must be refused")
	}
	// Not yet elapsed.
	future := runCLI(t, bin, "bounded-backfill",
		"-config", exampleConfig,
		"-from", "2099-01-01T00:00:00Z", "-to", "2099-01-02T00:00:00Z",
		"-run-id", "cli-future", "-mode", "plan",
		"-journal-dir", t.TempDir())
	if future.code == 0 {
		t.Fatal("a window that has not elapsed must be refused")
	}
}

func TestCLIVersionAndUsageStayInformative(t *testing.T) {
	bin := buildCLI(t)
	v := runCLI(t, bin, "version")
	if v.code != 0 || !strings.Contains(v.stdout, "qtrs-market") {
		t.Fatalf("version = %+v", v)
	}
	help := runCLI(t, bin, "help")
	if !strings.Contains(help.stdout, "bounded-backfill") || !strings.Contains(help.stdout, "-journal-dir") {
		t.Fatalf("usage does not document the bounded lifecycle: %q", help.stdout)
	}
}
