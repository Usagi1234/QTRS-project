package mvp

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// The risk engine is deterministic: the same state and the same inputs always
// produce the same decision, and every refusal names its bound.
//
// The central rule from the review amendments: a PENDING, PARTIALLY FILLED or
// AMBIGUOUS entry holds risk capacity until the exchange has been reconciled.
// Capacity is released by reconciliation, never by optimism.

// Side is the direction of exposure.
type Side string

const (
	SideLong  Side = "LONG"
	SideShort Side = "SHORT"
	SideFlat  Side = "FLAT"
)

// SlotState is the lifecycle of the single position slot.
type SlotState string

const (
	// SlotFree means no entry intent, no order and no exposure exists.
	SlotFree SlotState = "FREE"
	// SlotIntentDurable means the entry intent is committed locally but no
	// order has been sent yet.
	SlotIntentDurable SlotState = "INTENT_DURABLE"
	// SlotPending means an entry order was sent and is not fully resolved.
	SlotPending SlotState = "PENDING"
	// SlotPartiallyFilled means some quantity is filled and more may fill.
	SlotPartiallyFilled SlotState = "PARTIALLY_FILLED"
	// SlotFilled means the entry is fully filled.
	SlotFilled SlotState = "FILLED"
	// SlotAmbiguous means the outcome of a send or a commit is UNKNOWN and
	// must be reconciled against the exchange before anything else happens.
	SlotAmbiguous SlotState = "AMBIGUOUS_UNKNOWN"
	// SlotClosing means an exit or flatten is in flight.
	SlotClosing SlotState = "CLOSING"
)

// HoldsCapacity reports whether this state occupies the single position slot.
// Everything except FREE does, including every uncertain state.
func (s SlotState) HoldsCapacity() bool { return s != SlotFree }

// ProtectionState is the confirmed native protection for the FILLED quantity.
type ProtectionState struct {
	// StopConfirmed and TakeProfitConfirmed are true only after the exchange
	// has confirmed a resting reduce-only or close-position order.
	StopConfirmed       bool
	TakeProfitConfirmed bool
	// CoveredBaseQty is the quantity covered by VALID, ACTIVE, CORRECTLY SIDED
	// STOP orders ONLY.
	//
	// A take-profit quantity is NOT protection and is never added here. r1
	// summed every reduce-only order, so a position of 1 with a 0.4 stop and a
	// 0.6 take-profit reported coverage 1 and protected=true: in a move against
	// the position, 0.6 of it had no stop at all.
	CoveredBaseQty float64
	// TakeProfitBaseQty is the quantity a take-profit covers. It is tracked
	// separately and deliberately kept out of every protection decision.
	TakeProfitBaseQty float64
	// StopPrice is the trigger price the EXCHANGE reports for the resting stop.
	// A stop with no usable trigger price is not protection, whatever its
	// acknowledgement said.
	StopPrice float64
	// StopOrderIDs are the exchange order identities the coverage is derived
	// from, so a claim of protection can be checked against the venue.
	StopOrderIDs []string
	// UnprotectedSince is when a filled quantity first lacked protection.
	UnprotectedSince time.Time
	// UnreadSince is when the exchange became unreadable while a verified stop
	// covered the whole position. That stop rests at the exchange and works
	// without this process, so the position is held and watched, not closed. The
	// next complete read clears it and judges the coverage afresh.
	UnreadSince time.Time
	// LastVerifiedUTC is when coverage was last established from an actual
	// exchange read rather than from an acknowledgement.
	LastVerifiedUTC time.Time
}

// Covers reports whether confirmed protection covers the given filled
// quantity. A partial fill that grew beyond the protected quantity is NOT
// covered, which is exactly the partial-fill-to-stop race the MVP must handle.
//
// Three things must hold together: a confirmed stop, a usable trigger price,
// and stop coverage at least the filled quantity. Any one of them missing means
// the position is unprotected.
func (p ProtectionState) Covers(filledBaseQty float64) bool {
	if !p.StopConfirmed {
		return false
	}
	if p.StopPrice <= 0 || isNaNOrInf(p.StopPrice) {
		return false
	}
	if filledBaseQty <= 0 {
		return true
	}
	return p.CoveredBaseQty+1e-12 >= filledBaseQty
}

// Exposure is the current position slot.
type Exposure struct {
	State SlotState
	Side  Side
	// PositionID identifies this exposure for correlation across a snapshot, an
	// AI management call, a recorded decision and a fill.
	PositionID string
	IntentID   string
	ClientID   string
	EntryPrice float64
	// UnrealizedQuote is the venue's own unrealized figure for this exposure,
	// written by reconciliation from the exchange read.
	UnrealizedQuote float64
	// PlannedStopPrice and PlannedTakeProfit are the ENRICHED, persisted
	// protective prices for this exposure. Protection is placed from these, not
	// from a caller's copy of the original intent.
	PlannedStopPrice  float64
	PlannedTakeProfit float64
	// PendingBaseQty is quantity that is requested but not known to be filled.
	PendingBaseQty float64
	// FilledBaseQty is quantity the exchange has confirmed as filled.
	FilledBaseQty float64
	OpenedUTC     time.Time
	Protection    ProtectionState
	// ReconciledUTC is the last time this slot was reconciled against the
	// exchange. An ambiguous slot may only be released by a later
	// reconciliation.
	ReconciledUTC time.Time

	// EmergencyUnresolved marks exposure that the bounded protective machinery
	// could NOT resolve: a definitively refused exit, an unprovable flat, a
	// residual entry order that could not be cancelled. It is an explicit
	// terminal state that is reported, never a silent retry loop and never an
	// indefinite hold.
	EmergencyUnresolved bool
	EmergencyReason     string
}

