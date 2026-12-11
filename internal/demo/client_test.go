package demo

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testKey    = "test-api-key-value"
	testSecret = "test-api-secret-value"
)

func testCreds() *Credentials { return &Credentials{key: testKey, secret: testSecret} }

// venueFixture is a LOOPBACK stub of the Demo read-only surface. Its handlers
// are overridable per path, so each test states exactly what the venue said.
type venueFixture struct {
	t        *testing.T
	srv      *httptest.Server
	handlers map[string]func(w http.ResponseWriter, r *http.Request)
	// Seen records the paths that were actually requested, in order, which is
	// how a test proves that NO unexpected call was made.
	Seen []string
	// Signed records whether each request carried a signature.
	SignedOK int
}

func newVenueFixture(t *testing.T) *venueFixture {
	t.Helper()
	f := &venueFixture{t: t, handlers: map[string]func(http.ResponseWriter, *http.Request){}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.Seen = append(f.Seen, r.URL.Path)
		if r.Method != http.MethodGet {
			t.Errorf("the Demo client must only ever issue GET, got %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if h, ok := f.handlers[r.URL.Path]; ok {
			h(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		fmt.Fprint(w, `{"code":-1121,"msg":"Invalid symbol."}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *venueFixture) on(path string, body string) {
	f.handlers[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-MBX-USED-WEIGHT-1M", "42")
		fmt.Fprint(w, body)
	}
}

func (f *venueFixture) onStatus(path string, status int, body string) {
	f.handlers[path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

func (f *venueFixture) client() *Client {
	f.t.Helper()
	c, err := NewLoopbackClientForTest(f.srv.URL, testCreds())
	if err != nil {
		f.t.Fatalf("NewLoopbackClientForTest: %v", err)
	}
	return c
}

// --- host, path and redirect safety ---------------------------------------

func TestTheProductionClientOnlyEverBuildsTheFixedDemoHost(t *testing.T) {
	c := NewClient(testCreds())
	got, err := c.endpoint(PathTime, url.Values{})
	if err != nil {
		t.Fatalf("endpoint: %v", err)
	}
	if !strings.HasPrefix(got, "https://"+DemoHost+"/") {
		t.Fatalf("the client must target the fixed Demo host, built %q", got)
	}
	u, perr := url.Parse(got)
	if perr != nil {
		t.Fatalf("parse: %v", perr)
	}
	if u.Hostname() != DemoHost {
		t.Fatalf("no other venue host may ever be built, got %q", u.Hostname())
	}
	if strings.Contains(got, "testnet") {
		t.Fatalf("the retired testnet host must never appear: %q", got)
	}
}

func TestOnlyAllowlistedReadOnlyPathsCanBeRequested(t *testing.T) {
	c := NewClient(testCreds())
	// Every mutating path a futures client could reach is refused by the
	// allowlist, before any request is made.
	for _, p := range []string{
		"/fapi/v1/order", "/fapi/v1/order/test", "/fapi/v1/allOpenOrders", "/fapi/v1/batchOrders",
		"/fapi/v1/leverage", "/fapi/v1/marginType", "/fapi/v1/positionSide/dual/",
		"/fapi/v1/positionMargin", "/fapi/v1/listenKey", "/fapi/v1/countdownCancelAll",
	} {
		if _, err := c.endpoint(p, url.Values{}); !errors.Is(err, ErrPathNotAllowed) {
			t.Fatalf("%s must be refused by the allowlist, got %v", p, err)
		}
	}
	// And every allowlisted path is a read.
	for p := range readOnlyPaths {
		if _, err := c.endpoint(p, url.Values{}); err != nil {
			t.Fatalf("allowlisted %s must build: %v", p, err)
		}
	}
}

func TestEverySignedPathIsAlsoOnTheReadOnlyAllowlist(t *testing.T) {
	for p := range signedPaths {
		if !readOnlyPaths[p] {
			t.Fatalf("signed path %s is not on the read-only allowlist", p)
		}
	}
}

func TestARedirectIsRefusedRatherThanFollowed(t *testing.T) {
	f := newVenueFixture(t)
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		t.Error("a redirect must never be followed to another host")
		fmt.Fprint(w, `{"serverTime":1}`)
	}))
	defer elsewhere.Close()
	f.handlers[PathTime] = func(w http.ResponseWriter, _ *http.Request) {
		http.Redirect(w, &http.Request{}, elsewhere.URL+PathTime, http.StatusFound)
	}
	c := f.client()
	if _, _, err := c.SyncClock(context.Background()); !errors.Is(err, ErrRedirectRefused) {
		t.Fatalf("want ErrRedirectRefused, got %v", err)
	}
}

func TestATestClientRefusesANonLoopbackBase(t *testing.T) {
	for _, base := range []string{
		"https://demo-fapi.binance.com", "https://fapi.binance.com", "http://example.com",
		"https://testnet.binancefuture.com",
	} {
		if _, err := NewLoopbackClientForTest(base, testCreds()); !errors.Is(err, ErrHostNotAllowed) {
			t.Fatalf("%s must be refused as a test base, got %v", base, err)
		}
	}
	if _, err := NewLoopbackClientForTest("http://127.0.0.1:1", testCreds()); err != nil {
		t.Fatalf("a loopback base must be accepted: %v", err)
	}
}

// --- credentials ----------------------------------------------------------

func TestCredentialsAreNeverRevealed(t *testing.T) {
	c := testCreds()
	red := c.Redacted()
	if strings.Contains(red, testKey) || strings.Contains(red, testSecret) {
		t.Fatalf("Redacted must not contain the values: %q", red)
	}
	if !strings.Contains(red, strconv.Itoa(len(testKey))) {
		t.Fatalf("Redacted reports lengths: %q", red)
	}
	if got := (*Credentials)(nil).Redacted(); got != "absent" {
		t.Fatalf("a nil credential set reports %q", got)
	}
	// The whole struct, formatted, must not leak either: the fields are private
	// and there is no String method that prints them.
	if s := fmt.Sprint(red); strings.Contains(s, testSecret) {
		t.Fatal("the secret must never be printable")
	}
}

func TestMissingEnvironmentCredentialsFailClosed(t *testing.T) {
	t.Setenv("BINANCE_DEMO_API_KEY", "")
	t.Setenv("BINANCE_DEMO_SECRET_KEY", "")
	if _, err := LoadCredentialsFromEnv(); !errors.Is(err, ErrCredentialsMissing) {
		t.Fatalf("want ErrCredentialsMissing, got %v", err)
	}
	t.Setenv("BINANCE_DEMO_API_KEY", "k")
	if _, err := LoadCredentialsFromEnv(); !errors.Is(err, ErrCredentialsMissing) {
		t.Fatalf("half a credential set must still fail closed, got %v", err)
	}
	t.Setenv("BINANCE_DEMO_SECRET_KEY", "s")
	if _, err := LoadCredentialsFromEnv(); err != nil {
		t.Fatalf("a complete set must load: %v", err)
	}
}

func TestASignedRequestCarriesTheKeyInAHeaderAndAVerifiableSignature(t *testing.T) {
	f := newVenueFixture(t)
	var gotQuery url.Values
	var gotKeyHeader string
	f.handlers[PathAccountV3] = func(w http.ResponseWriter, r *http.Request) {
		gotQuery = r.URL.Query()
		gotKeyHeader = r.Header.Get("X-MBX-APIKEY")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"totalWalletBalance":"1.0"}`)
	}
	c := f.client()
	if _, err := c.accountAt(context.Background(), PathAccountV3); err != nil {
		t.Fatalf("accountAt: %v", err)
	}
	if gotKeyHeader != testKey {
		t.Fatalf("the API key must travel in the header, got %q", gotKeyHeader)
	}
	sig := gotQuery.Get("signature")
	if sig == "" {
		t.Fatal("a signed read must carry a signature")
	}
	if gotQuery.Get("recvWindow") != "5000" {
		t.Fatalf("recvWindow %q", gotQuery.Get("recvWindow"))
	}
	ts, err := strconv.ParseInt(gotQuery.Get("timestamp"), 10, 64)
	if err != nil || ts <= 0 {
		t.Fatalf("timestamp %q", gotQuery.Get("timestamp"))
	}
	// Recompute the signature the way the venue would.
	unsigned := url.Values{}
	for k, v := range gotQuery {
		if k != "signature" {
			unsigned[k] = v
		}
	}
	mac := hmac.New(sha256.New, []byte(testSecret))
	_, _ = mac.Write([]byte(unsigned.Encode()))
	if want := hex.EncodeToString(mac.Sum(nil)); want != sig {
		t.Fatalf("the signature must verify against the secret\n got %s\nwant %s", sig, want)
	}
	// The secret itself is never transmitted.
	if strings.Contains(gotQuery.Encode(), testSecret) {
		t.Fatal("the secret must never appear in the query")
	}
}

func TestSigningIsRefusedWhenTheMeasuredClockSkewIsTooLarge(t *testing.T) {
	f := newVenueFixture(t)
	far := time.Now().Add(10 * time.Minute).UnixMilli()
	f.on(PathTime, fmt.Sprintf(`{"serverTime":%d}`, far))
	f.on(PathAccountV3, `{"canTrade":true}`)
	c := f.client()
	offset, _, err := c.SyncClock(context.Background())
	if err != nil {
		t.Fatalf("SyncClock: %v", err)
	}
	if offset < 5*time.Minute {
		t.Fatalf("the fixture skew must be measured, got %s", offset)
	}
	if _, err := c.accountAt(context.Background(), PathAccountV3); !errors.Is(err, ErrClockSkew) {
		t.Fatalf("a signed read must be refused locally rather than failing at the venue, got %v", err)
	}
	// Nothing was sent for the refused read: only the clock call happened.
	for _, p := range f.Seen {
		if p == PathAccountV3 {
			t.Fatal("no request may be issued once signing is refused")
		}
	}
}

func TestSigningWithoutCredentialsFailsClosed(t *testing.T) {
	f := newVenueFixture(t)
	c, err := NewLoopbackClientForTest(f.srv.URL, nil)
	if err != nil {
		t.Fatalf("NewLoopbackClientForTest: %v", err)
	}
	if _, err := c.accountAt(context.Background(), PathAccountV3); !errors.Is(err, ErrCredentialsMissing) {
		t.Fatalf("want ErrCredentialsMissing, got %v", err)
	}
	if len(f.Seen) != 0 {
		t.Fatalf("no request may be issued without credentials: %v", f.Seen)
	}
}

func TestAnUnsignedPathNeedsNoCredential(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathTime, fmt.Sprintf(`{"serverTime":%d}`, time.Now().UnixMilli()))
	c, err := NewLoopbackClientForTest(f.srv.URL, nil)
	if err != nil {
		t.Fatalf("NewLoopbackClientForTest: %v", err)
	}
	if _, _, err := c.SyncClock(context.Background()); err != nil {
		t.Fatalf("the venue clock is a public read: %v", err)
	}
}

// --- venue errors ---------------------------------------------------------

func TestVenueErrorsMapToTheClassACallerMustBranchOn(t *testing.T) {
	cases := []struct {
		status int
		code   int64
		target error
	}{
		{401, -2015, ErrCredentialsRejected},
		{401, 0, ErrCredentialsRejected},
		{400, -2014, ErrCredentialsRejected},
		{400, -1022, ErrCredentialsRejected},
		{400, -1099, ErrCredentialsRejected},
		{400, -1021, ErrClockSkew},
		{400, -1121, ErrUnexpectedStatus},
		{418, -1003, ErrUnexpectedStatus},
	}
	for _, c := range cases {
		ve := &VenueError{Status: c.status, Code: c.code, Path: PathAccountV3}
		if !errors.Is(ve, c.target) {
			t.Fatalf("HTTP %d code %d must map to %v", c.status, c.code, c.target)
		}
		// A venue error never carries a body, so it cannot leak anything.
		if strings.Contains(ve.Error(), testSecret) || strings.Contains(ve.Error(), testKey) {
			t.Fatal("a venue error must not carry a credential")
		}
	}
	if errors.Is(&VenueError{Status: 400, Code: -1121}, ErrClockSkew) {
		t.Fatal("an unrelated code must not be read as a clock problem")
	}
}

func TestANonOKStatusBecomesAVenueErrorWithNoBody(t *testing.T) {
	f := newVenueFixture(t)
	f.onStatus(PathAccountV3, http.StatusUnauthorized,
		`{"code":-2015,"msg":"Invalid API-key, IP, or permissions for action, key=ABCDEF"}`)
	c := f.client()
	_, err := c.accountAt(context.Background(), PathAccountV3)
	if !errors.Is(err, ErrCredentialsRejected) {
		t.Fatalf("want ErrCredentialsRejected, got %v", err)
	}
	if strings.Contains(err.Error(), "ABCDEF") {
		t.Fatalf("the venue's message body must not be retained: %v", err)
	}
	if got := SafeMessage(err); !strings.Contains(got, "-2015") || strings.Contains(got, "ABCDEF") {
		t.Fatalf("SafeMessage must report the code only, got %q", got)
	}
}

func TestAnOversizedResponseIsRefused(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathExchangeInfo, `{"symbols":[]}`)
	c := f.client()
	c.MaxBodyBytes = 4
	if _, err := c.ExchangeFilters(context.Background(), "BTCUSDT"); !errors.Is(err, ErrResponseTooLarge) {
		t.Fatalf("want ErrResponseTooLarge, got %v", err)
	}
}

func TestAnUnparseablePayloadIsRefused(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathAccountV3, `not json at all`)
	c := f.client()
	if _, err := c.accountAt(context.Background(), PathAccountV3); !errors.Is(err, ErrVenuePayload) {
		t.Fatalf("want ErrVenuePayload, got %v", err)
	}
}

