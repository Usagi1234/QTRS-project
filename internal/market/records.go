package market

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Temporal carries the three independent time facts every market record keeps
// distinct. None of them is ever invented: a value that the venue did not
// supply stays zero and is reported as unknown.
//
//	SourceEventTime — the instant the venue's own data refers to.
//	ObservedAt      — when this process saw the venue response.
//	IngestedAt      — when the row was written locally.
//	AvailabilityAt  — the earliest as-of time at which a reader may use the row.
type Temporal struct {
	SourceEventTime time.Time
	ObservedAt      time.Time
	IngestedAt      time.Time
	AvailabilityAt  time.Time
}

// RequestBinding records what was actually requested, so that a payload which
// carries no identity of its own gets its identity from the REQUEST.
//
// Kline and mark-kline rows are bare JSON arrays with no symbol field (see
// decodeKlineRows). No symbol field is therefore read from, or invented in,
// such a payload: the pinned host, the exact query sent, the fetch time and the
// payload digest are recorded here instead.
type RequestBinding struct {
	// Host is the pinned public host the request was sent to.
	Host string
	// Path is the allowlisted request path.
	Path string
	// Query is the exact encoded query string that was sent.
	Query string
	// Symbol is the symbol named in that query.
	Symbol string
	// Interval is the kline interval named in that query, when present.
	Interval string
	// RequestedAt is when this process issued the request.
	RequestedAt time.Time
	// PayloadSHA is the SHA-256 of the response body the rows were decoded from.
	PayloadSHA string
}

// Validate rejects an incomplete binding. A row whose provenance cannot be
// stated is a refusal, not a row with blank provenance.
func (b RequestBinding) Validate() error {
	switch {
	case strings.TrimSpace(b.Host) == "":
		return fmt.Errorf("%w: host", ErrIncompleteRequestBinding)
	case strings.TrimSpace(b.Path) == "":
		return fmt.Errorf("%w: path", ErrIncompleteRequestBinding)
	case strings.TrimSpace(b.Query) == "":
		return fmt.Errorf("%w: query", ErrIncompleteRequestBinding)
	case strings.TrimSpace(b.Symbol) == "":
		return fmt.Errorf("%w: symbol", ErrIncompleteRequestBinding)
	case b.RequestedAt.IsZero():
		return fmt.Errorf("%w: requested-at", ErrIncompleteRequestBinding)
	case strings.TrimSpace(b.PayloadSHA) == "":
		return fmt.Errorf("%w: payload digest", ErrIncompleteRequestBinding)
	}
	return nil
}

var (
	// ErrIncompleteRequestBinding is returned when request provenance is missing.
	ErrIncompleteRequestBinding = errors.New("market: request binding is incomplete")
	// ErrIncompleteTemporal is returned when required time facts are missing.
	ErrIncompleteTemporal = errors.New("market: record is missing required time facts")
	// ErrInvalidOHLC is returned when the OHLC relationships do not hold.
	ErrInvalidOHLC = errors.New("market: OHLC relationships are invalid")
	// ErrMarkVolume is returned when a mark series is given real volume.
	ErrMarkVolume = errors.New("market: mark price candles have no real traded volume")
)

// Validate checks that the time facts present are coherent.
func (t Temporal) Validate() error {
	if t.ObservedAt.IsZero() || t.AvailabilityAt.IsZero() {
		return ErrIncompleteTemporal
	}
	if t.AvailabilityAt.Before(t.ObservedAt) {
		return fmt.Errorf("%w: availability precedes observation", ErrIncompleteTemporal)
	}
	return nil
}

// TradeCandle is a traded OHLCV bar. Volume fields are real traded amounts.
type TradeCandle struct {
	Series             SeriesIdentity
	OpenTime           time.Time
	CloseTimeExclusive time.Time
	Open               Dec
	High               Dec
	Low                Dec
	Close              Dec
	BaseVolume         Dec
	QuoteVolume        Dec
	TradeCount         int64
	TakerBuyBase       Dec
	TakerBuyQuote      Dec
	IsFinal            bool
	Revision           int32
	SourcePayloadSHA   string
	Temporal           Temporal
	// Request is the request this bar was decoded from. A kline payload has no
	// per-bar symbol field, so identity and provenance come from here.
	Request RequestBinding
}

// MarkCandle is a mark-price OHLC bar. It deliberately has NO volume field:
// Binance returns volume-shaped fields for mark price klines, but they are not
// traded volume. Dropping them at the type level makes fabrication impossible.
type MarkCandle struct {
	Series             SeriesIdentity
	OpenTime           time.Time
	CloseTimeExclusive time.Time
	Open               Dec
	High               Dec
	Low                Dec
	Close              Dec
	IsFinal            bool
	Revision           int32
	SourcePayloadSHA   string
	Temporal           Temporal
	// Request is the request this bar was decoded from, for the same reason as
	// on TradeCandle: mark-kline rows carry no symbol field either.
	Request RequestBinding
}

