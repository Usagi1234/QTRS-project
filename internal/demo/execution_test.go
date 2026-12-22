package demo

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
)

// TESTS FOR THE DEMO EXECUTION CLIENT.
//
// Every request goes to a LOOPBACK stub. No test here contacts the Demo plane,
// no test places a real order, and the credentials are the fixture's fake
// values. What is proven is the behaviour of the real submission path: the
// two-switch gate, the exact-decimal formatting, where the signature travels,
// and what is KNOWN after each kind of failure.

// orderFixture is a loopback stub of the Demo trading surface.
type orderFixture struct {
	t        *testing.T
	srv      *httptest.Server
	handlers map[string]func(w http.ResponseWriter, r *http.Request)

	// Requests records method, path and the decoded BODY of each request, which
	// is how a test proves the signature never travelled in the URL.
	Requests []recordedRequest
}

type recordedRequest struct {
	Method   string
	Path     string
	RawQuery string
	Body     url.Values
	APIKey   string
}

func newOrderFixture(t *testing.T) *orderFixture {
	t.Helper()
	f := &orderFixture{t: t, handlers: map[string]func(http.ResponseWriter, *http.Request){}}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		body := url.Values{}
		for k, v := range r.PostForm {
			body[k] = v
		}
		f.Requests = append(f.Requests, recordedRequest{
			Method: r.Method, Path: r.URL.Path, RawQuery: r.URL.RawQuery, Body: body,
			APIKey: r.Header.Get("X-MBX-APIKEY"),
		})
		if h, ok := f.handlers[r.Method+" "+r.URL.Path]; ok {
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

func (f *orderFixture) on(method, path, body string) {
	f.handlers[method+" "+path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-MBX-ORDER-COUNT-10S", "3")
		fmt.Fprint(w, body)
	}
}

func (f *orderFixture) onStatus(method, path string, status int, body string) {
	f.handlers[method+" "+path] = func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		fmt.Fprint(w, body)
	}
}

// orderClient builds an order client aimed at the fixture.
func (f *orderFixture) orderClient(t *testing.T, a Activation) *OrderClient {
	t.Helper()
	c, err := NewLoopbackClientForTest(f.srv.URL, testCreds())
	if err != nil {
		t.Fatalf("building the loopback client failed: %v", err)
	}
	o, err := NewOrderClient(c, "BTCUSDT", a)
	if err != nil {
		t.Fatalf("building the order client failed: %v", err)
	}
	return o
}

func activeGate() Activation {
	return Activation{PolicyTradingEnabled: true, OperatorApproved: true, Note: "test gate"}
}

const okOrderBody = `{"orderId":123,"clientOrderId":"qtrs-entry-1","symbol":"BTCUSDT",` +
	`"status":"FILLED","side":"BUY","type":"MARKET","origQty":"0.002","executedQty":"0.002",` +
	`"avgPrice":"100000.0","updateTime":1765000000000}`

func TestNeitherSwitchAloneAllowsAMutatingDemoCall(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodPost, PathOrder, okOrderBody)
	req := OrderRequest{Side: "BUY", Type: "MARKET", Quantity: "0.002", ClientOrderID: "qtrs-entry-1"}

	for name, a := range map[string]Activation{
		"neither switch":      {},
		"policy only":         {PolicyTradingEnabled: true},
		"operator only":       {OperatorApproved: true},
		"policy off operator": {PolicyTradingEnabled: false, OperatorApproved: true},
	} {
		o := f.orderClient(t, a)
		if _, err := o.PlaceOrder(context.Background(), req); !errors.Is(err, ErrExecutionNotActivated) {
			t.Fatalf("%s produced %v", name, err)
		}
		if _, err := o.CancelOrder(context.Background(), "qtrs-entry-1"); !errors.Is(err,
			ErrExecutionNotActivated) {
			t.Fatalf("%s cancellation produced %v", name, err)
		}
		if o.Mutations != 0 {
			t.Fatalf("%s issued %d mutating requests", name, o.Mutations)
		}
	}
	if len(f.Requests) != 0 {
		t.Fatalf("a refused order still contacted the venue: %+v", f.Requests)
	}
	// A refusal before the request is built is TERMINAL: nothing was sent, so
	// nothing can be live.
	o := f.orderClient(t, Activation{})
	_, err := o.PlaceOrder(context.Background(), req)
	if got := ClassifyOrderError(err); got != OrderTerminalReject {
		t.Fatalf("a pre-send refusal classified as %s", got)
	}
}

