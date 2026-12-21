package market

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// PublicHost is the only host this client will contact. It is a constant, not
// configuration, and it is never the Demo host: Demo prices must never enter
// public market history.
const PublicHost = "fapi.binance.com"

// Public REST paths this client may request. Any other path is refused.
const (
	PathExchangeInfo     = "/fapi/v1/exchangeInfo"
	PathKlines           = "/fapi/v1/klines"
	PathMarkPriceKlines  = "/fapi/v1/markPriceKlines"
	PathFundingRate      = "/fapi/v1/fundingRate"
	PathOpenInterestHist = "/futures/data/openInterestHist"
)

var publicPathAllowlist = map[string]bool{
	PathExchangeInfo:     true,
	PathKlines:           true,
	PathMarkPriceKlines:  true,
	PathFundingRate:      true,
	PathOpenInterestHist: true,
}

// Client errors. Each one is a distinct class so a caller can stop the right
// path without probing alternatives or bypassing a limit.
var (
	ErrPathNotAllowed   = errors.New("market: request path is not on the public allowlist")
	ErrHostNotAllowed   = errors.New("market: request host is not the approved public host")
	ErrRedirectRefused  = errors.New("market: redirects are refused")
	ErrRateLimited      = errors.New("market: rate limit hit (HTTP 429)")
	ErrIPBanned         = errors.New("market: IP auto-ban in effect (HTTP 418)")
	ErrWAFBlocked       = errors.New("market: web application firewall block (HTTP 403)")
	ErrUnexpectedStatus = errors.New("market: unexpected HTTP status")
	// ErrWindowRejected means the venue refused the requested time window,
	// which is how it reports that history does not reach that far back.
	ErrWindowRejected   = errors.New("market: venue rejected the requested time window")
	ErrResponseTooLarge = errors.New("market: response exceeded the size cap")
	ErrVenuePayload     = errors.New("market: venue payload did not match the expected shape")
)

// VenueError is a non-200 venue response reduced to its status and the venue's
// own numeric error code. The raw body is never retained.
type VenueError struct {
	Status int
	Code   int64
	Path   string
}

func (e *VenueError) Error() string {
	return fmt.Sprintf("market: venue returned HTTP %d (code %d) for %s", e.Status, e.Code, e.Path)
}

// Is lets callers match the semantic classes that a status/code pair implies.
func (e *VenueError) Is(target error) bool {
	switch target {
	case ErrUnexpectedStatus:
		return true
	case ErrWindowRejected:
		// -1130 is the venue's "parameter is invalid" code, which is what it
		// returns for a startTime older than the retained history.
		return e.Status == http.StatusBadRequest && e.Code == -1130
	}
	return false
}

// PublicClient reads public USDⓈ-M futures market data.
//
// It holds no API key, no secret and no signing material: there is no field to
// put one in, so a signed or credentialed public request is impossible by
// construction rather than by review.
type PublicClient struct {
	trialDispatch func(string, string, url.Values) error
	hc            *http.Client

	// MaxBodyBytes caps every response body.
	MaxBodyBytes int64
	// MaxRetries bounds retries for retryable classes only (429 without a ban).
	MaxRetries int
	// MaxBackoff caps any single wait.
	MaxBackoff time.Duration

	// LastWeightHeaders records the most recent venue weight headers.
	LastWeightHeaders map[string]string
	// RequestCount counts actual HTTP requests issued.
	RequestCount int
	// Sleep is the wait function, overridable in tests.
	Sleep func(context.Context, time.Duration) error

	// --- bounded-run instrumentation hooks (review finding NMD-04) ---
	//
	// OnAttempt is called immediately BEFORE every transport attempt, with the
	// path, the requested limit, the attempt index and whether it is a retry.
	// Weight is charged here, not once per logical call, so a retry cannot be
	// issued on an exhausted weight budget (review finding BR-05). A non-nil
	// error aborts the request before it is issued.
	OnAttempt func(path string, limit int, attempt int, isRetry bool) error
	// OnWeightHeaders is called with the venue's weight headers after every
	// response, including error responses.
	OnWeightHeaders func(path string, headers map[string]string) error
	// RetryDelay, when set, decides the wait before a retry. It receives the
	// server's own hint (0 when absent) and the local backoff, and may refuse
	// by returning an error — which is how a hint longer than the remaining
	// deadline stops the run instead of retrying too early.
	RetryDelay func(path string, serverHint, localBackoff time.Duration) (time.Duration, error)

	// testBase, when set, replaces scheme+host so that tests can drive the
	// client against a local httptest server. It is never set in production
	// code paths; the production host stays a constant.
	testBase *url.URL
	// observedClock, when set, replaces the wall clock used to stamp
	// observations and decide finality. Only the loopback constructor sets it
	// (R3-06), so a fixed-clock loopback run judges finality on the same clock
	// as the runtime; production always uses the wall clock.
	observedClock func() time.Time
}

