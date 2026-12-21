package mvp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qtrs/internal/market"
)

// The PUBLIC PRODUCTION market-data adapter (DMVP-01).
//
// r1 shipped the RESTBars INTERFACE and no implementation of it: nothing in the
// build could actually fetch a closed bar, and the only source of bars was the
// synthetic generator. An interface with no implementation is a plan, not a
// feed.
//
// This adapter is built on internal/market's public client, which is already
// bounded, host-pinned, redirect-refusing and credential-free, and which the
// Phase-3 work covers with its own loopback tests. Nothing here sends a
// credential: public market data needs none, and the EXECUTION plane is a
// separate adapter with separate gating.
//
// Two planes are never mixed. The bars and the mark price come from PUBLIC
// PRODUCTION; the execution quotes come from the DEMO plane. Their difference
// is measured as a basis at submission and refused when it is too wide — it is
// never averaged away.

// PublicMarketSource is the narrow part of the public client this adapter uses.
// It is an interface so the conversion and validation logic can be driven by a
// fixture with no network at all.
type PublicMarketSource interface {
	TradeKlines(ctx context.Context, tf market.Timeframe, startMs, endMs int64, limit int) (
		[]market.TradeCandle, error)
	MarkPriceKlines(ctx context.Context, tf market.Timeframe, startMs, endMs int64, limit int) (
		[]market.MarkCandle, error)
	FundingRates(ctx context.Context, startMs, endMs int64, limit int) ([]market.FundingEvent, error)
	OpenInterestHist(ctx context.Context, period string, startMs, endMs int64, limit int) (
		[]market.OpenInterestObservation, error)
}

// PublicBars implements RESTBars over the public production plane.
type PublicBars struct {
	omitResearchFunding bool
	src                 PublicMarketSource
	symbol              string
	tf                  market.Timeframe
	tfDur               time.Duration
	now                 func() time.Time

	// MaxBarsPerCall bounds one request, so a wide window cannot turn into an
	// unbounded fetch.
	MaxBarsPerCall int
	// OpenInterestPeriod is the venue statistics period for open interest.
	OpenInterestPeriod string
	// Rejected counts bars the venue returned that failed validation.
	Rejected int
	// Notes records why something was refused.
	Notes []string
}

// NewPublicBars builds the adapter for one symbol and timeframe.
func NewPublicBars(src PublicMarketSource, symbol, timeframe string, now func() time.Time) (*PublicBars, error) {
	if src == nil {
		return nil, fmt.Errorf("%w: a public market source is required", ErrNoRESTSource)
	}
	if !strings.EqualFold(symbol, market.ActiveSymbol()) {
		return nil, fmt.Errorf("%w: this build is pinned to %s, not %s", ErrInvalidMarketData,
			market.ActiveSymbol(), orUnknown(symbol))
	}
	tf, err := market.ParseTimeframe(timeframe)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrConfigInvalid, err)
	}
	dur, err := TimeframeDuration(timeframe)
	if err != nil {
		return nil, err
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &PublicBars{
		src: src, symbol: strings.ToUpper(symbol), tf: tf, tfDur: dur, now: now,
		MaxBarsPerCall: 500, OpenInterestPeriod: "5m",
	}, nil
}

