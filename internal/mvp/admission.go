package mvp

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"qtrs/internal/market"
)

// Capital admission (XAU Group F).
//
// This file adds the affordability layer the build did not have: before this,
// nothing in the sizing path read a balance at all. AvailableBalance and
// TotalWalletBalance existed only in the read-only venue DTOs and in the
// diagnose output, so a position could be sized from the risk budget alone and
// the question "can this account actually carry it" was never asked.
//
// Three rules govern everything below.
//
//  1. EVERY input is read fresh at admission. Failure to read one is a
//     REFUSAL, never a silent fallback to a configured value. There are
//     exactly two declared exceptions, both labelled: the Owner-approved
//     conservative fee assumption, and the Owner-supplied FX rate inside its
//     validity window.
//  2. The arithmetic is EXACT base-10. A cash predicate decided in binary
//     float would disagree with the figures the policy was approved on.
//  3. The amounts are CONFIGURABLE EXPERIMENTAL DEFAULTS, not a proven
//     strategy, and an admission estimate is not a cost ceiling: gap, actual
//     exit slippage and actual funding can exceed it after admission.

// ErrAccountReadUnusable is an account read that cannot be used as evidence:
// a balance that is not a number, or a balance with no observation time of its
// own. It is NOT a transient outage, and it is never treated as a zero.
var ErrAccountReadUnusable = errors.New("mvp: the account read is not usable as capital evidence")

// EvidenceLabel says whether a number was OBSERVED on the plane it describes
// or ASSUMED under an Owner-approved conservative bound. It is carried into
// the decision record so an assumed value is never presented as observed.
type EvidenceLabel string

// Evidence labels.
const (
	EvidenceObserved EvidenceLabel = "OBSERVED"
	EvidenceAssumed  EvidenceLabel = "ASSUMED"
	// EvidenceOwnerSupplied is a value the Owner stated, carrying its own
	// timestamp and validity window: neither observed by this process nor
	// assumed by it.
	EvidenceOwnerSupplied EvidenceLabel = "OWNER_SUPPLIED"
)

// FXRate is the THB/USD rate used only to test whether the fixed USDT policy
// amounts still fit the Owner's THB capital.
//
// It is an Owner-supplied value with a timestamp, a source and a validity
// window. Outside the window admission refuses and asks for a fresh rate: a
// stale rate is never silently reused. No FX provider and no external call is
// added by this package.
type FXRate struct {
	RateTHBPerUSD float64
	ObservedAtUTC time.Time
	// Source is the provenance string, e.g. "owner_supplied" or, in an
	// offline fixture, an explicitly labelled example.
	Source string
	Label  EvidenceLabel
}

// Validate checks the rate, its provenance and its validity window.
func (f FXRate) Validate(validity time.Duration, now time.Time) error {
	if err := requireFinite(f.RateTHBPerUSD, "fx.rate_thb_per_usd"); err != nil {
		return err
	}
	if f.RateTHBPerUSD <= 0 {
		return fmt.Errorf("mvp: the THB/USD rate is unusable, so capital cannot be expressed in quote units")
	}
	if f.Source == "" {
		return fmt.Errorf("mvp: the THB/USD rate carries no source, so its provenance cannot be recorded")
	}
	switch f.Label {
	case EvidenceOwnerSupplied, EvidenceAssumed:
	default:
		return fmt.Errorf("mvp: the THB/USD rate must be labelled %s or %s, got %q",
			EvidenceOwnerSupplied, EvidenceAssumed, f.Label)
	}
	if f.ObservedAtUTC.IsZero() {
		return fmt.Errorf("mvp: the THB/USD rate carries no timestamp, so its validity cannot be checked")
	}
	if validity <= 0 {
		return fmt.Errorf("mvp: the FX validity window is unusable")
	}
	age := now.UTC().Sub(f.ObservedAtUTC.UTC())
	if age < 0 {
		return fmt.Errorf("mvp: the THB/USD rate is timestamped %s in the future, which is not a valid rate",
			(-age).Round(time.Second))
	}
	if age > validity {
		return fmt.Errorf(
			"mvp: the THB/USD rate is %s old, beyond its %s validity window; a fresh rate is required and a "+
				"stale rate is never reused", age.Round(time.Second), validity)
	}
	return nil
}

