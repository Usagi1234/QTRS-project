package strategy

import (
	"fmt"
	"math"
)

// SMARSIName is the configuration name of this rule set.
const SMARSIName = "rule_sma_rsi"

// SMA + RSI thresholds. These are EXPERIMENTAL starting values for collecting
// Demo data. They are not a validated edge.
const (
	// MinTrendATR is how far apart the averages must be, in ATRs, before the
	// market counts as trending rather than sideways.
	MinTrendATR = 0.25
	RSIMiddle   = 50.0
	RSIHigh     = 70.0
	RSILow      = 30.0
)

// Signal is a rule outcome.
type Signal string

const (
	Long    Signal = "LONG"
	Short   Signal = "SHORT"
	NoTrade Signal = "NO_TRADE"
	Hold    Signal = "HOLD"
	Close   Signal = "CLOSE"
)

// Inputs are indicator values computed from CLOSED candles only.
type Inputs struct {
	Close, SMAFast, SMASlow, ATR, RSI float64
	// Base is the long average behind the other two (EMA200). 0 means it is not
	// used; when set, the trend is the order of the three averages.
	Base float64
}

func (in Inputs) usable() bool {
	for _, v := range []float64{in.Close, in.SMAFast, in.SMASlow, in.ATR, in.RSI, in.Base} {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 {
			return false
		}
	}
	return in.Close > 0 && in.SMAFast > 0 && in.SMASlow > 0 && in.ATR > 0 && in.RSI <= 100
}

// Checks is the outcome of each entry condition for one direction.
type Checks struct {
	Trend, Price, RSI bool
}

// All reports whether every condition holds, which is the entry signal.
func (c Checks) All() bool { return c.Trend && c.Price && c.RSI }

// SMARSIChecks evaluates the entry conditions one by one. ok is false when the
// indicator values cannot be used. SMARSIEntry decides from these same checks,
// so a report can never disagree with the decision.
func SMARSIChecks(long bool, in Inputs) (c Checks, ok bool) {
	if !in.usable() {
		return Checks{}, false
	}
	gap := (in.SMAFast - in.SMASlow) / in.ATR
	up, down := gap >= MinTrendATR, gap <= -MinTrendATR
	if in.Base > 0 {
		up, down = gap > 0 && in.SMASlow > in.Base, gap < 0 && in.SMASlow < in.Base
	}
	if long {
		return Checks{Trend: up, Price: in.Close > in.SMAFast,
			RSI: in.RSI > RSIMiddle && in.RSI < RSIHigh}, true
	}
	return Checks{Trend: down, Price: in.Close < in.SMAFast,
		RSI: in.RSI < RSIMiddle && in.RSI > RSILow}, true
}

// SMARSIEntry follows a clear trend while momentum agrees and is not stretched.
func SMARSIEntry(in Inputs) (Signal, string) {
	if !in.usable() {
		return NoTrade, "indicator values are missing or invalid"
	}
	gap := (in.SMAFast - in.SMASlow) / in.ATR
	facts := fmt.Sprintf("sma_gap=%.2fATR rsi=%.1f close=%.2f fast=%.2f", gap, in.RSI, in.Close, in.SMAFast)
	if in.Base > 0 {
		facts += fmt.Sprintf(" slow=%.2f base=%.2f", in.SMASlow, in.Base)
	}
	long, _ := SMARSIChecks(true, in)
	short, _ := SMARSIChecks(false, in)
	switch {
	case long.All():
		return Long, "uptrend with momentum: " + facts
	case short.All():
		return Short, "downtrend with momentum: " + facts
	}
	return NoTrade, "no aligned trend and momentum: " + facts
}

// SMARSIExit closes when the averages have crossed against the position. The
// exchange-side stop and take-profit do not depend on this answer.
func SMARSIExit(long bool, in Inputs) (Signal, string) {
	if !in.usable() {
		return Hold, "indicator values are missing or invalid; the resting stop stays in force"
	}
	facts := fmt.Sprintf("fast=%.2f slow=%.2f", in.SMAFast, in.SMASlow)
	if (long && in.SMAFast < in.SMASlow) || (!long && in.SMAFast > in.SMASlow) {
		return Close, "the trend crossed against the position: " + facts
	}
	return Hold, "the trend still supports the position: " + facts
}