// FundingSettlement separates an actually settled funding event from an
// estimated / predicted rate. No fixed 8h schedule is assumed anywhere.
type FundingSettlement string

const (
	FundingSettled   FundingSettlement = "settled"
	FundingEstimated FundingSettlement = "estimated"
)

// FundingEvent is one funding occurrence as reported by the venue.
type FundingEvent struct {
	Symbol       string
	MarketType   MarketType
	ContractType ContractType
	Environment  Environment
	SourceKind   SourceKind
	// FundingTime is the venue's own funding instant; the interval between
	// consecutive events is observed, never assumed.
	FundingTime time.Time
	FundingRate Dec
	MarkPrice   *Dec
	Settlement  FundingSettlement
	// IntervalSincePreviousSeconds is observed from consecutive events and is
	// nil for the first event in a window.
	IntervalSincePreviousSeconds *int64
	Revision                     int32
	SourcePayloadSHA             string
	Temporal                     Temporal
}

// OIUnit records what an open-interest number counts. Mixing units silently is
// the classic open-interest defect, so the unit is mandatory.
type OIUnit string

const (
	OIUnitBaseContracts OIUnit = "base_contracts"
	OIUnitQuoteUSDT     OIUnit = "quote_usdt"
)

// OpenInterestObservation is a point-in-time open-interest reading from the
// venue. Observations are stored separately from any locally computed
// aggregate so that the two can never be confused.
type OpenInterestObservation struct {
	Symbol       string
	MarketType   MarketType
	ContractType ContractType
	Environment  Environment
	SourceKind   SourceKind
	// Period is the venue's statistics period (for example 5m).
	Period            string
	ObservedEventAt   time.Time
	OpenInterestBase  *Dec
	OpenInterestQuote *Dec
	Unit              OIUnit
	Revision          int32
	SourcePayloadSHA  string
	Temporal          Temporal
}

// OpenInterestAggregate is a locally derived open-interest statistic over a
// finalized UTC window. It is never a sum of OHLCV volume and never mixes units.
type OpenInterestAggregate struct {
	Symbol               string
	MarketType           MarketType
	ContractType         ContractType
	Timeframe            string
	WindowOpen           time.Time
	WindowCloseExclusive time.Time
	Unit                 OIUnit
	ObservationCount     int
	First                Dec
	Last                 Dec
	Min                  Dec
	Max                  Dec
	Provenance           Provenance
	Temporal             Temporal
}

// Validate checks a trade candle for internal consistency.
func (c TradeCandle) Validate() error {
	if err := c.Series.Validate(); err != nil {
		return err
	}
	if c.Series.SeriesKind != SeriesKindTrade {
		return fmt.Errorf("market: trade candle carries series kind %q", string(c.Series.SeriesKind))
	}
	tf, err := ParseTimeframe(c.Series.Timeframe)
	if err != nil {
		return err
	}
	if err := requireAlignedWindow(c.OpenTime, c.CloseTimeExclusive, tf); err != nil {
		return err
	}
	if err := validateOHLC(c.Open, c.High, c.Low, c.Close); err != nil {
		return err
	}
	if c.BaseVolume.Sign() < 0 || c.QuoteVolume.Sign() < 0 || c.TradeCount < 0 {
		return fmt.Errorf("%w: negative volume or trade count", ErrInvalidOHLC)
	}
	// Reject anything the NUMERIC(38,12) columns would round or overflow,
	// rather than letting PostgreSQL silently adjust it.
	for field, v := range map[string]Dec{
		"open": c.Open, "high": c.High, "low": c.Low, "close": c.Close,
		"base_volume": c.BaseVolume, "quote_volume": c.QuoteVolume,
		"taker_buy_base": c.TakerBuyBase, "taker_buy_quote": c.TakerBuyQuote,
	} {
		if err := RequirePriceQty(field, v); err != nil {
			return err
		}
	}
	return c.Temporal.Validate()
}

// Validate checks a mark candle for internal consistency.
func (c MarkCandle) Validate() error {
	if err := c.Series.Validate(); err != nil {
		return err
	}
	if c.Series.SeriesKind != SeriesKindMark {
		return fmt.Errorf("market: mark candle carries series kind %q", string(c.Series.SeriesKind))
	}
	tf, err := ParseTimeframe(c.Series.Timeframe)
	if err != nil {
		return err
	}
	if err := requireAlignedWindow(c.OpenTime, c.CloseTimeExclusive, tf); err != nil {
		return err
	}
	if err := validateOHLC(c.Open, c.High, c.Low, c.Close); err != nil {
		return err
	}
	for field, v := range map[string]Dec{
		"open": c.Open, "high": c.High, "low": c.Low, "close": c.Close,
	} {
		if err := RequirePriceQty(field, v); err != nil {
			return err
		}
	}
	return c.Temporal.Validate()
}

