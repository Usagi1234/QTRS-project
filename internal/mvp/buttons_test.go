package mvp

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"
)

var (
	upBrief   = Brief{LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}
	downBrief = Brief{LastClose: 3580, SMAFast: 3585, SMASlow: 3595, ATR: 10, RSI: 25}
	flatBrief = Brief{LastClose: 3600, SMAFast: 3600, SMASlow: 3600, ATR: 10, RSI: 50}
)

// buttonRig is a started rule-mode runtime whose cards are recorded.
func buttonRig(t *testing.T, in Brief) (*synthHarness, *signalAdapter, *cardRecorder) {
	t.Helper()
	h := newSynthHarness(t, ScenarioNominal, nil)
	ruleConfig(t, h.rt.cfg)
	a, rn := &signalAdapter{in: in}, &cardRecorder{}
	h.rt.run.proposer, h.rt.notify = a, rn
	h.command("/start")
	return h, a, rn
}

func (h *synthHarness) press(id string) Card {
	h.t.Helper()
	p, ok := parsePress(id)
	if !ok {
		h.t.Fatalf("the button id %q was not understood", id)
	}
	d := h.rt.cfg.Discord
	p.cmd = Command{Name: "button", UserID: d.OwnerUserID, ChannelID: d.ChannelID, GuildID: d.GuildID,
		InteractionID: fmt.Sprintf("press-%d-%s", h.clock.Load(), id), AtUTC: h.now()}
	return h.rt.ctl.Press(p)
}

func (h *synthHarness) longID(until time.Duration) string {
	return entryButtons(h.now().Add(until), 1, 1e8)[0].ID
}

// cycle runs one step just after a candle close, as a live cycle does. Exactly
// on the boundary the window does not count as stale and is not re-read.
func (h *synthHarness) cycle() {
	h.t.Helper()
	h.clock.Add(int64(time.Second))
	h.step()
}

func titles(n *cardRecorder) string {
	var s []string
	for _, c := range n.cards {
		s = append(s, c.Title+"|"+c.Text)
	}
	return strings.Join(s, "\n")
}

func TestTheCloseButtonClosesOnlyItsOwnPosition(t *testing.T) {
	h, a, rn := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	open := rn.cards[len(rn.cards)-1]
	if len(open.Buttons) != 1 || !strings.HasPrefix(open.Buttons[0].ID, "qtrs-close:qtrs-long-") {
		t.Fatalf("%+v", open.Buttons)
	}
	st := h.status()
	if b := replyCard(h.rt.cfg, CommandResult{Command: "/status", Accepted: true, Status: &st}).Buttons; len(b) != 1 || b[0].ID != open.Buttons[0].ID {
		t.Fatalf("/status must offer the same close: %+v", b)
	}
	h.press("qtrs-close:qtrs-long-1")
	h.cycle()
	if h.svc.Venue.Position() == 0 || !strings.Contains(titles(rn), "ปิดไปแล้ว") {
		t.Fatalf("a button of another position acted: %s", titles(rn))
	}
	if c := h.press(open.Buttons[0].ID); c.Color == cardRed {
		t.Fatalf("%+v", c)
	}
	if c := h.press(open.Buttons[0].ID); c.Color != cardRed {
		t.Fatalf("a second press must not queue another close: %+v", c)
	}
	a.in = flatBrief
	h.cycle()
	h.cycle()
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 || !strings.Contains(titles(rn), "กดปิดจากปุ่ม") {
		t.Fatalf("not closed: %s", titles(rn))
	}
	if h.status().ControlState != ControlStarted {
		t.Fatal("selling must not stop the bot")
	}
}

func TestAnEntryButtonOpensAProtectedPositionTheTrendRuleLeavesAlone(t *testing.T) {
	h, a, rn := buttonRig(t, flatBrief)
	h.cycle()
	h.cycle()
	if h.svc.Venue.Position() != 0 {
		t.Fatal("the rules must not have entered")
	}
	h.press(h.longID(time.Hour))
	a.in = downBrief // against a LONG
	h.cycle()
	if st := h.status(); !filledAndProtected(st) || st.Side != string(SideLong) || !strings.HasPrefix(st.PositionRef, ownerEntryPrefix) {
		t.Fatalf("%+v\n%s", st, titles(rn))
	}
	if !strings.Contains(titles(rn), "เปิด LONG · XAUUSDT|เปิดจากปุ่ม") {
		t.Fatal(titles(rn))
	}
	h.cycle()
	if h.svc.Venue.Position() <= 0 {
		t.Fatal("the trend rule closed a position the Owner chose")
	}
	h.press(h.longID(time.Hour)) // never a second position
	h.cycle()
	if n := strings.Count(strings.Join(h.svc.Venue.Mutations(), "\n"), "SubmitEntry"); n != 1 || !strings.Contains(titles(rn), "เปิดได้ทีละไม้") {
		t.Fatalf("entries=%d %s", n, titles(rn))
	}
}

