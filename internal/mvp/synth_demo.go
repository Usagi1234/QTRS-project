package mvp

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// SyntheticVenue is a STATEFUL loopback stand-in for the two HTTP planes the
// production composition talks to (R3-06): the Demo execution REST plane
// (account, modes, filters, book, positions, standard and conditional orders,
// income, fills) and the public market REST plane (klines, mark-price klines,
// funding, open interest).
//
// It exists so the compiled binary drives the PRODUCTION assembly —
// demo.Client, demo.OrderClient, DemoVenue, DemoQuotes, PublicBars and
// DemoProcess.Run — over real HTTP, with every request signed and checked,
// instead of an alternate in-process fixture. It binds 127.0.0.1 only, holds
// no credential (the synthetic key is public and authorises nothing), and
// reaches no external host. It is not a model of Binance's matching engine:
// MARKET orders fill at the synthetic book, conditional orders never trigger.
type SyntheticVenue struct {
	mu       sync.Mutex
	ln       net.Listener
	srv      *http.Server
	scenario LoopbackScenario
	now      func() time.Time
	tf       time.Duration
	bars     []Bar
	symbol   string
	leverage int
	margin   string

	nextID    int64
	posUnits  int64 // signed position, in 1e-8 base units
	entryPx   float64
	orders    map[string]*synOrder
	algos     map[string]*synAlgo
	mutations []string
	// Requests counts every request, Unsigned the signed-path requests whose
	// signature or key did not verify (each is refused with HTTP 401).
	Requests, BadSignatures          int
	readFailuresLeft                 int
	entryUnknownLeft                 int
	protectRefuseLeft                int
	partialLeft                      int
	partialExitOnce, unknownExitOnce bool
	// cancelRefuseLeft definitively refuses (-1130) that many cancels of a
	// still-working standard order: the CANCEL latch regression.
	cancelRefuseLeft int
	// onEntry, when set, runs after an entry fill is applied and before its
	// answer is written: a shutdown landing mid-acknowledgement.
	onEntry func()
	// onProtect, when set, runs after a STOP_MARKET is accepted and before its
	// answer is written: a shutdown landing mid-protection-acknowledgement (r5).
	onProtect func()
	// lookupCorrupt, when set, rewrites the GET order lookup answer: evidence
	// that is well formed but describes no real order (r5, R4-02).
	lookupCorrupt func(row map[string]any)
}

type synOrder struct {
	ID                 int64
	Client, Side, Type string
	Orig, Exec         int64
	AvgPx              float64
	Status             string
	ReduceOnly         bool
}

type synAlgo struct {
	ID                                int64
	Client, Side, Type, Trigger, Work string
	Qty                               int64
	Status                            string
	ReduceOnly, ClosePosition         bool
}

const synUnit = 1e8

// THE OFFLINE PRICE SCALE OF EVERY SYNTHETIC SERIES IN THIS PACKAGE.
//
// It is not cosmetic. The active asset's venue step is 0.001 base units and
// its risk budget is a few tens of quote units, so a BTC-scale 100000 series
// sizes to 0.00055 base, which FLOORS TO ZERO on that step and is refused
// before any order is built: every composed lifecycle test would then pass
// through a path where nothing is ever submitted.
//
// The numbers are the OBSERVED public shape of XAUUSDT TRADIFI_PERPETUAL
// (price 3734.86, read 2026-12-13T05:18Z). The per-bar drift keeps the BTC
// fixture's own proportion (25/100000 of the base), and the half spread keeps
// its width in TICKS (ten, one tick being 0.01 here against 0.10 there), so
// the trend and the spread the gates see are the same relative values they
// were. A half spread below one tick would round to a zero-width book, which
// is not a book any venue publishes.
//
// They are a FIXTURE, not a live read and not a forecast.
const (
	synBasePx      = 3734.86
	synDriftPerBar = synBasePx * 25 / 100000
	synHalfSpread  = 0.10
)