func TestTheOperatorSwitchCannotBeFlippedByATruthyValue(t *testing.T) {
	for _, v := range []string{"", "1", "true", "TRUE", "yes", "on", "I-AUTHORIZE-DEMO-ORDERS ",
		"i-authorize-demo-orders"} {
		t.Setenv(ExecutionApprovalEnvVar, v)
		a := LoadActivation(true)
		if a.OperatorApproved {
			t.Fatalf("the value %q was accepted as the operator approval", v)
		}
		if err := a.Allows(); err == nil {
			t.Fatalf("the value %q allowed a mutating call", v)
		}
		if a.Note == "" {
			t.Fatal("the activation state is not explained")
		}
	}
	t.Setenv(ExecutionApprovalEnvVar, ExecutionApprovalValue)
	if a := LoadActivation(true); !a.OperatorApproved || a.Allows() != nil {
		t.Fatal("the exact approval value was not accepted")
	}
	// And even the exact value is not enough on its own.
	if a := LoadActivation(false); a.Allows() == nil {
		t.Fatal("the operator approval alone allowed a mutating call")
	}
}

func TestAnOrderIsRefusedUnlessEveryNumberIsAnExactDecimalString(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodPost, PathOrder, okOrderBody)
	o := f.orderClient(t, activeGate())

	bad := map[string]OrderRequest{
		"no client order id":    {Side: "BUY", Type: "MARKET", Quantity: "0.002"},
		"no side":               {Type: "MARKET", Quantity: "0.002", ClientOrderID: "c-1"},
		"an invalid side":       {Side: "LONG", Type: "MARKET", Quantity: "0.002", ClientOrderID: "c-1"},
		"no type":               {Side: "BUY", Quantity: "0.002", ClientOrderID: "c-1"},
		"no quantity":           {Side: "BUY", Type: "MARKET", ClientOrderID: "c-1"},
		"exponent notation":     {Side: "BUY", Type: "MARKET", Quantity: "1e-4", ClientOrderID: "c-1"},
		"a signed quantity":     {Side: "BUY", Type: "MARKET", Quantity: "+0.002", ClientOrderID: "c-1"},
		"a negative quantity":   {Side: "BUY", Type: "MARKET", Quantity: "-0.002", ClientOrderID: "c-1"},
		"a spaced quantity":     {Side: "BUY", Type: "MARKET", Quantity: " 0.002", ClientOrderID: "c-1"},
		"a trailing point":      {Side: "BUY", Type: "MARKET", Quantity: "2.", ClientOrderID: "c-1"},
		"a leading point":       {Side: "BUY", Type: "MARKET", Quantity: ".2", ClientOrderID: "c-1"},
		"two points":            {Side: "BUY", Type: "MARKET", Quantity: "0.0.2", ClientOrderID: "c-1"},
		"a NaN quantity":        {Side: "BUY", Type: "MARKET", Quantity: "NaN", ClientOrderID: "c-1"},
		"an inexact stop price": {Side: "BUY", Type: "STOP_MARKET", Quantity: "0.002", StopPrice: "9.9e4", ClientOrderID: "c-1"},
		"an inexact price":      {Side: "BUY", Type: "LIMIT", Quantity: "0.002", Price: "1E5", ClientOrderID: "c-1"},
	}
	for name, r := range bad {
		if _, err := o.PlaceOrder(context.Background(), r); err == nil {
			t.Fatalf("%s was accepted", name)
		}
	}
	if len(f.Requests) != 0 {
		t.Fatalf("an invalid order was still sent: %+v", f.Requests)
	}
	if o.Mutations != 0 {
		t.Fatalf("mutations=%d", o.Mutations)
	}

	// NOTE on what this check does NOT do: "0.0001000000000000001" is a plain
	// decimal string and passes here. Excess precision is caught by the step
	// and tick filters at sizing time, not by the format check — the format
	// check exists to stop exponent and sign shapes that the venue parses as
	// something else entirely.
	if !exactDecimal("0.0001000000000000001") {
		t.Fatal("the format check is rejecting a plain decimal; the comment above is then wrong")
	}

	// A close-position order needs no quantity, and that is the ONE exception.
	f.on(http.MethodPost, PathAlgoOrder, `{"algoId":9,"clientAlgoId":"c-close","algoStatus":"NEW"}`)
	if _, err := o.PlaceOrder(context.Background(), OrderRequest{Side: "SELL", Type: "STOP_MARKET",
		StopPrice: "98000.0", ClosePosition: true, ClientOrderID: "c-close"}); err != nil {
		t.Fatalf("a close-position order was refused: %v", err)
	}
}

