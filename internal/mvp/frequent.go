package mvp

import (
	"fmt"
	"math"
	"strings"

	"qtrs/internal/strategy"
)

// The frequent entry (strategy.entry "frequent") collects trades faster than
// the pullback. Any ONE of three setups on the last closed candle is enough:
//
//  1. dip: in a trend, the price came back to EMA20 or EMA100 and closed back
//     in the trend's direction;
//  2. RSI divergence: a new low with a higher RSI (new high with a lower one),
//     not against the trend;
//  3. zone: a turn, on high volume and not against the trend, at a level where
//     the price has already turned at least twice.
//
// The stop is beyond the nearest old wick and the target a multiple of it.
// It trades often; it has shown no profit after costs in the backtest.

const (
	entryFrequent = "frequent"

	viaDip        = "dip"
	viaDivergence = "rsi_divergence"
	viaZone       = "zone_volume"

	pivotWing        = 3 // candles on each side that make a wick a turning point
	frequentTouch    = 12
	frequentNearATR  = 1.5
	frequentHistory  = 300
	wickBars         = 96
	wickMinATR       = 0.5
	divergenceMinGap = 6
	divergenceMaxGap = 60
	divergenceMinRSI = 4.0  // how much RSI must disagree
	divergenceFar    = 12.0 // how far from 50 the first RSI must be
	zoneBars         = 288
	zoneATR          = 0.525
	zoneTurns        = 2
	volumeWindow     = 48
	volumeTimes      = 1.5
)

func (s *StrategyPolicy) frequent() bool { return s != nil && s.Entry == entryFrequent }

// signedLow is the low, or the mirrored high, so one rule serves both sides.
func signedLow(b Bar, sign float64) float64 {
	if sign > 0 {
		return b.Low
	}
	return -b.High
}

// turningPoint reports whether candle i has the lowest low (highest high for
// sign -1) of its neighbourhood. It needs pivotWing closed candles after i.
func turningPoint(bars []Bar, i int, sign float64) bool {
	if i < pivotWing || i+pivotWing >= len(bars) {
		return false
	}
	for j := i - pivotWing; j <= i+pivotWing; j++ {
		if signedLow(bars[j], sign) < signedLow(bars[i], sign) {
			return false
		}
	}
	return true
}

func rsiAt(bars []Bar, i int) float64 {
	if i < rsiWindow {
		return 0
	}
	closes := make([]float64, 0, rsiWindow+1)
	for _, b := range bars[i-rsiWindow : i+1] {
		closes = append(closes, b.Close)
	}
	return rsi(closes, rsiWindow)
}

// rsiDivergence returns the earlier turning point that candle j diverges from:
// sign 1 is a bullish divergence (lower low, higher RSI), -1 a bearish one.
func rsiDivergence(bars []Bar, j int, sign float64) (int, bool) {
	if !turningPoint(bars, j, sign) || j < rsiWindow {
		return 0, false
	}
	now := rsiAt(bars, j)
	for q := j - divergenceMinGap; q >= max(rsiWindow, j-divergenceMaxGap); q-- {
		if !turningPoint(bars, q, sign) || signedLow(bars[q], sign) <= signedLow(bars[j], sign) {
			continue
		}
		was := rsiAt(bars, q)
		if sign*(now-was) >= divergenceMinRSI && sign*(50-was) >= divergenceFar {
			return q, true
		}
	}
	return 0, false
}

// atZone reports whether the last candle's wick is at a level where the price
// turned at least zoneTurns times, from either side.
func atZone(bars []Bar, sign, atrValue float64) bool {
	n := len(bars)
	price, turns := sign*signedLow(bars[n-1], sign), 0
	for i := max(pivotWing, n-1-zoneBars); i <= n-1-2*pivotWing; i++ {
		for _, s := range []float64{1, -1} {
			if turningPoint(bars, i, s) && math.Abs(s*signedLow(bars[i], s)-price) <= zoneATR*atrValue {
				turns++
			}
		}
	}
	return turns >= zoneTurns
}

func highVolume(bars []Bar) bool {
	n, sum := len(bars), 0.0
	for _, b := range bars[n-volumeWindow:] {
		sum += b.Volume
	}
	mean := sum / volumeWindow
	return mean > 0 && math.Max(bars[n-1].Volume, bars[n-2].Volume) >= volumeTimes*mean
}

