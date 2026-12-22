package mvp

import (
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Each read uses a fresh store over the same caller-owned transaction.
// Missing later writes are deliberate interruption snapshots, not crash tests.
func TestXAUR2SQLWriteBoundaries(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		must := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		db, e := NewRollbackFixtureStore(tx, "bounds")
		must(e)
		at := fixedNow.Add(-6 * time.Hour)
		must(db.OpenSession(ctx, "s", at, "bounds"))
		in := Intent{IntentID: "i", ClientOrderID: "own", SessionID: "s", Symbol: "XAUUSDT", Side: SideLong, BaseQty: .014, ReferencePx: 3734.86, StopPrice: 3697.51, TakeProfit: 3790, CreatedUTC: at}
		check := func(stage string, first time.Time, known bool) {
			t.Helper()
			fresh, e := NewRollbackFixtureStore(tx, "bounds")
			must(e)
			s, e := fresh.Recover(ctx)
			must(e)
			if !s.Episode.Active || s.Episode.EpisodeID != "episode-i" || s.EpisodeClient != "own" || s.EpisodeSessionID != "s" || s.Episode.Known != known || !s.Episode.FirstProvenFillUTC.Equal(first) {
				t.Fatalf("%s: %+v", stage, s.Episode)
			}
			if !first.IsZero() {
				w, e := HoldingWindowFor(freshConfig(t), EpisodeAnchor{Active: true, Known: true, Symbol: in.Symbol, EpisodeID: "episode-i", FirstProvenFillUTC: s.Episode.FirstProvenFillUTC}, fixedNow)
				must(e)
				if !w.HoldingDeadlineUTC.Equal(first.Add(4*time.Hour)) || !w.CloseoutDue(fixedNow) {
					t.Fatal(stage, "reset deadline")
				}
			}
		}
		zero := time.Time{}
		must(db.CommitIntent(ctx, in))
		check("before send", zero, false)
		must(db.RecordSubmission(ctx, "i", "own", at))
		check("missing ack", zero, false)
		must(db.RecordUnknownAcknowledgement(ctx, "own", "transport error", at))
		check("unknown", zero, false)
		must(db.RecordAcknowledgement(ctx, "own", OrderAck{OrderID: 88, FilledBaseQty: .014, AvgPrice: 3734.86, Status: "FILLED"}, at))
		check("before schedule and fill", zero, false)
		first := at.Add(time.Second)
		f := VenueFill{TradeID: 99, OrderID: 88, Symbol: in.Symbol, Side: "BUY", Price: 3734.86, BaseQty: .009, CommissionAsset: "USDT", AtUTC: first}
		must(db.RecordFill(ctx, "s", f))
		check("before anchor and count", first, false)
		f.TradeID++
		f.AtUTC = first.Add(time.Minute)
		f.BaseQty = .005
		must(db.RecordFill(ctx, "s", f))
		check("later fill", first, false)
		anchored, ok, e := db.AnchorEpisodeFromFills(ctx, "episode-i", "s", 88, at)
		must(e)
		if !ok || !anchored.Equal(first) {
			t.Fatal("wrong fill")
		}
		check("count write missing", first, false)
		must(db.RecordEpisodeSettlements(ctx, "episode-i", 0, true, []time.Time{at.Add(8 * time.Hour)}, at))
		check("complete", first, true)
		// Force a conflict on the episode half. Roll back only the failed
		// subtransaction and prove that no intent escaped the failed statement.
		must(db.OpenEpisode(ctx, EpisodeRecord{EpisodeID: "episode-conflict", SessionID: "s", IntentID: "i", ClientOrderID: "own", OpenedUTC: at}))
		_, e = tx.Exec(ctx, "SAVEPOINT before_conflict")
		must(e)
		in.IntentID = "conflict"
		in.ClientOrderID = "conflict-entry"
		if db.CommitIntent(ctx, in) == nil {
			t.Fatal("missing conflict")
		}
		_, e = tx.Exec(ctx, "ROLLBACK TO SAVEPOINT before_conflict")
		must(e)
		exists, e := db.IntentExists(ctx, "conflict")
		must(e)
		if exists {
			t.Fatal("partial intent")
		}
	})
}

