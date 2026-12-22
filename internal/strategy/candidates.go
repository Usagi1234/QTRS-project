package strategy

import "time"

// Candle is one closed candle with RSI known at its close.
type Candle struct {
	Open       time.Time
	High, Low  float64
	Close, RSI float64
}

// Rules is an entry and exit rule. The slice holds closed candles only, oldest
// first; the last one has just closed. Research candidates are described in
// docs/STRATEGY_RESEARCH_2026-12-23.md.
type Rules struct {
	Name  string
	Entry func([]Candle) Signal
	Exit  func(long bool, c []Candle) Signal
}

func noExit(bool, []Candle) Signal { return Hold }

// RSIReversal buys oversold and sells overbought, one position only.
var RSIReversal = Rules{Name: "A rsi_reversal",
	Entry: func(c []Candle) Signal {
		switch r := c[len(c)-1].RSI; {
		case r <= 0:
			return NoTrade
		case r < RSILow:
			return Long
		case r > RSIHigh:
			return Short
		}
		return NoTrade
	},
	Exit: func(long bool, c []Candle) Signal {
		if r := c[len(c)-1].RSI; r > 0 && (long && r >= RSIMiddle || !long && r <= RSIMiddle) {
			return Close
		}
		return Hold
	}}

const breakoutBars = 96

// DayBreakout follows a close beyond the previous 24 hours' range.
var DayBreakout = Rules{Name: "B day_breakout", Exit: noExit,
	Entry: func(c []Candle) Signal {
		n := len(c) - 1
		if n < breakoutBars || c[n].Open.Sub(c[n-breakoutBars].Open) != 24*time.Hour {
			return NoTrade
		}
		hi, lo := c[n-1].High, c[n-1].Low
		for _, b := range c[n-breakoutBars : n] {
			hi, lo = max(hi, b.High), min(lo, b.Low)
		}
		switch {
		case c[n].Close > hi:
			return Long
		case c[n].Close < lo:
			return Short
		}
		return NoTrade
	}}

// USMomentum follows the 12:00-14:30 UTC move when it is at least 20 bps.
var USMomentum = Rules{Name: "C us_momentum", Exit: noExit,
	Entry: func(c []Candle) Signal {
		n := len(c) - 1
		// The candle opening at 14:15 closes at 14:30; ten candles earlier closed at 12:00.
		if n < 10 || c[n].Open.UTC().Format("15:04") != "14:15" || c[n].Open.Sub(c[n-10].Open) != 150*time.Minute {
			return NoTrade
		}
		switch m := (c[n].Close/c[n-10].Close - 1) * 1e4; {
		case m >= 20:
			return Long
		case m <= -20:
			return Short
		}
		return NoTrade
	}}
