// Command qtrs-market is the Phase 4 public market-data tool for Binance
// USDⓈ-M XAUUSDT TRADIFI_PERPETUAL, the single ACTIVE asset. BTCUSDT
// PERPETUAL rows stay readable as HISTORICAL data in their own units and are
// never fetched again, and there is no active fallback to them.
//
// It is deliberately a SEPARATE binary from cmd/qtrs: it imports neither the
// delivery nor the schedule packages, so it carries none of their Unix-only
// file-locking dependencies and can be cross-compiled for Windows.
//
// Nothing in this binary trades. There is no order, cancel, leverage, margin,
// live or paper path, and no account or signed endpoint is reachable from it.
// Trading stays unimplemented and stopped by default.
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/market"
	"qtrs/internal/storage"
)

const usage = `qtrs-market — Phase 4 public market data (active: Binance USDⓈ-M XAUUSDT TRADIFI_PERPETUAL;
BTCUSDT PERPETUAL is historical read-only, never refetched, never a fallback)

Verbs:
  probe-public      verify public endpoint availability and history limits (bounded, no credentials)
  backfill          run the configured historical collection (writes only when the configuration and the target guard both allow it)
  sync              run one incremental pass from the stored watermarks
  collect           run bounded repeated sync passes on the configured cadence
  bounded-backfill  RETIRED by Owner decision, except -mode plan (offline arithmetic only).
                    The permit, durable journal, cross-run ledger and replay authorization were
                    CANCELLED; -mode execute and -mode replay now refuse before reading any
                    configuration, secret, network or database, and there is no force flag.
                    Its -journal-dir/-permit/-prior-usage flags are accepted but inert, and its
                    earlier review findings remain open and historical, NOT fixed.
                    Use simple-backfill instead.
  simple-backfill   ONE explicit UTC window [-from,-to) over the approved public REST streams
                    (default is an OFFLINE PLAN: no database, no network. -execute states
                    OPERATOR INTENT only; it is NOT Owner approval, and the operational
                    approval gate stays outside this tool)
  estimate          compute backfill row counts and storage bands (no network, no database)
  aggregate-file    aggregate native 1m candles from a local JSON fixture
  neon-verify       read-only Neon check: TLS verify-full, application SET TIME ZONE UTC, BEGIN READ ONLY
  migration-plan    print the market migration file, its hash and the approval scope it needs
  version           print the tool identity

Every verb is read-only with respect to the venue and the database unless a
future authorization explicitly enables the write pipeline.
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	// Interrupt only: no SIGTERM or other Unix-specific signal assumption, so
	// the same stop path works on Windows.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	var err error
	switch os.Args[1] {
	case "probe-public":
		err = runProbePublic(ctx, os.Args[2:])
	case "backfill":
		err = runCollect(ctx, os.Args[2:], "backfill")
	case "sync":
		err = runCollect(ctx, os.Args[2:], "sync")
	case "collect":
		err = runCollect(ctx, os.Args[2:], "poll")
	case "bounded-backfill":
		err = runBoundedBackfill(ctx, os.Args[2:])
	case "simple-backfill":
		err = runSimpleBackfill(ctx, os.Args[2:])
	case "estimate":
		err = runEstimate(os.Args[2:])
	case "aggregate-file":
		err = runAggregateFile(os.Args[2:])
	case "neon-verify":
		err = runNeonVerify(ctx, os.Args[2:])
	case "migration-plan":
		err = runMigrationPlan(os.Args[2:])
	case "version":
		fmt.Println("qtrs-market phase4-market-data (active XAUUSDT USDⓈ-M TRADIFI_PERPETUAL only; " +
			"BTCUSDT PERPETUAL historical read-only; trading not implemented)")
	case "-h", "--help", "help":
		fmt.Print(usage)
	default:
		fmt.Print(usage)
		os.Exit(2)
	}
	if err != nil {
		// Review finding BR-09: never print a raw error. Every message that
		// leaves this process is a vetted class, a SQLSTATE or one of the
		// package's own fixed sentinels.
		fmt.Fprintln(os.Stderr, "error:", market.SafeErrorMessage(err))
		os.Exit(1)
	}
}

// ---- probe-public ----

type availabilityCheck struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	Detail    string `json:"detail,omitempty"`
	ErrClass  string `json:"error_class,omitempty"`
	Requested string `json:"requested_window_utc,omitempty"`
	Rows      int    `json:"rows_returned"`
	FirstUTC  string `json:"first_event_utc,omitempty"`
	LastUTC   string `json:"last_event_utc,omitempty"`
}

type probeReport struct {
	Tool              string              `json:"tool"`
	TaskID            string              `json:"task_id"`
	StartedUTC        string              `json:"started_utc"`
	FinishedUTC       string              `json:"finished_utc"`
	Host              string              `json:"public_host"`
	CredentialsSent   bool                `json:"credentials_sent"`
	PathAllowlist     []string            `json:"path_allowlist"`
	Symbol            string              `json:"symbol"`
	ContractType      string              `json:"contract_type"`
	Status            string              `json:"symbol_status"`
	OnboardUTC        string              `json:"onboard_date_utc,omitempty"`
	Filters           map[string]string   `json:"authoritative_filters"`
	ReportedPrecision map[string]int      `json:"reported_precision_not_a_tick_substitute"`
	PublicRateLimits  []market.RateLimit  `json:"public_rate_limits"`
	WeightHeaders     map[string]string   `json:"observed_weight_headers"`
	HTTPRequests      int                 `json:"http_requests_issued"`
	Checks            []availabilityCheck `json:"checks"`
	Unknowns          []string            `json:"unknowns"`
	Notes             []string            `json:"notes"`
}

func runProbePublic(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("probe-public", flag.ContinueOnError)
	out := fs.String("out", "", "write the sanitized JSON report to this path (refuses to overwrite)")
	days := fs.Int("days", 90, "history horizon to probe, in days")
	oiDays := fs.Int("oi-days", 30, "open-interest horizon to probe, in days")
	sample := fs.Int("sample", 3, "rows to request per availability probe (kept tiny on purpose)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *sample < 1 || *sample > 10 {
		return errors.New("sample must be between 1 and 10: this verb must not bulk download")
	}

	c := market.NewPublicClient()
	rep := probeReport{
		Tool:            "qtrs-market probe-public",
		TaskID:          "QTRS-P4-001/r1",
		StartedUTC:      time.Now().UTC().Format(time.RFC3339Nano),
		Host:            "https://" + market.PublicHost,
		CredentialsSent: false,
		PathAllowlist: []string{
			market.PathExchangeInfo, market.PathKlines, market.PathMarkPriceKlines,
			market.PathFundingRate, market.PathOpenInterestHist,
		},
		Filters:           map[string]string{},
		ReportedPrecision: map[string]int{},
		WeightHeaders:     map[string]string{},
	}
	rep.Notes = append(rep.Notes,
		"no API key, signature or account endpoint is reachable from this verb",
		"Demo rate ceilings are NOT reused here: the limits below come from public exchangeInfo on the production public host",
		"this verb requests a few rows per probe only; it never performs the 90-day backfill")

	info, err := c.ExchangeInfo(ctx)
	if err != nil {
		rep.Checks = append(rep.Checks, availabilityCheck{Name: "exchangeInfo", Status: "FAIL", ErrClass: classify(err)})
		return finishProbe(rep, c, *out, err)
	}
	rep.Symbol, rep.ContractType, rep.Status = info.Symbol, info.ContractType, info.Status
	if !info.OnboardDate.IsZero() {
		rep.OnboardUTC = info.OnboardDate.Format(time.RFC3339)
	}
	rep.PublicRateLimits = info.RateLimits
	rep.Filters["PRICE_FILTER.tickSize"] = info.Filters.TickSize
	rep.Filters["LOT_SIZE.stepSize"] = info.Filters.LotStepSize
	rep.Filters["LOT_SIZE.minQty"] = info.Filters.LotMinQty
	rep.Filters["LOT_SIZE.maxQty"] = info.Filters.LotMaxQty
	rep.Filters["MARKET_LOT_SIZE.stepSize"] = info.Filters.MarketLotStepSize
	rep.Filters["MARKET_LOT_SIZE.minQty"] = info.Filters.MarketLotMinQty
	rep.Filters["MARKET_LOT_SIZE.maxQty"] = info.Filters.MarketLotMaxQty
	rep.Filters["MIN_NOTIONAL.notional"] = info.Filters.MinNotional
	rep.ReportedPrecision["pricePrecision"] = info.Filters.ReportedPricePrec
	rep.ReportedPrecision["quantityPrecision"] = info.Filters.ReportedQuantityPrec
	rep.Checks = append(rep.Checks, availabilityCheck{Name: "exchangeInfo", Status: "PASS",
		Detail: fmt.Sprintf("%s %s status=%s", info.Symbol, info.ContractType, info.Status), Rows: 1})

	now := time.Now().UTC()
	horizonStart := now.AddDate(0, 0, -*days)

	// Trade 1m at the far edge of the requested horizon.
	tradeStart := market.AlignUTC(horizonStart, market.TF1m)
	tradeEnd := tradeStart.Add(time.Duration(*sample) * market.TF1m.Duration)
	trades, terr := c.TradeKlines(ctx, market.TF1m, tradeStart.UnixMilli(), tradeEnd.UnixMilli()-1, *sample)
	chk := availabilityCheck{Name: fmt.Sprintf("trade_klines_1m_at_minus_%dd", *days),
		Requested: fmt.Sprintf("%s..%s", tradeStart.Format(time.RFC3339), tradeEnd.Format(time.RFC3339))}
	switch {
	case terr != nil:
		chk.Status, chk.ErrClass = "FAIL", classify(terr)
	case len(trades) == 0:
		chk.Status = "UNAVAILABLE"
		chk.Detail = "venue returned no rows at this horizon"
	default:
		chk.Status, chk.Rows = "PASS", len(trades)
		chk.FirstUTC = trades[0].OpenTime.Format(time.RFC3339)
		chk.LastUTC = trades[len(trades)-1].CloseTimeExclusive.Format(time.RFC3339)
		chk.Detail = "1m trade history present at the requested horizon"
	}
	rep.Checks = append(rep.Checks, chk)

	// Mark price 1m at the same edge.
	marks, merr := c.MarkPriceKlines(ctx, market.TF1m, tradeStart.UnixMilli(), tradeEnd.UnixMilli()-1, *sample)
	chk = availabilityCheck{Name: fmt.Sprintf("mark_price_klines_1m_at_minus_%dd", *days),
		Requested: fmt.Sprintf("%s..%s", tradeStart.Format(time.RFC3339), tradeEnd.Format(time.RFC3339))}
	switch {
	case merr != nil:
		chk.Status, chk.ErrClass = "FAIL", classify(merr)
	case len(marks) == 0:
		chk.Status = "UNAVAILABLE"
		chk.Detail = "venue returned no mark rows at this horizon"
	default:
		chk.Status, chk.Rows = "PASS", len(marks)
		chk.FirstUTC = marks[0].OpenTime.Format(time.RFC3339)
		chk.LastUTC = marks[len(marks)-1].CloseTimeExclusive.Format(time.RFC3339)
		chk.Detail = "1m mark price history present at the requested horizon"
	}
	rep.Checks = append(rep.Checks, chk)

	// Open interest: measure the ACTUAL retention instead of trusting the
	// "up to 30 days" wording. The venue rejects a startTime older than its
	// retained history with HTTP 400 code -1130, so each probed horizon is
	// either accepted (rows) or refused (window rejected).
	oiHorizons := []int{*oiDays, 25, 20, 14, 7, 3, 1}
	seenHorizon := map[int]bool{}
	var deepestOK, shallowestRejected int = -1, -1
	for _, d := range oiHorizons {
		if d <= 0 || seenHorizon[d] {
			continue
		}
		seenHorizon[d] = true
		oiStart := now.AddDate(0, 0, -d)
		obs, oerr := c.OpenInterestHist(ctx, "5m", oiStart.UnixMilli(), oiStart.Add(time.Hour).UnixMilli(), *sample)
		c2 := availabilityCheck{Name: fmt.Sprintf("open_interest_5m_at_minus_%dd", d),
			Requested: fmt.Sprintf("%s..%s", oiStart.Format(time.RFC3339), oiStart.Add(time.Hour).Format(time.RFC3339))}
		switch {
		case errors.Is(oerr, market.ErrWindowRejected):
			c2.Status = "UNAVAILABLE"
			c2.ErrClass = classify(oerr)
			c2.Detail = "venue rejected this startTime: retained open-interest history does not reach this far back"
			if shallowestRejected < 0 || d < shallowestRejected {
				shallowestRejected = d
			}
		case oerr != nil:
			c2.Status, c2.ErrClass = "FAIL", classify(oerr)
		case len(obs) == 0:
			c2.Status, c2.Detail = "UNAVAILABLE", "venue accepted the window but returned no rows"
		default:
			c2.Status, c2.Rows = "PASS", len(obs)
			c2.FirstUTC = obs[0].ObservedEventAt.Format(time.RFC3339)
			c2.LastUTC = obs[len(obs)-1].ObservedEventAt.Format(time.RFC3339)
			c2.Detail = fmt.Sprintf("open-interest statistics present %d days back, unit base_contracts plus quote value", d)
			if d > deepestOK {
				deepestOK = d
			}
		}
		rep.Checks = append(rep.Checks, c2)
		if c2.Status == "PASS" {
			// The deepest accepted horizon is enough; stop probing further.
			break
		}
	}
	switch {
	case deepestOK < 0:
		rep.Unknowns = append(rep.Unknowns,
			"no open-interest horizon was accepted in this run; retention could not be established")
	case shallowestRejected > 0:
		rep.Notes = append(rep.Notes, fmt.Sprintf(
			"measured open-interest retention: accepted at %d days back, rejected at %d days back; the exact boundary between them was not bisected",
			deepestOK, shallowestRejected))
	default:
		rep.Notes = append(rep.Notes, fmt.Sprintf("open interest accepted at %d days back", deepestOK))
	}

	// Funding: actual events in a bounded recent window, so the real cadence
	// is observed instead of assumed.
	fundStart := now.AddDate(0, 0, -3)
	events, ferr := c.FundingRates(ctx, fundStart.UnixMilli(), now.UnixMilli(), 10)
	chk = availabilityCheck{Name: "funding_events_recent_3d",
		Requested: fmt.Sprintf("%s..%s", fundStart.Format(time.RFC3339), now.Format(time.RFC3339))}
	switch {
	case ferr != nil:
		chk.Status, chk.ErrClass = "FAIL", classify(ferr)
	case len(events) == 0:
		chk.Status, chk.Detail = "UNAVAILABLE", "no funding events returned in the probed window"
	default:
		chk.Status, chk.Rows = "PASS", len(events)
		chk.FirstUTC = events[0].FundingTime.Format(time.RFC3339)
		chk.LastUTC = events[len(events)-1].FundingTime.Format(time.RFC3339)
		intervals := []string{}
		for _, e := range events {
			if e.IntervalSincePreviousSeconds != nil {
				intervals = append(intervals, fmt.Sprintf("%ds", *e.IntervalSincePreviousSeconds))
			}
		}
		chk.Detail = "observed intervals between consecutive settled events: " + strings.Join(intervals, ",")
	}
	rep.Checks = append(rep.Checks, chk)

	// Funding availability at the far horizon, as a separate fact.
	fe, ferr2 := c.FundingRates(ctx, horizonStart.UnixMilli(), horizonStart.Add(48*time.Hour).UnixMilli(), 5)
	chk = availabilityCheck{Name: fmt.Sprintf("funding_events_at_minus_%dd", *days),
		Requested: fmt.Sprintf("%s..%s", horizonStart.Format(time.RFC3339), horizonStart.Add(48*time.Hour).Format(time.RFC3339))}
	switch {
	case ferr2 != nil:
		chk.Status, chk.ErrClass = "FAIL", classify(ferr2)
	case len(fe) == 0:
		chk.Status, chk.Detail = "UNAVAILABLE", "no funding events at this horizon"
	default:
		chk.Status, chk.Rows = "PASS", len(fe)
		chk.FirstUTC = fe[0].FundingTime.Format(time.RFC3339)
		chk.LastUTC = fe[len(fe)-1].FundingTime.Format(time.RFC3339)
	}
	rep.Checks = append(rep.Checks, chk)

	rep.Unknowns = append(rep.Unknowns,
		"the total number of funding events over the full horizon was not enumerated; only probed windows are evidence",
		"no archive (data.binance.vision) object was downloaded in this verb, so archive checksum coverage is unestablished")
	return finishProbe(rep, c, *out, nil)
}

func finishProbe(rep probeReport, c *market.PublicClient, outPath string, cause error) error {
	rep.FinishedUTC = time.Now().UTC().Format(time.RFC3339Nano)
	rep.HTTPRequests = c.RequestCount
	for k, v := range c.LastWeightHeaders {
		rep.WeightHeaders[k] = v
	}
	body, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if outPath != "" {
		f, ferr := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if ferr != nil {
			return fmt.Errorf("refusing to overwrite %s", outPath)
		}
		defer f.Close()
		if _, werr := f.Write(append(body, '\n')); werr != nil {
			return werr
		}
	}
	return cause
}

func classify(err error) string {
	switch {
	case errors.Is(err, market.ErrIPBanned):
		return "ip_banned_418"
	case errors.Is(err, market.ErrRateLimited):
		return "rate_limited_429"
	case errors.Is(err, market.ErrWAFBlocked):
		return "waf_403"
	case errors.Is(err, market.ErrRedirectRefused):
		return "redirect_refused"
	case errors.Is(err, market.ErrVenuePayload):
		return "venue_payload_shape"
	case errors.Is(err, market.ErrResponseTooLarge):
		return "response_too_large"
	case errors.Is(err, market.ErrCredentialOnPublicPath):
		return "credential_on_public_path"
	case errors.Is(err, market.ErrCloseMismatch):
		return "venue_close_contract_breach"
	case errors.Is(err, market.ErrRequestBudgetExhausted):
		return "stopped_at_own_request_budget"
	case errors.Is(err, market.ErrWritesDisabled):
		return "writes_disabled_by_configuration"
	case errors.Is(err, market.ErrNeonWritesNotAuthorized):
		return "neon_writes_not_authorized"
	case errors.Is(err, market.ErrDevWritesNotAuthorized):
		return "dev_writes_not_authorized"
	case errors.Is(err, market.ErrUnknownTargetNotAuthorized):
		return "unclassified_target_refused"
	case errors.Is(err, market.ErrMarkerAuthorizationFailed):
		return "disposable_marker_authorization_failed"
	case errors.Is(err, market.ErrWatermarkBackwards):
		return "watermark_would_move_backwards"
	case errors.Is(err, market.ErrScaleTooLarge), errors.Is(err, market.ErrMagnitudeTooLarge):
		return "numeric_out_of_column_range"
	case errors.Is(err, context.Canceled):
		return "interrupted"
	}
	var ve *market.VenueError
	if errors.As(err, &ve) {
		if errors.Is(ve, market.ErrWindowRejected) {
			return fmt.Sprintf("window_rejected_http_%d_code_%d", ve.Status, ve.Code)
		}
		return fmt.Sprintf("http_%d_code_%d", ve.Status, ve.Code)
	}
	return "request_failed"
}

// ---- estimate ----

func runEstimate(args []string) error {
	fs := flag.NewFlagSet("estimate", flag.ContinueOnError)
	days := fs.Int("days", 90, "candle horizon in days")
	oiDays := fs.Int("oi-days", 30, "open-interest horizon in days")
	oiPeriod := fs.Int("oi-period-minutes", 5, "open-interest sampling period in minutes")
	persist := fs.Bool("persist-aggregates", true, "store derived timeframes instead of deriving on read")
	both := fs.Bool("both-series", true, "collect both trade and mark series")
	if err := fs.Parse(args); err != nil {
		return err
	}
	plan := market.BackfillPlan{Days: *days, PersistAggregates: *persist, BothSeries: *both,
		OIDays: *oiDays, OIPeriodMinutes: *oiPeriod}
	rows := market.EstimateRows(plan)
	band := market.EstimateStorage(rows)
	out := map[string]any{
		"plan": map[string]any{
			"days": plan.Days, "persist_aggregates": plan.PersistAggregates, "both_series": plan.BothSeries,
			"open_interest_days": plan.OIDays, "open_interest_period_minutes": plan.OIPeriodMinutes,
		},
		"rows": map[string]any{
			"trade_candles_1m": rows.TradeCandles1m,
			"mark_candles_1m":  rows.MarkCandles1m,
			"base_1m_total":    rows.Base1mTotal,
			"aggregate_rows":   rows.AggregateRows,
			"aggregate_total":  rows.AggregateTotal,
			"open_interest":    rows.OpenInterestRows,
			"funding":          "unknown until the actual event schedule is observed",
			"grand_total":      rows.GrandTotal,
		},
		"storage_band_bytes": map[string]any{
			"low": band.LowBytes, "high": band.HighBytes,
			"low_mib": band.LowBytes / (1 << 20), "high_mib": band.HighBytes / (1 << 20),
		},
		"assumptions":  band.Assumptions,
		"notes":        rows.Notes,
		"not_executed": "no backfill, no database write and no Neon usage is implied by this calculation",
	}
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	return nil
}

// ---- aggregate-file ----

type fixtureCandle struct {
	OpenTimeMs  int64  `json:"open_time_ms"`
	CloseTimeMs int64  `json:"close_time_ms"`
	Open        string `json:"open"`
	High        string `json:"high"`
	Low         string `json:"low"`
	Close       string `json:"close"`
	Volume      string `json:"volume"`
	QuoteVolume string `json:"quote_volume"`
	Trades      int64  `json:"trades"`
	TakerBase   string `json:"taker_buy_base"`
	TakerQuote  string `json:"taker_buy_quote"`
}

func runAggregateFile(args []string) error {
	fs := flag.NewFlagSet("aggregate-file", flag.ContinueOnError)
	in := fs.String("in", "", "JSON fixture of native 1m trade candles")
	tfCode := fs.String("timeframe", "5m", "target timeframe (5m, 15m, 1h, 4h)")
	nowStr := fs.String("now", "", "treat this RFC3339 UTC instant as now (default: actual now)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *in == "" {
		return errors.New("-in is required")
	}
	tf, err := market.ParseTimeframe(*tfCode)
	if err != nil {
		return err
	}
	now := time.Now().UTC()
	if *nowStr != "" {
		now, err = time.Parse(time.RFC3339, *nowStr)
		if err != nil {
			return fmt.Errorf("invalid -now: %w", err)
		}
		now = now.UTC()
	}
	raw, err := os.ReadFile(filepath.Clean(*in))
	if err != nil {
		return errors.New("fixture unreadable")
	}
	var rows []fixtureCandle
	if err := json.Unmarshal(raw, &rows); err != nil {
		return fmt.Errorf("fixture shape: %w", err)
	}
	series, err := market.NewPublicSeries(market.SeriesKindTrade, market.TF1m.Code,
		market.SourceArchivePublic, market.ProvenanceNative)
	if err != nil {
		return err
	}
	src := make([]market.TradeCandle, 0, len(rows))
	for i, r := range rows {
		openUTC, closeExcl, err := market.NormalizeBinanceClose(r.OpenTimeMs, r.CloseTimeMs, market.TF1m)
		if err != nil {
			return fmt.Errorf("fixture row %d: %w", i, err)
		}
		c := market.TradeCandle{
			Series: series, OpenTime: openUTC, CloseTimeExclusive: closeExcl,
			TradeCount: r.Trades, IsFinal: market.IsFinalized(closeExcl, now),
			Temporal: market.Temporal{SourceEventTime: closeExcl, ObservedAt: closeExcl,
				IngestedAt: now, AvailabilityAt: closeExcl},
		}
		for _, pair := range []struct {
			dst *market.Dec
			src string
		}{{&c.Open, r.Open}, {&c.High, r.High}, {&c.Low, r.Low}, {&c.Close, r.Close},
			{&c.BaseVolume, r.Volume}, {&c.QuoteVolume, r.QuoteVolume},
			{&c.TakerBuyBase, r.TakerBase}, {&c.TakerBuyQuote, r.TakerQuote}} {
			v, err := market.ParseDec(pair.src)
			if err != nil {
				return fmt.Errorf("fixture row %d: %w", i, err)
			}
			*pair.dst = v
		}
		src = append(src, c)
	}
	agg, gaps, err := market.AggregateTradeCandles(src, tf, now)
	if err != nil {
		return err
	}
	type gapOut struct {
		WindowOpen string `json:"window_open_utc"`
		Reason     string `json:"reason"`
		Expected   int    `json:"expected_bars"`
		Present    int    `json:"present_bars"`
	}
	gapRows := make([]gapOut, 0, len(gaps))
	for _, g := range gaps {
		gapRows = append(gapRows, gapOut{g.WindowOpen.Format(time.RFC3339), string(g.Reason), g.ExpectedBars, g.PresentBars})
	}
	type candleOut struct {
		OpenUTC      string `json:"open_time_utc"`
		CloseExclUTC string `json:"close_time_exclusive_utc"`
		Open         string `json:"open"`
		High         string `json:"high"`
		Low          string `json:"low"`
		Close        string `json:"close"`
		BaseVolume   string `json:"base_volume"`
		QuoteVolume  string `json:"quote_volume"`
		Trades       int64  `json:"trades"`
		Provenance   string `json:"provenance"`
	}
	cands := make([]candleOut, 0, len(agg))
	for _, c := range agg {
		cands = append(cands, candleOut{
			c.OpenTime.Format(time.RFC3339), c.CloseTimeExclusive.Format(time.RFC3339),
			c.Open.String(), c.High.String(), c.Low.String(), c.Close.String(),
			c.BaseVolume.String(), c.QuoteVolume.String(), c.TradeCount, string(c.Series.Provenance),
		})
	}
	body, err := json.MarshalIndent(map[string]any{
		"source_bars": len(src), "timeframe": tf.Code, "now_utc": now.Format(time.RFC3339),
		"aggregated": cands, "gaps": gapRows,
		"rule": "only finalized windows with every expected 1m bar present are emitted; everything else is a recorded gap",
	}, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	return nil
}

// ---- neon-verify ----

func runNeonVerify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("neon-verify", flag.ContinueOnError)
	dsnFile := fs.String("dsn-file", "", "path to the Owner-supplied secure DSN file (read into memory only)")
	out := fs.String("out", "", "write the sanitized JSON result to this path (refuses to overwrite)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *dsnFile == "" {
		return errors.New("-dsn-file is required")
	}
	raw, err := os.ReadFile(filepath.Clean(*dsnFile))
	if err != nil {
		return errors.New("secure DSN file unreadable")
	}
	dsn := strings.TrimSpace(string(raw))
	// From here on the DSN value exists only in memory. It is never printed,
	// logged, written to a file, or placed in an error message.
	u, perr := url.Parse(dsn)
	if perr != nil || u == nil {
		return errors.New("secure DSN file does not contain a parseable DSN")
	}
	host := u.Hostname()
	q := u.Query()
	suppliedMode := q.Get("sslmode")

	res := map[string]any{
		"tool": "qtrs-market neon-verify", "task_id": "QTRS-P4-001/r1",
		"started_utc": time.Now().UTC().Format(time.RFC3339Nano),
		"dsn_source":  "Owner-supplied secure file, read into process memory only",
		"target": map[string]any{
			"host_is_neon_tech":                  strings.HasSuffix(host, ".neon.tech"),
			"host_is_direct_endpoint_not_pooler": strings.HasSuffix(host, ".neon.tech") && !strings.Contains(host, "-pooler"),
			"supplied_sslmode_is_verify_full":    suppliedMode == "verify-full",
			"supplied_sslmode_class":             sslmodeClass(suppliedMode),
		},
		"mutations": map[string]int{"ddl": 0, "dml": 0, "migrations": 0, "role_default_changes": 0, "ensure_table_calls": 0},
		"notes": []string{
			"the migrator is never invoked here: Migrator.Status/Up would CREATE TABLE IF NOT EXISTS, which is a write",
			"timezone is set per connection by the application's AfterConnect hook, not by ALTER ROLE or ALTER DATABASE",
			"startup runtime parameters are not relied upon: the session SET and an explicit BEGIN READ ONLY are what is verified",
		},
	}
	if !strings.HasSuffix(host, ".neon.tech") {
		res["outcome"] = "STOPPED"
		res["stop_cause"] = "supplied target is not a Neon endpoint"
		res["root_cause_class"] = "target_configuration"
		return emitJSON(res, *out)
	}
	if strings.Contains(host, "-pooler") {
		res["outcome"] = "STOPPED"
		res["stop_cause"] = "supplied target is a Neon pooler endpoint; the session SET TIME ZONE semantics need a direct endpoint"
		res["root_cause_class"] = "target_configuration"
		return emitJSON(res, *out)
	}
	switch sslmodeClass(suppliedMode) {
	case "insecure_or_opportunistic":
		res["outcome"] = "STOPPED"
		res["stop_cause"] = "supplied DSN requests an insecure TLS mode; verification would have to be weakened"
		res["root_cause_class"] = "insecure_transport_configuration"
		return emitJSON(res, *out)
	}

	// Enforce verify-full on the connection. Certificate and hostname checks
	// are never disabled; a weaker supplied mode is only strengthened, and
	// nothing on disk is rewritten.
	q.Set("sslmode", "verify-full")
	effective := *u
	effective.RawQuery = q.Encode()
	cfg, cerr := pgx.ParseConfig(effective.String())
	if cerr != nil {
		return errors.New("effective connection configuration could not be built")
	}
	if cfg.TLSConfig == nil || cfg.TLSConfig.InsecureSkipVerify || cfg.TLSConfig.ServerName != host {
		return errors.New("TLS verification is not active on the built configuration")
	}
	res["tls"] = map[string]any{
		"sslmode_requested_on_connection":      "verify-full",
		"strengthened_from_supplied_mode":      suppliedMode != "verify-full",
		"certificate_verification_enabled":     true,
		"hostname_verification_server_name_ok": true,
	}

	connCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	start := time.Now()
	pool, oerr := storage.OpenPool(connCtx, effective.String())
	if oerr != nil {
		res["outcome"] = "FAILED"
		res["stop_cause"] = "connection via the application pool failed"
		res["root_cause_class"] = "connection_failed"
		return emitJSON(res, *out)
	}
	defer pool.Close()
	res["connect_ms"] = time.Since(start).Milliseconds()

	checks := []map[string]any{}
	// The application's own UTC behaviour: OpenPool.AfterConnect issues
	// SET TIME ZONE 'UTC' on every pooled connection. CheckUTCSession then
	// reads SHOW timezone back through the pool.
	utcErr := storage.CheckUTCSession(connCtx, pool)
	var observedTZ string
	if qerr := pool.QueryRow(connCtx, "SHOW timezone").Scan(&observedTZ); qerr != nil {
		observedTZ = "unreadable"
	}
	checks = append(checks, map[string]any{
		"name": "application_set_time_zone_utc", "status": statusOf(utcErr),
		"observed_timezone": observedTZ,
		"accepted_by_guard": utcErr == nil,
		"detail":            "AfterConnect issues SET TIME ZONE 'UTC' per connection; the guard accepts UTC, Etc/UTC or GMT",
	})

	tx, terr := pool.BeginTx(connCtx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if terr != nil {
		checks = append(checks, map[string]any{"name": "begin_read_only", "status": "FAIL"})
		res["checks"] = checks
		res["outcome"] = "PARTIAL"
		return emitJSON(res, *out)
	}
	checks = append(checks, map[string]any{"name": "begin_read_only", "status": "PASS"})

	var one int
	selErr := tx.QueryRow(connCtx, "select 1").Scan(&one)
	checks = append(checks, map[string]any{"name": "select_1", "status": statusOf(selErr), "value": one})

	var txRO, txTZ string
	roErr := tx.QueryRow(connCtx, "show transaction_read_only").Scan(&txRO)
	tzErr := tx.QueryRow(connCtx, "show timezone").Scan(&txTZ)
	checks = append(checks,
		map[string]any{"name": "transaction_read_only", "status": statusOf(roErr), "observed": txRO},
		map[string]any{"name": "timezone_inside_transaction", "status": statusOf(tzErr), "observed": txTZ})

	var marketTables int
	tblErr := tx.QueryRow(connCtx, `
