// Helper binary for cross-process slot claim tests (built by slot_test.go).
package main

import (
	"encoding/json"
	"fmt"
	"os"
	"time"

	"qtrs/internal/delivery"
)

func main() {
	if len(os.Args) != 6 {
		fmt.Fprintln(os.Stderr, "usage: slotclaim <dir> <workflow> <asset> <boundaryRFC3339> <owner>")
		os.Exit(2)
	}
	boundary, err := time.Parse(time.RFC3339, os.Args[4])
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	key := delivery.SlotKey{WorkflowID: os.Args[2], Asset: os.Args[3], BoundaryUTC: boundary.UTC()}
	led := &delivery.SlotLedger{Dir: os.Args[1]}
	rec, err := led.Claim(key, os.Args[5], time.Minute)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	_ = json.NewEncoder(os.Stdout).Encode(rec)
}