// ReservedExposure is the obligation already standing against the account's
// cash, in QUOTE CASH. A gross notional is never added to a margin figure.
//
// What is and is not counted here follows one question: has the venue already
// deducted it from the available balance that was read?
//
//	initial margin of a FILLED position  -> yes, the venue deducted it.
//	                                        NOT re-subtracted here.
//	a PENDING order's margin             -> venue-dependent. It must be READ,
//	                                        not assumed, and is reserved only
//	                                        if the read shows it unreflected.
//	an UNKNOWN-acknowledgement send      -> no. Reserved in full until
//	                                        reconciliation proves otherwise.
//	estimated costs of open exposure     -> no, none of it has happened yet.
//	                                        Reserved in full.
//
// This is a reserve, not a loss: initial margin is collateral and comes back
// when the position closes.
type ReservedExposure struct {
	// PendingOrderMarginQuote is the initial margin of acknowledged, unfilled
	// orders.
	PendingOrderMarginQuote float64
	// PendingMarginReflected states whether the balance read ALREADY reflects
	// that pending margin. nil means the read did not say, which is not a
	// licence to assume either answer: admission refuses.
	PendingMarginReflected *bool
	// UnknownAckMarginQuote is the margin of a send whose acknowledgement was
	// UNKNOWN. It is reserved in full, the conservative direction.
	UnknownAckMarginQuote float64
	// EstimatedCostsQuote is the estimated stop loss, fees, slippage and
	// funding of exposure that already exists.
	EstimatedCostsQuote float64
}

// QuoteCash totals the reservation, refusing when the pending-margin question
// was never answered by a read.
func (r ReservedExposure) QuoteCash() (Dec, error) {
	for _, f := range []struct {
		name string
		v    float64
	}{
		{"reserved.pending_order_margin_quote", r.PendingOrderMarginQuote},
		{"reserved.unknown_ack_margin_quote", r.UnknownAckMarginQuote},
		{"reserved.estimated_costs_quote", r.EstimatedCostsQuote},
	} {
		if err := requireFinite(f.v, f.name); err != nil {
			return DecZero, err
		}
		if f.v < 0 {
			return DecZero, fmt.Errorf("mvp: %s cannot be negative", f.name)
		}
	}
	total := DecZero
	if r.PendingOrderMarginQuote > 0 {
		if r.PendingMarginReflected == nil {
			return DecZero, fmt.Errorf(
				"mvp: whether the balance already reflects %.8f of pending order margin was not read, so it "+
					"can be neither counted nor ignored; admission refuses", r.PendingOrderMarginQuote)
		}
		if !*r.PendingMarginReflected {
			d, err := DecFromFloat(r.PendingOrderMarginQuote, "reserved.pending_order_margin_quote")
			if err != nil {
				return DecZero, err
			}
			if total, err = total.Add(d); err != nil {
				return DecZero, err
			}
		}
	}
	for _, v := range []struct {
		name string
		f    float64
	}{
		{"reserved.unknown_ack_margin_quote", r.UnknownAckMarginQuote},
		{"reserved.estimated_costs_quote", r.EstimatedCostsQuote},
	} {
		d, err := DecFromFloat(v.f, v.name)
		if err != nil {
			return DecZero, err
		}
		if total, err = total.Add(d); err != nil {
			return DecZero, err
		}
	}
	return total, nil
}

// FundingSchedule is the venue's settlement schedule as it was read at
// admission, plus the settlements this episode has ALREADY passed through.
//
// The count is evidence, never an inference: a fill timestamp is not evidence
// of how many settlements a position has lived through, and the absence of an
// income record is not proof that none occurred.
type FundingSchedule struct {
	Plane, Symbol                 string
	ReceiptUTC, HistoryReceiptUTC time.Time
	SettlementHistory             []time.Time
	// ReadOK is whether the schedule was actually read at this admission.
	ReadOK bool
	// NextSettlementsUTC are the upcoming settlement times, in any order.
	NextSettlementsUTC []time.Time
	// CapRateBps is the venue's funding-rate cap per settlement, as read.
	CapRateBps float64
	// SettledSoFar is the number of settlements the current episode has
	// passed through, restored from its own persisted evidence.
	SettledSoFar int
	// SettledEvidenceKnown is whether that count is EVIDENCED. False means
	// UNKNOWN, which refuses every new entry.
	SettledEvidenceKnown bool
	Label                EvidenceLabel
}

