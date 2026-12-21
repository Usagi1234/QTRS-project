package market

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func testClient(t *testing.T, h http.Handler) (*PublicClient, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := newTestPublicClient(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	c.Sleep = func(context.Context, time.Duration) error { return nil } // no real waiting in tests
	return c, srv
}

func klineJSON(openMs int64, tf Timeframe, o, h, l, c, vol string) string {
	closeMs := openMs + tf.Duration.Milliseconds() - 1
	return fmt.Sprintf(`[%d,"%s","%s","%s","%s","%s",%d,"1000.5",7,"0.25","250.5","0"]`,
		openMs, o, h, l, c, vol, closeMs)
}

func TestPublicRequestsCarryNoCredentialHeader(t *testing.T) {
	var sawAuth, sawKey, sawSignature bool
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-MBX-APIKEY") != "" {
			sawKey = true
		}
		if r.Header.Get("Authorization") != "" {
			sawAuth = true
		}
		if r.URL.Query().Get("signature") != "" {
			sawSignature = true
		}
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "5")
		open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC).UnixMilli()
		fmt.Fprintf(w, "[%s]", klineJSON(open, TF1m, "100.0", "101.0", "99.0", "100.5", "0.5"))
	}))

	if _, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1); err != nil {
		t.Fatalf("TradeKlines: %v", err)
	}
	if sawKey || sawAuth || sawSignature {
		t.Fatalf("public request leaked a credential: key=%v auth=%v signature=%v", sawKey, sawAuth, sawSignature)
	}
	if got := c.LastWeightHeaders["X-MBX-USED-WEIGHT-1M"]; got != "5" {
		t.Fatalf("weight header not captured, got %q", got)
	}
}

func TestKlineParsingNormalizesCloseAndKeepsExactDecimals(t *testing.T) {
	open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "[%s]", klineJSON(open.UnixMilli(), TF1m, "61234.50", "61240.10", "61200.00", "61238.70", "0.001"))
	}))
	got, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("got %d candles", len(got))
	}
	bar := got[0]
	if !bar.OpenTime.Equal(open) {
		t.Fatalf("open = %s", bar.OpenTime)
	}
	if !bar.CloseTimeExclusive.Equal(open.Add(TF1m.Duration)) {
		t.Fatalf("exclusive close = %s, want %s", bar.CloseTimeExclusive, open.Add(TF1m.Duration))
	}
	if bar.Open.String() != "61234.50" || bar.BaseVolume.String() != "0.001" {
		t.Fatalf("decimals not preserved: open=%s vol=%s", bar.Open, bar.BaseVolume)
	}
	if bar.Series.SeriesKind != SeriesKindTrade || bar.Series.Environment != EnvironmentProductionPublic {
		t.Fatalf("unexpected identity: %+v", bar.Series)
	}
	if bar.Temporal.AvailabilityAt.Before(bar.CloseTimeExclusive) {
		t.Fatal("availability must not precede the window close")
	}
}

func TestMarkKlinesDiscardVenueVolumeFields(t *testing.T) {
	open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The venue sends a volume-shaped field; it is not traded volume.
		fmt.Fprintf(w, "[%s]", klineJSON(open.UnixMilli(), TF1m, "100.0", "101.0", "99.0", "100.5", "999999.0"))
	}))
	got, err := c.MarkPriceKlines(context.Background(), TF1m, 0, 0, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Series.SeriesKind != SeriesKindMark {
		t.Fatalf("unexpected mark result: %+v", got)
	}
	// MarkCandle has no volume field at all, so the bogus 999999 cannot be
	// stored or later mistaken for real volume.
}

func TestVenueCloseContractBreachIsRejected(t *testing.T) {
	open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// closeTime is exclusive here, which breaks the documented contract.
		fmt.Fprintf(w, `[[%d,"100.0","101.0","99.0","100.5","0.5",%d,"1000.5",7,"0.25","250.5","0"]]`,
			open.UnixMilli(), open.UnixMilli()+TF1m.Duration.Milliseconds())
	}))
	if _, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1); !errors.Is(err, ErrCloseMismatch) {
		t.Fatalf("a breached close contract must be rejected, got %v", err)
	}
}

func TestRateLimitBackoffIsBoundedThenSucceeds(t *testing.T) {
	calls := 0
	open := time.Date(2026, 12, 8, 3, 0, 0, 0, time.UTC)
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if calls == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		fmt.Fprintf(w, "[%s]", klineJSON(open.UnixMilli(), TF1m, "100.0", "101.0", "99.0", "100.5", "0.5"))
	}))
	got, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1)
	if err != nil {
		t.Fatalf("expected success after one bounded retry: %v", err)
	}
	if len(got) != 1 || calls != 2 {
		t.Fatalf("calls=%d candles=%d", calls, len(got))
	}
}