func TestASignedOrderCarriesItsParametersInTheBodyAndNotTheURL(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodPost, PathOrder, okOrderBody)
	o := f.orderClient(t, activeGate())

	rep, err := o.PlaceOrder(context.Background(), OrderRequest{
		Side: "BUY", Type: "MARKET", Quantity: "0.002", ClientOrderID: "qtrs-entry-1",
	})
	if err != nil {
		t.Fatalf("the order failed: %v", err)
	}
	if rep.OrderID != 123 || rep.Status != "FILLED" || rep.ExecutedQty != "0.002" {
		t.Fatalf("the report was not parsed: %+v", rep)
	}
	if len(f.Requests) != 1 {
		t.Fatalf("%d requests were issued for one order", len(f.Requests))
	}
	got := f.Requests[0]
	if got.Method != http.MethodPost || got.Path != PathOrder {
		t.Fatalf("the order went to %s %s", got.Method, got.Path)
	}
	// THE POINT: the signature must not be in the URL, where it would land in
	// every proxy log.
	if got.RawQuery != "" {
		t.Fatalf("the signed parameters travelled in the URL: %q", got.RawQuery)
	}
	if got.Body.Get("signature") == "" || got.Body.Get("timestamp") == "" {
		t.Fatalf("the body carries no signature or timestamp: %v", got.Body)
	}
	if got.Body.Get("quantity") != "0.002" {
		t.Fatalf("the quantity was reformatted to %q", got.Body.Get("quantity"))
	}
	if got.Body.Get("newClientOrderId") != "qtrs-entry-1" {
		t.Fatalf("the stable client order id was not sent: %v", got.Body)
	}
	if got.APIKey != testKey {
		t.Fatalf("the api key header is %q", got.APIKey)
	}
	// The key must never appear in the body either.
	for k, v := range got.Body {
		for _, s := range v {
			if strings.Contains(s, testSecret) {
				t.Fatalf("the secret appears in the body field %s", k)
			}
		}
	}
	if o.Mutations != 1 {
		t.Fatalf("mutations=%d", o.Mutations)
	}
}

func TestOnlyTheAllowlistedTradingPathsAndMethodsCanBeRequested(t *testing.T) {
	f := newOrderFixture(t)
	o := f.orderClient(t, activeGate())

	// A path that is not in the trading allowlist cannot be reached, whatever a
	// caller passes.
	if err := o.request(context.Background(), http.MethodPost, "/fapi/v1/leverage", url.Values{},
		nil); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("the leverage path was reachable: %v", err)
	}
	for _, path := range []string{"/fapi/v1/marginType", "/fapi/v1/positionSide/dual",
		"/fapi/v1/countdownCancelAll", "/fapi/v1/batchOrders"} {
		if err := o.request(context.Background(), http.MethodPost, path, url.Values{},
			nil); !errors.Is(err, ErrPathNotAllowed) {
			t.Fatalf("%s was reachable: %v", path, err)
		}
	}
	// An allowlisted path with a method it does not support is refused too.
	if err := o.request(context.Background(), http.MethodPut, PathOrder, url.Values{},
		nil); !errors.Is(err, ErrMethodNotAllowed) {
		t.Fatalf("PUT on the order path produced %v", err)
	}
	if err := o.request(context.Background(), http.MethodPost, PathIncome, url.Values{},
		nil); !errors.Is(err, ErrMethodNotAllowed) {
		t.Fatalf("POST on the income path produced %v", err)
	}
	if len(f.Requests) != 0 {
		t.Fatalf("a refused path still contacted the venue: %+v", f.Requests)
	}
}

