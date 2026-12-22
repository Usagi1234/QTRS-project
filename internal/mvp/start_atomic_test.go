package mvp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// scriptedDB is a connection that keeps only what COMMITTED.
type scriptedDB struct {
	committed []string
	failOn    string // a statement containing this fails
	commitErr error
	landed    bool // whether a failed commit had in fact landed
	readErr   error
}

func (d *scriptedDB) fails(q string) error {
	if d.failOn != "" && strings.Contains(q, d.failOn) {
		return errors.New("conn closed")
	}
	return nil
}
func (d *scriptedDB) Exec(_ context.Context, q string, _ ...any) (pgconn.CommandTag, error) {
	if err := d.fails(q); err != nil {
		return pgconn.CommandTag{}, err
	}
	d.committed = append(d.committed, q)
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}
func (d *scriptedDB) Query(context.Context, string, ...any) (pgx.Rows, error) {
	return nil, errors.New("not scripted")
}
func (d *scriptedDB) QueryRow(_ context.Context, q string, _ ...any) pgx.Row {
	if strings.Contains(q, "demo_sessions") {
		return scriptedRow{d.landed, d.readErr}
	}
	return scriptedRow{false, nil}
}
func (d *scriptedDB) Begin(context.Context) (pgx.Tx, error) { return &scriptedTx{d: d}, nil }

type scriptedRow struct {
	v   bool
	err error
}

func (r scriptedRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if b, ok := dest[0].(*bool); ok && len(dest) == 1 {
		*b = r.v
		return nil
	}
	return pgx.ErrNoRows
}

type scriptedTx struct {
	pgx.Tx
	d   *scriptedDB
	buf []string
}

func (t *scriptedTx) Exec(_ context.Context, q string, _ ...any) (pgconn.CommandTag, error) {
	if err := t.d.fails(q); err != nil {
		return pgconn.CommandTag{}, err
	}
	t.buf = append(t.buf, q)
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}
func (t *scriptedTx) Commit(context.Context) error {
	if t.d.commitErr != nil {
		return t.d.commitErr
	}
	t.d.committed = append(t.d.committed, t.buf...)
	return nil
}
func (t *scriptedTx) Rollback(context.Context) error { return nil }

func (d *scriptedDB) count(table string) (n int) {
	for _, q := range d.committed {
		if strings.Contains(q, "INSERT INTO "+table) {
			n++
		}
	}
	return n
}

func startHarness(t *testing.T, d *scriptedDB) (*Controller, func(id, name string) CommandResult) {
	t.Helper()
	l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Prepare(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	c := l.Runtime.ctl
	c.engine.recorder = &PGStore{db: d, PolicyVersion: "test"}
	dc := c.cfg.Discord
	return c, func(id, name string) CommandResult {
		return c.Handle(context.Background(), Command{Name: name, UserID: dc.OwnerUserID, ChannelID: dc.ChannelID,
			GuildID: dc.GuildID, InteractionID: id, AtUTC: loopbackAt})
	}
}

func TestStartRecordsSessionPolicyAndCommandTogether(t *testing.T) {
	d := &scriptedDB{}
	c, send := startHarness(t, d)
	if r := send("a", "/start"); !r.Accepted {
		t.Fatalf("refused: %s", r.Refusal)
	}
	if d.count("demo_sessions") != 1 || d.count("demo_control_commands") != 1 || c.engine.health.ControlState != ControlStarted {
		t.Fatalf("committed: %v", d.committed)
	}
}

func TestAStartThatCannotBeRecordedLeavesNothingBehindAndCanBeRetried(t *testing.T) {
	for _, table := range []string{"INTO demo_sessions", "INTO demo_audit_events", "INTO demo_control_commands"} {
		d := &scriptedDB{failOn: table}
		c, send := startHarness(t, d)
		r := send("a", "/start")
		if r.Accepted || c.engine.health.ControlState != ControlStopped || c.engine.accounting.SessionID != "" {
			t.Fatalf("%s: started anyway: %+v", table, r)
		}
		if d.count("demo_sessions") != 0 || d.count("demo_control_commands") != 0 {
			t.Fatalf("%s: a partial start was committed: %v", table, d.committed)
		}
		if len(c.engine.AuditIncomplete) != 0 {
			t.Fatalf("%s: a clean refusal must not latch: %v", table, c.engine.AuditIncomplete)
		}
		d.failOn = ""
		if r := send("b", "/start"); !r.Accepted || d.count("demo_sessions") != 1 {
			t.Fatalf("%s: retry refused: %s", table, r.Refusal)
		}
	}
}

func TestAnAmbiguousStartCommitIsReadBackNotGuessed(t *testing.T) {
	lost := errors.New("unexpected EOF")
	d := &scriptedDB{commitErr: lost, landed: true}
	c, send := startHarness(t, d)
	if r := send("a", "/start"); !r.Accepted {
		t.Fatalf("the commit had landed, yet it was refused: %s", r.Refusal)
	}

	d = &scriptedDB{commitErr: lost, readErr: errors.New("conn closed")}
	c, send = startHarness(t, d)
	if r := send("a", "/start"); r.Accepted || len(c.engine.AuditIncomplete) == 0 {
		t.Fatalf("an unknown outcome must stop and latch: %+v", r)
	}
	if r := send("b", "/start"); r.Accepted {
		t.Fatal("a second session was opened over an unknown first one")
	}
}

func TestARecordingGapSurvivesInTheJournalAndReachesTheDatabaseLater(t *testing.T) {
	d := &scriptedDB{failOn: "demo_"}
	c, send := startHarness(t, d)
	path := filepath.Join(t.TempDir(), "gaps.jsonl")
	c.engine.gaps.path = path
	send("a", "/stop")
	raw, err := os.ReadFile(path)
	if err != nil || strings.Count(string(raw), "\n") != 1 || !strings.Contains(string(raw), "control incomplete") ||
		!strings.Contains(string(raw), "conn-closed") {
		t.Fatalf("journal %q err %v", raw, err)
	}
	d.failOn = ""
	send("b", "/status")
	send("c", "/status")
	if n := d.count("demo_audit_events"); n != 1 {
		t.Fatalf("the gap must reach the database exactly once, got %d", n)
	}
	if r := send("d", "/start"); r.Accepted {
		t.Fatal("recording a gap must not reopen entries")
	}
}

func TestStartSessionIsAtomicOnPostgres(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "atomic-test")
		if err != nil {
			t.Fatal(err)
		}
		cmd := Command{Name: "/start", UserID: "u", InteractionID: "i-1", AtUTC: loopbackAt}
		rows := func(id string) (n int) {
			t.Helper()
			if err := tx.QueryRow(ctx, `SELECT (SELECT count(*) FROM demo_sessions WHERE session_id=$1)
				+ (SELECT count(*) FROM demo_audit_events WHERE session_id=$1)
				+ (SELECT count(*) FROM demo_control_commands WHERE session_id=$1)`, id).Scan(&n); err != nil {
				t.Fatal(err)
			}
			return n
		}
		start := func(id string) error {
			return db.StartSession(ctx, id, loopbackAt, "p", cmd, CommandResult{Accepted: true, Status: &StatusReport{SessionID: id}})
		}
		if err := start("s-1"); err != nil || rows("s-1") != 3 {
			t.Fatalf("err=%v rows=%d", err, rows("s-1"))
		}
		// The same command again: its row cannot be written, so nothing is.
		if err := start("s-2"); err == nil || rows("s-2") != 0 {
			t.Fatalf("err=%v rows=%d", err, rows("s-2"))
		}
	})
}
