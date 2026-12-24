package mvp

import (
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"qtrs/internal/strategy"
)

// The intersect entry (strategy.entry "intersect") is the Owner's rule set of
// 2026-12-24. All three conditions of ONE side must appear within
// strategy.window; the entry comes on the candle that completes them:
//
//  1. RSI divergence on 15m and on 1h, at most six hours apart;
//  2. EMA20 crossing EMA100 or EMA200, or EMA100 crossing EMA200;
//  3. a retest: the price comes back to a busy price level that already turned
//     it, and closes away from it on high volume.
//
// Each occurrence is used once. The stop is behind the furthest of the three.
// Everything follows from the closed candles, so a restart changes nothing.

const (
	entryIntersect = "intersect"
	viaIntersect   = "intersect"

	intersectHour     = 4 // 15m candles in one hour
	divPairBars       = 6 * intersectHour
	divMaxAge         = 60
	divMinRSI         = 3.0
	divSettle         = 20 // candles before RSI is used
	levelBars         = 48 * intersectHour
	levelBin          = 0.0005 // width of one price row, as a fraction
	levelBusy         = 1.5
	levelTouch        = 0.0008
	retestVolume      = 1.5
	retestVolumeBars  = 20
	retestBack        = 24 * intersectHour
	retestGap         = 4
	retestAwayATR     = 2.0
	intersectStopATR  = 0.25
	intersectCrossATR = 2.0
)

func (s *StrategyPolicy) intersect() bool { return s != nil && s.Entry == entryIntersect }

// IntersectState is when each condition last appeared and is still usable, for
// a status answer.
type IntersectState struct {
	Long  [3]bool `json:"long"`
	Short [3]bool `json:"short"`
}

type intersectEvent struct {
	at, kind int
	sign     float64
	stop     float64
}

func hourly(bars []Bar) (out []Bar, last []int) {
	for i, b := range bars {
		open := b.OpenTimeUTC.Truncate(time.Hour)
		if n := len(out); n == 0 || !out[n-1].OpenTimeUTC.Equal(open) {
			h := b
			h.OpenTimeUTC, h.CloseTimeExclusive = open, open.Add(time.Hour)
			out, last = append(out, h), append(last, i)
			continue
		}
		h := &out[len(out)-1]
		h.High, h.Low, h.Close = math.Max(h.High, b.High), math.Min(h.Low, b.Low), b.Close
		h.Volume += b.Volume
		last[len(last)-1] = i
	}
	// Only whole hours count: the first may have started before the window, and
	// the last may not have closed.
	if len(out) > 0 && !bars[0].OpenTimeUTC.Equal(out[0].OpenTimeUTC) {
		out, last = out[1:], last[1:]
	}
	if n := len(out); n > 0 && bars[last[n-1]].CloseTimeExclusive.Before(out[n-1].CloseTimeExclusive) {
		out, last = out[:n-1], last[:n-1]
	}
	return out, last
}

func rsiSeries(bars []Bar) []float64 {
	out := make([]float64, len(bars))
	up, down := 0.0, 0.0
	for i := range bars {
		out[i] = 50
		if i == 0 {
			continue
		}
		d := bars[i].Close - bars[i-1].Close
		up += (math.Max(d, 0) - up) / rsiWindow
		down += (math.Max(-d, 0) - down) / rsiWindow
		if up+down > 0 {
			out[i] = 100 * up / (up + down)
		}
	}
	return out
}

func atrSeries(bars []Bar) []float64 {
	out := make([]float64, len(bars))
	a := 0.0
	for i, b := range bars {
		r := b.High - b.Low
		if i == 0 {
			a = r
		} else {
			prev := bars[i-1].Close
			r = math.Max(r, math.Max(math.Abs(b.High-prev), math.Abs(b.Low-prev)))
		}
		a += (r - a) / atrWindow
		out[i] = a
	}
	return out
}

type divergence struct {
	at      int // the 15m candle that made it known
	sign    float64
	extreme float64
	hour    bool
}

