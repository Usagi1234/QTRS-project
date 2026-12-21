package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// End-to-end tests of the COMPILED `ext` steps. None of them reaches a venue,
// a database, a provider or Discord: each asserts that the step refuses first,
// or that it is purely local.

const pinnedDraft = "../../migrations/drafts/0005_demo_mvp_draft.sql"

// runEnv executes the binary with extra environment entries and NO credential
// of any kind, so an ext step can never authenticate anywhere from a test.
func runEnv(t *testing.T, bin string, env []string, args ...string) runResult {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(append(os.Environ(),
		"BINANCE_DEMO_API_KEY=", "BINANCE_DEMO_SECRET_KEY=",
		"DATABASE_URL=", "TEST_DATABASE_URL=", "QTRS_EXT_APPROVAL_ID="), env...)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatalf("running %v failed: %v", args, err)
	}
	return runResult{stdout: stdout.String(), stderr: stderr.String(), code: code}
}

// extCmd builds one whole `ext <step>` invocation with the mandatory private
// book and approved window.
func extCmd(step, book string, extra ...string) []string {
	return append([]string{"ext", step, "-book", book, "-until", extWindow}, extra...)
}

// extWindow is ONE approved window for the whole test binary. It is pinned
// into the book at `open`, and a resume with a different window is refused —
// which is why every invocation here quotes the same instant.
var extWindow = time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339)

func TestExtStepsRefuseWithoutActivationAndApproval(t *testing.T) {
	bin := buildCLI(t)
	book := filepath.Join(t.TempDir(), "book")
	id := strings.Repeat("a", 64)

	// A step that can reach a network refuses without -activate-ext, and also
	// refuses with it while the approval identity is absent or malformed.
	for _, c := range []struct {
		name string
		args []string
		env  string
	}{
		{"no activation", extCmd("books", book), id},
		{"no approval id", extCmd("books", book, "-activate-ext"), ""},
		{"short approval id", extCmd("books", book, "-activate-ext"), "abc"},
		{"no window", []string{"ext", "books", "-book", book, "-activate-ext"}, id},
		{"no book", []string{"ext", "books", "-activate-ext", "-until", "2026-12-13T00:00:00Z"}, id},
		{"ddl needs confirmation", extCmd("install-0005", book, "-activate-ext", "-bindings", "b.json", "-sql", pinnedDraft), id},
	} {
		r := runEnv(t, bin, []string{"QTRS_EXT_APPROVAL_ID=" + c.env}, c.args...)
		if r.code == 0 {
			t.Fatalf("%s must refuse: %s", c.name, r.stdout)
		}
	}
	if _, err := os.Stat(book); !os.IsNotExist(err) {
		t.Fatal("a refused step must not create the package book")
	}
}

// The local steps work without any approval: the pinned DDL check and, after
// `open`, the stage report. `open` itself touches nothing but its directory.
func TestExtLocalStepsAreOffline(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	book := filepath.Join(dir, "book")
	env := []string{"QTRS_EXT_APPROVAL_ID=" + strings.Repeat("b", 64)}

	r := runEnv(t, bin, env, "ext", "ddl-check", "-sql", pinnedDraft)
	if r.code != 0 {
		t.Fatalf("ddl-check on the pinned draft failed: %s%s", r.stdout, r.stderr)
	}
	var got struct {
		Statements int  `json:"statements"`
		Pinned     bool `json:"pinned"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &got); err != nil {
		t.Fatal(err)
	}
	if got.Statements != 24 || !got.Pinned {
		t.Fatalf("the pinned draft must report exactly 24 statements: %+v", got)
	}

	// One changed byte is a different migration and is refused.
	raw, err := os.ReadFile(pinnedDraft)
	if err != nil {
		t.Fatal(err)
	}
	altered := filepath.Join(dir, "altered.sql")
	if err = os.WriteFile(altered, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if r = runEnv(t, bin, env, "ext", "ddl-check", "-sql", altered); r.code == 0 {
		t.Fatal("an unpinned draft must be refused")
	}

	if r = runEnv(t, bin, env, extCmd("open", book)...); r.code != 0 {
		t.Fatalf("open failed: %s%s", r.stdout, r.stderr)
	}
	if r = runEnv(t, bin, env, extCmd("open", book)...); r.code == 0 {
		t.Fatal("re-opening an existing book must refuse instead of resetting the counters")
	}
	r = runEnv(t, bin, env, extCmd("status", book)...)
	if r.code != 0 || !strings.Contains(r.stdout, `"stage": "setup"`) {
		t.Fatalf("status: %d %s%s", r.code, r.stdout, r.stderr)
	}
	// A different approval identity cannot continue this package's book.
	if r = runEnv(t, bin, []string{"QTRS_EXT_APPROVAL_ID=" + strings.Repeat("c", 64)},
		extCmd("status", book)...); r.code == 0 {
		t.Fatal("a book must refuse a different approval identity")
	}
	// The stage order is fixed: setup goes to the controlled LONG stage only.
	if r = runEnv(t, bin, env, extCmd("advance", book, "-phase", "ai")...); r.code == 0 {
		t.Fatal("skipping stages must refuse")
	}
	if r = runEnv(t, bin, env, extCmd("advance", book, "-phase", "long")...); r.code != 0 {
		t.Fatalf("advance to long: %s%s", r.stdout, r.stderr)
	}
}

// A rehearsal serve refuses a production policy, and the production serve
// refuses a rehearsal policy. Both refusals happen before any I/O.
func TestExtServeAndProductionServeAreExclusive(t *testing.T) {
	bin := buildCLI(t)
	dir := t.TempDir()
	book := filepath.Join(dir, "book")
	env := []string{"QTRS_EXT_APPROVAL_ID=" + strings.Repeat("d", 64)}
	if r := runEnv(t, bin, env, extCmd("open", book)...); r.code != 0 {
		t.Fatalf("open: %s%s", r.stdout, r.stderr)
	}

	r := runEnv(t, bin, env, extCmd("serve", book, "-activate-ext", "-config", examplePolicy, "-bindings", "b.json")...)
	if r.code == 0 || !strings.Contains(r.stderr, "config_version") {
		t.Fatalf("a rehearsal serve must refuse a production policy: %d %s", r.code, r.stderr)
	}

	raw, err := os.ReadFile(examplePolicy)
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	if !strings.Contains(body, "config_version:") {
		t.Fatal("the example policy has no config_version to replace")
	}
	lines := strings.Split(body, "\n")
	for i, l := range lines {
		if strings.HasPrefix(strings.TrimSpace(l), "config_version:") {
			lines[i] = `config_version: "qtrs-demo-ext-r2"`
		}
	}
	rehearsal := filepath.Join(dir, "rehearsal.yaml")
	if err = os.WriteFile(rehearsal, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	// `config` still validates it: the version is policy, not a syntax error.
	if r = runEnv(t, bin, env, "config", "-config", rehearsal); r.code != 0 {
		t.Fatalf("the rehearsal policy must still be a valid policy file: %s%s", r.stdout, r.stderr)
	}
	// The production serve refuses it at the switches, before any connection.
	if r = runEnv(t, bin, env, "serve", "-config", rehearsal, "-bindings", "b.json", "-activate-demo"); r.code == 0 {
		t.Fatal("the production serve must refuse the rehearsal policy")
	}
}