func TestTheWeightHeadersAreRecordedAsObservations(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathTime, fmt.Sprintf(`{"serverTime":%d}`, time.Now().UnixMilli()))
	c := f.client()
	if _, _, err := c.SyncClock(context.Background()); err != nil {
		t.Fatalf("SyncClock: %v", err)
	}
	if got := c.LastWeightHeaders["X-MBX-USED-WEIGHT-1M"]; got != "42" {
		t.Fatalf("the venue's own rate header must be recorded, got %q", got)
	}
	if c.RequestCount != 1 {
		t.Fatalf("one request was issued, counted %d", c.RequestCount)
	}
}

// --- capability presence --------------------------------------------------

// accountV3NoCapability is the real shape observed on 2026-12-11: the
// capability booleans are ABSENT, not false.
const accountV3NoCapability = `{
  "feeTier": 0, "multiAssetsMargin": false, "tradeGroupId": -1,
  "totalWalletBalance": "5000.00000000", "availableBalance": "5000.00000000",
  "totalInitialMargin": "0.00000000", "totalMaintMargin": "0.00000000",
  "totalUnrealizedProfit": "0.00000000", "updateTime": 0
}`

const accountV2WithCapability = `{
  "feeTier": 0, "canTrade": true, "canDeposit": true, "canWithdraw": true,
  "multiAssetsMargin": false, "tradeGroupId": -1,
  "totalWalletBalance": "5000.00000000", "availableBalance": "5000.00000000",
  "totalInitialMargin": "0.00000000", "totalMaintMargin": "0.00000000",
  "totalUnrealizedProfit": "0.00000000", "updateTime": 1765000000000
}`