// divergences compares each turning point with the one before it on that side.
func divergences(bars []Bar, wing int, known func(int) int, hour bool) (out []divergence) {
	r := rsiSeries(bars)
	last := map[float64]int{}
	for i := wing + divSettle; i+wing < len(bars); i++ {
		for _, sign := range []float64{1, -1} {
			turn := true
			for j := i - wing; j <= i+wing && turn; j++ {
				turn = signedLow(bars[j], sign) >= signedLow(bars[i], sign)
			}
			if !turn {
				continue
			}
			q, ok := last[sign]
			last[sign] = i
			if ok && i-q > wing && i-q <= divMaxAge && signedLow(bars[q], sign) > signedLow(bars[i], sign) && sign*(r[i]-r[q]) >= divMinRSI {
				out = append(out, divergence{known(i + wing), sign, sign * signedLow(bars[i], sign), hour})
			}
		}
	}
	return out
}

func divergenceEvents(bars []Bar, atrs []float64) (out []intersectEvent) {
	hours, last := hourly(bars)
	all := append(divergences(bars, pivotWing, func(i int) int { return i }, false),
		divergences(hours, 2, func(i int) int { return last[i] }, true)...)
	sort.SliceStable(all, func(i, j int) bool { return all[i].at < all[j].at })
	latest := map[bool]map[float64]divergence{false: {}, true: {}}
	for _, d := range all {
		latest[d.hour][d.sign] = d
		o, ok := latest[!d.hour][d.sign]
		if !ok || d.at-o.at > divPairBars {
			continue
		}
		extreme := d.sign * math.Min(d.sign*d.extreme, d.sign*o.extreme)
		out = append(out, intersectEvent{at: d.at, kind: 0, sign: d.sign, stop: extreme - d.sign*intersectStopATR*atrs[d.at]})
	}
	return out
}

func crossEvents(bars []Bar, atrs []float64) (out []intersectEvent) {
	closes := make([]float64, len(bars))
	for i, b := range bars {
		closes[i] = b.Close
	}
	lines := [][]float64{emaSeries(closes, emaFast), emaSeries(closes, emaSlow), emaSeries(closes, emaBase)}
	for i := emaBase; i < len(bars); i++ {
		for _, p := range [][2]int{{0, 1}, {0, 2}, {1, 2}} {
			was, is := lines[p[0]][i-1] > lines[p[1]][i-1], lines[p[0]][i] > lines[p[1]][i]
			if was == is {
				continue
			}
			sign := -1.0
			if is {
				sign = 1
			}
			out = append(out, intersectEvent{at: i, kind: 1, sign: sign, stop: closes[i] - sign*intersectCrossATR*atrs[i]})
			break
		}
	}
	return out
}

// busyLevels are the prices that traded far more than others in w.
func busyLevels(w []Bar) (out []float64) {
	rows := map[int]float64{}
	total := 0.0
	for _, b := range w {
		rows[int(math.RoundToEven(math.Log((b.High+b.Low+b.Close)/3)/levelBin))] += b.Volume
		total += b.Volume
	}
	least := levelBusy * total / float64(len(rows))
	for row, v := range rows {
		if v > 0 && v >= least && v >= rows[row-1] && v >= rows[row+1] && v >= rows[row-2] && v >= rows[row+2] {
			out = append(out, math.Exp(float64(row)*levelBin))
		}
	}
	return out
}

func retestEvents(bars []Bar, atrs []float64) (out []intersectEvent) {
	for i := levelBars; i < len(bars); i++ {
		b, mean := bars[i], 0.0
		for _, p := range bars[i-retestVolumeBars : i] {
			mean += p.Volume / retestVolumeBars
		}
		if !(mean > 0 && b.Volume >= retestVolume*mean) {
			continue
		}
		levels := busyLevels(bars[i+1-levelBars : i+1])
		for _, sign := range []float64{1, -1} {
			if sign*(b.Close-b.Open) <= 0 {
				continue
			}
			wick, best := sign*signedLow(b, sign), 0.0
			for _, level := range levels {
				near := level * levelTouch
				if math.Abs(wick-level) > near || sign*(b.Close-level) <= near || !turnedBefore(bars, i, sign, level, near, atrs[i]) {
					continue
				}
				d, was := math.Abs(level-wick), math.Abs(best-wick)
				if best == 0 || d < was || d == was && level < best {
					best = level
				}
			}
			if best > 0 {
				out = append(out, intersectEvent{at: i, kind: 2, sign: sign,
					stop: sign*math.Min(sign*wick, sign*best) - sign*intersectStopATR*atrs[i]})
			}
		}
	}
	return out
}