// PlannedSettlements counts the settlements that fall inside the holding
// window, inclusive of the deadline instant, plus the ones already evidenced
// for this episode.
func (s FundingSchedule) PlannedSettlements(now, deadline time.Time) (int, error) {
	if !s.ReadOK {
		return 0, fmt.Errorf(
			"mvp: the funding schedule was not read at this admission, so the settlement count cannot be " +
				"bounded; admission refuses rather than guessing")
	}
	if !s.SettledEvidenceKnown {
		return 0, fmt.Errorf(
			"mvp: how many funding settlements the current episode has passed through is UNKNOWN, and the " +
				"absence of an income record is not proof that none occurred; no new entry is admitted")
	}
	if s.SettledSoFar < 0 {
		return 0, fmt.Errorf("mvp: a negative settlement count is not evidence")
	}
	if len(s.NextSettlementsUTC) == 0 {
		return 0, fmt.Errorf(
			"mvp: the funding schedule carries no upcoming settlement time, so the count over the holding " +
				"window cannot be bounded; admission refuses")
	}
	times := make([]time.Time, 0, len(s.NextSettlementsUTC))
	for _, t := range s.NextSettlementsUTC {
		if t.IsZero() {
			return 0, fmt.Errorf("mvp: the funding schedule contains an empty settlement time")
		}
		times = append(times, t.UTC())
	}
	sort.Slice(times, func(i, j int) bool { return times[i].Before(times[j]) })
	// The schedule must actually cover the window: if the last known
	// settlement is before the deadline, a later one exists that was not read.
	if times[len(times)-1].Before(deadline.UTC()) {
		return 0, fmt.Errorf(
			"mvp: the funding schedule read ends %s, before the holding deadline %s, so settlements beyond it "+
				"are unknown; admission refuses",
			times[len(times)-1].Format(time.RFC3339), deadline.UTC().Format(time.RFC3339))
	}
	count := s.SettledSoFar
	for _, t := range times {
		if !t.After(now.UTC()) {
			return 0, fmt.Errorf("funding boundary unresolved")
		}
		if !t.After(deadline.UTC()) {
			count++
		}
	}
	return count, nil
}

// CostRates are the per-side cost rates used by the admission estimate.
type CostRates struct {
	// FeeBpsPerSide is the OBSERVED fee rate when one was read. nil means no
	// signed read is authorized, and the Owner-approved conservative
	// assumption in the policy is used and labelled ASSUMED.
	FeeBpsPerSide *float64
	// SlippageBpsPerSide is the observed slippage allowance when one was
	// measured; nil uses the configured assumption.
	SlippageBpsPerSide *float64
}

// AdmissionCapital is every capital input, read fresh at this admission.
type AdmissionCapital struct {
	FX FXRate
	// AvailableMarginQuote is the venue's available balance in quote units.
	// nil means it could not be read, which is a refusal: there is no
	// configured stand-in for a balance.
	AvailableMarginQuote *float64
	// ReadAtUTC is when that balance was read.
	ReadAtUTC time.Time
	// LeverageVerified is the leverage the venue reports. It is accepted,
	// never set by this process.
	LeverageVerified int
	Costs            CostRates
	Funding          FundingSchedule
	Reserved         ReservedExposure
	// Episode is the holding anchor of the current position episode.
	Episode EpisodeAnchor
	// InventoryReadOK is whether the account-wide inventory (positions,
	// standard orders, conditional orders) was read at this admission.
	InventoryReadOK bool
	// ForeignExposureFound is whether exposure in any asset other than the
	// active one was seen. It refuses a new run and mutates nothing.
	ForeignExposureFound bool
}

// EpisodeAnchor is the holding clock of ONE position episode.
//
// The anchor is the first PROVEN fill of the current run-owned episode, bound
// to a provable entry-intent, venue-order, session and symbol identity. It is
// not the session minimum: a session can contain two episodes, and a
// session-wide minimum would anchor a new position on a fill belonging to a
// position that is already closed. Recovery restores the anchor and NEVER
// restarts the clock.
type EpisodeAnchor struct {
	// Active is whether an episode is currently open and run-owned.
	Active bool
	// Known is whether the anchor could be restored. False with Active true is
	// UNKNOWN: refuse every new entry, keep managing and protecting the
	// verified exposure.
	Known bool
	// EpisodeID identifies the episode the anchor belongs to.
	EpisodeID string
	// FirstProvenFillUTC is the first proven fill of THIS episode.
	FirstProvenFillUTC time.Time
	// Symbol is the asset the episode is bound to.
	Symbol string
}