// observedNow is the instant an answer is observed at.
func (c *PublicClient) observedNow() time.Time {
	if c.observedClock != nil {
		return c.observedClock().UTC()
	}
	return time.Now().UTC()
}

// NewPublicClient builds a bounded, redirect-refusing public client.
func NewPublicClient() *PublicClient {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	return &PublicClient{
		hc: &http.Client{
			Transport: tr,
			Timeout:   25 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return ErrRedirectRefused
			},
		},
		MaxBodyBytes:      16 << 20,
		MaxRetries:        2,
		MaxBackoff:        10 * time.Second,
		LastWeightHeaders: map[string]string{},
		Sleep:             sleepCtx,
	}
}

// newPublicClientForTestBase builds a client aimed at a LOOPBACK test server.
//
// It is unexported on purpose (review finding D-8): production code has no way
// to redirect this client away from the pinned public host. Only the in-package
// test helper in export_test.go can reach it, and even then the replacement
// host must be loopback — a non-loopback override is refused outright, so this
// seam cannot be turned into a proxy or a credential-leaking redirect.
func newPublicClientForTestBase(base string) (*PublicClient, error) {
	u, err := url.Parse(base)
	if err != nil {
		return nil, err
	}
	if !isLoopbackHost(u.Hostname()) {
		return nil, fmt.Errorf("%w: test base must be loopback", ErrHostNotAllowed)
	}
	c := NewPublicClient()
	c.testBase = u
	return c, nil
}

// NewPublicClientFromConfig applies the shipped limits to the client, so the
// configured timeout, body cap, retry budget and backoff ceiling are the ones
// actually in force instead of decorative values.
func NewPublicClientFromConfig(cfg *FuturesConfig) (*PublicClient, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: configuration is required", ErrConfigInvalid)
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	c := NewPublicClient()
	c.hc.Timeout = cfg.Limits.HTTPTimeout
	c.MaxBodyBytes = cfg.Limits.MaxResponseBytes
	c.MaxRetries = cfg.Limits.MaxRetries
	c.MaxBackoff = cfg.Limits.MaxBackoff
	return c, nil
}

// WeightHeaders returns a copy of the venue rate headers last observed.
func (c *PublicClient) WeightHeaders() map[string]string {
	out := make(map[string]string, len(c.LastWeightHeaders))
	for k, v := range c.LastWeightHeaders {
		out[k] = v
	}
	return out
}

// Requests returns the number of HTTP requests this client has issued.
func (c *PublicClient) Requests() int { return c.RequestCount }

