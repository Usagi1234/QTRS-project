package mvp

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"
)

func pullbackConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules_5m_pullback.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestPullbackPolicyKeepsTheOwnerLimits(t *testing.T) {
	c := pullbackConfig(t)
	if c.Feed.Timeframe != "5m" || *c.Account.ExpectedLeverage != 20 || *c.Risk.MaxPositionNotionalQuote != 60 ||
		*c.Risk.MaxDailyLossQuote != 5 || *c.Risk.MaxTotalLossQuote != 10 || *c.Risk.RiskPerTradeQuote != 0.55 {
		t.Fatal("the policy does not match the Owner's limits")
	}
}

// dipBars rise around the averages of dipSnapshot, dip to the line and turn.
func dipBars(sign float64) []Bar {
	bars := flatBars(fixedNow, 60)
	set := func(i int, o, c, lo, hi float64) {
		o, c, lo, hi = 3600+sign*o, 3600+sign*c, 3600+sign*lo, 3600+sign*hi
		bars[i].Open, bars[i].Close, bars[i].Low, bars[i].High = o, c, math.Min(lo, hi), math.Max(lo, hi)
	}
	for i := range bars {
		set(i, 8, 9, 7, 10)
	}
	set(20, 18, 19, 17, 20) // the swing extreme, 40 candles back
	set(45, 4, 3, -4, 5)    // the base, 15 candles back
	set(57, 5, 2, 0, 6)     // the touch
	set(59, 1, 3, 0.5, 4)   // closes back in the trend's direction
	return bars
}

func dipSnapshot(sign float64) Snapshot {
	return Snapshot{LastClose: 3600 + sign*3, SMAFast: 3600 + sign*6, SMASlow: 3600 + sign*1, Base: 3600 - sign*5, ATR: 4, RSI: 50}
}

func TestAPullbackIsRecognisedInBothDirections(t *testing.T) {
	cfg := pullbackConfig(t)
	for _, c := range []struct {
		sign   float64
		side   Side
		action EntryAction
		signal string
	}{{1, SideLong, ActionLong, "LONG"}, {-1, SideShort, ActionShort, "SHORT"}} {
		s := dipSnapshot(c.sign)
		s.Setup = newPullbackSetup(cfg, s, dipBars(c.sign))
		if s.Setup == nil || !s.Setup.ready() || s.Setup.Side != c.side {
			t.Fatalf("%s: %+v", c.side, s.Setup)
		}
		if got, _ := (RuleAdapter{}).ProposeEntry(context.Background(), BriefFor(cfg, s)); got.Action != c.signal {
			t.Fatalf("%s: decided %s: %s", c.side, got.Action, got.Rationale)
		}
		p := entryPolicy(cfg, s, c.action)
		// 7 to the base and 0.1 ATR beyond it; 17 to the swing.
		if stop, tp := *p.Risk.StopDistanceBps, *p.Risk.TakeProfitBps; math.Abs(stop-7.4/s.LastClose*1e4) > 1e-6 || math.Abs(tp-17/s.LastClose*1e4) > 1e-6 {
			t.Fatalf("%s: stop %.3f target %.3f bps", c.side, stop, tp)
		}
	}
}

func TestAnUnfinishedPullbackIsNotAnEntry(t *testing.T) {
	cfg := pullbackConfig(t)
	for name, edit := range map[string]func(*Snapshot, []Bar){
		"averages not in order": func(s *Snapshot, _ []Bar) { s.Base = 3650 },
		"no touch": func(_ *Snapshot, b []Bar) {
			for i := 54; i < 60; i++ {
				b[i].Low = 3602.5
			}
		},
		"still falling":  func(_ *Snapshot, b []Bar) { b[59].Open = 3604 },
		"below the line": func(_ *Snapshot, b []Bar) { b[59].Close = 3600.5 },
		"already far":    func(_ *Snapshot, b []Bar) { b[59].Close = 3606 },
		"target too near": func(_ *Snapshot, b []Bar) {
			for i := 12; i < 60; i++ {
				b[i].High = 3605
			}
		},
	} {
		s, bars := dipSnapshot(1), dipBars(1)
		edit(&s, bars)
		s.Setup = newPullbackSetup(cfg, s, bars)
		if s.Setup == nil || s.Setup.ready() {
			t.Errorf("%s: %+v", name, s.Setup)
		}
		if got, _ := (RuleAdapter{}).ProposeEntry(context.Background(), BriefFor(cfg, s)); got.Action != "NO_TRADE" {
			t.Errorf("%s: decided %s", name, got.Action)
		}
	}
	// Missing history must not fall back to the other rules.
	s := dipSnapshot(1)
	s.LastClose, s.RSI = 3608, 60
	if got, _ := (RuleAdapter{}).ProposeEntry(context.Background(), BriefFor(cfg, s)); got.Action != "NO_TRADE" {
		t.Error("an entry was proposed without a setup")
	}
}