// NewSyntheticVenue starts the synthetic planes on 127.0.0.1:0.
func NewSyntheticVenue(cfg *Config, scenario LoopbackScenario, now func() time.Time) (*SyntheticVenue, error) {
	if cfg == nil || now == nil {
		return nil, ErrConfigInvalid
	}
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		return nil, err
	}
	warmup := *cfg.Feed.WarmupBars
	if warmup < MinWarmupBars {
		warmup = MinWarmupBars
	}
	last := now().UTC().Truncate(tf)
	if scenario == ScenarioStaleFeed {
		last = last.Add(-40 * tf)
	}
	s := &SyntheticVenue{
		scenario: scenario, now: now, tf: tf, symbol: strings.ToUpper(cfg.Account.Symbol),
		bars:     SyntheticBars(warmup+4, tf, last, synBasePx, synDriftPerBar),
		leverage: *cfg.Account.ExpectedLeverage, margin: cfg.Account.ExpectedMarginType,
		nextID: 1000, orders: map[string]*synOrder{}, algos: map[string]*synAlgo{},
	}
	switch scenario {
	case ScenarioReadFailure:
		s.readFailuresLeft = 3
	case ScenarioUnknownEntry:
		s.entryUnknownLeft = 1
	case ScenarioProtectionRefused:
		s.protectRefuseLeft = 1
	case ScenarioPartialFill:
		s.partialLeft = 1
	case ScenarioRestartWithExposure:
		s.posUnits, s.entryPx = 200000, synBasePx // 0.002 base units already open, legal on the 0.001 step
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s.ln = ln
	s.srv = &http.Server{Handler: http.HandlerFunc(s.serve), ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = s.srv.Serve(ln) }()
	return s, nil
}

// BaseURL is the loopback base both planes are served on.
func (s *SyntheticVenue) BaseURL() string { return "http://" + s.ln.Addr().String() }

// Close stops the server.
func (s *SyntheticVenue) Close() error { return s.srv.Close() }

// Mutations lists every state-changing request the venue ACCEPTED, in order.
func (s *SyntheticVenue) Mutations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.mutations...)
}

// Position reports the signed synthetic position in base units.
func (s *SyntheticVenue) Position() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return float64(s.posUnits) / synUnit
}