// NotionalQuote is pending plus filled notional: a pending order consumes risk
// capacity exactly like a filled one.
func (e Exposure) NotionalQuote(price float64) float64 {
	if price <= 0 {
		price = e.EntryPrice
	}
	return (e.PendingBaseQty + e.FilledBaseQty) * price
}

// Accounting is the money and activity state the risk bounds are applied to.
type Accounting struct {
	// UTCDay is the day these daily counters belong to. A new UTC day resets
	// the daily counters; a session does not.
	UTCDay string

	// SESSION-SCOPED result. These fields belong to the running session and are
	// NOT reset by a UTC day roll: a session that is 9 quote units down at
	// 23:59 is still 9 down at 00:01, and r1 resetting them at midnight removed
	// the session loss limit precisely when a position was open across the
	// boundary.
	RealizedQuote float64
	// UnrealizedQuote is the venue's own unrealized figure for current
	// exposure, written by reconciliation. It belongs to neither window
	// exclusively: it is the current mark-to-market and counts in both.
	UnrealizedQuote float64
	FeesQuote       float64
	FundingQuote    float64

	// DAY-SCOPED result, in the UTC day named by UTCDay. These are what the day
	// roll resets.
	DayRealizedQuote float64
	DayFeesQuote     float64
	DayFundingQuote  float64

	// OrdersToday and OrdersSession count EVERY venue order attempt — entry,
	// stop, take-profit, cancel and exit alike. r1 counted one order for a
	// sequence of three actual submissions.
	OrdersToday   int
	OrdersSession int
	// EntryOrders* and ProtectiveOrders* split that total by purpose, because
	// the entry quota must never be able to block a protective action.
	EntryOrdersToday      int
	EntryOrdersSession    int
	ProtectiveOrdersToday int
	ProtectiveOrdersSess  int

	AICallsToday        int
	AICallsSession      int
	AITokensToday       int
	AITokensSession     int
	AICostUSDToday      float64
	AIRetries           int
	AIUsageUnknownCalls int

	SessionStartUTC time.Time
	SessionID       string
}

// NetQuote is the SESSION result after fees and funding. Fees and funding are
// costs, so they reduce the result.
func (a Accounting) NetQuote() float64 {
	return a.RealizedQuote + a.UnrealizedQuote - a.FeesQuote - a.FundingQuote
}

// LossQuote is the positive magnitude of a net SESSION loss, or zero when in
// profit.
func (a Accounting) LossQuote() float64 {
	if n := a.NetQuote(); n < 0 {
		return -n
	}
	return 0
}

// DailyNetQuote is the result for the current UTC day, on its own base.
func (a Accounting) DailyNetQuote() float64 {
	return a.DayRealizedQuote + a.UnrealizedQuote - a.DayFeesQuote - a.DayFundingQuote
}

// DailyLossQuote is the positive magnitude of the current UTC day's net loss.
// It is measured on a base of its own, so the daily and the session limit can
// never be satisfied by the same number.
func (a Accounting) DailyLossQuote() float64 {
	if n := a.DailyNetQuote(); n < 0 {
		return -n
	}
	return 0
}

// RecordOrderAttempt counts one ACTUAL venue order attempt, whatever its
// outcome. An attempt that was sent and rejected still happened.
func (a *Accounting) RecordOrderAttempt(protective bool) {
	a.OrdersToday++
	a.OrdersSession++
	if protective {
		a.ProtectiveOrdersToday++
		a.ProtectiveOrdersSess++
		return
	}
	a.EntryOrdersToday++
	a.EntryOrdersSession++
}

// ApplyRealized books a realized result, its fees and its funding on BOTH the
// session and the day base in one place, so the two can never drift apart.
func (a *Accounting) ApplyRealized(realized, fees, funding float64) {
	for _, v := range []float64{realized, fees, funding} {
		if isNaNOrInf(v) {
			return
		}
	}
	a.RealizedQuote += realized
	a.DayRealizedQuote += realized
	a.FeesQuote += fees
	a.DayFeesQuote += fees
	a.FundingQuote += funding
	a.DayFundingQuote += funding
}

// Quote is the live market context at submission time. It is re-read for every
// submission: filters and prices are never cached across a decision.
type Quote struct {
	// DemoBid and DemoAsk are the EXECUTION venue's quotes.
	DemoBid float64
	DemoAsk float64
	// PublicMark is the public production mark price the snapshot came from.
	// It is a different plane from the Demo quotes and is compared, never
	// mixed.
	PublicMark float64
	// DecisionPrice is the price the decision was made at.
	DecisionPrice float64
	AsOfUTC       time.Time

	// Symbol binds the quote to a market. A quote with no symbol cannot be
	// proven to describe the market being traded.
	Symbol string
	// Source names the plane the Demo quotes came from.
	Source string

	// Filters are the exchange's conformity rules in EXACT decimals, re-read at
	// submission. They are never cached across a decision.
	Filters FilterSet
}