func TestWhatIsKnownAfterEachKindOfOrderFailure(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   OrderOutcome
	}{
		{"a typed rejection", http.StatusBadRequest, `{"code":-2019,"msg":"Margin is insufficient."}`,
			OrderTerminalReject},
		{"an immediately triggering stop", http.StatusBadRequest,
			`{"code":-2021,"msg":"Order would immediately trigger."}`, OrderTerminalReject},
		{"a rate limit", http.StatusTooManyRequests, `{"code":-1003,"msg":"Too many requests."}`,
			OrderRetryable},
		{"a venue timeout", http.StatusBadRequest, `{"code":-1007,"msg":"Timeout waiting for response."}`,
			OrderUnknown},
		{"a venue fault", http.StatusInternalServerError, `{"code":-1000,"msg":"Internal error."}`,
			OrderUnknown},
		{"a bare server fault", http.StatusBadGateway, `upstream failure`, OrderUnknown},
		{"an unrecognised code", http.StatusBadRequest, `{"code":-9999,"msg":"Something new."}`,
			OrderUnknown},
		{"a 400 with no code at all", http.StatusBadRequest, `not json`, OrderUnknown},
		// DEMO2-4411-001: an unsigned, required account-level agreement. The
		// venue answers synchronously (HTTP 400, a typed code), so this is a
		// terminal reject, not UNKNOWN: nothing about this is a transport or
		// backend-timeout condition the request might still have reached.
		{"an unsigned required account agreement", http.StatusBadRequest,
			`{"code":-4411,"msg":"Please sign TradFi-Perps agreement contract fapi."}`, OrderTerminalReject},
		// DEMO2-4411-001 correction (D24411-01): the same numeric code on a
		// venue-fault status is NOT the evidenced condition above -- it must
		// stay UNKNOWN like any other 5xx, never forced terminal on the code
		// number alone.
		{"the same code on a venue fault (500)", http.StatusInternalServerError,
			`{"code":-4411,"msg":"synthetic"}`, OrderUnknown},
		{"the same code on a bad gateway (502)", http.StatusBadGateway,
			`{"code":-4411,"msg":"synthetic"}`, OrderUnknown},
		{"the same code on service unavailable (503)", http.StatusServiceUnavailable,
			`{"code":-4411,"msg":"synthetic"}`, OrderUnknown},
	}
	for _, c := range cases {
		f := newOrderFixture(t)
		f.onStatus(http.MethodPost, PathOrder, c.status, c.body)
		o := f.orderClient(t, activeGate())
		_, err := o.PlaceOrder(context.Background(), OrderRequest{Side: "BUY", Type: "MARKET",
			Quantity: "0.002", ClientOrderID: "c-1"})
		if err == nil {
			t.Fatalf("%s was reported as a success", c.name)
		}
		if got := ClassifyOrderError(err); got != c.want {
			t.Fatalf("%s classified as %s, want %s (err=%v)", c.name, got, c.want, err)
		}
		// Whatever happened, the client did NOT retry on its own.
		if o.Mutations != 1 {
			t.Fatalf("%s produced %d mutating requests", c.name, o.Mutations)
		}
	}
	// An unclassified error object is UNKNOWN, never a rejection.
	if got := ClassifyOrderError(errors.New("connection reset by peer")); got != OrderUnknown {
		t.Fatalf("an opaque error classified as %s", got)
	}
	if got := ClassifyOrderError(nil); got != OrderApplied {
		t.Fatalf("a nil error classified as %s", got)
	}
}

