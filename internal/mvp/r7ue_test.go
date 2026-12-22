package mvp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"strings"
	"testing"
	"time"

	"qtrs/internal/demo"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TESTS FOR R7UE-01 AND R7UE-02.
//
// R7UE-01: an UNKNOWN entry resolved by a proven-absent history lookup plus a
// complete flat reconciliation used to release the slot to FREE in memory
// only, with the proof recorded nowhere. R7UE-02: the startup settlement of a
// genuinely-never-sent intent computed "no wire attempt" from an in-process
// EXT-001 trial counter that is absent outside a trial, so an ordinary
// session's identity that the durable book shows WAS submitted could still
// reach a false RESOLVED_ABSENT_NO_WIRE record.
//
// These reuse the existing production-shaped fixtures: the DemoVenue fakes
// from venue_demo_test.go (no SimVenue special case anywhere in the paths
// under test) and the disposable-database harness from pgstore_db_test.go.

// --- R7UE-01: ResolveUnknownEntry against a real (non-Sim) venue ----------

func demoEngineAmbiguous(t *testing.T, reader *fakeDemoReader, orderer *fakeDemoOrderer,
	store *MemoryStore) (*Engine, string) {
	t.Helper()
	cfg, snap, _, acc, pre, h := readyState(t)
	venue := demoVenue(t, reader, orderer)
	if store == nil {
		store = NewMemoryStore()
	}
	now := fixedNow
	eng, err := NewEngine(cfg, venue, store, func() time.Time { return now })
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.SetPrerequisites(pre)
	eng.SetAccounting(acc)
	eng.SetSnapshot(snap)
	h.ControlState = ControlStarted
	eng.SetHealth(h)
	const clientID = "entry-r7ue-1"
	const intentID = "intent-r7ue-1"
	// R7UE-01A: RecordResolvedNotFoundFlat now validates that intentID is
	// the SAME pair committed for clientID, so the committed intent must
	// exist here too, exactly as it would in production before the slot
	// ever becomes AMBIGUOUS.
	if err := store.CommitIntent(context.Background(), Intent{IntentID: intentID, ClientOrderID: clientID}); err != nil {
		t.Fatalf("CommitIntent: %v", err)
	}
	// The slot is put directly into AMBIGUOUS, as it would be after a real
	// send whose acknowledgement came back UNKNOWN: this is the state
	// ResolveUnknownEntry is written to resolve, without re-deriving it
	// through a whole send.
	eng.exposure = Exposure{State: SlotAmbiguous, Side: SideLong, ClientID: clientID,
		IntentID: intentID}
	return eng, clientID
}

func TestR7UE01DemoVenueProvenAbsentFlatRecordsDurablyBeforeRelease(t *testing.T) {
	reader := &fakeDemoReader{} // flat: no positions, no open orders of any kind
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{}, false, nil // the venue's own history: not found
	}}
	store := NewMemoryStore()
	eng, clientID := demoEngineAmbiguous(t, reader, orderer, store)

	r, err := eng.ResolveUnknownEntry(context.Background(), clientID)
	if err != nil {
		t.Fatalf("ResolveUnknownEntry: %v", err)
	}
	if st := eng.Exposure().State; st != SlotFree {
		t.Fatalf("a proven-absent, proven-flat send releases the slot, got %s", st)
	}
	if len(store.ResolvedNotFoundFlat) != 1 || store.ResolvedNotFoundFlat[0] != "intent-r7ue-1/"+clientID {
		t.Fatalf("the resolution must be durably recorded BEFORE the release, got %v",
			store.ResolvedNotFoundFlat)
	}
	if !r.FlatProven {
		t.Fatal("the reconciliation backing the release must itself prove flat")
	}
}

func TestR7UE01DBFailureBlocksReleaseAndKeepsSlotAmbiguous(t *testing.T) {
	reader := &fakeDemoReader{}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{}, false, nil
	}}
	store := NewMemoryStore()
	store.FailResolveNotFoundFlat = errors.New("the recorder is unreachable")
	eng, clientID := demoEngineAmbiguous(t, reader, orderer, store)

	_, err := eng.ResolveUnknownEntry(context.Background(), clientID)
	if !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck when the durable write fails, got %v", err)
	}
	if st := eng.Exposure().State; st != SlotAmbiguous {
		t.Fatalf("a write failure must never release the slot, got %s", st)
	}
	if len(store.ResolvedNotFoundFlat) != 0 {
		t.Fatalf("a failed write must not be recorded as if it had succeeded, got %v",
			store.ResolvedNotFoundFlat)
	}
}

func TestR7UE01TransportErrorOnTheRealVenueHoldsTheSlot(t *testing.T) {
	reader := &fakeDemoReader{}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{}, false, errors.New("the venue connection reset")
	}}
	store := NewMemoryStore()
	eng, clientID := demoEngineAmbiguous(t, reader, orderer, store)

	_, err := eng.ResolveUnknownEntry(context.Background(), clientID)
	if !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck for an unresolved lookup, got %v", err)
	}
	if st := eng.Exposure().State; st != SlotAmbiguous {
		t.Fatalf("an unresolved lookup must never release the slot, got %s", st)
	}
	if len(store.ResolvedNotFoundFlat) != 0 {
		t.Fatal("nothing is recorded when the lookup itself is inconclusive")
	}
}

func TestR7UE01NonzeroExposureIsNeverReleasedAsFree(t *testing.T) {
	reader := &fakeDemoReader{positions: []demo.Position{{Symbol: "XAUUSDT", PositionAmt: "0.014"}}}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{}, false, nil
	}}
	store := NewMemoryStore()
	eng, clientID := demoEngineAmbiguous(t, reader, orderer, store)

	r, err := eng.ResolveUnknownEntry(context.Background(), clientID)
	if err == nil && r.Position.BaseQty == 0 {
		t.Fatal("a nonzero venue position must not be reconciled away to nothing")
	}
	if st := eng.Exposure().State; st == SlotFree {
		t.Fatalf("a nonzero position must never resolve to FREE, got %s", st)
	}
	if len(store.ResolvedNotFoundFlat) != 0 {
		t.Fatal("a not-found+flat settlement must never be recorded against a nonzero position")
	}
}

func TestR7UE01ReplayAfterResolutionIsANoOp(t *testing.T) {
	reader := &fakeDemoReader{}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{}, false, nil
	}}
	store := NewMemoryStore()
	eng, clientID := demoEngineAmbiguous(t, reader, orderer, store)

	if _, err := eng.ResolveUnknownEntry(context.Background(), clientID); err != nil {
		t.Fatalf("first resolution: %v", err)
	}
	// A restart (or any repeat) finding the same identity already resolved
	// must never double-record it: the slot is no longer AMBIGUOUS, so a
	// second resolution attempt is refused up front, exactly as any other
	// non-ambiguous slot is.
	if _, err := eng.ResolveUnknownEntry(context.Background(), clientID); err == nil {
		t.Fatal("resolving an already-resolved (no longer ambiguous) slot must be refused")
	}
	if len(store.ResolvedNotFoundFlat) != 1 {
		t.Fatalf("the durable record must appear exactly once, got %v", store.ResolvedNotFoundFlat)
	}
}

// --- R7UE-02: startup settlement must never infer "no wire" from a missing
// trial when the durable book itself shows a submission ------------------

func TestR7UE02StandaloneSubmittedUnknownCannotBecomeNoWire(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	baseline := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		store, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}
		id := "review-r7ue-02"
		at := loopbackAt.Add(-time.Minute)
		in := Intent{SessionID: id, IntentID: id + "-intent", ClientOrderID: id + "-client",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980,
			TakeProfit: 4040, CreatedUTC: at}
		if err := store.OpenSession(ctx, id, at, "review-only"); err != nil {
			t.Fatal(err)
		}
		if err := store.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		// A real wire attempt happened, exactly like the stuck production
		// session: ENTRY_SUBMITTED is durably recorded, and no acknowledgement
		// ever followed (the UNKNOWN case this whole mechanism exists for).
		if err := store.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, at); err != nil {
			t.Fatal(err)
		}

		// A standalone restart, outside any EXT-001 trial: r.ctl.trial is nil,
		// exactly like every ordinary production session.
		rt := &Runtime{ctl: &Controller{}, now: func() time.Time { return at.Add(time.Hour) }}
		u := UnresolvedIntent{Symbol: in.Symbol, IntentID: in.IntentID, ClientOrderID: in.ClientOrderID,
			SessionID: id, Side: in.Side, BaseQty: in.BaseQty, StopPrice: in.StopPrice,
			TakeProfit: in.TakeProfit, ReferencePx: in.ReferencePx, CreatedUTC: in.CreatedUTC}

		settled, serr := rt.settleAbsentEntry(ctx, store, u)
		trail, terr := store.EntryTrail(ctx, in.ClientOrderID)
		if terr != nil {
			t.Fatal(terr)
		}
		t.Logf("settled=%v err=%v unresolved=%v statuses=%v", settled, serr, trail.Unresolved,
			trail.Statuses)
		if settled {
			t.Fatal("an identity the durable book shows was actually submitted must never be settled " +
				"as absent, trial or no trial")
		}
		if !trail.Unresolved {
			t.Fatal("the identity must stay unresolved: it is genuinely ambiguous, not settled")
		}
		for _, s := range trail.Statuses {
			if len(s) >= len("RESOLVED_ABSENT_NO_WIRE") && s[:len("RESOLVED_ABSENT_NO_WIRE")] ==
				"RESOLVED_ABSENT_NO_WIRE" {
				t.Fatalf("a false RESOLVED_ABSENT_NO_WIRE record was written: %v", trail.Statuses)
			}
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != baseline {
		t.Fatal("baseline changed")
	}
}

