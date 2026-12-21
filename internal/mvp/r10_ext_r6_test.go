package mvp

import (
	"context"
	"fmt"
	"github.com/jackc/pgx/v5"
	"testing"
	"time"
)

func TestExtR6SQLSettlementRemainsFreeButCannotRestart(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	base := r2VerifyBaseline(t, ctx, pool)
	t.Log("before", base)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		w := &extR5SettlementAuditFail{PGConn: tx}
		db, err := NewPGStore(w, ExtVersion)
		if err != nil {
			t.Fatal(err)
		}
		at := loopbackAt.Add(-time.Minute)
		in := Intent{SessionID: "r6", IntentID: "r6-intent", ClientOrderID: "r6-client", Symbol: "BTCUSDT", Side: SideLong, BaseQty: .001, ReferencePx: 60000, StopPrice: 59700, TakeProfit: 60450, CreatedUTC: at}
		if err := db.OpenSession(ctx, in.SessionID, at, ExtVersion); err != nil {
			t.Fatal(err)
		}
		if err := db.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		h := newExtR4Harness(t, ActionLong, nil)
		h.rt.run.db = db
		h.rt.eng.recorder = db
		b := trialTest(t)
		if b.advance("long") != nil || b.bind(h.svc.Process) != nil {
			t.Fatal("bind")
		}
		if r, e := (&ExtTrial{book: b}).StartStage(ctx, h.svc.Process); r.Accepted || e == nil {
			t.Fatal("startup admitted")
		}
		h.rt.eng.SetHealth(Health{DatabaseAvailable: true, AIAvailable: true, ControlState: ControlStopped})
		d := h.rt.cfg.Discord
		r := h.rt.ctl.Handle(ctx, Command{Name: "/start", InteractionID: "later", UserID: d.OwnerUserID, ChannelID: d.ChannelID, GuildID: d.GuildID, AtUTC: h.now()})
		st := h.status()
		tr, e := db.EntryTrail(ctx, in.ClientOrderID)
		t.Logf("faults=%d later=%v refusal=%q slot=%s unresolved=%v audit=%v", w.failures, r.Accepted, r.Refusal, st.SlotState, tr.Unresolved, st.AuditIncomplete)
		if e != nil || tr.Unresolved || w.failures != 1 || r.Accepted || st.DatabaseAvailable || st.SlotState != string(SlotFree) || len(st.AuditIncomplete) == 0 || len(h.svc.Venue.Mutations()) != 0 {
			t.Fatal("settlement or admission invariant")
		}
	})
	if after := r2VerifyBaseline(t, ctx, pool); after != base {
		t.Fatal("changed baseline")
	} else {
		t.Log("after", after)
	}
}

func TestExtR6SafetyReserveAcrossHandles(t *testing.T) {
	h := newDiscordHarness(t)
	b := trialTest(t)
	if b.advance("long") != nil {
		t.Fatal("advance")
	}
	h.recv.ctl.trial = b
	h.post(h.ownerBody("first", "start"), nil)
	if h.recv.ctl.Status(context.Background()).ControlState != ControlStarted {
		t.Fatal("start")
	}
	for i := 0; i < 107; i++ {
		w := h.post(fmt.Sprintf(`{"type":1,"id":"%d"}`, i), nil)
		if w.Code != 200 || w.Body.Len() == 0 {
			t.Fatal(i)
		}
	}
	peer := resumeTrial(t, b)
	if peer.admit() {
		t.Fatal("admission open")
	}
	d := h.cfg.Discord
	for _, body := range []string{h.ownerBody("status", "status"), interactionBody("wrong", "stop", "foreign", d.ChannelID, d.GuildID, d.ApplicationID), `{"type":1}`, h.ownerBody("first", "start")} {
		if w := h.post(body, nil); w.Code != 503 {
			t.Fatal("ordinary reply in reserve", w.Code)
		}
	}
	if w := h.post(h.ownerBody("stop", "stop"), nil); w.Code != 200 || h.recv.ctl.Status(context.Background()).ControlState != ControlStopped {
		t.Fatal("stop")
	}
	h2 := newDiscordHarness(t)
	h2.recv.ctl.trial = peer
	if w := h2.post(h2.ownerBody("stop", "stop"), nil); w.Code != 503 || h2.recv.Accepted != 0 {
		t.Fatal("replayed control")
	}
	for i := 0; i < 11; i++ {
		if w := h.post(h.ownerBody(fmt.Sprint(i), "stop"), nil); w.Code != 200 {
			t.Fatal("reserve", i)
		}
	}
	if w := h.post(h.ownerBody("spent", "stop"), nil); w.Code != 503 || b.counts["discord"] != 120 {
		t.Fatal("ceiling")
	}
	t.Log("final", b.counts)
}

func TestExtR6NoUnpinnedNullOrArbitraryRepoint(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	reg, b := extRegistrar(t, stub, ExtAuthBot)
	ctx := context.Background()
	old := stub.endpoint
	if _, e := reg.SetInteractionsEndpoint(ctx, "", true); e == nil || stub.endpoint != old {
		t.Fatal("unpinned null")
	}
	if _, e := reg.SetInteractionsEndpoint(ctx, "https://trial.example/i", true); e != nil {
		t.Fatal(e)
	}
	for _, v := range []string{"", "https://other.example/i"} {
		if _, e := reg.SetInteractionsEndpoint(ctx, v, true); e == nil {
			t.Fatal("arbitrary mutation")
		}
	}
	if _, e := reg.SetInteractionsEndpoint(ctx, old, true); e != nil || stub.endpoint != old {
		t.Fatal("restore")
	}
	r, empty := extRegistrar(t, stub, ExtAuthBot)
	empty.now = func() time.Time { return b.until.Add(time.Second) }
	before := len(stub.methods)
	if _, e := r.SetInteractionsEndpoint(ctx, "", true); e == nil || len(stub.methods) != before {
		t.Fatal("unpinned grace")
	}
}