func TestATransportFailureOnAMutatingCallIsUnknownAndNotARejection(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodPost, PathOrder, okOrderBody)
	o := f.orderClient(t, activeGate())
	// The server is gone: the request may or may not have arrived.
	f.srv.Close()

	_, err := o.PlaceOrder(context.Background(), OrderRequest{Side: "BUY", Type: "MARKET",
		Quantity: "0.002", ClientOrderID: "c-1"})
	if !errors.Is(err, ErrOrderOutcomeUnknown) {
		t.Fatalf("a transport failure on a send produced %v", err)
	}
	if got := ClassifyOrderError(err); got != OrderUnknown {
		t.Fatalf("classified as %s", got)
	}
	if strings.Contains(err.Error(), testSecret) || strings.Contains(err.Error(), "signature") {
		t.Fatalf("the error leaked the credential or the signed query: %v", err)
	}
	// A READ that fails in transport is just a failed read, not an unknown
	// order state.
	_, _, rerr := o.OrderByClientID(context.Background(), "c-1")
	if rerr == nil {
		t.Fatal("a failed read was reported as a success")
	}
	if errors.Is(rerr, ErrOrderOutcomeUnknown) {
		t.Fatalf("a failed READ was reported as an unknown ORDER outcome: %v", rerr)
	}
}

func TestAnUnreadableAnswerToASendIsUnknownNotFailed(t *testing.T) {
	f := newOrderFixture(t)
	// HTTP 200 with a body that is not an order report: the venue accepted
	// something and we cannot tell what.
	f.on(http.MethodPost, PathOrder, `["unexpected","shape"]`)
	o := f.orderClient(t, activeGate())
	_, err := o.PlaceOrder(context.Background(), OrderRequest{Side: "BUY", Type: "MARKET",
		Quantity: "0.002", ClientOrderID: "c-1"})
	if !errors.Is(err, ErrOrderOutcomeUnknown) {
		t.Fatalf("an unreadable success answer produced %v", err)
	}
}

func TestTheOrderLookupProvesAbsenceAndStaysAvailableWhileTradingIsOff(t *testing.T) {
	f := newOrderFixture(t)
	f.onStatus(http.MethodGet, PathOrder, http.StatusBadRequest,
		`{"code":-2013,"msg":"Order does not exist."}`)
	// Deliberately NOT activated: resolving an uncertain send must stay
	// possible when ordering is switched off.
	o := f.orderClient(t, Activation{})

	rep, found, err := o.OrderByClientID(context.Background(), "c-1")
	if err != nil {
		t.Fatalf("the lookup failed: %v", err)
	}
	if found {
		t.Fatalf("an absent order was reported as found: %+v", rep)
	}
	if o.Mutations != 0 {
		t.Fatalf("a read counted as a mutation: %d", o.Mutations)
	}

	// A present order is returned with its real executed quantity.
	f.on(http.MethodGet, PathOrder, okOrderBody)
	rep, found, err = o.OrderByClientID(context.Background(), "qtrs-entry-1")
	if err != nil || !found {
		t.Fatalf("a present order was not found: %v %t", err, found)
	}
	if rep.ExecutedQty != "0.002" || rep.ClientOrderID != "qtrs-entry-1" {
		t.Fatalf("the found order is wrong: %+v", rep)
	}
	// Any OTHER error is NOT absence.
	f.onStatus(http.MethodGet, PathOrder, http.StatusBadRequest, `{"code":-1003,"msg":"Too many."}`)
	if _, found, err = o.OrderByClientID(context.Background(), "c-1"); err == nil || found {
		t.Fatalf("a rate-limited lookup was read as a proven absence: %v %t", err, found)
	}
	if _, _, err := o.OrderByClientID(context.Background(), " "); err == nil {
		t.Fatal("a lookup with no client order id was accepted")
	}
}

