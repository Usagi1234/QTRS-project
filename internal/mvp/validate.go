package mvp

import (
	"errors"
	"fmt"
	"math"
	"qtrs/internal/market"
	"strings"
	"time"
)

// Input validation at every boundary (DMVP-07).
//
// The r1 implementation parsed floats successfully and trusted `x=true`, which
// is not the same as validating data. A foreign symbol with NaN prices, a
// one-second candle labelled 15m, a crossed book and a future-dated quote all
// passed. Parsing is not validation: a number that parses can still be
// unusable, and a bar that claims to be final can still be the wrong length,
// the wrong market or dated in the future.
//
// Everything here refuses rather than repairs. A rejected input is counted and
// reported; it is never smoothed, back-filled or rounded into acceptability.

// ErrInvalidMarketData marks data that must not reach a snapshot, a decision
// or a submission.
var ErrInvalidMarketData = errors.New("mvp: market data failed validation")

// ErrInvalidQuote marks an execution quote that must not produce a submission.
var ErrInvalidQuote = errors.New("mvp: execution quote failed validation")

// maxPlausiblePrice and maxPlausibleQty bound the values this MVP will accept
// at all. They are not trading limits — the Owner's numeric policy does that.
// They exist so a corrupt or hostile payload cannot inject an absurd magnitude
// that silently passes every proportional check.
const (
	maxPlausiblePrice = 1e9
	maxPlausibleQty   = 1e6
)

// requirePositiveFinite rejects NaN, ±Inf, zero, negatives and implausible
// magnitudes in one place.
func requirePositiveFinite(f float64, name string, max float64) error {
	if err := requireFinite(f, name); err != nil {
		return err
	}
	if f <= 0 {
		return fmt.Errorf("%w: %s must be greater than zero, got %v", ErrInvalidMarketData, name, f)
	}
	if f > max {
		return fmt.Errorf("%w: %s=%v exceeds the plausible maximum %v", ErrInvalidMarketData, name, f, max)
	}
	return nil
}

// ValidateBar is the single gate a closed candle must pass before it can enter
// the window, an indicator or a decision.
//
// It checks, in order: the market it belongs to, that every price is finite
// positive and plausible, that the OHLC relationships hold, that the bar is
// aligned to the timeframe, that its length is EXACTLY the timeframe, and that
// it is actually closed relative to the clock.
func ValidateBar(b Bar, symbol string, tf time.Duration, now time.Time) error {
	if tf <= 0 {
		return fmt.Errorf("%w: timeframe must be positive", ErrInvalidMarketData)
	}
	if b.Symbol == "" {
		return fmt.Errorf("%w: the bar carries no symbol, so it cannot be bound to a market",
			ErrInvalidMarketData)
	}
	if !strings.EqualFold(b.Symbol, symbol) {
		return fmt.Errorf("%w: the bar is for %q, not the configured %q", ErrInvalidMarketData,
			b.Symbol, symbol)
	}
	for _, p := range []struct {
		name string
		v    float64
	}{{"open", b.Open}, {"high", b.High}, {"low", b.Low}, {"close", b.Close}} {
		if err := requirePositiveFinite(p.v, p.name, maxPlausiblePrice); err != nil {
			return err
		}
	}
	if err := requireFinite(b.Volume, "volume"); err != nil {
		return err
	}
	if b.Volume < 0 {
		return fmt.Errorf("%w: volume cannot be negative, got %v", ErrInvalidMarketData, b.Volume)
	}
	if b.High < b.Low {
		return fmt.Errorf("%w: high %v is below low %v", ErrInvalidMarketData, b.High, b.Low)
	}
	if b.High < b.Open || b.High < b.Close {
		return fmt.Errorf("%w: high %v does not bound open %v and close %v",
			ErrInvalidMarketData, b.High, b.Open, b.Close)
	}
	if b.Low > b.Open || b.Low > b.Close {
		return fmt.Errorf("%w: low %v does not bound open %v and close %v",
			ErrInvalidMarketData, b.Low, b.Open, b.Close)
	}
	if b.OpenTimeUTC.IsZero() || b.CloseTimeExclusive.IsZero() {
		return fmt.Errorf("%w: the bar carries no usable time range", ErrInvalidMarketData)
	}
	open := b.OpenTimeUTC.UTC()
	if open.Truncate(tf) != open {
		return fmt.Errorf("%w: open time %s is not aligned to the %s grid",
			ErrInvalidMarketData, open.Format(time.RFC3339Nano), tf)
	}
	if got := b.CloseTimeExclusive.UTC().Sub(open); got != tf {
		return fmt.Errorf("%w: the bar spans %s, not the configured %s; a bar of another length is "+
			"never a bar of this timeframe", ErrInvalidMarketData, got, tf)
	}
	if b.CloseTimeExclusive.UTC().After(now.UTC()) {
		return fmt.Errorf("%w: the bar closes at %s, which is in the future relative to the clock %s",
			ErrInvalidMarketData, b.CloseTimeExclusive.UTC().Format(time.RFC3339),
			now.UTC().Format(time.RFC3339))
	}
	return nil
}

