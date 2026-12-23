package mvp

import (
	"context"
	"strings"
	"testing"
	"time"
)

func signalHarness(t *testing.T) (*synthHarness, func(time.Duration) (StatusReport, string)) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ruleConfig(t, h.rt.cfg)
	h.command("/start")
	e := h.rt.eng
	closed := h.now().Truncate(h.tf)
	// The candle of 2026-12-23 02:15: a downtrend whose price closed back above
	// the fast average.
	e.SetSnapshot(Snapshot{LastClosedCloseUTC: closed, LastClose: 3599.99, SMAFast: 3596.82, SMASlow: 3602.70,
		ATR: 5.4, RSI: 34.6, Readiness: Readiness{ReadyForNewEntry: true}})
	e.health.FeedLive = true
	return h, func(after time.Duration) (StatusReport, string) {
		h.clock.Store(closed.Add(after).UnixNano())
		st := h.rt.ctl.Status(context.Background())
		return st, cardText(replyCard(h.rt.cfg, CommandResult{Command: "/status", Accepted: true, Status: &st}))
	}
}

func TestStatusSaysWhichEntryConditionIsMissing(t *testing.T) {
	h, at := signalHarness(t)
	st, card := at(5 * time.Minute)
	s := st.Signal
	if s == nil || s.Side != "SHORT" || !s.TrendOK || s.PriceOK || !s.RSIOK || s.Complete || !s.WaitingForCandle {
		t.Fatalf("%+v", s)
	}
	for _, want := range []string{"สัญญาณ SHORT", "✅ เทรนด์", "❌ ราคาไม่ต่ำกว่าเส้น SMA9", "✅ RSI 34.6", "เช็คครั้งต่อไป",
		s.CandleCloseUTC.Add(h.tf).In(thaiZone).Format("15:04")} {
		if !strings.Contains(card, want) {
			t.Errorf("missing %q: %s", want, card)
		}
	}
	// Waiting for a candle is normal, so it is not reported as broken data. The
	// gate itself still refuses.
	if strings.Contains(card, "ข้อมูลราคาไม่พร้อม") || st.NewEntryAllowed {
		t.Fatalf("allowed=%t %s", st.NewEntryAllowed, card)
	}
}

// Real data trouble must never be hidden behind "waiting for the next candle".
func TestRealDataTroubleIsNotShownAsWaiting(t *testing.T) {
	h, at := signalHarness(t)
	h.rt.eng.health.FeedUsable, h.rt.eng.health.FeedLive = false, false
	if st, card := at(5 * time.Minute); st.Signal.WaitingForCandle || !strings.Contains(card, "ข้อมูลราคาไม่พร้อม") {
		t.Fatalf("an offline feed was hidden: %s", card)
	}
	h.rt.eng.health.FeedLive = true
	if st, _ := at(h.tf + 10*time.Minute); st.Signal.WaitingForCandle {
		t.Fatal("a candle that never arrived was shown as waiting")
	}
	h.rt.eng.snapshot.Readiness = Readiness{Blockers: []string{"the warmup window has 9 missing bars"}}
	if st, _ := at(5 * time.Minute); st.Signal.WaitingForCandle {
		t.Fatal("missing bars were hidden")
	}
}

func TestTheNextCheckIsNeverInThePast(t *testing.T) {
	h, at := signalHarness(t)
	for _, d := range []time.Duration{time.Minute, h.tf + time.Minute, 3*h.tf + 14*time.Minute} {
		st, _ := at(d)
		if late := h.now().Sub(st.Signal.NextCheckUTC); late > *h.rt.cfg.Risk.MaxDataAge {
			t.Errorf("after %s the next check is %s ago", d, late)
		}
	}
}