// HoldingWindow is the planned closeout schedule of an episode.
//
// holding_deadline = first proven fill of the episode + max_holding_duration
// closeout_start   = holding_deadline - closeout_lead
//
// Closeout BEGINS at closeout_start; holding_deadline is the deadline it works
// against. Neither is a guarantee of being flat: if a closeout returns
// UNKNOWN, or the venue cannot be read, the position can survive past the next
// settlement and the actual settlements charged can exceed the planned count.
type HoldingWindow struct {
	FirstProvenFillUTC time.Time
	HoldingDeadlineUTC time.Time
	CloseoutStartUTC   time.Time
}

// CloseoutDue reports whether closeout must begin now.
func (w HoldingWindow) CloseoutDue(now time.Time) bool {
	if w.CloseoutStartUTC.IsZero() {
		return false
	}
	return !now.UTC().Before(w.CloseoutStartUTC.UTC())
}

// HoldingWindowFor computes the window of an episode anchor. A hypothetical
// window for an entry not yet filled anchors on now, which is the earliest the
// first fill of a new episode can be.
func HoldingWindowFor(cfg *Config, anchor EpisodeAnchor, now time.Time) (HoldingWindow, error) {
	pol, err := capitalPolicy(cfg)
	if err != nil {
		return HoldingWindow{}, err
	}
	first := now.UTC()
	if anchor.Active {
		if !anchor.Known {
			return HoldingWindow{}, fmt.Errorf(
				"mvp: the holding anchor of the open episode could not be restored, so the deadline is " +
					"UNKNOWN; the clock is never re-anchored and no new entry is admitted")
		}
		if anchor.FirstProvenFillUTC.IsZero() {
			// An open episode with no proven fill row is unproven exposure:
			// reconcile first, admit nothing new.
			return HoldingWindow{}, fmt.Errorf(
				"mvp: the open episode has no proven fill, so its exposure is unproven; reconcile first and " +
					"admit nothing new")
		}
		first = anchor.FirstProvenFillUTC.UTC()
	}
	w := HoldingWindow{
		FirstProvenFillUTC: first,
		HoldingDeadlineUTC: first.Add(*pol.MaxHoldingDuration),
	}
	w.CloseoutStartUTC = w.HoldingDeadlineUTC.Add(-*pol.CloseoutLead)
	return w, nil
}

// AdmissionEstimate is the exact cash arithmetic of one candidate entry.
//
// Every figure is authoritative at the fixed decimal scale, and the float
// mirrors live in the report only.
type AdmissionEstimate struct {
	CapitalQuote   Dec `json:"capital_quote_exact"`
	AvailableQuote Dec `json:"available_margin_quote_exact"`
	ReserveQuote   Dec `json:"capital_reserve_quote_exact"`
	UsableQuote    Dec `json:"usable_quote_exact"`
	NotionalTarget Dec `json:"notional_target_exact"`

	StopDistance  Dec `json:"stop_distance_exact"`
	StopLoss      Dec `json:"stop_loss_quote_exact"`
	Fees          Dec `json:"fees_quote_exact"`
	Slippage      Dec `json:"slippage_quote_exact"`
	Funding1      Dec `json:"funding_one_settlement_quote_exact"`
	AllIn         Dec `json:"all_in_estimate_quote_exact"`
	MarginInitial Dec `json:"margin_initial_quote_exact"`
	Reserved      Dec `json:"reserved_exposure_quote_exact"`

	PlannedSettlements   int           `json:"planned_settlements"`
	PermittedSettlements int           `json:"permitted_settlements"`
	FeeLabel             EvidenceLabel `json:"fee_label"`
	SlippageLabel        EvidenceLabel `json:"slippage_label"`
	FXLabel              EvidenceLabel `json:"fx_label"`
	FundingLabel         EvidenceLabel `json:"funding_label"`

	Holding HoldingWindow `json:"-"`
	// CashPredicate is predicates (1)-(7) only. The policy result additionally
	// requires predicate (9), the existing gates, which include the allowed
	// leverage range.
	CashPredicate bool `json:"cash_predicate"`
}

