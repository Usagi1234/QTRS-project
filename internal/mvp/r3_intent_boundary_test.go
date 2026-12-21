package mvp

// r3 developer tests for R2-B (committed-intent boundary). They need no
// database: a connection that cannot open its own transaction is the
// structural stand-in for a caller-owned transaction.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// noBeginConn satisfies PGConn but cannot BEGIN, so a store over it can never
// commit on its own. Every call fails loudly so a write would be visible.
type noBeginConn struct{ execs int }

func (c *noBeginConn) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	c.execs++
	return pgconn.CommandTag{}, nil
}
func (c *noBeginConn) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("noBeginConn: no query")
}
func (c *noBeginConn) QueryRow(context.Context, string, ...any) pgx.Row { return nil }

func TestR3NonDurablePGStoreNeverBacksASend(t *testing.T) {
	conn := &noBeginConn{}
	store, err := NewPGStore(conn, "r3")
	if err != nil {
		t.Fatal(err)
	}
	if store.Durable() {
		t.Fatal("a store that cannot open its own transaction claimed durability")
	}
	base := newHarness(t)
	cfg, snap, _, acc, pre, h := readyState(t)
	venue := NewSimVenue()
	eng, err := NewEngine(cfg, venue, store, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatal(err)
	}
	eng.SetPrerequisites(pre)
	eng.SetAccounting(acc)
	eng.SetSnapshot(snap)
	h.ControlState = ControlStarted
	eng.SetHealth(h)
	if eng.DurableRecording() {
		t.Fatal("engine reported durable recording over a non-durable store")
	}
	err = eng.OpenEntry(context.Background(), base.plan, base.gate, base.intent("r3"))
	if !errors.Is(err, ErrIntentNotDurable) {
		t.Fatalf("OpenEntry over a non-durable store returned %v, want ErrIntentNotDurable", err)
	}
	// Control: the same plan over the memory store does send, so the refusal
	// above is the durability boundary and not an unrelated gate.
	if err := base.eng.OpenEntry(context.Background(), base.plan, base.gate, base.intent("ctl")); err != nil {
		t.Fatalf("control entry over the memory store failed: %v", err)
	}
	if len(base.venue.MutatingCalls()) == 0 {
		t.Fatal("control entry sent nothing")
	}
	if n := len(venue.MutatingCalls()); n != 0 {
		t.Fatalf("%d venue mutations were sent over a non-durable store", n)
	}
	if conn.execs != 0 {
		t.Fatalf("%d statements were written for an entry that must not proceed", conn.execs)
	}
	if eng.Exposure().State.HoldsCapacity() {
		t.Fatalf("the refused entry left the slot in %s", eng.Exposure().State)
	}
}

func TestR3CommitRollbackIsRejectedNotUnknown(t *testing.T) {
	if got := ClassifyCommit(pgx.ErrTxCommitRollback); got != CommitRejected {
		t.Fatalf("COMMIT answered with ROLLBACK classified %v", got)
	}
	if got := ClassifyCommit(&pgconn.PgError{Code: "25001"}); got != CommitRejected {
		t.Fatalf("an in-transaction refusal classified %v", got)
	}
}

func TestR3FixtureStoreDoesNotBackARealVenue(t *testing.T) {
	s := &PGStore{fixture: true, AllowFixtureSends: true}
	if fixtureSendAllowed(s, nil) {
		t.Fatal("a fixture store was allowed to back a non-simulated venue")
	}
	if !fixtureSendAllowed(s, NewSimVenue()) {
		t.Fatal("the explicit fixture over the simulated venue was refused")
	}
}