// OpenConditional lists the client ids of the working conditional orders.
func (s *SyntheticVenue) OpenConditional() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, a := range s.algos {
		if a.Status == "NEW" {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

func units(v string) (int64, bool) {
	f, err := strconv.ParseFloat(v, 64)
	if err != nil || f < 0 || math.IsInf(f, 0) {
		return 0, false
	}
	return int64(math.Round(f * synUnit)), true
}

func qtyStr(u int64) string  { return strconv.FormatFloat(float64(u)/synUnit, 'f', 8, 64) }
func pxStr(p float64) string { return strconv.FormatFloat(p, 'f', 2, 64) }

func (s *SyntheticVenue) lastClose() float64 { return s.bars[len(s.bars)-1].Close }

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func venueErr(w http.ResponseWriter, status int, code int64, msg string) {
	writeJSON(w, status, map[string]any{"code": code, "msg": msg})
}

// signedPath reports whether the production client signs this path.
func signedPath(method, path string) bool {
	switch path {
	case demo.PathPremiumIndex, demo.PathFundingInfo, demo.PathTime, demo.PathExchangeInfo, demo.PathBookTicker, market.PathKlines,
		market.PathMarkPriceKlines, market.PathFundingRate, market.PathOpenInterestHist:
		return false
	}
	return true
}

// verify checks the key header and the HMAC-SHA256 signature over exactly the
// parameters the client signed.
func verify(r *http.Request, q url.Values) bool {
	if r.Header.Get("X-MBX-APIKEY") != demo.SyntheticAPIKey {
		return false
	}
	sig := q.Get("signature")
	if sig == "" || q.Get("timestamp") == "" {
		return false
	}
	rest := url.Values{}
	for k, v := range q {
		if k != "signature" {
			rest[k] = v
		}
	}
	mac := hmac.New(sha256.New, []byte(demo.SyntheticSecret))
	_, _ = mac.Write([]byte(rest.Encode()))
	return hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(sig))
}

func (s *SyntheticVenue) serve(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if r.Method == http.MethodPost || r.Method == http.MethodDelete {
		body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<16))
		if len(r.URL.RawQuery) > 0 {
			// Mutations must carry their parameters in the BODY only.
			venueErr(w, http.StatusBadRequest, -1104, "mutation parameters in the URL")
			return
		}
		parsed, err := url.ParseQuery(string(body))
		if err != nil {
			venueErr(w, http.StatusBadRequest, -1100, "unparsable body")
			return
		}
		q = parsed
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.Requests++
	if signedPath(r.Method, r.URL.Path) && !verify(r, q) {
		s.BadSignatures++
		venueErr(w, http.StatusUnauthorized, -1022, "signature for this request is not valid")
		return
	}
	if sym := q.Get("symbol"); sym != "" && sym != s.symbol {
		venueErr(w, http.StatusBadRequest, -1121, "invalid symbol")
		return
	}
	nowMs := s.now().UTC().UnixMilli()
	switch r.Method + " " + r.URL.Path {
	case "GET " + demo.PathPremiumIndex:
		writeJSON(w, 200, map[string]any{"symbol": s.symbol, "nextFundingTime": s.now().UTC().Truncate(synFundingInterval).Add(synFundingInterval).UnixMilli()})
	case "GET " + demo.PathFundingInfo:
		writeJSON(w, 200, []any{map[string]any{"symbol": s.symbol, "fundingIntervalHours": 8, "adjustedFundingRateCap": "0.01125", "adjustedFundingRateFloor": "-0.01125"}})
	case "GET " + demo.PathTime:
		writeJSON(w, 200, map[string]any{"serverTime": time.Now().UnixMilli()})
	case "GET " + demo.PathAccountV3, "GET " + demo.PathAccountV2:
		writeJSON(w, 200, map[string]any{"feeTier": 0, "canTrade": true, "canDeposit": true,
			"canWithdraw": true, "multiAssetsMargin": false, "tradeGroupId": -1, "updateTime": nowMs,
			"totalWalletBalance": "5000.00000000", "availableBalance": "5000.00000000",
			"totalInitialMargin": "0", "totalMaintMargin": "0", "totalUnrealizedProfit": "0"})
	case "GET " + demo.PathPositionSideDual:
		writeJSON(w, 200, map[string]any{"dualSidePosition": false})
	case "GET " + demo.PathMultiAssetMargin:
		writeJSON(w, 200, map[string]any{"multiAssetsMargin": false})
	case "GET " + demo.PathExchangeInfo:
		writeJSON(w, 200, map[string]any{"symbols": []any{map[string]any{
			"symbol": s.symbol, "status": "TRADING", "contractType": string(market.ActiveContractType()),
			"pricePrecision": 2, "quantityPrecision": 3,
			"orderTypes": []string{"LIMIT", "MARKET", "STOP_MARKET", "TAKE_PROFIT_MARKET"},
			"filters": []any{
				map[string]any{"filterType": "PRICE_FILTER", "tickSize": "0.01"},
				map[string]any{"filterType": "LOT_SIZE", "stepSize": "0.001", "minQty": "0.001", "maxQty": "600"},
				map[string]any{"filterType": "MARKET_LOT_SIZE", "maxQty": "60"},
				map[string]any{"filterType": "MIN_NOTIONAL", "notional": "5"},
			}}}})
	case "GET " + demo.PathSymbolConfig:
		writeJSON(w, 200, []any{map[string]any{"symbol": s.symbol, "marginType": s.margin, "leverage": s.leverage}})
	case "GET " + demo.PathBookTicker:
		c := s.lastClose()
		writeJSON(w, 200, map[string]any{"symbol": s.symbol, "bidPrice": pxStr(c - synHalfSpread), "bidQty": "5",
			"askPrice": pxStr(c + synHalfSpread), "askQty": "5", "time": nowMs})
	case "GET " + demo.PathPositionRiskV3:
		if s.readFailuresLeft > 0 {
			s.readFailuresLeft--
			venueErr(w, http.StatusServiceUnavailable, -1001, "synthetic read failure")
			return
		}
		mark := s.lastClose()
		upnl := (mark - s.entryPx) * float64(s.posUnits) / synUnit
		entry := s.entryPx
		if s.posUnits == 0 {
			upnl, entry = 0, 0
		}
		amt := strconv.FormatFloat(float64(s.posUnits)/synUnit, 'f', 8, 64)
		writeJSON(w, 200, []any{map[string]any{"symbol": s.symbol, "positionSide": "BOTH", "positionAmt": amt,
			"entryPrice": strconv.FormatFloat(entry, 'f', 8, 64), "markPrice": pxStr(mark),
			"unRealizedProfit": strconv.FormatFloat(upnl, 'f', 8, 64), "leverage": strconv.Itoa(s.leverage),
			"marginType": strings.ToLower(s.margin), "liquidationPrice": "0", "updateTime": nowMs}})
	case "GET " + demo.PathOpenOrders:
		rows := []any{}
		for _, o := range s.sortedOrders() {
			if o.Status == "NEW" || o.Status == "PARTIALLY_FILLED" {
				rows = append(rows, s.orderJSON(o))
			}
		}
		writeJSON(w, 200, rows)
	case "GET " + demo.PathOpenAlgoOrders:
		rows := []any{}
		for _, a := range s.sortedAlgos() {
			if a.Status == "NEW" {
				rows = append(rows, s.algoJSON(a))
			}
		}
		writeJSON(w, 200, rows)
	case "POST " + demo.PathOrder:
		s.placeOrder(w, q)
	case "DELETE " + demo.PathOrder:
		o, ok := s.orders[q.Get("origClientOrderId")]
		if !ok || !(o.Status == "NEW" || o.Status == "PARTIALLY_FILLED") {
			venueErr(w, http.StatusBadRequest, -2011, "Unknown order sent.")
			return
		}
		if s.cancelRefuseLeft > 0 {
			s.cancelRefuseLeft--
			s.mutations = append(s.mutations, "CancelRefused "+o.Client)
			venueErr(w, http.StatusBadRequest, -1130, "Data sent for parameter is not valid.")
			return
		}
		o.Status = "CANCELED"
		s.mutations = append(s.mutations, "CancelOrder "+o.Client)
		writeJSON(w, 200, s.orderJSON(o))
	case "GET " + demo.PathOrder:
		o, ok := s.orders[q.Get("origClientOrderId")]
		if !ok {
			venueErr(w, http.StatusBadRequest, -2013, "Order does not exist.")
			return
		}
		row := s.orderJSON(o)
		if s.lookupCorrupt != nil {
			s.lookupCorrupt(row)
		}
		writeJSON(w, 200, row)
	case "POST " + demo.PathAlgoOrder:
		s.placeAlgo(w, q)
	case "DELETE " + demo.PathAlgoOrder:
		a, ok := s.algos[q.Get("clientAlgoId")]
		if !ok || a.Status != "NEW" {
			venueErr(w, http.StatusBadRequest, -2011, "Unknown order sent.")
			return
		}
		a.Status = "CANCELED"
		s.mutations = append(s.mutations, "CancelOrder "+a.Client)
		writeJSON(w, 200, map[string]any{"algoId": a.ID, "clientAlgoId": a.Client, "code": "200", "msg": "success"})
	case "GET " + demo.PathAlgoOrder:
		a, ok := s.algos[q.Get("clientAlgoId")]
		if !ok {
			venueErr(w, http.StatusBadRequest, -2013, "Order does not exist.")
			return
		}
		writeJSON(w, 200, s.algoJSON(a))
	case "GET " + demo.PathIncome, "GET " + demo.PathUserTrades:
		writeJSON(w, 200, []any{})
	case "GET " + market.PathKlines, "GET " + market.PathMarkPriceKlines:
		s.klines(w, q)
	case "GET " + market.PathFundingRate:
		// Synthetic settled events, independent of forward terms.
		s.fundingHistory(w)
	case "GET " + market.PathOpenInterestHist:
		// Still ABSENT, as the in-process loopback reports it, rather than
		// invented: nothing in admission depends on open interest.
		writeJSON(w, 200, []any{})
	default:
		venueErr(w, http.StatusNotFound, -1, "synthetic venue: unsupported "+r.Method+" "+r.URL.Path)
	}
}

