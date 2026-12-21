package demo

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"sort"
	"strings"
	"time"
)

// This file contains every Demo read this task is authorized to perform. There
// is deliberately no counterpart for writing: see ErrWriteNotApproved.

// AccountCapability is the execution-capability snapshot of the Demo account.
// It carries no account identifier, no alias and no credential.
type AccountCapability struct {
	Endpoint          string `json:"endpoint_used"`
	FeeTier           int    `json:"fee_tier"`
	CanTrade          bool   `json:"can_trade"`
	CanDeposit        bool   `json:"can_deposit"`
	CanWithdraw       bool   `json:"can_withdraw"`
	MultiAssetsMargin bool   `json:"multi_assets_margin"`
	TradeGroupID      int64  `json:"trade_group_id"`

	TotalWalletBalance string `json:"total_wallet_balance"`
	AvailableBalance   string `json:"available_balance"`
	TotalInitialMargin string `json:"total_initial_margin"`
	TotalMaintMargin   string `json:"total_maintenance_margin"`
	TotalUnrealized    string `json:"total_unrealized_profit"`

	UpdateTimeUTC string `json:"update_time_utc,omitempty"`

	// CapabilityKeysPresent lists which of canTrade/canDeposit/canWithdraw the
	// venue payload ACTUALLY contained. A decoder turns an ABSENT boolean into
	// false, so without this a missing field is indistinguishable from a
	// withheld permission. Nothing in QTRS may read CanTrade unless
	// CapabilityReported is true.
	CapabilityKeysPresent []string `json:"capability_keys_present_in_payload"`
	CapabilityReported    bool     `json:"capability_actually_reported"`
}

type accountPayload struct {
	FeeTier            int    `json:"feeTier"`
	CanTrade           bool   `json:"canTrade"`
	CanDeposit         bool   `json:"canDeposit"`
	CanWithdraw        bool   `json:"canWithdraw"`
	MultiAssetsMargin  bool   `json:"multiAssetsMargin"`
	TradeGroupID       int64  `json:"tradeGroupId"`
	UpdateTime         int64  `json:"updateTime"`
	TotalWalletBalance string `json:"totalWalletBalance"`
	AvailableBalance   string `json:"availableBalance"`
	TotalInitialMargin string `json:"totalInitialMargin"`
	TotalMaintMargin   string `json:"totalMaintMargin"`
	TotalUnrealized    string `json:"totalUnrealizedProfit"`
}

// Account reads the execution-capability snapshot.
//
// The current endpoint is tried first. If the venue reports that this exact
// path does not exist, the previous documented version is tried ONCE and the
// endpoint actually used is reported, so the evidence never claims a semantic
// that was not observed. This is an endpoint-version probe on the SAME
// approved host: it is not a host fallback and never leaves the Demo host.
func (c *Client) Account(ctx context.Context) (AccountCapability, error) {
	out, err := c.accountAt(ctx, PathAccountV3)
	if err == nil {
		if out.CapabilityReported {
			return out, nil
		}
		// The current endpoint omits the capability booleans. Read them from
		// the previous documented version on the SAME approved host rather
		// than reporting a field the venue never sent.
		if prev, perr := c.accountAt(ctx, PathAccountV2); perr == nil && prev.CapabilityReported {
			out.CanTrade, out.CanDeposit, out.CanWithdraw = prev.CanTrade, prev.CanDeposit, prev.CanWithdraw
			out.CapabilityKeysPresent = prev.CapabilityKeysPresent
			out.CapabilityReported = true
			out.Endpoint = PathAccountV3 + " (+capability from " + PathAccountV2 + ")"
		}
		return out, nil
	}
	var ve *VenueError
	if errors.As(err, &ve) && (ve.Status == 404 || ve.Code == -1121 || ve.Code == -1102) {
		return c.accountAt(ctx, PathAccountV2)
	}
	return AccountCapability{}, err
}