// --- composed restart: the actual lifecycle wiring in finalizeIfDue -------

// r7ueWriteOrderSpy records the sequence number of the two writes whose
// relative order the composed test below must prove: the durable
// not-found+flat settlement, and the session's own close. Every other
// statement is passed straight through to the real (rolled-back) transaction.
type r7ueWriteOrderSpy struct {
	PGConn
	n               int
	settleSeq       int
	sessionCloseSeq int
}

func (s *r7ueWriteOrderSpy) Exec(ctx context.Context, q string, a ...any) (pgconn.CommandTag, error) {
	s.n++
	switch {
	case strings.Contains(q, "INSERT INTO demo_order_events") && len(a) > 3:
		if status, ok := a[3].(string); ok && strings.HasPrefix(status, "RESOLVED_NOT_FOUND_CURRENT_FLAT") &&
			s.settleSeq == 0 {
			s.settleSeq = s.n
		}
	case strings.Contains(q, "UPDATE demo_sessions") && strings.Contains(q, "ended_at_utc"):
		if s.sessionCloseSeq == 0 {
			s.sessionCloseSeq = s.n
		}
	}
	return s.PGConn.Exec(ctx, q, a...)
}

// TestR7UEComposedRestartResolvesAmbiguousEntryAndClosesExpiredSession proves
// the actual lifecycle wiring in finalizeIfDue end to end: a plain restart
// (Prepare with no /start) of a session that is already expired and still
// holds a genuinely-submitted, acknowledgement-UNKNOWN entry recovers the
// SAME session identity and original start time (no new session, no
// reanchor), leaves the entry AMBIGUOUS (R7UE-02: a missing EXT-001 trial
// must not fabricate "no wire"), and then one ordinary Step resolves it
// against a real (non-Sim) DemoVenue proving not-found-and-flat, records
// that resolution durably BEFORE closing the session (R7UE-01), closes the
// session, and sends zero orders throughout.
func TestR7UEComposedRestartResolvesAmbiguousEntryAndClosesExpiredSession(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	baseline := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		const sessionID = "review-r7ue-composed"
		originalStart := loopbackAt.Add(-3 * time.Hour)
		const clientID = sessionID + "-entry"
		const intentID = sessionID + "-intent"

		seed, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}
		if err := seed.OpenSession(ctx, sessionID, originalStart, "review-only"); err != nil {
			t.Fatal(err)
		}
		in := Intent{SessionID: sessionID, IntentID: intentID, ClientOrderID: clientID, Symbol: "XAUUSDT",
			Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980, TakeProfit: 4040,
			CreatedUTC: originalStart}
		if err := seed.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		// A real wire attempt happened, and no acknowledgement ever followed:
		// exactly the stuck production session under review.
		if err := seed.RecordSubmission(ctx, intentID, clientID, originalStart); err != nil {
			t.Fatal(err)
		}
		if err := seed.RecordUnknownAcknowledgement(ctx, clientID, "transport error", originalStart); err != nil {
			t.Fatal(err)
		}

		spy := &r7ueWriteOrderSpy{PGConn: tx}
		recDB, err := NewPGStore(spy, "review-only")
		if err != nil {
			t.Fatal(err)
		}

		restartAt := originalStart.Add(3*time.Hour + time.Minute) // past the session's own expiry
		l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, restartAt)
		if err != nil {
			t.Fatal(err)
		}
		reader := &fakeDemoReader{} // flat: no positions, no open orders of any kind
		orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
			return demo.OrderReport{}, false, nil // the venue's own history: not found
		}}
		venue := demoVenue(t, reader, orderer)
		rt, err := NewRuntime(RuntimeOptions{Config: l.Runtime.cfg, REST: l.Bars, Observe: l.Runtime.observe,
			Registry: loopbackRegistry(l.Runtime.cfg, ActionLong, false), Venue: venue, Recorder: recDB,
			Quotes: l.Quotes, Now: l.Runtime.now})
		if err != nil {
			t.Fatal(err)
		}
		l.Runtime = rt

		// A plain restart: Prepare only, no /start command at all.
		if err := l.Prepare(ctx, false); err != nil {
			t.Fatal(err)
		}

		acc := rt.eng.Accounting()
		if acc.SessionID != sessionID || !acc.SessionStartUTC.Equal(originalStart) {
			t.Fatalf("a restart must recover the SAME session and its original start, got id=%q start=%s",
				acc.SessionID, acc.SessionStartUTC)
		}
		if st := rt.eng.Exposure().State; st != SlotAmbiguous {
			t.Fatalf("a genuinely submitted, ack-unknown entry must come back AMBIGUOUS on restart, got %s",
				st)
		}

		if _, err := rt.Step(ctx); err != nil {
			t.Fatal(err)
		}

		if n := len(orderer.Placed); n != 0 {
			t.Fatalf("an expired-session maintenance cycle must never send an order, placed=%d", n)
		}
		if spy.settleSeq == 0 {
			t.Fatal("the not-found+flat resolution was never durably recorded")
		}
		if spy.sessionCloseSeq == 0 {
			t.Fatal("the session was never durably closed")
		}
		if spy.settleSeq >= spy.sessionCloseSeq {
			t.Fatalf("the resolution must be committed BEFORE the session close, settle=%d close=%d",
				spy.settleSeq, spy.sessionCloseSeq)
		}
		if st := rt.eng.Exposure().State; st != SlotFree {
			t.Fatalf("the ambiguous entry must resolve to FREE once proven absent and flat, got %s", st)
		}

		var endedAt *time.Time
		if err := tx.QueryRow(ctx, `SELECT ended_at_utc FROM demo_sessions WHERE session_id = $1`,
			sessionID).Scan(&endedAt); err != nil {
			t.Fatal(err)
		}
		if endedAt == nil {
			t.Fatal("the expired session must be durably closed once the ambiguous entry resolves")
		}

		trail, err := seed.EntryTrail(ctx, clientID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, s := range trail.Statuses {
			if strings.HasPrefix(s, "RESOLVED_NOT_FOUND_CURRENT_FLAT|") {
				found = true
			}
		}
		if !found {
			t.Fatalf("the resolution must be recorded in the production vocabulary, got %v",
				trail.Statuses)
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != baseline {
		t.Fatal("baseline changed")
	}
}

// TestR7UEComposedRestartDBFailureOnLookupLeavesSessionNotClosed is the
// negative control: when the venue's own history lookup cannot be read, the
// maintenance cycle must neither fabricate a resolution nor close the
// session, and must record the failure truthfully rather than claiming the
// session is closed or flat.
func TestR7UEComposedRestartDBFailureOnLookupLeavesSessionNotClosed(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	baseline := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		const sessionID = "review-r7ue-composed-negative"
		originalStart := loopbackAt.Add(-3 * time.Hour)
		const clientID = sessionID + "-entry"
		const intentID = sessionID + "-intent"

		seed, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}
		if err := seed.OpenSession(ctx, sessionID, originalStart, "review-only"); err != nil {
			t.Fatal(err)
		}
		in := Intent{SessionID: sessionID, IntentID: intentID, ClientOrderID: clientID, Symbol: "XAUUSDT",
			Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980, TakeProfit: 4040,
			CreatedUTC: originalStart}
		if err := seed.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		if err := seed.RecordSubmission(ctx, intentID, clientID, originalStart); err != nil {
			t.Fatal(err)
		}
		if err := seed.RecordUnknownAcknowledgement(ctx, clientID, "transport error", originalStart); err != nil {
			t.Fatal(err)
		}

		recDB, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}

		restartAt := originalStart.Add(3*time.Hour + time.Minute)
		l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, restartAt)
		if err != nil {
			t.Fatal(err)
		}
		reader := &fakeDemoReader{}
		// The venue's own history lookup fails outright: a transport error,
		// not a proof of absence.
		orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
			return demo.OrderReport{}, false, errors.New("the venue connection reset")
		}}
		venue := demoVenue(t, reader, orderer)
		rt, err := NewRuntime(RuntimeOptions{Config: l.Runtime.cfg, REST: l.Bars, Observe: l.Runtime.observe,
			Registry: loopbackRegistry(l.Runtime.cfg, ActionLong, false), Venue: venue, Recorder: recDB,
			Quotes: l.Quotes, Now: l.Runtime.now})
		if err != nil {
			t.Fatal(err)
		}
		l.Runtime = rt

		if err := l.Prepare(ctx, false); err != nil {
			t.Fatal(err)
		}
		if st := rt.eng.Exposure().State; st != SlotAmbiguous {
			t.Fatalf("want AMBIGUOUS on restart before the failing lookup is even tried, got %s", st)
		}

		if _, err := rt.Step(ctx); err != nil {
			t.Fatal(err)
		}

		if n := len(orderer.Placed); n != 0 {
			t.Fatalf("a failed-lookup cycle must never send an order, placed=%d", n)
		}
		if st := rt.eng.Exposure().State; st != SlotAmbiguous {
			t.Fatalf("a failed lookup must leave the slot AMBIGUOUS, not resolve it, got %s", st)
		}

		var endedAt *time.Time
		if err := tx.QueryRow(ctx, `SELECT ended_at_utc FROM demo_sessions WHERE session_id = $1`,
			sessionID).Scan(&endedAt); err != nil {
			t.Fatal(err)
		}
		if endedAt != nil {
			t.Fatal("a session must never be closed while its entry is genuinely unresolved")
		}
		trail, err := seed.EntryTrail(ctx, clientID)
		if err != nil {
			t.Fatal(err)
		}
		if !trail.Unresolved {
			t.Fatal("the identity must stay unresolved: nothing was proven, so nothing was settled")
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != baseline {
		t.Fatal("baseline changed")
	}
}

