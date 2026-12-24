package mvp

import (
	"fmt"
	"math"
	"time"

	"qtrs/internal/strategy"
)

// StrategyPolicy replaces "follow the trend" with "buy the dip inside it":
// wait until the price has come back to EMA100, enter when a candle closes back
// in the trend's direction, put the stop below the recent base and the target
// at the recent extreme. It needs feed.averages ema_20_100_200.
type StrategyPolicy struct {
	// Entry is "pullback", "frequent" (frequent.go), "intersect"
	// (intersect.go) or "trend" (trend.go).
	Entry string `yaml:"entry"`
	// BaseBars is how far back the base (stop) is looked for, SwingBars how far
	// back the extreme (target) is.
	BaseBars  int `yaml:"base_bars"`
	SwingBars int `yaml:"swing_bars"`
	// MinStopBps keeps the stop clear of spread; risk.stop_distance_bps is the
	// widest stop.
	MinStopBps float64 `yaml:"min_stop_bps"`
	// Window is how close together all conditions must appear, for "intersect" only.
	Window time.Duration `yaml:"window"`
	// TargetR is the target as a multiple of the stop, not for "pullback".
	TargetR float64 `yaml:"target_r"`
	// MinTargetBps, not for "pullback", is the nearest a target may be, so that
	// a full win always pays more than the fees. 0 means no such floor.
	MinTargetBps float64 `yaml:"min_target_bps"`
	// ProfitLock, when set, moves the exit up to the first resistance.
	ProfitLock *ProfitLock `yaml:"profit_lock"`
	// Confirm adds higher timeframes to entries and exits (see confirm.go).
	Confirm *ConfirmPolicy `yaml:"confirm"`
}

// ProfitLock is the "second target": once a candle has closed beyond the first
// resistance on the way to the target (support for a SHORT), that level becomes
// the new stop. A trade that then turns back is closed there, still in profit.
//
// The first resistance is the nearest earlier peak at least MinBps from the
// entry and at most MaxShare of the way to the target, else halfway or MinBps,
// whichever is further.
type ProfitLock struct {
	MinBps   float64 `yaml:"min_bps"`
	MaxShare float64 `yaml:"max_share"`
	// Halfway ignores earlier peaks: the level is always halfway or MinBps.
	Halfway bool `yaml:"halfway"`
}

const (
	entryPullback = "pullback"
	// A touch of EMA100 counts for this many candles.
	pullbackTouchBars = 6
	pullbackTouchATR  = 0.25 // how near to the line counts as a touch
	pullbackNearATR   = 1.0  // how far from the line the entry may still be
	pullbackStopATR   = 0.1  // the stop's room beyond the base
)

func (c *Config) pullback() bool {
	return c.Strategy != nil && (c.Strategy.Entry == entryPullback || c.Strategy.byMultiple())
}

// byMultiple reports a target set as a multiple of the stop.
func (s *StrategyPolicy) byMultiple() bool { return s.frequent() || s.intersect() || s.trend() }

