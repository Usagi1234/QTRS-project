package mvp

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// raceConn is a fake PGConn + txBeginner that reproduces, without any real
// database, the exact wire-protocol violation *pgx.Conn hits when two
// goroutines touch the same connection at once: entering any operation while
// another is still in flight on the same instance flips violated. It exists
// to prove Bounded's mutex (pgbounded.go) actually serializes Exec, Query
// (through Close), QueryRow (through Scan) and Begin (through
// Commit/Rollback) against each other -- the production scenario is the
// Demo engine's own cycle and the Discord /start duplicate-check query
// (control.go handleLocked) sharing one connection on different goroutines.
type raceConn struct {
	busy     int32
	violated int32
}

func (c *raceConn) enter() {
	if !atomic.CompareAndSwapInt32(&c.busy, 0, 1) {
		atomic.StoreInt32(&c.violated, 1)
	}
}
func (c *raceConn) leave() { atomic.StoreInt32(&c.busy, 0) }

func (c *raceConn) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c.enter()
	defer c.leave()
	time.Sleep(time.Millisecond)
	return pgconn.CommandTag{}, nil
}

type raceRows struct {
	pgx.Rows
	c *raceConn
}

func (r *raceRows) Close() { r.c.leave() }

func (c *raceConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c.enter()
	time.Sleep(time.Millisecond)
	return &raceRows{c: c}, nil
}

type raceRow struct {
	c *raceConn
}

func (r raceRow) Scan(dest ...any) error {
	defer r.c.leave()
	time.Sleep(time.Millisecond)
	return nil
}

func (c *raceConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c.enter()
	return raceRow{c: c}
}

// raceTx embeds a nil pgx.Tx: only Exec, Commit and Rollback are ever called
// on it by commitOwn (pgstore.go) or by this test, which is all this fake
// needs to implement.
type raceTx struct {
	pgx.Tx
	c *raceConn
}

func (t raceTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	time.Sleep(time.Millisecond)
	return pgconn.CommandTag{}, nil
}
func (t raceTx) Commit(ctx context.Context) error {
	defer t.c.leave()
	return nil
}
func (t raceTx) Rollback(ctx context.Context) error {
	defer t.c.leave()
	return nil
}

func (c *raceConn) Begin(ctx context.Context) (pgx.Tx, error) {
	c.enter()
	return raceTx{c: c}, nil
}

// TestBoundedSerializesTheSharedConnection reproduces, under -race, many
// goroutines doing Exec / Query+Close / QueryRow+Scan / Begin+Exec+Commit
// concurrently against ONE Bounded connection -- the same shape as the Demo
// engine's cycle and a Discord control command sharing one *pgx.Conn. Without
// the mutex in boundedConn/boundedBeginConn (pgbounded.go), raceConn.violated
// would be set; with it, every operation is exclusive end to end.
func TestBoundedSerializesTheSharedConnection(t *testing.T) {
	rc := &raceConn{}
	db := Bounded(rc, DefaultSQLOperationTimeout)
	begin, ok := db.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	})
	if !ok {
		t.Fatalf("Bounded did not return a connection that can begin its own transaction")
	}

	ctx := context.Background()
	const iterations = 50
	var wg sync.WaitGroup
	wg.Add(4)

	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			_, _ = db.Exec(ctx, "irrelevant")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			rows, err := db.Query(ctx, "irrelevant")
			if err == nil {
				rows.Close()
			}
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			var dummy int
			_ = db.QueryRow(ctx, "irrelevant").Scan(&dummy)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < iterations; i++ {
			tx, err := begin.Begin(ctx)
			if err != nil {
				continue
			}
			_, _ = tx.Exec(ctx, "irrelevant")
			_ = tx.Commit(ctx)
		}
	}()

	wg.Wait()
	if atomic.LoadInt32(&rc.violated) != 0 {
		t.Fatalf("the shared connection was entered concurrently; Bounded's serialization did not hold")
	}
}