func TestTheIncomeAndFillReadsAreBoundedAndNotGated(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodGet, PathIncome, `[{"symbol":"BTCUSDT","incomeType":"REALIZED_PNL",`+
		`"income":"-1.25","asset":"USDT","time":1765000000000,"tranId":1},`+
		`{"symbol":"BTCUSDT","incomeType":"COMMISSION","income":"-0.04","asset":"USDT",`+
		`"time":1765000000001,"tranId":2},`+
		`{"symbol":"BTCUSDT","incomeType":"FUNDING_FEE","income":"0.01","asset":"USDT",`+
		`"time":1765000000002,"tranId":3}]`)
	f.on(http.MethodGet, PathUserTrades, `[{"symbol":"BTCUSDT","id":1,"orderId":123,"side":"BUY",`+
		`"price":"100000.0","qty":"0.002","realizedPnl":"0","commission":"0.08",`+
		`"commissionAsset":"USDT","time":1765000000000,"maker":false}]`)
	o := f.orderClient(t, Activation{})
	since := time.Date(2026, 12, 12, 0, 0, 0, 0, time.UTC)

	inc, err := o.Income(context.Background(), since, 0)
	if err != nil {
		t.Fatalf("the income read failed: %v", err)
	}
	if len(inc) != 3 {
		t.Fatalf("%d income entries", len(inc))
	}
	// Realized PnL, commission and funding are three DIFFERENT things and must
	// stay distinguishable.
	kinds := map[string]string{}
	for _, e := range inc {
		kinds[e.IncomeType] = e.Income
	}
	if kinds["REALIZED_PNL"] != "-1.25" || kinds["COMMISSION"] != "-0.04" ||
		kinds["FUNDING_FEE"] != "0.01" {
		t.Fatalf("the income kinds were conflated: %v", kinds)
	}

	trades, err := o.UserTrades(context.Background(), since, 5000)
	if err != nil {
		t.Fatalf("the fill read failed: %v", err)
	}
	if len(trades) != 1 || trades[0].Commission != "0.08" || trades[0].Qty != "0.002" {
		t.Fatalf("the fill was not parsed: %+v", trades)
	}
	// Both reads are bounded and both carry the window start. A signed GET
	// carries its parameters in the QUERY STRING, because the venue ignores a
	// GET body: a read whose parameters went into the body would be correctly
	// signed and still rejected for missing them.
	for _, r := range f.Requests {
		q, perr := url.ParseQuery(r.RawQuery)
		if perr != nil {
			t.Fatalf("the request query is unusable: %v", perr)
		}
		if q.Get("limit") == "" || q.Get("startTime") == "" {
			t.Fatalf("an unbounded read was issued: %q", r.RawQuery)
		}
		if q.Get("signature") == "" {
			t.Fatalf("a signed read carried no signature: %q", r.RawQuery)
		}
		if q.Get("limit") == "5000" {
			t.Fatalf("the caller's oversized limit was passed through: %q", r.RawQuery)
		}
		if len(r.Body) != 0 {
			t.Fatalf("a GET sent a body the venue will ignore: %v", r.Body)
		}
	}
	if o.Mutations != 0 {
		t.Fatalf("a read counted as a mutation: %d", o.Mutations)
	}
}

func TestAnOrderClientNeedsAClientASymbolAndCredentials(t *testing.T) {
	if _, err := NewOrderClient(nil, "BTCUSDT", activeGate()); err == nil {
		t.Fatal("an order client was built with no Demo client")
	}
	f := newOrderFixture(t)
	c, err := NewLoopbackClientForTest(f.srv.URL, testCreds())
	if err != nil {
		t.Fatalf("building the loopback client failed: %v", err)
	}
	if _, err := NewOrderClient(c, "  ", activeGate()); err == nil {
		t.Fatal("an order client was built with no symbol")
	}
	// With no credentials at all, a request refuses rather than sending
	// something unsigned.
	unkeyed, err := NewLoopbackClientForTest(f.srv.URL, nil)
	if err != nil {
		t.Fatalf("building the unkeyed client failed: %v", err)
	}
	o, err := NewOrderClient(unkeyed, "BTCUSDT", activeGate())
	if err != nil {
		t.Fatalf("building the order client failed: %v", err)
	}
	if _, err := o.PlaceOrder(context.Background(), OrderRequest{Side: "BUY", Type: "MARKET",
		Quantity: "0.002", ClientOrderID: "c-1"}); err == nil {
		t.Fatal("an unsigned order was sent")
	}
	if len(f.Requests) != 0 {
		t.Fatalf("an unsigned request reached the venue: %+v", f.Requests)
	}
}

func TestTheOrderClientIsPinnedToOneSymbolWhateverTheCallerPasses(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodPost, PathOrder, okOrderBody)
	o := f.orderClient(t, activeGate())
	if _, err := o.PlaceOrder(context.Background(), OrderRequest{Side: "BUY", Type: "MARKET",
		Quantity: "0.002", ClientOrderID: "qtrs-entry-1"}); err != nil {
		t.Fatalf("the order failed: %v", err)
	}
	if got := f.Requests[0].Body.Get("symbol"); got != "BTCUSDT" {
		t.Fatalf("the request named the symbol %q", got)
	}
}

