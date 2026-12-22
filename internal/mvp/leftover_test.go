package mvp

import (
	"context"
	"errors"
	"testing"
)

// closeAtVenue flattens the position OUTSIDE the engine, as a triggered stop,
// a triggered take-profit or a manual close does. The venue keeps the other
// protective orders resting, as Binance Demo did on 2026-12-22.
func (h *synthHarness) closeAtVenue(triggeredSuffix string) {
	h.venue(func(v *SyntheticVenue) {
		v.posUnits, v.entryPx = 0, 0
		for id, a := range v.algos {
			if triggeredSuffix != "" && len(id) > len(triggeredSuffix) && id[len(id)-len(triggeredSuffix):] == triggeredSuffix {
				a.Status = "FINISHED"
			}
		}
	})
}

func TestLeftoverProtectionIsCancelledAfterAVenueSideClose(t *testing.T) {
	for name, suffix := range map[string]string{"stop hit": "-stop", "take-profit hit": "-tp", "manual close": ""} {
		t.Run(name, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			rn := &recordingNotifier{}
			h.rt.notify = rn
			h.command("/start")
			h.stepUntil(3, "filled and protected", filledAndProtected)
			h.rt.run.proposer = &FakeAdapter{AdapterName: "quiet", EntryScript: []FakeReply{{Response: RawResponse{Action: "NO_TRADE", UsageReported: true}}}}
			base := rn.count()
			h.closeAtVenue(suffix)
			for i := 0; i < 3; i++ {
				h.step()
			}
			if left := h.svc.Venue.OpenConditional(); len(left) != 0 {
				t.Fatalf("still resting on a flat account: %v", left)
			}
			if st := h.rt.eng.exposure.State; st != SlotFree {
				t.Fatalf("the slot is stuck at %s, so no new entry and no session close is possible", st)
			}
			if rn.count() == base || rn.kinds[base] != "ปิดโพซิชัน" {
				t.Fatalf("the close was not reported: %v", rn.kinds[base:])
			}
		})
	}
}

func TestOneFlatReadNeverCancelsTheStop(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	before := len(h.svc.Venue.OpenConditional())
	var pos int64
	var px float64
	h.venue(func(v *SyntheticVenue) { pos, px, v.posUnits = v.posUnits, v.entryPx, 0 })
	if _, err := h.rt.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := len(h.svc.Venue.OpenConditional()); n != before {
		t.Fatalf("a single flat answer cancelled protection: %d of %d left", n, before)
	}
	h.venue(func(v *SyntheticVenue) { v.posUnits, v.entryPx = pos, px })
	h.step()
	if n := len(h.svc.Venue.OpenConditional()); n < before || !h.status().Protected {
		t.Fatalf("the position came back without its stop: %d", n)
	}
}

func TestAnOrderThisBotDidNotPlaceIsNotCancelled(t *testing.T) {
	for id, want := range map[string]bool{"qtrs-long-1-stop": true, "qtrs-short-1-s2": true, "web_abc-stop": false, "qtrs-long-1": false} {
		if ownProtection(VenueOrder{ClientOrderID: id}) != want {
			t.Errorf("%s: want %v", id, want)
		}
	}
}

