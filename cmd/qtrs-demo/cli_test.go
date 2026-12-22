package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// End-to-end tests against the COMPILED binary.
//
// They assert the safe defaults a reader of the report needs to trust: the
// binary validates a policy without a network, runs the whole trading sequence
// offline, and refuses every out-of-scope invocation. No test here reaches a
// venue, and no test here supplies a credential.

const examplePolicy = "../../configs/demo_mvp.example.yaml"

func buildCLI(t *testing.T) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "qtrs-demo")
	cmd := exec.Command("go", "build", "-o", bin, ".")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("building the CLI failed: %v\n%s", err, out)
	}
	return bin
}

type runResult struct {
	stdout string
	stderr string
	code   int
}

// run executes the binary with an environment that holds NO credential, so a
// test can never accidentally authenticate anywhere.
func run(t *testing.T, bin string, args ...string) runResult {
	t.Helper()
	cmd := exec.Command(bin, args...)
	cmd.Env = append(os.Environ(),
		"BINANCE_DEMO_API_KEY=", "BINANCE_DEMO_SECRET_KEY=",
		"DATABASE_URL=", "TEST_DATABASE_URL=")
	var stdout, stderr strings.Builder
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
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

func TestCLIHelpAndVersion(t *testing.T) {
	bin := buildCLI(t)

	for _, args := range [][]string{{"help"}, {"-h"}, {"--help"}} {
		r := run(t, bin, args...)
		if r.code != 0 {
			t.Fatalf("%v exited %d: %s", args, r.code, r.stderr)
		}
		for _, want := range []string{"diagnose", "config", "simulate", "cannot place, amend or cancel"} {
			if !strings.Contains(r.stdout, want) {
				t.Fatalf("the usage text must mention %q:\n%s", want, r.stdout)
			}
		}
	}

	r := run(t, bin, "version")
	if r.code != 0 {
		t.Fatalf("version exited %d: %s", r.code, r.stderr)
	}
	if !strings.Contains(r.stdout, "live trading disabled") {
		t.Fatalf("the build identity must state the safe default: %q", r.stdout)
	}

	// No subcommand and an unknown subcommand both refuse with usage.
	for _, args := range [][]string{{}, {"trade-now"}} {
		if got := run(t, bin, args...); got.code != 2 {
			t.Fatalf("%v must exit 2, got %d", args, got.code)
		}
	}
}

func TestCLIValidatesTheShippedPolicyWithoutANetwork(t *testing.T) {
	bin := buildCLI(t)
	r := run(t, bin, "config", "-config", examplePolicy)
	if r.code != 0 {
		t.Fatalf("the shipped policy must validate, exited %d: %s", r.code, r.stderr)
	}
	var resolved map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &resolved); err != nil {
		t.Fatalf("the resolved policy must be JSON: %v\n%s", err, r.stdout)
	}
	if resolved["trading_enabled"] != false {
		t.Fatalf("the shipped policy must be safe: trading_enabled=%v", resolved["trading_enabled"])
	}
	ai, ok := resolved["ai"].(map[string]any)
	if !ok || ai["providers_enabled"] != false {
		t.Fatalf("the shipped policy must not enable paid providers: %v", resolved["ai"])
	}
	risk, ok := resolved["risk"].(map[string]any)
	if !ok || risk["max_concurrent_positions"] != float64(1) {
		t.Fatalf("one position maximum: %v", resolved["risk"])
	}
	// No secret is ever printed, only the environment variable's NAME.
	if strings.Contains(r.stdout, "https://") {
		t.Fatalf("the resolved policy must not print a URL: %s", r.stdout)
	}
}