// turnedBefore reports that the level held once and the price then left it.
func turnedBefore(bars []Bar, i int, sign, level, near, atrValue float64) bool {
	held := false
	for q := max(0, i-retestBack); q < i; q++ {
		if !held && q < i-retestGap && math.Abs(sign*signedLow(bars[q], sign)-level) <= near && sign*(bars[q].Close-level) > 0 {
			held = true
		}
		if held && -signedLow(bars[q], -sign)-sign*level > retestAwayATR*atrValue {
			return true
		}
	}
	return false
}

func newIntersectSetup(cfg *Config, s Snapshot, bars []Bar) *PullbackSetup {
	n := len(bars)
	if n < emaMinWarmup {
		return nil
	}
	p := &PullbackSetup{TargetR: cfg.Strategy.TargetR, Intersect: &IntersectState{}}
	p.BaseLow, p.BaseHigh = oldWick(bars, 1, s.ATR, cfg.Strategy.BaseBars), oldWick(bars, -1, s.ATR, cfg.Strategy.BaseBars)
	p.SwingLow, p.SwingHigh = extremes(bars[n-cfg.Strategy.SwingBars:])
	atrs := atrSeries(bars)
	events := append(append(divergenceEvents(bars, atrs), crossEvents(bars, atrs)...), retestEvents(bars, atrs)...)
	sort.SliceStable(events, func(i, j int) bool {
		if events[i].at != events[j].at {
			return events[i].at < events[j].at
		}
		return events[i].sign < events[j].sign
	})
	window := int(cfg.Strategy.Window / (15 * time.Minute))
	open := map[float64]*[3]*intersectEvent{1: {}, -1: {}}
	for k := range events {
		e := &events[k]
		have := open[e.sign]
		have[e.kind] = e
		complete, stop := true, math.Inf(1)
		for _, x := range have {
			if complete = complete && x != nil && e.at-x.at <= window; !complete {
				break
			}
			stop = math.Min(stop, e.sign*x.stop)
		}
		if !complete {
			continue
		}
		*have = [3]*intersectEvent{}
		if e.at == n-1 && e.sign*bars[n-1].Close > stop {
			p.Via, p.Side, p.StopAt = viaIntersect, SideLong, e.sign*stop
			if e.sign < 0 {
				p.Side = SideShort
			}
		}
	}
	for kind := range 3 {
		usable := func(e *intersectEvent) bool { return e != nil && n-e.at <= window }
		p.Intersect.Long[kind], p.Intersect.Short[kind] = usable(open[1][kind]), usable(open[-1][kind])
	}
	return p
}

func intersectEntry(p *PullbackSetup) (strategy.Signal, string) {
	const all = "RSI divergence, EMA cross and retest within the window"
	switch {
	case !p.ready():
		return strategy.NoTrade, "not all of: " + all
	case p.Side == SideLong:
		return strategy.Long, "long setup: " + all
	}
	return strategy.Short, "short setup: " + all
}

// oppositeSignal closes a position the rules opened when all conditions of the
// other side have just been completed, or when the trend has turned. The trend is
// checked by its side, not by the cross, so a cross missed while the bot was off
// still closes the position.
func (r *Runtime) oppositeSignal(exp Exposure, p *PullbackSetup) (bool, string) {
	if r.cfg.Strategy.trend() && p != nil && p.Side != exp.Side {
		return true, "the trend turned: EMA20 and EMA60 crossed back"
	}
	if !r.cfg.Strategy.intersect() || p == nil || !p.ready() || p.Side == exp.Side {
		return false, ""
	}
	return true, "opposite signal: every " + string(p.Side) + " condition has appeared"
}

// intersectLine is the setup part of a /status answer.
func (s EntrySignal) intersectLine() string {
	at, p := s.CandleCloseUTC.In(thaiZone).Format("15:04"), s.Setup
	if p.ready() {
		return fmt.Sprintf("**สัญญาณ %s** (แท่ง %s)\n✅ ครบทั้ง 3 ข้อ", p.Side, at)
	}
	row := func(have [3]bool) string {
		var parts []string
		for i, name := range []string{"Divergence", "EMA ตัด", "Re-test"} {
			mark := "❌ "
			if have[i] {
				mark = "✅ "
			}
			parts = append(parts, mark+name)
		}
		return strings.Join(parts, " · ")
	}
	return fmt.Sprintf("**ยังไม่มีสัญญาณ** (แท่ง %s) ต้องครบฝั่งเดียวกัน\nLong: %s\nShort: %s", at,
		row(p.Intersect.Long), row(p.Intersect.Short))
}