func isLoopbackHost(host string) bool {
	switch strings.ToLower(strings.TrimSpace(host)) {
	case "127.0.0.1", "::1", "localhost":
		return true
	}
	return false
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

func (c *PublicClient) endpoint(path string, q url.Values) (string, error) {
	if !publicPathAllowlist[path] {
		return "", fmt.Errorf("%w: %s", ErrPathNotAllowed, path)
	}
	u := url.URL{Scheme: "https", Host: PublicHost, Path: path, RawQuery: q.Encode()}
	if c.testBase != nil {
		u.Scheme = c.testBase.Scheme
		u.Host = c.testBase.Host
		// Re-checked here as well as at construction: the only accepted
		// substitute for the pinned public host is a loopback test server.
		if !isLoopbackHost(u.Hostname()) {
			return "", ErrHostNotAllowed
		}
		return u.String(), nil
	}
	if u.Hostname() != PublicHost {
		return "", ErrHostNotAllowed
	}
	return u.String(), nil
}

// get performs one bounded public GET with no credential of any kind.
func (c *PublicClient) get(ctx context.Context, path string, q url.Values) ([]byte, error) {
	// The requested limit is the one the venue will price this call at.
	limit := 0
	if raw := q.Get("limit"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil {
			limit = n
		}
	}
	endpoint, err := c.endpoint(path, q)
	if err != nil {
		return nil, err
	}
	attempt := 0
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
		if err != nil {
			return nil, err
		}
		// Explicit assertion: no credential headers on a public request.
		if err := AssertPublicNoCredential(SourceRESTPublic, req.Header.Get("X-MBX-APIKEY"), q.Get("signature")); err != nil {
			return nil, err
		}
		if c.OnAttempt != nil {
			if err := c.OnAttempt(path, limit, attempt, attempt > 0); err != nil {
				return nil, err
			}
		}
		c.RequestCount++
		if c.trialDispatch != nil {
			if e := c.trialDispatch("GET", path, q); e != nil {
				return nil, e
			}
		}
		resp, err := c.hc.Do(req)
		if err != nil {
			if errors.Is(err, ErrRedirectRefused) {
				return nil, ErrRedirectRefused
			}
			return nil, fmt.Errorf("market: public request failed (%s)", classifyTransport(err))
		}
		seen := map[string]string{}
		for k, v := range resp.Header {
			uk := strings.ToUpper(k)
			if strings.HasPrefix(uk, "X-MBX-USED-WEIGHT") || strings.HasPrefix(uk, "X-MBX-ORDER-COUNT") {
				joined := strings.Join(v, ",")
				c.LastWeightHeaders[uk] = joined
				seen[uk] = joined
			}
		}
		if c.OnWeightHeaders != nil {
			if err := c.OnWeightHeaders(path, seen); err != nil {
				_ = resp.Body.Close()
				return nil, err
			}
		}
		retryAfter := resp.Header.Get("Retry-After")
		body, rerr := io.ReadAll(io.LimitReader(resp.Body, c.MaxBodyBytes+1))
		_ = resp.Body.Close()
		if rerr != nil {
			return nil, fmt.Errorf("market: reading response failed")
		}
		if int64(len(body)) > c.MaxBodyBytes {
			return nil, ErrResponseTooLarge
		}

		switch resp.StatusCode {
		case http.StatusOK:
			return body, nil
		case http.StatusTooManyRequests:
			// Back off as obliged. Never bypass, never widen, and never
			// retry EARLIER than the server asked (review finding NMD-04).
			if attempt >= c.MaxRetries {
				return nil, ErrRateLimited
			}
			hint := parseRetryAfter(retryAfter)
			local := c.localBackoff(attempt)
			wait := local
			if hint > wait {
				wait = hint
			}
			if c.RetryDelay != nil {
				decided, err := c.RetryDelay(path, hint, local)
				if err != nil {
					return nil, err
				}
				wait = decided
			}
			if err := c.Sleep(ctx, wait); err != nil {
				return nil, err
			}
			attempt++
			continue
		case 418:
			// Auto-ban: stop immediately. Retrying would deepen the ban.
			return nil, ErrIPBanned
		case http.StatusForbidden:
			return nil, ErrWAFBlocked
		default:
			ve := &VenueError{Status: resp.StatusCode, Path: path}
			var payload struct {
				Code *int64 `json:"code"`
			}
			if json.Unmarshal(body, &payload) == nil && payload.Code != nil {
				ve.Code = *payload.Code
			}
			return nil, ve
		}
	}
}

