package mvp

import (
	"fmt"

	"qtrs/internal/strategy"
)

// The trend entry (strategy.entry "trend") follows the big move on 4h candles:
// enter when EMA20 crosses EMA60, in the direction of the cross, with the stop
// trendStopATR average ranges away and the target a multiple of that. A cross
// back closes the position. Losing trades are more frequent than winning ones.

const (
	entryTrend = "trend"
	viaTrend   = "trend_cross"

	trendFast, trendSlow = 20, 60
	trendStopATR         = 3.0
)

func (s *StrategyPolicy) trend() bool { return s != nil && s.Entry == entryTrend }

// newTrendSetup always reports the side the averages are on; Via is set only on
// the candle that made them cross.
func newTrendSetup(cfg *Config, s Snapshot, bars []Bar) *PullbackSetup {
	n := len(bars)
	if n < emaMinWarmup {
		return nil
	}
	closes := make([]float64, n)
	for i, b := range bars {
		closes[i] = b.Close
	}
	fast, slow := emaSeries(closes, trendFast), emaSeries(closes, trendSlow)
	up, was := fast[n-1] > slow[n-1], fast[n-2] > slow[n-2]
	p := &PullbackSetup{Trend: true, TargetR: cfg.Strategy.TargetR, Side: SideShort}
	if up {
		p.Side = SideLong
	}
	if up != was {
		p.Via = viaTrend
	}
	// exits() adds pullbackStopATR of the snapshot's ATR to the base again.
	room := trendStopATR*atrSeries(bars)[n-1] - pullbackStopATR*s.ATR
	p.BaseLow, p.BaseHigh = s.LastClose-room, s.LastClose+room
	p.SwingLow, p.SwingHigh = extremes(bars[n-cfg.Strategy.SwingBars:])
	return p
}

func trendEntry(p *PullbackSetup) (strategy.Signal, string) {
	switch {
	case !p.ready():
		return strategy.NoTrade, "EMA20 and EMA60 did not cross on the last candle"
	case p.Side == SideLong:
		return strategy.Long, "EMA20 crossed above EMA60"
	}
	return strategy.Short, "EMA20 crossed below EMA60"
}

// trendLine is the setup part of a /status answer.
func (s EntrySignal) trendLine() string {
	at, way := s.CandleCloseUTC.In(thaiZone).Format("15:04"), "ขึ้น 🟢"
	if s.Setup.Side == SideShort {
		way = "ลง 🔴"
	}
	if s.Setup.ready() {
		return fmt.Sprintf("**สัญญาณ %s** (แท่ง %s)\n✅ เส้นตัดกัน เทรนด์เปลี่ยนเป็น%s", s.Setup.Side, at, way)
	}
	return fmt.Sprintf("**ยังไม่มีสัญญาณ** (แท่ง %s)\nเทรนด์ใหญ่: %s · รอเส้น EMA20 ตัด EMA60 รอบใหม่", at, way)
}