// capitalPolicy returns the validated capital policy block.
func capitalPolicy(cfg *Config) (*CapitalPolicy, error) {
	if cfg == nil || cfg.Risk == nil || cfg.Risk.Capital == nil {
		return nil, fmt.Errorf("mvp: the capital policy is missing, so no affordability predicate can be " +
			"evaluated and nothing is admitted")
	}
	return cfg.Risk.Capital, nil
}

// usableCapital computes usable = min(C, available_margin) - capital_reserve.
//
// C is the Owner's capital in quote units (see capitalQuote). The reserve is fixed and untouchable.
func usableCapital(cfg *Config, in AdmissionCapital, now time.Time) (Dec, Dec, Dec, Dec, error) {
	pol, err := capitalPolicy(cfg)
	if err != nil {
		return DecZero, DecZero, DecZero, DecZero, err
	}
	if pol.CapitalUSD == nil {
		if err := in.FX.Validate(*pol.FXRateValidity, now); err != nil {
			return DecZero, DecZero, DecZero, DecZero, err
		}
	}
	if in.AvailableMarginQuote == nil {
		return DecZero, DecZero, DecZero, DecZero, fmt.Errorf(
			"mvp: the available margin could not be read at this admission, and there is no configured " +
				"stand-in for a balance; admission refuses")
	}
	if err := requireFinite(*in.AvailableMarginQuote, "available_margin_quote"); err != nil {
		return DecZero, DecZero, DecZero, DecZero, err
	}
	if in.ReadAtUTC.IsZero() {
		return DecZero, DecZero, DecZero, DecZero, fmt.Errorf(
			"mvp: the available margin carries no read timestamp, so its freshness cannot be checked")
	}
	if age := now.UTC().Sub(in.ReadAtUTC.UTC()); age < 0 || age > *cfg.Risk.MaxDataAge {
		return DecZero, DecZero, DecZero, DecZero, fmt.Errorf(
			"mvp: the available margin was read %s ago, outside max_data_age %s", age.Round(time.Second),
			cfg.Risk.MaxDataAge.String())
	}
	capital, err := capitalQuote(pol, in.FX)
	if err != nil {
		return DecZero, DecZero, DecZero, DecZero, err
	}
	available, err := DecFromFloat(*in.AvailableMarginQuote, "available_margin_quote")
	if err != nil {
		return DecZero, DecZero, DecZero, DecZero, err
	}
	reserve, err := DecFromFloat(*pol.CapitalReserveQuote, "risk.capital.capital_reserve_quote")
	if err != nil {
		return DecZero, DecZero, DecZero, DecZero, err
	}
	base := capital
	if available.Cmp(base) < 0 {
		base = available
	}
	usable, err := base.Sub(reserve)
	if err != nil {
		return DecZero, DecZero, DecZero, DecZero, err
	}
	if usable.Sign() <= 0 {
		return capital, available, reserve, usable, fmt.Errorf(
			"mvp: usable capital %s is not positive after the fixed reserve %s, so no entry is affordable",
			usable, reserve)
	}
	return capital, available, reserve, usable, nil
}

// capitalQuote is the Owner's capital in quote units: the USD amount as it is,
// or the THB amount at the supplied FX rate.
func capitalQuote(pol *CapitalPolicy, rate FXRate) (Dec, error) {
	if pol.CapitalUSD != nil {
		return DecFromFloat(*pol.CapitalUSD, "risk.capital.capital_usd")
	}
	thb, err := DecFromFloat(*pol.CapitalTHB, "risk.capital.capital_thb")
	if err != nil {
		return DecZero, err
	}
	fx, err := DecFromFloat(rate.RateTHBPerUSD, "fx.rate_thb_per_usd")
	if err != nil {
		return DecZero, err
	}
	return thb.Div(fx)
}