SELECT count(*) FROM information_schema.tables
WHERE table_schema='public' AND table_type='BASE TABLE' AND table_name LIKE 'market_%'`).Scan(&marketTables)
	checks = append(checks, map[string]any{
		"name": "market_tables_present", "status": statusOf(tblErr), "count": marketTables,
		"detail": "reported as a fact only; absence is not authorization to migrate",
	})

	rbErr := tx.Rollback(connCtx)
	checks = append(checks, map[string]any{"name": "rollback", "status": statusOf(rbErr)})

	res["checks"] = checks
	failed := 0
	for _, c := range checks {
		if c["status"] == "FAIL" {
			failed++
		}
	}
	if failed == 0 {
		res["outcome"] = "PASS"
	} else {
		res["outcome"] = "PARTIAL"
	}
	res["finished_utc"] = time.Now().UTC().Format(time.RFC3339Nano)
	return emitJSON(res, *out)
}

func statusOf(err error) string {
	if err != nil {
		return "FAIL"
	}
	return "PASS"
}

func sslmodeClass(mode string) string {
	switch mode {
	case "":
		return "absent"
	case "disable", "allow", "prefer":
		return "insecure_or_opportunistic"
	case "require":
		return "encrypted_without_identity_check"
	case "verify-ca", "verify-full":
		return "verified"
	}
	return "unrecognised"
}

func emitJSON(v any, outPath string) error {
	body, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	if outPath != "" {
		f, ferr := os.OpenFile(outPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if ferr != nil {
			return fmt.Errorf("refusing to overwrite %s", outPath)
		}
		defer f.Close()
		if _, werr := f.Write(append(body, '\n')); werr != nil {
			return werr
		}
	}
	return nil
}

// ---- migration-plan ----

func runMigrationPlan(args []string) error {
	fs := flag.NewFlagSet("migration-plan", flag.ContinueOnError)
	dir := fs.String("dir", "migrations/sql", "migrations directory")
	file := fs.String("file", "0004_market_data.sql", "market migration file")
	if err := fs.Parse(args); err != nil {
		return err
	}
	path := filepath.Join(*dir, *file)
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return fmt.Errorf("migration file unreadable: %s", path)
	}
	sum := sha256.Sum256(raw)
	out := map[string]any{
		"migration_file": path,
		"sha256":         hex.EncodeToString(sum[:]),
		"bytes":          len(raw),
		"applied":        false,
		"statement_kinds": map[string]int{
			"create_table":  strings.Count(string(raw), "CREATE TABLE"),
			"create_index":  strings.Count(string(raw), "CREATE UNIQUE INDEX") + strings.Count(string(raw), "CREATE INDEX"),
			"comment_on":    strings.Count(string(raw), "COMMENT ON"),
			"alter_table":   strings.Count(string(raw), "ALTER TABLE"),
			"drop":          strings.Count(string(raw), "DROP "),
			"insert_update": strings.Count(string(raw), "INSERT INTO") + strings.Count(string(raw), "UPDATE "),
		},
		"touches_existing_migrations": false,
		"approval_scope_required": []string{
			"apply migration 0004 to the Neon direct endpoint (DDL only, no data)",
			"enable the market write pipeline for a named target",
			"perform the bounded backfill and write real market rows",
		},
		"not_authorized_now": []string{
			"no migration is applied by this verb",
			"no data is written",
			"no Neon schema is created implicitly: the store issues no DDL and never calls the migrator",
		},
	}
	body, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	return nil
}

// ---- backfill / sync / collect ----

type collectReport struct {
	Tool            string             `json:"tool"`
	TaskID          string             `json:"task_id"`
	Verb            string             `json:"verb"`
	ConfigPath      string             `json:"config_path"`
	ConfigVersion   string             `json:"config_version"`
	StartedUTC      string             `json:"started_utc"`
	FinishedUTC     string             `json:"finished_utc"`
	WritesEnabled   bool               `json:"writes_enabled"`
	TargetClass     string             `json:"target_class"`
	WriteAuthorized bool               `json:"write_authorized"`
	WriteRefusal    string             `json:"write_refusal,omitempty"`
	EffectiveConfig map[string]any     `json:"effective_config"`
	Runs            []market.RunResult `json:"runs"`
	TotalRequests   int                `json:"http_requests_issued"`
	WeightHeaders   map[string]string  `json:"observed_weight_headers"`
	Notes           []string           `json:"notes"`
	Outcome         string             `json:"outcome"`
}

func runCollect(ctx context.Context, args []string, verb string) error {
	fs := flag.NewFlagSet(verb, flag.ContinueOnError)
	configPath := fs.String("config", market.DefaultFuturesConfigPath, "path to the isolated market configuration")
	out := fs.String("out", "", "optional path for a sanitized JSON result (0600, refuses to overwrite)")
	passes := fs.Int("passes", 1, "collect: number of bounded sync passes (0 = until interrupted)")
	budget := fs.Int("request-budget", 0, "override the per-run request ceiling (0 = cadence.max_requests_per_minute)")
	dsnFile := fs.String("dsn-file", "", "file holding the write-target DSN; read into memory only, never printed")
	if err := fs.Parse(args); err != nil {
		return err
	}

	cfg, err := market.LoadFuturesConfig(*configPath)
	if err != nil {
		return err
	}
	client, err := market.NewPublicClientFromConfig(cfg)
	if err != nil {
		return err
	}

	rep := collectReport{
		Tool:          "qtrs-market",
		TaskID:        "QTRS-P4-001/r2",
		Verb:          verb,
		ConfigPath:    cfg.Path,
		ConfigVersion: cfg.ConfigVersion,
		StartedUTC:    time.Now().UTC().Format(time.RFC3339Nano),
		WritesEnabled: cfg.Storage.WritesEnabled,
		TargetClass:   string(market.TargetUnknown),
		WeightHeaders: map[string]string{},
		Outcome:       "FAIL",
		// Every value below is one the collector actually consumes.
		EffectiveConfig: map[string]any{
			"native_timeframe":        cfg.Collection.NativeTimeframe,
			"aggregate_timeframes":    cfg.Collection.AggregateTimeframes,
			"persist_aggregates":      cfg.Collection.PersistAggregates,
			"streams_enabled":         map[string]bool{"trade": cfg.Collection.TradeCandles, "mark": cfg.Collection.MarkCandles, "funding": cfg.Collection.FundingEvents, "open_interest": cfg.Collection.OpenInterest},
			"candle_days":             cfg.Backfill.CandleDays,
			"open_interest_days":      cfg.Backfill.OpenInterestDays,
			"open_interest_period":    cfg.Backfill.OpenInterestPeriod,
			"funding_days":            cfg.Backfill.FundingDays,
			"batch_limit":             cfg.Backfill.BatchLimit,
			"request_spacing_ms":      cfg.Backfill.RequestSpacingMS,
			"poll_interval":           cfg.Cadence.PollInterval.String(),
			"finality_margin":         cfg.Cadence.FinalityMargin.String(),
			"max_requests_per_minute": cfg.Cadence.MaxRequestsPerMinute,
			"http_timeout":            cfg.Limits.HTTPTimeout.String(),
			"max_response_bytes":      cfg.Limits.MaxResponseBytes,
			"max_retries":             cfg.Limits.MaxRetries,
			"max_backoff":             cfg.Limits.MaxBackoff.String(),
			"allowed_target_class":    cfg.Storage.AllowedTargetClass,
		},
		Notes: []string{
			"Bounded public REST polling only. WebSocket streaming and archive ingest are NOT implemented in this round.",
			"No credential of any kind can reach a public path: the client type has no key field.",
		},
	}

	var sink market.BatchSink
	if cfg.Storage.WritesEnabled {
		if strings.TrimSpace(*dsnFile) == "" {
			rep.WriteRefusal = "writes_enabled but no -dsn-file supplied; refusing to guess a target"
			rep.Outcome = "REFUSED_NO_TARGET"
			_ = emitJSON(rep, *out)
			return errors.New(rep.WriteRefusal)
		}
		dsn, err := readSecretFile(*dsnFile)
		if err != nil {
			return err
		}
		pool, err := storage.OpenPool(ctx, dsn)
		if err != nil {
			return fmt.Errorf("open write target: %w", sanitizeDBError(err))
		}
		defer pool.Close()
		store := market.NewStore(pool, market.StoreOptions{
			WritesEnabled:    true,
			ApprovedIdentity: os.Getenv("QTRS_TEST_DB_APPROVED_IDENTITY"),
		})
		rep.TargetClass = string(store.TargetClass())
		if err := store.WritesAuthorized(ctx); err != nil {
			rep.WriteRefusal = err.Error()
			rep.Outcome = "REFUSED_BY_GUARD"
			_ = emitJSON(rep, *out)
			return err
		}
		rep.WriteAuthorized = true
		sink = store
	} else {
		rep.Notes = append(rep.Notes,
			"storage.writes_enabled is false: this run fetches and aggregates but cannot write (the sink refuses every call).")
	}

	coll, err := market.NewCollector(cfg, client, sink)
	if err != nil {
		return err
	}
	coll.RequestBudget = *budget
	coll.Logf = func(format string, args ...any) {
		fmt.Fprintf(os.Stderr, "collector: "+format+"\n", args...)
	}

	var runErr error
	switch verb {
	case "backfill":
		res, err := coll.Backfill(ctx)
		rep.Runs = append(rep.Runs, res)
		runErr = err
	case "sync":
		res, err := coll.SyncOnce(ctx)
		rep.Runs = append(rep.Runs, res)
		runErr = err
	case "poll":
		results, err := coll.Poll(ctx, *passes)
		rep.Runs = append(rep.Runs, results...)
		runErr = err
	default:
		return fmt.Errorf("unknown collect verb %q", verb)
	}

	rep.FinishedUTC = time.Now().UTC().Format(time.RFC3339Nano)
	rep.TotalRequests = client.Requests()
	for k, v := range client.WeightHeaders() {
		rep.WeightHeaders[k] = v
	}
	if runErr != nil {
		rep.Outcome = "STOPPED: " + classify(runErr)
	} else {
		rep.Outcome = "PASS"
	}
	if err := emitJSON(rep, *out); err != nil {
		return err
	}
	return runErr
}

// readSecretFile reads a DSN or other secret into memory. The value is never
// printed, logged, written out or placed in an error message.
func readSecretFile(path string) (string, error) {
	raw, err := os.ReadFile(filepath.Clean(path))
	if err != nil {
		return "", errors.New("secure DSN file unreadable")
	}
	v := strings.TrimSpace(string(raw))
	if v == "" {
		return "", errors.New("secure DSN file is empty")
	}
	return v, nil
}

// sanitizeDBError strips anything that could echo a DSN, host, role or
// password out of a database error before it is shown or stored.
func sanitizeDBError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "password") || strings.Contains(msg, "authentication"):
		return errors.New("authentication_failed")
	case strings.Contains(msg, "does not exist"):
		return errors.New("object_or_database_absent")
	case strings.Contains(msg, "permission denied"):
		return errors.New("permission_denied")
	case strings.Contains(msg, "connection refused") || strings.Contains(msg, "dial"):
		return errors.New("connect_failed")
	case strings.Contains(msg, "timeout") || errors.Is(err, context.DeadlineExceeded):
		return errors.New("timeout")
	}
	return errors.New("database_error")
}

// ---- bounded-backfill ----

type boundedReport struct {
	Tool              string                `json:"tool"`
	Subtask           string                `json:"subtask"`
	Mode              string                `json:"mode"`
	RunID             string                `json:"run_id"`
	ConfigPath        string                `json:"config_path"`
	ConfigSHA256      string                `json:"config_sha256"`
	WindowStartUTC    string                `json:"window_start_utc"`
	WindowEndExclUTC  string                `json:"window_end_exclusive_utc"`
	IsCompleteUTCDay  bool                  `json:"window_is_one_complete_utc_day"`
	TargetFingerprint string                `json:"target_fingerprint,omitempty"`
	PermitPresent     bool                  `json:"permit_present"`
	PermitApproval    string                `json:"permit_approval_id,omitempty"`
	EndpointLimits    map[string]int        `json:"endpoint_limits_used"`
	EndpointTable     []market.EndpointSpec `json:"endpoint_weight_table"`
	TargetClass       string                `json:"target_class,omitempty"`
	WriteRefusal      string                `json:"write_refusal,omitempty"`
	JournalDir        string                `json:"journal_dir,omitempty"`
	JournalPath       string                `json:"journal_path,omitempty"`
	Result            *market.RunnerResult  `json:"run_result,omitempty"`
	Estimate          any                   `json:"row_estimate,omitempty"`
	Notes             []string              `json:"notes"`
	Outcome           string                `json:"outcome"`
}

func runBoundedBackfill(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bounded-backfill", flag.ContinueOnError)
	configPath := fs.String("config", market.DefaultFuturesConfigPath, "market configuration file")
	from := fs.String("from", "", "window start, RFC3339 UTC (required)")
	to := fs.String("to", "", "window end EXCLUSIVE, RFC3339 UTC (required)")
	mode := fs.String("mode", string(market.ModePlan), "plan | execute | replay")
	runID := fs.String("run-id", "", "run identifier; every batch and audit row carries it (required)")
	permitFile := fs.String("permit", "", "Owner execution permit file; required for a bounded Neon write")
	dsnFile := fs.String("dsn-file", "", "file holding the write-target DSN, read into memory only")
	priorUsageFile := fs.String("prior-usage", "", "usage record of an earlier attempt of the SAME run and window")
	usageOut := fs.String("usage-out", "", "OPTIONAL non-authoritative copy of this run's usage record")
	journalDir := fs.String("journal-dir", "", "owner-only durable run journal directory (REQUIRED for execute/replay)")
	out := fs.String("out", "", "write the sanitized JSON report here (0600, refuses to overwrite)")
	klineLimit := fs.Int("kline-limit", 0, "rows per kline request (endpoint maximum applies)")
	oiLimit := fs.Int("oi-limit", 0, "rows per open-interest request; NEVER inherited from the kline limit")
	// Parse errors are reported as a vetted class: the offending value is
	// never echoed back (review finding BR-09).
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return market.Safef("invalid bounded-backfill invocation: %s", market.SafeFlagError(err))
	}
	// RETIRED PATH (Owner decision, SIMPLE-REST/r1): the bounded execute and
	// replay lifecycle is cancelled. It fails closed HERE, before any
	// configuration read, any secret read, any network call and any database
	// connection. There is deliberately no force or legacy flag.
	//
	// Its plan mode stays available because it is purely offline arithmetic.
	// Nothing about the old contract is claimed to be fixed: its review
	// findings remain open and historical, and the reviewed source is frozen
	// in the Developer archive manifest recorded in the r1 report.
	//
	// The supplied mode is NEVER echoed: an unknown mode renders one fixed,
	// vetted error class, so untrusted argv text cannot reach the operator's
	// terminal through this path (review finding SRT-08).
	if market.RunnerMode(*mode) != market.ModePlan {
		class := "execute/replay"
		switch market.RunnerMode(*mode) {
		case market.ModeExecute:
			class = "execute"
		case market.ModeReplay:
			class = "replay"
		default:
			class = "an unrecognized mode"
		}
		return market.Safef("bounded-backfill %s is RETIRED by Owner decision; use `simple-backfill` instead "+
			"(the bounded permit/journal/replay contract was cancelled, and its review findings remain open). "+
			"Only -mode plan remains, as offline arithmetic.", class)
	}
	if strings.TrimSpace(*from) == "" || strings.TrimSpace(*to) == "" {
		return market.Safef("-from and -to are required: a bounded run has no rolling default window")
	}
	if strings.TrimSpace(*runID) == "" {
		return market.Safef("-run-id is required")
	}

	// ONE read: the bytes that are parsed are the bytes that are hashed
	// (review finding BR-03).
	cfg, _, configSHA, err := market.LoadFuturesConfigBytes(*configPath)
	if err != nil {
		return err
	}
	window, err := market.ParseFixedWindow(*from, *to)
	if err != nil {
		return err
	}

	rep := boundedReport{
		Tool: "qtrs-market bounded-backfill", Subtask: "QTRS-P4-001/BOUNDED-RUNNER/r1",
		Mode: *mode, RunID: *runID, ConfigPath: cfg.Path, ConfigSHA256: configSHA,
		WindowStartUTC: window.Start.Format(time.RFC3339), WindowEndExclUTC: window.EndExclusive.Format(time.RFC3339),
		IsCompleteUTCDay: window.IsCompleteUTCDay(),
		EndpointLimits:   map[string]int{},
		EndpointTable:    market.EndpointTable(),
		Outcome:          "FAIL",
		Notes: []string{
			"The window is fixed and Owner-chosen: there is no rolling now-minus-days default here.",
			"Endpoint weights in this report are recorded from documentation and are NOT verified by a live fetch in this round; unverified rows are pre-charged at their highest tier.",
			"A configuration file cannot authorize a Neon write: only an Owner execution permit can, and it must match this configuration hash, window and target.",
		},
	}

	var permit *market.ExecutionPermit
	if strings.TrimSpace(*permitFile) != "" {
		permit, err = market.LoadPermit(*permitFile)
		if err != nil {
			return err
		}
		rep.PermitPresent = true
		rep.PermitApproval = permit.ApprovalID
		rep.TargetFingerprint = permit.TargetFingerprint
	}

	var prior *market.Usage
	if strings.TrimSpace(*priorUsageFile) != "" {
		raw, err := os.ReadFile(filepath.Clean(*priorUsageFile))
		if err != nil {
			return errors.New("prior usage file unreadable")
		}
		var u market.Usage
		if err := json.Unmarshal(raw, &u); err != nil {
			return errors.New("prior usage file is not a usage record")
		}
		prior = &u
	}

	// Default ceilings, sized to be FEASIBLE for one complete UTC day
	// (review finding BR-08). A 1000-row kline batch reserves 1000 data rows
	// plus 3 fixed metadata rows, and statements are now charged individually,
	// so the query ceiling must cover roughly four statements per row plus
	// overhead across every batch. These are ceilings, not predictions, and
	// the Owner permit overrides them.
	budget := market.Budget{
		LogicalCalls: 64, HTTPAttempts: 128, Retries: 16, ReservedWeight: 600,
		WallClock: 15 * time.Minute, ConnectTimeout: 15 * time.Second, StatementTimeout: 30 * time.Second,
		DataRows: 6000, RevisionRows: 500, MetadataRows: 6000, Queries: 60000, MaxBatchRows: 3200,
		RelationGrowthBytes: 64 << 20, BytesPerDataRow: 420, BytesPerMetadataRow: 300,
	}
	if permit != nil {
		budget = permit.Budget
	}

	runnerCfg := market.RunnerConfig{
		Mode: market.RunnerMode(*mode), Window: window, RunID: *runID,
		Cfg: cfg, Budget: budget, PriorUsage: prior, Permit: permit,
		JournalDir: *journalDir,
		KlineLimit: *klineLimit, OpenInterestLimit: *oiLimit,
	}
	rep.JournalDir = *journalDir

	if market.RunnerMode(*mode) == market.ModePlan {
		runner, err := market.NewBoundedRunner(runnerCfg)
		if err != nil {
			return err
		}
		res := runner.Plan()
		rep.Result = &res
		rep.Estimate = runner.EstimateRows()
		rep.EndpointLimits["klines"] = cfg.Backfill.BatchLimit
		rep.Outcome = "PLAN_ONLY"
		return emitJSON(rep, *out)
	}

	// Execute or replay: a write target AND a durable journal are required.
	if strings.TrimSpace(*dsnFile) == "" {
		rep.Outcome = "REFUSED_NO_TARGET"
		_ = emitJSON(rep, *out)
		return market.Safef("execute/replay needs -dsn-file; refusing to guess a target")
	}
	if strings.TrimSpace(*journalDir) == "" {
		rep.Outcome = "REFUSED_NO_JOURNAL"
		_ = emitJSON(rep, *out)
		return market.Safef("execute/replay needs -journal-dir: usage must be durable before any work")
	}
	dsn, err := readSecretFile(*dsnFile)
	if err != nil {
		return err
	}

	// ---- every static check happens HERE, before any connection ----
	if permit != nil {
		if aerr := permit.Authorize(time.Now(), configSHA, window, permit.TargetFingerprint); aerr != nil {
			rep.Outcome = "REFUSED_PERMIT_STATIC"
			rep.WriteRefusal = market.SafeErrorMessage(aerr)
			_ = emitJSON(rep, *out)
			return aerr
		}
		fp, perr := market.PrevalidateBoundedTarget(dsn, permit)
		rep.TargetFingerprint = fp
		if perr != nil {
			rep.Outcome = "REFUSED_TARGET_STATIC"
			rep.WriteRefusal = market.SafeErrorMessage(perr)
			_ = emitJSON(rep, *out)
			return perr
		}
	}

	var pool *pgxpool.Pool
	if permit != nil {
		// Bounded pool: permit, configuration hash, window, expiry and budget
		// are validated inside, and the connect/statement bounds are in force
		// before the first operation.
		pool, err = market.OpenBoundedPool(ctx, dsn, budget, permit, configSHA, window, time.Now())
	} else {
		pool, err = storage.OpenPool(ctx, dsn)
	}
	if err != nil {
		rep.Outcome = "REFUSED_TARGET_OPEN"
		rep.WriteRefusal = market.SafeErrorMessage(err)
		_ = emitJSON(rep, *out)
		return errors.New(market.SafeErrorMessage(err))
	}
	defer pool.Close()

	store := market.NewStore(pool, market.StoreOptions{
		WritesEnabled:    cfg.Storage.WritesEnabled,
		ApprovedIdentity: os.Getenv("QTRS_TEST_DB_APPROVED_IDENTITY"),
		Permit:           permit,
		ConfigSHA256:     configSHA,
		Window:           window,
	})
	rep.TargetClass = string(store.TargetClass())

	client, err := market.NewPublicClientFromConfig(cfg)
	if err != nil {
		return err
	}
	runnerCfg.Client = client
	runnerCfg.Sink = store
	runner, err := market.NewBoundedRunner(runnerCfg)
	if err != nil {
		return err
	}
	// The authoritative ledger is attached to the Store, so EVERY write and
	// every issued statement is charged against the approved allowance.
	store.SetLedger(runner.Ledger())
	completed := false
	defer func() {
		// Always from a defer, never an exit path: journal close/release and
		// the exclusive lock release happen on every path.
		if ferr := runner.Finish(completed); ferr != nil {
			fmt.Fprintln(os.Stderr, "journal finish:", market.SafeErrorMessage(ferr))
		}
		if rerr := store.ReleaseBounded(context.Background()); rerr != nil {
			fmt.Fprintln(os.Stderr, "release bounded lock:", market.SafeErrorMessage(rerr))
		}
	}()
	res, runErr := runner.Run(ctx)
	completed = runErr == nil && res.Outcome == "COMPLETED"
	rep.Result = &res
	rep.Estimate = runner.EstimateRows()
	if u := runner.Usage(); u != nil && strings.TrimSpace(*usageOut) != "" {
		if body, err := json.MarshalIndent(u, "", "  "); err == nil {
			if fh, ferr := os.OpenFile(*usageOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600); ferr == nil {
				_, _ = fh.Write(append(body, '\n'))
				_ = fh.Close()
			}
		}
	}
	rep.Outcome = res.Outcome
	rep.JournalPath = res.JournalPath
	rep.Notes = append(rep.Notes,
		"The durable journal is the authority for usage; -usage-out is an optional, non-authoritative copy.",
		"Every error field in this report is a vetted class, SQLSTATE or package sentinel.")
	if err := emitJSON(rep, *out); err != nil {
		return err
	}
	if runErr != nil {
		return errors.New(market.SafeErrorMessage(runErr))
	}
	return nil
}

// ---- simple-backfill ----
//
// The REPLACEMENT bounded-window command (subtask QTRS-P4-001/SIMPLE-REST/r1).
//
// Default behaviour is an OFFLINE PLAN: it reads one configuration file, hashes
// those exact bytes, validates the whole invocation and prints the arithmetic.
// It opens no socket and touches no database.
//
// -execute states OPERATOR INTENT. It is NOT evidence of Owner approval: the
// operational approval gate for real data writes stays entirely outside this
// tool, and this build is not used against Neon.

func runSimpleBackfill(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("simple-backfill", flag.ContinueOnError)
	configPath := fs.String("config", "configs/market_simple_backfill.example.yaml", "simple backfill configuration file")
	from := fs.String("from", "", "window start, RFC3339 UTC (required)")
	to := fs.String("to", "", "window end EXCLUSIVE, RFC3339 UTC (required)")
	execute := fs.Bool("execute", false, "operator intent to write; NOT Owner approval (default: offline plan only)")
	dsnFile := fs.String("dsn-file", "", "file holding the target DSN, read into memory only and never printed")
	venueBase := fs.String("venue-base", "", "LOOPBACK-ONLY venue stub base URL for acceptance tests; any non-loopback host is refused")
	out := fs.String("out", "", "write the sanitized JSON report here (0600, refuses to overwrite)")
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return market.Safef("invalid simple-backfill invocation: %s", market.SafeFlagError(err))
	}
	// ---- WHOLE-invocation validation, before anything else happens ----
	if strings.TrimSpace(*from) == "" || strings.TrimSpace(*to) == "" {
		return market.Safef("-from and -to are required: this command has no rolling default window")
	}
	if fs.NArg() > 0 {
		return market.Safef("unexpected positional argument: the whole invocation must be flags only")
	}
	if !*execute && strings.TrimSpace(*dsnFile) != "" {
		return market.Safef("-dsn-file was supplied without -execute: the default plan is offline and must not " +
			"read a target secret; re-run with -execute or drop -dsn-file")
	}
	// -venue-base is validated HERE, as part of the whole invocation, so an
	// invalid or non-loopback base is refused before any secret is read, any
	// socket is opened and any session is proven — in the offline plan too
	// (review finding SRT-08). A rejected base means zero database
	// connections and zero session proofs.
	if base := strings.TrimSpace(*venueBase); base != "" {
		if _, lerr := market.NewLoopbackVenueClient(base); lerr != nil {
			return lerr
		}
	}

	cfg, configSHA, err := market.LoadSimpleBackfillConfig(*configPath)
	if err != nil {
		return err
	}
	window, err := market.ParseFixedWindow(*from, *to)
	if err != nil {
		return err
	}
	engine, err := market.NewSimpleBackfill(cfg, window, nil)
	if err != nil {
		return err
	}

	rep := simpleReport(cfg, configSHA, window, *execute, engine)

	if !*execute {
		plan := engine.Plan()
		rep.Plan = &plan
		rep.Outcome = "PLAN_ONLY"
		rep.EndedUTC = time.Now().UTC().Format(time.RFC3339Nano)
		rep.Notes = append(rep.Notes,
			"OFFLINE PLAN: no socket was opened, no database was contacted and no secret was read.")
		return emitJSON(rep, *out)
	}

	// ---- execute: still every static check BEFORE any dial ----
	if strings.TrimSpace(*dsnFile) == "" {
		rep.Outcome = "REFUSED_NO_TARGET"
		_ = emitJSON(rep, *out)
		return market.Safef("-execute needs -dsn-file; refusing to guess or synthesize a target")
	}
	dsn, err := readSecretFile(*dsnFile)
	if err != nil {
		return err
	}
	facts, effectiveDSN, err := market.PrevalidateSimpleTarget(dsn, cfg)
	// The SUPPLIED identity is never echoed: only whether it matched the
	// allowlist that the configuration already states in the clear.
	rep.Session = map[string]string{
		"supplied_identity_matches_allowlist": fmt.Sprintf("%t", facts.MatchesAllowlist),
		"host_is_neon_direct_endpoint":        fmt.Sprintf("%t", facts.IsNeonDirect),
		"tls_verify_full_enforced":            fmt.Sprintf("%t", facts.TLSVerifyFull),
		"supplied_sslmode_class":              facts.SuppliedSSLModeCls,
	}
	if err != nil {
		rep.Outcome = "REFUSED_TARGET_STATIC"
		rep.StopCause = market.SafeErrorMessage(err)
		_ = emitJSON(rep, *out)
		return err
	}

	// The WHOLE-run context starts BEFORE the dial, so the connect attempt is
	// already inside the run's own bound.
	runCtx, cancelRun := context.WithTimeout(ctx, cfg.Limits.WholeRunTimeout)
	defer cancelRun()
	rep.Session["connect_bound"] = market.SimpleConnectBound(runCtx, cfg).String()

	conn, err := market.ConnectSimple(runCtx, effectiveDSN, cfg)
	if err != nil {
		rep.Outcome = "REFUSED_TARGET_OPEN"
		rep.StopCause = market.SafeErrorMessage(err)
		_ = emitJSON(rep, *out)
		return errors.New(market.SafeErrorMessage(err))
	}

	sess, err := market.ProveSession(runCtx, conn, cfg, market.MarketMigrationSHA256)
	if err != nil {
		// Cleanup runs on its own SHORT context even on this path.
		cctx, ccancel := context.WithTimeout(context.Background(), cfg.Limits.CleanupTimeout)
		_ = conn.Close(cctx)
		ccancel()
		rep.Outcome = "REFUSED_SESSION_PROOF"
		rep.StopCause = market.SafeErrorMessage(err)
		_ = emitJSON(rep, *out)
		return err
	}
	for k, v := range sess.Facts() {
		rep.Session[k] = v
	}

	var client market.VenueClient
	if strings.TrimSpace(*venueBase) != "" {
		lc, lerr := market.NewLoopbackVenueClient(*venueBase)
		if lerr != nil {
			rep.Cleanup = sess.Cleanup(cfg.Limits.CleanupTimeout)
			rep.Outcome = "REFUSED_VENUE_BASE"
			rep.StopCause = market.SafeErrorMessage(lerr)
			_ = emitJSON(rep, *out)
			return lerr
		}
		rep.Notes = append(rep.Notes, "venue reads came from a LOOPBACK stub, not from the public venue")
		client = lc
	} else {
		client = market.NewPublicClient()
	}
	engine.SetClient(client)
	engine.Instrument(runCtx)

	streams, runErr := engine.Execute(runCtx, sess)
	rep.Streams = streams
	rep.Totals = engine.Totals()
	rep.HTTP = engine.HTTPUsage()

	// Cleanup on a SEPARATE short context, so an expired run still rolls back,
	// unlocks and closes. Success is declared only AFTER reading its results,
	// and there is no os.Exit on this path that could bypass it.
	rep.Cleanup = sess.Cleanup(cfg.Limits.CleanupTimeout)
	rep.EndedUTC = time.Now().UTC().Format(time.RFC3339Nano)

	switch {
	case errors.Is(runErr, market.ErrUnknownCommitOutcome):
		rep.Outcome = "UNKNOWN_COMMIT_OUTCOME"
		rep.StopCause = market.SafeErrorMessage(runErr)
		rep.Unknowns = append(rep.Unknowns,
			"a commit acknowledgement was lost: whether that batch committed is UNKNOWN. The run stopped, any "+
				"partial data is RETAINED, and nothing was retried. Reconcile by re-running the SAME window.")
	case runErr != nil:
		rep.Outcome = "STOPPED: " + classify(runErr)
		rep.StopCause = market.SafeErrorMessage(runErr)
	case !market.CleanupOK(rep.Cleanup):
		rep.Outcome = "COMPLETED_WITH_CLEANUP_FAILURE"
		rep.StopCause = "the work finished but cleanup did not fully succeed"
	default:
		rep.Outcome = "COMPLETED"
	}
	if err := emitJSON(rep, *out); err != nil {
		return err
	}
	if runErr != nil {
		return errors.New(market.SafeErrorMessage(runErr))
	}
	if !market.CleanupOK(rep.Cleanup) {
		return market.Safef("cleanup did not fully succeed; this run is NOT reported as a clean success")
	}
	return nil
}

func simpleReport(cfg *market.SimpleBackfillConfig, configSHA string, window market.FixedWindow,
	execute bool, engine *market.SimpleBackfill) market.SimpleReport {
	mode := "offline-plan"
	if execute {
		mode = "execute"
	}
	return market.SimpleReport{
		Tool: "qtrs-market simple-backfill", Subtask: "QTRS-P4-001/SIMPLE-REST/r1", Mode: mode,
		ConfigPath: cfg.Path, ConfigSHA256: configSHA,
		WindowStart: window.Start.Format(time.RFC3339), WindowEndExcl: window.EndExclusive.Format(time.RFC3339),
		TargetAllowed: cfg.Fingerprint(), ExecuteRequested: execute,
		OwnerApprovalAssumption: "-execute is OPERATOR INTENT only. It is not evidence of Owner approval. The " +
			"operational approval gate for real market data writes stays outside this CLI, and the chosen day, " +
			"target identity and limits still need final Owner approval.",
		StartedUTC: time.Now().UTC().Format(time.RFC3339Nano),
		Limits:     engine.LimitsInForce(), Outcome: "FAIL",
		Notes: []string{
			"Limits are PER RUN and in memory only: no cross-run quota exists and nothing is promised about " +
				"cumulative cost or durability across manual invocations.",
			"A rerun is the SAME command with the SAME -from/-to. There is no replay mode and no run identity " +
				"lifecycle.",
			"Execution success does NOT mean source coverage is complete.",
		},
	}
}
