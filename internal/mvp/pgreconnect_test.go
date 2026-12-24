package mvp

import (
	"context"
	"errors"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgproto3"
)

// fakePG answers every simple query with an empty success.
func fakePG(t *testing.T) (dial func(context.Context) (*pgx.Conn, error), drop func(), down *atomic.Bool) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var last atomic.Value
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go servePG(nc, &last)
		}
	}()
	down = &atomic.Bool{}
	dial = func(ctx context.Context) (*pgx.Conn, error) {
		if down.Load() {
			return nil, errors.New("down")
		}
		cfg, err := pgx.ParseConfig("postgres://u@" + ln.Addr().String() + "/d?sslmode=disable")
		if err != nil {
			return nil, err
		}
		cfg.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
		return pgx.ConnectConfig(ctx, cfg)
	}
	return dial, func() { _ = last.Load().(net.Conn).Close() }, down
}

func servePG(nc net.Conn, last *atomic.Value) {
	defer nc.Close()
	b := pgproto3.NewBackend(nc, nc)
	// pgx also opens short cancel-request connections; those are not sessions.
	m, err := b.ReceiveStartupMessage()
	if _, ok := m.(*pgproto3.StartupMessage); err != nil || !ok {
		return
	}
	last.Store(nc)
	b.Send(&pgproto3.AuthenticationOk{})
	b.Send(&pgproto3.ParameterStatus{Name: "standard_conforming_strings", Value: "on"})
	b.Send(&pgproto3.ParameterStatus{Name: "client_encoding", Value: "UTF8"})
	b.Send(&pgproto3.ReadyForQuery{TxStatus: 'I'})
	if b.Flush() != nil {
		return
	}
	tx := byte('I')
	for {
		m, err := b.Receive()
		if err != nil {
			return
		}
		q, ok := m.(*pgproto3.Query)
		if !ok {
			return
		}
		switch q.String {
		case "begin":
			tx = 'T'
		case "commit", "rollback":
			tx = 'I'
		}
		b.Send(&pgproto3.CommandComplete{CommandTag: []byte("INSERT 0 1")})
		b.Send(&pgproto3.ReadyForQuery{TxStatus: tx})
		if b.Flush() != nil {
			return
		}
	}
}

func TestALostRecordingConnectionIsReopenedForTheNextOperation(t *testing.T) {
	ctx := context.Background()
	dial, drop, down := fakePG(t)
	r, err := NewReconnectingConn(ctx, dial, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewPGStore(r, "v")
	if err != nil {
		t.Fatal(err)
	}
	store = store.WithOperationTimeout(DefaultSQLOperationTimeout)
	if !store.Durable() {
		t.Fatal("the reconnecting connection must still commit its own transactions")
	}
	if err := store.exec(ctx, "insert"); err != nil {
		t.Fatal(err)
	}
	drop()
	if err := store.exec(ctx, "insert"); !errors.Is(err, ErrRecorderUnavailable) {
		t.Fatalf("a lost write must be reported, never hidden: %v", err)
	}
	if err := store.exec(ctx, "insert"); err != nil {
		t.Fatalf("the next operation must have a new connection: %v", err)
	}

	// Lost in the middle of a transaction: the next one starts clean.
	tx, err := store.db.(txBeginner).Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	drop()
	if _, err := tx.Exec(ctx, "insert"); err == nil {
		t.Fatal("the dropped transaction must fail")
	}
	_ = tx.Rollback(ctx)
	r.retryAt = time.Time{}
	if err := store.commitOwn(ctx, "insert"); err != nil {
		t.Fatalf("commit after a reconnect: %v", err)
	}

	// Dropped while idle: noticed before a record is lost.
	drop()
	r.usedAt, r.retryAt = time.Now().Add(-time.Minute), time.Time{}
	if err := store.exec(ctx, "insert"); err != nil {
		t.Fatalf("an idle drop must cost no record: %v", err)
	}

	// Unreachable: attempts are spaced, and it recovers afterwards.
	drop()
	down.Store(true)
	r.retryAt = time.Time{}
	_ = store.exec(ctx, "insert")
	for i := 0; i < 2; i++ {
		if err := store.exec(ctx, "insert"); !errors.Is(err, ErrRecorderUnavailable) {
			t.Fatalf("%v", err)
		}
	}
	down.Store(false)
	if err := store.exec(ctx, "insert"); err == nil {
		t.Fatal("a new attempt must wait for the pause")
	}
	r.retryAt = time.Time{}
	if err := store.exec(ctx, "insert"); err != nil {
		t.Fatal(err)
	}
}