func TestAPressedEntryWithoutRoomStillGetsSaneExits(t *testing.T) {
	cfg := pullbackConfig(t)
	s := dipSnapshot(1)
	s.Setup = newPullbackSetup(cfg, s, dipBars(1))
	s.Setup.SwingLow = s.LastClose - 1
	for _, c := range []*PullbackSetup{s.Setup, nil} {
		s.Setup = c
		p := entryPolicy(cfg, s, ActionShort)
		if stop, tp := *p.Risk.StopDistanceBps, *p.Risk.TakeProfitBps; stop < 10 || stop > 100 || math.Abs(tp-1.5*stop) > 1e-9 {
			t.Errorf("stop %.2f target %.2f", stop, tp)
		}
	}
}

// lockedTrade is a LONG (or its mirror) from 3603 to 3620 with an earlier peak at
// 3612; after holds the closes of the candles since the entry.
func lockedTrade(sign float64, after ...float64) ([]Bar, Exposure, time.Time) {
	bars := dipBars(sign)
	for i := range bars { // no other peak far enough from the entry to matter
		if i != 20 {
			bars[i].High, bars[i].Low = math.Min(bars[i].High, 3606), math.Max(bars[i].Low, 3594)
		}
	}
	if sign > 0 {
		bars[35].High = 3612
	} else {
		bars[35].Low = 3588
	}
	opened := bars[len(bars)-1].CloseTimeExclusive.Add(2 * time.Second)
	for _, c := range after {
		b := bars[len(bars)-1]
		b.OpenTimeUTC, b.CloseTimeExclusive = b.CloseTimeExclusive, b.CloseTimeExclusive.Add(5*time.Minute)
		b.Close = 3600 + sign*c
		bars = append(bars, b)
	}
	side := SideLong
	if sign < 0 {
		side = SideShort
	}
	return bars, Exposure{Side: side, EntryPrice: 3600 + sign*3, FilledBaseQty: 0.016, PlannedTakeProfit: 3600 + sign*20}, opened
}

func TestTheStopMovesToTheFirstResistance(t *testing.T) {
	pol := pullbackConfig(t).Strategy
	for _, sign := range []float64{1, -1} {
		for name, c := range map[string]struct {
			after  []float64
			now    float64 // current price, as a move from 3600
			passed bool
			due    bool
		}{
			"not reached":                       {[]float64{8, 11}, 4, false, false},
			"a loss is left to the first stop":  {[]float64{8, 1}, -4, false, false},
			"passed and still advancing":        {[]float64{13}, 15, true, false},
			"passed and came back to the level": {[]float64{13}, 12, true, true},
			"passed long ago, gapped below it":  {[]float64{13, 16, 14}, 2, true, true},
		} {
			bars, exp, opened := lockedTrade(sign, c.after...)
			exp.UnrealizedQuote = (c.now - 3) * exp.FilledBaseQty
			level, passed := pol.lockLevel(bars, exp, opened)
			if level != 3600+sign*12 || passed != c.passed {
				t.Errorf("%s (%v): level %v passed %v", name, sign, level, passed)
			}
			if due, _ := pol.lockDue(bars, exp, opened); due != c.due {
				t.Errorf("%s (%v): due %v", name, sign, due)
			}
			// The planned target is gone after a restart; the level is not.
			exp.PlannedTakeProfit = 0
			if again, _ := pol.lockLevel(bars, exp, opened); again != level {
				t.Errorf("%s (%v): level %v after a restart, was %v", name, sign, again, level)
			}
		}
	}
}