// Validate refuses a quote that must not produce a submission.
//
// Every one of these checks exists because r1 accepted the case: a NaN bid
// produced an all-NaN plan, a quote dated an hour in the future passed the
// staleness test because the age was negative, and a crossed book passed the
// spread test because the spread was negative. A comparison against an
// unvalidated number is not a check.
func (q Quote) Validate(cfg *Config, now time.Time) error {
	if strings.TrimSpace(q.Symbol) == "" {
		return fmt.Errorf("%w: the quote carries no symbol", ErrInvalidQuote)
	}
	if !strings.EqualFold(q.Symbol, cfg.Account.Symbol) {
		return fmt.Errorf("%w: the quote is for %q, not the configured %q", ErrInvalidQuote,
			q.Symbol, cfg.Account.Symbol)
	}
	for _, p := range []struct {
		name string
		v    float64
	}{
		{"demo_bid", q.DemoBid}, {"demo_ask", q.DemoAsk},
		{"public_mark", q.PublicMark}, {"decision_price", q.DecisionPrice},
	} {
		if err := requireFinite(p.v, p.name); err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidQuote, err)
		}
		if p.v <= 0 || p.v > maxPlausiblePrice {
			return fmt.Errorf("%w: %s=%v is not a usable price", ErrInvalidQuote, p.name, p.v)
		}
	}
	// A crossed book — bid at or above ask — is not a tradable market. It means
	// a stale side, two different sources merged, or a venue fault.
	if q.DemoBid >= q.DemoAsk {
		return fmt.Errorf("%w: the book is crossed (bid %v is at or above ask %v), which is never a "+
			"tradable market", ErrInvalidQuote, q.DemoBid, q.DemoAsk)
	}
	if q.AsOfUTC.IsZero() {
		return fmt.Errorf("%w: the quote carries no read time, so its freshness is unknown",
			ErrInvalidQuote)
	}
	// Future-dated is checked SEPARATELY from stale: a negative age is not
	// freshness, it is a broken clock or a forged timestamp.
	if q.AsOfUTC.UTC().After(now.UTC()) {
		return fmt.Errorf("%w: the quote is dated %s, in the future relative to the clock %s",
			ErrInvalidQuote, q.AsOfUTC.UTC().Format(time.RFC3339), now.UTC().Format(time.RFC3339))
	}
	if age := now.UTC().Sub(q.AsOfUTC.UTC()); age > *cfg.Risk.MaxDataAge {
		return fmt.Errorf("%w: the quote is %s old, beyond max_data_age %s", ErrInvalidQuote,
			age.Round(time.Millisecond), cfg.Risk.MaxDataAge)
	}
	// Filters must be complete and fresh, with no "missing filter means
	// unrestricted" shortcut.
	if err := q.Filters.Validate(cfg.Account.Symbol, now, *cfg.Risk.MaxDataAge); err != nil {
		return err
	}
	return nil
}

// SpreadBps is the Demo book spread in basis points.
func (q Quote) SpreadBps() float64 {
	mid := q.Mid()
	if mid <= 0 {
		return math.Inf(1)
	}
	return (q.DemoAsk - q.DemoBid) / mid * 10000
}

// Mid is the Demo mid price.
func (q Quote) Mid() float64 {
	if q.DemoBid <= 0 || q.DemoAsk <= 0 {
		return 0
	}
	return (q.DemoBid + q.DemoAsk) / 2
}

// BasisBps is the public-production versus Demo price basis.
func (q Quote) BasisBps() float64 {
	mid := q.Mid()
	if mid <= 0 || q.PublicMark <= 0 {
		return math.Inf(1)
	}
	return (q.PublicMark - mid) / mid * 10000
}

// SlippageBps is how far the market moved from the decision price.
func (q Quote) SlippageBps() float64 {
	if q.DecisionPrice <= 0 {
		return math.Inf(1)
	}
	mid := q.Mid()
	if mid <= 0 {
		return math.Inf(1)
	}
	return math.Abs(mid-q.DecisionPrice) / q.DecisionPrice * 10000
}

// Prerequisites is the verified account state. Every field is a READ.
type Prerequisites struct {
	CanTrade           bool
	CanTradeReported   bool
	LeverageVerified   int
	MarginTypeVerified string
	HedgeModeVerified  bool
	// MarginModeVerified is the venue-reported multiAssetsMargin value. This
	// task supports single-asset (non-portfolio) margin only, mirroring the
	// one-way-mode-only constraint on HedgeModeVerified.
	MarginModeVerified bool
	// HedgeModeReported and MarginModeReported are whether the venue actually
	// STATED each mode. An omitted boolean decodes as false, which reads just
	// like a confirmed "off"; these flags keep the two apart.
	HedgeModeReported  bool
	MarginModeReported bool
	SymbolTradable     bool
	// ReconciledUTC is when positions AND orders were last reconciled.
	ReconciledUTC time.Time
	// StandardOrdersSeen and ConditionalOrdersSeen record that BOTH kinds were
	// actually reconciled, not just one.
	StandardOrdersSeen    bool
	ConditionalOrdersSeen bool
}

// Health is the operational state of the dependencies.
type Health struct {
	AIAvailable       bool
	DatabaseAvailable bool
	FeedUsable        bool
	// FeedLive is the feed alone, without the age of the last closed candle.
	// It is reported, never used to admit an entry.
	FeedLive bool
	// ControlState is STARTED or STOPPED.
	ControlState string
	// SessionExpired is true when the session exceeded its configured bound.
	SessionExpired bool
}

// Control states.
const (
	ControlStarted = "STARTED"
	ControlStopped = "STOPPED"
)

// Gate is the decision of the risk engine.
type Gate struct {
	// NewEntryAllowed is whether a NEW position may be opened.
	NewEntryAllowed bool `json:"new_entry_allowed"`
	// EntryBlockers lists every reason a new entry is refused.
	EntryBlockers []string `json:"entry_blockers,omitempty"`
	// ExposureManagementAllowed is ALWAYS true. It exists so a report can
	// state the invariant explicitly rather than leaving it implied.
	ExposureManagementAllowed bool `json:"exposure_management_allowed"`
	// RequiresReconciliation means the slot cannot be used or released until
	// the exchange has been re-read.
	RequiresReconciliation bool `json:"requires_reconciliation"`
	// EmergencyExitRequired means protection is missing or unconfirmed beyond
	// the configured bound and the deterministic exit must run — independently
	// of any model.
	EmergencyExitRequired bool   `json:"emergency_exit_required"`
	EmergencyReason       string `json:"emergency_reason,omitempty"`
}