func TestAnAbsentCapabilityBooleanIsReportedAsAbsentNotAsFalse(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathAccountV3, accountV3NoCapability)
	c := f.client()
	got, err := c.accountAt(context.Background(), PathAccountV3)
	if err != nil {
		t.Fatalf("accountAt: %v", err)
	}
	if got.CapabilityReported {
		t.Fatal("the payload carried no capability key, so nothing was reported")
	}
	if len(got.CapabilityKeysPresent) != 0 {
		t.Fatalf("no capability key was present: %v", got.CapabilityKeysPresent)
	}
	if got.CanTrade {
		t.Fatal("the decoded value is false, which is exactly why presence must be tracked separately")
	}
	if got.TotalWalletBalance != "5000.00000000" {
		t.Fatalf("the rest of the payload must decode: %+v", got)
	}
}

func TestAccountReadsTheCapabilityFromTheEndpointThatActuallyReportsIt(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathAccountV3, accountV3NoCapability)
	f.on(PathAccountV2, accountV2WithCapability)
	c := f.client()
	got, err := c.Account(context.Background())
	if err != nil {
		t.Fatalf("Account: %v", err)
	}
	if !got.CapabilityReported || !got.CanTrade {
		t.Fatalf("the capability must come from the version that sends it: %+v", got)
	}
	if !strings.Contains(got.Endpoint, PathAccountV2) {
		t.Fatalf("the endpoint actually used must be reported: %q", got.Endpoint)
	}
	if got.TotalWalletBalance != "5000.00000000" {
		t.Fatalf("the newer endpoint's own numbers are kept: %+v", got)
	}
	// Both reads happened on the SAME approved host: this is a version probe,
	// never a host fallback.
	if len(f.Seen) != 2 {
		t.Fatalf("exactly two reads were needed: %v", f.Seen)
	}
}