// parseRetryAfter reads the server's requested delay in seconds. An absent or
// unparseable header yields 0.
func parseRetryAfter(retryAfter string) time.Duration {
	if strings.TrimSpace(retryAfter) == "" {
		return 0
	}
	secs, err := strconv.Atoi(strings.TrimSpace(retryAfter))
	if err != nil || secs < 0 {
		return 0
	}
	return time.Duration(secs) * time.Second
}

// localBackoff is the exponential local wait, capped by MaxBackoff. The cap
// applies ONLY to the local component: a longer server hint is never reduced
// to it.
func (c *PublicClient) localBackoff(attempt int) time.Duration {
	d := time.Duration(1<<uint(attempt)) * time.Second
	if d > c.MaxBackoff {
		return c.MaxBackoff
	}
	return d
}

// backoffFor is retained for the existing collector path: it honours a server
// hint in full and falls back to the capped local backoff.
func (c *PublicClient) backoffFor(attempt int, retryAfter string) time.Duration {
	if hint := parseRetryAfter(retryAfter); hint > 0 {
		return hint
	}
	return c.localBackoff(attempt)
}

func classifyTransport(err error) string {
	s := err.Error()
	switch {
	case strings.Contains(s, "context deadline exceeded"), strings.Contains(s, "timeout"):
		return "timeout"
	case strings.Contains(s, "x509"), strings.Contains(s, "certificate"):
		return "tls_verification_failed"
	case strings.Contains(s, "no such host"):
		return "dns_resolution_failed"
	case strings.Contains(s, "connection refused"):
		return "connection_refused"
	}
	return "transport_error"
}

// ---- exchangeInfo ----

// RateLimit is one venue-declared rate limit.
type RateLimit struct {
	Type        string `json:"rateLimitType"`
	Interval    string `json:"interval"`
	IntervalNum int    `json:"intervalNum"`
	Limit       int    `json:"limit"`
}

// SymbolFilters carries the authoritative tick/step/notional constraints.
type SymbolFilters struct {
	TickSize             string
	LotStepSize          string
	LotMinQty            string
	LotMaxQty            string
	MarketLotStepSize    string
	MarketLotMinQty      string
	MarketLotMaxQty      string
	MinNotional          string
	ReportedPricePrec    int
	ReportedQuantityPrec int
}

// ExchangeInfo is the subset of exchangeInfo this phase needs.
type ExchangeInfo struct {
	ObservedAt   time.Time
	RateLimits   []RateLimit
	Symbol       string
	ContractType string
	Status       string
	BaseAsset    string
	QuoteAsset   string
	MarginAsset  string
	OnboardDate  time.Time
	Filters      SymbolFilters
	PayloadSHA   string
}

