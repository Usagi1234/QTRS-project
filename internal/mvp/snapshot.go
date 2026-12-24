package mvp

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"time"
)

// Bar is one CLOSED candle. There is no field for an unfinished bar: a bar
// that is still forming is dropped by the feed and can never reach a decision.
type Bar struct {
	// Symbol binds the bar to a market. A bar with no symbol, or with another
	// market's symbol, is refused rather than averaged into this market's
	// indicators (DMVP-07).
	Symbol             string
	OpenTimeUTC        time.Time
	CloseTimeExclusive time.Time
	Open               float64
	High               float64
	Low                float64
	Close              float64
	Volume             float64
	// Source names the plane the bar came from. Public production data and
	// Demo data are never mixed in one series.
	Source string
}

// Snapshot is the latest finalized market state a decision may use.
type Snapshot struct {
	// SnapshotID is an opaque internal identity for exactly this market state.
	// It is not an account identifier and carries no secret; it exists so a
	// model answer, a stored decision and a submission can be proven to refer
	// to the same inputs (DMVP-08).
	SnapshotID string `json:"snapshot_id"`

	// BarWindowID is an opaque identity for the closed-bar window alone --
	// Symbol, Timeframe, LastClosedCloseUTC and the bar series -- excluding
	// Funding, OpenInterest and Mark. Those three carry live values that can
	// change on nearly every tick even when no new bar has closed, which
	// makes SnapshotID the wrong key for "is an outstanding async question
	// still about the same decision window," as opposed to "is this the
	// exact state a model answer must be validated against" (DEMO2-ASYNC-
	// PENDING-001). BarWindowID exists only for that first question; it
	// never substitutes for SnapshotID in answer validation.
	BarWindowID string `json:"bar_window_id"`

	Symbol    string    `json:"symbol"`
	Timeframe string    `json:"timeframe"`
	AsOfUTC   time.Time `json:"as_of_utc"`

	LastClosedOpenUTC  time.Time `json:"last_closed_bar_open_utc"`
	LastClosedCloseUTC time.Time `json:"last_closed_bar_close_exclusive_utc"`
	LastClose          float64   `json:"last_close"`

	BarsUsed int     `json:"bars_used"`
	SMAFast  float64 `json:"sma_fast"`
	SMASlow  float64 `json:"sma_slow"`
	// Base is EMA200 under ema_20_100_200, where the two above hold EMA20 and
	// EMA100; 0 otherwise.
	Base float64 `json:"base_average,omitempty"`
	// Setup is set only under strategy.entry pullback.
	Setup     *PullbackSetup `json:"pullback,omitempty"`
	ATR       float64        `json:"atr"`
	RSI       float64        `json:"rsi"`
	RangeBps  float64        `json:"last_bar_range_bps"`
	TrendSign int            `json:"trend_sign"`

	DataAge time.Duration `json:"data_age"`

	// RejectedBars counts inputs that failed validation and were refused. It is
	// reported, never hidden: a snapshot assembled from partly unusable data
	// must say so.
	RejectedBars  int      `json:"rejected_bars"`
	RejectReasons []string `json:"reject_reasons,omitempty"`

	// Funding, OpenInterest and Mark carry the real auxiliary values with their
	// own age and source, or an explicit missing reason.
	Funding      MarketObservation `json:"funding"`
	OpenInterest MarketObservation `json:"open_interest"`
	Mark         MarketObservation `json:"mark_price"`

	// FundingPresent and OpenInterestPresent are kept as flat booleans for the
	// strategy-readiness rule and for reports; the authoritative detail is in
	// the observations above.
	FundingPresent      bool `json:"funding_present"`
	OpenInterestPresent bool `json:"open_interest_present"`

	MissingBars int `json:"missing_bars_in_warmup"`

	Readiness Readiness `json:"readiness"`
}

// Readiness states whether the snapshot may be used for a NEW entry, and why
// not when it may not. It never blocks exposure management.
type Readiness struct {
	ReadyForNewEntry bool     `json:"ready_for_new_entry"`
	Blockers         []string `json:"blockers,omitempty"`
	Warnings         []string `json:"warnings,omitempty"`
}

// Indicator window sizes. They are deliberately small: the MVP needs a bounded
// recent view, not a long history.
const (
	smaFastWindow = 9
	smaSlowWindow = 21
	atrWindow     = 14
	rsiWindow     = 14
	// MinWarmupBars is the smallest warmup that can produce every indicator.
	MinWarmupBars = smaSlowWindow + 1
)

