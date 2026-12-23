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

// trendBars are n 5m candles ending at end that drift by step with a wave.
func trendBars(end time.Time, n int, step float64) []Bar {
	const tf = 5 * time.Minute
	out := flatBars(end, n)
	px := 3600.0
	for i := range out {
		c := 3600 + step*float64(i) + 3*math.Sin(float64(i)/4) + 40*math.Sin(float64(i)/300)
		o := end.Add(-time.Duration(n-i) * tf)
		out[i].OpenTimeUTC, out[i].CloseTimeExclusive = o, o.Add(tf)
		out[i].Open, out[i].Close, out[i].High, out[i].Low = px, c, math.Max(px, c)+1, math.Min(px, c)-1
		px = c
	}
	return out
}

func TestEMAFollowsItsDefinition(t *testing.T) {
	// n=3 gives k=0.5: 10, 15, 22.5.
	if got := ema([]float64{10, 20, 30}, 3); got != 22.5 {
		t.Fatal(got)
	}
	if ema([]float64{1, 2}, 3) != 0 {
		t.Fatal("too few values must give no average")
	}
}

func TestTheWarmupIsLongEnoughForEMA200(t *testing.T) {
	bars := trendBars(fixedNow.Truncate(5*time.Minute), 3000, 0.02)
	var all []float64
	for _, b := range bars {
		all = append(all, b.Close)
	}
	want := *fiveMinuteConfig(t).Feed.WarmupBars
	for _, n := range []int{emaFast, emaSlow, emaBase} {
		full, short := ema(all, n), ema(all[len(all)-want:], n)
		if d := math.Abs(full-short) / full * 1e4; d > 1 {
			t.Errorf("EMA%d is %.2f bps away from its settled value", n, d)
		}
	}
}

func TestTheOrderOfTheThreeAveragesDecides(t *testing.T) {
	brief := func(fast, slow, base, close, rsi float64) Brief {
		return Brief{LastClose: close, SMAFast: fast, SMASlow: slow, Base: base, ATR: 4, RSI: rsi}
	}
	for _, c := range []struct {
		name string
		b    Brief
		want string
	}{
		{"up", brief(3610, 3600, 3590, 3612, 60), "LONG"},
		{"down", brief(3590, 3600, 3610, 3588, 40), "SHORT"},
		{"base on the wrong side", brief(3610, 3600, 3605, 3612, 60), "NO_TRADE"},
		{"price under EMA20", brief(3610, 3600, 3590, 3608, 60), "NO_TRADE"},
		{"RSI stretched", brief(3610, 3600, 3590, 3612, 75), "NO_TRADE"},
	} {
		if got, err := (RuleAdapter{}).ProposeEntry(context.Background(), c.b); err != nil || got.Action != c.want {
			t.Errorf("%s: %v %v", c.name, got.Action, err)
		}
	}
	b := brief(3599, 3600, 3590, 3598, 45)
	b.OpenPosition = &BriefPosition{Side: "LONG"}
	if got, _ := (RuleAdapter{}).ReviewPosition(context.Background(), b); got.Action != "CLOSE" {
		t.Errorf("EMA20 under EMA100 must close a LONG, got %s", got.Action)
	}
}

func TestTheSnapshotCarriesTheThreeAveragesToTheStop(t *testing.T) {
	cfg := fiveMinuteConfig(t)
	end := fixedNow.Truncate(5 * time.Minute)
	bars := trendBars(end, 488, 0.3)
	s, err := BuildSnapshot(cfg, "XAUUSDT", 5*time.Minute, bars, end.Add(time.Second), false, false)
	if err != nil || !(s.SMAFast > s.SMASlow && s.SMASlow > s.Base && s.Base > 0) || BriefFor(cfg, s).Base != s.Base {
		t.Fatalf("fast %.2f slow %.2f base %.2f: %v", s.SMAFast, s.SMASlow, s.Base, err)
	}
	want := (s.LastClose - s.SMASlow + s.ATR/2) / s.LastClose * 1e4
	if got := *entryPolicy(cfg, s, ActionLong).Risk.StopDistanceBps; math.Abs(got-want) > 1e-9 {
		t.Fatalf("stop %.3f bps, wanted %.3f, just beyond EMA100", got, want)
	}
	a := &Advisor{cfg: cfg, pol: cfg.Advisor, tf: 5 * time.Minute, hold: 4 * time.Hour}
	user, _, err := a.request(advisorInput{snap: s, bars: bars}, nil)
	if err != nil || !strings.Contains(user, `"ema200"`) || strings.Contains(user, "sma") || len(user) > 16000 {
		t.Fatalf("the question: %d characters, %v", len(user), err)
	}
	b, err := (&tradeChart{symbol: "XAUUSDT", timeframe: "5m", ema: true, bars: bars, side: SideLong, entry: s.LastClose,
		sl: s.LastClose * (1 - want/1e4), tp: s.LastClose * (1 + 1.5*want/1e4), openedUTC: end}).PNG()
	if err != nil {
		t.Fatal(err)
	}
	if dir := os.Getenv("QTRS_CHART_DUMP"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "ema.png"), b, 0o600)
	}
}

func TestAveragesAreValidated(t *testing.T) {
	for name, edit := range map[string]func(*FeedPolicy){
		"unknown": func(f *FeedPolicy) { f.Averages = "ema" },
		"short":   func(f *FeedPolicy) { n := 48; f.WarmupBars = &n },
		"long":    func(f *FeedPolicy) { n := 600; f.WarmupBars = &n },
	} {
		cfg := fiveMinuteConfig(t)
		edit(cfg.Feed)
		if cfg.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}