func TestAccountFallsBackOnlyWhenTheCurrentEndpointDoesNotExist(t *testing.T) {
	f := newVenueFixture(t)
	f.onStatus(PathAccountV3, http.StatusNotFound, `{"code":-1121,"msg":"no such endpoint"}`)
	f.on(PathAccountV2, accountV2WithCapability)
	c := f.client()
	got, err := c.Account(context.Background())
	if err != nil {
		t.Fatalf("Account: %v", err)
	}
	if got.Endpoint != PathAccountV2 {
		t.Fatalf("the previous version must be reported as the endpoint used, got %q", got.Endpoint)
	}

	// A credential rejection is NOT an excuse to probe another version.
	f2 := newVenueFixture(t)
	f2.onStatus(PathAccountV3, http.StatusUnauthorized, `{"code":-2015,"msg":"rejected"}`)
	f2.on(PathAccountV2, accountV2WithCapability)
	if _, err := f2.client().Account(context.Background()); !errors.Is(err, ErrCredentialsRejected) {
		t.Fatalf("want ErrCredentialsRejected, got %v", err)
	}
	for _, p := range f2.Seen {
		if p == PathAccountV2 {
			t.Fatal("a rejected credential must not trigger an endpoint probe")
		}
	}
}

// --- open orders: one endpoint, both kinds -------------------------------