// BuildSnapshot assembles the snapshot from closed bars.
//
// Bars may arrive out of order, duplicated, non-finite, misaligned, from
// another market or dated in the future. Every one of those is refused here —
// validation first, then de-duplication, then indicators. A gap inside the
// warmup window is counted and reported rather than smoothed over.
//
// This is the presence-only entry point kept for callers that have no real
// funding, open-interest or mark values. The runtime uses
// BuildSnapshotWithObservations so those values carry their own age and source.
func BuildSnapshot(cfg *Config, symbol string, tf time.Duration, bars []Bar, now time.Time,
	fundingPresent, oiPresent bool) (Snapshot, error) {
	funding := MissingObservation("no funding value was supplied to this snapshot")
	oi := MissingObservation("no open-interest value was supplied to this snapshot")
	if fundingPresent {
		funding = MarketObservation{Present: true, AsOfUTC: now.UTC(), Source: "caller-asserted"}
	}
	if oiPresent {
		oi = MarketObservation{Present: true, AsOfUTC: now.UTC(), Source: "caller-asserted"}
	}
	mark := MissingObservation("no mark price was supplied to this snapshot")
	return BuildSnapshotWithObservations(cfg, symbol, tf, bars, now, funding, oi, mark)
}

// BuildSnapshotWithObservations is the full entry point.
func BuildSnapshotWithObservations(cfg *Config, symbol string, tf time.Duration, bars []Bar,
	now time.Time, funding, oi, mark MarketObservation) (Snapshot, error) {
	if cfg == nil {
		return Snapshot{}, fmt.Errorf("%w: a snapshot needs the runtime policy", ErrConfigInvalid)
	}
	if tf <= 0 {
		return Snapshot{}, fmt.Errorf("mvp: timeframe duration must be positive")
	}

	s := Snapshot{
		Symbol: symbol, Timeframe: cfg.Feed.Timeframe, AsOfUTC: now.UTC(),
		Funding: funding, OpenInterest: oi, Mark: mark,
		FundingPresent:      funding.Present,
		OpenInterestPresent: oi.Present,
	}

	// 1. Validation BEFORE anything is computed from the data.
	usable := make([]Bar, 0, len(bars))
	seenReason := map[string]bool{}
	for _, b := range bars {
		if err := ValidateBar(b, symbol, tf, now); err != nil {
			s.RejectedBars++
			if msg := err.Error(); !seenReason[msg] {
				seenReason[msg] = true
				s.RejectReasons = append(s.RejectReasons, msg)
			}
			continue
		}
		usable = append(usable, b)
	}
	for _, o := range []struct {
		name string
		v    MarketObservation
	}{{"funding", funding}, {"open_interest", oi}, {"mark_price", mark}} {
		if err := o.v.Validate(o.name, now); err != nil {
			s.RejectReasons = append(s.RejectReasons, err.Error())
			switch o.name {
			case "funding":
				s.Funding = MissingObservation("supplied value failed validation")
				s.FundingPresent = false
			case "open_interest":
				s.OpenInterest = MissingObservation("supplied value failed validation")
				s.OpenInterestPresent = false
			case "mark_price":
				s.Mark = MissingObservation("supplied value failed validation")
			}
		}
	}

	clean := canonicalBars(usable)
	s.BarsUsed = len(clean)
	if len(clean) == 0 {
		blockers := []string{"no valid closed bar is available, so no decision input exists"}
		if s.RejectedBars > 0 {
			blockers = append(blockers, fmt.Sprintf("%d supplied bar(s) failed validation", s.RejectedBars))
		}
		s.Readiness = Readiness{ReadyForNewEntry: false, Blockers: blockers}
		s.SnapshotID = snapshotIdentity(s, clean)
		s.BarWindowID = barWindowIdentity(s, clean)
		return s, nil
	}

	last := clean[len(clean)-1]
	s.LastClosedOpenUTC = last.OpenTimeUTC
	s.LastClosedCloseUTC = last.CloseTimeExclusive
	s.LastClose = last.Close
	s.DataAge = now.UTC().Sub(last.CloseTimeExclusive.UTC())
	s.MissingBars = countMissingBars(clean, tf)

	closes := make([]float64, 0, len(clean))
	for _, b := range clean {
		closes = append(closes, b.Close)
	}
	if cfg.Feed.ema() {
		s.SMAFast, s.SMASlow, s.Base = ema(closes, emaFast), ema(closes, emaSlow), ema(closes, emaBase)
	} else {
		s.SMAFast = sma(closes, smaFastWindow)
		s.SMASlow = sma(closes, smaSlowWindow)
	}
	s.ATR = atr(clean, atrWindow)
	s.RSI = rsi(closes, rsiWindow)
	if last.Close > 0 {
		s.RangeBps = (last.High - last.Low) / last.Close * 10000
	}
	switch {
	case s.SMAFast > 0 && s.SMASlow > 0 && s.SMAFast > s.SMASlow:
		s.TrendSign = 1
	case s.SMAFast > 0 && s.SMASlow > 0 && s.SMAFast < s.SMASlow:
		s.TrendSign = -1
	}

	// 2. Every published indicator must itself be a finite number. Validated
	//    inputs make this unlikely, and an assertion is cheaper than a NaN
	//    reaching a model or a size calculation.
	var indicatorFault error
	for _, ind := range []struct {
		name string
		v    float64
	}{
		{"sma_fast", s.SMAFast}, {"sma_slow", s.SMASlow}, {"base_average", s.Base}, {"atr", s.ATR},
		{"rsi", s.RSI}, {"last_bar_range_bps", s.RangeBps}, {"last_close", s.LastClose},
	} {
		if err := requireFiniteIndicator(ind.name, ind.v); err != nil {
			indicatorFault = err
			s.RejectReasons = append(s.RejectReasons, err.Error())
			break
		}
	}

	s.Setup = newPullbackSetup(cfg, s, clean)
	s.Readiness = assessReadiness(cfg, s, tf, indicatorFault)
	s.SnapshotID = snapshotIdentity(s, clean)
	s.BarWindowID = barWindowIdentity(s, clean)
	return s, nil
}