// oldWick returns the price of the nearest old wick a stop can hide behind,
// else the extreme of the base.
func oldWick(bars []Bar, sign, atrValue float64, base int) float64 {
	n := len(bars)
	last := sign * bars[n-1].Close
	for i := n - 1 - pivotWing; i >= max(pivotWing, n-1-wickBars); i-- {
		if turningPoint(bars, i, sign) && last-signedLow(bars[i], sign) >= wickMinATR*atrValue {
			return sign * signedLow(bars[i], sign)
		}
	}
	lo, hi := extremes(bars[n-base:])
	if sign > 0 {
		return lo
	}
	return hi
}

func newFrequentSetup(cfg *Config, s Snapshot, bars []Bar) *PullbackSetup {
	n := len(bars)
	if n < frequentHistory {
		return nil
	}
	p := &PullbackSetup{Frequent: true, TargetR: cfg.Strategy.TargetR}
	p.BaseLow, p.BaseHigh = oldWick(bars, 1, s.ATR, cfg.Strategy.BaseBars), oldWick(bars, -1, s.ATR, cfg.Strategy.BaseBars)
	p.SwingLow, p.SwingHigh = extremes(bars[n-cfg.Strategy.SwingBars:])
	trend := 0.0
	switch {
	case s.SMAFast > s.SMASlow && s.SMASlow > s.Base:
		trend, p.Side = 1, SideLong
	case s.SMAFast < s.SMASlow && s.SMASlow < s.Base:
		trend, p.Side = -1, SideShort
	}
	last := bars[n-1]
	turned := func(sign float64) bool { return sign*(last.Close-last.Open) > 0 }
	fire := func(via string, sign float64) *PullbackSetup {
		p.Via, p.Side = via, SideLong
		if sign < 0 {
			p.Side = SideShort
		}
		return p
	}
	if trend != 0 && turned(trend) {
		near := math.Inf(1) // the wick nearest to (or furthest past) the line
		for _, b := range bars[n-frequentTouch:] {
			near = math.Min(near, signedLow(b, trend))
		}
		for _, line := range []float64{s.SMAFast, s.SMASlow} {
			beyond := trend * (last.Close - line)
			if near <= trend*line+pullbackTouchATR*s.ATR && beyond > 0 && beyond <= frequentNearATR*s.ATR {
				return fire(viaDip, trend)
			}
		}
	}
	for _, sign := range []float64{1, -1} {
		if _, ok := rsiDivergence(bars, n-1-pivotWing, sign); ok && trend != -sign {
			return fire(viaDivergence, sign)
		}
	}
	for _, sign := range []float64{1, -1} {
		if trend != -sign && turned(sign) && highVolume(bars) && atZone(bars, sign, s.ATR) {
			return fire(viaZone, sign)
		}
	}
	return p
}

func frequentEntry(p *PullbackSetup) (strategy.Signal, string) {
	switch {
	case p.Via != "" && p.Unconfirmed:
		return strategy.NoTrade, "no higher timeframe confirms the " + string(p.Side) + " setup: " + p.Via
	case !p.ready():
		return strategy.NoTrade, "no dip, RSI divergence or volume turn at a zone"
	case p.Side == SideLong:
		return strategy.Long, "long setup: " + p.Via
	}
	return strategy.Short, "short setup: " + p.Via
}

var viaThai = map[string]string{viaDip: "ย่อแล้วกลับตัว", viaDivergence: "RSI divergence", viaZone: "กลับตัวที่แนวรับ/ต้าน + volume"}

// frequentLine is the setup part of a /status answer.
func (s EntrySignal) frequentLine() string {
	at := s.CandleCloseUTC.In(thaiZone).Format("15:04")
	p := s.Setup
	if p.ready() {
		return fmt.Sprintf("**สัญญาณ %s** (แท่ง %s)\n✅ %s", p.Side, at, viaThai[p.Via]) + p.higherLine()
	}
	if p.Via != "" {
		var names []string
		for _, h := range p.Higher {
			names = append(names, h.Timeframe)
		}
		return fmt.Sprintf("**ยังไม่เปิด %s** (แท่ง %s)\n✅ %s\n❌ รอ %s ยืนยัน", p.Side, at, viaThai[p.Via],
			strings.Join(names, " หรือ ")) + p.higherLine()
	}
	return fmt.Sprintf("**ยังไม่มีสัญญาณ** (แท่ง %s)\nรออย่างน้อย 1 ข้อ: %s · %s · %s", at,
		viaThai[viaDip], viaThai[viaDivergence], viaThai[viaZone]) + p.higherLine()
}
