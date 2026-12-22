package mvp

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// PER-OPERATION CLIENT DEADLINES (R2-A).
//
// r2 PGStore operations inherited the caller's context, and Runtime.Run passes
// a lifetime context, so a stalled SQL call or row read had no client-side
// bound beyond the server's statement_timeout. A bounded connection gives each
// Exec, each Query (until its rows are closed or exhausted) and each QueryRow
// (until its Scan) its OWN deadline, independent of the caller's lifetime.

// DefaultSQLOperationTimeout bounds one SQL operation in production.
const DefaultSQLOperationTimeout = 4 * time.Second

// SERIALIZED SINGLE-CONNECTION ACCESS (R7-04, corrected R7DB-01/R7DB-02).
//
// Production serve composes exactly ONE underlying connection (serve_cmd's
// target.Connect returns a lone *pgx.Conn, never a pool) and shares it
// between the engine's own cycle, on Runtime.Run's goroutine, and the
// Controller's Discord-command path, on the interactions HTTP handler's
// goroutine. pgx.Conn is documented as unsafe for concurrent use by multiple
// goroutines, so mu makes Exec, Query (until exhausted or Close), QueryRow
// (until Scan) and Begin (until the matching Commit/Rollback) mutually
// exclusive on the one connection.
//
// mu is a context-aware admission lock (a 1-buffered channel), not a plain
// sync.Mutex: Lock(ctx) returns ctx.Err() instead of blocking once ctx is
// done, and every entry point below builds the operation's own deadline
// BEFORE calling Lock, so the deadline bounds the lock wait and the SQL
// operation TOGETHER, not just the part after the lock was already granted.
//
// boundedRows releases mu (and cancels its deadline) exactly once, as soon as
// its row stream ends -- Next() returning false, or an explicit Close() --
// whichever happens first. A sequential nested read issued by the same
// goroutine right after exhausting an outer, not-yet-explicitly-closed
// Query (VerifySchema -> verifySnapshotIndicatorColumns is exactly this
// shape) therefore does not self-deadlock on the non-reentrant lock, and a
// later deferred Close() after that release is a safe no-op.
type connLock struct {
	ch chan struct{}
}

func newConnLock() *connLock {
	l := &connLock{ch: make(chan struct{}, 1)}
	l.ch <- struct{}{}
	return l
}

