// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r2 → r3.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r2-review/r2_sql_properties_test.go
//   SHA-256 43ae0de38d17fa1f504801bf97bb9229c31438c1b6f241fed0ef8f25360780a7
// described in DEMO_MVP_001_R2_FINAL_REVIEW.md
//   SHA-256 10f86d001f1ffbe4317eb90ea5443c5c1afc00f892b0f623cb4811bd39809131
// All properties in this file FAILED against frozen r2. Bodies, inputs and
// assertions are byte-identical to the source after this comment; only
// gofmt was applied. Do not weaken them.

package mvp

import (
	"context"
	"crypto/sha256"
	"fmt"
	"github.com/jackc/pgx/v5"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func r2VerifyBaseline(t *testing.T, ctx context.Context, db PGConn) string {
	t.Helper()
	readBaseline(ctx, t, db)
	files, err := filepath.Glob("../../migrations/sql/*.sql")
	if err != nil || len(files) != 4 {
		t.Fatal("wrong migrations")
	}
	for _, p := range files {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		sum := fmt.Sprintf("%x", sha256.Sum256(raw))
		var got string
		if err = db.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version=$1`, filepath.Base(p)).Scan(&got); err != nil || got != sum {
			t.Fatal("applied migration checksum differs")
		}
		if filepath.Base(p) == "0004_market_data.sql" && sum != "fc6c4803dd361a097b7f6148c78109280f9a1db6144bb27237e5b3379475bdf0" {
			t.Fatal("immutable0004 changed")
		}
	}
	var a, c string
	if err = db.QueryRow(ctx, `SELECT md5(coalesce(string_agg(to_jsonb(t)::text,'' ORDER BY to_jsonb(t)::text),'')) FROM market_series t`).Scan(&a); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow(ctx, `SELECT md5(coalesce(string_agg(to_jsonb(t)::text,'' ORDER BY to_jsonb(t)::text),'')) FROM schema_migrations t`).Scan(&c); err != nil {
		t.Fatal(err)
	}
	return a + "/" + c
}
func TestR2SQLIntentDurabilityBoundary(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}
		l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := NewRuntime(RuntimeOptions{Config: l.Runtime.cfg, REST: l.Bars, Observe: l.Runtime.observe, Registry: loopbackRegistry(l.Runtime.cfg, ActionLong, false), Venue: l.Venue, Recorder: db, Quotes: l.Quotes, Now: l.Runtime.now})
		if err != nil {
			t.Fatal(err)
		}
		l.Runtime = rt
		if err = l.Prepare(ctx, true); err != nil {
			t.Fatal(err)
		}
		rep, err := rt.Step(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("action=%s txStatus=%c durable=%v venueCalls=%v", rep.Action, tx.Conn().PgConn().TxStatus(), rt.eng.DurableRecording(), len(l.Venue.MutatingCalls()))
		if tx.Conn().PgConn().TxStatus() == 'T' && rt.eng.DurableRecording() && len(l.Venue.MutatingCalls()) > 0 {
			t.Error("production repository claims durable and engine sends while intent exists only inside uncommitted transaction")
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != before {
		t.Fatal("baseline content changed")
	}
	t.Log("baseline hashes and counts unchanged after rollback")
}
func TestR2SQLUnknownExitMustSurviveRecovery(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}
		at := time.Date(1999, 1, 1, 0, 0, 0, 0, time.UTC)
		if err = db.OpenSession(ctx, "review-r2-recovery", at, "review-only"); err != nil {
			t.Fatal(err)
		}
		in := Intent{IntentID: "review-r2-intent", ClientOrderID: "review-r2-entry", SessionID: "review-r2-recovery", Symbol: "BTCUSDT", Side: SideLong, BaseQty: .001, ReferencePx: 100000, StopPrice: 99500, TakeProfit: 100750, CreatedUTC: at}
		if err = db.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err = db.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, at); err != nil {
			t.Fatal(err)
		}
		if err = db.RecordAcknowledgement(ctx, in.ClientOrderID, OrderAck{ClientOrderID: in.ClientOrderID, OrderID: 1, Status: "FILLED", FilledBaseQty: .001, AvgPrice: 100000}, at); err != nil {
			t.Fatal(err)
		}
		if err = db.recordOrderEvent(ctx, in.IntentID, "review-r2-exit", "EXIT_SUBMITTED", "", nil, nil, at); err != nil {
			t.Fatal(err)
		}
		if err = db.recordOrderEvent(ctx, in.IntentID, "review-r2-exit", "EXIT_ACK_UNKNOWN", "UNKNOWN", nil, nil, at); err != nil {
			t.Fatal(err)
		}
		s, err := db.Recover(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("unresolved returned=%d after known entry + unknown exit", len(s.UnresolvedIntents))
		found := false
		for _, u := range s.UnresolvedIntents {
			if u.ClientOrderID == "review-r2-exit" {
				found = true
			}
		}
		if !found {
			t.Error("recovery loses persisted UNKNOWN exit identity; new DemoVenue.pendingExit starts empty")
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != before {
		t.Fatal("baseline content changed")
	}
	t.Log("baseline hashes and counts unchanged after rollback")
}
func TestR2SQLFinalState(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	hash := r2VerifyBaseline(t, ctx, pool)
	t.Logf("final baseline hashes=%s;4 migrations6 identities18tables0demo tables", hash)
}