// --- R7UE-01A: RecordResolvedNotFoundFlat must validate the committed PAIR,
// not just that some intent exists for the client order id --------------

// TestR7UE01AMemoryStoreRejectsMismatchedIntentPair proves the fast,
// non-SQL MemoryStore sibling fails closed on a mismatched pair, mirroring
// the PGStore fix below so the two implementations stay consistent.
func TestR7UE01AMemoryStoreRejectsMismatchedIntentPair(t *testing.T) {
	store := NewMemoryStore()
	if err := store.CommitIntent(context.Background(), Intent{IntentID: "intent-A", ClientOrderID: "client-A"}); err != nil {
		t.Fatal(err)
	}
	if err := store.CommitIntent(context.Background(), Intent{IntentID: "intent-B", ClientOrderID: "client-B"}); err != nil {
		t.Fatal(err)
	}
	// intent-B is real, but it is NOT the intent committed for client-A.
	err := store.RecordResolvedNotFoundFlat(context.Background(), "intent-B", "client-A", 0, 0, fixedNow)
	if !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck for a mismatched pair, got %v", err)
	}
	if len(store.ResolvedNotFoundFlat) != 0 {
		t.Fatalf("a mismatched pair must record nothing, got %v", store.ResolvedNotFoundFlat)
	}
	// The correct pair still works.
	if err := store.RecordResolvedNotFoundFlat(context.Background(), "intent-A", "client-A", 0, 0, fixedNow); err != nil {
		t.Fatalf("a correctly matched pair must still succeed: %v", err)
	}
	if len(store.ResolvedNotFoundFlat) != 1 {
		t.Fatalf("want exactly one recorded resolution, got %v", store.ResolvedNotFoundFlat)
	}
}

// TestR7UE01APGStoreRejectsMismatchedIntentPair is the Reviewer-identified
// regression: OTHER-INTENT is a real, committed intent, but it is not the
// one committed for THIS client order id, so it must be rejected even
// though EntryTrail(clientOrderID) alone would see a committed intent and
// an unresolved identity.
func TestR7UE01APGStoreRejectsMismatchedIntentPair(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	baseline := r2VerifyBaseline(t, ctx, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		const sessionID = "review-r7ue-01a"
		at := loopbackAt.Add(-time.Minute)
		store, err := NewPGStore(tx, "review-only")
		if err != nil {
			t.Fatal(err)
		}
		if err := store.OpenSession(ctx, sessionID, at, "review-only"); err != nil {
			t.Fatal(err)
		}
		// The identity under resolution.
		target := Intent{SessionID: sessionID, IntentID: "r7ue-01a-intent", ClientOrderID: "r7ue-01a-client",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980,
			TakeProfit: 4040, CreatedUTC: at}
		if err := store.CommitIntent(ctx, target); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordUnknownAcknowledgement(ctx, target.ClientOrderID, "transport error", at); err != nil {
			t.Fatal(err)
		}
		// A SEPARATE, genuinely-existing intent that has nothing to do with
		// the identity above.
		other := Intent{SessionID: sessionID, IntentID: "r7ue-01a-other-intent",
			ClientOrderID: "r7ue-01a-other-client", Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014,
			ReferencePx: 4000, StopPrice: 3980, TakeProfit: 4040, CreatedUTC: at}
		if err := store.CommitIntent(ctx, other); err != nil {
			t.Fatal(err)
		}

		// The mismatched pair: a real intent id, paired with the WRONG
		// client order id.
		err = store.RecordResolvedNotFoundFlat(ctx, other.IntentID, target.ClientOrderID, 0, 0, at)
		if !errors.Is(err, ErrUnknownAck) {
			t.Fatalf("want ErrUnknownAck for a mismatched intent/client pair, got %v", err)
		}
		trail, terr := store.EntryTrail(ctx, target.ClientOrderID)
		if terr != nil {
			t.Fatal(terr)
		}
		if !trail.Unresolved {
			t.Fatal("a rejected mismatched pair must never mark the identity resolved")
		}
		for _, s := range trail.Statuses {
			if strings.HasPrefix(s, "RESOLVED_NOT_FOUND_CURRENT_FLAT") {
				t.Fatalf("a mismatched pair must never be recorded, got %v", trail.Statuses)
			}
		}

		// The correct pair still succeeds (valid-pair regression).
		if err := store.RecordResolvedNotFoundFlat(ctx, target.IntentID, target.ClientOrderID, 0, 0,
			at); err != nil {
			t.Fatalf("a correctly matched pair must still succeed: %v", err)
		}
		trail, terr = store.EntryTrail(ctx, target.ClientOrderID)
		if terr != nil {
			t.Fatal(terr)
		}
		if trail.Unresolved {
			t.Fatal("the correctly matched pair must resolve the identity")
		}

		// Replay with the CORRECT pair after resolution is the established
		// idempotent no-op.
		if err := store.RecordResolvedNotFoundFlat(ctx, target.IntentID, target.ClientOrderID, 0, 0,
			at); err != nil {
			t.Fatalf("replaying the correct pair after resolution must stay a no-op, got %v", err)
		}
		// Replay with a MISMATCHED pair on the same already-resolved
		// client order id must still be rejected: the pair check runs
		// before the idempotent no-op path, so a wrong intent id can never
		// piggyback on an already-resolved identity either.
		err = store.RecordResolvedNotFoundFlat(ctx, other.IntentID, target.ClientOrderID, 0, 0, at)
		if !errors.Is(err, ErrUnknownAck) {
			t.Fatalf("want ErrUnknownAck for a mismatched pair even after resolution, got %v", err)
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != baseline {
		t.Fatal("baseline changed")
	}
}

// --- R7UE-02A: the UNKNOWN-resolution notes/log must never claim the send
// itself never took effect -------------------------------------------------

// TestR7UE02ANotesNeverClaimTheSendDidNotTakeEffect proves the wording fix:
// a proven-absent, proven-flat resolution's notes and log must say the
// historical send outcome is UNKNOWN, never that the send "did not take
// effect" -- the lookup and reconciliation only prove the CURRENT state.
func TestR7UE02ANotesNeverClaimTheSendDidNotTakeEffect(t *testing.T) {
	reader := &fakeDemoReader{}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{}, false, nil
	}}
	store := NewMemoryStore()
	eng, clientID := demoEngineAmbiguous(t, reader, orderer, store)

	r, err := eng.ResolveUnknownEntry(context.Background(), clientID)
	if err != nil {
		t.Fatalf("ResolveUnknownEntry: %v", err)
	}
	for _, n := range r.Notes {
		if strings.Contains(n, "did not take effect") || strings.Contains(n, "did NOT take effect") {
			t.Fatalf("a note must never claim the send did not take effect, got %q", n)
		}
	}
	for _, e := range eng.Events {
		if strings.Contains(e, "did not take effect") || strings.Contains(e, "did NOT take effect") {
			t.Fatalf("a log line must never claim the send did not take effect, got %q", e)
		}
	}
	foundUnknownWording := false
	for _, n := range r.Notes {
		if strings.Contains(n, "unknown") {
			foundUnknownWording = true
		}
	}
	if !foundUnknownWording {
		t.Fatal("a note must preserve that the historical send outcome remains unknown")
	}
}

// --- order reporting: an UNKNOWN entry outcome must durably record WHY, not
// just THAT, so the next investigation is not evidence-free -------------
//
// The real stuck session (demo-1797858436929858000 / client
// qtrs-short-1797859894513250000) left an ENTRY_ACK_UNKNOWN row with status
// NULL: nothing about the actual classified failure survived the process
// that submitted it. RecordUnknownAcknowledgement now takes the already-
// classified reason and persists it in the existing status column.
func TestOrderReportingUnknownAckRecordsTheClassifiedReason(t *testing.T) {
	h := newHarness(t)
	h.venue.EntryBehaviour = []SimBehaviour{{Outcome: SimUnknownAckApplied, Price: 100000}}
	in := h.intent("1")
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, in); !errors.Is(err, ErrUnknownAck) {
		t.Fatalf("want ErrUnknownAck, got %v", err)
	}
	if len(h.store.UnknownAcks) != 1 || len(h.store.UnknownAckReasons) != 1 {
		t.Fatalf("want exactly one UNKNOWN acknowledgement with its reason, got acks=%v reasons=%v",
			h.store.UnknownAcks, h.store.UnknownAckReasons)
	}
	if strings.TrimSpace(h.store.UnknownAckReasons[0]) == "" {
		t.Fatal("the classified reason must never be recorded empty: that is the exact gap under investigation")
	}
}