func (s *SyntheticVenue) sortedOrders() []*synOrder {
	out := make([]*synOrder, 0, len(s.orders))
	for _, o := range s.orders {
		out = append(out, o)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *SyntheticVenue) sortedAlgos() []*synAlgo {
	out := make([]*synAlgo, 0, len(s.algos))
	for _, a := range s.algos {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (s *SyntheticVenue) orderJSON(o *synOrder) map[string]any {
	return map[string]any{"orderId": o.ID, "clientOrderId": o.Client, "symbol": s.symbol, "status": o.Status,
		"side": o.Side, "type": o.Type, "origType": o.Type, "origQty": qtyStr(o.Orig), "executedQty": qtyStr(o.Exec),
		"avgPrice": pxStr(o.AvgPx), "price": "0", "stopPrice": "0", "reduceOnly": o.ReduceOnly,
		"closePosition": false, "positionSide": "BOTH", "workingType": "CONTRACT_PRICE", "timeInForce": "GTC",
		"updateTime": s.now().UTC().UnixMilli()}
}

func (s *SyntheticVenue) algoJSON(a *synAlgo) map[string]any {
	return map[string]any{"algoId": a.ID, "clientAlgoId": a.Client, "algoStatus": a.Status, "symbol": s.symbol,
		"side": a.Side, "orderType": a.Type, "triggerPrice": a.Trigger, "quantity": qtyStr(a.Qty),
		"workingType": a.Work, "reduceOnly": a.ReduceOnly, "closePosition": a.ClosePosition, "algoType": "CONDITIONAL"}
}

// fill applies a MARKET fill of u units on side at the synthetic book.
func (s *SyntheticVenue) fill(side string, u int64, reduceOnly bool) (int64, float64) {
	px := s.lastClose() + synHalfSpread
	sign := int64(1)
	if side == "SELL" {
		px, sign = s.lastClose()-synHalfSpread, -1
	}
	if reduceOnly {
		// A reduce-only order can only move the position toward flat.
		if s.posUnits == 0 || (s.posUnits > 0) == (sign > 0) {
			return 0, px
		}
		if abs := s.posUnits * -sign; u > abs {
			u = abs
		}
	}
	before := s.posUnits
	s.posUnits += sign * u
	switch {
	case s.posUnits == 0:
		s.entryPx = 0
	case before == 0 || (before > 0) != (s.posUnits > 0):
		s.entryPx = px
	case (before > 0) == (sign > 0):
		b, a := math.Abs(float64(before)), float64(u)
		s.entryPx = (s.entryPx*b + px*a) / (b + a)
	}
	return u, px
}

func (s *SyntheticVenue) placeOrder(w http.ResponseWriter, q url.Values) {
	id, side, typ := q.Get("newClientOrderId"), q.Get("side"), q.Get("type")
	u, ok := units(q.Get("quantity"))
	if id == "" || (side != "BUY" && side != "SELL") || typ != "MARKET" || !ok || u <= 0 {
		venueErr(w, http.StatusBadRequest, -1102, "mandatory parameter missing or invalid")
		return
	}
	if _, dup := s.orders[id]; dup {
		venueErr(w, http.StatusBadRequest, -4015, "Client order id is not valid: duplicate")
		return
	}
	reduce := q.Get("reduceOnly") == "true"
	want := u
	partial := false
	if !reduce && s.partialLeft > 0 {
		s.partialLeft--
		want, partial = u/2, true
	}
	if reduce && s.partialExitOnce {
		want = u / 2
		s.partialExitOnce = false
	}
	filled, px := s.fill(side, want, reduce)
	s.nextID++
	o := &synOrder{ID: s.nextID, Client: id, Side: side, Type: typ, Orig: u, Exec: filled, AvgPx: px, Status: "FILLED", ReduceOnly: reduce}
	switch {
	case partial:
		o.Status = "PARTIALLY_FILLED"
	case reduce && filled > 0 && filled < u:
		o.Status = "EXPIRED"
	case reduce && filled == 0:
		o.Status, o.AvgPx = "EXPIRED", 0
	}
	s.orders[id] = o
	kind := "SubmitEntry "
	if reduce {
		kind = "ClosePosition "
	}
	s.mutations = append(s.mutations, kind+id)
	if !reduce && s.onEntry != nil {
		s.onEntry()
	}
	if reduce && s.unknownExitOnce {
		s.unknownExitOnce = false
		venueErr(w, http.StatusServiceUnavailable, -1007, "Timeout waiting for response from backend server.")
		return
	}
	if !reduce && s.entryUnknownLeft > 0 {
		// The order IS applied, but the answer is the venue's own "unknown"
		// timeout: the engine must read the exchange, never resend.
		s.entryUnknownLeft--
		venueErr(w, http.StatusServiceUnavailable, -1007, "Timeout waiting for response from backend server.")
		return
	}
	writeJSON(w, 200, s.orderJSON(o))
}

func (s *SyntheticVenue) placeAlgo(w http.ResponseWriter, q url.Values) {
	id, side, typ, trig := q.Get("clientAlgoId"), q.Get("side"), q.Get("type"), q.Get("triggerPrice")
	u, ok := units(q.Get("quantity"))
	if id == "" || q.Get("algoType") != "CONDITIONAL" || (side != "BUY" && side != "SELL") || trig == "" ||
		(typ != "STOP_MARKET" && typ != "TAKE_PROFIT_MARKET") || !ok || u <= 0 {
		venueErr(w, http.StatusBadRequest, -1102, "mandatory parameter missing or invalid")
		return
	}
	if _, dup := s.algos[id]; dup {
		venueErr(w, http.StatusBadRequest, -4015, "Client order id is not valid: duplicate")
		return
	}
	if typ == "STOP_MARKET" && s.protectRefuseLeft > 0 {
		s.protectRefuseLeft--
		s.mutations = append(s.mutations, "ProtectionRefused "+id)
		venueErr(w, http.StatusBadRequest, -2021, "Order would immediately trigger.")
		return
	}
	s.nextID++
	a := &synAlgo{ID: s.nextID, Client: id, Side: side, Type: typ, Trigger: trig, Work: q.Get("workingType"),
		Qty: u, Status: "NEW", ReduceOnly: q.Get("reduceOnly") == "true", ClosePosition: q.Get("closePosition") == "true"}
	s.algos[id] = a
	s.mutations = append(s.mutations, "SubmitProtection "+id)
	if typ == "STOP_MARKET" && s.onProtect != nil {
		s.onProtect()
	}
	writeJSON(w, 200, s.algoJSON(a))
}

// Fixture cadence only.
const synFundingInterval = 8 * time.Hour

// fundingHistory serves a uniform settlement history ending at the last grid
// instant at or before the synthetic clock, in the public venue's own shape.
func (s *SyntheticVenue) fundingHistory(w http.ResponseWriter) {
	last := s.now().UTC().Truncate(synFundingInterval)
	rows := make([]any, 0, 8)
	for i := 7; i >= 0; i-- {
		at := last.Add(-time.Duration(i) * synFundingInterval)
		rows = append(rows, map[string]any{
			"symbol":      s.symbol,
			"fundingTime": at.UnixMilli(),
			"fundingRate": "0.00010000",
			"markPrice":   pxStr(s.lastClose()),
		})
	}
	writeJSON(w, 200, rows)
}

// klines serves the synthetic closed bars (and the same series as the mark
// price) inside the requested window, in the public venue's array shape.
func (s *SyntheticVenue) klines(w http.ResponseWriter, q url.Values) {
	if q.Get("interval") != "" {
		if d, err := TimeframeDuration(q.Get("interval")); err != nil || d != s.tf {
			venueErr(w, http.StatusBadRequest, -1120, "invalid interval")
			return
		}
	}
	start, _ := strconv.ParseInt(q.Get("startTime"), 10, 64)
	end, _ := strconv.ParseInt(q.Get("endTime"), 10, 64)
	limit, _ := strconv.Atoi(q.Get("limit"))
	rows := []any{}
	for _, b := range s.bars {
		open := b.OpenTimeUTC.UnixMilli()
		if (start > 0 && open < start) || (end > 0 && open > end) {
			continue
		}
		rows = append(rows, []any{open, pxStr(b.Open), pxStr(b.High), pxStr(b.Low), pxStr(b.Close),
			"10.000", b.CloseTimeExclusive.UnixMilli() - 1, "1000000.00", 100, "5.000", "500000.00", "0"})
	}
	if limit > 0 && len(rows) > limit {
		rows = rows[len(rows)-limit:]
	}
	writeJSON(w, 200, rows)
}

// syntheticStream is the loopback stand-in for the kline WebSocket: it
// connects and then stays silent until closed, so the feed is ONLINE and every
// window is reconciled from the (synthetic) REST plane.
type syntheticStream struct {
	once sync.Once
	done chan struct{}
}

func (s *syntheticStream) Recv(ctx context.Context) (StreamMessage, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, ErrWSClosed
	}
}

func (s *syntheticStream) Close() error {
	s.once.Do(func() { close(s.done) })
	return nil
}

func syntheticStreamDialer() StreamDialer {
	return func(ctx context.Context) (BarStream, error) {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return &syntheticStream{done: make(chan struct{})}, nil
	}
}

var errSyntheticRefused = errors.New("mvp: the synthetic composition is loopback-only")

func (s *SyntheticVenue) String() string {
	return fmt.Sprintf("synthetic venue %s (%s)", s.BaseURL(), s.scenario)
}

// advance moves the synthetic bar series to a new clock, as a live venue's
// closed bars move with time. The stale-feed scenario never advances.
func (s *SyntheticVenue) advance(now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.scenario == ScenarioStaleFeed {
		return
	}
	s.bars = SyntheticBars(len(s.bars), s.tf, now.UTC().Truncate(s.tf), synBasePx, synDriftPerBar)
}
