package mvp

import (
	"math"
	"strings"
	"testing"
	"time"
)

func trendConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules_4h_trend.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestTrendPolicy(t *testing.T) {
	c := trendConfig(t)
	if *c.Risk.Capital.CapitalUSD != 500 || *c.Risk.Capital.AllInPerTradeBudgetQuote != 20 || *c.Risk.MaxPositionNotionalQuote != 51.8 ||
		*c.Account.ExpectedLeverage != 20 || *c.Risk.MaxDailyLossQuote != 25 || *c.Risk.MaxTotalLossQuote != 10 {
		t.Fatal("the policy does not match the Owner's limits")
	}
	// A reversal must find a proposal due before its candle is too old.
	if *c.AI.ProposalInterval >= *c.Risk.MaxDataAge {
		t.Fatal("a signal can expire before it is judged")
	}
	on := true
	for name, edit := range map[string]func(*Config){
		"15m candles": func(c *Config) { c.Feed.Timeframe = "15m" },
		"no target":   func(c *Config) { c.Strategy.TargetR = 0 },
		"advisor":     func(c *Config) { c.Advisor.Enabled = &on },
	} {
		c := trendConfig(t)
		edit(c)
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	for _, action := range []EntryAction{ActionLong, ActionShort} {
		stop, target := 1500.0, 3000.0
		if _, err := PlanSubmission(withExits(c, stop, target), action, baseQuote(goldPx), FixtureCapital(c, fixedNow), fixedNow); err != nil {
			t.Fatalf("%s with the widest stop: %v", action, err)
		}
	}
}

func TestTrendEntersOnlyOnTheCross(t *testing.T) {
	cfg, all := trendConfig(t), wavy(1, 1400, 5)
	crosses, side := 0, Side("")
	for n := 480; n <= len(all); n++ {
		bars := all[n-480 : n]
		p, s := intersectAt(cfg, bars)
		if side != "" && p.ready() != (p.Side != side) {
			t.Fatalf("candle %d: ready=%t, side %s after %s", n, p.ready(), p.Side, side)
		}
		side = p.Side
		if !p.ready() {
			continue
		}
		crosses++
		stop, target := p.exits(cfg, s, p.Side)
		want := 3 * atrSeries(bars)[479] / s.LastClose * 1e4
		if math.Abs(stop-want) > 1e-6 || math.Abs(target-2*stop) > 1e-6 {
			t.Fatalf("stop %.3f want %.3f, target %.3f", stop, want, target)
		}
	}
	if crosses < 3 {
		t.Fatalf("only %d crosses in the sample", crosses)
	}
}

func TestTrendTurnClosesEvenAfterAMissedCross(t *testing.T) {
	r := &Runtime{cfg: trendConfig(t)}
	p := &PullbackSetup{Trend: true, Side: SideShort} // no cross on this candle
	if due, _ := r.oppositeSignal(Exposure{Side: SideLong}, p); !due {
		t.Fatal("a LONG was kept in a downtrend")
	}
	if due, _ := r.oppositeSignal(Exposure{Side: SideShort}, p); due {
		t.Fatal("a SHORT was closed in a downtrend")
	}
	if due, _ := r.oppositeSignal(Exposure{Side: SideLong}, nil); due {
		t.Fatal("missing data closed a position")
	}
	line := EntrySignal{Setup: p, CandleCloseUTC: time.Date(2026, 12, 24, 8, 0, 0, 0, time.UTC)}.line()
	if !strings.Contains(line, "ลง 🔴") || !strings.Contains(line, "15:00") {
		t.Fatal(line)
	}
}