// accountAt reads the capability snapshot from one specific account endpoint
// version, so a caller can compare versions instead of trusting one field.
//
// It records which capability keys the payload actually carried, because the
// current endpoint version does not carry them at all and a plain decode would
// silently report "false" for a field the venue never sent.
func (c *Client) accountAt(ctx context.Context, path string) (AccountCapability, error) {
	var raw map[string]json.RawMessage
	if err := c.getJSON(ctx, path, url.Values{}, &raw); err != nil {
		return AccountCapability{}, err
	}
	body, err := json.Marshal(raw)
	if err != nil {
		return AccountCapability{}, fmt.Errorf("%w: %s", ErrVenuePayload, path)
	}
	var p accountPayload
	if err := json.Unmarshal(body, &p); err != nil {
		return AccountCapability{}, fmt.Errorf("%w: %s", ErrVenuePayload, path)
	}
	var present []string
	for _, k := range []string{"canTrade", "canDeposit", "canWithdraw"} {
		if _, ok := raw[k]; ok {
			present = append(present, k)
		}
	}
	out := AccountCapability{
		Endpoint: path, FeeTier: p.FeeTier, CanTrade: p.CanTrade,
		CanDeposit: p.CanDeposit, CanWithdraw: p.CanWithdraw,
		MultiAssetsMargin: p.MultiAssetsMargin, TradeGroupID: p.TradeGroupID,
		TotalWalletBalance: p.TotalWalletBalance, AvailableBalance: p.AvailableBalance,
		TotalInitialMargin: p.TotalInitialMargin, TotalMaintMargin: p.TotalMaintMargin,
		TotalUnrealized:       p.TotalUnrealized,
		CapabilityKeysPresent: present,
		CapabilityReported:    len(present) == 3,
	}
	if p.UpdateTime > 0 {
		out.UpdateTimeUTC = time.UnixMilli(p.UpdateTime).UTC().Format(time.RFC3339)
	}
	return out, nil
}

// Balance is one asset's Demo balance.
type Balance struct {
	Asset            string `json:"asset"`
	Balance          string `json:"balance"`
	AvailableBalance string `json:"available_balance"`
	MarginAvailable  bool   `json:"margin_available"`
}

// Balances reads the per-asset balances. The account alias is dropped: it is
// an account identifier and is not needed for any decision here.
func (c *Client) Balances(ctx context.Context) ([]Balance, error) {
	try := func(path string) ([]Balance, error) {
		var rows []struct {
			Asset            string `json:"asset"`
			Balance          string `json:"balance"`
			AvailableBalance string `json:"availableBalance"`
			MarginAvailable  bool   `json:"marginAvailable"`
		}
		if err := c.getJSON(ctx, path, url.Values{}, &rows); err != nil {
			return nil, err
		}
		out := make([]Balance, 0, len(rows))
		for _, r := range rows {
			out = append(out, Balance{Asset: r.Asset, Balance: r.Balance,
				AvailableBalance: r.AvailableBalance, MarginAvailable: r.MarginAvailable})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Asset < out[j].Asset })
		return out, nil
	}
	out, err := try(PathBalanceV3)
	if err == nil {
		return out, nil
	}
	var ve *VenueError
	if errors.As(err, &ve) && (ve.Status == 404 || ve.Code == -1121 || ve.Code == -1102) {
		return try(PathBalanceV2)
	}
	return nil, err
}

// TradingStatus is the venue's own quantitative-rules trading status.
type TradingStatus struct {
	// Locked is true when the venue reports any indicator that currently
	// restricts trading for this account.
	Locked bool `json:"any_indicator_triggered"`
	// Indicators lists the symbols that carry triggered indicators, with the
	// indicator names only.
	Indicators map[string][]string `json:"triggered_indicators,omitempty"`
	UpdateTime string              `json:"update_time_utc,omitempty"`
}

