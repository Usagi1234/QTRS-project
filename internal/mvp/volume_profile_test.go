package mvp

import (
	"bytes"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func profileBar(lo, hi, volume float64) Bar {
	return Bar{Open: lo, Close: hi, Low: lo, High: hi, Volume: volume}
}

func TestVolumeProfileFindsTheBusiestPrice(t *testing.T) {
	var bars []Bar
	for i := range 60 { // one thin candle per row from 3600 to 3660
		bars = append(bars, profileBar(3600+float64(i), 3601+float64(i), 1))
	}
	for range 10 {
		bars = append(bars, profileBar(3620.1, 3620.9, 50))
	}
	p := newVolumeProfile(bars)
	if p == nil || math.Abs(p.POC()-3620.5) > 1e-6 {
		t.Fatalf("%+v", p)
	}
	total, held := 0.0, 0.0
	for i, v := range p.rows {
		total += v
		if i >= p.from && i < p.end {
			held += v
		}
	}
	if math.Abs(total-560) > 1e-6 || held < 0.7*total || p.VAL() > p.POC() || p.VAH() < p.POC() {
		t.Fatalf("total %v held %v area %v-%v", total, held, p.VAL(), p.VAH())
	}
}

func TestVolumeProfileSpreadsACandleOverItsRange(t *testing.T) {
	var bars []Bar
	for range profileMinBars {
		bars = append(bars, profileBar(3600, 3660, 6))
	}
	p := newVolumeProfile(bars)
	for i, v := range p.rows {
		if math.Abs(v-2) > 1e-6 {
			t.Fatalf("row %d holds %v, wanted 2", i, v)
		}
	}
	if math.Abs(p.VAH()-p.VAL()-42) > 1.01 {
		t.Fatalf("70%% of an even profile is 42 wide, got %v", p.VAH()-p.VAL())
	}
}

func TestAnUnusableVolumeProfileIsAbsent(t *testing.T) {
	make20 := func(b Bar) (out []Bar) {
		for range profileMinBars {
			out = append(out, b)
		}
		return
	}
	for name, bars := range map[string][]Bar{
		"few": make20(profileBar(1, 2, 1))[:5], "no volume": make20(profileBar(1, 2, 0)), "flat": make20(profileBar(2, 2, 1)),
		"NaN": make20(profileBar(1, 2, math.NaN())), "negative": make20(profileBar(1, 2, -1)), "zero price": make20(profileBar(0, 2, 1)),
	} {
		if newVolumeProfile(bars) != nil {
			t.Errorf("%s gave a profile", name)
		}
	}
}

func TestTheProfileReachesTheChartAndTheAdvisor(t *testing.T) {
	cfg := fiveMinuteConfig(t)
	end := fixedNow.Truncate(5 * time.Minute)
	bars := trendBars(end, 488, 0.02)
	for i := range bars {
		bars[i].Volume = 100 + 80*math.Sin(float64(i)/9)
	}
	last := bars[len(bars)-1].Close
	draw := func(b []Bar) []byte {
		out, err := (&tradeChart{symbol: "XAUUSDT", timeframe: "5m", ema: true, bars: b, side: SideLong, entry: last,
			tp: last + 20, sl: last - 13, openedUTC: end}).PNG()
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	with := draw(bars)
	if dir := os.Getenv("QTRS_CHART_DUMP"); dir != "" {
		_ = os.WriteFile(filepath.Join(dir, "profile.png"), with, 0o600)
	}
	none := append([]Bar(nil), bars...)
	for i := range none {
		none[i].Volume = 0
	}
	if bytes.Equal(with, draw(none)) {
		t.Error("the profile is not drawn")
	}
	a := &Advisor{cfg: cfg, pol: cfg.Advisor, tf: 5 * time.Minute, hold: 4 * time.Hour}
	for _, c := range []struct {
		bars []Bar
		want bool
	}{{bars, true}, {none, false}} {
		user, _, err := a.request(advisorInput{bars: c.bars}, nil)
		if err != nil || strings.Contains(user, `"volume_profile":{"hours":40.67,"poc":`) != c.want || strings.Contains(user, `"volume_profile"`) != c.want {
			t.Errorf("profile in the question: wanted %v (%v)", c.want, err)
		}
	}
}
