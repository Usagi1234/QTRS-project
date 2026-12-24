package mvp

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// 2026-12-24: a refused timestamp latched the exit, the latch was restored
// after every restart, and the Owner's close button could never work.
func TestTheCloseButtonTriesAgainAfterARestoredExitLatch(t *testing.T) {
	h, _, rn := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	open := rn.cards[len(rn.cards)-1]
	e := h.rt.Engine()
	e.RestoreLatch(LatchExit, e.exposureFingerprint(), "restored from the recorded latch", h.now())
	if err := e.ExitPosition(context.Background(), "a rule", h.rt.sleep); err == nil || h.svc.Venue.Position() == 0 {
		t.Fatalf("the loop itself must still respect the latch: %v", err)
	}
	h.press(open.Buttons[0].ID)
	h.cycle()
	if h.svc.Venue.Position() != 0 || !strings.Contains(titles(rn), "กดปิดจากปุ่ม") {
		t.Fatalf("not closed: %s", titles(rn))
	}
	if len(e.Latches()) != 0 {
		t.Fatalf("%v", e.Latches())
	}
}

func TestASlowStartAnswersInTimeAndPostsItsResultLater(t *testing.T) {
	h := newDiscordHarness(t)
	short := 30 * time.Millisecond
	h.cfg.Discord.CommandTimeout = &short
	late := make(chan Card, 1)
	h.recv.late = func(c Card) { late <- c }

	h.recv.ctl.serial.Lock() // a cycle is reading the exchange
	w := h.post(h.ownerBody("start-slow", "start"), nil)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "กำลังเริ่ม") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	h.recv.ctl.serial.Unlock()
	select {
	case c := <-late:
		if !strings.Contains(c.Title, "เริ่มเทรดแล้ว") {
			t.Fatalf("%+v", c)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the result was never posted")
	}
}

func TestAQuickStartStillAnswersDirectly(t *testing.T) {
	h := newDiscordHarness(t)
	h.recv.late = func(c Card) { t.Errorf("posted twice: %+v", c) }
	if w := h.post(h.ownerBody("start-quick", "start"), nil); !strings.Contains(w.Body.String(), "เริ่มเทรดแล้ว") {
		t.Fatal(w.Body.String())
	}
}