// TestSanitizedUnknownReasonNeverLeaksRequestMaterial is the Chief-required
// synthetic-secret-payload case: an error whose free-form text carries a
// signature/API-key/URL query must never have that text reach the persisted
// reason. net/url.Error formats as `<op> "<url>": <err>`, embedding the
// request URL verbatim, so this is a realistic shape for a transport failure,
// not a contrived one.
func TestSanitizedUnknownReasonNeverLeaksRequestMaterial(t *testing.T) {
	secrets := []string{
		"signature=deadbeefdeadbeefdeadbeefdeadbeef",
		"apiKey=super-secret-key-value",
		"timestamp=1700000000000&recvWindow=5000",
	}
	rawURL := "https://venue.example/fapi/v1/order?" + strings.Join(secrets, "&")
	poisoned := &url.Error{Op: "Post", URL: rawURL, Err: errors.New("unexpected EOF")}

	got := sanitizedUnknownReason(poisoned)
	for _, s := range secrets {
		if strings.Contains(got, s) {
			t.Fatalf("sanitized reason leaked request material: got %q", got)
		}
	}
	if strings.Contains(got, rawURL) || strings.Contains(got, "venue.example") {
		t.Fatalf("sanitized reason leaked the request URL: got %q", got)
	}
	if got != "unclassified_unknown" {
		t.Fatalf("want the fixed unclassified tag for an opaque wrapped error, got %q", got)
	}

	// The same payload wrapped as the engine actually wraps it (ErrUnknownAck,
	// via translateOrderError's default branch) must stay just as clean.
	wrapped := fmt.Errorf("%w: entry submission: %w", ErrUnknownAck, poisoned)
	got = sanitizedUnknownReason(wrapped)
	for _, s := range secrets {
		if strings.Contains(got, s) {
			t.Fatalf("sanitized reason leaked request material through ErrUnknownAck wrap: got %q", got)
		}
	}
}

// TestSanitizedUnknownReasonTypedCases pins the exact bounded tag produced
// for each structured failure category the sanitizer recognises, so a future
// change cannot silently widen it back out to free-form text.
func TestSanitizedUnknownReasonTypedCases(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"venue http+code", &demo.VenueError{Status: 500, Code: -1021, Path: "/fapi/v1/order"}, "venue_http_500_code_-1021"},
		{"deadline exceeded", fmt.Errorf("wrap: %w", context.DeadlineExceeded), "transport_deadline_exceeded"},
		{"cancelled", fmt.Errorf("wrap: %w", context.Canceled), "transport_cancelled"},
		{"network timeout", &net.OpError{Op: "dial", Err: timeoutErrForTest{}}, "transport_timeout"},
		{"dns failure", &net.DNSError{Err: "no such host", Name: "venue.example", IsNotFound: true}, "transport_dns_failed"},
		{"demo outcome unknown", fmt.Errorf("wrap: %w", demo.ErrOrderOutcomeUnknown), "venue_outcome_unknown"},
		{"bare sentinel", ErrUnknownAck, "unknown_ack"},
		{"opaque", errors.New("some unrecognised failure text"), "unclassified_unknown"},
	}
	for _, c := range cases {
		if got := sanitizedUnknownReason(c.err); got != c.want {
			t.Errorf("%s: want %q, got %q", c.name, c.want, got)
		}
	}
}

// TestSanitizedUnknownReasonRecoversStructureThroughDemoVenueWrap checks the
// %w-preserving fix in venue_demo.go's translateOrderError: a structured
// *demo.VenueError or transport failure must still be classifiable by the
// mvp layer once it has passed through DemoVenue's error translation, not
// just when inspected directly.
func TestSanitizedUnknownReasonRecoversStructureThroughDemoVenueWrap(t *testing.T) {
	ve := &demo.VenueError{Status: 503, Code: -1008, Path: "/fapi/v1/order"}
	translated := translateOrderError(ve, "entry submission")
	if !errors.Is(translated, ErrUnknownAck) {
		t.Fatalf("want the translated error to still carry ErrUnknownAck, got %v", translated)
	}
	if got, want := sanitizedUnknownReason(translated), "venue_http_503_code_-1008"; got != want {
		t.Fatalf("want %q recovered through the translated/wrapped error, got %q", want, got)
	}
}

type timeoutErrForTest struct{}

func (timeoutErrForTest) Error() string   { return "i/o timeout" }
func (timeoutErrForTest) Timeout() bool   { return true }
func (timeoutErrForTest) Temporary() bool { return true }

// TestR7UE03SQLOrdersSessionSurvivesRestart is the SQL-backed regression for
// the second Round-C defect: orders_session_all_attempts (StatusReport's
// OrdersSession/EntryOrdersSession/ProtectiveOrdersSess) used to read back
// as 0 after a restart, even though the SAME open session already had a
// durably-recorded ENTRY_SUBMITTED — because only OrdersToday/EntryOrdersToday
// were rebuilt from demo_order_events in Runtime.restore (lifecycle.go); the
// session-scoped counters were only ever incremented in memory and never
// reloaded. This mirrors TestXAUComposedSQLUnknownRestart's restart pattern,
// but asserts the previously-silent "orders: 0" gap instead.
func TestR7UE03SQLOrdersSessionSurvivesRestart(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue03-test")
		if err != nil {
			t.Fatal(err)
		}
		h := synthWithSQL(t, ScenarioUnknownEntry, nil, nil)
		defer h.stop()
		h.command("/start")
		h.stepUntil(5, "protected", filledAndProtected)
		mem := h.rt.eng.recorder.(*MemoryStore)
		if len(mem.Intents) != 1 || len(mem.UnknownAcks) != 1 {
			t.Fatal("missing unknown intent")
		}
		for _, in := range mem.Intents {
			must := func(err error) {
				if err != nil {
					t.Fatal(err)
				}
			}
			must(db.OpenSession(ctx, in.SessionID, in.CreatedUTC, "test"))
			must(db.CommitIntent(ctx, in))
			must(db.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, in.CreatedUTC))
			must(db.RecordUnknownAcknowledgement(ctx, in.ClientOrderID, "transport_timeout", in.CreatedUTC))
			must(db.RecordEpisodeSettlements(ctx, "episode-"+in.IntentID, 0, true, h.rt.episodeSchedule, in.CreatedUTC))
		}
		// Simulate the restart: a fresh runtime over the SAME db recovers
		// the still-open session.
		h2 := synthWithSQL(t, ScenarioNominal, h, db)
		defer h2.stop()
		if h2.rt.eng.accounting.OrdersSession < 1 {
			t.Fatalf("orders_session_all_attempts read back as %d for a session with a known "+
				"ENTRY_SUBMITTED: the exact Round-C reporting gap", h2.rt.eng.accounting.OrdersSession)
		}
		if h2.rt.eng.accounting.EntryOrdersSession < 1 {
			t.Fatalf("entry_orders_session read back as %d for a known submission",
				h2.rt.eng.accounting.EntryOrdersSession)
		}
	})
}