// ExchangeInfo fetches public exchangeInfo and extracts the ACTIVE asset
// (symbol and contract type taken from the asset identity, never hardcoded).
func (c *PublicClient) ExchangeInfo(ctx context.Context) (ExchangeInfo, error) {
	body, err := c.get(ctx, PathExchangeInfo, url.Values{})
	if err != nil {
		return ExchangeInfo{}, err
	}
	var raw struct {
		RateLimits []RateLimit `json:"rateLimits"`
		Symbols    []struct {
			Symbol            string           `json:"symbol"`
			ContractType      string           `json:"contractType"`
			Status            string           `json:"status"`
			BaseAsset         string           `json:"baseAsset"`
			QuoteAsset        string           `json:"quoteAsset"`
			MarginAsset       string           `json:"marginAsset"`
			OnboardDate       int64            `json:"onboardDate"`
			PricePrecision    int              `json:"pricePrecision"`
			QuantityPrecision int              `json:"quantityPrecision"`
			Filters           []map[string]any `json:"filters"`
		} `json:"symbols"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return ExchangeInfo{}, fmt.Errorf("%w: exchangeInfo", ErrVenuePayload)
	}
	sum := sha256.Sum256(body)
	out := ExchangeInfo{
		ObservedAt: c.observedNow(),
		RateLimits: raw.RateLimits,
		PayloadSHA: hex.EncodeToString(sum[:]),
	}
	found := false
	for _, s := range raw.Symbols {
		if s.Symbol != ActiveSymbol() || s.ContractType != string(ActiveContractType()) {
			continue
		}
		found = true
		out.Symbol, out.ContractType, out.Status = s.Symbol, s.ContractType, s.Status
		out.BaseAsset, out.QuoteAsset, out.MarginAsset = s.BaseAsset, s.QuoteAsset, s.MarginAsset
		if s.OnboardDate > 0 {
			out.OnboardDate = time.UnixMilli(s.OnboardDate).UTC()
		}
		out.Filters.ReportedPricePrec = s.PricePrecision
		out.Filters.ReportedQuantityPrec = s.QuantityPrecision
		for _, f := range s.Filters {
			ft, _ := f["filterType"].(string)
			str := func(k string) string {
				if v, ok := f[k]; ok {
					return fmt.Sprintf("%v", v)
				}
				return ""
			}
			switch ft {
			case "PRICE_FILTER":
				out.Filters.TickSize = str("tickSize")
			case "LOT_SIZE":
				out.Filters.LotStepSize = str("stepSize")
				out.Filters.LotMinQty = str("minQty")
				out.Filters.LotMaxQty = str("maxQty")
			case "MARKET_LOT_SIZE":
				out.Filters.MarketLotStepSize = str("stepSize")
				out.Filters.MarketLotMinQty = str("minQty")
				out.Filters.MarketLotMaxQty = str("maxQty")
			case "MIN_NOTIONAL":
				out.Filters.MinNotional = str("notional")
			}
		}
	}
	if !found {
		return ExchangeInfo{}, fmt.Errorf("%w: %s %s absent from exchangeInfo",
			ErrVenuePayload, ActiveSymbol(), string(ActiveContractType()))
	}
	return out, nil
}

// ---- klines ----

func klineQuery(symbol, interval string, startMs, endMs int64, limit int) url.Values {
	q := url.Values{}
	q.Set("symbol", symbol)
	q.Set("interval", interval)
	if startMs > 0 {
		q.Set("startTime", strconv.FormatInt(startMs, 10))
	}
	if endMs > 0 {
		q.Set("endTime", strconv.FormatInt(endMs, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	return q
}

// bindRequest records the request provenance of a payload that carries no
// identity of its own. The host is the pinned constant, never a response
// value, and the symbol is the one this process actually asked for.
func bindRequest(path string, q url.Values, requestedAt time.Time, payloadSHA string) RequestBinding {
	return RequestBinding{
		Host:        PublicHost,
		Path:        path,
		Query:       q.Encode(),
		Symbol:      q.Get("symbol"),
		Interval:    q.Get("interval"),
		RequestedAt: requestedAt,
		PayloadSHA:  payloadSHA,
	}
}

// TradeKlines fetches native trade candles for the given bounded window.
func (c *PublicClient) TradeKlines(ctx context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]TradeCandle, error) {
	if err := ValidateLimit(PathKlines, limit); err != nil {
		return nil, err
	}
	if err := RequireSymbolInScope(ActiveSymbol()); err != nil {
		return nil, err
	}
	series, err := NewPublicSeries(SeriesKindTrade, tf.Code, SourceRESTPublic, nativeOrDerived(tf))
	if err != nil {
		return nil, err
	}
	query := klineQuery(ActiveSymbol(), tf.Code, startMs, endMs, limit)
	requestedAt := c.observedNow()
	body, err := c.get(ctx, PathKlines, query)
	if err != nil {
		return nil, err
	}
	rows, err := decodeKlineRows(body)
	if err != nil {
		return nil, err
	}
	observed := c.observedNow()
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	binding := bindRequest(PathKlines, query, requestedAt, sha)
	if err := binding.Validate(); err != nil {
		return nil, err
	}
	out := make([]TradeCandle, 0, len(rows))
	for _, r := range rows {
		openUTC, closeExcl, err := NormalizeBinanceClose(r.openMs, r.closeMs, tf)
		if err != nil {
			return nil, err
		}
		o, e1 := ParseDec(r.open)
		h, e2 := ParseDec(r.high)
		l, e3 := ParseDec(r.low)
		cl, e4 := ParseDec(r.close)
		vol, e5 := ParseNonNegativeDec(r.volume)
		qv, e6 := ParseNonNegativeDec(r.quoteVolume)
		tb, e7 := ParseNonNegativeDec(r.takerBuyBase)
		tq, e8 := ParseNonNegativeDec(r.takerBuyQuote)
		for _, e := range []error{e1, e2, e3, e4, e5, e6, e7, e8} {
			if e != nil {
				return nil, fmt.Errorf("%w: kline numeric: %v", ErrVenuePayload, e)
			}
		}
		candle := TradeCandle{
			Series: series, OpenTime: openUTC, CloseTimeExclusive: closeExcl,
			Open: o, High: h, Low: l, Close: cl,
			BaseVolume: vol, QuoteVolume: qv, TradeCount: r.trades,
			TakerBuyBase: tb, TakerBuyQuote: tq,
			IsFinal:          IsFinalized(closeExcl, observed),
			SourcePayloadSHA: sha,
			Temporal: Temporal{
				SourceEventTime: closeExcl,
				ObservedAt:      observed,
				IngestedAt:      observed,
				AvailabilityAt:  laterOf(closeExcl, observed),
			},
			Request: binding,
		}
		out = append(out, candle)
	}
	return out, nil
}

// MarkPriceKlines fetches native mark-price candles. The venue's volume-shaped
// fields are deliberately discarded: they are not traded volume.
func (c *PublicClient) MarkPriceKlines(ctx context.Context, tf Timeframe, startMs, endMs int64, limit int) ([]MarkCandle, error) {
	if err := ValidateLimit(PathMarkPriceKlines, limit); err != nil {
		return nil, err
	}
	series, err := NewPublicSeries(SeriesKindMark, tf.Code, SourceRESTPublic, nativeOrDerived(tf))
	if err != nil {
		return nil, err
	}
	query := klineQuery(ActiveSymbol(), tf.Code, startMs, endMs, limit)
	requestedAt := c.observedNow()
	body, err := c.get(ctx, PathMarkPriceKlines, query)
	if err != nil {
		return nil, err
	}
	rows, err := decodeKlineRows(body)
	if err != nil {
		return nil, err
	}
	observed := c.observedNow()
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	binding := bindRequest(PathMarkPriceKlines, query, requestedAt, sha)
	if err := binding.Validate(); err != nil {
		return nil, err
	}
	out := make([]MarkCandle, 0, len(rows))
	for _, r := range rows {
		openUTC, closeExcl, err := NormalizeBinanceClose(r.openMs, r.closeMs, tf)
		if err != nil {
			return nil, err
		}
		o, e1 := ParseDec(r.open)
		h, e2 := ParseDec(r.high)
		l, e3 := ParseDec(r.low)
		cl, e4 := ParseDec(r.close)
		for _, e := range []error{e1, e2, e3, e4} {
			if e != nil {
				return nil, fmt.Errorf("%w: mark kline numeric: %v", ErrVenuePayload, e)
			}
		}
		out = append(out, MarkCandle{
			Series: series, OpenTime: openUTC, CloseTimeExclusive: closeExcl,
			Open: o, High: h, Low: l, Close: cl,
			IsFinal:          IsFinalized(closeExcl, observed),
			SourcePayloadSHA: sha,
			Temporal: Temporal{
				SourceEventTime: closeExcl, ObservedAt: observed, IngestedAt: observed,
				AvailabilityAt: laterOf(closeExcl, observed),
			},
			Request: binding,
		})
	}
	return out, nil
}

// FundingRates fetches actual funding events in a bounded window.
func (c *PublicClient) FundingRates(ctx context.Context, startMs, endMs int64, limit int) ([]FundingEvent, error) {
	if err := ValidateLimit(PathFundingRate, limit); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("symbol", ActiveSymbol())
	if startMs > 0 {
		q.Set("startTime", strconv.FormatInt(startMs, 10))
	}
	if endMs > 0 {
		q.Set("endTime", strconv.FormatInt(endMs, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	body, err := c.get(ctx, PathFundingRate, q)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Symbol      string `json:"symbol"`
		FundingTime int64  `json:"fundingTime"`
		FundingRate string `json:"fundingRate"`
		MarkPrice   string `json:"markPrice"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: fundingRate", ErrVenuePayload)
	}
	observed := c.observedNow()
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	out := make([]FundingEvent, 0, len(raw))
	for _, r := range raw {
		// The payload carries a symbol, so identity is VERIFIED here, not
		// assigned: a row for any other symbol is a refusal.
		if r.Symbol != ActiveSymbol() {
			return nil, fmt.Errorf("%w: funding event for %q", ErrVenuePayload, r.Symbol)
		}
		rate, err := ParseDec(r.FundingRate)
		if err != nil {
			return nil, fmt.Errorf("%w: funding rate: %v", ErrVenuePayload, err)
		}
		ev := FundingEvent{
			Symbol: r.Symbol, MarketType: MarketTypeUSDMFutures, ContractType: ActiveContractType(),
			Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
			FundingTime: time.UnixMilli(r.FundingTime).UTC(),
			FundingRate: rate,
			// History from this endpoint is settled history, not a forecast.
			Settlement:       FundingSettled,
			SourcePayloadSHA: sha,
			Temporal: Temporal{
				SourceEventTime: time.UnixMilli(r.FundingTime).UTC(),
				ObservedAt:      observed, IngestedAt: observed,
				AvailabilityAt: laterOf(time.UnixMilli(r.FundingTime).UTC(), observed),
			},
		}
		if strings.TrimSpace(r.MarkPrice) != "" {
			if mp, err := ParseDec(r.MarkPrice); err == nil {
				ev.MarkPrice = &mp
			}
		}
		out = append(out, ev)
	}
	return ObserveFundingIntervals(out), nil
}

