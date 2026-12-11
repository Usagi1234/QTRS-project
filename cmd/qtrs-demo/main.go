// Command qtrs-demo is the Accelerated Demo MVP control binary for
// QTRS-DEMO-MVP-001.
//
// Safe defaults, by construction:
//
//   - No subcommand performs a real Demo order, test order, cancellation,
//     protection placement or any account settings change. That code does not
//     exist in this binary.
//   - `diagnose` issues READ-ONLY GET requests to the compiled-in Demo host.
//   - Credentials are read from the environment into memory only. They are
//     never accepted as a flag, never printed and never written to a file.
//   - Every numeric risk, cadence, budget, session and account policy value is
//     mandatory configuration. A missing value fails closed; nothing is
//     defaulted on the Owner's behalf.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"qtrs/internal/demo"
)

const usage = `qtrs-demo — Accelerated Demo MVP control (QTRS-DEMO-MVP-001)

USAGE
  qtrs-demo <command> [flags]

COMMANDS
  diagnose    READ-ONLY Demo execution-capability diagnosis (no order of any kind)
  config      Validate a runtime configuration file and print the resolved policy
  simulate    Run the entry/protection/management/exit sequence OFFLINE against an
              in-memory venue (no network, no real order, no profit claim)
  run         Drive the COMPOSED single-process runtime. A live run is refused;
              -loopback <scenario> composes it against in-process fixtures
  scenarios   Drive EVERY adversarial loopback scenario in one invocation
  version     Print the build identity

SAFETY
  This binary cannot place, amend or cancel an order, and cannot change leverage,
  margin or position mode: those operations are not approved for this task and are
  not implemented. Demo credentials are read from BINANCE_DEMO_API_KEY and
  BINANCE_DEMO_SECRET_KEY in the environment only.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "diagnose":
		err = runDiagnose(ctx, os.Args[2:])
	case "config":
		err = runConfig(os.Args[2:])
	case "simulate":
		err = runSimulate(ctx, os.Args[2:])
	case "run":
		err = runRun(ctx, os.Args[2:])
	case "scenarios":
		err = runScenarios(ctx, os.Args[2:])
	case "version":
		fmt.Println("qtrs-demo (QTRS-DEMO-MVP-001; development build; live trading disabled)")
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", demo.SafeMessage(err))
		os.Exit(1)
	}
}

func runDiagnose(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("diagnose", flag.ContinueOnError)
	symbol := fs.String("symbol", "BTCUSDT", "symbol to inspect (BTCUSDT only)")
	out := fs.String("out", "", "write the sanitized JSON report here (0600, refuses to overwrite)")
	timeout := fs.Duration("timeout", 60*time.Second, "whole-diagnosis bound")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return errors.New("invalid diagnose invocation")
	}
	if fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if *symbol != "BTCUSDT" {
		return errors.New("only BTCUSDT is in scope for this task")
	}

	creds, err := demo.LoadCredentialsFromEnv()
	if err != nil {
		return err
	}
	client := demo.NewClient(creds)

	runCtx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	d := demo.Diagnose(runCtx, client, *symbol)
	return emitJSON(d, *out)
}

func emitJSON(v any, path string) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	body = append(body, '\n')
	if path != "" {
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			return fmt.Errorf("refusing to write the report: %w", err)
		}
		defer f.Close()
		if _, err := f.Write(body); err != nil {
			return err
		}
	}
	_, err = os.Stdout.Write(body)
	return err
}