// APITradingStatus reads the venue's API trading status indicators. A triggered
// indicator is a venue-side restriction, which is one candidate explanation of
// a refused trading capability.
func (c *Client) APITradingStatus(ctx context.Context) (TradingStatus, error) {
	var p struct {
		Indicators map[string][]struct {
			IsLocked      bool    `json:"isLocked"`
			Indicator     string  `json:"indicator"`
			Value         float64 `json:"value"`
			TriggerValue  float64 `json:"triggerValue"`
			PlannedRecvAt int64   `json:"plannedRecoverTime"`
		} `json:"indicators"`
		UpdateTime int64 `json:"updateTime"`
	}
	if err := c.getJSON(ctx, PathAPITradingStatus, url.Values{}, &p); err != nil {
		return TradingStatus{}, err
	}
	out := TradingStatus{Indicators: map[string][]string{}}
	for symbol, list := range p.Indicators {
		for _, ind := range list {
			if ind.IsLocked {
				out.Locked = true
				out.Indicators[symbol] = append(out.Indicators[symbol], ind.Indicator)
			}
		}
	}
	if p.UpdateTime > 0 {
		out.UpdateTime = time.UnixMilli(p.UpdateTime).UTC().Format(time.RFC3339)
	}
	return out, nil
}

// PositionMode reports the account's position and margin modes. These are
// ALLOWED-ACCOUNT PREREQUISITES to verify, never settings to change here.
//
// FIELD PRESENCE IS PART OF THE ANSWER. A JSON object that simply omits
// dualSidePosition decodes into a Go bool as false, which reads exactly like
// "hedge mode is off, confirmed" — and the two are not the same fact at all.
// The presence flags below make an absent field say so, so a prerequisite
// check can refuse instead of believing a default.
type PositionMode struct {
	DualSidePosition  bool `json:"dual_side_position_hedge_mode"`
	MultiAssetsMargin bool `json:"multi_assets_margin_mode"`
	// DualSideReported is whether the venue actually stated the field.
	DualSideReported bool `json:"dual_side_position_reported"`
	// MultiAssetsReported is whether the venue actually stated the field.
	MultiAssetsReported bool `json:"multi_assets_margin_reported"`
}

// Complete reports whether BOTH modes were actually stated by the venue, and
// names what is missing when they were not.
func (m PositionMode) Complete() (bool, string) {
	switch {
	case !m.DualSideReported && !m.MultiAssetsReported:
		return false, "the venue stated neither dualSidePosition nor multiAssetsMargin"
	case !m.DualSideReported:
		return false, "the venue did not state dualSidePosition, so hedge mode is UNVERIFIED rather than off"
	case !m.MultiAssetsReported:
		return false, "the venue did not state multiAssetsMargin, so the margin mode is UNVERIFIED"
	}
	return true, ""
}

// PositionMode reads the dual-side and multi-asset margin modes.
func (c *Client) PositionMode(ctx context.Context) (PositionMode, error) {
	var out PositionMode
	var dual struct {
		DualSidePosition *bool `json:"dualSidePosition"`
	}
	if err := c.getJSON(ctx, PathPositionSideDual, url.Values{}, &dual); err != nil {
		return out, err
	}
	if dual.DualSidePosition != nil {
		out.DualSidePosition = *dual.DualSidePosition
		out.DualSideReported = true
	}
	var multi struct {
		MultiAssetsMargin *bool `json:"multiAssetsMargin"`
	}
	if err := c.getJSON(ctx, PathMultiAssetMargin, url.Values{}, &multi); err != nil {
		return out, err
	}
	if multi.MultiAssetsMargin != nil {
		out.MultiAssetsMargin = *multi.MultiAssetsMargin
		out.MultiAssetsReported = true
	}
	return out, nil
}

// Position is one open position leg, reduced to what a risk decision needs.
type Position struct {
	Symbol           string `json:"symbol"`
	PositionSide     string `json:"position_side"`
	PositionAmt      string `json:"position_amount"`
	EntryPrice       string `json:"entry_price"`
	MarkPrice        string `json:"mark_price"`
	UnrealizedProfit string `json:"unrealized_profit"`
	Leverage         string `json:"leverage"`
	MarginType       string `json:"margin_type"`
	LiquidationPrice string `json:"liquidation_price"`
	UpdateTimeUTC    string `json:"update_time_utc,omitempty"`
}

