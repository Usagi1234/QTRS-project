package mvp

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// ConfirmPolicy lets higher timeframes take part in the decision. Entries still
// come from feed.timeframe only; ANY ONE of these timeframes whose averages point
// the same way (EMA20, 100 and 200 in order) is enough to confirm one. A position
// the rules opened is closed once none of them points its way any more.
type ConfirmPolicy struct {
	Timeframes []string `yaml:"timeframes"`
}

const (
	confirmBars    = 480 // as many candles as the entry timeframe's averages use
	confirmMinBars = 300
	confirmTimeout = 3 * time.Second
	confirmRetry   = 30 * time.Second
)

func (c *Config) validateConfirm() error {
	p := c.Strategy.Confirm
	if p == nil {
		return nil
	}
	if !c.Strategy.frequent() {
		return bad("strategy.confirm", "needs strategy.entry "+entryFrequent)
	}
	prev, err := TimeframeDuration(c.Feed.Timeframe)
	if err != nil || len(p.Timeframes) == 0 {
		return bad("strategy.confirm.timeframes", "must name at least one timeframe")
	}
	for _, name := range p.Timeframes {
		tf, err := TimeframeDuration(name)
		if err != nil || tf <= prev {
			return bad("strategy.confirm.timeframes", "must be known, above feed.timeframe and in rising order")
		}
		prev = tf
	}
	return nil
}

// FrameTrend is the direction of one higher timeframe. Side is empty when its
// averages are not in order; Known is false when it has no usable candles.
type FrameTrend struct {
	Timeframe string `json:"timeframe"`
	Side      Side   `json:"side,omitempty"`
	Known     bool   `json:"known"`
}

type higherFrame struct {
	name          string
	tf            time.Duration
	fetch         func(ctx context.Context, from, to time.Time) ([]Bar, error)
	side          Side
	closed, tried time.Time
}

type higherFrames []*higherFrame

func newHigherFrames(p *ConfirmPolicy, source func(timeframe string) (*PublicBars, error)) (higherFrames, error) {
	var out higherFrames
	for _, name := range p.Timeframes {
		tf, err := TimeframeDuration(name)
		if err != nil {
			return nil, err
		}
		bars, err := source(name)
		if err != nil {
			return nil, err
		}
		out = append(out, &higherFrame{name: name, tf: tf, fetch: bars.ClosedBars})
	}
	return out, nil
}

// refresh reads a timeframe again once its next candle has closed. A failed read
// keeps the previous candle, and is tried again after confirmRetry.
func (f *higherFrame) refresh(ctx context.Context, now time.Time) {
	if now.Before(f.closed.Add(f.tf)) || now.Sub(f.tried) < confirmRetry && !now.Before(f.tried) {
		return
	}
	f.tried = now
	ctx, cancel := context.WithTimeout(ctx, confirmTimeout)
	defer cancel()
	bars, err := f.fetch(ctx, now.UTC().Truncate(f.tf).Add(-confirmBars*f.tf), now.UTC())
	if err != nil {
		return
	}
	bars = canonicalBars(bars)
	if n := len(bars); n < confirmMinBars || countMissingBars(bars, f.tf) > 0 {
		return
	}
	f.side, f.closed = averageSide(bars), bars[len(bars)-1].CloseTimeExclusive
}

func averageSide(bars []Bar) Side {
	closes := make([]float64, len(bars))
	for i, b := range bars {
		closes[i] = b.Close
	}
	fast, slow, base := ema(closes, emaFast), ema(closes, emaSlow), ema(closes, emaBase)
	switch {
	case fast > slow && slow > base:
		return SideLong
	case fast < slow && slow < base:
		return SideShort
	}
	return ""
}

// trends refreshes and reports every timeframe. A candle is usable until the one
// after it should also have closed.
func (h higherFrames) trends(ctx context.Context, now time.Time) []FrameTrend {
	out := make([]FrameTrend, 0, len(h))
	for _, f := range h {
		f.refresh(ctx, now)
		t := FrameTrend{Timeframe: f.name}
		if !f.closed.IsZero() && now.Before(f.closed.Add(2*f.tf)) {
			t.Side, t.Known = f.side, true
		}
		out = append(out, t)
	}
	return out
}

// confirmation reports which timeframes point to side, and whether all are known.
func confirmation(trends []FrameTrend, side Side) (by []string, known bool) {
	known = len(trends) > 0
	for _, t := range trends {
		known = known && t.Known
		if t.Known && side != "" && t.Side == side {
			by = append(by, t.Timeframe)
		}
	}
	return by, known
}

// confirmSetup adds the higher timeframes to the setup. Without a confirmation,
// or without data, there is no entry.
func (r *Runtime) confirmSetup(ctx context.Context, s *Snapshot, now time.Time) {
	if r.cfg.Strategy == nil || r.cfg.Strategy.Confirm == nil {
		return
	}
	r.higherTrends = r.higher.trends(ctx, now)
	if p := s.Setup; p != nil {
		p.Higher = r.higherTrends
		p.ConfirmedBy, _ = confirmation(p.Higher, p.Side)
		p.Unconfirmed = len(p.ConfirmedBy) == 0
	}
}

// confirmationLost reports that no higher timeframe points the position's way any
// more. Missing data never closes a position: its stop and target protect it.
func (r *Runtime) confirmationLost(exp Exposure) (bool, string) {
	if r.cfg.Strategy == nil || r.cfg.Strategy.Confirm == nil {
		return false, ""
	}
	by, known := confirmation(r.higherTrends, exp.Side)
	if !known || len(by) > 0 {
		return false, ""
	}
	return true, "higher timeframes: none of " + strings.Join(r.cfg.Strategy.Confirm.Timeframes, ", ") + " points to " + string(exp.Side) + " any more"
}

// higherLine is the higher-timeframe part of a /status answer.
func (p *PullbackSetup) higherLine() string {
	if len(p.Higher) == 0 {
		return ""
	}
	var parts []string
	for _, t := range p.Higher {
		word := "ไม่ชัด"
		switch {
		case !t.Known:
			word = "ยังไม่มีข้อมูล"
		case t.Side == SideLong:
			word = "ขึ้น 🟢"
		case t.Side == SideShort:
			word = "ลง 🔴"
		}
		parts = append(parts, fmt.Sprintf("%s %s", t.Timeframe, word))
	}
	return "\nกราฟใหญ่: " + strings.Join(parts, " · ")
}
