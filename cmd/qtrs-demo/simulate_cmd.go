package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"strings"
	"time"

	"qtrs/internal/mvp"
)

// runSimulate drives the whole approved sequence offline.
//
// Safety, by construction: the venue, the recorder and the model adapters are
// all in-memory, there is no HTTP client on this path, and no credential is
// read. The simulation enables trading in an in-memory copy of the policy only
// — the file on disk is never written, and the real-order venue in this binary
// refuses every call regardless.
//
// The result is a mechanism trace. It is not a backtest and it says nothing
// about profitability.
func runSimulate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("simulate", flag.ContinueOnError)
	path := fs.String("config", "", "path to the runtime policy YAML (required)")
	side := fs.String("side", "long", "scenario direction: long or short")
	out := fs.String("out", "", "write the JSON trace here (0600, refuses to overwrite)")
	at := fs.String("at", "", "fixed UTC instant for a reproducible run (RFC3339; default now)")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return errors.New("invalid simulate invocation")
	}
	if fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if *path == "" {
		return errors.New("-config is required: there is no built-in policy and no default value")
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
	rep, simErr := mvp.SimulateSession(ctx, cfg, action, now)
	// The trace is emitted whether or not the scenario completed, because a
	// failed step is exactly what a reader needs to see.
	if emitErr := emitJSON(rep, *out); emitErr != nil {
		return emitErr
	}
	return simErr
}
