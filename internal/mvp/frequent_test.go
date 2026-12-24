package mvp

import (
	"context"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func frequentConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules_5m_frequent.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestFrequentPolicyKeepsTheOwnerLossLimits(t *testing.T) {
	c := frequentConfig(t)
	if *c.Risk.MaxDailyLossQuote != 25 || *c.Risk.MaxTotalLossQuote != 10 || *c.Risk.MaxPositionNotionalQuote != 51.8 ||
		*c.Risk.Capital.CapitalUSD != 100 || *c.Risk.Capital.AllInPerTradeBudgetQuote != 5 ||
		*c.Account.ExpectedLeverage != 50 || *c.Risk.MaxConcurrentPositions != 1 || !c.pullback() || c.Strategy.TargetR != 2 {
		t.Fatal("the policy does not match the Owner's limits")
	}
	for name, edit := range map[string]func(*Config){
		"no target":     func(c *Config) { c.Strategy.TargetR = 0 },
		"NaN target":    func(c *Config) { c.Strategy.TargetR = math.NaN() },
		"pullback with": func(c *Config) { c.Strategy.Entry = entryPullback },
	} {
		c := frequentConfig(t)
		edit(c)
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

// quietBars never turn: every candle is alike, so no setup can fire.
func quietBars() []Bar {
	bars := flatBars(fixedNow, 480)
	for i := range bars {
		bars[i].Open, bars[i].Close, bars[i].High, bars[i].Low = 3610, 3610, 3611, 3609
	}
	return bars
}

func put(b *Bar, sign, o, c, away, toward float64) {
	x, y := 3600+sign*away, 3600+sign*toward
	b.Open, b.Close, b.High, b.Low = 3600+sign*o, 3600+sign*c, math.Max(x, y), math.Min(x, y)
}

// mirrored builds quiet candles around 3600 for either direction.
func mirrored(sign float64) []Bar {
	bars := quietBars()
	for i := range bars {
		put(&bars[i], sign, 10, 10, 9, 11)
	}
	return bars
}

func noTrend(sign float64) Snapshot {
	return Snapshot{LastClose: 3600 + sign*10, SMAFast: 3600, SMASlow: 3601, Base: 3599, ATR: 4, RSI: 50}
}

func checkFrequent(t *testing.T, cfg *Config, s Snapshot, bars []Bar, sign float64, via string) {
	t.Helper()
	s.LastClose = bars[len(bars)-1].Close
	s.Setup = newPullbackSetup(cfg, s, bars)
	want, side, action := "LONG", SideLong, ActionLong
	if sign < 0 {
		want, side, action = "SHORT", SideShort, ActionShort
	}
	if via == "" {
		want = "NO_TRADE"
	}
	got, err := (RuleAdapter{}).ProposeEntry(context.Background(), BriefFor(cfg, s))
	if err != nil || s.Setup == nil || got.Action != want || s.Setup.Via != via || via != "" && s.Setup.Side != side {
		t.Fatalf("wanted %s by %q, got %s: %+v (%v)", want, via, got.Action, s.Setup, err)
	}
	if via == "" {
		return
	}
	p := entryPolicy(cfg, s, action)
	stop, tp := *p.Risk.StopDistanceBps, *p.Risk.TakeProfitBps
	if stop < 10 || stop > 100 || math.Abs(tp-math.Max(2*stop, 30)) > 1e-9 {
		t.Fatalf("stop %.2f target %.2f bps", stop, tp)
	}
}

func TestADipToEitherAverageIsAnEntry(t *testing.T) {
	cfg := frequentConfig(t)
	for _, sign := range []float64{1, -1} {
		s := Snapshot{SMAFast: 3600 + sign*8, SMASlow: 3600 + sign*2, Base: 3600 - sign*4, ATR: 4, RSI: 50}
		bars := mirrored(sign)
		n := len(bars)
		put(&bars[n-11], sign, 9, 9, 8.5, 10) // the touch of EMA20, 10 candles back
		put(&bars[n-1], sign, 9, 10, 9, 11)
		checkFrequent(t, cfg, s, bars, sign, viaDip)
		put(&bars[n-1], sign, 11, 10, 9, 11) // against the trend
		checkFrequent(t, cfg, s, bars, sign, "")
		put(&bars[n-1], sign, 9, 10, 9, 11)
		put(&bars[n-11], sign, 10, 10, 9.5, 11) // no touch
		for i := n - 12; i < n; i++ {
			lo := 9.5
			put(&bars[i], sign, 10, 10, lo, 11)
		}
		put(&bars[n-1], sign, 9.6, 10, 9.5, 11)
		checkFrequent(t, cfg, s, bars, sign, "")
	}
}

// divergent falls hard to a low, recovers and slips to a lower one gently.
func divergent(sign float64) []Bar {
	bars := mirrored(sign)
	n := len(bars)
	level := 10.0
	step := func(i int, d float64) {
		o := level
		level += d
		put(&bars[i], sign, o, level, math.Min(o, level)-0.2, math.Max(o, level)+0.2)
	}
	i := n - 34
	for k := 0; k < 10; k++ {
		step(i+k, -2)
	}
	for k := 10; k < 20; k++ {
		step(i+k, 1)
	}
	for k := 20; k < 31; k++ { // up and down, ending just below the first low
		step(i+k, []float64{-3, 1}[k%2])
	}
	for k := 31; k < 34; k++ {
		step(i+k, 0.5)
	}
	return bars
}

func TestAnRSIDivergenceIsAnEntryUnlessAgainstTheTrend(t *testing.T) {
	cfg := frequentConfig(t)
	for _, sign := range []float64{1, -1} {
		bars := divergent(sign)
		j := len(bars) - 4
		q, ok := rsiDivergence(bars, j, sign)
		if !ok || !(signedLow(bars[j], sign) < signedLow(bars[q], sign)) || !(sign*(rsiAt(bars, j)-rsiAt(bars, q)) >= 4) {
			t.Fatalf("sign %v: divergence %v from %d", sign, ok, q)
		}
		checkFrequent(t, cfg, noTrend(sign), bars, sign, viaDivergence)
		against := Snapshot{SMAFast: 3600 - sign*100, SMASlow: 3600 - sign*50, Base: 3600, ATR: 4, RSI: 50}
		checkFrequent(t, cfg, against, bars, sign, "")
		if dir := os.Getenv("QTRS_CHART_DUMP"); dir != "" && sign > 0 {
			b, err := (&tradeChart{symbol: "XAUUSDT", timeframe: "5m", ema: true, bars: bars, now: bars[j+3].Close}).PNG()
			if err != nil {
				t.Fatal(err)
			}
			_ = os.WriteFile(filepath.Join(dir, "divergence.png"), b, 0o600)
		}
	}
}

func TestATurnOnVolumeAtAnOldLevelIsAnEntry(t *testing.T) {
	cfg := frequentConfig(t)
	for _, sign := range []float64{1, -1} {
		build := func(turns int, volume float64) []Bar {
			bars := mirrored(sign)
			n := len(bars)
			for k := 0; k < turns; k++ {
				put(&bars[n-60-40*k], sign, 10, 10, 2, 11)
			}
			put(&bars[n-1], sign, 5, 8, 2.5, 9)
			bars[n-1].Volume = volume
			return bars
		}
		checkFrequent(t, cfg, noTrend(sign), build(2, 40), sign, viaZone)
		checkFrequent(t, cfg, noTrend(sign), build(2, 10), sign, "") // ordinary volume
		checkFrequent(t, cfg, noTrend(sign), build(1, 40), sign, "") // one turn is not a level
	}
}

func TestTheFrequentStopHidesBehindTheNearestOldWick(t *testing.T) {
	bars := mirrored(1)
	n := len(bars)
	put(&bars[n-50], 1, 10, 10, 0, 11)
	put(&bars[n-20], 1, 10, 10, 5, 11)
	if got := oldWick(bars, 1, 4, 24); got != 3605 {
		t.Fatalf("wick %v", got)
	}
	put(&bars[n-2], 1, 10, 10, 6, 11) // too fresh to be a turning point
	if got := oldWick(bars, 1, 4, 24); got != 3605 {
		t.Fatalf("wick %v", got)
	}
	if newFrequentSetup(frequentConfig(t), noTrend(1), bars[:frequentHistory-1]) != nil {
		t.Fatal("a short history was judged")
	}
}

func TestTheStatusExplainsTheFrequentSetups(t *testing.T) {
	s := EntrySignal{Side: "LONG", CandleCloseUTC: fixedNow.Add(time.Minute), Setup: &PullbackSetup{Frequent: true, Side: SideLong}}
	if got := s.line(); !strings.Contains(got, "ยังไม่มีสัญญาณ") || !strings.Contains(got, "RSI divergence") {
		t.Fatal(got)
	}
	s.Setup.Via = viaZone
	if got := s.line(); !strings.Contains(got, "สัญญาณ LONG") || !strings.Contains(got, "แนวรับ/ต้าน") {
		t.Fatal(got)
	}
}

// The size is the position's value, not its margin: 50x must not enlarge it.
func TestFrequentPositionIsAbout50USDAt50x(t *testing.T) {
	c := frequentConfig(t)
	in := FixtureCapital(c, fixedNow)
	in.LeverageVerified = 50
	for px, qty := range map[float64]string{3400: "0.015", 3550: "0.014", 3640: "0.014", 3690: "0.014", 3800: "0.013"} {
		p, err := PlanSubmission(c, ActionLong, baseQuote(px), in, fixedNow)
		if err != nil {
			t.Fatal(err)
		}
		if p.QtyExact.String() != qty || p.NotionalExact.Cmp(MustParseDec("48")) < 0 || p.NotionalExact.Cmp(MustParseDec("52")) > 0 {
			t.Errorf("at %v: quantity %s worth %s, want %s worth about 50", px, p.QtyExact, p.NotionalExact, qty)
		}
		if a := p.Admission; a.MarginInitial.Cmp(MustParseDec("1.04")) > 0 || a.AllIn.Cmp(MustParseDec("5")) > 0 {
			t.Errorf("at %v: margin %s and all-in %s, want at most 1.04 and 5", px, a.MarginInitial, a.AllIn)
		}
	}
}

// Every target, and every stop moved into profit, must pay more than the fees.
func TestTargetsAndMovedStopsPayMoreThanTheFees(t *testing.T) {
	c := frequentConfig(t)
	fees := 2 * *c.Risk.Capital.AssumedFeeBpsPerSide
	const px = 3650.0
	for _, sign := range []float64{1, -1} {
		side, action := SideLong, ActionLong
		if sign < 0 {
			side, action = SideShort, ActionShort
		}
		for _, wick := range []float64{1, 4, 7, 12, 60} { // distance of the old wick
			s := Snapshot{LastClose: px, ATR: 2, Setup: &PullbackSetup{Frequent: true, Via: viaDip, Side: side, TargetR: 2,
				BaseLow: px - wick, BaseHigh: px + wick}}
			p := entryPolicy(c, s, action)
			stop, target := *p.Risk.StopDistanceBps, *p.Risk.TakeProfitBps
			if target < 30 || target < 2*stop-1e-9 || target < 3*fees-1e-9 {
				t.Errorf("wick %v: stop %.1f target %.1f", wick, stop, target)
			}
			tp := px + sign*px*target/1e4
			level := c.Strategy.firstResistance(quietBars()[:48], side, px, tp)
			gain := sign * (level - px) / px * 1e4
			if level == 0 || gain < 2*fees-1e-6 || gain >= target {
				t.Errorf("wick %v: the stop moves to %.1f bps, fees are %.1f, target %.1f", wick, gain, fees, target)
			}
		}
	}
	for name, edit := range map[string]func(*StrategyPolicy){
		"target at the fees": func(s *StrategyPolicy) { s.MinTargetBps = fees },
		"NaN target":         func(s *StrategyPolicy) { s.MinTargetBps = math.NaN() },
		"lock at the fees":   func(s *StrategyPolicy) { s.ProfitLock.MinBps = fees },
		"lock past target":   func(s *StrategyPolicy) { s.ProfitLock.MinBps = 25 },
	} {
		c := frequentConfig(t)
		edit(c.Strategy)
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