// costRates resolves the per-side cost rates and their labels.
//
// The fee assumption is a conservative FLOOR on cost, not a cap on reality: an
// observed fee ABOVE the assumed bound is a refusal, and an observed fee below
// it does not lower the estimate.
func costRates(cfg *Config, in AdmissionCapital) (feeRate, slipRate, fundRate Dec,
	feeLabel, slipLabel, fundLabel EvidenceLabel, err error) {
	pol, perr := capitalPolicy(cfg)
	if perr != nil {
		return DecZero, DecZero, DecZero, "", "", "", perr
	}
	feeBps := *pol.AssumedFeeBpsPerSide
	feeLabel = EvidenceAssumed
	if in.Costs.FeeBpsPerSide != nil {
		obs := *in.Costs.FeeBpsPerSide
		if ferr := requireFinite(obs, "observed fee bps per side"); ferr != nil {
			return DecZero, DecZero, DecZero, "", "", "", ferr
		}
		if obs < 0 {
			return DecZero, DecZero, DecZero, "", "", "", fmt.Errorf("mvp: a negative fee rate is not usable")
		}
		if obs > feeBps {
			return DecZero, DecZero, DecZero, "", "", "", fmt.Errorf(
				"mvp: the observed fee %.4f bps/side exceeds the Owner-approved conservative assumption "+
					"%.4f bps/side; the assumption is a floor on cost, not a cap on reality, so admission "+
					"refuses", obs, feeBps)
		}
		// The observed value is inside the assumed bound. The estimate keeps
		// the conservative rate; the label records that a read happened.
		feeLabel = EvidenceObserved
	}
	slipBps := *pol.AssumedSlippageBpsPerSide
	slipLabel = EvidenceAssumed
	if in.Costs.SlippageBpsPerSide != nil {
		obs := *in.Costs.SlippageBpsPerSide
		if ferr := requireFinite(obs, "observed slippage bps per side"); ferr != nil {
			return DecZero, DecZero, DecZero, "", "", "", ferr
		}
		if obs > slipBps {
			slipBps = obs
		}
		slipLabel = EvidenceObserved
	}
	if !in.Funding.ReadOK {
		return DecZero, DecZero, DecZero, "", "", "", fmt.Errorf(
			"mvp: the funding rate and schedule were not read at this admission, so the funding component of " +
				"the estimate cannot be bounded")
	}
	fundBps := *pol.FundingCapRateBps
	fundLabel = EvidenceAssumed
	if isNaNOrInf(in.Funding.CapRateBps) || in.Funding.CapRateBps < 0 {
		return DecZero, DecZero, DecZero, "", "", "", ErrInvalidMarketData
	}
	if in.Funding.CapRateBps > 0 {
		if ferr := requireFinite(in.Funding.CapRateBps, "funding cap rate bps"); ferr != nil {
			return DecZero, DecZero, DecZero, "", "", "", ferr
		}
		if in.Funding.CapRateBps > fundBps {
			fundBps = in.Funding.CapRateBps
		}
		if in.Funding.Label == EvidenceObserved && in.Funding.CapRateBps >= *pol.FundingCapRateBps {
			fundLabel = EvidenceObserved
		}
	}
	bps := func(v float64, name string) (Dec, error) {
		d, derr := DecFromFloat(v/10000, name)
		if derr != nil {
			return DecZero, derr
		}
		if d.Sign() < 0 {
			return DecZero, fmt.Errorf("mvp: %s cannot be negative", name)
		}
		return d, nil
	}
	if feeRate, err = bps(feeBps, "fee rate"); err != nil {
		return
	}
	if slipRate, err = bps(slipBps, "slippage rate"); err != nil {
		return
	}
	if fundRate, err = bps(fundBps, "funding cap rate"); err != nil {
		return
	}
	return feeRate, slipRate, fundRate, feeLabel, slipLabel, fundLabel, nil
}

// decTwo is the per-side doubling of a round-trip cost.
var decTwo = MustParseDec("2")

