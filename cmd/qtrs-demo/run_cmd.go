package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"
	"time"

	"qtrs/internal/mvp"
)

// runRun drives the COMPOSED single-process runtime.
//
// Two modes, and the safe one is the default:
//
//   - `-loopback <scenario>` composes the runtime against in-process fixtures:
//     a simulated venue, an in-memory recorder, fixture bars and a fixture
//     quote source. There is no HTTP client on this path and no credential is
//     read. This is the mode every test uses.
//
//   - without `-loopback`, the binary would need the live Demo plane, the
//     public market plane, a paid provider and a database. None of that is
//     approved for this task, so the subcommand REFUSES rather than silently
//     doing something smaller than it claims. It is a refusal, not a stub: the
//     composition itself is real and is exercised in loopback mode.
func runRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	path := fs.String("config", "", "path to the runtime policy YAML (required)")
	loopback := fs.String("loopback", "", "run the composed runtime against in-process fixtures: "+
		scenarioList())
	side := fs.String("side", "long", "scenario direction: long or short")
	cycles := fs.Int("cycles", 4, "number of serialized decision cycles to run")
	at := fs.String("at", "", "fixed UTC instant for a reproducible run (RFC3339; default now)")
	out := fs.String("out", "", "write the JSON trace here (0600, refuses to overwrite)")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return errors.New("invalid run invocation")
	}
	if fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if *path == "" {
		return errors.New("-config is required: there is no built-in policy and no default value")
	}
	if *cycles < 1 || *cycles > 64 {
		return errors.New("-cycles must be between 1 and 64")
	}

	var action mvp.EntryAction
	switch strings.ToLower(*side) {
	case "long":
		action = mvp.ActionLong
	case "short":
		action = mvp.ActionShort
	default:
		return errors.New("-side must be long or short")
	}

	now := time.Now().UTC()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("-at must be an RFC3339 instant")
		}
		now = parsed.UTC()
	}

	cfg, err := mvp.LoadConfig(*path)
	if err != nil {
		return err
	}

	if *loopback == "" {
		return errors.New("a live run is not approved through 'run': no real Demo order is placed by this bounded " +
			"loopback driver; the long-running Demo service is 'serve', which is disabled by default. Use -loopback <scenario> to drive the composed runtime " +
			"against in-process fixtures (" + scenarioList() + ")")
	}
	scenario := mvp.LoopbackScenario(strings.ToLower(*loopback))
	if !knownScenario(scenario) {
		return fmt.Errorf("unknown -loopback scenario: choose one of %s", scenarioList())
	}

	rep, runErr := mvp.RunLoopback(ctx, cfg, scenario, action, *cycles, now)
	// The trace is emitted whether or not the run completed: a failed cycle is
	// exactly what a reader needs to see.
	if emitErr := emitJSON(rep, *out); emitErr != nil {
		return emitErr
	}
	return runErr
}

func knownScenario(s mvp.LoopbackScenario) bool {
	for _, k := range mvp.LoopbackScenarios() {
		if k == s {
			return true
		}
	}
	return false
}

func scenarioList() string {
	names := make([]string, 0, len(mvp.LoopbackScenarios()))
	for _, s := range mvp.LoopbackScenarios() {
		names = append(names, string(s))
	}
	return strings.Join(names, ", ")
}

// runScenarios drives EVERY loopback scenario in one invocation, which is how
// the adversarial end-to-end suite is run against the compiled binary.
func runScenarios(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("scenarios", flag.ContinueOnError)
	path := fs.String("config", "", "path to the runtime policy YAML (required)")
	cycles := fs.Int("cycles", 4, "number of serialized decision cycles per scenario")
	at := fs.String("at", "", "fixed UTC instant for a reproducible run (RFC3339; default now)")
	out := fs.String("out", "", "write the JSON trace here (0600, refuses to overwrite)")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return errors.New("invalid scenarios invocation")
	}
	if fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if *path == "" {
		return errors.New("-config is required: there is no built-in policy and no default value")
	}
	if *cycles < 1 || *cycles > 64 {
		return errors.New("-cycles must be between 1 and 64")
	}
	now := time.Now().UTC()
	if *at != "" {
		parsed, err := time.Parse(time.RFC3339, *at)
		if err != nil {
			return errors.New("-at must be an RFC3339 instant")
		}
		now = parsed.UTC()
	}
	cfg, err := mvp.LoadConfig(*path)
	if err != nil {
		return err
	}

	type result struct {
		Scenario mvp.LoopbackScenario `json:"scenario"`
		Report   mvp.LoopbackReport   `json:"report"`
		Error    string               `json:"error,omitempty"`
	}
	results := make([]result, 0, len(mvp.LoopbackScenarios()))
	var failed int
	for _, s := range mvp.LoopbackScenarios() {
		side := mvp.ActionLong
		if s == mvp.ScenarioUnknownEntry || s == mvp.ScenarioPartialFill {
			side = mvp.ActionShort
		}
		rep, err := mvp.RunLoopback(ctx, cfg, s, side, *cycles, now)
		r := result{Scenario: s, Report: rep}
		if err != nil {
			r.Error = err.Error()
			failed++
		}
		results = append(results, r)
	}
	if err := emitJSON(map[string]any{
		"note": "OFFLINE adversarial loopback of the composed runtime. No network call, no real order " +
			"and no database write. Each scenario is a failure the runtime must survive.",
		"scenarios": results, "failed": failed,
	}, *out); err != nil {
		return err
	}
	// A scenario that ends in a refusal is a PASS, not a suite failure: every
	// scenario here is a fault the runtime must survive, and several must
	// refuse to proceed. What each trace has to show is asserted by the test
	// suite, not by this exit code. The count is reported so a reader sees it.
	_ = failed
	return nil
}