// EvaluateGate decides whether a new entry is allowed, and whether the
// deterministic emergency exit must run.
//
// Exposure management is never blocked: every blocker below applies to NEW
// entries only. That is the invariant the review amendments require, and it is
// asserted by the gate's own output field.
func EvaluateGate(cfg *Config, s Snapshot, e Exposure, a Accounting, p Prerequisites, h Health,
	now time.Time) Gate {
	g := Gate{NewEntryAllowed: true, ExposureManagementAllowed: true}
	block := func(f string, args ...any) {
		g.NewEntryAllowed = false
		g.EntryBlockers = append(g.EntryBlockers, fmt.Sprintf(f, args...))
	}

	if !*cfg.TradingEnabled {
		block("trading_enabled is false in the runtime policy")
	}
	if h.ControlState != ControlStarted {
		block("the control session is %s: only /start admits new entries", orUnknown(h.ControlState))
	}
	if h.SessionExpired {
		block("the control session has expired (max_session_duration %s)", cfg.Risk.MaxSessionDuration.String())
	}
	if !h.AIAvailable {
		block("the AI decision path is unavailable, so no new entry is proposed")
	}
	if !h.DatabaseAvailable {
		block("the recording database is unavailable, so an entry intent cannot be durably confirmed first")
	}
	if !h.FeedUsable {
		block("the market-data feed is not usable for decisions")
	}
	if !s.Readiness.ReadyForNewEntry {
		for _, b := range s.Readiness.Blockers {
			block("snapshot not ready: %s", b)
		}
	}

	// Account prerequisites are VERIFIED, never changed.
	if !p.SymbolTradable {
		block("the venue does not report the symbol as tradable")
	}
	if !approvedLeverage(p.LeverageVerified, cfg.Account.ExpectedMarginType) {
		block("verified leverage %d outside the approved range, not a setting this process may change", p.LeverageVerified)
	}
	if p.MarginTypeVerified != cfg.Account.ExpectedMarginType {
		block("verified margin type %s does not match the approved %s; this is a prerequisite, not a setting "+
			"this process may change", orUnknown(p.MarginTypeVerified), cfg.Account.ExpectedMarginType)
	}
	// FIELD PRESENCE, not just value. An omitted dualSidePosition decodes as
	// false and would otherwise match an approved false, so "hedge mode is
	// off" and "the venue never said" must be different answers here.
	if !p.HedgeModeReported {
		block("the venue did not state the position-mode flag, so hedge mode is UNVERIFIED rather " +
			"than off; this prerequisite fails closed")
	} else if p.HedgeModeVerified != *cfg.Account.ExpectedHedgeMode {
		block("verified hedge mode %t does not match the approved %t", p.HedgeModeVerified,
			*cfg.Account.ExpectedHedgeMode)
	}
	if !p.MarginModeReported {
		block("the venue did not state the margin-mode flag, so the margin mode is UNVERIFIED; " +
			"this prerequisite fails closed")
	} else if p.MarginModeVerified {
		block("verified multi-assets margin mode is on; this task supports single-asset " +
			"(non-portfolio) margin only")
	}
	if *cfg.Account.RequireCanTradeFlag {
		switch {
		case !p.CanTradeReported:
			block("the venue account payload did not contain the trading-capability flag, so the " +
				"prerequisite is UNKNOWN and fails closed by policy (require_can_trade_flag is true)")
		case !p.CanTrade:
			block("the venue reports the account as not trade-capable")
		}
	}

	// Reconciliation: BOTH standard and conditional orders must have been read.
	if p.ReconciledUTC.IsZero() {
		block("positions and orders have not been reconciled with the exchange yet")
		g.RequiresReconciliation = true
	} else if !p.StandardOrdersSeen || !p.ConditionalOrdersSeen {
		block("reconciliation is incomplete: standard orders seen=%t, conditional or orphan orders seen=%t",
			p.StandardOrdersSeen, p.ConditionalOrdersSeen)
		g.RequiresReconciliation = true
	}

	// The single slot. Every uncertain state holds capacity.
	if e.State.HoldsCapacity() {
		block("the single position slot is %s and holds risk capacity until reconciliation; "+
			"no pyramiding and no second position", e.State)
	}
	if e.State == SlotAmbiguous {
		g.RequiresReconciliation = true
	}

	// Money and activity bounds.
	if a.UTCDay != now.UTC().Format("2006-01-02") {
		block("the daily accounting belongs to UTC day %s, not today (%s): it must be rolled before trading",
			orUnknown(a.UTCDay), now.UTC().Format("2006-01-02"))
	}
	// The daily and the session limit are measured on SEPARATE bases. r1 read
	// the same LossQuote() for both, so one number satisfied two different
	// limits and a day roll reset an open session's loss.
	if loss := a.DailyLossQuote(); loss >= *cfg.Risk.MaxDailyLossQuote {
		block("the UTC-day net loss %.2f (day realized+current unrealized, including fees and funding) "+
			"has reached the limit %.2f", loss, *cfg.Risk.MaxDailyLossQuote)
	}
	if loss := a.LossQuote(); loss >= *cfg.Risk.MaxSessionLossQuote {
		block("the session net loss %.2f (session realized+current unrealized, including fees and "+
			"funding) has reached the limit %.2f", loss, *cfg.Risk.MaxSessionLossQuote)
	}
	if a.OrdersToday >= *cfg.Risk.MaxOrdersPerDay {
		block("the daily order count %d has reached the limit %d", a.OrdersToday, *cfg.Risk.MaxOrdersPerDay)
	}
	if a.OrdersSession >= *cfg.Risk.MaxOrdersPerSession {
		block("the session order count %d has reached the limit %d", a.OrdersSession,
			*cfg.Risk.MaxOrdersPerSession)
	}
	if a.AICallsToday >= *cfg.AI.MaxCallsPerDay {
		block("the daily AI call budget %d is exhausted", *cfg.AI.MaxCallsPerDay)
	}
	if a.AICallsSession >= *cfg.AI.MaxCallsPerSession {
		block("the session AI call budget %d is exhausted", *cfg.AI.MaxCallsPerSession)
	}
	if a.AITokensToday >= *cfg.AI.MaxTokensPerDay {
		block("the daily AI token budget %d is exhausted", *cfg.AI.MaxTokensPerDay)
	}
	if a.AICostUSDToday >= *cfg.AI.MaxCostPerDayUSD {
		block("the daily AI cost budget %.4f USD is exhausted", *cfg.AI.MaxCostPerDayUSD)
	}
	if !p.ReconciledUTC.IsZero() && now.UTC().Sub(p.ReconciledUTC) > *cfg.Risk.MaxDataAge {
		block("the exchange reconciliation is older than max_data_age %s", cfg.Risk.MaxDataAge.String())
	}

	// An unresolved emergency is terminal for new entries and is always
	// reported.
	if e.EmergencyUnresolved {
		block("the previous protective action could not be resolved: %s", orUnknown(e.EmergencyReason))
		g.EmergencyExitRequired = true
		g.EmergencyReason = e.EmergencyReason
	}

	// The deterministic emergency exit, independent of every model.
	if e.FilledBaseQty > 0 && !e.Protection.Covers(e.FilledBaseQty) && e.Protection.UnreadSince.IsZero() {
		since := e.Protection.UnprotectedSince
		if since.IsZero() {
			since = e.OpenedUTC
		}
		unprotectedFor := now.UTC().Sub(since)
		// THE DEADLINE IS ABSOLUTE, AND IT APPLIES UNDER BOTH POLICIES.
		//
		// r1 raised the emergency only under FLATTEN_IMMEDIATELY, so
		// HOLD_AND_ALERT meant an unprotected position could be held
		// indefinitely — an alerting policy with no action is an indefinite
		// hold. HOLD_AND_ALERT governs what happens BEFORE the deadline: it may
		// alert and wait. Once the bound has elapsed, the deterministic exit is
		// required either way, and no configuration can opt out of it.
		if unprotectedFor >= *cfg.Risk.FlattenPolicy.MaxUnprotectedDuration {
			g.EmergencyExitRequired = true
			g.EmergencyReason = fmt.Sprintf(
				"filled quantity %.8f has had no confirmed protection for %s (limit %s, policy %s); the "+
					"deterministic exit runs without consulting any model and cannot be held off further",
				e.FilledBaseQty, unprotectedFor.Round(time.Second),
				cfg.Risk.FlattenPolicy.MaxUnprotectedDuration.String(),
				cfg.Risk.FlattenPolicy.OnUnprotected)
		} else if cfg.Risk.FlattenPolicy.OnUnprotected == FlattenImmediately {
			// Under the immediate policy there is no waiting period at all.
			g.EmergencyExitRequired = true
			g.EmergencyReason = fmt.Sprintf(
				"filled quantity %.8f has no confirmed protection and the policy is %s",
				e.FilledBaseQty, FlattenImmediately)
		}
	}
	return g
}

