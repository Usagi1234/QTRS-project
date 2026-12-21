// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r3 → r4.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r3-review/independent_sql_r3_test.go
//   SHA-256 34ea88fb7b5a89a389a4d85c0620de4e7ae9e34a54b0feaf6eccc8281f20d6a6
// described in DEMO_MVP_001_R3_INDEPENDENT_REVIEW.md
//   SHA-256 421bf923b2c6cc8eaa396cf0b622aca67bc9f4a22dc8c8ee64effe716796f1a0
// The properties in this file that FAILED against frozen r3 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment; only gofmt was applied. Do not weaken them.

package mvp

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"testing"
	"time"
)

func TestIndependentR3SQLConnectionInsideOuterTxCannotCommitIntent(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		s, err := NewPGStore(tx.Conn(), "r3-review")
		if err != nil {
			t.Fatal(err)
		}
		s.WithOperationTimeout(100 * time.Millisecond)
		in := Intent{IntentID: "r3-negative", ClientOrderID: "r3-no-send", SessionID: "nonexistent", Symbol: "BTCUSDT", Side: SideLong, BaseQty: .002, ReferencePx: 100000, StopPrice: 99500, TakeProfit: 100750, CreatedUTC: fixedNow}
		err = s.CommitIntent(ctx, in)
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "25001" || ClassifyCommit(err) != CommitRejected {
			t.Fatalf("outer transaction was not rejected: %v", err)
		}
		if tx.Conn().PgConn().TxStatus() != 'T' {
			t.Fatal("outer transaction was modified")
		}
		t.Log("bounded *pgx.Conn inside outer transaction refused before any intent INSERT or nested transaction")
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != before {
		t.Fatal("baseline changed")
	}
}

func TestIndependentR3SQLRecoveryPreservesEveryOperationFamilyAndLatch(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		s, err := NewRollbackFixtureStore(tx, "r3-review")
		if err != nil {
			t.Fatal(err)
		}
		at := time.Date(1998, 2, 3, 4, 5, 6, 0, time.UTC)
		if err = s.OpenSession(ctx, "r3-families", at, ""); err != nil {
			t.Fatal(err)
		}
		in := Intent{IntentID: "r3-intent", ClientOrderID: "r3-entry", SessionID: "r3-families", Symbol: "BTCUSDT", Side: SideLong, BaseQty: .002, ReferencePx: 100000, StopPrice: 99500, TakeProfit: 100750, CreatedUTC: at}
		if err = s.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err = s.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, at); err != nil {
			t.Fatal(err)
		}
		if err = s.RecordAcknowledgement(ctx, in.ClientOrderID, OrderAck{OrderID: 1, ClientOrderID: in.ClientOrderID, Status: "FILLED", FilledBaseQty: .002, AvgPrice: 100000}, at); err != nil {
			t.Fatal(err)
		}
		for _, op := range []string{OpExit, OpProtection, OpCancel} {
			id := "r3-" + op
			if err = s.recordOrderEvent(ctx, in.IntentID, id, op+"_SUBMITTED", "", nil, nil, at); err != nil {
				t.Fatal(err)
			}
			if err = s.recordOrderEvent(ctx, in.IntentID, id, op+"_ACK_UNKNOWN", "UNKNOWN", nil, nil, at); err != nil {
				t.Fatal(err)
			}
		}
		if err = s.RecordLatch(ctx, in.IntentID, LatchExit, "LATCHED|LONG|0.00200000", at); err != nil {
			t.Fatal(err)
		}
		state, err := s.Recover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		found := map[string]bool{}
		for _, u := range state.UnresolvedIntents {
			found[u.Operation] = u.UnknownAck && u.ClientOrderID == "r3-"+u.Operation
		}
		for _, op := range []string{OpExit, OpProtection, OpCancel} {
			if !found[op] {
				t.Fatalf("lost recovery family %s: %+v", op, state.UnresolvedIntents)
			}
		}
		if len(state.Latches) != 1 || state.Latches[0].Fingerprint != "LONG|0.00200000" {
			t.Fatalf("lost latch: %+v", state.Latches)
		}
		t.Logf("unresolved=%d families=%v latches=%d; SQL read-back inside rollback, not committed crash evidence", len(state.UnresolvedIntents), found, len(state.Latches))
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != before {
		t.Fatal("baseline changed")
	}
}

func TestIndependentR3SQLFinalState(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	hash := r2VerifyBaseline(t, ctx, pool)
	b := readBaseline(ctx, t, pool)
	if b.Tables != 18 {
		t.Fatal("table count changed")
	}
	t.Logf("final baseline hashes=%s migrations=4 identities=6 tables=18 demo=0", hash)
	_ = context.Background()
}
