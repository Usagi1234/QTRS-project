package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// The DEMO EXECUTION client (DMVP-01).
//
// This file contains real, complete code for submitting, cancelling and
// querying orders on the Demo plane — and it is SAFE-DISABLED: every mutating
// call refuses unless two INDEPENDENT switches are both on, and a refusal
// happens before any request is built.
//
// Why implement it at all while no order is authorized? Because the alternative
// r1 chose — a stub that refuses — meant the actual submission path, the
// signing, the decimal formatting, the error classification and the unknown-
// outcome handling had never been written, let alone exercised. The dangerous
// code is the code that runs for the first time with real money behind it. It
// is written here and driven end to end against a loopback stub, so activation
// becomes a switch rather than a rewrite.
//
// What is NOT here: any default that enables itself, any retry of an uncertain
// submission, and any path that logs a credential or a signed query.

// Trading paths. Each is listed explicitly: a path that is not here cannot be
// requested, whatever a caller passes.
const (
	// PathOrder is order placement (POST), cancellation (DELETE) and query
	// (GET). The venue uses one path for all three with different methods.
	PathOrder = "/fapi/v1/order"
	// r2 (EXT-P02): the bulk "cancel every open order for a symbol" path is
	// deliberately NOT declared. Cancellation is one exact run-owned order at a
	// time (PathOrder / PathAlgoOrder DELETE); a bulk cancel could remove an
	// order this process does not own.
	// PathUserTrades lists the account's own fills (GET).
	PathUserTrades = "/fapi/v1/userTrades"
	// PathIncome lists realized PnL, commission and funding (GET).
	PathIncome = "/fapi/v1/income"
)

// tradingPaths is the allowlist for this file. It is SEPARATE from the
// read-only allowlist in client.go, which stays exactly as it was.
const PathAlgoOrder = "/fapi/v1/algoOrder"

var tradingPaths = map[string]map[string]bool{
	PathAlgoOrder:  {http.MethodPost: true, http.MethodDelete: true, http.MethodGet: true},
	PathOrder:      {http.MethodPost: true, http.MethodDelete: true, http.MethodGet: true},
	PathUserTrades: {http.MethodGet: true},
	PathIncome:     {http.MethodGet: true},
}

// mutatingMethods marks the methods that CHANGE venue state. They are the ones
// the activation gate protects; the signed GETs are reads.
var mutatingMethods = map[string]bool{http.MethodPost: true, http.MethodDelete: true}

// Execution errors.
var (
	// ErrExecutionNotActivated is the default answer of every mutating call.
	ErrExecutionNotActivated = errors.New(
		"demo: Demo order execution is NOT activated; both the runtime policy switch and the operator " +
			"environment approval must be present, and neither defaults to on")
	// ErrOrderOutcomeUnknown means the request was SENT and its outcome is not
	// known. The order may be live. Nothing may be resent until the exchange
	// has been read.
	ErrOrderOutcomeUnknown = errors.New(
		"demo: the order outcome is UNKNOWN after the request was sent; read the exchange before any resend")
	// ErrMethodNotAllowed refuses a method on an allowlisted path.
	ErrMethodNotAllowed = errors.New("demo: that HTTP method is not allowed on this path")
)

// ExecutionApprovalEnvVar is the environment variable the OPERATOR must set,
// with exactly ExecutionApprovalValue, as the second independent switch.
const ExecutionApprovalEnvVar = "QTRS_DEMO_EXECUTION_ENABLED"

// ExecutionApprovalValue is the exact value required. A truthy-looking value
// such as "1" or "true" is deliberately NOT accepted: this switch should be
// impossible to flip by accident or by a generic "enable everything" script.
const ExecutionApprovalValue = "I-AUTHORIZE-DEMO-ORDERS"

// Activation is the two-switch gate in front of every mutating call.
type Activation struct {
	// PolicyTradingEnabled mirrors trading_enabled in the runtime policy.
	PolicyTradingEnabled bool
	// OperatorApproved is the operator's environment approval.
	OperatorApproved bool
	// Note explains the current state, for a report.
	Note string
}

// LoadActivation reads the operator switch from the environment and combines it
// with the policy switch. It never writes anything and never logs the value.
func LoadActivation(policyTradingEnabled bool) Activation {
	approved := os.Getenv(ExecutionApprovalEnvVar) == ExecutionApprovalValue
	a := Activation{PolicyTradingEnabled: policyTradingEnabled, OperatorApproved: approved}
	switch {
	case policyTradingEnabled && approved:
		a.Note = "both switches are on: mutating Demo calls are permitted"
	case !policyTradingEnabled && !approved:
		a.Note = "neither the policy switch nor the operator approval is present"
	case !policyTradingEnabled:
		a.Note = "the operator approval is present but the runtime policy still has trading_enabled false"
	default:
		a.Note = "the runtime policy allows trading but the operator environment approval is absent"
	}
	return a
}