// Positions reads the current position risk for one symbol.
func (c *Client) Positions(ctx context.Context, symbol string) ([]Position, error) {
	q := url.Values{}
	if strings.TrimSpace(symbol) != "" {
		q.Set("symbol", symbol)
	}
	try := func(path string) ([]Position, error) {
		var rows []struct {
			Symbol           string `json:"symbol"`
			PositionSide     string `json:"positionSide"`
			PositionAmt      string `json:"positionAmt"`
			EntryPrice       string `json:"entryPrice"`
			MarkPrice        string `json:"markPrice"`
			UnRealizedProfit string `json:"unRealizedProfit"`
			Leverage         string `json:"leverage"`
			MarginType       string `json:"marginType"`
			LiquidationPrice string `json:"liquidationPrice"`
			UpdateTime       int64  `json:"updateTime"`
		}
		if err := c.getJSON(ctx, path, q, &rows); err != nil {
			return nil, err
		}
		if rows == nil {
			return nil, ErrVenuePayload
		}
		out := make([]Position, 0, len(rows))
		for _, r := range rows {
			p := Position{
				Symbol: r.Symbol, PositionSide: r.PositionSide, PositionAmt: r.PositionAmt,
				EntryPrice: r.EntryPrice, MarkPrice: r.MarkPrice, UnrealizedProfit: r.UnRealizedProfit,
				Leverage: r.Leverage, MarginType: r.MarginType, LiquidationPrice: r.LiquidationPrice,
			}
			if r.UpdateTime > 0 {
				p.UpdateTimeUTC = time.UnixMilli(r.UpdateTime).UTC().Format(time.RFC3339)
			}
			out = append(out, p)
		}
		return out, nil
	}
	out, err := try(PathPositionRiskV3)
	if err == nil {
		return out, nil
	}
	var ve *VenueError
	if errors.As(err, &ve) && (ve.Status == 404 || ve.Code == -1121 || ve.Code == -1102) {
		return try(PathPositionRiskV2)
	}
	return nil, err
}

// OpenOrder represents one resting order.
type OpenOrder struct {
	Symbol        string `json:"symbol"`
	OrderID       int64  `json:"order_id"`
	ClientOrderID string `json:"client_order_id"`
	Side          string `json:"side"`
	PositionSide  string `json:"position_side"`
	Type          string `json:"type"`
	OrigType      string `json:"orig_type"`
	Status        string `json:"status"`
	Price         string `json:"price"`
	StopPrice     string `json:"stop_price"`
	OrigQty       string `json:"orig_qty"`
	ExecutedQty   string `json:"executed_qty"`
	ReduceOnly    bool   `json:"reduce_only"`
	ClosePosition bool   `json:"close_position"`
	WorkingType   string `json:"working_type"`
	TimeInForce   string `json:"time_in_force"`
	UpdateTimeUTC string `json:"update_time_utc,omitempty"`
}

// IsConditional reports whether this order is a conditional (trigger) order,
// which is how native protection is expressed on USDⓈ-M futures.
func (o OpenOrder) IsConditional() bool {
	t := strings.ToUpper(o.OrigType)
	if t == "" {
		t = strings.ToUpper(o.Type)
	}
	switch t {
	case "STOP", "STOP_MARKET", "TAKE_PROFIT", "TAKE_PROFIT_MARKET", "TRAILING_STOP_MARKET":
		return true
	}
	return false
}

// IsProtective reports whether this order reduces or closes exposure, which is
// what makes it protection rather than an entry.
func (o OpenOrder) IsProtective() bool {
	return o.ReduceOnly || o.ClosePosition
}