// --- the unsigned Demo book-ticker read ------------------------------------

func TestTheDemoBookTickerReadIsCredentialFreeAndValidated(t *testing.T) {
	f := newOrderFixture(t)
	f.on(http.MethodGet, PathBookTicker, `{"symbol":"BTCUSDT","bidPrice":"100499.9",`+
		`"bidQty":"1.5","askPrice":"100500.1","askQty":"2.0","time":1765000000000}`)
	c, err := NewLoopbackClientForTest(f.srv.URL, testCreds())
	if err != nil {
		t.Fatalf("building the loopback client failed: %v", err)
	}

	bt, err := c.BookTicker(context.Background(), "BTCUSDT")
	if err != nil {
		t.Fatalf("the book-ticker read failed: %v", err)
	}
	// The venue's own exact strings, not floats.
	if bt.BidPrice != "100499.9" || bt.AskPrice != "100500.1" {
		t.Fatalf("the quote was reformatted: %+v", bt)
	}
	if len(f.Requests) != 1 {
		t.Fatalf("%d requests", len(f.Requests))
	}
	// A public read must carry NO credential.
	if f.Requests[0].APIKey != "" {
		t.Fatalf("the public read sent an api key header: %q", f.Requests[0].APIKey)
	}
	if strings.Contains(f.Requests[0].RawQuery, "signature") {
		t.Fatalf("the public read was signed: %q", f.Requests[0].RawQuery)
	}

	// A quote for the wrong market is refused rather than used.
	f.on(http.MethodGet, PathBookTicker, `{"symbol":"ETHUSDT","bidPrice":"1","askPrice":"2"}`)
	if _, err := c.BookTicker(context.Background(), "BTCUSDT"); !errors.Is(err, ErrVenuePayload) {
		t.Fatalf("a foreign-market quote produced %v", err)
	}
	// A quote with a missing side is refused: half a book cannot bound a
	// submission.
	for _, body := range []string{`{"symbol":"BTCUSDT","bidPrice":"","askPrice":"2"}`,
		`{"symbol":"BTCUSDT","bidPrice":"1","askPrice":""}`, `{"symbol":"BTCUSDT"}`} {
		f.on(http.MethodGet, PathBookTicker, body)
		if _, err := c.BookTicker(context.Background(), "BTCUSDT"); err == nil {
			t.Fatalf("an incomplete book ticker was accepted: %s", body)
		}
	}
	if _, err := c.BookTicker(context.Background(), " "); err == nil {
		t.Fatal("a book-ticker read with no symbol was accepted")
	}
	// The unsigned helper has its own small allowlist.
	if err := c.getUnsigned(context.Background(), "/fapi/v1/order", url.Values{},
		nil); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("the unsigned helper reached a trading path: %v", err)
	}
}