func (c *Config) validateStrategy() error {
	s := c.Strategy
	if s == nil {
		return nil
	}
	in := func(v, lo, hi float64) bool { return v >= lo && v <= hi } // false for NaN
	switch {
	case s.Entry != entryPullback && !s.byMultiple():
		return bad("strategy.entry", "must be "+entryPullback+", "+entryFrequent+", "+entryIntersect+" or "+entryTrend)
	case s.trend() && c.Feed.Timeframe != "4h":
		return bad("feed.timeframe", "must be 4h with strategy.entry "+entryTrend)
	case s.trend() && c.Advisor != nil && *c.Advisor.Enabled:
		return bad("advisor.enabled", "must be false with strategy.entry "+entryTrend+": the advisor needs shorter candles")
	case s.intersect() && (c.Feed.Timeframe != "15m" || s.Window < time.Hour || s.Window > 24*time.Hour):
		return bad("strategy.window", "must be 1h to 24h, with feed.timeframe 15m")
	case !s.intersect() && s.Window != 0:
		return bad("strategy.window", "needs strategy.entry "+entryIntersect)
	case s.byMultiple() && !in(s.TargetR, 0.5, 5):
		return bad("strategy.target_r", "must be between 0.5 and 5")
	case !s.byMultiple() && s.TargetR != 0:
		return bad("strategy.target_r", "cannot be used with strategy.entry "+entryPullback)
	case !RuleBasedEnabled(c) || !c.Feed.ema():
		return bad("strategy.entry", "needs the proposer "+AdapterRule+" and feed.averages "+AveragesEMA)
	case c.Risk.LineStop != nil:
		return bad("risk.line_stop", "cannot be combined with strategy.entry "+s.Entry)
	case s.BaseBars < pullbackTouchBars || s.BaseBars > 200:
		return bad("strategy.base_bars", fmt.Sprintf("must be %d to 200", pullbackTouchBars))
	case s.SwingBars < s.BaseBars || s.SwingBars > 200:
		return bad("strategy.swing_bars", "must be from strategy.base_bars to 200")
	case !in(s.MinStopBps, 5, *c.Risk.StopDistanceBps):
		return bad("strategy.min_stop_bps", "must be between 5 and risk.stop_distance_bps")
	}
	if m := s.MinTargetBps; m != 0 {
		fees := 2 * *c.Risk.Capital.AssumedFeeBpsPerSide
		switch {
		case !s.byMultiple():
			return bad("strategy.min_target_bps", "cannot be used with strategy.entry "+entryPullback)
		case !(m > fees && m <= 200):
			return bad("strategy.min_target_bps", fmt.Sprintf("must be above the fees of a round trip (%.1f) and at most 200", fees))
		case s.ProfitLock != nil && !(s.ProfitLock.MinBps > fees):
			return bad("strategy.profit_lock.min_bps", fmt.Sprintf("must be above the fees of a round trip (%.1f)", fees))
		case s.ProfitLock != nil && s.ProfitLock.MinBps > s.ProfitLock.MaxShare*m:
			return bad("strategy.profit_lock.min_bps", "leaves no room before the nearest target")
		}
	}
	if l := s.ProfitLock; l != nil {
		switch {
		case !in(l.MinBps, 5, 500):
			return bad("strategy.profit_lock.min_bps", "must be between 5 and 500")
		case !in(l.MaxShare, 0.5, 0.95):
			return bad("strategy.profit_lock.max_share", "must be between 0.5 and 0.95")
		}
	}
	return c.validateConfirm()
}

// PullbackSetup is what the last closed candle says, for the direction of the
// averages. Side is empty when they are not in order.
type PullbackSetup struct {
	Side    Side `json:"side"`
	Touched bool `json:"touched_ema100"`
	Turned  bool `json:"turned_back"`
	Room    bool `json:"room_to_target"`
	// Under "frequent", Via names the setup that fired (the three checks above
	// are unused) and the base is the nearest old wick on each side.
	Frequent bool    `json:"frequent,omitempty"`
	Via      string  `json:"via,omitempty"`
	TargetR  float64 `json:"target_r,omitempty"`
	// Under "intersect", StopAt is the price of the stop of the signal.
	Intersect *IntersectState `json:"intersect,omitempty"`
	Trend     bool            `json:"trend,omitempty"`
	StopAt    float64         `json:"stop_at,omitempty"`
	// Low and High of the base and of the longer swing.
	BaseLow   float64 `json:"base_low"`
	BaseHigh  float64 `json:"base_high"`
	SwingLow  float64 `json:"swing_low"`
	SwingHigh float64 `json:"swing_high"`
	// The higher timeframes under strategy.confirm (see confirm.go).
	Higher      []FrameTrend `json:"higher,omitempty"`
	ConfirmedBy []string     `json:"confirmed_by,omitempty"`
	Unconfirmed bool         `json:"unconfirmed,omitempty"`
}

func (p *PullbackSetup) ready() bool {
	if p.Frequent || p.Intersect != nil || p.Trend {
		return p.Via != "" && !p.Unconfirmed
	}
	return p.Side != "" && p.Touched && p.Turned && p.Room
}

func extremes(bars []Bar) (lo, hi float64) {
	lo = math.Inf(1)
	for _, b := range bars {
		lo, hi = math.Min(lo, b.Low), math.Max(hi, b.High)
	}
	return lo, hi
}