// TestR7UE04SQLOrderOutcomeSummaryClassifiesEachFamily is the SQL-backed
// regression for OEF-02: PGStore.OrderOutcomeSummaryForSession must build the
// attempted/accepted/rejected/not_sent/unknown/filled breakdown from the
// EXISTING demo_order_events trail, across entry, protection and cancel
// families, scoped to ONE session, counting each order identity exactly once
// by its LATEST row even after a repeated ACK/reconcile. It must never move a
// historical RESOLVED_* (R7UE-01/02) into accepted or filled, and it must
// never count a local NOT_SENT refusal as a venue rejection.
func TestR7UE04SQLOrderOutcomeSummaryClassifiesEachFamily(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue04-test")
		if err != nil {
			t.Fatal(err)
		}
		const sessionA = "session-r7ue04-a"
		const sessionB = "session-r7ue04-b"
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.OpenSession(ctx, sessionA, at, "test"))
		must(db.OpenSession(ctx, sessionB, at, "test"))

		newIntent := func(sessionID, intentID, clientID string) Intent {
			in := Intent{SessionID: sessionID, IntentID: intentID, ClientOrderID: clientID, Symbol: "XAUUSDT",
				Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980, TakeProfit: 4040,
				CreatedUTC: at}
			must(db.CommitIntent(ctx, in))
			return in
		}

		// 1. A filled entry: submitted, then an ENTRY_ACK carrying a filled
		//    quantity -- Filled.
		filled := newIntent(sessionA, "intent-filled", "client-filled")
		must(db.RecordSubmission(ctx, filled.IntentID, filled.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, filled.ClientOrderID, OrderAck{Status: "FILLED", FilledBaseQty: 0.014}, at))

		// 2. An accepted-but-not-yet-filled entry: ENTRY_ACK with a resting
		//    status and no filled quantity -- Accepted.
		accepted := newIntent(sessionA, "intent-accepted", "client-accepted")
		must(db.RecordSubmission(ctx, accepted.IntentID, accepted.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, accepted.ClientOrderID, OrderAck{Status: "NEW"}, at))

		// 3. A rejected entry: the OEF-01 fix's terminalRejectionStatus shape
		//    -- Rejected, never Accepted/Filled.
		rejected := newIntent(sessionA, "intent-rejected", "client-rejected")
		must(db.RecordSubmission(ctx, rejected.IntentID, rejected.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, rejected.ClientOrderID, OrderAck{Status: "REJECTED_TERMINAL|-2019"}, at))

		// 4. A locally refused entry that never reached the venue -- NotSent,
		//    never Rejected (it never saw the venue).
		notSent := newIntent(sessionA, "intent-not-sent", "client-not-sent")
		must(db.RecordAcknowledgement(ctx, notSent.ClientOrderID, OrderAck{Status: "NOT_SENT|not_approved"}, at))

		// 5. A genuinely stuck entry: ENTRY_SUBMITTED with no later row at
		//    all -- Unknown.
		stuck := newIntent(sessionA, "intent-stuck", "client-stuck")
		must(db.RecordSubmission(ctx, stuck.IntentID, stuck.ClientOrderID, at))

		// 6. An UNKNOWN ack later resolved by a proven-absent lookup
		//    (R7UE-01/02): RESOLVED_* must stay Unknown, never Accepted or
		//    Filled, even though the row IS an *_ACK row.
		resolved := newIntent(sessionA, "intent-resolved", "client-resolved")
		must(db.RecordSubmission(ctx, resolved.IntentID, resolved.ClientOrderID, at))
		must(db.RecordUnknownAcknowledgement(ctx, resolved.ClientOrderID, "transport_timeout", at))
		must(db.RecordResolvedNotFoundFlat(ctx, resolved.IntentID, resolved.ClientOrderID, 0, 0, at))

		// 7. A repeated ACK for the SAME identity (a reconcile replay, or a
		//    restart re-delivering the same acknowledgement) must not double
		//    count: still exactly one Accepted identity, not two.
		repeated := newIntent(sessionA, "intent-repeated", "client-repeated")
		must(db.RecordSubmission(ctx, repeated.IntentID, repeated.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, repeated.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.RecordAcknowledgement(ctx, repeated.ClientOrderID, OrderAck{Status: "NEW"}, at.Add(time.Second)))

		// 8. A protective order tied to the filled entry's OWN intent,
		//    scoped through intent_id exactly like recoverOperations -- a
		//    second, independently counted identity in the same session.
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-filled-protect", "PROTECTION_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-filled-protect", "PROTECTION_ACK", "NEW", nil, nil, at))

		// 9. An accepted protective order that is LATER cancelled: the
		//    cancel operation shares the SAME client_order_id as the order
		//    it targets. A naive "latest row wins" query would let the
		//    CANCEL_ACK row overwrite and so lose the original accepted
		//    outcome -- it must stay Accepted, not disappear or flip to
		//    some cancel-only bucket.
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-accepted-then-cancelled", "PROTECTION_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-accepted-then-cancelled", "PROTECTION_ACK", "NEW", nil, nil, at))
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-accepted-then-cancelled", "CANCEL_SUBMITTED", "", nil, nil, at.Add(time.Second)))
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-accepted-then-cancelled", "CANCEL_ACK", "CANCELED", nil, nil, at.Add(time.Second)))

		// 10. A resting exit order whose own ACK never carries a filled
		//     quantity, but a LATER reconciliation records the actual
		//     partial fill in demo_fills: proven fill evidence must win
		//     over the terse "NEW" ack status -- Filled, not Accepted.
		partial := newIntent(sessionA, "intent-partial-fill", "client-partial-fill")
		must(db.recordOrderEvent(ctx, partial.IntentID, partial.ClientOrderID, "EXIT_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, partial.IntentID, partial.ClientOrderID, "EXIT_ACK", "NEW", nil, nil, at))
		must(db.RecordFill(ctx, sessionA, VenueFill{TradeID: 90001, OrderID: 90001, ClientOrderID: partial.ClientOrderID,
			Symbol: "XAUUSDT", Side: "SELL", Price: 4000, BaseQty: 0.005, RealizedQuote: 1, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		// 11. A production-shaped protective rejection: DemoVenue.send
		//     writes a bare "REJECTED" (venue_demo.go), never this
		//     package's own "REJECTED_TERMINAL|<code>" tag -- must still
		//     classify as Rejected, not fall through to Accepted.
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-protect-rejected", "PROTECTION_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, filled.IntentID, "client-protect-rejected", "PROTECTION_ACK", "REJECTED", nil, nil, at))

		// A different session's own entry must never leak into session A's
		// summary.
		other := newIntent(sessionB, "intent-other-session", "client-other-session")
		must(db.RecordSubmission(ctx, other.IntentID, other.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, other.ClientOrderID, OrderAck{Status: "FILLED", FilledBaseQty: 0.014}, at))

		sum, err := db.OrderOutcomeSummaryForSession(ctx, sessionA)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderOutcomeSummary{Attempted: 11, Accepted: 4, Rejected: 2, NotSent: 1, Unknown: 2, Filled: 2,
			CancelAttempted: 1, CancelSucceeded: 1}
		if sum != want {
			t.Fatalf("session A summary = %+v, want %+v", sum, want)
		}

		sumB, err := db.OrderOutcomeSummaryForSession(ctx, sessionB)
		if err != nil {
			t.Fatal(err)
		}
		if want := (OrderOutcomeSummary{Attempted: 1, Filled: 1}); sumB != want {
			t.Fatalf("session B summary = %+v, want %+v (no leakage from session A)", sumB, want)
		}
	})
}

// TestR7UE05SQLOrderOutcomeFillsBoundByVenueOrderID is the SQL-backed
// regression for OEF-02 round 3's point A: production's own fill recorder
// (DemoVenue.recordTrades -> PGStore.RecordFill, see
// TestReviewProductionTradeRecordingIdentity) never has a client_order_id,
// only a venue_order_id, so the summary must bind a NULL-client fill to an
// order identity by venue_order_id -- but ONLY when exactly one identity in
// the session claims it, must never double count a fill reachable by both a
// client_order_id and a venue_order_id, must stay repeat-safe, and must
// report an unclaimed or ambiguous venue_order_id as incomplete rather than
// as a complete zero.
func TestR7UE05SQLOrderOutcomeFillsBoundByVenueOrderID(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue05-test")
		if err != nil {
			t.Fatal(err)
		}
		const sessionA = "session-r7ue05-a"
		const sessionB = "session-r7ue05-b"
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.OpenSession(ctx, sessionA, at, "test"))
		must(db.OpenSession(ctx, sessionB, at, "test"))

		newIntent := func(sessionID, intentID, clientID string) Intent {
			in := Intent{SessionID: sessionID, IntentID: intentID, ClientOrderID: clientID, Symbol: "XAUUSDT",
				Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980, TakeProfit: 4040,
				CreatedUTC: at}
			must(db.CommitIntent(ctx, in))
			return in
		}

		// 1. An accepted entry, ACK'd with its own venue_order_id, THEN a
		//    real producer fill: run DemoVenue.recordTrades (the ACTUAL
		//    production call chain, UserTrades -> VenueFill -> RecordFill),
		//    which never sets ClientOrderID -- the summary must still bind
		//    this quantity to the entry by its proven venue_order_id, and
		//    must not report the session as incomplete once it does.
		bound := newIntent(sessionA, "intent-bound", "client-bound")
		must(db.RecordSubmission(ctx, bound.IntentID, bound.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, bound.ClientOrderID, OrderAck{OrderID: 71001, Status: "NEW"}, at))
		orderer := &fakeDemoOrderer{}
		venue, err := NewDemoVenue(&fakeDemoReader{}, &producerTrades{orderID: 71001, qty: "0.006"}, "XAUUSDT")
		if err != nil {
			t.Fatal(err)
		}
		_ = orderer
		must(venue.recordTrades(ctx, db, sessionA, at))
		// A second, identical delivery of the same trade (a reconcile
		// replay) must not double the bound quantity.
		must(venue.recordTrades(ctx, db, sessionA, at))

		// 2. A repeated fill (a different trade id, same order) must add,
		//    not replace.
		venue2, err := NewDemoVenue(&fakeDemoReader{}, &producerTrades{tradeID: 2, orderID: 71001, qty: "0.008"}, "XAUUSDT")
		if err != nil {
			t.Fatal(err)
		}
		must(venue2.recordTrades(ctx, db, sessionA, at))

		// 3. An ambiguous venue_order_id: TWO identities in the SAME session
		//    claim the same venue_order_id (a corrupted/replayed ACK). A
		//    fill arriving for that id must never be guessed onto either
		//    identity, and must be reported as coverage-incomplete.
		ambigA := newIntent(sessionA, "intent-ambig-a", "client-ambig-a")
		must(db.RecordSubmission(ctx, ambigA.IntentID, ambigA.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, ambigA.ClientOrderID, OrderAck{OrderID: 71002, Status: "NEW"}, at))
		ambigB := newIntent(sessionA, "intent-ambig-b", "client-ambig-b")
		must(db.RecordSubmission(ctx, ambigB.IntentID, ambigB.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, ambigB.ClientOrderID, OrderAck{OrderID: 71002, Status: "NEW"}, at))
		venueAmbig, err := NewDemoVenue(&fakeDemoReader{}, &producerTrades{tradeID: 3, orderID: 71002, qty: "0.004"}, "XAUUSDT")
		if err != nil {
			t.Fatal(err)
		}
		must(venueAmbig.recordTrades(ctx, db, sessionA, at))

		// 4. A venue_order_id that belongs to a DIFFERENT session must never
		//    leak its fill into this session's identity, even though the
		//    numeric id alone would otherwise match.
		other := newIntent(sessionB, "intent-other", "client-other")
		must(db.RecordSubmission(ctx, other.IntentID, other.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, other.ClientOrderID, OrderAck{OrderID: 71003, Status: "NEW"}, at))
		venueCross, err := NewDemoVenue(&fakeDemoReader{}, &producerTrades{tradeID: 4, orderID: 71003, qty: "0.009"}, "XAUUSDT")
		if err != nil {
			t.Fatal(err)
		}
		// Delivered under sessionA, where no identity claims 71003: must
		// stay unbound (incomplete), never attributed to sessionB's order.
		must(venueCross.recordTrades(ctx, db, sessionA, at))

		sum, err := db.OrderOutcomeSummaryForSession(ctx, sessionA)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderOutcomeSummary{Attempted: 3, Accepted: 2, Filled: 1, FillCoverageIncomplete: true}
		if sum != want {
			t.Fatalf("session A summary = %+v, want %+v", sum, want)
		}

		sumB, err := db.OrderOutcomeSummaryForSession(ctx, sessionB)
		if err != nil {
			t.Fatal(err)
		}
		if want := (OrderOutcomeSummary{Attempted: 1, Accepted: 1}); sumB != want {
			t.Fatalf("session B summary = %+v, want %+v (no cross-session fill leakage)", sumB, want)
		}
	})
}

