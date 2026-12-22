package mvp

// R7DB-01/R7DB-02: targeted regression tests for the independent review's
// two HIGH findings against pgbounded.go's shared-connection serialization
// (see pgbounded_serialization_test.go for the original R7-04 mutual-
// exclusion test, which these are additional to, not a replacement for).
//
// R7DB-01: boundedRows used to hold the connection lock until an explicit,
// often-deferred Close(), not from the moment its row stream actually ended
// (Next() returning false). VerifySchema -> verifySnapshotIndicatorColumns
// issues exactly that nested read, on the same goroutine, before its outer
// rows' deferred Close() fires, and deadlocked on the non-reentrant lock.
// Close() also unconditionally unlocked, so a second Close() call after an
// already-released lock would double-unlock.
//
// R7DB-02: every entry point acquired the lock with a plain, non-context
// call, and only built its own operation deadline AFTER the lock was
// already granted, so a caller with its own short context deadline could be
// blocked arbitrarily long waiting for the lock, past that deadline.

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestBoundedVerifySchemaCompletesWithoutDeadlock reproduces the independent
// review's TestReviewBoundedVerifySchemaCompletes: a real PGStore.VerifySchema
// call, bounded, against a fake metadata reader where every table and
// indicator column is present (fakeSchemaConn, pgstore_schema_test.go). Before
// the R7DB-01 fix this deadlocked inside verifySnapshotIndicatorColumns'
// nested Query, waiting on the outer, exhausted-but-not-yet-Closed rows' lock.
func TestBoundedVerifySchemaCompletesWithoutDeadlock(t *testing.T) {
	s, err := NewPGStore(&fakeSchemaConn{tablesPresent: demoTables, columnsPresent: demoSnapshotIndicatorColumns}, "v1")
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	s.WithOperationTimeout(30 * time.Millisecond)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()

	done := make(chan error, 1)
	go func() { done <- s.VerifySchema(ctx) }()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("VerifySchema: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("VerifySchema deadlocked on its own nested indicator-column read (R7DB-01)")
	}
}

// closeCountingRows is a minimal, real (non-panicking) single-row pgx.Rows:
// Next() reports exactly one row then exhausts, independent of
// pgstore.go/VerifySchema, to unit-test pgbounded.go's release timing
// directly.
type closeCountingRows struct{ done bool }

func (r *closeCountingRows) Close()                                       {}
func (r *closeCountingRows) Err() error                                   { return nil }
func (r *closeCountingRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *closeCountingRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *closeCountingRows) Values() ([]any, error)                       { return nil, nil }
func (r *closeCountingRows) RawValues() [][]byte                          { return nil }
func (r *closeCountingRows) Conn() *pgx.Conn                              { return nil }
func (r *closeCountingRows) Next() bool {
	if r.done {
		return false
	}
	r.done = true
	return true
}
func (r *closeCountingRows) Scan(dest ...any) error { return nil }

type execAndRowsConn struct{}

func (c *execAndRowsConn) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, nil
}
func (c *execAndRowsConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	return &closeCountingRows{}, nil
}
func (c *execAndRowsConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row { return nil }

// TestBoundedRowsExhaustionFreesTheLockBeforeCloseAndCloseIsIdempotent proves
// both halves of R7DB-01 directly against pgbounded.go: (1) once Next()
// reports no more rows, a nested operation on the same connection must not
// block on the still-unreleased lock, even though Close() has not been
// called yet (mirrors a deferred Close that has not fired); (2) calling
// Close() afterwards, and then a second time, must not panic (double unlock).
func TestBoundedRowsExhaustionFreesTheLockBeforeCloseAndCloseIsIdempotent(t *testing.T) {
	db := Bounded(&execAndRowsConn{}, time.Second)
	ctx := context.Background()

	rows, err := db.Query(ctx, "irrelevant")
	if err != nil {
		t.Fatalf("Query: %v", err)
	}
	for rows.Next() {
		var dummy string
		_ = rows.Scan(&dummy)
	}

	execDone := make(chan error, 1)
	go func() {
		_, e := db.Exec(ctx, "irrelevant")
		execDone <- e
	}()
	select {
	case e := <-execDone:
		if e != nil {
			t.Fatalf("Exec after row exhaustion failed: %v", e)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Exec deadlocked: rows were exhausted but the lock was not released before Close (R7DB-01)")
	}

	rows.Close()
	rows.Close() // must be a safe no-op, not a double-unlock panic
}

// TestBoundedExecHonorsCallerDeadlineWhileWaitingForTheLock reproduces the
// independent review's TestReviewBoundedWaitHonorsCallerDeadline: a QueryRow
// acquires and holds the lock (its Scan is deliberately not called yet), and
// a second caller's Exec, given only a 20ms context, must return promptly
// with that context's own typed error instead of blocking past it waiting
// for the lock (R7DB-02).
func TestBoundedExecHonorsCallerDeadlineWhileWaitingForTheLock(t *testing.T) {
	rc := &raceConn{}
	db := Bounded(rc, time.Second)
	row := db.QueryRow(context.Background(), "synthetic")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := db.Exec(ctx, "synthetic")
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want context.DeadlineExceeded while waiting for the lock, got: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Exec blocked past the caller's own 20ms deadline waiting for the lock (R7DB-02)")
	}

	var dummy int
	_ = row.Scan(&dummy) // release the still-held lock so the test leaves no goroutine behind
}

// TestBoundedBeginHonorsCallerDeadlineWhileWaitingForTheLock is the same
// probe against Begin, named explicitly in R7DB-02 as also affected.
func TestBoundedBeginHonorsCallerDeadlineWhileWaitingForTheLock(t *testing.T) {
	rc := &raceConn{}
	db := Bounded(rc, time.Second)
	begin, ok := db.(interface {
		Begin(ctx context.Context) (pgx.Tx, error)
	})
	if !ok {
		t.Fatal("Bounded did not return a connection that can begin its own transaction")
	}
	row := db.QueryRow(context.Background(), "synthetic")

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := begin.Begin(ctx)
		done <- err
	}()

	select {
	case err := <-done:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("want context.DeadlineExceeded while waiting for the lock, got: %v", err)
		}
	case <-time.After(200 * time.Millisecond):
		t.Fatal("Begin blocked past the caller's own 20ms deadline waiting for the lock (R7DB-02)")
	}

	var dummy int
	_ = row.Scan(&dummy)
}