// OpenOrders reads the standard book only.
func (c *Client) OpenOrders(ctx context.Context, symbol string) ([]OpenOrder, error) {
	q := url.Values{}
	if strings.TrimSpace(symbol) != "" {
		q.Set("symbol", symbol)
	}
	var rows []struct {
		Symbol        string `json:"symbol"`
		OrderID       int64  `json:"orderId"`
		ClientOrderID string `json:"clientOrderId"`
		Side          string `json:"side"`
		PositionSide  string `json:"positionSide"`
		Type          string `json:"type"`
		OrigType      string `json:"origType"`
		Status        string `json:"status"`
		Price         string `json:"price"`
		StopPrice     string `json:"stopPrice"`
		OrigQty       string `json:"origQty"`
		ExecutedQty   string `json:"executedQty"`
		ReduceOnly    bool   `json:"reduceOnly"`
		ClosePosition bool   `json:"closePosition"`
		WorkingType   string `json:"workingType"`
		TimeInForce   string `json:"timeInForce"`
		UpdateTime    int64  `json:"updateTime"`
	}
	if err := c.getJSON(ctx, PathOpenOrders, q, &rows); err != nil {
		return nil, err
	}
	if rows == nil {
		return nil, ErrVenuePayload
	}
	out := make([]OpenOrder, 0, len(rows))
	for _, r := range rows {
		o := OpenOrder{
			Symbol: r.Symbol, OrderID: r.OrderID, ClientOrderID: r.ClientOrderID,
			Side: r.Side, PositionSide: r.PositionSide, Type: r.Type, OrigType: r.OrigType,
			Status: r.Status, Price: r.Price, StopPrice: r.StopPrice, OrigQty: r.OrigQty,
			ExecutedQty: r.ExecutedQty, ReduceOnly: r.ReduceOnly, ClosePosition: r.ClosePosition,
			WorkingType: r.WorkingType, TimeInForce: r.TimeInForce,
		}
		if r.UpdateTime > 0 {
			o.UpdateTimeUTC = time.UnixMilli(r.UpdateTime).UTC().Format(time.RFC3339)
		}
		out = append(out, o)
	}
	return out, nil
}

// SymbolFilters are the exchange filters that bind every submission. They must
// be re-read at submission time, never cached across a session.
type SymbolFilters struct {
	Symbol            string `json:"symbol"`
	Status            string `json:"status"`
	ContractType      string `json:"contract_type"`
	PricePrecision    int    `json:"price_precision"`
	QuantityPrecision int    `json:"quantity_precision"`
	TickSize          string `json:"tick_size"`
	StepSize          string `json:"step_size"`
	MinQty            string `json:"min_qty"`
	MaxQty            string `json:"max_qty"`
	MinNotional       string `json:"min_notional"`
	MarketMaxQty      string `json:"market_max_qty"`
	OrderTypes        string `json:"order_types"`
	// Provenance of the read these filters came from: the host that answered,
	// when it answered, and the SHA-256 of the exact payload parsed. A filter
	// set without provenance cannot be audited after the fact.
	Host          string    `json:"host,omitempty"`
	FetchedAtUTC  time.Time `json:"fetched_at_utc,omitempty"`
	PayloadSHA256 string    `json:"payload_sha256,omitempty"`
}

// ExchangeFilters reads the Demo exchange filters for one symbol. This is a
// public path: it carries no credential.
func (c *Client) ExchangeFilters(ctx context.Context, symbol string) (SymbolFilters, error) {
	var p struct {
		Symbols []struct {
			Symbol            string   `json:"symbol"`
			Status            string   `json:"status"`
			ContractType      string   `json:"contractType"`
			PricePrecision    int      `json:"pricePrecision"`
			QuantityPrecision int      `json:"quantityPrecision"`
			OrderTypes        []string `json:"orderTypes"`
			Filters           []map[string]any
		} `json:"symbols"`
	}
	var proof ReadProvenance
	if err := c.readJSON(ctx, PathExchangeInfo, url.Values{"symbol": {symbol}}, &p, &proof); err != nil {
		return SymbolFilters{}, err
	}
	for _, s := range p.Symbols {
		if !strings.EqualFold(s.Symbol, symbol) {
			continue
		}
		out := SymbolFilters{
			Symbol: s.Symbol, Status: s.Status, ContractType: s.ContractType,
			PricePrecision: s.PricePrecision, QuantityPrecision: s.QuantityPrecision,
			OrderTypes: strings.Join(s.OrderTypes, ","),
		}
		for _, f := range s.Filters {
			str := func(k string) string {
				if v, ok := f[k].(string); ok {
					return v
				}
				return ""
			}
			switch f["filterType"] {
			case "PRICE_FILTER":
				out.TickSize = str("tickSize")
			case "LOT_SIZE":
				out.StepSize, out.MinQty, out.MaxQty = str("stepSize"), str("minQty"), str("maxQty")
			case "MARKET_LOT_SIZE":
				out.MarketMaxQty = str("maxQty")
			case "MIN_NOTIONAL":
				out.MinNotional = str("notional")
			}
		}
		// The provenance of THIS read, carried with the filters it produced.
		out.Host, out.FetchedAtUTC = proof.Host, proof.AtUTC
		out.PayloadSHA256 = proof.PayloadSHA256
		return out, nil
	}
	return SymbolFilters{}, fmt.Errorf("%w: symbol %s absent from exchangeInfo", ErrVenuePayload, symbol)
}