// producerTrades drives recordTrades's ACTUAL production shape: a UserTrade
// with a venue OrderID and no client order id at all, exactly as the real
// venue's own trade history reports it.
type producerTrades struct {
	fakeDemoOrderer
	tradeID int64
	orderID int64
	qty     string
}

func (p *producerTrades) UserTrades(context.Context, time.Time, int) ([]demo.UserTrade, error) {
	id := p.tradeID
	if id == 0 {
		id = 1
	}
	return []demo.UserTrade{{ID: id, OrderID: p.orderID, Symbol: "XAUUSDT", Side: "BUY", Qty: p.qty,
		Price: "4000", RealizedPnl: "0", Commission: "0.01", CommissionAsset: "USDT",
		Time: loopbackAt.UnixMilli()}}, nil
}

// TestR7UE06SQLCancelOperationOutcomesSeparateFromOrderOutcome is the
// SQL-backed regression for OEF-02 round 3's point B: a cancel operation's
// own outcome (succeeded/rejected/unknown) must be visible, counted
// separately from the target order's own Accepted/Rejected/Unknown/Filled
// bucket, and must never overwrite it -- covering all three cancel outcomes
// venue_demo.go's CancelOrder can actually record.
func TestR7UE06SQLCancelOperationOutcomesSeparateFromOrderOutcome(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue06-test")
		if err != nil {
			t.Fatal(err)
		}
		const sessionA = "session-r7ue06-a"
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.OpenSession(ctx, sessionA, at, "test"))

		entry := Intent{SessionID: sessionA, IntentID: "intent-entry", ClientOrderID: "client-entry",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980,
			TakeProfit: 4040, CreatedUTC: at}
		must(db.CommitIntent(ctx, entry))
		must(db.RecordSubmission(ctx, entry.IntentID, entry.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, entry.ClientOrderID, OrderAck{Status: "NEW"}, at))

		// A cancel that SUCCEEDS: the entry's own outcome stays Accepted,
		// and the cancel op is counted Succeeded, not merged into it.
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-entry", "CANCEL_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-entry", "CANCEL_ACK", "CANCELED", nil, nil, at))

		// A cancel on a DIFFERENT, rejected protective order: the cancel
		// itself is REJECTED, and must not flip the order's own Rejected
		// bucket into something else, nor the reverse.
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-reject", "PROTECTION_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-reject", "PROTECTION_ACK", "NEW", nil, nil, at))
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-reject", "CANCEL_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-reject", "CANCEL_ACK", "REJECTED", nil, nil, at))

		// A cancel that never resolves (CANCEL_SUBMITTED with no later
		// ACK, a restart mid-flight): Unknown, not silently dropped.
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-unknown", "PROTECTION_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-unknown", "PROTECTION_ACK", "NEW", nil, nil, at))
		must(db.recordOrderEvent(ctx, entry.IntentID, "client-protect-unknown", "CANCEL_SUBMITTED", "", nil, nil, at))

		sum, err := db.OrderOutcomeSummaryForSession(ctx, sessionA)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderOutcomeSummary{Attempted: 3, Accepted: 3, CancelAttempted: 3, CancelSucceeded: 1,
			CancelRejected: 1, CancelUnknown: 1}
		if sum != want {
			t.Fatalf("session A summary = %+v, want %+v", sum, want)
		}
	})
}

// recordOrderEventWithVenue is a test-only helper that inserts a
// demo_order_events row with an EXPLICIT venue_order_id, something no public
// PGStore method does for a non-ENTRY_ACK kind (RecordAcknowledgement is the
// only call site that ever sets venue_order_id, and only for "ENTRY_ACK"). It
// exists to exercise the protection/exit venue-id-binding and
// historical-ACK-evidence paths that production's own event shapes do not
// currently produce, but that the summary's matching logic must not assume
// can never occur.
func recordOrderEventWithVenue(ctx context.Context, t *testing.T, db *PGStore, intentID, clientOrderID, kind,
	status string, venueOrderID int64, atUTC time.Time) {
	t.Helper()
	var intent any
	if intentID != "" {
		intent = intentID
	}
	if err := db.exec(ctx, `
		INSERT INTO demo_order_events
			(intent_id, client_order_id, venue_order_id, kind, status, filled_base_quantity,
			 average_price, at_utc)
		VALUES ($1, $2, $3, $4, $5, NULL, NULL, $6)`,
		intent, clientOrderID, venueOrderID, kind, nullText(status), utc(atUTC)); err != nil {
		t.Fatal(err)
	}
}