// allInEstimate computes the per-trade estimate:
//
//	fees            = N * fee_rate * 2
//	slippage        = N * slip_rate * 2
//	funding_1       = N * funding_cap_rate
//	all_in_estimate = stop_loss + fees + slippage + k * funding_1
//
// k is the PERMITTED settlement count. The estimate is an admission control,
// not a cost ceiling.
func allInEstimate(notional, stopLoss, feeRate, slipRate, fundRate Dec, k int) (fees, slip, funding1,
	allIn Dec, err error) {
	if fees, err = notional.Mul(feeRate); err != nil {
		return
	}
	if fees, err = fees.Mul(decTwo); err != nil {
		return
	}
	if slip, err = notional.Mul(slipRate); err != nil {
		return
	}
	if slip, err = slip.Mul(decTwo); err != nil {
		return
	}
	if funding1, err = notional.Mul(fundRate); err != nil {
		return
	}
	if k < 0 {
		err = fmt.Errorf("mvp: a negative permitted settlement count is not a policy")
		return
	}
	kDec, kerr := DecFromFloat(float64(k), "permitted settlements")
	if kerr != nil {
		err = kerr
		return
	}
	fundingTotal, ferr := funding1.Mul(kDec)
	if ferr != nil {
		err = ferr
		return
	}
	if allIn, err = stopLoss.Add(fees); err != nil {
		return
	}
	if allIn, err = allIn.Add(slip); err != nil {
		return
	}
	if allIn, err = allIn.Add(fundingTotal); err != nil {
		return
	}
	return fees, slip, funding1, allIn, nil
}

// FixtureCapital is an OFFLINE FIXTURE of the capital inputs, for the
// simulator, the loopback rehearsal and the offline tests.
//
// It is not a venue read and never pretends to be one: the FX rate is labelled
// ASSUMED with an explicit example source, the balance is the illustrated
// capital, and the funding schedule is a fixture schedule. Nothing here is
// evidence about a real account.
func FixtureCapital(cfg *Config, now time.Time) AdmissionCapital {
	at := now.UTC()
	available := 0.0
	leverage := 0
	if cfg != nil && cfg.Risk != nil && cfg.Risk.Capital != nil && cfg.Risk.Capital.CapitalTHB != nil {
		// The fixture balance is the illustrated capital at the example rate,
		// so the offline figures match the documented policy table.
		available = *cfg.Risk.Capital.CapitalTHB / fixtureFXRate
	}
	if cfg != nil && cfg.Risk != nil && cfg.Risk.Capital != nil && cfg.Risk.Capital.CapitalUSD != nil {
		available = *cfg.Risk.Capital.CapitalUSD
	}
	if cfg != nil && cfg.Account != nil && cfg.Account.ExpectedLeverage != nil {
		leverage = *cfg.Account.ExpectedLeverage
	}
	reflected := false
	return AdmissionCapital{
		FX: FXRate{RateTHBPerUSD: fixtureFXRate, ObservedAtUTC: at,
			Source: "offline_fixture_example_rate", Label: EvidenceAssumed},
		AvailableMarginQuote: &available,
		ReadAtUTC:            at,
		LeverageVerified:     leverage,
		Funding: FundingSchedule{ReadOK: true, CapRateBps: 0,
			NextSettlementsUTC:   []time.Time{at.Add(2 * time.Hour), at.Add(10 * time.Hour)},
			SettledSoFar:         0,
			SettledEvidenceKnown: true, Label: EvidenceAssumed},
		Reserved:        ReservedExposure{PendingMarginReflected: &reflected},
		InventoryReadOK: true,
	}
}

// fixtureFXRate is the explicitly labelled example THB/USD rate used by
// offline fixtures only. It is an ASSUMED value, never an observed one.
const fixtureFXRate = 32.0

// requireAdmissionInputs checks the fresh-read obligations that are not part
// of the cash arithmetic itself.
func requireAdmissionInputs(in AdmissionCapital) error {
	if !in.InventoryReadOK {
		return fmt.Errorf(
			"mvp: the account-wide inventory (positions, standard orders, conditional orders) was not read " +
				"at this admission, so existing obligations are unknown; admission refuses")
	}
	if in.ForeignExposureFound {
		return fmt.Errorf(
			"mvp: exposure in an asset other than the active one was found; no new entry is admitted, " +
				"nothing is mutated, and any verified run-owned exposure keeps its protection")
	}
	if in.Episode.Active && !in.Episode.Known {
		return fmt.Errorf(
			"mvp: the current position episode could not be restored, so its holding anchor is UNKNOWN; " +
				"no new entry is admitted and the verified exposure keeps being managed")
	}
	if in.Episode.Active && in.Episode.Symbol != market.ActiveSymbol() {
		return fmt.Errorf(
			"mvp: the restored episode is bound to %s, not the active asset %s; the run refuses to resume "+
				"and takes no market action", in.Episode.Symbol, market.ActiveSymbol())
	}
	return nil
}