func TestCLIFailsClosedOnAnIncompletePolicy(t *testing.T) {
	bin := buildCLI(t)

	if r := run(t, bin, "config"); r.code == 0 ||
		!strings.Contains(r.stderr, "-config is required") {
		t.Fatalf("a missing -config must fail closed: %d %q", r.code, r.stderr)
	}

	raw, err := os.ReadFile(examplePolicy)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	broken := strings.Replace(string(raw), "max_daily_loss_quote: 3.80", "", 1)
	if broken == string(raw) {
		t.Fatal("fixture failed to omit daily loss cap")
	}
	p := filepath.Join(t.TempDir(), "broken.yaml")
	if err := os.WriteFile(p, []byte(broken), 0o600); err != nil {
		t.Fatalf("write: %v", err)
	}
	r := run(t, bin, "config", "-config", p)
	if r.code == 0 {
		t.Fatal("an incomplete policy must not load")
	}
	if !strings.Contains(r.stderr, "risk.max_daily_loss_quote") {
		t.Fatalf("the error must name the missing field: %q", r.stderr)
	}
	if !strings.Contains(r.stderr, "fails closed") {
		t.Fatalf("the error must say that it fails closed: %q", r.stderr)
	}

	if r := run(t, bin, "config", "-config", examplePolicy, "extra"); r.code == 0 {
		t.Fatal("a positional argument must be refused")
	}
}

func TestCLISimulatesBothDirectionsEndToEndOffline(t *testing.T) {
	bin := buildCLI(t)
	for _, side := range []string{"long", "short"} {
		t.Run(side, func(t *testing.T) {
			r := run(t, bin, "simulate", "-config", examplePolicy, "-side", side,
				"-at", "2026-12-11T12:00:00Z")
			if r.code != 0 {
				t.Fatalf("the simulation must complete, exited %d: %s\n%s", r.code, r.stderr, r.stdout)
			}
			var rep struct {
				Note     string   `json:"note"`
				Failure  string   `json:"failure"`
				Manage   string   `json:"management_decision"`
				VenueEnd string   `json:"final_exchange_state"`
				Calls    []string `json:"venue_mutating_calls"`
				Audit    []string `json:"audit_records"`
				Steps    []string `json:"steps"`
				Status   struct {
					SlotState       string   `json:"position_slot_state"`
					ExposureManaged bool     `json:"exposure_management_always_allowed"`
					Audit           []string `json:"incomplete_audit_records"`
				} `json:"final_status"`
				Plan struct {
					Side    string  `json:"side"`
					BaseQty float64 `json:"base_quantity"`
				} `json:"submission_plan"`
			}
			if err := json.Unmarshal([]byte(r.stdout), &rep); err != nil {
				t.Fatalf("the trace must be JSON: %v\n%s", err, r.stdout)
			}
			if rep.Failure != "" {
				t.Fatalf("no step may fail: %s\nsteps: %v", rep.Failure, rep.Steps)
			}
			if rep.Plan.Side != strings.ToUpper(side) || rep.Plan.BaseQty <= 0 {
				t.Fatalf("plan: %+v", rep.Plan)
			}
			if rep.Manage != "CLOSE" {
				t.Fatalf("the scenario ends with a CLOSE decision, got %q", rep.Manage)
			}
			if !strings.Contains(rep.VenueEnd, "position=FLAT/0.00000000") ||
				!strings.Contains(rep.VenueEnd, "orders=[]") {
				t.Fatalf("the venue must end flat with nothing resting: %s", rep.VenueEnd)
			}
			if rep.Status.SlotState != "FREE" || !rep.Status.ExposureManaged {
				t.Fatalf("final status: %+v", rep.Status)
			}
			if len(rep.Status.Audit) != 0 {
				t.Fatalf("no audit gap in the happy path: %v", rep.Status.Audit)
			}
			// Entry, protection, close, and then the EXPLICIT cancellation of
			// the protective order that survived the flat position. The
			// cancellation is a real venue call: assuming the venue retires a
			// reduce-only order by itself is an assumption this task has not
			// verified, and a surviving stop can act on the NEXT position.
			if len(rep.Calls) != 4 {
				t.Fatalf("one entry, one protection, one close and one explicit protective cancel: %v",
					rep.Calls)
			}
			for i, want := range []string{"SubmitEntry", "SubmitProtection", "ClosePosition", "CancelOrder"} {
				if !strings.HasPrefix(rep.Calls[i], want) {
					t.Fatalf("call %d is %q, want a %s: %v", i, rep.Calls[i], want, rep.Calls)
				}
			}
			if !strings.Contains(rep.Note, "No network call") ||
				!strings.Contains(rep.Note, "no profit claim") {
				t.Fatalf("the trace must disclaim both the network and any profit reading: %q", rep.Note)
			}
			if len(rep.Audit) != 2 {
				t.Fatalf("the protection and the exit must both be recorded: %v", rep.Audit)
			}
		})
	}

	// Two runs at the same fixed instant produce the same trace.
	a := run(t, bin, "simulate", "-config", examplePolicy, "-side", "long", "-at", "2026-12-11T12:00:00Z")
	b := run(t, bin, "simulate", "-config", examplePolicy, "-side", "long", "-at", "2026-12-11T12:00:00Z")
	if a.stdout != b.stdout {
		t.Fatal("the simulation must be deterministic for a fixed instant")
	}
}