// newPullbackSetup returns nil when the history or an indicator is missing.
func newPullbackSetup(cfg *Config, s Snapshot, bars []Bar) *PullbackSetup {
	n := len(bars)
	if !cfg.pullback() || n < cfg.Strategy.SwingBars || !usablePrice(s.Base) || !usablePrice(s.SMASlow) || !usablePrice(s.ATR) {
		return nil
	}
	if cfg.Strategy.frequent() {
		return newFrequentSetup(cfg, s, bars)
	}
	if cfg.Strategy.intersect() {
		return newIntersectSetup(cfg, s, bars)
	}
	if cfg.Strategy.trend() {
		return newTrendSetup(cfg, s, bars)
	}
	p := &PullbackSetup{}
	p.BaseLow, p.BaseHigh = extremes(bars[n-cfg.Strategy.BaseBars:])
	p.SwingLow, p.SwingHigh = extremes(bars[n-cfg.Strategy.SwingBars:])
	lo, hi := extremes(bars[n-pullbackTouchBars:])
	last := bars[n-1]
	sign := 1.0
	switch {
	case s.SMAFast > s.SMASlow && s.SMASlow > s.Base:
		p.Side, p.Touched = SideLong, lo <= s.SMASlow+pullbackTouchATR*s.ATR
	case s.SMAFast < s.SMASlow && s.SMASlow < s.Base:
		p.Side, p.Touched, sign = SideShort, hi >= s.SMASlow-pullbackTouchATR*s.ATR, -1
	default:
		return p
	}
	beyond := sign * (last.Close - s.SMASlow)
	p.Turned = beyond > 0 && beyond <= pullbackNearATR*s.ATR && sign*(last.Close-last.Open) > 0
	stop, target := p.exits(cfg, s, p.Side)
	p.Room = target >= stop
	return p
}

// exits gives the stop and target distances in bps of the last close.
func (p *PullbackSetup) exits(cfg *Config, s Snapshot, side Side) (stop, target float64) {
	base, swing := s.LastClose-p.BaseLow, p.SwingHigh-s.LastClose
	if side == SideShort {
		base, swing = p.BaseHigh-s.LastClose, s.LastClose-p.SwingLow
	}
	stop = (base + pullbackStopATR*s.ATR) / s.LastClose * 1e4
	if p.StopAt > 0 && side == p.Side {
		stop = math.Abs(s.LastClose-p.StopAt) / s.LastClose * 1e4
	}
	stop = math.Min(math.Max(stop, cfg.Strategy.MinStopBps), *cfg.Risk.StopDistanceBps)
	if p.TargetR > 0 {
		return stop, math.Max(stop*p.TargetR, cfg.Strategy.MinTargetBps)
	}
	return stop, swing / s.LastClose * 1e4
}

// pullbackPolicy is entryPolicy for this strategy. An entry the Owner pressed
// may have no room to the swing; it then aims at 1.5 times its stop.
func pullbackPolicy(cfg *Config, s Snapshot, action EntryAction) *Config {
	stop := *cfg.Risk.StopDistanceBps
	target := *cfg.Risk.TakeProfitBps
	if s.Setup != nil && s.LastClose > 0 {
		side := SideLong
		if action == ActionShort {
			side = SideShort
		}
		stop, target = s.Setup.exits(cfg, s, side)
		if !(target >= stop) {
			target = 1.5 * stop
		}
	}
	return withExits(cfg, stop, target)
}

func withExits(cfg *Config, stop, target float64) *Config {
	c, risk := *cfg, *cfg.Risk
	risk.StopDistanceBps, risk.TakeProfitBps = &stop, &target
	c.Risk = &risk
	return &c
}

func pullbackEntry(p *PullbackSetup) (strategy.Signal, string) {
	if p.Frequent {
		return frequentEntry(p)
	}
	if p.Intersect != nil {
		return intersectEntry(p)
	}
	if p.Trend {
		return trendEntry(p)
	}
	facts := fmt.Sprintf("side=%s touched=%t turned=%t room=%t", orUnknown(string(p.Side)), p.Touched, p.Turned, p.Room)
	switch {
	case !p.ready():
		return strategy.NoTrade, "no finished pullback: " + facts
	case p.Side == SideLong:
		return strategy.Long, "pullback in an uptrend: " + facts
	}
	return strategy.Short, "pullback in a downtrend: " + facts
}

