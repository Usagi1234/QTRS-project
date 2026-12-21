package mvp

import (
	"context"
	"fmt"
	"strings"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// THE SUBMISSION QUOTE SOURCE (DMVP-01, DMVP-07).
//
// Every submission is sized and bounded against the EXECUTION venue's own book
// and the EXECUTION venue's own filters, both re-read at submission. The public
// production mark price is carried alongside for the basis check — it is
// compared, never substituted: a decision taken on one plane's prices and
// executed on another's is only safe while the two happen to agree.

// QuoteSource produces the live submission quote.
type QuoteSource interface {
	Quote(ctx context.Context, decisionPrice float64) (Quote, error)
}

// DemoQuoteReader is the read side a Demo quote needs.
type DemoQuoteReader interface {
	BookTicker(ctx context.Context, symbol string) (demo.BookTicker, error)
	ExchangeFilters(ctx context.Context, symbol string) (demo.SymbolFilters, error)
}

// DemoQuotes builds a submission quote from the Demo plane.
type DemoQuotes struct {
	reader DemoQuoteReader
	symbol string
	now    func() time.Time

	// MarkPrice supplies the PUBLIC production mark price for the basis check.
	// When it returns an absent observation the quote is refused: the basis is
	// a safety check, and skipping it because the input is missing would turn a
	// bound into a formality.
	MarkPrice func(ctx context.Context) MarketObservation

	// FilterCache holds the last filter read with its timestamp. Filters are
	// re-read on every quote; the cache exists only to report the previous
	// value when a read fails, never to substitute for one.
	lastFilters FilterSet
}

// NewDemoQuotes builds the quote source.
func NewDemoQuotes(reader DemoQuoteReader, symbol string, now func() time.Time) (*DemoQuotes, error) {
	if reader == nil {
		return nil, fmt.Errorf("%w: a Demo quote needs a read client", ErrInvalidQuote)
	}
	if symbol != market.ActiveSymbol() {
		return nil, fmt.Errorf("%w: a Demo quote needs a symbol", ErrInvalidQuote)
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	return &DemoQuotes{reader: reader, symbol: strings.ToUpper(symbol), now: now}, nil
}

// LastFilters returns the most recent filter set that was read.
func (d *DemoQuotes) LastFilters() FilterSet { return d.lastFilters }

// Quote reads the Demo book and the Demo filters, and attaches the public mark.
func (d *DemoQuotes) Quote(ctx context.Context, decisionPrice float64) (Quote, error) {
	at := d.now().UTC()
	book, err := d.reader.BookTicker(ctx, d.symbol)
	if err != nil {
		return Quote{}, fmt.Errorf("%w: the Demo book could not be read: %v", ErrInvalidQuote, err)
	}
	if book.Symbol != d.symbol {
		return Quote{}, ErrInvalidQuote
	}
	bid, err := ParseDec(strings.TrimSpace(book.BidPrice))
	if err != nil {
		return Quote{}, fmt.Errorf("%w: the Demo bid %q is not an exact decimal", ErrInvalidQuote,
			book.BidPrice)
	}
	ask, err := ParseDec(strings.TrimSpace(book.AskPrice))
	if err != nil {
		return Quote{}, fmt.Errorf("%w: the Demo ask %q is not an exact decimal", ErrInvalidQuote,
			book.AskPrice)
	}

	// Filters are re-read HERE, for this submission.
	raw, err := d.reader.ExchangeFilters(ctx, d.symbol)
	if err != nil {
		return Quote{}, fmt.Errorf("%w: the Demo exchange filters could not be read: %v", ErrInvalidQuote,
			err)
	}
	filters, err := filterSetFrom(raw, at)
	if err != nil {
		return Quote{}, err
	}
	if err = filters.Validate(d.symbol, at, 0); err != nil {
		return Quote{}, err
	}
	d.lastFilters = filters

	q := Quote{
		Symbol: d.symbol, Source: "demo-plane-book-ticker",
		DemoBid: bid.Float(), DemoAsk: ask.Float(), DecisionPrice: decisionPrice,
		AsOfUTC: at, Filters: filters,
	}
	if book.Time > 0 {
		// The VENUE'S own timestamp, not ours: a local clock cannot make a
		// stale quote fresh.
		q.AsOfUTC = time.UnixMilli(book.Time).UTC()
	}
	if d.MarkPrice == nil {
		return Quote{}, fmt.Errorf("%w: no public mark price source is wired, so the public-versus-Demo "+
			"basis cannot be checked", ErrInvalidQuote)
	}
	mark := d.MarkPrice(ctx)
	if !mark.Present {
		return Quote{}, fmt.Errorf("%w: the public mark price is unavailable (%s), so the basis check "+
			"cannot be made and nothing is sent", ErrInvalidQuote, mark.Missing)
	}
	q.PublicMark = mark.Value
	if decisionPrice <= 0 {
		// With no decision price the slippage check has no reference, so the
		// current mid is used and the check becomes a no-op; that is stated
		// rather than hidden.
		q.DecisionPrice = q.Mid()
	}
	return q, nil
}

// filterSetFrom converts the venue's filter strings to EXACT decimals.
//
// Every mandatory filter must be present and parse exactly. A missing filter is
// refused rather than treated as "no restriction": r1 skipped the step and
// tick rounding entirely when a filter was zero, which is how a non-conformant
// order gets built.
func filterSetFrom(raw demo.SymbolFilters, at time.Time) (FilterSet, error) {
	parse := func(name, v string) (Dec, error) {
		d, err := ParseDec(strings.TrimSpace(v))
		if err != nil {
			return DecZero, fmt.Errorf("%w: the venue filter %s (%q) is not an exact decimal",
				ErrInvalidQuote, name, v)
		}
		return d, nil
	}
	out := FilterSet{Symbol: strings.ToUpper(raw.Symbol), AsOfUTC: at,
		ContractType: strings.ToUpper(strings.TrimSpace(raw.ContractType)),
		Host:         raw.Host, FetchedAtUTC: raw.FetchedAtUTC, PayloadSHA256: raw.PayloadSHA256}
	var err error
	if out.TickSize, err = parse("tickSize", raw.TickSize); err != nil {
		return FilterSet{}, err
	}
	if out.StepSize, err = parse("stepSize", raw.StepSize); err != nil {
		return FilterSet{}, err
	}
	if out.MinQty, err = parse("minQty", raw.MinQty); err != nil {
		return FilterSet{}, err
	}
	if out.MaxQty, err = parse("maxQty", raw.MaxQty); err != nil {
		return FilterSet{}, err
	}
	if out.MinNotional, err = parse("minNotional", raw.MinNotional); err != nil {
		return FilterSet{}, err
	}
	if strings.TrimSpace(raw.MarketMaxQty) != "" {
		if out.MarketMaxQty, err = parse("marketMaxQty", raw.MarketMaxQty); err != nil {
			return FilterSet{}, err
		}
	}
	if !strings.EqualFold(raw.Status, "TRADING") {
		return FilterSet{}, fmt.Errorf("%w: the venue reports symbol status %s, not TRADING",
			ErrInvalidQuote, orUnknown(raw.Status))
	}
	return out, nil
}

var (
	_ QuoteSource     = (*DemoQuotes)(nil)
	_ DemoQuoteReader = (*demo.Client)(nil)
)