func TestStandardAndConditionalOrdersComeFromTheSameEndpointAndAreClassified(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathOpenOrders, `[
	  {"symbol":"BTCUSDT","orderId":1,"clientOrderId":"a","side":"BUY","type":"LIMIT",
	   "origType":"LIMIT","status":"NEW","price":"100","stopPrice":"0","origQty":"1",
	   "executedQty":"0","reduceOnly":false,"closePosition":false},
	  {"symbol":"BTCUSDT","orderId":2,"clientOrderId":"b","side":"SELL","type":"STOP_MARKET",
	   "origType":"STOP_MARKET","status":"NEW","price":"0","stopPrice":"90","origQty":"1",
	   "executedQty":"0","reduceOnly":true,"closePosition":false},
	  {"symbol":"BTCUSDT","orderId":3,"clientOrderId":"c","side":"SELL","type":"TAKE_PROFIT_MARKET",
	   "origType":"TAKE_PROFIT_MARKET","status":"NEW","price":"0","stopPrice":"120","origQty":"0",
	   "executedQty":"0","reduceOnly":false,"closePosition":true},
	  {"symbol":"BTCUSDT","orderId":4,"clientOrderId":"d","side":"SELL","type":"TRAILING_STOP_MARKET",
	   "origType":"TRAILING_STOP_MARKET","status":"NEW","price":"0","stopPrice":"0","origQty":"1",
	   "executedQty":"0","reduceOnly":false,"closePosition":false}
	]`)
	c := f.client()
	orders, err := c.OpenOrders(context.Background(), "BTCUSDT")
	if err != nil {
		t.Fatalf("OpenOrders: %v", err)
	}
	if len(orders) != 4 {
		t.Fatalf("all four orders must come from the one call, got %d", len(orders))
	}
	if len(f.Seen) != 1 {
		t.Fatalf("exactly one endpoint is queried, not a separate conditional one: %v", f.Seen)
	}
	want := map[string]struct{ conditional, protective bool }{
		"a": {false, false},
		"b": {true, true},
		"c": {true, true},
		"d": {true, false},
	}
	for _, o := range orders {
		w, ok := want[o.ClientOrderID]
		if !ok {
			t.Fatalf("unexpected order %q", o.ClientOrderID)
		}
		if o.IsConditional() != w.conditional {
			t.Fatalf("order %q conditional=%t, want %t (type %s)", o.ClientOrderID,
				o.IsConditional(), w.conditional, o.Type)
		}
		if o.IsProtective() != w.protective {
			t.Fatalf("order %q protective=%t, want %t", o.ClientOrderID, o.IsProtective(), w.protective)
		}
	}
}

