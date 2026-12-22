package backtest

import (
	"math"
	"time"

	"qtrs/internal/strategy"
)

// Bar is one closed candle with the indicators known AT ITS CLOSE. Ready is
// false while the warmup is incomplete or has gaps.
type Bar struct {
	Open             time.Time
	O, H, L, C       float64
	SMAFast, SMASlow float64
	ATR, RSI         float64
	Ready            bool
}

func (b Bar) inputs() strategy.Inputs {
	return strategy.Inputs{Close: b.C, SMAFast: b.SMAFast, SMASlow: b.SMASlow, ATR: b.ATR, RSI: b.RSI}
}

// Funding is one settlement: a positive rate is paid by longs to shorts.
type Funding struct {
	At   time.Time
	Rate float64
}

// Params are the exits and costs, in basis points of the entry price.
type Params struct {
	StopBps, TakeProfitBps float64
	FeeBps, SlippageBps    float64 // per side
	MaxHold                time.Duration
	// Rules replaces the SMA + RSI rules when set.
	Rules *strategy.Rules
	// PauseAfterStop refuses entries until the next UTC day after a stop-loss.
	PauseAfterStop bool
	Timeframe      time.Duration
}

// Trade is one closed position. Every result is in bps of the entry notional.
type Trade struct {
	Long             bool
	Entry, Exit      time.Time
	Reason           string
	GrossBps, NetBps float64
}

// Run simulates one position at a time.
//
// A signal at a bar's close is filled at the NEXT bar's open, never at the
// close that produced it. When one bar touches both the stop and the target
// the order is unknowable, so the stop is assumed first. A gap through the
// stop fills at the open, not at the stop price.
func Run(bars []Bar, funding []Funding, p Params) []Trade {
	var out []Trade
	var open bool
	var t Trade
	var px float64
	fi := 0
	var paused time.Time
	entry := func(i int) strategy.Signal { s, _ := strategy.SMARSIEntry(bars[i].inputs()); return s }
	exit := func(i int) strategy.Signal { s, _ := strategy.SMARSIExit(t.Long, bars[i].inputs()); return s }
	if p.Rules != nil {
		cs := make([]strategy.Candle, len(bars))
		for i, b := range bars {
			cs[i] = strategy.Candle{Open: b.Open, High: b.H, Low: b.L, Close: b.C, RSI: b.RSI}
		}
		entry = func(i int) strategy.Signal { return p.Rules.Entry(cs[:i+1]) }
		exit = func(i int) strategy.Signal { return p.Rules.Exit(t.Long, cs[:i+1]) }
	}
	closeAt := func(at time.Time, exit float64, why string) {
		sign := 1.0
		if !t.Long {
			sign = -1
		}
		t.Exit, t.Reason = at, why
		t.GrossBps = sign * (exit - px) / px * 1e4
		t.NetBps = t.GrossBps - 2*(p.FeeBps+p.SlippageBps)
		for fi < len(funding) && !funding[fi].At.After(t.Entry) {
			fi++
		}
		for ; fi < len(funding) && !funding[fi].At.After(at); fi++ {
			t.NetBps -= sign * funding[fi].Rate * 1e4
		}
		out = append(out, t)
		open = false
		if p.PauseAfterStop && (why == "stop" || why == "stop_gap") {
			paused = at.UTC().Truncate(24 * time.Hour).Add(24 * time.Hour)
		}
	}
	for i := 1; i < len(bars); i++ {
		prev, b := bars[i-1], bars[i]
		contiguous := b.Open.Sub(prev.Open) == p.Timeframe
		if open {
			if prev.Ready && exit(i-1) == strategy.Close {
				closeAt(b.Open, b.O, "rule_exit")
			} else if b.Open.Sub(t.Entry) >= p.MaxHold {
				closeAt(b.Open, b.O, "max_hold")
			}
		} else if prev.Ready && contiguous && !b.Open.Before(paused) {
			if s := entry(i - 1); s == strategy.Long || s == strategy.Short {
				open, px = true, b.O
				t = Trade{Long: s == strategy.Long, Entry: b.Open}
			}
		}
		if !open {
			continue
		}
		stop, tp := px*(1-p.StopBps/1e4), px*(1+p.TakeProfitBps/1e4)
		hitStop, hitTP, gap := b.L <= stop, b.H >= tp, b.O <= stop
		if !t.Long {
			stop, tp = px*(1+p.StopBps/1e4), px*(1-p.TakeProfitBps/1e4)
			hitStop, hitTP, gap = b.H >= stop, b.L <= tp, b.O >= stop
		}
		end := b.Open.Add(p.Timeframe)
		switch {
		case gap:
			closeAt(b.Open, b.O, "stop_gap")
		case hitStop:
			closeAt(end, stop, "stop")
		case hitTP:
			closeAt(end, tp, "take_profit")
		}
	}
	return out
}

// Summary describes a set of trades. TStat is the mean over its standard
// error: below about 2 the result is not distinguishable from luck.
type Summary struct {
	Trades                       int
	WinRate                      float64
	GrossMean, NetMean, NetTotal float64
	GrossTStat, NetTStat         float64
	ProfitFactor, MaxDrawdown    float64
	Reasons                      map[string]int
}

// Summarize computes the statistics, in bps of one position's notional.
func Summarize(ts []Trade) Summary {
	s := Summary{Trades: len(ts), Reasons: map[string]int{}}
	if len(ts) == 0 {
		return s
	}
	var gross, net []float64
	var win, loss, equity, peak float64
	wins := 0
	for _, t := range ts {
		s.Reasons[t.Reason]++
		gross, net = append(gross, t.GrossBps), append(net, t.NetBps)
		if t.NetBps > 0 {
			wins++
			win += t.NetBps
		} else {
			loss -= t.NetBps
		}
		equity += t.NetBps
		peak = math.Max(peak, equity)
		s.MaxDrawdown = math.Max(s.MaxDrawdown, peak-equity)
	}
	s.WinRate, s.NetTotal = float64(wins)/float64(len(ts)), equity
	if loss > 0 {
		s.ProfitFactor = win / loss
	}
	s.GrossMean, s.GrossTStat = meanT(gross)
	s.NetMean, s.NetTStat = meanT(net)
	return s
}

func meanT(v []float64) (mean, t float64) {
	n := float64(len(v))
	for _, x := range v {
		mean += x / n
	}
	if n < 2 {
		return mean, 0
	}
	ss := 0.0
	for _, x := range v {
		ss += (x - mean) * (x - mean)
	}
	if sd := math.Sqrt(ss / (n - 1)); sd > 0 {
		t = mean / (sd / math.Sqrt(n))
	}
	return mean, t
}