// OpenInterestHist fetches open-interest statistics for a bounded window.
// Binance publishes sumOpenInterest in base contracts and
// sumOpenInterestValue in quote USDT; both units are recorded explicitly.
func (c *PublicClient) OpenInterestHist(ctx context.Context, period string, startMs, endMs int64, limit int) ([]OpenInterestObservation, error) {
	// Open interest accepts a SMALLER maximum limit than klines; forwarding a
	// kline batch limit here is rejected locally (review finding NMD-04).
	if err := ValidateLimit(PathOpenInterestHist, limit); err != nil {
		return nil, err
	}
	q := url.Values{}
	q.Set("symbol", ActiveSymbol())
	q.Set("period", period)
	if startMs > 0 {
		q.Set("startTime", strconv.FormatInt(startMs, 10))
	}
	if endMs > 0 {
		q.Set("endTime", strconv.FormatInt(endMs, 10))
	}
	if limit > 0 {
		q.Set("limit", strconv.Itoa(limit))
	}
	body, err := c.get(ctx, PathOpenInterestHist, q)
	if err != nil {
		return nil, err
	}
	var raw []struct {
		Symbol               string `json:"symbol"`
		SumOpenInterest      string `json:"sumOpenInterest"`
		SumOpenInterestValue string `json:"sumOpenInterestValue"`
		Timestamp            int64  `json:"timestamp"`
	}
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: openInterestHist", ErrVenuePayload)
	}
	observed := c.observedNow()
	sum := sha256.Sum256(body)
	sha := hex.EncodeToString(sum[:])
	out := make([]OpenInterestObservation, 0, len(raw))
	for _, r := range raw {
		// D-03: the payload carries a symbol, so the row identity is VERIFIED
		// here. It used to be ASSIGNED from the allowed symbol without any
		// comparison, which made the binding story non-uniform.
		if r.Symbol != ActiveSymbol() {
			return nil, fmt.Errorf("%w: open interest row for %q", ErrVenuePayload, r.Symbol)
		}
		base, errB := ParseNonNegativeDec(r.SumOpenInterest)
		quote, errQ := ParseNonNegativeDec(r.SumOpenInterestValue)
		if errB != nil && errQ != nil {
			return nil, fmt.Errorf("%w: open interest numerics", ErrVenuePayload)
		}
		o := OpenInterestObservation{
			Symbol: r.Symbol, MarketType: MarketTypeUSDMFutures, ContractType: ActiveContractType(),
			Environment: EnvironmentProductionPublic, SourceKind: SourceRESTPublic,
			Period: period, ObservedEventAt: time.UnixMilli(r.Timestamp).UTC(),
			Unit:             OIUnitBaseContracts,
			SourcePayloadSHA: sha,
			Temporal: Temporal{
				SourceEventTime: time.UnixMilli(r.Timestamp).UTC(),
				ObservedAt:      observed, IngestedAt: observed,
				AvailabilityAt: laterOf(time.UnixMilli(r.Timestamp).UTC(), observed),
			},
		}
		if errB == nil {
			b := base
			o.OpenInterestBase = &b
		}
		if errQ == nil {
			qv := quote
			o.OpenInterestQuote = &qv
		}
		out = append(out, o)
	}
	return out, nil
}