// snapshotIdentity derives a deterministic opaque identity for a market state.
//
// It is a hash of the market, timeframe, the closing boundary and every bar
// used. The same inputs always produce the same identity, and two different
// market states never share one, which is what lets a model answer be bound to
// the state it was asked about. It contains nothing private.
func snapshotIdentity(s Snapshot, bars []Bar) string {
	h := sha256.New()
	fmt.Fprintf(h, "qtrs-demo-mvp-snapshot|%s|%s|%s|%d|",
		s.Symbol, s.Timeframe, s.LastClosedCloseUTC.UTC().Format(time.RFC3339Nano), len(bars))
	for _, b := range bars {
		fmt.Fprintf(h, "%d:%.8f:%.8f:%.8f:%.8f:%.8f|", b.OpenTimeUTC.UTC().UnixMilli(),
			b.Open, b.High, b.Low, b.Close, b.Volume)
	}
	fmt.Fprintf(h, "f=%t:%.10f|oi=%t:%.10f|mk=%t:%.10f",
		s.Funding.Present, s.Funding.Value, s.OpenInterest.Present, s.OpenInterest.Value,
		s.Mark.Present, s.Mark.Value)
	return "snap-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// barWindowIdentity derives a deterministic opaque identity for the
// closed-bar window alone, excluding Funding, OpenInterest and Mark.
// Those three are live observations that can change on nearly every tick
// even when no new bar has closed, so including them (as snapshotIdentity
// correctly does, for its own purpose of binding a model's answer to the
// exact state it was shown) makes the wrong key for deciding whether an
// outstanding async question is still about the same decision window
// (DEMO2-ASYNC-PENDING-001): it would treat live-observation drift alone as
// a brand new question every poll.
func barWindowIdentity(s Snapshot, bars []Bar) string {
	h := sha256.New()
	fmt.Fprintf(h, "qtrs-demo-mvp-barwindow|%s|%s|%s|%d|",
		s.Symbol, s.Timeframe, s.LastClosedCloseUTC.UTC().Format(time.RFC3339Nano), len(bars))
	for _, b := range bars {
		fmt.Fprintf(h, "%d:%.8f:%.8f:%.8f:%.8f:%.8f|", b.OpenTimeUTC.UTC().UnixMilli(),
			b.Open, b.High, b.Low, b.Close, b.Volume)
	}
	return "barw-" + hex.EncodeToString(h.Sum(nil))[:24]
}

// canonicalBars sorts by open time and keeps ONE bar per open time, so a
// duplicated or out-of-order delivery cannot change an indicator.
func canonicalBars(in []Bar) []Bar {
	if len(in) == 0 {
		return nil
	}
	sorted := make([]Bar, len(in))
	copy(sorted, in)
	sort.SliceStable(sorted, func(i, j int) bool {
		return sorted[i].OpenTimeUTC.Before(sorted[j].OpenTimeUTC)
	})
	out := make([]Bar, 0, len(sorted))
	seen := make(map[int64]bool, len(sorted))
	for _, b := range sorted {
		k := b.OpenTimeUTC.UTC().UnixMilli()
		if seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, b)
	}
	return out
}

