package mvp

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// PER-OPERATION CLIENT DEADLINES (R2-A).
//
// r2 PGStore operations inherited the caller's context, and Runtime.Run passes
// a lifetime context, so a stalled SQL call or row read had no client-side
// bound beyond the server's statement_timeout. A bounded connection gives each
// Exec, each Query (until its rows are closed) and each QueryRow (until its
// Scan) its OWN deadline, independent of the caller's lifetime.

// DefaultSQLOperationTimeout bounds one SQL operation in production.
const DefaultSQLOperationTimeout = 4 * time.Second

type boundedConn struct {
	inner PGConn
	d     time.Duration
}

// boundedBeginConn is a boundedConn whose inner connection can open its own
// transaction; Begin is passed through so durability detection is unchanged.
type boundedBeginConn struct {
	boundedConn
	b txBeginner
}

func (c boundedBeginConn) Begin(ctx context.Context) (pgx.Tx, error) { return c.b.Begin(ctx) }

// Bounded wraps a connection so every operation carries its own deadline.
func Bounded(db PGConn, d time.Duration) PGConn {
	if d <= 0 {
		d = DefaultSQLOperationTimeout
	}
	bc := boundedConn{inner: db, d: d}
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
	return c.inner.Exec(ctx, sql, args...)
}

func (c boundedConn) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	ctx, cancel := context.WithTimeout(ctx, c.d)
	rows, err := c.inner.Query(ctx, sql, args...)
	if err != nil {
		cancel()
		return nil, err
	}
	return &boundedRows{Rows: rows, cancel: cancel}, nil
}

func (c boundedConn) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	ctx, cancel := context.WithTimeout(ctx, c.d)
	return boundedRow{row: c.inner.QueryRow(ctx, sql, args...), cancel: cancel}
}

type boundedRows struct {
	pgx.Rows
	cancel context.CancelFunc
}

func (r *boundedRows) Close() {
	r.Rows.Close()
	r.cancel()
}

type boundedRow struct {
	row    pgx.Row
	cancel context.CancelFunc
}

func (r boundedRow) Scan(dest ...any) error {
	defer r.cancel()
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
