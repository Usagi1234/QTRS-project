package mvp

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// ReconnectingConn is the ONE recording connection, reopened after it was lost.
//
// A failed operation is still reported as failed and is never repeated here, so
// a lost write stays a recording gap. Only the NEXT operation gets a new
// connection. It is not safe for concurrent use: PGStore serializes access
// through Bounded.
type ReconnectingConn struct {
	dial    func(context.Context) (*pgx.Conn, error)
	logf    func(string, ...any)
	conn    *pgx.Conn
	usedAt  time.Time
	retryAt time.Time
}

const (
	// reconnectPause spaces the attempts while the database is unreachable.
	reconnectPause = 5 * time.Second
	// idleCheckAfter is how long a connection may rest before it is proven
	// alive, so a silently dropped one does not cost a record.
	idleCheckAfter   = 20 * time.Second
	idleCheckTimeout = 1500 * time.Millisecond
)

var errConnClosed = errors.New("conn closed")

// NewReconnectingConn opens the first connection. dial must verify the target
// and take the single-instance lock every time.
func NewReconnectingConn(ctx context.Context, dial func(context.Context) (*pgx.Conn, error),
	logf func(string, ...any)) (*ReconnectingConn, error) {
	conn, err := dial(ctx)
	if err != nil {
		return nil, err
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &ReconnectingConn{dial: dial, logf: logf, conn: conn, usedAt: time.Now()}, nil
}

func (r *ReconnectingConn) live(ctx context.Context) (*pgx.Conn, error) {
	if !r.conn.IsClosed() && time.Since(r.usedAt) > idleCheckAfter {
		pctx, cancel := context.WithTimeout(ctx, idleCheckTimeout)
		_ = r.conn.Ping(pctx) // a failed ping closes the connection
		cancel()
	}
	if !r.conn.IsClosed() {
		r.usedAt = time.Now()
		return r.conn, nil
	}
	if time.Now().Before(r.retryAt) {
		return nil, errConnClosed
	}
	r.retryAt = time.Now().Add(reconnectPause)
	conn, err := r.dial(ctx)
	if err != nil {
		// No error text: a connection error can carry the address.
		r.logf("the recording connection is lost and could not be reopened")
		return nil, errConnClosed
	}
	r.conn, r.usedAt = conn, time.Now()
	r.logf("the recording connection was lost and is open again")
	return conn, nil
}

func (r *ReconnectingConn) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	c, err := r.live(ctx)
	if err != nil {
		return pgconn.CommandTag{}, err
	}
	return c.Exec(ctx, sql, args...)
}

func (r *ReconnectingConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	c, err := r.live(ctx)
	if err != nil {
		return nil, err
	}
	return c.Query(ctx, sql, args...)
}

func (r *ReconnectingConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	c, err := r.live(ctx)
	if err != nil {
		return errRow{err: err}
	}
	return c.QueryRow(ctx, sql, args...)
}

// Begin refuses a connection already inside a transaction: a "commit" there
// would be a savepoint, not durability.
func (r *ReconnectingConn) Begin(ctx context.Context) (pgx.Tx, error) {
	c, err := r.live(ctx)
	if err != nil {
		return nil, err
	}
	if c.PgConn().TxStatus() != 'I' {
		return nil, &pgconn.PgError{Code: "25001", Message: "the recording connection is already inside a transaction"}
	}
	return c.Begin(ctx)
}

// Close ends the current connection.
func (r *ReconnectingConn) Close(ctx context.Context) error { return r.conn.Close(ctx) }