func TestRateLimitRetryBudgetIsFinite(t *testing.T) {
	calls := 0
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	c.MaxRetries = 2
	_, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("expected ErrRateLimited, got %v", err)
	}
	if calls != 3 { // initial + 2 retries
		t.Fatalf("retry budget not respected: %d calls", calls)
	}
}

func TestAutoBanAndWAFAreTerminalWithoutRetry(t *testing.T) {
	for _, tc := range []struct {
		status int
		want   error
	}{{418, ErrIPBanned}, {http.StatusForbidden, ErrWAFBlocked}} {
		calls := 0
		c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.WriteHeader(tc.status)
		}))
		_, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1)
		if !errors.Is(err, tc.want) {
			t.Fatalf("status %d: got %v, want %v", tc.status, err, tc.want)
		}
		if calls != 1 {
			t.Fatalf("status %d must not be retried, saw %d calls", tc.status, calls)
		}
		if !Terminal(err) {
			t.Fatalf("status %d must be classified terminal", tc.status)
		}
	}
}

func TestRedirectsAreRefused(t *testing.T) {
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "[]")
	}))
	defer target.Close()
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	_, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1)
	if !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("redirect must be refused, got %v", err)
	}
}

func TestResponseSizeCapEnforced(t *testing.T) {
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "["+strings.Repeat(" ", 4096)+"]")
	}))
	c.MaxBodyBytes = 128
	if _, err := c.TradeKlines(context.Background(), TF1m, 0, 0, 1); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("oversized response must be refused, got %v", err)
	}
}

// The exchangeInfo read must pick the ACTIVE asset's own contract and nothing
// else: a foreign symbol, a dated contract of the same symbol, and even the
// HISTORICAL asset's perpetual are all present in this payload and none of
// them may be selected.
func TestExchangeInfoRequiresTheActiveContractAndKeepsFilters(t *testing.T) {
	body := `{"rateLimits":[{"rateLimitType":"REQUEST_WEIGHT","interval":"MINUTE","intervalNum":1,"limit":2400}],
"symbols":[
 {"symbol":"SOLUSDT","contractType":"PERPETUAL","status":"TRADING","filters":[]},
 {"symbol":"BTCUSDT","contractType":"PERPETUAL","status":"TRADING","filters":[]},
 {"symbol":"XAUUSDT","contractType":"CURRENT_QUARTER","status":"TRADING","filters":[]},
 {"symbol":"XAUUSDT","contractType":"TRADIFI_PERPETUAL","status":"TRADING","baseAsset":"XAU","quoteAsset":"USDT",
  "marginAsset":"USDT","onboardDate":1569398400000,"pricePrecision":2,"quantityPrecision":3,
  "filters":[{"filterType":"PRICE_FILTER","tickSize":"0.10"},
             {"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001","maxQty":"1000"},
             {"filterType":"MARKET_LOT_SIZE","stepSize":"0.001","minQty":"0.001","maxQty":"120"},
             {"filterType":"MIN_NOTIONAL","notional":"100"}]}]}`
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, body)
	}))
	info, err := c.ExchangeInfo(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if info.Symbol != "XAUUSDT" || info.ContractType != "TRADIFI_PERPETUAL" {
		t.Fatalf("picked the wrong contract: %s %s", info.Symbol, info.ContractType)
	}
	if info.Filters.TickSize != "0.10" || info.Filters.LotStepSize != "0.001" ||
		info.Filters.MarketLotMaxQty != "120" || info.Filters.MinNotional != "100" {
		t.Fatalf("filters not captured: %+v", info.Filters)
	}
	if info.Filters.ReportedPricePrec != 2 || info.Filters.ReportedQuantityPrec != 3 {
		t.Fatalf("reported precision not captured: %+v", info.Filters)
	}
	// Precision must be kept separate from tick/step, never substituted.
	if info.Filters.TickSize == fmt.Sprint(info.Filters.ReportedPricePrec) {
		t.Fatal("tick size must not be derived from reported precision")
	}
	if len(info.RateLimits) != 1 || info.RateLimits[0].Limit != 2400 {
		t.Fatalf("public rate limits not captured: %+v", info.RateLimits)
	}

	// A payload carrying only the HISTORICAL asset is still an ABSENT active
	// contract: there is no fallback to BTCUSDT.
	missing := `{"rateLimits":[],"symbols":[{"symbol":"BTCUSDT","contractType":"PERPETUAL","filters":[]}]}`
	c2, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, missing)
	}))
	if _, err := c2.ExchangeInfo(context.Background()); !errors.Is(err, ErrVenuePayload) {
		t.Fatalf("an absent active contract must be an error, got %v", err)
	}
}

