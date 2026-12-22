package mvp

import (
	"context"
	"fmt"
	"net"
	"qtrs/internal/demo"
	"strings"
	"testing"
	"time"
)

// TestPrerequisitesDiagnosticReachesTheRegisteredSink is R7PR-01: a
// prerequisites() read failure was only ever appended to the engine's
// in-memory Events, which never reaches an operator watching the running
// process's own log output. OnDiagnostic gives composeDemo's caller (e.g.
// `qtrs-demo serve`) a sink for the SAME sanitized notice, so it is visible
// through whatever log channel that caller already uses.
//
// This drives prerequisites() directly against a DemoProcess built from its
// struct literal (package-internal), not through ComposeDemo: composeBound
// deliberately refuses any loopback-bound client (client.IsLoopback()), so a
// test client pointed at a closed local port -- the only way to force a
// read failure without real network access -- can never reach that
// constructor. The construction below carries no policy decision of its
// own; it is a white-box unit test of this one method.
func TestPrerequisitesDiagnosticReachesTheRegisteredSink(t *testing.T) {
	cfg := loopbackConfig(t)

	// A closed loopback port: the client's very first read (the account-wide
	// inventory) fails immediately with connection refused.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	c, err := demo.NewLoopbackClientForTest("http://"+addr, nil)
	if err != nil {
		t.Fatal(err)
	}

	eng, err := NewEngine(cfg, NewSimVenue(), NewMemoryStore(), func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	proc := &DemoProcess{Runtime: &Runtime{cfg: cfg, eng: eng}, client: c}

	var diag []string
	proc.OnDiagnostic(func(format string, args ...any) {
		diag = append(diag, fmt.Sprintf(format, args...))
	})

	_ = proc.prerequisites(context.Background())

	if len(diag) != 1 {
		t.Fatalf("want exactly one diagnostic notice, got %d: %v", len(diag), diag)
	}
	if !strings.Contains(diag[0], "the account-wide inventory") || !strings.Contains(diag[0], "read failed") {
		t.Fatalf("diagnostic does not name the failed read: %q", diag[0])
	}
	if len(eng.Events) == 0 || eng.Events[len(eng.Events)-1] != diag[0] {
		t.Fatalf("OnDiagnostic text diverged from the engine's own Events: events=%v diag=%v",
			eng.Events, diag)
	}
}
