package main

// CLI acceptance of the S04_ONLY scope through the COMPILED binary. Every case
// is local: no credential is present, no venue, database, provider or Discord
// is reached, and no tunnel is opened.

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"qtrs/internal/mvp"
)

// s04Manifest is the approved package manifest the receipt must quote. It is
// pinned here independently of the library so a changed pin fails this test.
const s04Manifest = "3afb35ed2491efbc377421ec9a053d67beecc0fe4bddf842c954baba841319be"

// s04ParentHelper is the attended parent helper the restricted scope verifies
// by absolute path, because a restricted receipt carries no tunnel JSON.
const s04ParentHelper = "/Users/usagi/OpenBot/Shared/Transfers/qtrs-demo-ext-plan-001-r6-final/serve-parent.zsh"

func s04Receipt(t *testing.T, dir, name string, fields map[string]any) string {
	t.Helper()
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, name)
	if err = os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestExtOpenReceiptScope: the local precheck at `open` reports the scope the
// attended receipt binds, refuses a scope this binary does not implement, and
// leaves the default behaviour of a package without a receipt untouched.
func TestExtOpenReceiptScope(t *testing.T) {
	if _, err := os.Stat(s04ParentHelper); err != nil {
		t.Skipf("the attended parent helper is not reachable: %v", err)
	}
	bin := buildCLI(t)
	dir := t.TempDir()
	env := []string{"QTRS_EXT_APPROVAL_ID=" + strings.Repeat("d", 64)}
	scopeOf := func(out string) string {
		var got struct {
			Stage string `json:"stage"`
			Scope string `json:"scope"`
		}
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatal(err, out)
		}
		if got.Stage != "setup" {
			t.Fatal("a new package must open at setup:", got.Stage)
		}
		return got.Scope
	}

	// 1. The default: no receipt in the environment, the original behaviour,
	//    and no scope claimed.
	book := filepath.Join(dir, "default")
	r := runEnv(t, bin, env, extCmd("open", book)...)
	if r.code != 0 {
		t.Fatalf("open without a receipt failed: %s%s", r.stdout, r.stderr)
	}
	if s := scopeOf(r.stdout); s != "" {
		t.Fatal("a package without a receipt must claim no scope:", s)
	}

	// 2. The one approved restricted receipt.
	restricted := s04Receipt(t, dir, "restricted", map[string]any{
		"Plan": s04Manifest, "Scope": mvp.ExtScopeS04Only, "ParentHelper": s04ParentHelper})
	book = filepath.Join(dir, "restricted-book")
	r = runEnv(t, bin, append(env, "QTRS_EXT_RECEIPT="+restricted), extCmd("open", book)...)
	if r.code != 0 {
		t.Fatalf("open with the restricted receipt failed: %s%s", r.stdout, r.stderr)
	}
	if s := scopeOf(r.stdout); s != mvp.ExtScopeS04Only {
		t.Fatal("the bound scope was not reported:", s)
	}

	// 3. The original full-scope receipt still opens and claims no scope.
	full := s04Receipt(t, dir, "full", map[string]any{"Plan": s04Manifest})
	book = filepath.Join(dir, "full-book")
	r = runEnv(t, bin, append(env, "QTRS_EXT_RECEIPT="+full), extCmd("open", book)...)
	if r.code != 0 {
		t.Fatalf("open with a full-scope receipt failed: %s%s", r.stdout, r.stderr)
	}
	if s := scopeOf(r.stdout); s != "" {
		t.Fatal("a full-scope receipt must claim no scope:", s)
	}

	// 4. Refusals. A receipt this binary cannot bind creates NO book, so the
	//    operator learns before the package exists, not at its first step.
	for name, fields := range map[string]map[string]any{
		"unknown scope": {"Plan": s04Manifest, "Scope": "S0-S4"},
		"wrong plan":    {"Plan": strings.Repeat("e", 64), "Scope": mvp.ExtScopeS04Only, "ParentHelper": s04ParentHelper},
		"restricted with origin": {"Plan": s04Manifest, "Scope": mvp.ExtScopeS04Only,
			"ParentHelper": s04ParentHelper, "Origin": "https://example.invalid"},
		"restricted with tunnel": {"Plan": s04Manifest, "Scope": mvp.ExtScopeS04Only,
			"ParentHelper": s04ParentHelper, "TunnelProof": strings.Repeat("f", 64)},
		"restricted without parent": {"Plan": s04Manifest, "Scope": mvp.ExtScopeS04Only},
		"full scope with parent":    {"Plan": s04Manifest, "ParentHelper": s04ParentHelper},
		"unknown field":             {"Plan": s04Manifest, "Scope": mvp.ExtScopeS04Only, "ParentHelper": s04ParentHelper, "Amendment": "S04"},
	} {
		path := s04Receipt(t, dir, strings.ReplaceAll(name, " ", "-"), fields)
		book = filepath.Join(dir, "refused-"+strings.ReplaceAll(name, " ", "-"))
		r = runEnv(t, bin, append(env, "QTRS_EXT_RECEIPT="+path), extCmd("open", book)...)
		if r.code == 0 {
			t.Fatalf("%s must refuse: %s", name, r.stdout)
		}
		if !strings.Contains(r.stderr+r.stdout, "refused") {
			t.Fatalf("%s: the refusal must say so: %s%s", name, r.stdout, r.stderr)
		}
		if _, err := os.Stat(book); !os.IsNotExist(err) {
			t.Fatalf("%s: a refused precheck created the package book", name)
		}
	}

	// 5. A missing receipt path is a refusal, not a silent full-scope run.
	book = filepath.Join(dir, "absent-book")
	r = runEnv(t, bin, append(env, "QTRS_EXT_RECEIPT="+filepath.Join(dir, "absent")), extCmd("open", book)...)
	if r.code == 0 {
		t.Fatalf("a missing receipt must refuse: %s", r.stdout)
	}
	if _, err := os.Stat(book); !os.IsNotExist(err) {
		t.Fatal("a missing receipt created the package book")
	}
}

// TestExtRestrictedStepsStillBind: the precheck grants nothing. A restricted
// package still binds the full receipt at every step, so a step whose receipt
// does not match this binary and window is refused exactly as before.
func TestExtRestrictedStepsStillBind(t *testing.T) {
	if _, err := os.Stat(s04ParentHelper); err != nil {
		t.Skipf("the attended parent helper is not reachable: %v", err)
	}
	bin := buildCLI(t)
	dir := t.TempDir()
	env := []string{"QTRS_EXT_APPROVAL_ID=" + strings.Repeat("d", 64)}
	receipt := s04Receipt(t, dir, "restricted", map[string]any{
		"Plan": s04Manifest, "Scope": mvp.ExtScopeS04Only, "ParentHelper": s04ParentHelper})
	book := filepath.Join(dir, "book")
	if r := runEnv(t, bin, append(env, "QTRS_EXT_RECEIPT="+receipt), extCmd("open", book)...); r.code != 0 {
		t.Fatalf("open: %s%s", r.stdout, r.stderr)
	}
	// The receipt digest is not this book's approval identity and the binary is
	// not pinned in it: every external step refuses.
	for _, step := range []string{"no-send", "serve", "install-0005", "discord-plan"} {
		args := extCmd(step, book, "-activate-ext")
		if step == "install-0005" {
			args = extCmd(step, book, "-activate-ext", "-sql", pinnedDraft)
		}
		r := runEnv(t, bin, append(env, "QTRS_EXT_RECEIPT="+receipt), args...)
		if r.code == 0 {
			t.Fatalf("%s must still bind the receipt in full: %s", step, r.stdout)
		}
	}
}