// Allows reports whether a mutating call may proceed.
func (a Activation) Allows() error {
	if a.PolicyTradingEnabled && a.OperatorApproved {
		return nil
	}
	return fmt.Errorf("%w (%s)", ErrExecutionNotActivated, a.Note)
}

// OrderClient performs signed order operations on the Demo plane.
type OrderClient struct {
	c          *Client
	activation Activation
	// Symbol pins every request to one market.
	Symbol string
	// Mutations counts the mutating requests actually issued, so a report can
	// state a number rather than an intention.
	Mutations int
}

// NewOrderClient wraps a Demo client. The returned client refuses every
// mutating call unless the activation gate permits it.
func NewOrderClient(c *Client, symbol string, activation Activation) (*OrderClient, error) {
	if c == nil {
		return nil, errors.New("demo: an order client needs a Demo client")
	}
	if strings.TrimSpace(symbol) == "" {
		return nil, errors.New("demo: an order client needs a symbol")
	}
	return &OrderClient{c: c, activation: activation, Symbol: strings.ToUpper(symbol)}, nil
}

// Activation returns the gate state, for a status report.
func (o *OrderClient) Activation() Activation { return o.activation }

// OrderRequest is one order instruction.
//
// Every number is a STRING in exact decimal form. That is not a style choice:
// a quantity or a trigger price formatted from a binary float can differ from
// the sized value by a fraction of a tick, and the venue either rejects it or,
// worse, accepts a different order than the one the risk calculation approved.
type OrderRequest struct {
	Side string
	// Type is MARKET, LIMIT, STOP_MARKET, TAKE_PROFIT_MARKET and so on.
	Type string
	// Quantity is the exact base quantity. Empty with ClosePosition true.
	Quantity string
	// Price is the exact limit price, for LIMIT orders.
	Price string
	// StopPrice is the exact trigger price, for conditional orders.
	StopPrice string
	// ClientOrderID is the STABLE identity used to look this order up after an
	// uncertain send. It is mandatory.
	ClientOrderID string
	// ReduceOnly marks an order that may only reduce exposure.
	ReduceOnly bool
	// ClosePosition asks the venue to close the whole position.
	ClosePosition bool
	// TimeInForce is GTC, IOC, FOK or GTX for a LIMIT order.
	TimeInForce string
	// WorkingType is MARK_PRICE or CONTRACT_PRICE for a trigger.
	WorkingType string
	// PriceProtect asks the venue for its own trigger sanity check.
	PriceProtect bool
}

func (r OrderRequest) validate() error {
	if strings.TrimSpace(r.ClientOrderID) == "" {
		return errors.New("demo: an order must carry a stable client order id, or an uncertain send " +
			"cannot be resolved without resending it")
	}
	switch strings.ToUpper(r.Side) {
	case "BUY", "SELL":
	default:
		return fmt.Errorf("demo: order side %q is not BUY or SELL", r.Side)
	}
	if strings.TrimSpace(r.Type) == "" {
		return errors.New("demo: an order must name its type")
	}
	if !r.ClosePosition && strings.TrimSpace(r.Quantity) == "" {
		return errors.New("demo: an order must carry an exact quantity unless it closes the position")
	}
	for _, f := range []struct{ name, v string }{
		{"quantity", r.Quantity}, {"price", r.Price}, {"stopPrice", r.StopPrice},
	} {
		if f.v == "" {
			continue
		}
		if !exactDecimal(f.v) {
			return fmt.Errorf("demo: %s %q is not an exact decimal string", f.name, f.v)
		}
	}
	return nil
}

// exactDecimal accepts only a plain decimal: digits, at most one point, no
// exponent, no sign, no spaces. "1e-4" and "0.0001000000000000001" are the
// shapes a float formatting bug produces, and both are refused here.
func exactDecimal(s string) bool {
	if s == "" || len(s) > 32 {
		return false
	}
	dot := false
	for i := 0; i < len(s); i++ {
		switch {
		case s[i] >= '0' && s[i] <= '9':
		case s[i] == '.' && !dot && i > 0 && i < len(s)-1:
			dot = true
		default:
			return false
		}
	}
	return true
}

// OrderReport is the venue's answer to an order operation, reduced to the
// fields the engine reasons about. The raw body is never retained.
type OrderReport struct {
	ExecutionID   int64   `json:"-"`
	OrderID       int64   `json:"orderId"`
	ClientOrderID string  `json:"clientOrderId"`
	Symbol        string  `json:"symbol"`
	Status        string  `json:"status"`
	Side          string  `json:"side"`
	Type          string  `json:"type"`
	OrigQty       string  `json:"origQty"`
	ExecutedQty   string  `json:"executedQty"`
	AvgPrice      string  `json:"avgPrice"`
	StopPrice     string  `json:"stopPrice"`
	ReduceOnly    bool    `json:"reduceOnly"`
	ClosePosition bool    `json:"closePosition"`
	UpdateTime    int64   `json:"updateTime"`
	RealizedPnl   *string `json:"realizedPnl,omitempty"`
}