func TestAnOmittedPositionModeFlagIsReportedAsUnstatedNotAsFalse(t *testing.T) {
	f := newVenueFixture(t)
	c := f.client()

	// The venue states both flags.
	f.on(PathPositionSideDual, `{"dualSidePosition":false}`)
	f.on(PathMultiAssetMargin, `{"multiAssetsMargin":true}`)
	m, err := c.PositionMode(context.Background())
	if err != nil {
		t.Fatalf("the mode read failed: %v", err)
	}
	if m.DualSidePosition || !m.DualSideReported {
		t.Fatalf("a stated false was not recorded as stated: %+v", m)
	}
	if !m.MultiAssetsMargin || !m.MultiAssetsReported {
		t.Fatalf("a stated true was not recorded: %+v", m)
	}
	if complete, why := m.Complete(); !complete {
		t.Fatalf("a complete answer was reported incomplete: %s", why)
	}

	// The venue OMITS dualSidePosition. In Go this decodes as false, which
	// reads exactly like a confirmed one-way mode — and it is not one.
	f.on(PathPositionSideDual, `{}`)
	f.on(PathMultiAssetMargin, `{"multiAssetsMargin":false}`)
	m, err = c.PositionMode(context.Background())
	if err != nil {
		t.Fatalf("the mode read failed: %v", err)
	}
	if m.DualSideReported {
		t.Fatalf("an omitted flag was reported as stated: %+v", m)
	}
	complete, why := m.Complete()
	if complete {
		t.Fatal("an answer missing a flag was reported as complete")
	}
	if !strings.Contains(why, "dualSidePosition") || !strings.Contains(why, "UNVERIFIED") {
		t.Fatalf("the incompleteness is not explained: %q", why)
	}

	// Both omitted.
	f.on(PathPositionSideDual, `{}`)
	f.on(PathMultiAssetMargin, `{}`)
	m, err = c.PositionMode(context.Background())
	if err != nil {
		t.Fatalf("the mode read failed: %v", err)
	}
	if m.DualSideReported || m.MultiAssetsReported {
		t.Fatalf("omitted flags were reported as stated: %+v", m)
	}
	if complete, _ := m.Complete(); complete {
		t.Fatal("an answer with neither flag was reported as complete")
	}
	// A JSON null is an explicit absence too, not a false.
	f.on(PathPositionSideDual, `{"dualSidePosition":null}`)
	m, err = c.PositionMode(context.Background())
	if err != nil {
		t.Fatalf("the mode read failed: %v", err)
	}
	if m.DualSideReported {
		t.Fatalf("a null flag was reported as stated: %+v", m)
	}
}

func TestIndependentAlgoBookAndTriggerTransport(t *testing.T) {
	f := newVenueFixture(t)
	f.on(PathOpenOrders, `[]`)
	f.on(PathOpenAlgoOrders, `[{"symbol":"BTCUSDT","algoId":9,"clientAlgoId":"x-stop","algoStatus":"NEW","orderType":"STOP_MARKET","side":"SELL","triggerPrice":"98500.1","quantity":"0.002","reduceOnly":true,"workingType":"MARK_PRICE"}]`)
	c := f.client()
	ctx := context.Background()
	if s, err := c.OpenOrders(ctx, "BTCUSDT"); err != nil || len(s) != 0 {
		t.Fatal("standard book")
	}
	a, err := c.OpenAlgoOrders(ctx, "BTCUSDT")
	if err != nil || len(a) != 1 || a[0].StopPrice != "98500.1" || !a[0].ReduceOnly {
		t.Fatalf("algo book %v %v", a, err)
	}
	f.on(PathOpenAlgoOrders, `null`)
	if _, err = c.OpenAlgoOrders(ctx, "BTCUSDT"); err == nil {
		t.Fatal("null book")
	}
	of := newOrderFixture(t)
	of.on(http.MethodPost, PathAlgoOrder, `{"algoId":9,"clientAlgoId":"x-stop","algoStatus":"NEW"}`)
	o := of.orderClient(t, activeGate())
	_, err = o.PlaceOrder(ctx, OrderRequest{Side: "SELL", Type: "STOP_MARKET", Quantity: "0.002", ClientOrderID: "x-stop", StopPrice: "98500.1", WorkingType: "MARK_PRICE", ReduceOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	b := of.Requests[0].Body
	if b.Get("triggerPrice") != "98500.1" || b.Get("clientAlgoId") != "x-stop" || b.Get("algoType") != "CONDITIONAL" || b.Has("newClientOrderId") || b.Has("stopPrice") {
		t.Fatal("invalid algo payload")
	}
}

func TestReadOnlySymbolSettingsPresence(t *testing.T) {
	f := newVenueFixture(t)
	c := f.client()
	f.on(PathSymbolConfig, `[{"symbol":"BTCUSDT","marginType":"CROSSED","leverage":5}]`)
	if s, err := c.SymbolConfig(context.Background(), "BTCUSDT"); err != nil || s.Leverage != 5 {
		t.Fatal("settings read failed", err)
	}
	f.on(PathSymbolConfig, `[{"symbol":"BTCUSDT","marginType":"CROSSED"}]`)
	if _, err := c.SymbolConfig(context.Background(), "BTCUSDT"); err == nil {
		t.Fatal("unstated leverage accepted")
	}
}