// ClosedBars fetches CLOSED bars for [from, to).
//
// Every bar the venue returns passes the same validation a stream bar does, and
// an unfinished bar is dropped rather than trusted: the venue's last kline is
// the forming one, and using it is how a decision is made on half a candle.
func (p *PublicBars) ClosedBars(ctx context.Context, from, to time.Time) ([]Bar, error) {
	if to.Before(from) {
		return nil, fmt.Errorf("%w: the window ends before it starts", ErrInvalidMarketData)
	}
	limit := int(to.Sub(from)/p.tfDur) + 2
	if limit > p.MaxBarsPerCall {
		limit = p.MaxBarsPerCall
	}
	if limit < 1 {
		limit = 1
	}
	candles, err := p.src.TradeKlines(ctx, p.tf, from.UTC().UnixMilli(), to.UTC().UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("mvp: the public kline read failed: %w", err)
	}
	now := p.now().UTC()
	out := make([]Bar, 0, len(candles))
	for _, c := range candles {
		if c.Series.ContractType != market.ActiveContractType() {
			return nil, ErrInvalidMarketData
		}
		if !c.IsFinal {
			// The forming candle is not a decision input.
			continue
		}
		b, berr := barFromTradeCandle(c)
		if berr != nil {
			p.Rejected++
			p.note(berr.Error())
			continue
		}
		if verr := ValidateBar(b, p.symbol, p.tfDur, now); verr != nil {
			p.Rejected++
			p.note(verr.Error())
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

func (p *PublicBars) note(msg string) {
	for _, have := range p.Notes {
		if have == msg {
			return
		}
	}
	if len(p.Notes) < 32 {
		p.Notes = append(p.Notes, msg)
	}
}

// barFromTradeCandle converts a validated public candle, carrying its symbol
// and source so a bar can never be used for the wrong market or plane.
func barFromTradeCandle(c market.TradeCandle) (Bar, error) {
	num := func(d market.Dec, name string) (float64, error) {
		v, err := ParseDec(d.String())
		if err != nil {
			return 0, fmt.Errorf("%w: public candle %s is not an exact decimal: %v", ErrInvalidMarketData,
				name, err)
		}
		return v.Float(), nil
	}
	o, err := num(c.Open, "open")
	if err != nil {
		return Bar{}, err
	}
	h, err := num(c.High, "high")
	if err != nil {
		return Bar{}, err
	}
	l, err := num(c.Low, "low")
	if err != nil {
		return Bar{}, err
	}
	cl, err := num(c.Close, "close")
	if err != nil {
		return Bar{}, err
	}
	v, err := num(c.BaseVolume, "volume")
	if err != nil {
		return Bar{}, err
	}
	return Bar{
		Symbol: strings.ToUpper(c.Series.Symbol), Source: "public-production-rest",
		OpenTimeUTC: c.OpenTime.UTC(), CloseTimeExclusive: c.CloseTimeExclusive.UTC(),
		Open: o, High: h, Low: l, Close: cl, Volume: v,
	}, nil
}

// Observations reads the REAL mark price, funding rate and open interest, each
// with its own timestamp and source.
//
// r1 passed two booleans into the snapshot and had no way to obtain either
// value. A boolean cannot say whether funding is about to cost more than the
// expected edge.
func (p *PublicBars) Observations(ctx context.Context) (mark, funding, oi MarketObservation) {
	now := p.now().UTC()
	mark = p.markPrice(ctx, now)
	if p.omitResearchFunding {
		funding = MissingObservation("optional research history omitted during controlled mechanical execution")
	} else {
		funding = p.fundingRate(ctx, now)
	}
	oi = p.openInterest(ctx, now)
	return mark, funding, oi
}

// Public observations inform the Brief only. A research source cannot
// supply execution evidence even when it reports the same symbol.
func (*PublicBars) FundingScheduleRead(context.Context, time.Time, time.Duration) FundingSchedule {
	return FundingSchedule{}
}

func (p *PublicBars) markPrice(ctx context.Context, now time.Time) MarketObservation {
	from := now.Add(-4 * p.tfDur)
	candles, err := p.src.MarkPriceKlines(ctx, p.tf, from.UnixMilli(), now.UnixMilli(), 8)
	if err != nil {
		return MissingObservation(fmt.Sprintf("the mark-price read failed: %v", err))
	}
	var last *market.MarkCandle
	for i := range candles {
		if candles[i].Series.Symbol != p.symbol || candles[i].Series.ContractType != market.ActiveContractType() {
			return MissingObservation("foreign mark")
		}
		if candles[i].IsFinal {
			last = &candles[i]
		}
	}
	if last == nil {
		return MissingObservation("the venue returned no finalized mark-price candle")
	}
	v, perr := ParseDec(last.Close.String())
	if perr != nil {
		return MissingObservation(fmt.Sprintf("the mark price is not an exact decimal: %v", perr))
	}
	return MarketObservation{
		Present: true, Value: v.Float(), AsOfUTC: last.CloseTimeExclusive.UTC(),
		Source: "public-production-mark-price",
	}
}

func (p *PublicBars) fundingRate(ctx context.Context, now time.Time) MarketObservation {
	from := now.Add(-24 * time.Hour)
	events, err := p.src.FundingRates(ctx, from.UnixMilli(), now.UnixMilli(), 24)
	if err != nil {
		return MissingObservation(fmt.Sprintf("the funding-rate read failed: %v", err))
	}
	if len(events) == 0 {
		return MissingObservation("the venue returned no funding event in the last 24 hours")
	}
	for i, event := range events {
		if len(events) > 24 || event.FundingTime.Before(from) || event.FundingTime.After(now) || i > 0 && !event.FundingTime.After(events[i-1].FundingTime) {
			return MissingObservation("invalid public funding window")
		}
		if event.Symbol != p.symbol || event.ContractType != market.ActiveContractType() {
			return MissingObservation("foreign funding")
		}
	}
	last := events[len(events)-1]
	v, perr := ParseDec(last.FundingRate.String())
	if perr != nil {
		return MissingObservation(fmt.Sprintf("the funding rate is not an exact decimal: %v", perr))
	}
	return MarketObservation{
		Present: true, Value: v.Float(), AsOfUTC: last.FundingTime.UTC(),
		Source: "public-production-funding",
	}
}

func (p *PublicBars) openInterest(ctx context.Context, now time.Time) MarketObservation {
	from := now.Add(-2 * time.Hour)
	obs, err := p.src.OpenInterestHist(ctx, p.OpenInterestPeriod, from.UnixMilli(), now.UnixMilli(), 24)
	if err != nil {
		return MissingObservation(fmt.Sprintf("the open-interest read failed: %v", err))
	}
	for _, row := range obs {
		if row.Symbol != p.symbol || row.ContractType != market.ActiveContractType() {
			return MissingObservation("foreign open interest")
		}
	}
	for i := len(obs) - 1; i >= 0; i-- {
		o := obs[i]
		if o.OpenInterestBase == nil {
			continue
		}
		v, perr := ParseDec(o.OpenInterestBase.String())
		if perr != nil {
			continue
		}
		return MarketObservation{
			Present: true, Value: v.Float(), AsOfUTC: o.ObservedEventAt.UTC(),
			Source: "public-production-open-interest-" + orUnknown(o.Period),
		}
	}
	return MissingObservation("the venue returned no usable open-interest observation")
}

var _ RESTBars = (*PublicBars)(nil)
var _ PublicMarketSource = (*market.PublicClient)(nil)