// firstResistance returns the level for a position entered at entry, from the
// candles closed before it opened, or 0 when there is no useful one. target may
// be 0 (it is not known after a restart); the swing extreme then stands in.
func (s *StrategyPolicy) firstResistance(before []Bar, side Side, entry, target float64) float64 {
	n := s.SwingBars
	if s.ProfitLock == nil || len(before) < n || !usablePrice(entry) || (side != SideLong && side != SideShort) {
		return 0
	}
	w, sign := before[len(before)-n:], 1.0
	peak := func(b Bar) float64 { return b.High }
	if side == SideShort {
		sign, peak = -1, func(b Bar) float64 { return -b.Low }
	}
	if !usablePrice(target) {
		lo, hi := extremes(w)
		if target = hi; side == SideShort {
			target = lo
		}
	}
	way, least := sign*(target-entry), entry*s.ProfitLock.MinBps/1e4
	best := 0.0
	for i := 2; i < n-2 && !s.ProfitLock.Halfway; i++ {
		top := peak(w[i])
		if top < math.Max(math.Max(peak(w[i-2]), peak(w[i-1])), math.Max(peak(w[i+1]), peak(w[i+2]))) {
			continue
		}
		if d := top - sign*entry; d >= least && d <= s.ProfitLock.MaxShare*way && (best == 0 || d < best) {
			best = d
		}
	}
	if half := math.Max(way/2, least); best == 0 && half <= s.ProfitLock.MaxShare*way {
		best = half
	}
	if best == 0 {
		return 0
	}
	return entry + sign*best
}

// lockLevel returns the first resistance of the held position and whether a
// candle has closed beyond it since the entry. It keeps no state: everything
// follows from the candles, so a restart changes nothing.
func (s *StrategyPolicy) lockLevel(bars []Bar, exp Exposure, opened time.Time) (level float64, passed bool) {
	if opened.IsZero() {
		return 0, false
	}
	n := 0
	for n < len(bars) && !bars[n].CloseTimeExclusive.After(opened) {
		n++
	}
	level = s.firstResistance(bars[:n], exp.Side, exp.EntryPrice, exp.PlannedTakeProfit)
	if level == 0 {
		return 0, false
	}
	return level, closedBeyond(bars[n:], exp.Side, level, opened)
}

// lockDue reports whether the position fell back to its moved stop. The price
// is the venue's own, taken from its unrealized result. The original stop and
// target keep resting on the exchange whatever happens here.
func (s *StrategyPolicy) lockDue(bars []Bar, exp Exposure, opened time.Time) (bool, string) {
	if s == nil || s.ProfitLock == nil || !(exp.FilledBaseQty > 0) || isNaNOrInf(exp.UnrealizedQuote) {
		return false, ""
	}
	level, passed := s.lockLevel(bars, exp, opened)
	return lockReached(level, passed, exp)
}

func lockReached(level float64, passed bool, exp Exposure) (bool, string) {
	if !passed || !(exp.FilledBaseQty > 0) || isNaNOrInf(exp.UnrealizedQuote) {
		return false, ""
	}
	move := exp.UnrealizedQuote / exp.FilledBaseQty
	if move > math.Abs(level-exp.EntryPrice) {
		return false, ""
	}
	return true, fmt.Sprintf("profit lock: the price passed %.2f and came back to it (%.2f from the entry)", level, move)
}

// lockMemo remembers the lock of the held position. The candle window covers 40
// hours, so a position held longer would otherwise forget its level.
type lockMemo struct {
	opened time.Time
	level  float64
	passed bool
}

func (r *Runtime) lockLevel(exp Exposure) (level float64, passed bool) {
	if r.cfg.Strategy == nil || r.cfg.Strategy.ProfitLock == nil {
		return 0, false
	}
	opened := r.openedAt(exp)
	level, passed = r.cfg.Strategy.lockLevel(r.feed.Bars(), exp, opened)
	if m := r.lock; !opened.IsZero() && m.opened.Equal(opened) && m.level != 0 && (level == 0 || level == m.level) {
		level, passed = m.level, m.passed || closedBeyond(r.feed.Bars(), exp.Side, m.level, opened)
	}
	r.lock = lockMemo{opened, level, passed}
	return level, passed
}

func closedBeyond(bars []Bar, side Side, level float64, opened time.Time) bool {
	for _, b := range bars {
		if b.CloseTimeExclusive.After(opened) && (side == SideLong && b.Close > level || side == SideShort && b.Close < level) {
			return true
		}
	}
	return false
}

func (r *Runtime) lockDue(exp Exposure) (bool, string) {
	level, passed := r.lockLevel(exp)
	return lockReached(level, passed, exp)
}