// countMissingBars counts the gaps between consecutive bars of the warmup.
func countMissingBars(bars []Bar, tf time.Duration) int {
	missing := 0
	for i := 1; i < len(bars); i++ {
		gap := bars[i].OpenTimeUTC.Sub(bars[i-1].OpenTimeUTC)
		if gap > tf {
			missing += int(gap/tf) - 1
		}
	}
	return missing
}

func assessReadiness(cfg *Config, s Snapshot, tf time.Duration, indicatorFault error) Readiness {
	r := Readiness{ReadyForNewEntry: true}
	block := func(f string, a ...any) {
		r.ReadyForNewEntry = false
		r.Blockers = append(r.Blockers, fmt.Sprintf(f, a...))
	}
	warn := func(f string, a ...any) { r.Warnings = append(r.Warnings, fmt.Sprintf(f, a...)) }

	if indicatorFault != nil {
		block("a computed indicator is not usable: %v", indicatorFault)
	}
	if s.RejectedBars > 0 {
		block("%d supplied bar(s) failed validation and were refused; the warmup is not trustworthy",
			s.RejectedBars)
	}
	want := *cfg.Feed.WarmupBars
	if want < MinWarmupBars {
		want = MinWarmupBars
	}
	if s.BarsUsed < want {
		block("warmup is incomplete: %d valid closed bars available, %d required", s.BarsUsed, want)
	}
	if s.DataAge > *cfg.Risk.MaxDataAge {
		block("snapshot is stale: data age %s exceeds the configured maximum %s",
			s.DataAge.Round(time.Second), cfg.Risk.MaxDataAge.String())
	}
	if s.DataAge < 0 {
		block("snapshot is dated in the future relative to the clock, which is never a usable input")
	}
	if s.MissingBars > *cfg.Feed.MaxMissingBars {
		block("the warmup window has %d missing bars, above the configured maximum of %d",
			s.MissingBars, *cfg.Feed.MaxMissingBars)
	}
	if s.ATR <= 0 {
		block("the volatility measure is not available, so a stop distance cannot be sized")
	}
	// Funding and open interest affect STRATEGY readiness explicitly. Their
	// absence is never hidden, and when present their age is checked.
	if !s.FundingPresent {
		if *cfg.Feed.RequireFunding {
			block("funding data is required by policy and is absent (%s)", s.Funding.Missing)
		} else {
			warn("funding data is absent; the strategy runs without it by explicit policy")
		}
	} else if age, ok := s.Funding.Age(s.AsOfUTC); ok && age > *cfg.Risk.MaxDataAge &&
		*cfg.Feed.RequireFunding {
		block("funding data is required but is %s old, beyond max_data_age %s",
			age.Round(time.Second), cfg.Risk.MaxDataAge)
	}
	if !s.OpenInterestPresent {
		if *cfg.Feed.RequireOpenInterest {
			block("open-interest data is required by policy and is absent (%s)", s.OpenInterest.Missing)
		} else {
			warn("open-interest data is absent; the strategy runs without it by explicit policy")
		}
	} else if age, ok := s.OpenInterest.Age(s.AsOfUTC); ok && age > *cfg.Risk.MaxDataAge &&
		*cfg.Feed.RequireOpenInterest {
		block("open-interest data is required but is %s old, beyond max_data_age %s",
			age.Round(time.Second), cfg.Risk.MaxDataAge)
	}
	if !s.Mark.Present {
		warn("no mark price was supplied; the public-versus-Demo basis cannot be measured from the " +
			"snapshot and is checked at submission instead")
	}
	return r
}

func sma(values []float64, window int) float64 {
	if window <= 0 || len(values) < window {
		return 0
	}
	sum := 0.0
	for _, v := range values[len(values)-window:] {
		sum += v
	}
	return sum / float64(window)
}

func atr(bars []Bar, window int) float64 {
	if window <= 0 || len(bars) < window+1 {
		return 0
	}
	sum := 0.0
	for i := len(bars) - window; i < len(bars); i++ {
		prevClose := bars[i-1].Close
		tr := math.Max(bars[i].High-bars[i].Low,
			math.Max(math.Abs(bars[i].High-prevClose), math.Abs(bars[i].Low-prevClose)))
		sum += tr
	}
	return sum / float64(window)
}

func rsi(closes []float64, window int) float64 {
	if window <= 0 || len(closes) < window+1 {
		return 0
	}
	gains, losses := 0.0, 0.0
	for i := len(closes) - window; i < len(closes); i++ {
		d := closes[i] - closes[i-1]
		if d >= 0 {
			gains += d
		} else {
			losses -= d
		}
	}
	if losses == 0 {
		if gains == 0 {
			return 50
		}
		return 100
	}
	rs := (gains / float64(window)) / (losses / float64(window))
	return 100 - 100/(1+rs)
}
