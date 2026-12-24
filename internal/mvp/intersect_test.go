package mvp

import (
	"math"
	"strings"
	"testing"
	"time"
)

func intersectConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules_15m_intersect.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestIntersectPolicyKeepsTheOwnerLimits(t *testing.T) {
	c := intersectConfig(t)
	if *c.Risk.Capital.CapitalUSD != 500 || *c.Risk.Capital.AllInPerTradeBudgetQuote != 20 || *c.Risk.MaxPositionNotionalQuote != 101.8 ||
		*c.Account.ExpectedLeverage != 20 || *c.Risk.MaxDailyLossQuote != 25 || *c.Risk.MaxTotalLossQuote != 10 ||
		*c.Risk.MaxConcurrentPositions != 1 || c.Strategy.Window != 24*time.Hour {
		t.Fatal("the policy does not match the Owner's limits")
	}
	for name, edit := range map[string]func(*Config){
		"5m candles":     func(c *Config) { c.Feed.Timeframe = "5m" },
		"no window":      func(c *Config) { c.Strategy.Window = 0 },
		"long window":    func(c *Config) { c.Strategy.Window = 25 * time.Hour },
		"no target":      func(c *Config) { c.Strategy.TargetR = 0 },
		"other strategy": func(c *Config) { c.Strategy.Entry = entryFrequent },
	} {
		c := intersectConfig(t)
		edit(c)
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// wavy is a deterministic random walk; sign -1 mirrors it around 3600.
func wavy(sign float64, n int, seed uint32) []Bar {
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	next := func() float64 { seed = seed*1664525 + 1013904223; return float64(seed>>8) / (1 << 24) }
	bars, price := make([]Bar, n), 0.0
	for i := range bars {
		o := price
		price += (next()-0.5)*16 - price*0.01
		hi, lo := math.Max(o, price)+next()*3, math.Min(o, price)-next()*3
		b := Bar{OpenTimeUTC: start.Add(time.Duration(i) * 15 * time.Minute), Volume: 50 + 200*next()*next()}
		b.CloseTimeExclusive = b.OpenTimeUTC.Add(15 * time.Minute)
		b.Open, b.Close = 3600+sign*o, 3600+sign*price
		b.High, b.Low = 3600+hi, 3600+lo
		if sign < 0 {
			b.High, b.Low = 3600-lo, 3600-hi
		}
		bars[i] = b
	}
	return bars
}

func intersectAt(cfg *Config, bars []Bar) (*PullbackSetup, Snapshot) {
	s := Snapshot{LastClose: bars[len(bars)-1].Close, SMAFast: 1, SMASlow: 1, Base: 1, ATR: atr(bars, atrWindow)}
	return newPullbackSetup(cfg, s, bars), s
}

// Every signal needs all three conditions of its side inside the window, uses
// them up, and puts the stop on the protective side with the target at 2R.
func TestIntersectSignalsNeedEveryCondition(t *testing.T) {
	cfg := intersectConfig(t)
	signals := 0
	for seed := uint32(1); seed <= 6; seed++ {
		all := wavy(1, 900, seed)
		for n := 480; n <= len(all); n++ {
			bars := all[n-480 : n]
			p, s := intersectAt(cfg, bars)
			if !p.ready() {
				continue
			}
			signals++
			sign := 1.0
			if p.Side == SideShort {
				sign = -1
			}
			atrs := atrSeries(bars)
			for kind, events := range [][]intersectEvent{divergenceEvents(bars, atrs), crossEvents(bars, atrs), retestEvents(bars, atrs)} {
				found := false
				for _, e := range events {
					found = found || e.sign == sign && len(bars)-1-e.at <= 96
				}
				if !found {
					t.Fatalf("seed %d candle %d: %s without condition %d", seed, n, p.Side, kind)
				}
			}
			if sign*(s.LastClose-p.StopAt) <= 0 {
				t.Fatalf("the stop %.2f of a %s is on the wrong side of %.2f", p.StopAt, p.Side, s.LastClose)
			}
			if stop, target := p.exits(cfg, s, p.Side); target < 30 || target < 2*stop-1e-9 {
				t.Fatalf("stop %.1f target %.1f", stop, target)
			}
			have := p.Intersect.Long
			if sign < 0 {
				have = p.Intersect.Short
			}
			if have != [3]bool{} {
				t.Fatal("used conditions are still counted")
			}
		}
	}
	if signals == 0 {
		t.Fatal("no signal in the sample: the test proves nothing")
	}
}

func TestIntersectConditionsMirror(t *testing.T) {
	a, b := wavy(1, 900, 3), wavy(-1, 900, 3)
	for kind, f := range []func([]Bar, []float64) []intersectEvent{divergenceEvents, crossEvents} {
		x, y := f(a, atrSeries(a)), f(b, atrSeries(b))
		if len(x) == 0 || len(x) != len(y) {
			t.Fatalf("condition %d: %d and %d events", kind, len(x), len(y))
		}
		count := map[[2]int]int{}
		for i := range x {
			count[[2]int{x[i].at, int(x[i].sign)}]++
			count[[2]int{y[i].at, -int(y[i].sign)}]--
		}
		for k, n := range count {
			if n != 0 {
				t.Fatalf("condition %d is not symmetric at %v", kind, k)
			}
		}
	}
}

// An hour still open must not be read: that would be looking ahead of the
// candle the backtest used.
func TestHourlyCandlesAreWhole(t *testing.T) {
	bars := wavy(1, 43, 1)[2:]
	hours, last := hourly(bars)
	if len(hours) != 9 || !hours[0].OpenTimeUTC.Equal(bars[2].OpenTimeUTC) || last[len(last)-1] != 37 {
		t.Fatalf("%d hours, first %v, last %v", len(hours), hours[0].OpenTimeUTC, last)
	}
	if hours[0].Open != bars[2].Open || hours[0].Close != bars[5].Close {
		t.Fatal("an hour does not match its four candles")
	}
}

func TestIntersectStatusAndOppositeSignal(t *testing.T) {
	p := &PullbackSetup{Intersect: &IntersectState{Long: [3]bool{true, false, true}}}
	line := EntrySignal{Setup: p, CandleCloseUTC: fixedNow}.line()
	if !strings.Contains(line, "Long: ✅ Divergence · ❌ EMA ตัด · ✅ Re-test") || !strings.Contains(line, "Short: ❌") {
		t.Fatal(line)
	}
	r := &Runtime{cfg: intersectConfig(t)}
	if due, _ := r.oppositeSignal(Exposure{Side: SideLong}, p); due {
		t.Fatal("closed without a signal")
	}
	p.Via, p.Side = viaIntersect, SideShort
	if due, _ := r.oppositeSignal(Exposure{Side: SideLong}, p); !due {
		t.Fatal("a full opposite signal did not close the position")
	}
	if due, _ := r.oppositeSignal(Exposure{Side: SideShort}, p); due {
		t.Fatal("closed by a signal of its own side")
	}
}

func TestHalfwayLockIgnoresEarlierPeaks(t *testing.T) {
	s := intersectConfig(t).Strategy
	bars := wavy(1, 100, 2)
	if got := s.firstResistance(bars, SideLong, 3600, 3660); got != 3630 {
		t.Fatalf("lock at %.2f, want halfway 3630", got)
	}
	if got := s.firstResistance(bars, SideShort, 3600, 3540); got != 3570 {
		t.Fatalf("lock at %.2f, want halfway 3570", got)
	}
}