// Lock admits the caller once the lock is free, or returns ctx.Err() (a
// typed context.DeadlineExceeded/context.Canceled) if ctx ends first. It
// never blocks past ctx's own deadline.
func (l *connLock) Lock(ctx context.Context) error {
	select {
	case <-l.ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (l *connLock) Unlock() {
	select {
	case l.ch <- struct{}{}:
	default:
		panic("mvp: pgbounded connLock unlocked while not locked")
	}
}

type boundedConn struct {
	inner PGConn
	d     time.Duration
	mu    *connLock
}

// boundedBeginConn is a boundedConn whose inner connection can open its own
// transaction; Begin holds mu for the transaction's whole lifetime instead of
// passing it straight through, so durability detection is unchanged but the
// connection is exclusive for as long as the transaction is open. Begin does
// not add its own deadline: callers that need one (commitOwn) already wrap
// ctx with context.WithTimeout before calling Begin, and Lock(ctx) honors
// that existing deadline while waiting.
type boundedBeginConn struct {
	boundedConn
	b txBeginner
}

func (c boundedBeginConn) Begin(ctx context.Context) (pgx.Tx, error) {
	if err := c.mu.Lock(ctx); err != nil {
		return nil, err
	}
	tx, err := c.b.Begin(ctx)
	if err != nil {
		c.mu.Unlock()
		return nil, err
	}
	return &lockedTx{Tx: tx, unlock: c.mu.Unlock}, nil
}

// lockedTx releases the connection's lock exactly once, on whichever of
// Commit or Rollback ends the transaction first.
type lockedTx struct {
	pgx.Tx
	unlock func()
	once   sync.Once
}

func (t *lockedTx) release() { t.once.Do(t.unlock) }

func (t *lockedTx) Commit(ctx context.Context) error {
	defer t.release()
	return t.Tx.Commit(ctx)
}

func (t *lockedTx) Rollback(ctx context.Context) error {
	defer t.release()
	return t.Tx.Rollback(ctx)
}

// Bounded wraps a connection so every operation carries its own deadline and
// so every operation on the shared connection is mutually exclusive.
func Bounded(db PGConn, d time.Duration) PGConn {
	if d <= 0 {
		d = DefaultSQLOperationTimeout
	}
	bc := boundedConn{inner: db, d: d, mu: newConnLock()}
	if b, ok := db.(txBeginner); ok {
		if _, isTx := db.(pgx.Tx); !isTx {
			return boundedBeginConn{boundedConn: bc, b: b}
		}
	}
	return bc
}

func (c boundedConn) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	ctx, cancel := context.WithTimeout(ctx, c.d)
	defer cancel()
	if err := c.mu.Lock(ctx); err != nil {
		return pgconn.CommandTag{}, err
	}
	defer c.mu.Unlock()
	return c.inner.Exec(ctx, sql, args...)
}

func (c boundedConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	ctx, cancel := context.WithTimeout(ctx, c.d)
	if err := c.mu.Lock(ctx); err != nil {
		cancel()
		return nil, err
	}
	rows, err := c.inner.Query(ctx, sql, args...)
	if err != nil {
		cancel()
		c.mu.Unlock()
		return nil, err
	}
	return &boundedRows{Rows: rows, cancel: cancel, unlock: c.mu.Unlock}, nil
}

func (c boundedConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	ctx, cancel := context.WithTimeout(ctx, c.d)
	if err := c.mu.Lock(ctx); err != nil {
		cancel()
		return errRow{err: err}
	}
	return &boundedRow{row: c.inner.QueryRow(ctx, sql, args...), cancel: cancel, unlock: c.mu.Unlock}
}

// errRow is returned when the lock itself could not be admitted (ctx ended
// while waiting); Scan hands back that same typed error without ever
// touching the connection.
type errRow struct{ err error }

func (r errRow) Scan(dest ...any) error { return r.err }

// boundedRows releases the lock and cancels the deadline exactly once, on
// whichever comes first: Next() returning false (the row stream ended, the
// normal, common case for a fully-read result set) or an explicit Close()
// (the early-exit/error case). A later Close() after an already-released
// Next()-exhaustion is a safe no-op, matching pgx's own documented contract
// that Close is idempotent and that an exhausted Rows is already done with
// the connection.
type boundedRows struct {
	pgx.Rows
	cancel   context.CancelFunc
	unlock   func()
	released atomic.Bool
}

func (r *boundedRows) release() {
	if r.released.CompareAndSwap(false, true) {
		r.cancel()
		r.unlock()
	}
}

func (r *boundedRows) Next() bool {
	if r.Rows.Next() {
		return true
	}
	r.release()
	return false
}

func (r *boundedRows) Close() {
	r.Rows.Close()
	r.release()
}

// boundedRow releases the lock and cancels the deadline exactly once, on
// Scan, however many times Scan itself is called.
type boundedRow struct {
	row    pgx.Row
	cancel context.CancelFunc
	unlock func()
	once   sync.Once
}

func (r *boundedRow) Scan(dest ...any) error {
	defer r.once.Do(func() {
		r.cancel()
		r.unlock()
	})
	return r.row.Scan(dest...)
}

// WithOperationTimeout returns the store with every SQL operation bounded.
// The durability classification is preserved.
func (s *PGStore) WithOperationTimeout(d time.Duration) *PGStore {
	s.db = Bounded(s.db, d)
	return s
}

// unwrapConn returns the connection under any bounding wrapper.
func unwrapConn(db PGConn) PGConn {
	switch c := db.(type) {
	case boundedBeginConn:
		return c.inner
	case boundedConn:
		return c.inner
	}
	return db
}