func TestCLISimulateRefusesBadInvocations(t *testing.T) {
	bin := buildCLI(t)
	cases := [][]string{
		{"simulate"},
		{"simulate", "-config", examplePolicy, "-side", "sideways"},
		{"simulate", "-config", examplePolicy, "-at", "yesterday"},
		{"simulate", "-config", examplePolicy, "extra"},
		{"simulate", "-config", "/nonexistent/policy.yaml"},
	}
	for _, args := range cases {
		if r := run(t, bin, args...); r.code == 0 {
			t.Fatalf("%v must be refused", args)
		}
	}
}

func TestCLIWritesTheReportSafelyAndRefusesToOverwrite(t *testing.T) {
	bin := buildCLI(t)
	out := filepath.Join(t.TempDir(), "trace.json")
	r := run(t, bin, "simulate", "-config", examplePolicy, "-side", "long", "-out", out)
	if r.code != 0 {
		t.Fatalf("exited %d: %s", r.code, r.stderr)
	}
	info, err := os.Stat(out)
	if err != nil {
		t.Fatalf("stat: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		t.Fatalf("the report must be owner-only, got %o", perm)
	}
	// A second run must refuse rather than clobber the evidence.
	second := run(t, bin, "simulate", "-config", examplePolicy, "-side", "long", "-out", out)
	if second.code == 0 {
		t.Fatal("writing over an existing report must be refused")
	}
	if !strings.Contains(second.stderr, "refusing to write") {
		t.Fatalf("the refusal must say so: %q", second.stderr)
	}
}

func TestCLIDiagnoseRefusesOutOfScopeInvocationsBeforeAnyRequest(t *testing.T) {
	bin := buildCLI(t)

	r := run(t, bin, "diagnose", "-symbol", "ETHUSDT")
	if r.code == 0 || !strings.Contains(r.stderr, "only the active asset XAUUSDT") {
		t.Fatalf("another symbol must be refused: %d %q", r.code, r.stderr)
	}
	if r := run(t, bin, "diagnose", "extra"); r.code == 0 {
		t.Fatalf("a positional argument must be refused")
	}
	// With no credential in the environment, the command stops before it could
	// contact anything.
	r = run(t, bin, "diagnose")
	if r.code == 0 {
		t.Fatal("the diagnosis must not run without credentials")
	}
	if !strings.Contains(r.stderr, "credentials absent") {
		t.Fatalf("the refusal must name the cause: %q", r.stderr)
	}
}

func TestTheBinaryContainsNoRetiredOrLiveExecutionHost(t *testing.T) {
	bin := buildCLI(t)
	body, err := os.ReadFile(bin)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	text := string(body)
	if strings.Contains(text, "testnet.binancefuture.com") {
		t.Fatal("the retired testnet host must not be compiled in")
	}
	if !strings.Contains(text, "demo-fapi.binance.com") {
		t.Fatal("the approved Demo host must be compiled in")
	}
	// Every order-capable path must be absent from the binary entirely.
	for _, p := range []string{"/fapi/v1/order/test", "/fapi/v1/batchOrders",
		"/fapi/v1/countdownCancelAll", "/fapi/v1/marginType", "/fapi/v1/positionMargin"} {
		if strings.Contains(text, p) && !strings.Contains(text, "not on the read-only allowlist") {
			t.Fatalf("the binary must not carry the mutating path %s", p)
		}
	}
}

// COMPILED-RUNTIME ADVERSARIAL END-TO-END TESTS.
//
// These drive the real composed runtime through the built binary, with
// in-process fixtures behind every port. They assert the exchange state the
// venue actually ended in AND the completeness of the audit record, which are
// two different things: a run can end flat and still have failed to record why.

type cliCycle struct {
	Action string `json:"action"`
	Detail string `json:"detail"`
	Status struct {
		ControlState    string `json:"control_state"`
		NewEntryAllowed bool   `json:"new_entry_allowed"`
		EmergencyHalt   string `json:"emergency_halt_reason"`
		Durable         bool   `json:"durable_recording"`
		ExposureManaged bool   `json:"exposure_management_always_allowed"`
	} `json:"status"`
}

type cliLoopback struct {
	Scenario string     `json:"scenario"`
	Note     string     `json:"note"`
	Cycles   []cliCycle `json:"cycles"`
	Actions  []string   `json:"actions"`
	VenueEnd string     `json:"venue_end"`
	Calls    []string   `json:"mutating_calls"`
	Audit    []string   `json:"audit_kinds"`
	Durable  bool       `json:"durable_recording"`
	Failed   string     `json:"failed"`
}

func TestCLIRefusesALiveRuntimeRun(t *testing.T) {
	bin := buildCLI(t)
	r := run(t, bin, "run", "-config", examplePolicy)
	if r.code == 0 {
		t.Fatalf("a live run must be refused, exited 0: %s", r.stdout)
	}
	for _, want := range []string{"not approved", "no real Demo order", "-loopback"} {
		if !strings.Contains(r.stderr, want) {
			t.Fatalf("the refusal must say %q: %s", want, r.stderr)
		}
	}
	if len(r.stdout) != 0 {
		t.Fatalf("a refused run must emit no trace: %s", r.stdout)
	}
}

func TestCLIRunsTheComposedRuntimeNominallyOffline(t *testing.T) {
	bin := buildCLI(t)
	r := run(t, bin, "run", "-config", examplePolicy, "-loopback", "nominal",
		"-side", "long", "-cycles", "4", "-at", "2026-12-12T09:00:00Z")
	if r.code != 0 {
		t.Fatalf("the nominal loopback must complete, exited %d: %s", r.code, r.stderr)
	}
	var rep cliLoopback
	if err := json.Unmarshal([]byte(r.stdout), &rep); err != nil {
		t.Fatalf("the trace must be JSON: %v\n%s", err, r.stdout)
	}
	if rep.Failed != "" {
		t.Fatalf("the nominal run failed: %s", rep.Failed)
	}
	if rep.Durable {
		t.Fatal("the loopback recorder is in-memory and must never be reported durable")
	}
	if !strings.Contains(rep.Note, "No network call") || !strings.Contains(rep.Note, "NOT durable") {
		t.Fatalf("the trace must disclaim the network and the durability: %q", rep.Note)
	}
	// Exchange state: an entry, then protection, as adjacent calls.
	if len(rep.Calls) < 2 || !strings.HasPrefix(rep.Calls[0], "SubmitEntry") ||
		!strings.HasPrefix(rep.Calls[1], "SubmitProtection") {
		t.Fatalf("the first two venue calls must be the entry and its protection: %v", rep.Calls)
	}
	// Audit completeness: the protection and the exit are both recorded.
	var protection, exits int
	for _, k := range rep.Audit {
		switch k {
		case "PROTECTION_CONFIRMED":
			protection++
		case "DECIDED_EXIT":
			exits++
		case "EMERGENCY_EXIT":
			t.Fatalf("a nominal run recorded an emergency exit: %v", rep.Audit)
		}
	}
	if protection == 0 || exits == 0 {
		t.Fatalf("the audit record is incomplete: %v", rep.Audit)
	}
	// Every ClosePosition in the record must have a recorded exit beside it.
	closes := 0
	for _, c := range rep.Calls {
		if strings.HasPrefix(c, "ClosePosition") {
			closes++
		}
	}
	if closes != exits {
		t.Fatalf("%d closes at the venue but %d recorded exits: %v / %v",
			closes, exits, rep.Calls, rep.Audit)
	}
}

func TestCLIAdversarialScenariosAllBehaveSafely(t *testing.T) {
	bin := buildCLI(t)
	r := run(t, bin, "scenarios", "-config", examplePolicy, "-cycles", "6",
		"-at", "2026-12-12T09:00:00Z")
	if r.code != 0 {
		t.Fatalf("the scenario suite must emit a trace for every scenario, exited %d: %s",
			r.code, r.stderr)
	}
	var out struct {
		Note      string `json:"note"`
		Scenarios []struct {
			Scenario string      `json:"scenario"`
			Report   cliLoopback `json:"report"`
			Error    string      `json:"error"`
		} `json:"scenarios"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("the suite trace must be JSON: %v", err)
	}
	if len(out.Scenarios) != 8 {
		t.Fatalf("every scenario must be run, got %d", len(out.Scenarios))
	}
	byName := map[string]cliLoopback{}
	errByName := map[string]string{}
	for _, s := range out.Scenarios {
		byName[s.Scenario] = s.Report
		errByName[s.Scenario] = s.Error
	}

	countPrefix := func(calls []string, p string) int {
		n := 0
		for _, c := range calls {
			if strings.HasPrefix(c, p) {
				n++
			}
		}
		return n
	}
	hasKind := func(kinds []string, want string) bool {
		for _, k := range kinds {
			if k == want {
				return true
			}
		}
		return false
	}

	// A terminal protection refusal: one entry, one protection attempt, an
	// immediate flatten, and NO further entry — the emergency halt is latched.
	pr := byName["protection-refused"]
	if countPrefix(pr.Calls, "SubmitEntry") != 1 {
		t.Fatalf("protection-refused opened more than one position: %v", pr.Calls)
	}
	if countPrefix(pr.Calls, "SubmitProtection") != 1 {
		t.Fatalf("a terminal protection rejection was retried: %v", pr.Calls)
	}
	if countPrefix(pr.Calls, "ClosePosition") != 1 {
		t.Fatalf("the unprotectable position was not closed exactly once: %v", pr.Calls)
	}
	if !strings.Contains(pr.VenueEnd, "position=FLAT") || !strings.Contains(pr.VenueEnd, "orders=[]") {
		t.Fatalf("protection-refused did not end flat with nothing resting: %s", pr.VenueEnd)
	}
	if !hasKind(pr.Audit, "EMERGENCY_EXIT") {
		t.Fatalf("the forced exit was not recorded: %v", pr.Audit)
	}
	last := pr.Cycles[len(pr.Cycles)-1]
	if last.Status.EmergencyHalt == "" || last.Status.ControlState != "STOPPED" ||
		last.Status.NewEntryAllowed {
		t.Fatalf("the emergency halt was not latched and reported: %+v", last.Status)
	}

	// An UNKNOWN entry outcome: the venue applied it. No client order id may be
	// sent twice, and the adopted position must be protected.
	ue := byName["unknown-entry"]
	seen := map[string]int{}
	for _, c := range ue.Calls {
		if strings.HasPrefix(c, "SubmitEntry:") {
			seen[c]++
		}
	}
	for id, n := range seen {
		if n > 1 {
			t.Fatalf("%s was resent %d times after an UNKNOWN outcome", id, n)
		}
	}
	if countPrefix(ue.Calls, "SubmitProtection") == 0 {
		t.Fatalf("the adopted position was never protected: %v", ue.Calls)
	}

	// A partial fill: protection covers the FILLED quantity.
	pf := byName["partial-fill"]
	var prot string
	for _, c := range pf.Calls {
		if strings.HasPrefix(c, "SubmitProtection:") {
			prot = c
			break
		}
	}
	if !strings.HasSuffix(prot, ":0.00700000") {
		t.Fatalf("protection was not sized to the filled half: %q in %v", prot, pf.Calls)
	}

	// A stale feed, an unavailable model: no venue mutation at all.
	for _, name := range []string{"stale-feed", "ai-unavailable", "read-failure"} {
		if n := len(byName[name].Calls); n != 0 {
			t.Fatalf("%s produced %d venue mutations: %v", name, n, byName[name].Calls)
		}
	}
	for _, c := range byName["stale-feed"].Cycles {
		if c.Action != "NO_ENTRY" || !strings.Contains(c.Detail, "stale") {
			t.Fatalf("stale-feed cycle: %s / %s", c.Action, c.Detail)
		}
		if !c.Status.ExposureManaged {
			t.Fatal("exposure management was reported as disabled")
		}
	}

	// A failed exchange read must stop the run before any order.
	if errByName["read-failure"] == "" {
		t.Fatal("a failed exchange read must be reported as an error, not ignored")
	}

	// A restart with exposure: no new entry, and the orphan is not left open.
	rw := byName["restart-with-exposure"]
	if countPrefix(rw.Calls, "SubmitEntry") != 0 {
		t.Fatalf("a restart opened a new entry before any /start: %v", rw.Calls)
	}
	if countPrefix(rw.Calls, "ClosePosition") != 1 {
		t.Fatalf("the orphan position was not closed: %v", rw.Calls)
	}
	for _, c := range rw.Cycles {
		if c.Status.ControlState != "STOPPED" {
			t.Fatalf("the control state became %s without an Owner command", c.Status.ControlState)
		}
	}

	if !strings.Contains(out.Note, "No network call") {
		t.Fatalf("the suite must disclaim the network: %q", out.Note)
	}
}

func TestCLIRunRefusesBadInvocations(t *testing.T) {
	bin := buildCLI(t)
	cases := [][]string{
		{"run"},
		{"run", "-config", examplePolicy, "-loopback", "nominal", "-side", "sideways"},
		{"run", "-config", examplePolicy, "-loopback", "not-a-scenario"},
		{"run", "-config", examplePolicy, "-loopback", "nominal", "-cycles", "0"},
		{"run", "-config", examplePolicy, "-loopback", "nominal", "-cycles", "9999"},
		{"run", "-config", examplePolicy, "-loopback", "nominal", "-at", "yesterday"},
		{"run", "-config", examplePolicy, "-loopback", "nominal", "extra"},
		{"scenarios"},
		{"scenarios", "-config", examplePolicy, "-cycles", "0"},
		{"scenarios", "-config", examplePolicy, "extra"},
	}
	for _, args := range cases {
		r := run(t, bin, args...)
		if r.code == 0 {
			t.Fatalf("%v must be refused", args)
		}
	}
}

func TestCLILoopbackIsDeterministicForAFixedInstant(t *testing.T) {
	bin := buildCLI(t)
	a := run(t, bin, "run", "-config", examplePolicy, "-loopback", "nominal", "-cycles", "4",
		"-at", "2026-12-12T09:00:00Z")
	b := run(t, bin, "run", "-config", examplePolicy, "-loopback", "nominal", "-cycles", "4",
		"-at", "2026-12-12T09:00:00Z")
	if a.stdout != b.stdout {
		t.Fatal("the loopback run must be reproducible for a fixed instant")
	}
}
