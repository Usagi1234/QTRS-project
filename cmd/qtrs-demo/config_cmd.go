package main

import (
	"errors"
	"flag"
	"io"

	"qtrs/internal/mvp"
)

// runConfig loads and validates a runtime policy file and prints the policy
// that is actually in force.
//
// It makes no network call and reads no credential. A missing mandatory value
// fails here, naming the field, which is the whole point: nothing is defaulted
// on the Owner's behalf.
func runConfig(args []string) error {
	fs := flag.NewFlagSet("config", flag.ContinueOnError)
	path := fs.String("config", "", "path to the runtime policy YAML (required)")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return errors.New("invalid config invocation")
	}
	if fs.NArg() > 0 {
		return errors.New("unexpected positional argument: the whole invocation must be flags only")
	}
	if *path == "" {
		return errors.New("-config is required: there is no built-in policy and no default value")
	}
	cfg, err := mvp.LoadConfig(*path)
	if err != nil {
		return err
	}
	return emitJSON(cfg.Resolved(), "")
}