func TestAnEntryButtonIsRefusedByTheOrdinaryGates(t *testing.T) {
	for name, c := range map[string]struct {
		do   func(h *synthHarness)
		want string
	}{
		"stopped": {func(h *synthHarness) { h.command("/stop"); h.press(h.longID(time.Hour)) }, "ยังไม่ได้สั่ง /start"},
		"price":   {func(h *synthHarness) { h.press(entryButtons(h.now().Add(time.Hour), 1, 2)[0].ID) }, "ไปเลย TP หรือ SL"},
		"late": {func(h *synthHarness) {
			h.press(h.longID(time.Minute))
			h.clock.Add(int64(h.tf))
		}, "หมดเวลาก่อนถึงจังหวะเข้า"},
	} {
		t.Run(name, func(t *testing.T) {
			h, _, rn := buttonRig(t, flatBrief)
			h.cycle()
			c.do(h)
			h.cycle()
			if h.svc.Venue.Position() != 0 || !strings.Contains(titles(rn), c.want) || h.rt.ctl.presses.waitingEntry() != nil {
				t.Fatalf("%s", titles(rn))
			}
		})
	}
}

func TestAnEntryPressedMidCandleWaitsForTheClose(t *testing.T) {
	h, _, rn := buttonRig(t, flatBrief)
	h.cycle()
	h.clock.Add(int64(h.tf / 2))
	if c := h.press(h.longID(2 * h.tf)); !strings.Contains(c.Text, "แท่งปิด") {
		t.Fatalf("%+v", c)
	}
	if _, err := h.rt.Step(context.Background()); err != nil {
		t.Fatal(err)
	}
	if h.svc.Venue.Position() != 0 || h.rt.ctl.presses.waitingEntry() == nil {
		t.Fatalf("the press must wait: %s", titles(rn))
	}
	h.clock.Add(int64(h.tf - h.tf/2))
	h.svc.Venue.advance(h.now())
	h.cycle()
	if h.svc.Venue.Position() <= 0 {
		t.Fatalf("the press was lost: %s %v", titles(rn), h.status().EntryBlockers)
	}
	h.clock.Add(int64(h.tf / 2))
	if c := h.press(h.longID(time.Minute)); c.Color != cardRed {
		t.Fatalf("a button with no candle left must be refused at once: %+v", c)
	}
}

func TestAPressWakesTheLoop(t *testing.T) {
	h, _, _ := buttonRig(t, flatBrief)
	h.rt.sleep = sleepCtx
	done := make(chan error, 1)
	go func() { done <- h.rt.pause(context.Background(), time.Minute) }()
	h.press("qtrs-close:x")
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the loop slept through the press")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if h.rt.pause(ctx, time.Minute) == nil {
		t.Fatal("an ended context must still end the loop")
	}
}

func TestOnlyWellFormedButtonsAreUnderstood(t *testing.T) {
	for _, id := range []string{"", "qtrs-close:", "qtrs-close:a b", "qtrs-long:1:2", "qtrs-long:1:3:2", "qtrs-long:1:NaN:NaN",
		"qtrs-long:x:1:2", "qtrs-long:1:-1:2", "qtrs-buy-placeholder", "other:1:2:3"} {
		if p, ok := parsePress(id); ok {
			t.Errorf("%q was accepted as %+v", id, p)
		}
	}
	for _, b := range append(entryButtons(advisorT0, 3654, 3582), closeButton(SideShort, "qtrs-ms-1766000000000000000")...) {
		if p, ok := parsePress(b.ID); !ok || len(b.ID) > 100 {
			t.Errorf("%q -> %+v", b.ID, p)
		}
	}
	// The protective orders append up to five characters; Binance allows 36.
	if id := entryClientID(SideShort, true, time.Now()); len(id)+len("-stop") > 36 || !openedByOwner(Exposure{ClientID: id}) {
		t.Error(id)
	}
	if openedByOwner(Exposure{ClientID: entryClientID(SideShort, false, time.Now())}) {
		t.Error("an automatic entry was taken for the Owner's")
	}
}

func (h *discordHarness) componentBody(id, customID, user, perms string) string {
	d := h.cfg.Discord
	return fmt.Sprintf(`{"id":%q,"application_id":%q,"type":3,"guild_id":%q,"channel_id":%q,"token":"tok",`+
		`"message":{"id":"900"},"member":{"permissions":%q,"user":{"id":%q}},"data":{"custom_id":%q}}`,
		id, d.ApplicationID, d.GuildID, d.ChannelID, perms, user, customID)
}

func TestAPressGoesThroughTheTransportChecks(t *testing.T) {
	h := newDiscordHarness(t)
	owner := h.cfg.Discord.OwnerUserID
	body := h.componentBody("b1", "qtrs-close:qtrs-long-1", owner, "0")
	if w := h.post(h.componentBody("b0", "qtrs-close:qtrs-long-1", "stranger", "0"), nil); !strings.Contains(w.Body.String(), `"flags":64`) {
		t.Fatal(w.Body.String())
	}
	if h.recv.ctl.presses.close != nil {
		t.Fatal("a stranger's press was accepted")
	}
	w := h.post(body, nil)
	if p := h.recv.ctl.presses.close; w.Code != http.StatusOK || p == nil || p.ref != "qtrs-long-1" || p.cmd.InteractionID != "b1" ||
		p.cmd.UserID != owner || strings.Contains(w.Body.String(), `"flags"`) {
		t.Fatalf("%s", w.Body.String())
	}
	h.recv.ctl.presses.close = nil
	if w := h.post(body, nil); !strings.Contains(w.Body.String(), "ทำไปแล้ว") || h.recv.ctl.presses.close != nil {
		t.Fatal("a redelivered press acted again")
	}
}
