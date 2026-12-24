package mvp

import (
	"fmt"
	"strings"
	"time"

	"qtrs/internal/strategy"
)

// EntrySignal is what the entry rules say about the last closed candle, for a
// status answer. It only reports: no gate and no order reads it.
type EntrySignal struct {
	CandleCloseUTC time.Time `json:"candle_close_utc"`
	// Side is the direction the averages point to; the checks are for it.
	Side    string  `json:"side"`
	TrendOK bool    `json:"trend_ok"`
	PriceOK bool    `json:"price_ok"`
	RSIOK   bool    `json:"rsi_ok"`
	RSI     float64 `json:"rsi"`
	// Line names the average the price is compared with.
	Line     string `json:"line"`
	Complete bool   `json:"complete"`
	// NextCheckUTC is the next candle close; the rules run just after it.
	NextCheckUTC time.Time `json:"next_check_utc"`
	// Setup replaces the three checks above under strategy.entry pullback.
	Setup *PullbackSetup `json:"pullback,omitempty"`
	// WaitingForCandle is true while the ONLY thing wrong with the market data
	// is that the last candle has already been judged and the next one is not
	// closed yet. That is the normal state for most of every candle.
	WaitingForCandle bool `json:"waiting_for_candle"`
}

// entrySignal describes the engine's current snapshot, or nil when the rules
// are not in charge or have no usable values.
func (e *Engine) entrySignal(now time.Time) *EntrySignal {
	if !e.hasSnapshot || !RuleBasedEnabled(e.cfg) {
		return nil
	}
	s := e.snapshot
	tf, err := TimeframeDuration(e.cfg.Feed.Timeframe)
	if err != nil || s.LastClosedCloseUTC.IsZero() {
		return nil
	}
	in := strategy.Inputs{Close: s.LastClose, SMAFast: s.SMAFast, SMASlow: s.SMASlow, Base: s.Base, ATR: s.ATR, RSI: s.RSI}
	long := s.SMAFast >= s.SMASlow
	c, ok := strategy.SMARSIChecks(long, in)
	if !ok {
		return nil
	}
	out := &EntrySignal{CandleCloseUTC: s.LastClosedCloseUTC.UTC(), Side: string(SideLong), RSI: s.RSI,
		Line:    e.cfg.Feed.averageNames()[0],
		TrendOK: c.Trend, PriceOK: c.Price, RSIOK: c.RSI, Complete: c.All()}
	if !long {
		out.Side = string(SideShort)
	}
	if e.cfg.pullback() {
		if s.Setup == nil {
			return nil
		}
		out.Setup, out.Complete = s.Setup, s.Setup.ready()
		if s.Setup.Side != "" {
			out.Side = string(s.Setup.Side)
		}
	}
	// A candle that has just closed is still to be judged, so it is the next
	// check until its freshness bound has passed.
	maxAge := *e.cfg.Risk.MaxDataAge
	next := out.CandleCloseUTC.Add(tf)
	late := now.Sub(next) > maxAge
	for now.Sub(next) > maxAge {
		next = next.Add(tf)
	}
	out.NextCheckUTC = next
	out.WaitingForCandle = e.health.FeedLive && !late && now.Sub(out.CandleCloseUTC) > maxAge
	for _, b := range s.Readiness.Blockers {
		if !strings.HasPrefix(b, "snapshot is stale") {
			out.WaitingForCandle = false
		}
	}
	return out
}

var thaiZone = time.FixedZone("ICT", 7*60*60)

// line renders the signal, for example
// "สัญญาณ SHORT (แท่ง 02:15): ✅ เทรนด์ · ❌ ราคาไม่ต่ำกว่าเส้น SMA9 · ✅ RSI 35".
func (s EntrySignal) line() string {
	mark := func(ok bool, pass, fail string) string {
		if ok {
			return "✅ " + pass
		}
		return "❌ " + fail
	}
	if p := s.Setup; p != nil {
		if p.Frequent {
			return s.frequentLine()
		}
		if p.Intersect != nil {
			return s.intersectLine()
		}
		if p.Trend {
			return s.trendLine()
		}
		if p.Side == "" {
			return fmt.Sprintf("**สัญญาณ** (แท่ง %s)\n❌ เส้น EMA ยังไม่เรียงกัน", s.CandleCloseUTC.In(thaiZone).Format("15:04"))
		}
		return fmt.Sprintf("**สัญญาณ %s** (แท่ง %s)\n", s.Side, s.CandleCloseUTC.In(thaiZone).Format("15:04")) +
			strings.Join([]string{"✅ เทรนด์", mark(p.Touched, "ย่อถึงเส้น", "ยังไม่ย่อถึง EMA100"),
				mark(p.Turned, "กลับตัว", "ยังไม่กลับตัวใกล้เส้น"), mark(p.Room, "ระยะ TP", "TP ใกล้กว่า SL")}, " · ")
	}
	price, rsi := "ราคาไม่สูงกว่าเส้น "+s.Line, "50–70"
	if s.Side == string(SideShort) {
		price, rsi = "ราคาไม่ต่ำกว่าเส้น "+s.Line, "30–50"
	}
	return fmt.Sprintf("**สัญญาณ %s** (แท่ง %s)\n%s · %s · %s", s.Side,
		s.CandleCloseUTC.In(thaiZone).Format("15:04"),
		mark(s.TrendOK, "เทรนด์", "เทรนด์ยังไม่ชัด"), mark(s.PriceOK, "ราคา", price),
		mark(s.RSIOK, fmt.Sprintf("RSI %.1f", s.RSI), fmt.Sprintf("RSI %.1f (ต้อง %s)", s.RSI, rsi)))
}
