package mvp

import (
	"fmt"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// Instrument labelling for the model brief.
//
// r2.1 handed a model a symbol string and a price. For BTCUSDT that was merely
// thin; for XAUUSDT it is wrong, because the figure is not what the name
// suggests to a reader trained on gold:
//
//   - XAUUSDT on this venue is a USDⓈ-M TradFi PERPETUAL FUTURE quoted in
//     USDT. It is not spot gold, not an allocated bar, not a dated contract and
//     not XAU/USD as a bullion desk means it.
//   - Its index is not produced the same way all week. The venue runs a
//     standard index while the underlying TradFi market trades, and an
//     orderbook-EWMA regime over the weekend break.
//   - The market-data figures in a brief come from the PUBLIC PRODUCTION plane,
//     while execution happens on the DEMO plane. They are different hosts and
//     different books, and a model must not be told they are one market.
//
// Everything below is a label on data this build already reads. No new feed,
// calendar service or macro provider is added here, and anything this build
// cannot observe is labelled UNVERIFIED or ABSENT rather than inferred.

// Index session regimes, as the venue documents them for TradFi perpetuals.
const (
	// RegimeStandardIndex is the regime from Sunday 18:00 ET to Friday 17:00 ET.
	RegimeStandardIndex = "STANDARD_INDEX"
	// RegimeOrderbookEWMA is the weekend-break regime from Friday 17:00 ET to
	// Sunday 18:00 ET.
	RegimeOrderbookEWMA = "ORDERBOOK_EWMA"
	RegimeContinuous    = "CONTINUOUS_24_7"
	// RegimeUnknown is used when this build cannot time the figure in ET. It is
	// never silently replaced by a guess.
	RegimeUnknown = "UNKNOWN"
)

// HolidayStatusUnverified is the honest holiday label.
//
// General official guidance on non-regular and holiday index mechanisms
// exists, but the exact XAUUSDT holiday calendar and the index-regime
// exception mapping are UNVERIFIED by this build: no calendar service is
// added, the weekly ET schedule is not evidence of the regime on a holiday,
// and the data-age and spread gates are protection, not proof of index mode.
const HolidayStatusUnverified = "UNVERIFIED: the exact holiday calendar and the index-regime exception " +
	"mapping for this instrument are not read by this build. The weekly ET schedule below is NOT evidence " +
	"of the regime on a holiday or on a non-regular session, and the data-age and spread gates are " +
	"protection, not proof of index mode. Treat the regime as unconfirmed whenever a holiday is possible."

// MacroContextAbsent states the missing-context fact plainly.
//
// A model asked about gold will otherwise assume it has been given the
// macro picture. It has not: no rates, DXY, real-yield, ETF-flow, CPI or
// central-bank input of any kind reaches this brief.
const MacroContextAbsent = "ABSENT: no macro input reaches this brief. Real yields, DXY, central-bank and " +
	"ETF-flow context, the economic calendar and news are NOT provided and must not be assumed, recalled " +
	"from training data, or treated as known."

// Price-type labels. A brief states which price each number is, because a
// trade price, a mark price and an index price are different figures and are
// not interchangeable in a decision.
const (
	PriceTypeLastTrade = "LAST_TRADED_PRICE (public kline close)"
	PriceTypeMark      = "MARK_PRICE (venue mark, used for liquidation and PnL, not a traded price)"
)

// IndexPriceAbsentNote records that no index price is read.
const IndexPriceAbsentNote = "NOT READ: this build reads no index-price endpoint, so the index price is " +
	"unavailable and is not derived from the mark price."

// BriefInstrument is the labelled identity of the figures in a brief.
type BriefInstrument struct {
	Symbol       string `json:"symbol"`
	ContractType string `json:"contract_type"`
	AssetClass   string `json:"asset_class"`
	WhatThisIs   string `json:"what_this_is"`
	BaseUnit     string `json:"base_unit"`
	QuoteUnit    string `json:"quote_unit"`

	MarketDataPlaneHost string `json:"market_data_plane_host"`
	ExecutionPlaneHost  string `json:"execution_plane_host"`
	PlaneNote           string `json:"plane_note"`

	LastClosePriceType  string `json:"last_close_price_type"`
	MarkPriceType       string `json:"mark_price_type"`
	IndexPriceAvailable bool   `json:"index_price_available"`
	IndexPriceNote      string `json:"index_price_note"`

	ObservedAtUTC      string `json:"observed_at_utc"`
	ObservedAtET       string `json:"observed_at_exchange_reference_et"`
	SessionRegime      string `json:"index_session_regime"`
	SessionRegimeBasis string `json:"index_session_regime_basis"`
	HolidayStatus      string `json:"holiday_status"`
	MacroContext       string `json:"macro_context"`
}

// assetClassFor labels the asset class of a known symbol. An unknown symbol is
// labelled UNKNOWN rather than assumed to be either class.
func assetClassFor(symbol string) (class, what string) {
	switch symbol {
	case "XAUUSDT":
		return "COMMODITY", "a USDⓈ-M TradFi PERPETUAL FUTURE on gold, quoted and settled in USDT. " +
			"It is NOT spot gold, NOT allocated metal, NOT a dated futures contract and NOT the XAU/USD " +
			"pair of a bullion desk. It funds periodically and has no delivery."
	case "SOLUSDT":
		return "CRYPTO", "a USDⓈ-M perpetual future on solana, quoted and settled in USDT. It is NOT spot " +
			"SOL. It trades around the clock, funds periodically and has no delivery."
	case "BTCUSDT":
		return "CRYPTO", "a USDⓈ-M perpetual future on bitcoin, quoted and settled in USDT. In this " +
			"build it is HISTORICAL read-only data and is never the active traded instrument."
	default:
		return "UNKNOWN", "UNKNOWN: this build does not know this symbol's asset class and does not infer " +
			"one from its name."
	}
}

// etLocation is the exchange reference timezone. It is a real timezone, loaded
// from the system database, so the Sunday/Friday boundaries follow US daylight
// saving instead of a fixed -5 or -4 offset that is wrong for half the year.
const etLocation = "America/New_York"

// IndexSessionRegime states which index regime was in force at the given
// instant, computed in real Eastern Time.
//
// Boundaries: the standard index runs Sunday 18:00 ET to Friday 17:00 ET, and
// the orderbook-EWMA regime covers the break from Friday 17:00 ET to Sunday
// 18:00 ET. When the ET timezone cannot be loaded the regime is UNKNOWN: a
// fixed offset would silently misplace both boundaries for part of the year,
// which is worse than admitting the gap.
//
// This is the weekly schedule only. It is NOT a holiday calendar; see
// HolidayStatusUnverified.
func IndexSessionRegime(at time.Time) (regime, basis, etLocal string) {
	loc, err := time.LoadLocation(etLocation)
	if err != nil {
		return RegimeUnknown, "the Eastern Time database is not available to this build, so the weekly " +
			"index-regime boundaries cannot be placed and the regime is not guessed from a fixed offset", ""
	}
	if at.IsZero() {
		return RegimeUnknown, "the figure carries no observation time, so its session regime cannot be " +
			"determined", ""
	}
	et := at.In(loc)
	zone, offset := et.Zone()
	etLocal = fmt.Sprintf("%s %s (UTC%+d)", et.Format("2006-01-02 15:04:05"), zone, offset/3600)

	minutes := et.Hour()*60 + et.Minute()
	const fridayClose = 17 * 60 // 17:00 ET
	const sundayOpen = 18 * 60  // 18:00 ET

	weekendBreak := false
	switch et.Weekday() {
	case time.Friday:
		weekendBreak = minutes >= fridayClose
	case time.Saturday:
		weekendBreak = true
	case time.Sunday:
		weekendBreak = minutes < sundayOpen
	}
	if weekendBreak {
		return RegimeOrderbookEWMA, "the observation falls in the weekly break (Friday 17:00 ET to Sunday " +
			"18:00 ET), where the index is an orderbook EWMA rather than the standard index. Price " +
			"formation in this window is thinner and is not the underlying TradFi market", etLocal
	}
	return RegimeStandardIndex, "the observation falls inside the weekly standard-index window (Sunday " +
		"18:00 ET to Friday 17:00 ET), computed in real Eastern Time with daylight saving", etLocal
}

// InstrumentContextFor builds the labelled instrument block for one figure set.
func InstrumentContextFor(symbol string, observedUTC time.Time) BriefInstrument {
	class, what := assetClassFor(symbol)
	if _, err := market.LookupAsset(symbol); err != nil {
		class, what = assetClassFor("")
	}
	regime, basis, etLocal := IndexSessionRegime(observedUTC)
	if class == "CRYPTO" {
		regime, basis = RegimeContinuous, "a crypto perpetual trades around the clock and has no weekly index break"
	}

	ct, base, quote := "UNKNOWN", "UNKNOWN", "UNKNOWN"
	if a, err := market.LookupAsset(symbol); err == nil {
		ct, base, quote = string(a.ContractType), a.BaseUnit, a.QuoteUnit
	}
	observed := "UNKNOWN"
	if !observedUTC.IsZero() {
		observed = observedUTC.UTC().Format(time.RFC3339)
	}
	return BriefInstrument{
		Symbol: symbol, ContractType: ct, AssetClass: class, WhatThisIs: what,
		BaseUnit: base, QuoteUnit: quote,
		MarketDataPlaneHost: market.PublicHost, ExecutionPlaneHost: demo.DemoHost,
		PlaneNote: "every market figure in this brief is read from the PUBLIC PRODUCTION plane (" +
			market.PublicHost + "), while any execution happens on the separate DEMO plane (" +
			demo.DemoHost + "). They are different hosts and different books: the production figures " +
			"are context, not the prices an order would actually get.",
		LastClosePriceType: PriceTypeLastTrade, MarkPriceType: PriceTypeMark,
		IndexPriceAvailable: false, IndexPriceNote: IndexPriceAbsentNote,
		ObservedAtUTC: observed, ObservedAtET: etLocal,
		SessionRegime: regime, SessionRegimeBasis: basis,
		HolidayStatus: HolidayStatusUnverified, MacroContext: MacroContextAbsent,
	}
}