// FilterSet is the exchange's own conformity rules for one symbol, in EXACT
// decimals. Every field is mandatory: a missing filter means the submission
// cannot be proven conformant, so it is refused rather than guessed.
type FilterSet struct {
	Symbol      string `json:"symbol"`
	TickSize    Dec    `json:"tick_size"`
	StepSize    Dec    `json:"step_size"`
	MinQty      Dec    `json:"min_qty"`
	MaxQty      Dec    `json:"max_qty"`
	MinNotional Dec    `json:"min_notional"`
	// MarketMaxQty bounds a market order specifically. Zero means the venue
	// did not publish one, which is reported rather than assumed unlimited.
	MarketMaxQty Dec `json:"market_max_qty"`
	// AsOfUTC is when these filters were read. Filters are re-read at
	// submission; a stale set is refused.
	AsOfUTC time.Time `json:"as_of_utc"`
	// ContractType is the venue's own contract type for this symbol. It is
	// compared with the ACTIVE contract type: a symbol that answers under a
	// different contract is a different instrument, and sizing it as if it
	// were the active one is exactly the mistake this field prevents.
	ContractType string `json:"contract_type,omitempty"`
	// Host, FetchedAtUTC and PayloadSHA256 are the PROVENANCE of the read
	// these filters came from, so a submission can be audited against the
	// exact bytes the venue sent. They are evidence, never inputs: no
	// decision is made from them.
	Host          string    `json:"host,omitempty"`
	FetchedAtUTC  time.Time `json:"fetched_at_utc,omitempty"`
	PayloadSHA256 string    `json:"payload_sha256,omitempty"`
}

// Validate refuses an incomplete or nonsensical filter set.
func (f FilterSet) Validate(symbol string, now time.Time, maxAge time.Duration) error {
	if !strings.EqualFold(f.Symbol, symbol) {
		return fmt.Errorf("%w: filters are for %q, not the configured %q", ErrInvalidQuote,
			f.Symbol, symbol)
	}
	for _, m := range []struct {
		name string
		v    Dec
	}{
		{"tick_size", f.TickSize},
		{"step_size", f.StepSize},
		{"min_qty", f.MinQty},
		{"max_qty", f.MaxQty}, {"market_max_qty", f.MarketMaxQty}, {"min_notional", f.MinNotional},
	} {
		if m.v.Sign() <= 0 {
			return fmt.Errorf("%w: mandatory filter %s is missing or not positive; conformity cannot "+
				"be proven, so nothing is sent", ErrInvalidQuote, m.name)
		}
	}
	if f.MinNotional.Sign() < 0 {
		return fmt.Errorf("%w: min_notional cannot be negative", ErrInvalidQuote)
	}
	if f.MinQty.Cmp(f.MaxQty) > 0 {
		return fmt.Errorf("%w: min_qty %s exceeds max_qty %s", ErrInvalidQuote,
			f.MinQty, f.MaxQty)
	}
	if !f.MinQty.IsMultipleOf(f.StepSize) {
		return fmt.Errorf("%w: min_qty %s is not a multiple of step_size %s", ErrInvalidQuote,
			f.MinQty, f.StepSize)
	}
	if f.AsOfUTC.IsZero() {
		return fmt.Errorf("%w: the filter set carries no read time, so its freshness is unknown",
			ErrInvalidQuote)
	}
	if f.AsOfUTC.UTC().After(now.UTC()) {
		return fmt.Errorf("%w: the filter set is dated in the future", ErrInvalidQuote)
	}
	if maxAge > 0 && now.UTC().Sub(f.AsOfUTC.UTC()) > maxAge {
		return fmt.Errorf("%w: the filter set is older than %s; it must be re-read at submission",
			ErrInvalidQuote, maxAge)
	}
	if ct := strings.TrimSpace(f.ContractType); !strings.EqualFold(ct, string(market.ActiveContractType())) {
		return fmt.Errorf("%w: the venue reports %s as %s, but the active contract type is %s; a different "+
			"contract is a different instrument and is never sized as this one", ErrInvalidQuote,
			f.Symbol, ct, market.ActiveContractType())
	}
	return nil
}

// MarketObservation carries the auxiliary values a decision needs, each with
// its own age and an explicit present/absent state. The r1 snapshot carried
// only presence booleans, which cannot distinguish "funding is 0.0001" from
// "funding was never read".
type MarketObservation struct {
	Present bool      `json:"present"`
	Value   float64   `json:"value,omitempty"`
	AsOfUTC time.Time `json:"as_of_utc,omitempty"`
	// Source names the plane the value came from, because public production
	// data and Demo data are different markets and must never be conflated.
	Source string `json:"source,omitempty"`
	// Missing states WHY it is absent, when it is.
	Missing string `json:"missing_reason,omitempty"`
}

// Age reports how old the observation is, and whether that is known.
func (m MarketObservation) Age(now time.Time) (time.Duration, bool) {
	if !m.Present || m.AsOfUTC.IsZero() {
		return 0, false
	}
	return now.UTC().Sub(m.AsOfUTC.UTC()), true
}

// Validate refuses a present-but-unusable observation.
func (m MarketObservation) Validate(name string, now time.Time) error {
	if !m.Present {
		return nil
	}
	if err := requireFinite(m.Value, name); err != nil {
		return err
	}
	if m.AsOfUTC.IsZero() {
		return fmt.Errorf("%w: %s is present but carries no timestamp", ErrInvalidMarketData, name)
	}
	if m.AsOfUTC.UTC().After(now.UTC()) {
		return fmt.Errorf("%w: %s is dated in the future", ErrInvalidMarketData, name)
	}
	if strings.TrimSpace(m.Source) == "" {
		return fmt.Errorf("%w: %s is present but names no source plane", ErrInvalidMarketData, name)
	}
	return nil
}

// MissingObservation builds an explicit absent observation with a reason.
func MissingObservation(reason string) MarketObservation {
	return MarketObservation{Present: false, Missing: reason}
}

// requireFiniteIndicator guards a computed indicator before it is published in
// a snapshot or sent to a model.
func requireFiniteIndicator(name string, v float64) error {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return fmt.Errorf("%w: computed indicator %s is not a finite number", ErrInvalidMarketData, name)
	}
	return nil
}