// SubmissionPlan is a validated, exchange-conformant submission.
//
// The *Exact fields are the AUTHORITATIVE values. They are exact base-10
// decimals and they are what an order instruction carries: a quantity or a
// trigger price sent as a binary float can be off by a fraction of a tick,
// which the venue rejects or, worse, accepts as a different order than the one
// the risk calculation sized. The float fields are DERIVED from the exact ones
// and exist for reports, ratios and comparisons only.
type SubmissionPlan struct {
	Side Side `json:"side"`

	QtyExact        Dec `json:"base_quantity_exact"`
	PriceExact      Dec `json:"reference_price_exact"`
	StopExact       Dec `json:"stop_price_exact"`
	TakeProfitExact Dec `json:"take_profit_price_exact"`
	NotionalExact   Dec `json:"notional_quote_exact"`

	BaseQty       float64 `json:"base_quantity"`
	NotionalQuote float64 `json:"notional_quote"`
	StopPrice     float64 `json:"stop_price"`
	TakeProfit    float64 `json:"take_profit_price"`
	ReferencePx   float64 `json:"reference_price"`

	// Admission is the exact cash arithmetic this plan passed: usable
	// capital, the estimate components, the reservation and the planned
	// settlement count. It is recorded so a report states the figures the
	// decision was actually made on.
	Admission AdmissionEstimate `json:"admission"`
}