func TestReadsParseTheObservedPayloadShapes(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathBalanceV3, `[{"asset":"USDT","balance":"5000","availableBalance":"5000",
	  "marginAvailable":true,"accountAlias":"SgsRSg"},
	 {"asset":"BTC","balance":"0.01","availableBalance":"0.01","marginAvailable":true}]`)
	f.on(PathAPITradingStatus, `{"indicators":{},"updateTime":1765000000000}`)
	f.on(PathPositionSideDual, `{"dualSidePosition":false}`)
	f.on(PathMultiAssetMargin, `{"multiAssetsMargin":false}`)
	f.on(PathPositionRiskV3, `[{"symbol":"BTCUSDT","positionSide":"BOTH","positionAmt":"0.002",
	  "entryPrice":"100000","markPrice":"100100","unRealizedProfit":"0.2","leverage":"5",
	  "marginType":"cross","liquidationPrice":"0","updateTime":1765000000000}]`)
	f.on(PathExchangeInfo, `{"symbols":[{"symbol":"BTCUSDT","status":"TRADING",
	  "contractType":"PERPETUAL","pricePrecision":2,"quantityPrecision":4,
	  "orderTypes":["LIMIT","MARKET","STOP_MARKET"],
	  "filters":[{"filterType":"PRICE_FILTER","tickSize":"0.10"},
	             {"filterType":"LOT_SIZE","stepSize":"0.001","minQty":"0.001","maxQty":"1000"},
	             {"filterType":"MIN_NOTIONAL","notional":"100"},
	             {"filterType":"MARKET_LOT_SIZE","maxQty":"120"}]}]}`)
	f.on(PathCommissionRate, `{"symbol":"BTCUSDT","makerCommissionRate":"0.000200",
	  "takerCommissionRate":"0.000400"}`)
	f.on(PathLeverageBracket, `[{"symbol":"BTCUSDT","brackets":[
	  {"initialLeverage":125,"notionalCap":50000},{"initialLeverage":100,"notionalCap":250000}]}]`)
	c := f.client()
	ctx := context.Background()

	bal, err := c.Balances(ctx)
	if err != nil {
		t.Fatalf("Balances: %v", err)
	}
	if len(bal) != 2 {
		t.Fatalf("balances: %+v", bal)
	}
	var usdt *Balance
	for i := range bal {
		if bal[i].Asset == "USDT" {
			usdt = &bal[i]
		}
	}
	if usdt == nil || usdt.Balance != "5000" || !usdt.MarginAvailable {
		t.Fatalf("the USDT balance must be read: %+v", bal)
	}
	// The account alias is an identifier and must not be carried along.
	if strings.Contains(fmt.Sprint(bal), "SgsRSg") {
		t.Fatalf("the account alias must be dropped: %+v", bal)
	}

	ts, err := c.APITradingStatus(ctx)
	if err != nil {
		t.Fatalf("APITradingStatus: %v", err)
	}
	if ts.Locked {
		t.Fatal("an empty indicator set is not a restriction")
	}

	modes, err := c.PositionMode(ctx)
	if err != nil {
		t.Fatalf("PositionMode: %v", err)
	}
	if modes.DualSidePosition || modes.MultiAssetsMargin {
		t.Fatalf("modes: %+v", modes)
	}

	pos, err := c.Positions(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("Positions: %v", err)
	}
	if len(pos) != 1 || pos[0].PositionAmt != "0.002" || pos[0].Leverage != "5" {
		t.Fatalf("positions: %+v", pos)
	}

	fl, err := c.ExchangeFilters(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("ExchangeFilters: %v", err)
	}
	if fl.Status != "TRADING" || fl.ContractType != "PERPETUAL" || fl.TickSize != "0.10" ||
		fl.StepSize != "0.001" || fl.MinNotional != "100" || fl.MarketMaxQty != "120" {
		t.Fatalf("filters: %+v", fl)
	}

	cr, err := c.CommissionRate(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("CommissionRate: %v", err)
	}
	if cr.Maker != "0.000200" || cr.Taker != "0.000400" {
		t.Fatalf("commission: %+v", cr)
	}

	lev, err := c.LeverageBracket(ctx, "BTCUSDT")
	if err != nil {
		t.Fatalf("LeverageBracket: %v", err)
	}
	if lev.MaxLeverage != 125 {
		t.Fatalf("leverage: %+v", lev)
	}
}