// CommissionRate is the account's taker and maker fee for one symbol.
type CommissionRate struct {
	Symbol string `json:"symbol"`
	Maker  string `json:"maker_commission_rate"`
	Taker  string `json:"taker_commission_rate"`
}

// CommissionRate reads the per-symbol commission rate.
func (c *Client) CommissionRate(ctx context.Context, symbol string) (CommissionRate, error) {
	var p struct {
		Symbol string `json:"symbol"`
		Maker  string `json:"makerCommissionRate"`
		Taker  string `json:"takerCommissionRate"`
	}
	if err := c.getJSON(ctx, PathCommissionRate, url.Values{"symbol": {symbol}}, &p); err != nil {
		return CommissionRate{}, err
	}
	return CommissionRate{Symbol: p.Symbol, Maker: p.Maker, Taker: p.Taker}, nil
}

// LeverageLimit is the account's leverage bracket head for one symbol.
type LeverageLimit struct {
	Symbol      string `json:"symbol"`
	MaxLeverage int    `json:"max_initial_leverage"`
	NotionalCap string `json:"notional_cap"`
}

// LeverageBracket reads the leverage bracket. It is a READ: leverage is never
// changed by this package.
func (c *Client) LeverageBracket(ctx context.Context, symbol string) (LeverageLimit, error) {
	var rows []struct {
		Symbol   string `json:"symbol"`
		Brackets []struct {
			InitialLeverage int     `json:"initialLeverage"`
			NotionalCap     float64 `json:"notionalCap"`
		} `json:"brackets"`
	}
	if err := c.getJSON(ctx, PathLeverageBracket, url.Values{"symbol": {symbol}}, &rows); err != nil {
		return LeverageLimit{}, err
	}
	for _, r := range rows {
		if !strings.EqualFold(r.Symbol, symbol) || len(r.Brackets) == 0 {
			continue
		}
		return LeverageLimit{
			Symbol: r.Symbol, MaxLeverage: r.Brackets[0].InitialLeverage,
			NotionalCap: fmt.Sprintf("%.0f", r.Brackets[0].NotionalCap),
		}, nil
	}
	return LeverageLimit{}, fmt.Errorf("%w: no leverage bracket for %s", ErrVenuePayload, symbol)
}

// SymbolConfig is a signed read. Flat accounts may have no position-risk row.
type SymbolConfig struct {
	Symbol     string
	MarginType string
	Leverage   int
}

func (c *Client) SymbolConfig(ctx context.Context, symbol string) (SymbolConfig, error) {
	var rows []SymbolConfig
	if err := c.getJSON(ctx, PathSymbolConfig, url.Values{"symbol": {symbol}}, &rows); err != nil {
		return SymbolConfig{}, err
	}
	if len(rows) != 1 || rows[0].Symbol != symbol || rows[0].Leverage <= 0 || rows[0].MarginType == "" {
		return SymbolConfig{}, ErrVenuePayload
	}
	return rows[0], nil
}