// PlanSubmission sizes an entry and re-checks every submission-time bound.
//
// The exchange filters and the live price are arguments, not cached state:
// this function is called immediately before a send, and refusing here is
// always preferred to sending something the venue or the policy would reject.
//
// The capital argument is MANDATORY and is read fresh at this admission. There
// is no variant of this function that sizes without it: an entry that cannot
// be shown to be affordable is refused, and an input that could not be read is
// a refusal rather than a fallback to a configured number.
func PlanSubmission(cfg *Config, action EntryAction, q Quote, capital AdmissionCapital,
	now time.Time) (SubmissionPlan, error) {
	var side Side
	switch action {
	case ActionLong:
		side = SideLong
	case ActionShort:
		side = SideShort
	default:
		return SubmissionPlan{}, fmt.Errorf("mvp: %s is not a submittable action", action)
	}
	// VALIDATE BEFORE COMPARING. Every bound below is a comparison, and a
	// comparison against NaN is false, which is why r1 accepted a NaN quote.
	if err := q.Validate(cfg, now); err != nil {
		return SubmissionPlan{}, err
	}
	mid := q.Mid()
	if mid <= 0 {
		return SubmissionPlan{}, fmt.Errorf("mvp: the execution venue quote is unusable, so nothing is sent")
	}
	if sp := q.SpreadBps(); sp > *cfg.Risk.MaxSpreadBps {
		return SubmissionPlan{}, fmt.Errorf("mvp: the Demo spread %.2f bps exceeds max_spread_bps %.2f",
			sp, *cfg.Risk.MaxSpreadBps)
	}
	if sl := q.SlippageBps(); sl > *cfg.Risk.MaxSlippageBps {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the price moved %.2f bps from the decision price, above max_slippage_bps %.2f", sl,
			*cfg.Risk.MaxSlippageBps)
	}
	if b := math.Abs(q.BasisBps()); b > *cfg.Risk.MaxPublicDemoBasisBps {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the public-production versus Demo basis %.2f bps exceeds max_public_demo_basis_bps %.2f; "+
				"the decision input does not describe the execution venue", b, *cfg.Risk.MaxPublicDemoBasisBps)
	}

	// Size from the risk budget and the stop distance, then clamp to the
	// notional cap. The budget arithmetic is proportional, so it is done in
	// float; the RESULT is then quantized to exact decimals, and from that point
	// on only the exact values are used.
	stopFraction := *cfg.Risk.StopDistanceBps / 10000
	tpFraction := *cfg.Risk.TakeProfitBps / 10000
	if err := requireFinite(stopFraction, "risk.stop_distance_bps"); err != nil {
		return SubmissionPlan{}, err
	}
	if err := requireFinite(tpFraction, "risk.take_profit_bps"); err != nil {
		return SubmissionPlan{}, err
	}
	if stopFraction <= 0 || stopFraction >= 1 {
		return SubmissionPlan{}, fmt.Errorf("mvp: the configured stop distance is unusable")
	}
	if tpFraction <= 0 {
		return SubmissionPlan{}, fmt.Errorf("mvp: the configured take-profit distance is unusable")
	}
	// THE AFFORDABILITY LAYER.
	//
	// Every input below is read fresh at this admission, and a failed read is
	// a refusal. The target notional is the SMALLEST of three independent
	// bounds — the stop-only risk budget, the approved notional ceiling, and
	// what the leverage lets the usable capital carry — so falling capital
	// RESIZES the entry downward rather than refusing it outright. There is no
	// FX cutoff: the formula reduces size by itself.
	//
	//	usable   = min(capital, available_margin) - capital_reserve
	//	N_target = min( risk_per_trade_quote / d , notional_cap , L * usable )
	if err := requireAdmissionInputs(capital); err != nil {
		return SubmissionPlan{}, err
	}
	pol, err := capitalPolicy(cfg)
	if err != nil {
		return SubmissionPlan{}, err
	}
	capitalQuote, availableQuote, reserveQuote, usable, err := usableCapital(cfg, capital, now)
	if err != nil {
		return SubmissionPlan{}, err
	}
	// Leverage is ACCEPTED, never set. The verified value is also compared
	// against the approved one by the gate; sizing refuses here as well,
	// because a size computed from an unverified leverage is not affordable in
	// any provable sense.
	if capital.LeverageVerified <= 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the account's effective leverage was not verified at this admission, so the carrying " +
				"capacity of the usable capital is unknown")
	}
	if !approvedLeverage(capital.LeverageVerified, cfg.Account.ExpectedMarginType) {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: verified leverage %d outside the approved range, not a setting this process may change", capital.LeverageVerified)
	}
	leverage, err := DecFromFloat(float64(capital.LeverageVerified), "verified leverage")
	if err != nil {
		return SubmissionPlan{}, err
	}
	f := q.Filters
	// The reference price is quantized FIRST, because every figure below —
	// the target quantity, the notional and the realised stop distance — is
	// measured against the price the venue would actually accept.
	price, err := decAtTick(mid, f.TickSize, "reference price")
	if err != nil {
		return SubmissionPlan{}, err
	}
	if price.Sign() <= 0 {
		return SubmissionPlan{}, fmt.Errorf("mvp: the tick-rounded reference price is unusable")
	}
	stopFractionDec, err := DecFromFloat(stopFraction, "risk.stop_distance_bps")
	if err != nil {
		return SubmissionPlan{}, err
	}
	riskBudget, err := DecFromFloat(*cfg.Risk.RiskPerTradeQuote, "risk.risk_per_trade_quote")
	if err != nil {
		return SubmissionPlan{}, err
	}
	notionalCap, err := DecFromFloat(*cfg.Risk.MaxPositionNotionalQuote, "risk.max_position_notional_quote")
	if err != nil {
		return SubmissionPlan{}, err
	}
	riskTarget, err := riskBudget.Div(stopFractionDec)
	if err != nil {
		return SubmissionPlan{}, err
	}
	carryTarget, err := leverage.Mul(usable)
	if err != nil {
		return SubmissionPlan{}, err
	}
	target := riskTarget
	if notionalCap.Cmp(target) < 0 {
		target = notionalCap
	}
	if carryTarget.Cmp(target) < 0 {
		target = carryTarget
	}
	rawQty, err := target.Div(price)
	if err != nil {
		return SubmissionPlan{}, err
	}
	// Quantization is DOWNWARD for a quantity: rounding a size up would breach
	// the notional cap the Owner approved.
	qty, err := rawQty.FloorToStep(f.StepSize)
	if err != nil {
		return SubmissionPlan{}, err
	}
	if qty.Cmp(f.MaxQty) > 0 {
		if qty, err = f.MaxQty.FloorToStep(f.StepSize); err != nil {
			return SubmissionPlan{}, err
		}
	}
	// A market order has its OWN maximum, which is smaller than the general
	// one on the active asset (60 units against 600). Clamping downward is
	// safe; exceeding it would be rejected by the venue.
	if f.MarketMaxQty.Sign() > 0 && qty.Cmp(f.MarketMaxQty) > 0 {
		if qty, err = f.MarketMaxQty.FloorToStep(f.StepSize); err != nil {
			return SubmissionPlan{}, err
		}
	}
	if qty.Sign() <= 0 || qty.Cmp(f.MinQty) < 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the risk budget sizes %s, below the exchange minimum quantity %s; nothing is sent",
			qty, f.MinQty)
	}
	if !qty.IsMultipleOf(f.StepSize) {
		return SubmissionPlan{}, fmt.Errorf("mvp: quantity %s is not a multiple of step_size %s", qty,
			f.StepSize)
	}

	notional, err := qty.Mul(price)
	if err != nil {
		return SubmissionPlan{}, err
	}
	buffer, err := DecFromFloat(*cfg.Risk.MinNotionalBufferQuote, "risk.min_notional_buffer_quote")
	if err != nil {
		return SubmissionPlan{}, err
	}
	if f.MinNotional.Sign() > 0 {
		minNotional, merr := f.MinNotional.Add(buffer)
		if merr != nil {
			return SubmissionPlan{}, merr
		}
		if notional.Cmp(minNotional) < 0 {
			return SubmissionPlan{}, fmt.Errorf(
				"mvp: notional %s is below the exchange minimum %s plus the configured buffer %s",
				notional, f.MinNotional, buffer)
		}
	}
	if notional.Cmp(notionalCap) > 0 {
		return SubmissionPlan{}, fmt.Errorf("mvp: notional %s exceeds max_position_notional_quote %s",
			notional, notionalCap)
	}

	plan := SubmissionPlan{Side: side, QtyExact: qty, PriceExact: price, NotionalExact: notional}
	// Both protective legs use the same tick-rounded reference as sizing.
	protectivePrice := func(fraction float64) (Dec, error) {
		multiplier, e := DecFromFloat(1+fraction, "protective multiplier")
		if e != nil {
			return DecZero, e
		}
		value, e := price.Mul(multiplier)
		if e != nil {
			return DecZero, e
		}
		return value.RoundToTick(f.TickSize)
	}
	if side == SideShort {
		stopFraction = -stopFraction
		tpFraction = -tpFraction
	}
	plan.StopExact, err = protectivePrice(-stopFraction)
	if err != nil {
		return SubmissionPlan{}, err
	}
	plan.TakeProfitExact, err = protectivePrice(tpFraction)
	if err != nil {
		return SubmissionPlan{}, err
	}
	if plan.StopExact.Sign() <= 0 || plan.TakeProfitExact.Sign() <= 0 {
		return SubmissionPlan{}, fmt.Errorf("mvp: the protective prices are unusable, so nothing is sent")
	}
	// A stop on the wrong side of the market is not protection, and a
	// take-profit on the wrong side is not an exit. Tick rounding can in
	// principle collapse either onto the reference price, so this is checked
	// after quantization, not before.
	switch side {
	case SideLong:
		if plan.StopExact.Cmp(price) >= 0 || plan.TakeProfitExact.Cmp(price) <= 0 {
			return SubmissionPlan{}, fmt.Errorf(
				"mvp: for a LONG the stop %s must sit below and the take-profit %s above the reference %s",
				plan.StopExact, plan.TakeProfitExact, price)
		}
	case SideShort:
		if plan.StopExact.Cmp(price) <= 0 || plan.TakeProfitExact.Cmp(price) >= 0 {
			return SubmissionPlan{}, fmt.Errorf(
				"mvp: for a SHORT the stop %s must sit above and the take-profit %s below the reference %s",
				plan.StopExact, plan.TakeProfitExact, price)
		}
	}

	// THE CASH PREDICATES, on the REALISED numbers.
	//
	// Tick rounding moves the stop, so the stop loss is measured from the
	// distance the venue would actually honour, never from the nominal
	// percentage: at a 3734.86 reference the nominal 1.00 % stop 3697.51140
	// rounds to 3697.51, a realised distance of 37.35 — 100.0037 bps, not
	// 100 — and the realised loss is what the risk budget must cover.
	stopDistance := DecZero
	switch side {
	case SideLong:
		stopDistance, err = price.Sub(plan.StopExact)
	case SideShort:
		stopDistance, err = plan.StopExact.Sub(price)
	}
	if err != nil {
		return SubmissionPlan{}, err
	}
	if stopDistance.Sign() <= 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the realised stop distance is not positive after tick rounding, so the stop is not protection")
	}
	stopLoss, err := qty.Mul(stopDistance)
	if err != nil {
		return SubmissionPlan{}, err
	}
	// (4) the REALISED stop loss, checked after quantization.
	if stopLoss.Cmp(riskBudget) > 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the realised stop loss %s (quantity %s times the tick-rounded stop distance %s) exceeds "+
				"risk_per_trade_quote %s; nothing is sent", stopLoss, qty, stopDistance, riskBudget)
	}
	feeRate, slipRate, fundRate, feeLabel, slipLabel, fundLabel, err := costRates(cfg, capital)
	if err != nil {
		return SubmissionPlan{}, err
	}
	permitted := *pol.MaxFundingSettlementsPerPosition
	fees, slip, funding1, allIn, err := allInEstimate(notional, stopLoss, feeRate, slipRate, fundRate,
		permitted)
	if err != nil {
		return SubmissionPlan{}, err
	}
	budget, err := DecFromFloat(*pol.AllInPerTradeBudgetQuote, "risk.capital.all_in_per_trade_budget_quote")
	if err != nil {
		return SubmissionPlan{}, err
	}
	// (5) the all-in ESTIMATE budget. It is an admission control, not a cost
	// ceiling: gap, actual exit slippage and actual funding can exceed it
	// after admission, and this check does not pretend otherwise.
	if allIn.Cmp(budget) > 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the all-in estimate %s (stop loss %s, fees %s, slippage %s, %d funding settlement(s) at %s "+
				"each) exceeds the per-trade budget %s", allIn, stopLoss, fees, slip, permitted, funding1,
			budget)
	}
	marginInitial, err := notional.Div(leverage)
	if err != nil {
		return SubmissionPlan{}, err
	}
	// (6) the entry must fit the usable capital on its own.
	needed, err := marginInitial.Add(allIn)
	if err != nil {
		return SubmissionPlan{}, err
	}
	if needed.Cmp(usable) > 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: initial margin %s plus the all-in estimate %s is %s, beyond the usable capital %s "+
				"(min(capital %s, available %s) less the fixed reserve %s)", marginInitial, allIn, needed,
			usable, capitalQuote, availableQuote, reserveQuote)
	}
	// (7) the reservation: pending, UNKNOWN-acknowledgement and estimated
	// obligations consume the same budget, counted once each in QUOTE CASH. A
	// margin the venue has already deducted from the balance that was read is
	// NOT subtracted twice, and a gross notional is never added to a margin.
	reserved, err := capital.Reserved.QuoteCash()
	if err != nil {
		return SubmissionPlan{}, err
	}
	withReserved, err := reserved.Add(needed)
	if err != nil {
		return SubmissionPlan{}, err
	}
	if withReserved.Cmp(usable) > 0 {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: the existing reservation %s plus this entry's %s is %s, beyond the usable capital %s",
			reserved, needed, withReserved, usable)
	}
	// (8) the planned settlement count, INDEPENDENT of (5). At a small size
	// two settlements fit inside the budget easily, so raising the budget must
	// not admit a second settlement while the count cap is what it is. Both
	// predicates have to pass.
	holding, err := HoldingWindowFor(cfg, capital.Episode, now)
	if err != nil {
		return SubmissionPlan{}, err
	}
	planned, err := capital.Funding.PlannedSettlements(now, holding.HoldingDeadlineUTC)
	if err != nil {
		return SubmissionPlan{}, err
	}
	if planned > permitted {
		return SubmissionPlan{}, fmt.Errorf(
			"mvp: %d funding settlement(s) are planned before the holding deadline %s, above the permitted "+
				"%d; no new entry is admitted whose deadline would cross another settlement", planned,
			holding.HoldingDeadlineUTC.Format(time.RFC3339), permitted)
	}
	plan.Admission = AdmissionEstimate{
		CapitalQuote:         capitalQuote,
		AvailableQuote:       availableQuote,
		ReserveQuote:         reserveQuote,
		UsableQuote:          usable,
		NotionalTarget:       target,
		StopDistance:         stopDistance,
		StopLoss:             stopLoss,
		Fees:                 fees,
		Slippage:             slip,
		Funding1:             funding1,
		AllIn:                allIn,
		MarginInitial:        marginInitial,
		Reserved:             reserved,
		PlannedSettlements:   planned,
		PermittedSettlements: permitted,
		FeeLabel:             feeLabel,
		SlippageLabel:        slipLabel,
		FXLabel:              capital.FX.Label,
		FundingLabel:         fundLabel,
		Holding:              holding,
		// Predicates (1)-(7) all passed to reach this point. The POLICY
		// result additionally needs predicate (9), the existing gates, which
		// carry the allowed leverage range, the reconciliation state and the
		// loss thresholds. This flag is the cash answer only, and is never
		// read as an admission decision on its own.
		CashPredicate: true,
	}

	// The float mirrors are DERIVED, so a report can never disagree with what
	// was sent.
	plan.BaseQty = plan.QtyExact.Float()
	plan.ReferencePx = plan.PriceExact.Float()
	plan.NotionalQuote = plan.NotionalExact.Float()
	plan.StopPrice = plan.StopExact.Float()
	plan.TakeProfit = plan.TakeProfitExact.Float()
	return plan, nil
}

// decAtTick converts a computed price to an exact decimal on the venue's tick
// grid. A price that is not a multiple of the tick size is not a price the venue
// will accept.
func decAtTick(v float64, tick Dec, name string) (Dec, error) {
	d, err := DecFromFloat(v, name)
	if err != nil {
		return DecZero, err
	}
	return d.RoundToTick(tick)
}

func roundTo(v, step float64) float64 {
	if step <= 0 {
		return v
	}
	return math.Round(v/step) * step
}

func orUnknown(s string) string {
	if s == "" {
		return "UNKNOWN"
	}
	return s
}