// OrderOutcome is what is actually known after an order operation failed.
type OrderOutcome string

const (
	// OrderApplied means the venue answered and the request took effect.
	OrderApplied OrderOutcome = "APPLIED"
	// OrderTerminalReject means the venue answered with a typed refusal that
	// the identical request can never satisfy.
	OrderTerminalReject OrderOutcome = "TERMINAL_REJECT"
	// OrderRetryable means the venue answered with a typed transient condition.
	OrderRetryable OrderOutcome = "RETRYABLE"
	// OrderUnknown means the outcome cannot be proven: the order may be live.
	OrderUnknown OrderOutcome = "UNKNOWN"
)

// Venue error codes this build classifies explicitly. Anything unlisted is
// UNKNOWN, never a rejection.
var (
	terminalCodes = map[int64]bool{
		-1013: true, // invalid quantity / price precision family
		-1100: true, // illegal characters in a parameter
		-1102: true, // a mandatory parameter was empty
		-1104: true, // not all sent parameters were read
		-1111: true, // precision is over the maximum for this asset
		-1116: true, // invalid order type
		-1117: true, // invalid side
		-1121: true, // invalid symbol
		-1130: true, // invalid parameter value
		-2010: true, // new order rejected
		-2011: true, // unknown order (a cancel for something that is not there)
		-2019: true, // margin is insufficient
		-2021: true, // the order would immediately trigger
		-2022: true, // reduce-only order is rejected
		-4003: true, // quantity is less than zero
		-4046: true, // no need to change the margin type
		-4164: true, // order notional is below the minimum
		// -4411 is NOT listed here: see the dedicated, status-gated check in
		// ClassifyOrderError below (DEMO2-4411-001 correction). A plain map
		// entry would classify ANY status carrying this code as terminal,
		// including a 5xx venue fault, which must stay UNKNOWN like every
		// other 5xx.
	}
	retryableCodes = map[int64]bool{
		-1003: true, // too many requests
		-1015: true, // too many new orders
		-1021: true, // timestamp outside the recvWindow

	}
	// unknownCodes are the ones that explicitly mean "we do not know": the
	// venue timed out waiting for its own backend, so the order may exist.
	unknownCodes = map[int64]bool{
		-1000: true, -1001: true, -1006: true,
		-1007: true, // timeout waiting for a response
	}
)

// ClassifyOrderError decides what is known after a failed order operation.
//
// The DEFAULT IS UNKNOWN. An unrecognised failure is never treated as a
// rejection, because a request that has already left this process may have been
// accepted.
func ClassifyOrderError(err error) OrderOutcome {
	if err == nil {
		return OrderApplied
	}
	if errors.Is(err, ErrOrderOutcomeUnknown) {
		return OrderUnknown
	}
	// A refusal that happened BEFORE the request was built is terminal: nothing
	// was sent, so nothing can be live.
	if errors.Is(err, ErrExecutionNotActivated) || errors.Is(err, ErrPathNotAllowed) ||
		errors.Is(err, ErrHostNotAllowed) || errors.Is(err, ErrMethodNotAllowed) ||
		errors.Is(err, ErrCredentialsMissing) {
		return OrderTerminalReject
	}
	var ve *VenueError
	isVenue := errors.As(err, &ve)
	// A refused timestamp says nothing about the order: it was not processed,
	// and the clock is re-read before the next attempt. VenueError -1021 also
	// matches ErrClockSkew, so this must never be read as a terminal answer.
	if errors.Is(err, ErrClockSkew) {
		if isVenue && ve.Status != http.StatusBadRequest {
			return OrderUnknown
		}
		return OrderRetryable
	}
	if isVenue {
		switch {
		case unknownCodes[ve.Code]:
			return OrderUnknown
		case ve.Code == -4411 && ve.Status == http.StatusBadRequest:
			// DEMO2-4411-001 (correction, D24411-01/D24411-02): this build's
			// own durable evidence for this code is a synchronous HTTP 400
			// only (see demo2-order-error-evidence.json: client order id,
			// code, resolved by reconciliation to "not found, currently
			// flat" -- this does not by itself prove the order was NEVER
			// filled at any point, only that none is found now). The raw
			// venue message is never retained by this client (VenueError
			// deliberately keeps only status, code and path), so this build
			// has no message text of its own for -4411; the account-level,
			// one-time-agreement meaning is attributed to an independent,
			// third-party report of the identical code for the same kind of
			// contract (freqtrade/freqtrade#12900), not to Binance's own
			// published error-code reference, which omits this code. A 5xx,
			// or any other status, carrying this same numeric code is the
			// venue's own fault or an unrelated passthrough, not the HTTP
			// 400 this evidence and that report both describe, and must
			// fall through to the ordinary 5xx/unknown handling below like
			// every other unrecognised status -- never forced terminal on
			// the code number alone.
			return OrderTerminalReject
		case terminalCodes[ve.Code]:
			return OrderTerminalReject
		case retryableCodes[ve.Code]:
			return OrderRetryable
		}
		switch {
		case ve.Status == http.StatusTooManyRequests || ve.Status == 418:
			return OrderRetryable
		case ve.Status >= 500:
			// The venue answered with its own fault AFTER receiving the request.
			// Whether the order was accepted first is not knowable from here.
			return OrderUnknown

		}
		return OrderUnknown
	}
	return OrderUnknown
}