func TestXAUR2SQLOrphanRepairAndClose(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, e := NewRollbackFixtureStore(tx, "owner")
		if e != nil {
			t.Fatal(e)
		}
		l, e := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
		if e != nil {
			t.Fatal(e)
		}
		if e = l.Prepare(ctx, true); e != nil {
			t.Fatal(e)
		}
		r := l.Runtime
		if _, e = r.Step(ctx); e != nil {
			t.Fatal(e)
		}
		in := r.eng.PersistedIntent()
		if e = db.recordOrderEvent(ctx, "", "foreign-exit", "EXIT_ACK_UNKNOWN", "UNKNOWN", nil, nil, fixedNow); e != nil {
			t.Fatal(e)
		}
		r.run.db = db
		if e = r.Prepare(ctx, Prerequisites{}, Health{DatabaseAvailable: true, AIAvailable: true}); !errors.Is(e, ErrConfigInvalid) {
			t.Fatal(e)
		}
		stop, _ := protectionClientIDs(in)
		l.Venue.RemoveOrder(stop)
		rep, e := r.Step(ctx)
		if e != nil || rep.Action != "ENSURE_PROTECTION" || !r.eng.Exposure().Protection.Covers(in.BaseQty) || r.eng.CurrentGate().NewEntryAllowed {
			t.Fatalf("repair %v %s %s %v", e, rep.Action, rep.Detail, l.Venue.MutatingCalls())
		}
		r.episode.FirstProvenFillUTC = r.now().Add(-225 * time.Minute)
		rep, e = r.Step(ctx)
		if e != nil || rep.Action != "MANAGE" || r.eng.Exposure().FilledBaseQty != 0 {
			t.Fatalf("deadline %v %s %s %v", e, rep.Action, rep.Detail, l.Venue.MutatingCalls())
		}
		n := len(l.Venue.MutatingCalls())
		l.Venue.SeedPosition(SideShort, .05, 3734)
		rep, e = r.Step(ctx)
		if e != nil || rep.Action != "HANDOVER" || len(l.Venue.MutatingCalls()) != n || r.eng.CurrentGate().NewEntryAllowed {
			t.Fatal("unowned mutation or admission", rep.Action, e)
		}
	})
}

// Recreate the pre-atomic format using only inserts into the rollback fixture.
// The runtime must bind the exact parent even when a different operation is orphaned.
func TestXAUR2SQLRestoreLegacyGap(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		must := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		db, e := NewRollbackFixtureStore(tx, "legacy")
		must(e)
		l, e := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
		must(e)
		must(l.Prepare(ctx, true))
		_, e = l.Runtime.Step(ctx)
		must(e)
		in := l.Runtime.eng.PersistedIntent()
		order, ok, e := l.Venue.OrderByClientID(ctx, in.ClientOrderID)
		must(e)
		if !ok {
			t.Fatal("missing entry")
		}
		at := l.Runtime.now().Add(-5 * time.Hour)
		must(db.OpenSession(ctx, in.SessionID, at, "legacy"))
		_, e = tx.Exec(ctx, insertIntentSQL, in.IntentID, in.SessionID, in.ClientOrderID, in.Symbol, string(in.Side), in.QtyExact.String(), "3734.86", in.StopExact.String(), in.TakeProfitExact.String(), nil, at)
		must(e)
		must(db.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, in.ClientOrderID, OrderAck{OrderID: order.OrderID, Status: "FILLED", FilledBaseQty: in.BaseQty, AvgPrice: in.ReferencePx}, at))
		first := at.Add(time.Minute)
		must(db.RecordFill(ctx, in.SessionID, VenueFill{TradeID: 701, OrderID: order.OrderID, Symbol: in.Symbol, Side: "BUY", Price: in.ReferencePx, BaseQty: in.BaseQty, CommissionAsset: "USDT", AtUTC: first}))
		must(db.recordOrderEvent(ctx, "", "foreign-exit", "EXIT_ACK_UNKNOWN", "UNKNOWN", nil, nil, at))
		restart, e := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
		must(e)
		r := restart.Runtime
		r.eng.venue = l.Venue
		r.run.db = db
		if e = r.Prepare(ctx, Prerequisites{}, Health{DatabaseAvailable: true, AIAvailable: true}); !errors.Is(e, ErrConfigInvalid) {
			t.Fatal(e)
		}
		saved := r.eng.PersistedIntent()
		if saved.StopExact.String() != in.StopExact.String() || saved.QtyExact.String() != in.QtyExact.String() || saved.TakeProfitExact.String() != in.TakeProfitExact.String() {
			t.Fatal("lost wire decimals")
		}
		if !r.episode.FirstProvenFillUTC.Equal(first) || r.episodeSettlementsKnown || r.eng.CurrentGate().NewEntryAllowed {
			t.Fatal(r.episode)
		}
		stop, _ := protectionClientIDs(in)
		l.Venue.RemoveOrder(stop)
		repair, e := r.Step(ctx)
		must(e)
		if repair.Action != "ENSURE_PROTECTION" || !r.eng.Exposure().Protection.Covers(in.BaseQty) {
			t.Fatal("restart protection", repair.Action, repair.Detail)
		}
		rep, e := r.Step(ctx)
		must(e)
		if rep.Action != "MANAGE" || r.eng.Exposure().FilledBaseQty != 0 {
			t.Fatal(rep.Action, rep.Detail)
		}
		s, e := db.Recover(ctx)
		if !errors.Is(e, ErrConfigInvalid) || s.missingEpisode || !s.Episode.FirstProvenFillUTC.Equal(first) {
			t.Fatal(e, s.Episode)
		}
	})
}