func TestTheFirstResistanceFallsBackToHalfway(t *testing.T) {
	pol := pullbackConfig(t).Strategy
	bars, exp, opened := lockedTrade(1)
	bars[35].High = 3606 // an ordinary candle again
	if level, _ := pol.lockLevel(bars, exp, opened); level != 3611.5 {
		t.Fatalf("level %v", level)
	}
	exp.PlannedTakeProfit = 3610 // halfway is too near, the nearest useful level is not
	if level, _ := pol.lockLevel(bars, exp, opened); math.Abs(level-exp.EntryPrice*(1+12/1e4)) > 1e-6 {
		t.Fatalf("level %v", level)
	}
	exp.PlannedTakeProfit = 3608 // nothing on the way is worth the costs
	if level, _ := pol.lockLevel(bars, exp, opened); level != 0 {
		t.Fatalf("level %v", level)
	}
	if level, _ := pol.lockLevel(bars, exp, time.Time{}); level != 0 {
		t.Fatal("a position with an unknown opening time has no level")
	}
	exp.UnrealizedQuote = math.NaN()
	if due, _ := pol.lockDue(bars, exp, opened); due {
		t.Fatal("an unusable result must not close")
	}
	if due, _ := (*StrategyPolicy)(nil).lockDue(bars, exp, opened); due {
		t.Fatal("no policy, no lock")
	}
}

func TestTheProfitLockClosesARunningTradeCleanly(t *testing.T) {
	h, _, rn := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	exp := h.rt.eng.Exposure()
	pol := *pullbackConfig(t).Strategy
	pol.Entry, pol.SwingBars = "", 12 // only the lock is under test, on a short history
	h.rt.cfg.Strategy = &pol
	l, passed := pol.lockLevel(h.rt.feed.Bars(), exp, h.rt.openedAt(exp))
	if passed || !(l > exp.EntryPrice && l < exp.PlannedTakeProfit) {
		t.Fatalf("level %v passed %v entry %v target %v", l, passed, exp.EntryPrice, exp.PlannedTakeProfit)
	}
	// The simulated market is redrawn every cycle, so the closes since the entry
	// are written into it again each time.
	v := h.svc.Venue
	var closes []float64
	next := func(price float64) {
		closes = append(closes, price)
		v.mu.Lock()
		for i, c := range closes {
			b := &v.bars[len(v.bars)-len(closes)+i]
			b.Close, b.High, b.Low = c, math.Max(b.High, c), math.Min(b.Low, c)
		}
		v.mu.Unlock()
		h.cycle()
	}
	next(l + 4)
	if v.Position() == 0 || len(v.OpenConditional()) == 0 {
		t.Fatalf("closed while it was advancing: %s", titles(rn))
	}
	next(l - 1)
	if v.Position() != 0 || len(v.OpenConditional()) != 0 || !strings.Contains(titles(rn), "ล็อกกำไร") {
		t.Fatalf("position %v: %s", v.Position(), titles(rn))
	}
	if h.status().ControlState != ControlStarted {
		t.Fatal("locking a profit must not stop the bot")
	}
}

func TestTheStatusExplainsThePullback(t *testing.T) {
	s := EntrySignal{Side: "LONG", CandleCloseUTC: fixedNow, Setup: &PullbackSetup{Side: SideLong, Touched: true}}
	if got := s.line(); !strings.Contains(got, "✅ ย่อถึงเส้น") || !strings.Contains(got, "❌ ยังไม่กลับตัวใกล้เส้น") {
		t.Fatal(got)
	}
	s.Setup = &PullbackSetup{}
	if got := s.line(); !strings.Contains(got, "ยังไม่เรียงกัน") {
		t.Fatal(got)
	}
}

func TestStrategySettingsAreValidated(t *testing.T) {
	for name, edit := range map[string]func(*Config){
		"unknown entry": func(c *Config) { c.Strategy.Entry = "dip" },
		"needs EMA":     func(c *Config) { c.Feed.Averages = "" },
		"line stop too": func(c *Config) { c.Risk.LineStop = &LineStop{0.5, 10, 1.5} },
		"base":          func(c *Config) { c.Strategy.BaseBars = 2 },
		"swing":         func(c *Config) { c.Strategy.SwingBars = 10 },
		"stop":          func(c *Config) { c.Strategy.MinStopBps = math.NaN() },
		"lock distance": func(c *Config) { c.Strategy.ProfitLock.MinBps = 0 },
		"lock share":    func(c *Config) { c.Strategy.ProfitLock.MaxShare = 1 },
	} {
		cfg := pullbackConfig(t)
		edit(cfg)
		if cfg.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