// Validate checks one open-interest observation.
func (o OpenInterestObservation) Validate() error {
	if err := RequireSymbolInScope(o.Symbol); err != nil {
		return err
	}
	if o.Unit != OIUnitBaseContracts && o.Unit != OIUnitQuoteUSDT {
		return fmt.Errorf("market: open interest observation needs an explicit unit")
	}
	if o.OpenInterestBase == nil && o.OpenInterestQuote == nil {
		return fmt.Errorf("market: open interest observation has no value")
	}
	if o.ObservedEventAt.IsZero() {
		return ErrIncompleteTemporal
	}
	if o.OpenInterestBase != nil {
		if o.OpenInterestBase.Sign() < 0 {
			return fmt.Errorf("%w: negative open interest", ErrNegative)
		}
		if err := RequirePriceQty("open_interest_base", *o.OpenInterestBase); err != nil {
			return err
		}
	}
	if o.OpenInterestQuote != nil {
		if o.OpenInterestQuote.Sign() < 0 {
			return fmt.Errorf("%w: negative open interest", ErrNegative)
		}
		if err := RequirePriceQty("open_interest_quote", *o.OpenInterestQuote); err != nil {
			return err
		}
	}
	return o.Temporal.Validate()
}

// Validate checks one locally derived open-interest aggregate.
func (a OpenInterestAggregate) Validate() error {
	if err := RequireSymbolInScope(a.Symbol); err != nil {
		return err
	}
	if a.Unit != OIUnitBaseContracts && a.Unit != OIUnitQuoteUSDT {
		return fmt.Errorf("market: open interest aggregate needs an explicit unit")
	}
	tf, err := ParseTimeframe(a.Timeframe)
	if err != nil {
		return err
	}
	if err := requireAlignedWindow(a.WindowOpen, a.WindowCloseExclusive, tf); err != nil {
		return err
	}
	if a.ObservationCount <= 0 {
		return fmt.Errorf("market: open interest aggregate has no observations")
	}
	// A locally computed statistic is derived by definition; claiming the venue
	// served it natively would be a provenance lie.
	if a.Provenance != ProvenanceDerived {
		return fmt.Errorf("%w: open interest aggregate must be derived", ErrUnknownProvenance)
	}
	for field, v := range map[string]Dec{
		"first": a.First, "last": a.Last, "min": a.Min, "max": a.Max,
	} {
		if v.Sign() < 0 {
			return fmt.Errorf("%w: negative open interest", ErrNegative)
		}
		if err := RequirePriceQty(field, v); err != nil {
			return err
		}
	}
	if CmpDec(a.Max, a.Min) < 0 {
		return fmt.Errorf("market: open interest aggregate max is below min")
	}
	return a.Temporal.Validate()
}

// Validate checks one funding event.
func (f FundingEvent) Validate() error {
	if err := RequireSymbolInScope(f.Symbol); err != nil {
		return err
	}
	if f.Settlement != FundingSettled && f.Settlement != FundingEstimated {
		return fmt.Errorf("market: funding event needs settled/estimated classification")
	}
	if f.FundingTime.IsZero() {
		return ErrIncompleteTemporal
	}
	// The funding rate is signed: a negative rate is normal and must not be
	// rejected, only checked against NUMERIC(38,18).
	if err := RequireFundingRate("funding_rate", f.FundingRate); err != nil {
		return err
	}
	if f.MarkPrice != nil {
		if err := RequirePriceQty("mark_price", *f.MarkPrice); err != nil {
			return err
		}
	}
	if f.IntervalSincePreviousSeconds != nil && *f.IntervalSincePreviousSeconds <= 0 {
		return fmt.Errorf("market: observed funding interval must be positive")
	}
	return f.Temporal.Validate()
}

func requireAlignedWindow(open, closeExclusive time.Time, tf Timeframe) error {
	if !IsAlignedUTC(open, tf) {
		return fmt.Errorf("%w: open=%s tf=%s", ErrNotAligned, open.UTC().Format(time.RFC3339Nano), tf.Code)
	}
	want, err := CloseExclusive(open, tf)
	if err != nil {
		return err
	}
	if !closeExclusive.UTC().Equal(want) {
		return fmt.Errorf("%w: close=%s want=%s", ErrCloseMismatch,
			closeExclusive.UTC().Format(time.RFC3339Nano), want.Format(time.RFC3339Nano))
	}
	return nil
}

func validateOHLC(open, high, low, close Dec) error {
	if CmpDec(high, low) < 0 {
		return fmt.Errorf("%w: high < low", ErrInvalidOHLC)
	}
	for name, v := range map[string]Dec{"open": open, "close": close} {
		if CmpDec(v, high) > 0 {
			return fmt.Errorf("%w: %s > high", ErrInvalidOHLC, name)
		}
		if CmpDec(v, low) < 0 {
			return fmt.Errorf("%w: %s < low", ErrInvalidOHLC, name)
		}
	}
	if open.Sign() <= 0 || close.Sign() <= 0 || high.Sign() <= 0 || low.Sign() <= 0 {
		return fmt.Errorf("%w: non-positive price", ErrInvalidOHLC)
	}
	return nil
}