func TestWaitingForTheNextDecisionIsNotReportedAsAFailure(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ruleConfig(t, h.rt.cfg)
	a := &signalAdapter{in: Brief{LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}}
	h.rt.run.proposer = a
	rn := &recordingNotifier{}
	h.rt.notify = rn
	h.command("/start")
	h.stepUntil(5, "rule entry", filledAndProtected)
	base := rn.count()
	h.rt.run.lastAsked = h.now()
	for i := 0; i < 3; i++ {
		if _, err := h.rt.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if n := rn.count() - base; n != 0 {
		t.Fatalf("%d notice(s) while simply waiting: %v", n, rn.kinds[base:])
	}
	// The rule's own CLOSE is both executed and reported.
	a.in = Brief{LastClose: 3580, SMAFast: 3585, SMASlow: 3595, ATR: 10, RSI: 25}
	h.step()
	h.step()
	if h.svc.Venue.Position() != 0 || rn.count() == base || rn.kinds[base] != "ปิดโพซิชัน" {
		t.Fatalf("pos=%v notices=%v", h.svc.Venue.Position(), rn.kinds[base:])
	}
}

func TestASignalShutdownClosesAFlatSessionOnly(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	flat := newSynthHarness(t, ScenarioNominal, nil)
	flat.command("/start")
	if err := flat.rt.shutdownSafety(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if !flat.rt.eng.sessionFinalized || !flat.rt.eng.sessionClosedFlat {
		t.Fatal("a flat session was left STARTED by a signal shutdown")
	}

	held := newSynthHarness(t, ScenarioNominal, nil)
	held.command("/start")
	held.stepUntil(3, "filled and protected", filledAndProtected)
	if err := held.rt.shutdownSafety(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if held.rt.eng.sessionFinalized {
		t.Fatal("an open position must keep its session, so a restart can resume it")
	}
}

func TestAnEntryClosedWhileTheProcessWasDownDoesNotStayAmbiguous(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	h.stepUntil(3, "filled and protected", filledAndProtected)
	id := h.rt.eng.PersistedIntent().ClientOrderID
	h.closeAtVenue("")
	// What a restart restores for an episode that is still open.
	h.rt.eng.exposure = Exposure{State: SlotAmbiguous, Side: SideLong, ClientID: id}
	h.command("/stop")
	if _, err := h.rt.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.rt.eng.exposure.State != SlotAmbiguous || len(h.svc.Venue.OpenConditional()) != 2 {
		t.Fatal("one flat read must decide nothing")
	}
	d := h.rt.cfg.Discord
	if r := h.rt.ctl.Handle(context.Background(), Command{Name: "/start", UserID: d.OwnerUserID, ChannelID: d.ChannelID,
		GuildID: d.GuildID, InteractionID: "early", AtUTC: h.now()}); r.Accepted {
		t.Fatal("/start was accepted while the previous session was unsettled")
	}
	for i := 0; i < 4; i++ {
		h.step()
	}
	if s := h.rt.eng.exposure.State; s != SlotFree || len(h.svc.Venue.OpenConditional()) != 0 || !h.rt.eng.sessionClosedFlat {
		t.Fatalf("slot=%s resting=%v closed=%v", s, h.svc.Venue.OpenConditional(), h.rt.eng.sessionClosedFlat)
	}
}

func TestWaitingForTheNextEntryDecisionIsNotReportedAsAFailure(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ruleConfig(t, h.rt.cfg)
	// A sideways market: the rule answers NO_TRADE, then waits for its cadence.
	h.rt.run.proposer = &signalAdapter{in: Brief{LastClose: 3600, SMAFast: 3600, SMASlow: 3600, ATR: 10, RSI: 50}}
	rn := &recordingNotifier{}
	h.rt.notify = rn
	h.command("/start")
	for i := 0; i < 3; i++ {
		rep, err := h.rt.Step(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Log(rep.Detail)
	}
	if h.rt.run.lastAsked.IsZero() {
		t.Fatal("the rule was never asked, so this test proves nothing")
	}
	if rn.count() != 0 {
		t.Fatalf("notices while simply waiting: %v", rn.kinds)
	}
	// A genuine failure is still reported.
	h.rt.run.proposer = &FakeAdapter{AdapterName: "down", EntryScript: []FakeReply{{Err: ErrProviderUnavailable}}}
	h.rt.run.lastAsked = h.now().Add(-*h.rt.cfg.AI.ProposalInterval)
	if _, err := h.rt.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if rn.count() != 1 {
		t.Fatalf("a real entry failure must notify once: %v", rn.kinds)
	}
}
