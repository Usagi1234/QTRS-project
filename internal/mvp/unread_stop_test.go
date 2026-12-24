package mvp

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// outage makes the exchange unreadable for a number of one-minute cycles.
func (h *synthHarness) outage(minutes int) {
	h.t.Helper()
	h.venue(func(v *SyntheticVenue) { v.readFailuresLeft = 1 << 20 })
	for i := 0; i < minutes; i++ {
		h.minute()
	}
	h.venue(func(v *SyntheticVenue) { v.readFailuresLeft = 0 })
}

func (h *synthHarness) minute() {
	h.clock.Add(int64(time.Minute))
	_, _ = h.rt.Step(context.Background())
}

func TestAnUnreadableExchangeDoesNotCloseAStoppedPosition(t *testing.T) {
	h, _, rn := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	held, sent := h.svc.Venue.Position(), len(h.svc.Venue.Mutations())
	h.venue(func(v *SyntheticVenue) { v.readFailuresLeft = 1 << 20 })
	h.minute()
	if strings.Contains(titles(rn), "เช็คไม้กับ Binance ไม่ได้") {
		t.Fatal("a short failure was reported")
	}
	for i := 0; i < 10; i++ {
		h.minute()
	}
	st := h.status()
	if st.EmergencyExitRequired || st.EmergencyHalt != "" || !st.StopUnread || st.NewEntryAllowed || st.Protected {
		t.Fatalf("during the outage: %+v", st)
	}
	if n := strings.Count(titles(rn), "เช็คไม้กับ Binance ไม่ได้"); n != 1 || strings.Contains(titles(rn), "ปิดฉุกเฉิน") {
		t.Fatalf("%d notices: %s", n, titles(rn))
	}
	if c := replyCard(h.rt.cfg, CommandResult{Command: "/status", Accepted: true, Status: &st}); strings.Contains(fmt.Sprint(c), "ไม่มี SL") {
		t.Fatalf("/status says there is no stop: %+v", c)
	}
	h.venue(func(v *SyntheticVenue) { v.readFailuresLeft = 0 })
	h.minute()
	st = h.status()
	if h.svc.Venue.Position() != held || !st.Protected || st.StopUnread || len(h.svc.Venue.Mutations()) != sent {
		t.Fatalf("after the outage: %+v, sent %v", st, h.svc.Venue.Mutations()[sent:])
	}
	if !strings.Contains(titles(rn), "เช็คไม้กับ Binance ได้แล้ว") {
		t.Fatal(titles(rn))
	}
}

func TestAStopFoundMissingAfterAnOutageIsReplaced(t *testing.T) {
	h, _, _ := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	h.venue(func(v *SyntheticVenue) { v.algos = map[string]*synAlgo{} })
	h.outage(5)
	h.minute()
	h.minute()
	if st := h.status(); !st.Protected || h.svc.Venue.Position() == 0 || st.EmergencyHalt != "" {
		t.Fatalf("the missing stop was not placed again: %+v", st)
	}
}

func TestOnlyAVerifiedStopIsReliedOnDuringAnOutage(t *testing.T) {
	cfg := loopbackConfig(t)
	for name, edit := range map[string]func(*Exposure){
		"verified":      func(*Exposure) {},
		"no stop":       func(x *Exposure) { x.Protection.StopConfirmed = false },
		"too small":     func(x *Exposure) { x.Protection.CoveredBaseQty = 0.5 },
		"still filling": func(x *Exposure) { x.State, x.PendingBaseQty = SlotPartiallyFilled, 1 },
		"closing":       func(x *Exposure) { x.State = SlotClosing },
	} {
		x := Exposure{State: SlotFilled, Side: SideLong, FilledBaseQty: 1, OpenedUTC: fixedNow,
			Protection: ProtectionState{StopConfirmed: true, StopPrice: 90, CoveredBaseQty: 1, LastVerifiedUTC: fixedNow}}
		edit(&x)
		e := &Engine{cfg: cfg, exposure: x}
		e.invalidateIncompleteRead(nil, fixedNow)
		if got, want := !e.exposure.Protection.UnreadSince.IsZero(), name == "verified"; got != want ||
			got == !e.exposure.Protection.UnprotectedSince.IsZero() {
			t.Errorf("%s: %+v", name, e.exposure.Protection)
		}
		if name != "verified" {
			continue
		}
		// A position that grew is no longer covered by that stop.
		e.invalidateIncompleteRead(&VenuePosition{Side: SideLong, BaseQty: 2, EntryPrice: 100}, fixedNow.Add(time.Minute))
		if p := e.exposure.Protection; !p.UnreadSince.IsZero() || p.UnprotectedSince.IsZero() {
			t.Errorf("grown: %+v", p)
		}
	}
}

func TestActionLinesReachTheLogWithoutSignedQueries(t *testing.T) {
	var got []string
	r := &Runtime{diag: func(_ string, a ...any) { got = append(got, a[0].(string)) }}
	for i := 0; i < 3; i++ {
		r.act("read failed: Get \"https://x/fapi/v3/positionRisk?timestamp=1&signature=abc\": timeout")
	}
	r.act("other")
	if len(got) != 2 || strings.Contains(got[0], "abc") || !strings.Contains(got[0], "timeout") {
		t.Fatal(got)
	}
}