// PlaceOrder submits ONE order.
//
// It is NEVER retried inside this function. If the outcome is unknown, the
// caller must read the exchange — by the stable client order id — before it
// does anything else. That is the whole reason the client order id is
// mandatory.
func (o *OrderClient) PlaceOrder(ctx context.Context, r OrderRequest) (OrderReport, error) {
	if err := o.activation.Allows(); err != nil {
		return OrderReport{}, err
	}
	if err := r.validate(); err != nil {
		return OrderReport{}, err
	}
	q := url.Values{}
	q.Set("symbol", o.Symbol)
	q.Set("side", strings.ToUpper(r.Side))
	q.Set("type", strings.ToUpper(r.Type))
	q.Set("newClientOrderId", r.ClientOrderID)
	q.Set("newOrderRespType", "RESULT")
	if r.Quantity != "" {
		q.Set("quantity", r.Quantity)
	}
	if r.Price != "" {
		q.Set("price", r.Price)
	}
	if r.StopPrice != "" {
		q.Del("newClientOrderId")
		q.Del("newOrderRespType")
		q.Set("clientAlgoId", r.ClientOrderID)
		q.Set("algoType", "CONDITIONAL")
		q.Set("triggerPrice", r.StopPrice)
	}
	if r.TimeInForce != "" {
		q.Set("timeInForce", strings.ToUpper(r.TimeInForce))
	}
	if r.WorkingType != "" {
		q.Set("workingType", strings.ToUpper(r.WorkingType))
	}
	if r.ReduceOnly {
		q.Set("reduceOnly", "true")
	}
	if r.ClosePosition {
		q.Set("closePosition", "true")
	}
	if r.PriceProtect {
		q.Set("priceProtect", "TRUE")
	}
	if r.StopPrice != "" {
		var a algoReport
		if err := o.request(ctx, http.MethodPost, PathAlgoOrder, q, &a); err != nil {
			return OrderReport{}, err
		}
		if a.ClientAlgoID != r.ClientOrderID || a.AlgoID <= 0 || a.AlgoStatus == "" {
			return OrderReport{}, errors.New("demo: uncertain algo acknowledgement")
		}
		return OrderReport{OrderID: a.AlgoID, ClientOrderID: a.ClientAlgoID, Type: r.Type, Status: a.AlgoStatus, Symbol: o.Symbol, Side: r.Side, OrigQty: r.Quantity, StopPrice: r.StopPrice, ReduceOnly: r.ReduceOnly, ClosePosition: r.ClosePosition}, nil
	}
	var out OrderReport
	if err := o.request(ctx, http.MethodPost, PathOrder, q, &out); err != nil {
		return OrderReport{}, err
	}
	if out.OrderID <= 0 || out.ClientOrderID != r.ClientOrderID || out.Symbol != o.Symbol || out.Status == "" {
		return OrderReport{}, ErrOrderOutcomeUnknown
	}
	return out, nil
}