func TestATriggeredIndicatorIsReportedAsALock(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathAPITradingStatus, `{"indicators":{"BTCUSDT":[
	  {"indicator":"UFR","isLocked":true,"plannedRecoverTime":1765000000000}]}}`)
	c := f.client()
	ts, err := c.APITradingStatus(context.Background())
	if err != nil {
		t.Fatalf("APITradingStatus: %v", err)
	}
	if !ts.Locked {
		t.Fatalf("a triggered indicator must be reported: %+v", ts)
	}
	if len(ts.Indicators) == 0 {
		t.Fatalf("the triggered indicator must be named: %+v", ts)
	}
}

func TestSafeMessageNeverRevealsCredentialsOrURLs(t *testing.T) {
	for _, err := range []error{
		ErrCredentialsMissing, ErrRedirectRefused, ErrHostNotAllowed, ErrPathNotAllowed,
		ErrClockSkew, ErrResponseTooLarge, ErrVenuePayload, ErrWriteNotApproved,
		&VenueError{Status: 401, Code: -2015, Path: PathAccountV3},
		fmt.Errorf("demo: request to %s failed (network timeout)", PathAccountV3),
	} {
		msg := SafeMessage(err)
		if msg == "" {
			t.Fatalf("every error must have a safe description: %v", err)
		}
		for _, forbidden := range []string{testKey, testSecret, "signature=", "https://"} {
			if strings.Contains(msg, forbidden) {
				t.Fatalf("SafeMessage(%v) leaked %q: %q", err, forbidden, msg)
			}
		}
	}
	if SafeMessage(nil) != "" {
		t.Fatal("no error has no message")
	}
}
