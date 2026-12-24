package mvp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func risingBars(end time.Time, tf time.Duration, n int, step float64) []Bar {
	bars := make([]Bar, n)
	for i := range bars {
		o := end.Add(-time.Duration(n-i) * tf)
		c := 3600 + step*float64(i)
		bars[i] = Bar{OpenTimeUTC: o, CloseTimeExclusive: o.Add(tf), Open: c, High: c + 1, Low: c - 1, Close: c, Volume: 1}
	}
	return bars
}

func fixedFrame(name string, side Side, at time.Time) *higherFrame {
	return &higherFrame{name: name, tf: time.Hour, side: side, closed: at,
		fetch: func(context.Context, time.Time, time.Time) ([]Bar, error) { return nil, errors.New("offline") }}
}

func TestAnyOneHigherTimeframeConfirmsAnEntry(t *testing.T) {
	for name, c := range map[string]struct {
		m15, h1 Side
		by      string
	}{
		"both":            {SideLong, SideLong, "15m,1h"},
		"only 15m":        {SideLong, SideShort, "15m"},
		"only 1h":         {"", SideLong, "1h"},
		"neither":         {"", "", ""},
		"both against it": {SideShort, SideShort, ""},
	} {
		r := &Runtime{cfg: frequentConfig(t), higher: higherFrames{fixedFrame("15m", c.m15, fixedNow), fixedFrame("1h", c.h1, fixedNow)}}
		s := Snapshot{Setup: &PullbackSetup{Frequent: true, Via: viaDip, Side: SideLong}}
		r.confirmSetup(context.Background(), &s, fixedNow)
		sig, why := pullbackEntry(s.Setup)
		if got := strings.Join(s.Setup.ConfirmedBy, ","); got != c.by || s.Setup.ready() != (c.by != "") || (string(sig) == "LONG") != (c.by != "") {
			t.Errorf("%s: confirmed by %q, answer %s (%s)", name, got, sig, why)
		}
		lost, _ := r.confirmationLost(Exposure{Side: SideLong})
		if lost != (c.by == "") {
			t.Errorf("%s: exit %v", name, lost)
		}
	}
}

func TestMissingHigherDataBlocksEntriesButNeverCloses(t *testing.T) {
	old := fixedNow.Add(-2 * time.Hour)
	for name, h := range map[string]higherFrames{
		"not wired": nil,
		"stale":     {fixedFrame("15m", SideLong, old), fixedFrame("1h", SideLong, old)},
		"half":      {fixedFrame("15m", SideShort, fixedNow), fixedFrame("1h", SideLong, old)},
	} {
		r := &Runtime{cfg: frequentConfig(t), higher: h}
		s := Snapshot{Setup: &PullbackSetup{Frequent: true, Via: viaDip, Side: SideLong}}
		r.confirmSetup(context.Background(), &s, fixedNow)
		if s.Setup.ready() {
			t.Errorf("%s: an entry without data", name)
		}
		if lost, _ := r.confirmationLost(Exposure{Side: SideLong}); lost {
			t.Errorf("%s: closed without data", name)
		}
	}
}

func TestAHigherTimeframeIsReadOncePerCandle(t *testing.T) {
	calls, fail, step := 0, false, 1.0
	now := fixedNow.UTC().Truncate(time.Hour)
	f := &higherFrame{name: "1h", tf: time.Hour, fetch: func(_ context.Context, from, to time.Time) ([]Bar, error) {
		calls++
		if fail {
			return nil, errors.New("offline")
		}
		if n := to.Sub(from) / time.Hour; n < 480 || n > 481 {
			t.Fatalf("asked for %d candles", n)
		}
		return risingBars(to.Truncate(time.Hour), time.Hour, 480, step), nil
	}}
	h := higherFrames{f}
	look := func(at time.Time, side Side, known bool, want int) {
		t.Helper()
		got := h.trends(context.Background(), at)[0]
		if got.Side != side || got.Known != known || calls != want {
			t.Fatalf("at %s: %+v after %d reads, want %q %v %d", at.Format("15:04:05"), got, calls, side, known, want)
		}
	}
	look(now.Add(time.Second), SideLong, true, 1)
	look(now.Add(59*time.Minute), SideLong, true, 1)
	step = -1
	look(now.Add(time.Hour+time.Second), SideShort, true, 2)
	fail = true
	look(now.Add(2*time.Hour+time.Second), SideShort, true, 3) // keeps the last candle
	look(now.Add(2*time.Hour+10*time.Second), SideShort, true, 3)
	look(now.Add(2*time.Hour+40*time.Second), SideShort, true, 4)
	look(now.Add(3*time.Hour), "", false, 5) // too old to use
	fail, step = false, 0
	look(now.Add(3*time.Hour+time.Minute), "", true, 6) // flat: known, no direction
}

func TestAPositionIsClosedWhenNoHigherTimeframeSupportsIt(t *testing.T) {
	h, _, rn := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	pol := *frequentConfig(t).Strategy
	pol.Entry, pol.ProfitLock = "", nil // only the confirmation is under test
	h.rt.cfg.Strategy = &pol
	far := h.rt.now().Add(24 * time.Hour)
	m15, h1 := fixedFrame("15m", SideShort, far), fixedFrame("1h", SideLong, far)
	h.rt.higher = higherFrames{m15, h1}
	h.cycle()
	if h.svc.Venue.Position() == 0 {
		t.Fatalf("closed although 1h still supports it: %s", titles(rn))
	}
	h1.side = ""
	h.cycle()
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 || !strings.Contains(titles(rn), "กราฟใหญ่ไม่หนุนแล้ว") {
		t.Fatalf("position %v: %s", h.svc.Venue.Position(), titles(rn))
	}
	if h.status().ControlState != ControlStarted {
		t.Fatal("the bot must keep running")
	}
}

func TestConfirmSettingsAreValidated(t *testing.T) {
	if got := frequentConfig(t).Strategy.Confirm; got == nil || strings.Join(got.Timeframes, ",") != "15m,1h" {
		t.Fatalf("the policy confirms with %+v", got)
	}
	for name, frames := range map[string][]string{
		"none": {}, "unknown": {"7m"}, "not higher": {"5m"}, "order": {"1h", "15m"}, "twice": {"15m", "15m"},
	} {
		c := frequentConfig(t)
		c.Strategy.Confirm.Timeframes = frames
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	c := pullbackConfig(t)
	c.Strategy.Confirm = &ConfirmPolicy{Timeframes: []string{"1h"}}
	if c.Validate() == nil {
		t.Error("the pullback entry does not support it")
	}
}

func TestTheStatusShowsTheHigherTimeframes(t *testing.T) {
	p := &PullbackSetup{Frequent: true, Via: viaDip, Side: SideLong, Unconfirmed: true,
		Higher: []FrameTrend{{"15m", SideShort, true}, {"1h", "", false}}}
	got := EntrySignal{CandleCloseUTC: fixedNow, Setup: p}.line()
	for _, want := range []string{"15m ลง", "1h ยังไม่มีข้อมูล", "รอ 15m หรือ 1h"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in %s", want, got)
		}
	}
}