func TestFundingAndOpenInterestStayInScopeWithUnits(t *testing.T) {
	ft := time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC)
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "fundingRate"):
			fmt.Fprintf(w, `[{"symbol":"XAUUSDT","fundingTime":%d,"fundingRate":"0.00010000","markPrice":"61000.50"},
{"symbol":"XAUUSDT","fundingTime":%d,"fundingRate":"-0.00005000","markPrice":"61200.50"}]`,
				ft.UnixMilli(), ft.Add(4*time.Hour).UnixMilli())
		default:
			fmt.Fprintf(w, `[{"symbol":"XAUUSDT","sumOpenInterest":"81234.567","sumOpenInterestValue":"5000000000.25","timestamp":%d}]`,
				ft.UnixMilli())
		}
	}))

	events, err := c.FundingRates(context.Background(), 0, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[0].Settlement != FundingSettled {
		t.Fatalf("unexpected funding events: %+v", events)
	}
	if events[1].IntervalSincePreviousSeconds == nil || *events[1].IntervalSincePreviousSeconds != 4*3600 {
		t.Fatal("funding interval must be observed from the data, not assumed")
	}
	if events[0].FundingRate.String() != "0.00010000" {
		t.Fatalf("funding rate text form lost: %s", events[0].FundingRate)
	}

	obs, err := c.OpenInterestHist(context.Background(), "5m", 0, 0, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(obs) != 1 {
		t.Fatalf("got %d observations", len(obs))
	}
	if obs[0].Unit != OIUnitBaseContracts {
		t.Fatalf("unit must be explicit, got %q", obs[0].Unit)
	}
	if obs[0].OpenInterestBase == nil || obs[0].OpenInterestBase.String() != "81234.567" {
		t.Fatalf("base open interest lost: %+v", obs[0].OpenInterestBase)
	}
	if obs[0].OpenInterestQuote == nil || obs[0].OpenInterestQuote.String() != "5000000000.25" {
		t.Fatalf("quote open interest lost: %+v", obs[0].OpenInterestQuote)
	}

	wrong, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, `[{"symbol":"SOLUSDT","fundingTime":%d,"fundingRate":"0.0001"}]`, ft.UnixMilli())
	}))
	if _, err := wrong.FundingRates(context.Background(), 0, 0, 10); !errors.Is(err, ErrVenuePayload) {
		t.Fatalf("an out-of-scope symbol in the payload must be rejected, got %v", err)
	}
}

func TestOnlyAllowlistedPathsAreReachable(t *testing.T) {
	c := NewPublicClient()
	if _, err := c.endpoint("/fapi/v1/order", nil); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("an order path must be unreachable, got %v", err)
	}
	if _, err := c.endpoint("/fapi/v3/account", nil); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("an account path must be unreachable, got %v", err)
	}
	for _, p := range []string{PathExchangeInfo, PathKlines, PathMarkPriceKlines, PathFundingRate, PathOpenInterestHist} {
		got, err := c.endpoint(p, nil)
		if err != nil {
			t.Fatalf("allowlisted path %s rejected: %v", p, err)
		}
		if !strings.HasPrefix(got, "https://"+PublicHost) {
			t.Fatalf("endpoint %s resolved to %s, which is not the approved public host", p, got)
		}
		if strings.Contains(got, "demo-") {
			t.Fatalf("endpoint %s resolved to a Demo host", p)
		}
	}
}

func TestXAURequestAndResponseIdentity(t *testing.T) {
	c, _ := testClient(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("symbol") != "XAUUSDT" {
			t.Errorf("wrong request %s", r.URL.Path)
		}
		if r.URL.Path == PathKlines || r.URL.Path == PathMarkPriceKlines {
			fmt.Fprint(w, "[]")
			return
		}
		fmt.Fprint(w, `[{"symbol":"BTCUSDT","fundingRate":"0.0001","fundingTime":1700000000000,"timestamp":1700000000000,"sumOpenInterest":"10","sumOpenInterestValue":"1000"}]`)
	}))
	ctx := context.Background()
	if _, e := c.TradeKlines(ctx, TF1m, 0, 0, 1); e != nil {
		t.Fatal(e)
	}
	if _, e := c.MarkPriceKlines(ctx, TF1m, 0, 0, 1); e != nil {
		t.Fatal(e)
	}
	if _, e := c.FundingRates(ctx, 0, 0, 1); e == nil {
		t.Fatal("foreign funding")
	}
	if _, e := c.OpenInterestHist(ctx, "5m", 0, 0, 1); e == nil {
		t.Fatal("foreign OI")
	}
}
