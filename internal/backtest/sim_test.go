package backtest

import (
	"math"
	"testing"
	"time"
)

var p = Params{StopBps: 100, TakeProfitBps: 150, FeeBps: 4, SlippageBps: 1, MaxHold: 4 * time.Hour, Timeframe: 15 * time.Minute}

func at(i int) time.Time { return time.Unix(0, 0).UTC().Add(time.Duration(i) * 15 * time.Minute) }

// up is a bar whose close carries a LONG signal.
func up(i int, o, h, l, c float64) Bar {
	return Bar{Open: at(i), O: o, H: h, L: l, C: c, SMAFast: c - 1, SMASlow: c - 2, ATR: 1, RSI: 60, Ready: true}
}

func one(t *testing.T, bars []Bar, f []Funding) Trade {
	t.Helper()
	ts := Run(bars, f, p)
	if len(ts) != 1 {
		t.Fatalf("trades: %+v", ts)
	}
	return ts[0]
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

func TestEntryIsTheNextOpenAndCostsAreCharged(t *testing.T) {
	// Signal at close 1000, next bar opens at 1010 and reaches the target.
	x := one(t, []Bar{up(0, 1000, 1000, 1000, 1000), up(1, 1010, 1030, 1009, 1012)}, nil)
	if x.Entry != at(1) || x.Reason != "take_profit" || !near(x.GrossBps, 150) || !near(x.NetBps, 140) {
		t.Fatalf("%+v", x)
	}
}

func TestStopWinsWhenOneBarTouchesBoth(t *testing.T) {
	x := one(t, []Bar{up(0, 1000, 1000, 1000, 1000), up(1, 1000, 1030, 980, 1000)}, nil)
	if x.Reason != "stop" || !near(x.GrossBps, -100) {
		t.Fatalf("%+v", x)
	}
}

func TestAGapThroughTheStopFillsAtTheOpen(t *testing.T) {
	x := one(t, []Bar{up(0, 1000, 1000, 1000, 1000), up(1, 1000, 1001, 999, 1000), up(2, 970, 971, 969, 970)}, nil)
	if x.Reason != "stop_gap" || !near(x.GrossBps, -300) {
		t.Fatalf("%+v", x)
	}
}

func TestShortFundingAndTrendExit(t *testing.T) {
	down := func(i int, c float64) Bar {
		return Bar{Open: at(i), O: c, H: c, L: c, C: c, SMAFast: c + 1, SMASlow: c + 2, ATR: 1, RSI: 40, Ready: true}
	}
	turn := down(2, 995)
	turn.SMAFast, turn.SMASlow, turn.RSI = 995, 994, 55
	flat := turn
	flat.Open = at(3)
	x := one(t, []Bar{down(0, 1000), down(1, 1000), turn, flat}, []Funding{{at(0), .01}, {at(2), .0001}})
	// A short RECEIVES a positive rate; the settlement before entry is ignored.
	if x.Long || x.Reason != "trend_cross" || !near(x.GrossBps, 50) || !near(x.NetBps, 41) {
		t.Fatalf("%+v", x)
	}
}

func TestNoEntryAcrossAGapOrBeforeWarmup(t *testing.T) {
	cold := up(0, 1000, 1000, 1000, 1000)
	cold.Ready = false
	if ts := Run([]Bar{cold, up(1, 1000, 1030, 1000, 1000)}, nil, p); len(ts) != 0 {
		t.Fatalf("%+v", ts)
	}
	if ts := Run([]Bar{up(0, 1000, 1000, 1000, 1000), up(5, 1000, 1030, 1000, 1000)}, nil, p); len(ts) != 0 {
		t.Fatalf("%+v", ts)
	}
}