type klineRow struct {
	openMs        int64
	open          string
	high          string
	low           string
	close         string
	volume        string
	closeMs       int64
	quoteVolume   string
	trades        int64
	takerBuyBase  string
	takerBuyQuote string
}

func decodeKlineRows(body []byte) ([]klineRow, error) {
	var raw []([]json.RawMessage)
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, fmt.Errorf("%w: kline array", ErrVenuePayload)
	}
	out := make([]klineRow, 0, len(raw))
	for _, cols := range raw {
		if len(cols) < 11 {
			return nil, fmt.Errorf("%w: kline row has %d columns", ErrVenuePayload, len(cols))
		}
		num := func(i int) (int64, error) {
			var v int64
			if err := json.Unmarshal(cols[i], &v); err != nil {
				return 0, err
			}
			return v, nil
		}
		str := func(i int) (string, error) {
			var s string
			if err := json.Unmarshal(cols[i], &s); err != nil {
				return "", err
			}
			return s, nil
		}
		openMs, e1 := num(0)
		o, e2 := str(1)
		h, e3 := str(2)
		l, e4 := str(3)
		c, e5 := str(4)
		v, e6 := str(5)
		closeMs, e7 := num(6)
		qv, e8 := str(7)
		trades, e9 := num(8)
		tb, e10 := str(9)
		tq, e11 := str(10)
		for _, e := range []error{e1, e2, e3, e4, e5, e6, e7, e8, e9, e10, e11} {
			if e != nil {
				return nil, fmt.Errorf("%w: kline column: %v", ErrVenuePayload, e)
			}
		}
		out = append(out, klineRow{openMs: openMs, open: o, high: h, low: l, close: c,
			volume: v, closeMs: closeMs, quoteVolume: qv, trades: trades,
			takerBuyBase: tb, takerBuyQuote: tq})
	}
	return out, nil
}

// nativeOrDerived records provenance for a venue fetch. Anything the venue
// itself returned is native at the timeframe it was requested at; "derived"
// is produced only by local aggregation.
func nativeOrDerived(Timeframe) Provenance { return ProvenanceNative }

func laterOf(a, b time.Time) time.Time {
	if a.After(b) {
		return a.UTC()
	}
	return b.UTC()
}

// SetTrialTransport attaches the attended, pre-dispatch quota check before use.
func (c *PublicClient) SetTrialTransport(t http.RoundTripper, check func(string, string, url.Values) error) {
	c.hc.Transport = t
	c.trialDispatch = check
}