// TestR7UE07SQLOrderOutcomeOwnershipConflictsAndCancelAttempts is the
// SQL-backed regression for OEF-02 round 4: PGStore.OrderOutcomeSummaryForSession
// must (1) bind a fill by a HISTORICAL proven venue_order_id even when an
// identity's own LATEST row no longer carries one, (2) never trust a
// venue_order_id that is claimed by more than one distinct client_order_id
// GLOBALLY, including across a DIFFERENT session, (3) never trust a
// client-tagged fill's client_order_id when it conflicts with that same
// identity's own durably-proven venue_order_id, (4) bind a fill to a
// protection/exit identity exactly like an entry identity, through the SAME
// venue_order_id evidence, (5) count cancel OPERATIONS/ATTEMPTS, not
// distinct cancel TARGETS: a target cancelled twice must count two attempts
// with their own separate outcomes, a replayed/duplicate ACK must never
// manufacture a second attempt, and a no-send ACK (no preceding
// CANCEL_SUBMITTED -- venue_demo.go's "trial absent" NOT_FOUND path) must
// never be counted as a wire attempt at all, (6) never resolve a SECOND,
// genuinely still-open cancel attempt on a replayed/ambiguous terminal ACK
// that exactly repeats the SAME client's prior resolution -- it must stay
// open rather than fabricate a second success, and (7) never attribute a
// direct-client fill whose symbol disagrees with that session-known
// client's own latest row, even before any venue_order_id is ever proven
// for it.
func TestR7UE07SQLOrderOutcomeOwnershipConflictsAndCancelAttempts(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue07-test")
		if err != nil {
			t.Fatal(err)
		}
		const sessionA = "session-r7ue07-a"
		const sessionB = "session-r7ue07-b"
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.OpenSession(ctx, sessionA, at, "test"))
		must(db.OpenSession(ctx, sessionB, at, "test"))

		newIntent := func(sessionID, intentID, clientID string) Intent {
			in := Intent{SessionID: sessionID, IntentID: intentID, ClientOrderID: clientID, Symbol: "XAUUSDT",
				Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980, TakeProfit: 4040,
				CreatedUTC: at}
			must(db.CommitIntent(ctx, in))
			return in
		}

		// 1. Historical-ACK evidence: the entry's ACK proves venue_order_id
		//    91001, but a LATER row for the SAME identity (an unknown
		//    acknowledgement, e.g. a restart re-submitting) carries no
		//    venue_order_id at all. A NULL-client fill for 91001 must still
		//    bind -- the identity's historical evidence is not lost just
		//    because its latest row happens not to repeat it.
		historical := newIntent(sessionA, "intent-historical", "client-historical")
		must(db.RecordSubmission(ctx, historical.IntentID, historical.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, historical.ClientOrderID, OrderAck{OrderID: 91001, Status: "NEW"}, at))
		must(db.RecordUnknownAcknowledgement(ctx, historical.ClientOrderID, "transport_timeout", at.Add(time.Second)))
		must(db.RecordFill(ctx, sessionA, VenueFill{TradeID: 91101, OrderID: 91001, Symbol: "XAUUSDT",
			Side: "BUY", Price: 4000, BaseQty: 0.003, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		// 2. Protection/exit own venue-id binding: a protective order's ACK
		//    (not an entry's) carries its own venue_order_id, and a
		//    NULL-client fill for it must bind exactly like an entry's.
		protectVenue := newIntent(sessionA, "intent-protect-venue", "client-protect-venue")
		must(db.recordOrderEvent(ctx, protectVenue.IntentID, protectVenue.ClientOrderID,
			"PROTECTION_SUBMITTED", "", nil, nil, at))
		recordOrderEventWithVenue(ctx, t, db, protectVenue.IntentID, protectVenue.ClientOrderID,
			"PROTECTION_ACK", "NEW", 94001, at)
		must(db.RecordFill(ctx, sessionA, VenueFill{TradeID: 94101, OrderID: 94001, Symbol: "XAUUSDT",
			Side: "SELL", Price: 4000, BaseQty: 0.002, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		// 3. Cross-session conflicting claim: a DIFFERENT session's own order
		//    proves the SAME venue_order_id. Even though session A sees only
		//    its own single claimant, the GLOBAL claimant count is 2, so a
		//    fill for it must stay unbound and incomplete -- never
		//    attributed on the strength of session A's local view alone.
		crossA := newIntent(sessionA, "intent-cross-a", "client-cross-a")
		must(db.RecordSubmission(ctx, crossA.IntentID, crossA.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, crossA.ClientOrderID, OrderAck{OrderID: 92001, Status: "NEW"}, at))
		crossB := newIntent(sessionB, "intent-cross-b", "client-cross-b")
		must(db.RecordSubmission(ctx, crossB.IntentID, crossB.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, crossB.ClientOrderID, OrderAck{OrderID: 92001, Status: "NEW"}, at))
		must(db.RecordFill(ctx, sessionA, VenueFill{TradeID: 92101, OrderID: 92001, Symbol: "XAUUSDT",
			Side: "BUY", Price: 4000, BaseQty: 0.004, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		// 4. Client-vs-venue mismatch: a fill row carries BOTH a
		//    client_order_id AND a venue_order_id, but the venue_order_id
		//    does not match that SAME client's own proven one. The direct
		//    client_order_id path must not be trusted blindly -- this must
		//    stay unbound and incomplete, never silently awarded to the
		//    named client.
		mismatch := newIntent(sessionA, "intent-mismatch", "client-mismatch")
		must(db.RecordSubmission(ctx, mismatch.IntentID, mismatch.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, mismatch.ClientOrderID, OrderAck{OrderID: 93001, Status: "NEW"}, at))
		must(db.RecordFill(ctx, sessionA, VenueFill{TradeID: 93101, OrderID: 93002, ClientOrderID: mismatch.ClientOrderID,
			Symbol: "XAUUSDT", Side: "BUY", Price: 4000, BaseQty: 0.001, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		// 5a. A duplicate/replayed delivery of an ALREADY-terminal ACK, with
		//     no fresh CANCEL_SUBMITTED, must be fully idempotent: it must
		//     not manufacture a second attempt or a CancelNoSend event.
		dup := newIntent(sessionA, "intent-cancel-duplicate", "client-cancel-duplicate")
		must(db.RecordSubmission(ctx, dup.IntentID, dup.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, dup.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.recordOrderEvent(ctx, dup.IntentID, dup.ClientOrderID, "CANCEL_SUBMITTED", "", nil, nil, at))
		must(db.recordOrderEvent(ctx, dup.IntentID, dup.ClientOrderID, "CANCEL_ACK", "CANCELED", nil, nil,
			at.Add(time.Second)))
		must(db.recordOrderEvent(ctx, dup.IntentID, dup.ClientOrderID, "CANCEL_ACK", "CANCELED", nil, nil,
			at.Add(2*time.Second)))

		// 5b. An ACK_UNKNOWN is not a final resolution: a LATER, definitive
		//     ACK for the SAME still-open attempt must correct/overwrite its
		//     outcome, not be counted as an unmatched no-send event.
		unknownThenAck := newIntent(sessionA, "intent-cancel-unknown-then-ack", "client-cancel-unknown-then-ack")
		must(db.RecordSubmission(ctx, unknownThenAck.IntentID, unknownThenAck.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, unknownThenAck.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.recordOrderEvent(ctx, unknownThenAck.IntentID, unknownThenAck.ClientOrderID, "CANCEL_SUBMITTED", "",
			nil, nil, at))
		must(db.recordOrderEvent(ctx, unknownThenAck.IntentID, unknownThenAck.ClientOrderID, "CANCEL_ACK_UNKNOWN",
			"transport_timeout", nil, nil, at.Add(time.Second)))
		must(db.recordOrderEvent(ctx, unknownThenAck.IntentID, unknownThenAck.ClientOrderID, "CANCEL_ACK", "CANCELED",
			nil, nil, at.Add(2*time.Second)))

		// 5c. An attempt that only ever receives an ACK_UNKNOWN, and is
		//     never resolved for the rest of the trail, is a genuinely
		//     unresolved attempt.
		unresolved := newIntent(sessionA, "intent-cancel-unresolved", "client-cancel-unresolved")
		must(db.RecordSubmission(ctx, unresolved.IntentID, unresolved.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, unresolved.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.recordOrderEvent(ctx, unresolved.IntentID, unresolved.ClientOrderID, "CANCEL_SUBMITTED", "",
			nil, nil, at))
		must(db.recordOrderEvent(ctx, unresolved.IntentID, unresolved.ClientOrderID, "CANCEL_ACK_UNKNOWN",
			"transport_timeout", nil, nil, at.Add(time.Second)))

		// 5d. Same-target multi-attempt: a SECOND cancel attempt is genuinely
		//     submitted for the SAME client while an earlier ACK_UNKNOWN left
		//     the first attempt's own slot still open, and is then resolved
		//     to CANCELED. This restores same-target (not merely
		//     separate-identity) multi-attempt coverage: CancelAttempted+=2,
		//     one resolves Succeeded, the other stays open and surfaces as a
		//     trailing CancelUnknown.
		twoAttempts := newIntent(sessionA, "intent-cancel-two-attempts", "client-cancel-two-attempts")
		must(db.RecordSubmission(ctx, twoAttempts.IntentID, twoAttempts.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, twoAttempts.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.recordOrderEvent(ctx, twoAttempts.IntentID, twoAttempts.ClientOrderID, "CANCEL_SUBMITTED", "",
			nil, nil, at))
		must(db.recordOrderEvent(ctx, twoAttempts.IntentID, twoAttempts.ClientOrderID, "CANCEL_ACK_UNKNOWN",
			"transport_timeout", nil, nil, at.Add(time.Second)))
		must(db.recordOrderEvent(ctx, twoAttempts.IntentID, twoAttempts.ClientOrderID, "CANCEL_SUBMITTED", "",
			nil, nil, at.Add(2*time.Second)))
		must(db.recordOrderEvent(ctx, twoAttempts.IntentID, twoAttempts.ClientOrderID, "CANCEL_ACK", "CANCELED",
			nil, nil, at.Add(3*time.Second)))

		// 5e. Same-target multi-attempt with an ambiguous replay: a SECOND
		//     attempt is submitted while the first has already genuinely
		//     resolved to CANCELED, and then a terminal ACK with the EXACT
		//     SAME (kind, status) as that prior resolution arrives while the
		//     second attempt is pending -- raw rows carry no per-attempt
		//     correlation, so this cannot be told apart from a replayed
		//     delivery of the FIRST attempt's own resolution using the
		//     client id alone. It must not be guessed as a second success:
		//     the second attempt stays open and surfaces as a trailing
		//     CancelUnknown, never a fabricated second CancelSucceeded. This
		//     is a documented, accepted bound on what these rows can prove,
		//     not a claim that the second attempt is proven anything in
		//     particular.
		dupDuringPending := newIntent(sessionA, "intent-cancel-duplicate-during-next-pending",
			"client-cancel-duplicate-during-next-pending")
		must(db.RecordSubmission(ctx, dupDuringPending.IntentID, dupDuringPending.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, dupDuringPending.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.recordOrderEvent(ctx, dupDuringPending.IntentID, dupDuringPending.ClientOrderID, "CANCEL_SUBMITTED",
			"", nil, nil, at))
		must(db.recordOrderEvent(ctx, dupDuringPending.IntentID, dupDuringPending.ClientOrderID, "CANCEL_ACK",
			"CANCELED", nil, nil, at.Add(time.Second)))
		must(db.recordOrderEvent(ctx, dupDuringPending.IntentID, dupDuringPending.ClientOrderID, "CANCEL_SUBMITTED",
			"", nil, nil, at.Add(2*time.Second)))
		must(db.recordOrderEvent(ctx, dupDuringPending.IntentID, dupDuringPending.ClientOrderID, "CANCEL_ACK",
			"CANCELED", nil, nil, at.Add(3*time.Second)))
		must(db.recordOrderEvent(ctx, dupDuringPending.IntentID, dupDuringPending.ClientOrderID, "CANCEL_ACK_UNKNOWN",
			"transport_timeout", nil, nil, at.Add(4*time.Second)))

		// 6. A no-send cancel result: venue_demo.go's "trial absent" path
		//    records CANCEL_ACK/NOT_FOUND with NO preceding CANCEL_SUBMITTED
		//    at all, because nothing was actually sent. This must count as
		//    CancelNoSend, never as an attempted wire cancel.
		noSend := newIntent(sessionA, "intent-cancel-nosend", "client-cancel-nosend")
		must(db.RecordSubmission(ctx, noSend.IntentID, noSend.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, noSend.ClientOrderID, OrderAck{Status: "NEW"}, at))
		must(db.recordOrderEvent(ctx, noSend.IntentID, noSend.ClientOrderID, "CANCEL_ACK", "NOT_FOUND", nil, nil, at))

		// 9. A session-known client with NO proven venue_order_id yet whose
		//    fill names the SAME client but a WRONG symbol. demo_fills itself
		//    has its own defence in depth, a CHECK (symbol = 'XAUUSDT'), so a
		//    wrong-symbol fill can never be persisted in the first place; it
		//    is proven here (inside a SAVEPOINT, so the rejected statement
		//    does not abort the rest of this transaction) rather than relied
		//    on to reach OrderOutcomeSummaryForSession. The direct-client
		//    NOT EXISTS guard also checking symbol, not client_order_id
		//    alone, is a Go-aggregation-level regression covered separately
		//    by the in-memory fixtures, since the real schema never lets a
		//    mismatched fill reach that query to begin with.
		wrongSymbol := newIntent(sessionA, "intent-wrong-symbol", "client-wrong-symbol")
		must(db.RecordSubmission(ctx, wrongSymbol.IntentID, wrongSymbol.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, wrongSymbol.ClientOrderID, OrderAck{Status: "NEW"}, at))
		if _, err := tx.Exec(ctx, "SAVEPOINT wrong_symbol_fill"); err != nil {
			t.Fatal(err)
		}
		fillErr := db.RecordFill(ctx, sessionA, VenueFill{TradeID: 95101, OrderID: 95001, ClientOrderID: wrongSymbol.ClientOrderID,
			Symbol: "EURUSDT", Side: "BUY", Price: 4000, BaseQty: 0.001, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at})
		// RecordFill wraps the driver error with fmt.Errorf("%w: %v", ...),
		// which does not chain the *pgconn.PgError for errors.As to find, so
		// the constraint identity is checked on the rendered message instead.
		if fillErr == nil || !strings.Contains(fillErr.Error(), "23514") ||
			!strings.Contains(fillErr.Error(), "demo_fills_symbol_check") {
			t.Fatalf("want a rejection citing SQLSTATE 23514 on demo_fills_symbol_check, got %v", fillErr)
		}
		if _, err := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT wrong_symbol_fill"); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, "RELEASE SAVEPOINT wrong_symbol_fill"); err != nil {
			t.Fatal(err)
		}

		sum, err := db.OrderOutcomeSummaryForSession(ctx, sessionA)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderOutcomeSummary{
			Attempted: 11, Accepted: 9, Filled: 2, FillCoverageIncomplete: true,
			CancelAttempted: 7, CancelSucceeded: 4, CancelUnknown: 3, CancelNoSend: 1,
		}
		if sum != want {
			t.Fatalf("session A summary = %+v, want %+v", sum, want)
		}

		sumB, err := db.OrderOutcomeSummaryForSession(ctx, sessionB)
		if err != nil {
			t.Fatal(err)
		}
		if want := (OrderOutcomeSummary{Attempted: 1, Accepted: 1}); sumB != want {
			t.Fatalf("session B summary = %+v, want %+v (no leakage from session A)", sumB, want)
		}
	})
}

// TestR7UE08SQLOrderOutcomeSelfConflictingVenueHistory is the SQL-backed
// regression for OEF-02 round 5, finding A part 1: a client_order_id whose
// OWN history carries more than one DISTINCT venue_order_id (e.g. a stale or
// replayed ACK-like row disagreeing with an earlier one for the SAME
// identity) must never let MAX(venue_order_id) silently pick one of the two
// contradicting values as if it were that client's unique proven identity. A
// NULL-client fill for either of those venue_order_ids must stay unbound and
// incomplete, never attributed on the strength of a MAX that hides the
// conflict.
func TestR7UE08SQLOrderOutcomeSelfConflictingVenueHistory(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue08-test")
		if err != nil {
			t.Fatal(err)
		}
		const sessionID = "session-r7ue08"
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.OpenSession(ctx, sessionID, at, "test"))

		in := Intent{SessionID: sessionID, IntentID: "intent-self-conflict", ClientOrderID: "client-self-conflict",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980,
			TakeProfit: 4040, CreatedUTC: at}
		must(db.CommitIntent(ctx, in))
		must(db.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, at))
		recordOrderEventWithVenue(ctx, t, db, in.IntentID, in.ClientOrderID, "ENTRY_ACK", "NEW", 96001, at)
		// A later row for the SAME client_order_id disagrees with the first
		// one's proven venue_order_id -- the client's own history is now
		// self-conflicting.
		recordOrderEventWithVenue(ctx, t, db, in.IntentID, in.ClientOrderID, "ENTRY_ACK_UNKNOWN",
			"transport_timeout", 96002, at.Add(time.Second))

		// A NULL-client fill for EITHER contradicting venue_order_id must
		// stay unbound: MAX(venue_order_id) alone would wrongly let 96002
		// (the larger of the two) through as this client's unique identity.
		// The second fill, naming 96002 itself -- the exact value the old
		// buggy MAX would have picked -- is what actually proves the fix:
		// the first fill alone (96001) would have been rejected even by the
		// old code, since it does not equal the old MAX's own choice.
		must(db.RecordFill(ctx, sessionID, VenueFill{TradeID: 96101, OrderID: 96001, Symbol: "XAUUSDT",
			Side: "BUY", Price: 4000, BaseQty: 0.005, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))
		must(db.RecordFill(ctx, sessionID, VenueFill{TradeID: 96102, OrderID: 96002, Symbol: "XAUUSDT",
			Side: "BUY", Price: 4000, BaseQty: 0.005, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		sum, err := db.OrderOutcomeSummaryForSession(ctx, sessionID)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderOutcomeSummary{Attempted: 1, Unknown: 1, FillCoverageIncomplete: true}
		if sum != want {
			t.Fatalf("summary = %+v, want %+v", sum, want)
		}
	})
}

// TestR7UE09SQLOrderOutcomeOrphanClientFill is the SQL-backed regression for
// OEF-02 round 5, finding A part 2: a fill row that carries a
// client_order_id with NO row at all in the CURRENT session's own identity
// set -- here, one that belongs to a DIFFERENT session entirely -- must
// never be silently attributed to that orphan client_order_id. Before this
// fix, the fills_resolved CASE's ELSE branch returned the orphan
// client_order_id itself (non-NULL), which the final LEFT JOIN against
// `latest` then silently dropped without ever tripping
// FillCoverageIncomplete, because that check only looked for a NULL
// client_order_id. This test has NO other source of incompleteness, so it
// would wrongly report FillCoverageIncomplete=false under the old bug.
func TestR7UE09SQLOrderOutcomeOrphanClientFill(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "r7ue09-test")
		if err != nil {
			t.Fatal(err)
		}
		const sessionA = "session-r7ue09-a"
		const sessionB = "session-r7ue09-b"
		at := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(db.OpenSession(ctx, sessionA, at, "test"))
		must(db.OpenSession(ctx, sessionB, at, "test"))

		inA := Intent{SessionID: sessionA, IntentID: "intent-owner-a", ClientOrderID: "client-owner-a",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980,
			TakeProfit: 4040, CreatedUTC: at}
		must(db.CommitIntent(ctx, inA))
		must(db.RecordSubmission(ctx, inA.IntentID, inA.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, inA.ClientOrderID, OrderAck{Status: "NEW"}, at))

		inB := Intent{SessionID: sessionB, IntentID: "intent-owner-b", ClientOrderID: "client-owner-b",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 4000, StopPrice: 3980,
			TakeProfit: 4040, CreatedUTC: at}
		must(db.CommitIntent(ctx, inB))
		must(db.RecordSubmission(ctx, inB.IntentID, inB.ClientOrderID, at))
		must(db.RecordAcknowledgement(ctx, inB.ClientOrderID, OrderAck{Status: "NEW"}, at))

		// A fill recorded under session A but naming session B's OWN
		// client_order_id: that identity has no row at all in session A's
		// own scope.
		must(db.RecordFill(ctx, sessionA, VenueFill{TradeID: 97101, OrderID: 97001, ClientOrderID: inB.ClientOrderID,
			Symbol: "XAUUSDT", Side: "BUY", Price: 4000, BaseQty: 0.006, RealizedQuote: 0, Commission: 0.01,
			CommissionAsset: "USDT", AtUTC: at}))

		sum, err := db.OrderOutcomeSummaryForSession(ctx, sessionA)
		if err != nil {
			t.Fatal(err)
		}
		want := OrderOutcomeSummary{Attempted: 1, Accepted: 1, FillCoverageIncomplete: true}
		if sum != want {
			t.Fatalf("session A summary = %+v, want %+v", sum, want)
		}
	})
}