// conditionalSuffix matches the client ids the engine gives to its conditional
// (algo) protection orders: the first stop and take-profit, and every
// sequenced top-up (-s1, -t2, ...). R3-02: r3 routed only -stop/-tp to the
// conditional endpoint, so a sequenced id was cancelled on the standard one.
func IsConditionalClientID(id string) bool {
	for _, suf := range []string{"-stop", "-tp"} {
		if strings.HasSuffix(id, suf) && len(id) > len(suf) {
			return true
		}
	}
	i := strings.LastIndex(id, "-")
	if i <= 0 || i+2 > len(id) {
		return false
	}
	tag := id[i+1:]
	if tag[0] != 's' && tag[0] != 't' {
		return false
	}
	for _, c := range tag[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// ErrLookupUnverified means a lookup answer arrived but could not be proven to
// describe the requested order. It is neither presence nor absence.
var ErrLookupUnverified = errors.New("demo: the order lookup answer is not verifiable for the requested order")

// knownOrderStatus is the venue's standard order-status enum.
var knownOrderStatus = map[string]bool{"NEW": true, "PARTIALLY_FILLED": true, "FILLED": true,
	"CANCELED": true, "REJECTED": true, "EXPIRED": true, "EXPIRED_IN_MATCH": true}

// knownAlgoStatus is the venue's conditional (algo) order-status enum.
var knownAlgoStatus = map[string]bool{"NEW": true, "CANCELED": true, "TRIGGERING": true,
	"TRIGGERED": true, "FINISHED": true, "REJECTED": true, "EXPIRED": true}

// CancelOrder cancels ONE order by its stable client order id. The family
// (standard or conditional) is inferred from the engine's own id grammar.
func (o *OrderClient) CancelOrder(ctx context.Context, clientOrderID string) (OrderReport, error) {
	return o.CancelOrderFamily(ctx, clientOrderID, IsConditionalClientID(clientOrderID))
}

// algoCancelAck is the conditional endpoint's cancellation answer.
type algoCancelAck struct {
	AlgoID       int64           `json:"algoId"`
	ClientAlgoID string          `json:"clientAlgoId"`
	AlgoStatus   string          `json:"algoStatus"`
	Code         json.RawMessage `json:"code"`
}

// CancelOrderFamily cancels ONE order on the endpoint of its known family.
// An answer that does not prove THIS order was cancelled is reported as
// ErrOrderOutcomeUnknown, never as success.
func (o *OrderClient) CancelOrderFamily(ctx context.Context, clientOrderID string, conditional bool) (OrderReport, error) {
	if err := o.activation.Allows(); err != nil {
		return OrderReport{}, err
	}
	if strings.TrimSpace(clientOrderID) == "" {
		return OrderReport{}, errors.New("demo: a cancellation needs the client order id")
	}
	q := url.Values{}
	q.Set("symbol", o.Symbol)
	if conditional {
		q.Set("clientAlgoId", clientOrderID)
		var a algoCancelAck
		if err := o.request(ctx, http.MethodDelete, PathAlgoOrder, q, &a); err != nil {
			return OrderReport{}, err
		}
		code := strings.Trim(string(a.Code), `"`)
		if a.ClientAlgoID != clientOrderID || a.AlgoID <= 0 || !(a.AlgoStatus == "CANCELED" || (a.AlgoStatus == "" && code == "200")) {
			return OrderReport{}, ErrOrderOutcomeUnknown
		}
		return OrderReport{OrderID: a.AlgoID, ClientOrderID: a.ClientAlgoID, Symbol: o.Symbol, Status: "CANCELED"}, nil
	}
	q.Set("origClientOrderId", clientOrderID)
	var out OrderReport
	if err := o.request(ctx, http.MethodDelete, PathOrder, q, &out); err != nil {
		return OrderReport{}, err
	}
	if out.OrderID <= 0 || out.ClientOrderID != clientOrderID || out.Symbol != o.Symbol || out.Status != "CANCELED" {
		return OrderReport{}, ErrOrderOutcomeUnknown
	}
	return out, nil
}

// OrderByClientID looks ONE order up by its stable client order id.
//
// This is a READ, so it is not behind the activation gate: resolving an
// uncertain send must stay possible even when ordering is switched off. It
// returns found=false ONLY for the venue's "unknown order" answer on the
// standard endpoint, which is the proof that a send did NOT take effect. Any
// answer that does not describe exactly the requested order, on this symbol,
// with a known status and exact quantities, is ErrLookupUnverified (R3-05).
// A conditional id is looked up on the conditional endpoint, where no error is
// treated as proven absence.
func (o *OrderClient) OrderByClientID(ctx context.Context, clientOrderID string) (OrderReport, bool, error) {
	if strings.TrimSpace(clientOrderID) == "" {
		return OrderReport{}, false, errors.New("demo: an order lookup needs the client order id")
	}
	q := url.Values{}
	q.Set("symbol", o.Symbol)
	if IsConditionalClientID(clientOrderID) {
		q.Set("clientAlgoId", clientOrderID)
		var a algoReport
		if err := o.request(ctx, http.MethodGet, PathAlgoOrder, q, &a); err != nil {
			return OrderReport{}, false, err
		}
		if a.ClientAlgoID != clientOrderID || a.AlgoID <= 0 || a.Symbol != o.Symbol || !knownAlgoStatus[a.AlgoStatus] ||
			(a.Quantity != "" && !exactDecimal(a.Quantity)) {
			return OrderReport{}, false, ErrLookupUnverified
		}
		out := OrderReport{OrderID: a.AlgoID, ClientOrderID: a.ClientAlgoID, Symbol: a.Symbol, Status: a.AlgoStatus,
			Side: a.Side, Type: a.OrderType, OrigQty: a.Quantity, StopPrice: a.TriggerPrice,
			ReduceOnly: a.ReduceOnly, ClosePosition: a.ClosePosition}
		// A trigger is not an execution. Only the exact linked standard order
		// can provide the cumulative executed quantity of this conditional.
		raw := strings.Trim(string(a.ActualOrderID), `"`)
		if a.AlgoStatus == "TRIGGERED" || a.AlgoStatus == "FINISHED" || raw != "" && raw != "null" && raw != "0" {
			id, err := strconv.ParseInt(raw, 10, 64)
			if err != nil || id <= 0 || strconv.FormatInt(id, 10) != raw || !a.ReduceOnly || !exactDecimal(a.Quantity) {
				return OrderReport{}, false, ErrLookupUnverified
			}
			var child OrderReport
			if err := o.request(ctx, http.MethodGet, PathOrder, url.Values{"symbol": {o.Symbol}, "orderId": {raw}}, &child); err != nil {
				return OrderReport{}, false, err
			}
			if child.Symbol != o.Symbol || child.OrderID != id || child.Side != a.Side || !child.ReduceOnly || child.ClosePosition || !knownOrderStatus[child.Status] || !exactDecimal(child.OrigQty) || !exactDecimal(child.ExecutedQty) || cmpExactDecimal(child.OrigQty, a.Quantity) != 0 || lookupQuantityInconsistency(child) != "" {
				return OrderReport{}, false, ErrLookupUnverified
			}
			out.ExecutionID = id
			out.ExecutedQty = child.ExecutedQty
			out.Status = child.Status
		}
		return out, true, nil
	}
	q.Set("origClientOrderId", clientOrderID)
	var out OrderReport
	err := o.request(ctx, http.MethodGet, PathOrder, q, &out)
	if err != nil {
		var ve *VenueError
		if errors.As(err, &ve) && ve.Code == -2013 {
			// "Order does not exist": a PROVEN absence.
			return OrderReport{}, false, nil
		}
		return OrderReport{}, false, err
	}
	if out.OrderID <= 0 || out.ClientOrderID != clientOrderID || out.Symbol != o.Symbol || !knownOrderStatus[out.Status] ||
		!exactDecimal(out.OrigQty) || !exactDecimal(out.ExecutedQty) {
		return OrderReport{}, false, ErrLookupUnverified
	}
	if why := lookupQuantityInconsistency(out); why != "" {
		return OrderReport{}, false, fmt.Errorf("%w: %s", ErrLookupUnverified, why)
	}
	return out, true, nil
}

// lookupQuantityInconsistency checks the RELATION between an order's original
// and executed quantity and its status, in exact decimals (r5, R4-02). The
// format check alone accepted origQty 0 / executedQty 0.001 and origQty 0.002
// / executedQty 0.003, which describe no real order; such evidence must stay
// UNVERIFIED, never become a fill. It returns "" when consistent.
//
// A standard quantity order needs 0 < orig and 0 <= executed <= orig, and:
// NEW and REJECTED executed nothing; PARTIALLY_FILLED executed some but not
// all; FILLED executed all; CANCELED and the EXPIRED states may have executed
// anything up to orig. A close-position order carries no fixed quantity (the
// venue reports origQty 0 and fills the whole position), so only the
// quantity-free parts apply to it: NEW and REJECTED executed nothing, and
// FILLED or PARTIALLY_FILLED executed something.
func lookupQuantityInconsistency(r OrderReport) string {
	orig, exec := r.OrigQty, r.ExecutedQty
	execZero := cmpExactDecimal(exec, "0") == 0
	if r.ClosePosition {
		switch r.Status {
		case "NEW", "REJECTED":
			if !execZero {
				return fmt.Sprintf("a %s close-position order reports executedQty %s", r.Status, exec)
			}
		case "PARTIALLY_FILLED", "FILLED":
			if execZero {
				return fmt.Sprintf("a %s close-position order reports executedQty 0", r.Status)
			}
		}
		if cmpExactDecimal(orig, "0") > 0 && cmpExactDecimal(exec, orig) > 0 {
			return fmt.Sprintf("executedQty %s exceeds origQty %s", exec, orig)
		}
		return ""
	}
	if cmpExactDecimal(orig, "0") <= 0 {
		return fmt.Sprintf("a quantity order reports origQty %s", orig)
	}
	rel := cmpExactDecimal(exec, orig)
	if rel > 0 {
		return fmt.Sprintf("executedQty %s exceeds origQty %s", exec, orig)
	}
	switch r.Status {
	case "NEW", "REJECTED":
		if !execZero {
			return fmt.Sprintf("a %s order reports executedQty %s", r.Status, exec)
		}
	case "PARTIALLY_FILLED":
		if execZero || rel == 0 {
			return fmt.Sprintf("a PARTIALLY_FILLED order reports executedQty %s of origQty %s", exec, orig)
		}
	case "FILLED":
		if rel != 0 {
			return fmt.Sprintf("a FILLED order reports executedQty %s of origQty %s", exec, orig)
		}
	}
	return ""
}

// cmpExactDecimal compares two strings already accepted by exactDecimal,
// without converting them to floating point. It returns -1, 0 or +1.
func cmpExactDecimal(a, b string) int {
	ai, af := splitExactDecimal(a)
	bi, bf := splitExactDecimal(b)
	if len(ai) != len(bi) {
		if len(ai) < len(bi) {
			return -1
		}
		return 1
	}
	if c := strings.Compare(ai, bi); c != 0 {
		return c
	}
	for len(af) < len(bf) {
		af += "0"
	}
	for len(bf) < len(af) {
		bf += "0"
	}
	return strings.Compare(af, bf)
}

// splitExactDecimal returns the integer part without leading zeros and the
// fraction without trailing zeros.
func splitExactDecimal(s string) (string, string) {
	i, f, _ := strings.Cut(s, ".")
	return strings.TrimLeft(i, "0"), strings.TrimRight(f, "0")
}

// IncomeEntry is one account income record: realized PnL, commission or
// funding.
type IncomeEntry struct {
	Symbol     string `json:"symbol"`
	IncomeType string `json:"incomeType"`
	Income     string `json:"income"`
	Asset      string `json:"asset"`
	Time       int64  `json:"time"`
	TranID     int64  `json:"tranId"`
}

// Income reads the account's own realized result, commission and funding since
// an instant. It is a READ and is not gated.
//
// The engine uses this instead of estimating: r1's risk book never moved,
// because nothing ever wrote a realized figure, a fee or a funding payment into
// it.
func (o *OrderClient) Income(ctx context.Context, since time.Time, limit int) ([]IncomeEntry, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	q := url.Values{}
	q.Set("symbol", o.Symbol)
	q.Set("startTime", strconv.FormatInt(since.UTC().UnixMilli(), 10))
	q.Set("limit", strconv.Itoa(limit))
	var out []IncomeEntry
	if err := o.request(ctx, http.MethodGet, PathIncome, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// UserTrade is one of the account's own fills.
type UserTrade struct {
	Symbol          string `json:"symbol"`
	ID              int64  `json:"id"`
	OrderID         int64  `json:"orderId"`
	Side            string `json:"side"`
	Price           string `json:"price"`
	Qty             string `json:"qty"`
	RealizedPnl     string `json:"realizedPnl"`
	Commission      string `json:"commission"`
	CommissionAsset string `json:"commissionAsset"`
	Time            int64  `json:"time"`
	Maker           bool   `json:"maker"`
}

// UserTrades reads the account's own fills since an instant. It is a READ.
//
// Per-fill identity, price, quantity and commission are what make a position's
// result reconstructable; an average price alone is not.
func (o *OrderClient) UserTrades(ctx context.Context, since time.Time, limit int) ([]UserTrade, error) {
	if limit <= 0 || limit > 1000 {
		limit = 1000
	}
	q := url.Values{}
	q.Set("symbol", o.Symbol)
	q.Set("startTime", strconv.FormatInt(since.UTC().UnixMilli(), 10))
	q.Set("limit", strconv.Itoa(limit))
	var out []UserTrade
	if err := o.request(ctx, http.MethodGet, PathUserTrades, q, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// request issues ONE signed, bounded request on an allowlisted trading path.
//
// A transport failure on a MUTATING method becomes ErrOrderOutcomeUnknown,
// because the request may have been received. A transport failure on a READ is
// just a failed read.
//
// After a refused timestamp the venue clock is re-read. A READ is then repeated
// once; a mutating request is returned as a retryable refusal, never resent here.
func (o *OrderClient) request(ctx context.Context, method, path string, q url.Values, out any) error {
	err := o.requestOnce(ctx, method, path, q, out)
	if o.c.clockRefreshed(ctx, err) && !mutatingMethods[method] {
		return o.requestOnce(ctx, method, path, q, out)
	}
	return err
}

func (o *OrderClient) requestOnce(ctx context.Context, method, path string, q url.Values, out any) error {
	methods, ok := tradingPaths[path]
	if !ok {
		return fmt.Errorf("%w: %s", ErrPathNotAllowed, path)
	}
	if !methods[method] {
		return fmt.Errorf("%w: %s %s", ErrMethodNotAllowed, method, path)
	}
	mutating := mutatingMethods[method]
	if mutating {
		if err := o.activation.Allows(); err != nil {
			return err
		}
	}
	signed, err := o.c.sign(q)
	if err != nil {
		return err
	}
	base := "https://" + DemoHost
	if o.c.testBase != nil {
		base = o.c.testBase.Scheme + "://" + o.c.testBase.Host
	}
	endpoint := base + path
	var req *http.Request
	if mutating {
		// For POST and DELETE the venue reads form-encoded parameters from the
		// BODY, so the signed query — which contains the signature — never
		// appears in a URL, a proxy log or a transport error message. That is
		// where it matters most: these are the order-placing calls.
		req, err = http.NewRequestWithContext(ctx, method, endpoint, strings.NewReader(signed.Encode()))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	} else {
		// For GET the venue reads the QUERY STRING and ignores a body entirely.
		// Sending signed parameters in a GET body would produce a request that
		// is well formed, correctly signed and rejected by the venue for
		// missing its mandatory parameters.
		req, err = http.NewRequestWithContext(ctx, method, endpoint+"?"+signed.Encode(), nil)
		if err != nil {
			return err
		}
	}
	if o.c.creds == nil {
		return ErrCredentialsMissing
	}
	req.Header.Set("X-MBX-APIKEY", o.c.creds.key)

	if !mutating && o.c.BeforeRead != nil {
		if err := o.c.BeforeRead(path); err != nil {
			return err
		}
	}
	if o.c.trialDispatch != nil {
		if e := o.c.trialDispatch(method, path, q); e != nil {
			return e
		}
	}
	o.c.RequestCount++
	if mutating {
		o.Mutations++
	}
	resp, derr := o.c.hc.Do(req)
	if derr != nil {
		if errors.Is(derr, ErrRedirectRefused) {
			return ErrRedirectRefused
		}
		if mutating {
			// THE CRITICAL CASE. The request left this process and no answer
			// came back. The order may be live.
			return fmt.Errorf("%w: %s %s failed in transport (%s)", ErrOrderOutcomeUnknown, method, path,
				classifyTransport(derr))
		}
		return fmt.Errorf("demo: request to %s failed (%s)", path, classifyTransport(derr))
	}
	for k, v := range resp.Header {
		uk := strings.ToUpper(k)
		if strings.HasPrefix(uk, "X-MBX-USED-WEIGHT") || strings.HasPrefix(uk, "X-MBX-ORDER-COUNT") {
			o.c.LastWeightHeaders[uk] = strings.Join(v, ",")
		}
	}
	body, rerr := io.ReadAll(io.LimitReader(resp.Body, o.c.MaxBodyBytes+1))
	_ = resp.Body.Close()
	if rerr != nil {
		if mutating {
			return fmt.Errorf("%w: the response to %s could not be read", ErrOrderOutcomeUnknown, path)
		}
		return fmt.Errorf("demo: reading the response for %s failed", path)
	}
	if int64(len(body)) > o.c.MaxBodyBytes {
		return ErrResponseTooLarge
	}
	if resp.StatusCode != http.StatusOK {
		ve := &VenueError{Status: resp.StatusCode, Path: path}
		var ep struct {
			Code int64  `json:"code"`
			Msg  string `json:"msg"`
		}
		if json.Unmarshal(body, &ep) == nil {
			ve.Code = ep.Code
		}
		return ve
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(body, out); err != nil {
		if mutating {
			// The venue accepted it and we cannot read its answer: the order
			// state is unknown, not failed.
			return fmt.Errorf("%w: the answer to %s did not match the expected shape",
				ErrOrderOutcomeUnknown, path)
		}
		return fmt.Errorf("%w: %s", ErrVenuePayload, path)
	}
	return nil
}

type algoReport struct {
	ActualOrderID                                                                          json.RawMessage `json:"actualOrderId"`
	AlgoID                                                                                 int64
	ClientAlgoID, AlgoStatus, Symbol, Side, OrderType, TriggerPrice, Quantity, WorkingType string
	ReduceOnly, ClosePosition                                                              bool
}

// OpenAlgoOrders reads the conditional book independently of standard orders.
func (c *Client) OpenAlgoOrders(ctx context.Context, symbol string) ([]OpenOrder, error) {
	if symbol == "" {
		return nil, ErrVenuePayload
	}
	return c.readAlgoOrders(ctx, symbol)
}

// AccountAlgoOrders is read-only. Omit the symbol entirely for inventory.
func (c *Client) AccountAlgoOrders(ctx context.Context) ([]OpenOrder, error) {
	return c.readAlgoOrders(ctx, "")
}
func (c *Client) readAlgoOrders(ctx context.Context, symbol string) ([]OpenOrder, error) {
	var rows []algoReport
	q := url.Values{}
	if symbol != "" {
		q.Set("symbol", symbol)
	}
	if err := c.getJSON(ctx, PathOpenAlgoOrders, q, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, errors.New("demo: missing conditional book")
	}
	out := make([]OpenOrder, 0, len(rows))
	for _, a := range rows {
		if a.Symbol == "" || (symbol != "" && a.Symbol != symbol) || a.AlgoID <= 0 || a.ClientAlgoID == "" || a.AlgoStatus == "" || a.OrderType == "" {
			return nil, errors.New("demo: incomplete conditional order")
		}
		o := OpenOrder{Symbol: a.Symbol, OrderID: a.AlgoID, ClientOrderID: a.ClientAlgoID, Side: a.Side, Type: a.OrderType, Status: a.AlgoStatus, StopPrice: a.TriggerPrice, OrigQty: a.Quantity, ExecutedQty: "0", ReduceOnly: a.ReduceOnly, ClosePosition: a.ClosePosition}
		if a.WorkingType != "MARK_PRICE" {
			o.StopPrice = ""
		}
		out = append(out, o)
	}
	return out, nil
}
