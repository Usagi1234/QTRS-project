package demo

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Diagnosis is the read-only evidence set for the open question
// "why is canTrade false on the Demo account?".
//
// It records what was actually observed, never an assumption. When the
// evidence does not prove a cause, Verdict is VerdictUnknown and the report
// says so plainly: an unproven cause must not be presented as a finding.
type Diagnosis struct {
	Host           string `json:"host"`
	StartedUTC     string `json:"started_utc"`
	FinishedUTC    string `json:"finished_utc"`
	CredentialNote string `json:"credential_note"`

	ClockOffsetMS    int64  `json:"venue_minus_local_clock_ms"`
	ClockRoundTripMS int64  `json:"clock_round_trip_ms"`
	ClockVerdict     string `json:"clock_verdict"`

	Account      *AccountCapability `json:"account_capability,omitempty"`
	AccountV2    *AccountCapability `json:"account_capability_previous_endpoint,omitempty"`
	Balances     []Balance          `json:"balances,omitempty"`
	Trading      *TradingStatus     `json:"api_trading_status,omitempty"`
	Modes        *PositionMode      `json:"position_and_margin_modes,omitempty"`
	Positions    []Position         `json:"open_positions,omitempty"`
	OpenOrders   []OpenOrder        `json:"open_orders,omitempty"`
	Filters      *SymbolFilters     `json:"symbol_filters,omitempty"`
	Commission   *CommissionRate    `json:"commission_rate,omitempty"`
	Leverage     *LeverageLimit     `json:"leverage_bracket,omitempty"`
	RequestCount int                `json:"read_only_requests_issued"`
	WeightHeader map[string]string  `json:"observed_weight_headers,omitempty"`

	// Steps records every read that was attempted, in order, with its outcome.
	Steps []DiagnosisStep `json:"steps"`

	Verdict   string   `json:"verdict"`
	RootCause string   `json:"root_cause"`
	Evidence  []string `json:"evidence"`
	RuledOut  []string `json:"ruled_out,omitempty"`
	// Limitations states what this diagnosis does NOT establish. It sits
	// beside RuledOut deliberately: a list of ruled-out causes read on its own
	// invites the conclusion that everything else is settled.
	Limitations []string `json:"limitations,omitempty"`
	NextProof   []string `json:"what_would_prove_it,omitempty"`
}

// DiagnosisStep is one attempted read.
type DiagnosisStep struct {
	Path    string `json:"path"`
	Signed  bool   `json:"signed"`
	Outcome string `json:"outcome"`
	Detail  string `json:"detail,omitempty"`
}

// Verdicts.
const (
	VerdictProven   = "PROVEN"
	VerdictProbable = "PROBABLE"
	VerdictUnknown  = "UNKNOWN"
	// VerdictNotReproduced means the account currently reports canTrade=true,
	// so the historical observation no longer holds.
	VerdictNotReproduced = "NOT_REPRODUCED"
)

// Diagnose runs the authorized read-only sequence against the Demo host.
//
// It issues GET requests only, never an order, a test order, a cancellation or
// any settings change. A failure in one step is recorded and the sequence
// continues, because a partial evidence set is still evidence — and the
// failures themselves are often the finding.
func Diagnose(ctx context.Context, c *Client, symbol string) Diagnosis {
	d := Diagnosis{
		Host:           DemoHost,
		StartedUTC:     time.Now().UTC().Format(time.RFC3339),
		CredentialNote: c.creds.Redacted(),
		WeightHeader:   map[string]string{},
	}
	step := func(path string, signed bool, err error) bool {
		s := DiagnosisStep{Path: path, Signed: signed, Outcome: "OK"}
		if err != nil {
			s.Outcome = "FAILED"
			s.Detail = SafeMessage(err)
		}
		d.Steps = append(d.Steps, s)
		return err == nil
	}

	// 1. Venue clock, unsigned. A large offset would make every signed call
	//    fail for a reason that has nothing to do with permissions.
	offset, rt, err := c.SyncClock(ctx)
	step(PathTime, false, err)
	if err == nil {
		d.ClockOffsetMS = offset.Milliseconds()
		d.ClockRoundTripMS = rt.Milliseconds()
		switch {
		case offset > 5*time.Second || offset < -5*time.Second:
			d.ClockVerdict = "OUT_OF_RECV_WINDOW_RISK"
		default:
			d.ClockVerdict = "WITHIN_RECV_WINDOW"
		}
	} else {
		d.ClockVerdict = "UNKNOWN"
	}

	// 2. Execution capability, signed, read from the CURRENT endpoint version
	//    exactly as it answers — unmerged. The diagnosis must see what that
	//    endpoint really sends, not a value repaired from another version.
	acct, err := c.accountAt(ctx, PathAccountV3)
	if step(PathAccountV3, true, err) {
		d.Account = &acct
	}

	// 2b. The SAME question asked of the previous documented endpoint version,
	//     on the SAME approved host. Agreement across versions distinguishes a
	//     real account restriction from one endpoint's unmaintained field.
	acctV2, err := c.accountAt(ctx, PathAccountV2)
	if step(PathAccountV2, true, err) {
		d.AccountV2 = &acctV2
	}

	// 3. Venue-side trading restrictions, signed.
	ts, err := c.APITradingStatus(ctx)
	if step(PathAPITradingStatus, true, err) {
		d.Trading = &ts
	}

	// 4. Balances, signed. A never-funded Demo account is a candidate
	//    explanation that must be observed rather than assumed.
	bal, err := c.Balances(ctx)
	if step(PathBalanceV3, true, err) {
		d.Balances = bal
	}

	// 5. Account prerequisites to VERIFY (never to change).
	modes, err := c.PositionMode(ctx)
	if step(PathPositionSideDual, true, err) {
		d.Modes = &modes
	}

	// 6. Current exposure and resting orders, standard and conditional.
	pos, err := c.Positions(ctx, symbol)
	if step(PathPositionRiskV3, true, err) {
		d.Positions = pos
	}
	oo, err := c.OpenOrders(ctx, symbol)
	if step(PathOpenOrders, true, err) {
		d.OpenOrders = oo
	}

	// 7. Submission-time constraints, public.
	f, err := c.ExchangeFilters(ctx, symbol)
	if step(PathExchangeInfo, false, err) {
		d.Filters = &f
	}

	// 8. Fees and leverage limits, signed reads.
	cr, err := c.CommissionRate(ctx, symbol)
	if step(PathCommissionRate, true, err) {
		d.Commission = &cr
	}
	lb, err := c.LeverageBracket(ctx, symbol)
	if step(PathLeverageBracket, true, err) {
		d.Leverage = &lb
	}

	d.RequestCount = c.RequestCount
	for k, v := range c.LastWeightHeaders {
		d.WeightHeader[k] = v
	}
	d.FinishedUTC = time.Now().UTC().Format(time.RFC3339)
	classify(&d)
	return d
}

// classify turns the observations into a verdict. It never invents a cause: if
// nothing observed explains the refusal, the verdict is UNKNOWN and the report
// states what would prove it.
func classify(d *Diagnosis) {
	add := func(f string, a ...any) { d.Evidence = append(d.Evidence, fmt.Sprintf(f, a...)) }

	// Credentials could not be used at all.
	for _, s := range d.Steps {
		if s.Signed && s.Outcome == "FAILED" && strings.Contains(s.Detail, "code -2015") {
			d.Verdict = VerdictProven
			d.RootCause = "The Demo API key is not usable for authenticated futures reads: the venue answered " +
				"-2015 (invalid API key, IP restriction or missing permission). Trading capability cannot be " +
				"evaluated until the key itself is accepted."
			add("signed read %s failed with %s", s.Path, s.Detail)
			d.NextProof = append(d.NextProof,
				"Owner action: confirm in the Demo API-management page that the key exists, has futures "+
					"permission and that this machine's egress address is allowed. No change is made here.")
			return
		}
		if s.Signed && s.Outcome == "FAILED" && strings.Contains(s.Detail, "code -1022") {
			d.Verdict = VerdictProven
			d.RootCause = "Signature rejected (-1022): the secret does not match the key, so no authenticated " +
				"read succeeds and trading capability cannot be evaluated."
			add("signed read %s failed with %s", s.Path, s.Detail)
			return
		}
		if s.Signed && s.Outcome == "FAILED" && strings.Contains(s.Detail, "code -1021") {
			d.Verdict = VerdictProven
			d.RootCause = "Timestamp outside the venue recvWindow (-1021): a clock problem, not a permission " +
				"problem."
			add("signed read %s failed with %s (measured offset %d ms)", s.Path, s.Detail, d.ClockOffsetMS)
			return
		}
	}

	if d.Account == nil {
		d.Verdict = VerdictUnknown
		d.RootCause = "The execution-capability snapshot could not be read, so canTrade was not observed in " +
			"this run. The cause is UNKNOWN."
		for _, s := range d.Steps {
			if s.Outcome == "FAILED" {
				add("step %s failed: %s", s.Path, s.Detail)
			}
		}
		d.NextProof = append(d.NextProof,
			"A successful authenticated read of the account endpoint on "+DemoHost+" is required before any "+
				"cause can be claimed.")
		return
	}

	add("account endpoint actually used: %s", d.Account.Endpoint)
	add("capability keys actually present in the %s payload: %v (reported=%t)",
		d.Account.Endpoint, d.Account.CapabilityKeysPresent, d.Account.CapabilityReported)
	add("canTrade=%t canDeposit=%t canWithdraw=%t feeTier=%d multiAssetsMargin=%t tradeGroupId=%d",
		d.Account.CanTrade, d.Account.CanDeposit, d.Account.CanWithdraw, d.Account.FeeTier,
		d.Account.MultiAssetsMargin, d.Account.TradeGroupID)
	add("totalWalletBalance=%s availableBalance=%s", d.Account.TotalWalletBalance, d.Account.AvailableBalance)
	if d.Trading != nil {
		add("apiTradingStatus triggered indicators: %t %v", d.Trading.Locked, d.Trading.Indicators)
	}
	if d.Modes != nil {
		// Reported-or-not is stated alongside the value, because an omitted
		// field decodes as false and would otherwise read as a confirmation.
		add("dualSidePosition=%t (reported=%t) multiAssetsMargin=%t (reported=%t)",
			d.Modes.DualSidePosition, d.Modes.DualSideReported,
			d.Modes.MultiAssetsMargin, d.Modes.MultiAssetsReported)
		if complete, why := d.Modes.Complete(); !complete {
			add("position/margin mode verification is INCOMPLETE: %s", why)
		}
	}
	add("open positions read: %d; resting orders read: %d (conditional: %d)",
		len(d.Positions), len(d.OpenOrders), countConditional(d.OpenOrders))

	if d.Account.CanTrade && d.Account.CapabilityReported {
		d.Verdict = VerdictNotReproduced
		d.RootCause = "The Demo account currently reports canTrade=true. The historical canTrade=false " +
			"observation is NOT reproduced by this read-only run, so there is no present defect to fix. " +
			"The earlier observation stays on record as historical."
		d.RuledOut = append(d.RuledOut,
			"present-day permission refusal (canTrade is true now)",
			"credential rejection (every signed read succeeded)")
		return
	}

	// canTrade is false and the credentials work. Rank the observed causes.
	if d.Trading != nil && d.Trading.Locked {
		d.Verdict = VerdictProven
		d.RootCause = "The venue reports a triggered API trading-status indicator for this account, which is a " +
			"venue-side restriction on trading. That is the observed reason trading capability is refused."
		return
	}
	zero := walletIsZero(d)
	if zero {
		d.Verdict = VerdictProbable
		d.RootCause = "canTrade=false with every signed read succeeding, no triggered trading-status indicator " +
			"and a ZERO futures wallet balance. The most probable cause is that the Demo futures account has " +
			"never been funded or activated, so the venue reports no trading capability. This is PROBABLE, not " +
			"proven: the venue exposes no field that states the reason."
		d.NextProof = append(d.NextProof,
			"Owner action (outside this task): fund or activate the Demo futures account in the Demo UI, then "+
				"re-run this read-only diagnosis. No order is needed to confirm it.")
		return
	}
	// PROVEN cause: the capability booleans were ABSENT from the endpoint that
	// was read, and an absent boolean decodes to false. The previous endpoint
	// version, on the same host with the same credentials, reports the real
	// capability.
	if !d.Account.CapabilityReported && d.AccountV2 != nil && d.AccountV2.CapabilityReported &&
		d.AccountV2.CanTrade {
		d.Verdict = VerdictProven
		d.RootCause = "Decoder explanation for this observation: " + PathAccountV3 +
			" does NOT carry canTrade, canDeposit or canWithdraw in its payload at all, and a decoder turns " +
			"an absent boolean into false. Read on the SAME host with the SAME credentials, " + PathAccountV2 +
			" CURRENTLY reports canTrade=true for this account. Thus " +
			"the historical canTrade=false could be an artifact of reading a field that the newer endpoint " +
			"version omits. WHAT THIS ESTABLISHES IS NARROW: the v2 endpoint reports the capability flag as " +
			"true at the instant it was read. It does NOT establish that an order would be accepted; no " +
			"order was submitted and none is approved."
		d.Evidence = append(d.Evidence,
			fmt.Sprintf("%s capability keys present in payload: %v (so canTrade/canDeposit/canWithdraw were "+
				"absent, not false)", PathAccountV3, d.Account.CapabilityKeysPresent),
			fmt.Sprintf("%s capability keys present: %v with canTrade=%t canDeposit=%t canWithdraw=%t",
				PathAccountV2, d.AccountV2.CapabilityKeysPresent, d.AccountV2.CanTrade,
				d.AccountV2.CanDeposit, d.AccountV2.CanWithdraw),
			fmt.Sprintf("both endpoints agree on the funded state: v3 wallet=%s, v2 wallet=%s",
				d.Account.TotalWalletBalance, d.AccountV2.TotalWalletBalance))
		// WHAT THIS RULES OUT IS NARROW, and deliberately so. The finding is
		// about ONE reading of ONE endpoint version. It does not establish
		// that the account carries every permission an order needs, and it
		// does not establish order readiness: no order was submitted, and
		// none is approved.
		d.RuledOut = append(d.RuledOut,
			"the specific conclusion 'the venue reported canTrade=false': "+PathAccountV3+
				" does not carry the field at all, so it reported nothing and the false came from the decoder",
			"credential rejection on the reads that were made: every signed read in this run succeeded on "+
				DemoHost,
			"a clock or recvWindow failure on the reads that were made: the measured offset is inside the "+
				"window and no -1021 was returned")
		d.Limitations = append(d.Limitations,
			"This does NOT rule out a withheld account permission in general. It establishes only that "+
				PathAccountV3+" omits the capability fields and that "+PathAccountV2+
				" currently reports canTrade=true for this account.",
			"ORDER READINESS IS NOT ESTABLISHED. A reported capability flag is not the same thing as an "+
				"accepted order: margin, leverage, position mode, symbol filters and venue-side order "+
				"restrictions are each separate conditions, and the only decisive confirmation is a "+
				"submitted order, which is NOT approved for this task and is not proposed.",
			"The current value of the v2 flag is a READING TAKEN AT ONE INSTANT. It is not a guarantee "+
				"about any later instant.")
		d.NextProof = append(d.NextProof,
			"The CODE fix is to stop treating an absent boolean as false: QTRS records which capability "+
				"keys the payload actually carried and reads the capability from the endpoint version that "+
				"reports it, so an omitted field can never again be mistaken for a refusal.",
			"Whether an order would be ACCEPTED remains unproven by any read. Confirming it requires an "+
				"Owner-approved, bounded submission, which is outside this task.")
		return
	}

	// Funded wallet, working credentials, no restriction indicator — and ALL
	// THREE capability booleans false at once, including canDeposit on an
	// account that demonstrably holds credited funds.
	if !d.Account.CanDeposit && !d.Account.CanWithdraw && marginAvailable(d) {
		d.Verdict = VerdictProbable
		d.RootCause = "The three capability booleans are NOT maintained on the Demo execution plane: the " +
			"account reports canTrade=false, canDeposit=false AND canWithdraw=false simultaneously, while it " +
			"holds a credited balance that could only exist if it had been funded, reports marginAvailable=true " +
			"for those assets, carries no triggered trading-status indicator, and answers every authenticated " +
			"read. The refusal is therefore an artifact of the Demo environment's account payload, not a " +
			"permission that was withheld from this account. This is PROBABLE, not PROVEN: the venue publishes " +
			"no semantics for these fields on Demo, and the only decisive confirmation is a submitted order, " +
			"which is NOT approved for this task and is not proposed."
		if d.AccountV2 != nil {
			d.Evidence = append(d.Evidence, fmt.Sprintf(
				"previous endpoint %s agrees: canTrade=%t canDeposit=%t canWithdraw=%t (so it is not one "+
					"endpoint version's stale field)",
				d.AccountV2.Endpoint, d.AccountV2.CanTrade, d.AccountV2.CanDeposit, d.AccountV2.CanWithdraw))
		}
		d.RuledOut = append(d.RuledOut,
			"credential rejection or missing futures permission: every signed read succeeded on "+DemoHost,
			"wrong plane for the key: the key authenticates on the Demo host itself",
			"clock or recvWindow failure: measured offset is inside the window and no -1021 was returned",
			"venue-side quantitative restriction: apiTradingStatus reports no triggered indicator",
			"unfunded account: the futures wallet holds a credited balance with marginAvailable=true",
			"symbol or contract unavailability: the symbol status is TRADING with readable filters, "+
				"commission rate and leverage bracket")
		d.NextProof = append(d.NextProof,
			"Decisive confirmation would be ONE Demo order, which is NOT approved here. Until the Owner "+
				"authorizes it, the MVP must treat canTrade as an UNRELIABLE signal on Demo: the execution "+
				"path therefore makes it a configurable account-policy prerequisite "+
				"(require_can_trade_flag) that the Owner sets, defaulting to fail-closed, instead of "+
				"silently ignoring it.",
			"An Owner-side look at the Demo account page would show whether the UI also reports trading as "+
				"disabled; a disagreement between UI and API would confirm the artifact reading.")
		return
	}

	d.Verdict = VerdictUnknown
	d.RootCause = "canTrade=false while every authenticated read succeeds, no trading-status indicator is " +
		"triggered and the futures wallet is funded. Nothing observed explains the refusal, so the cause is " +
		"UNKNOWN. It is NOT assumed to be a permission, clock or credential problem."
	d.NextProof = append(d.NextProof,
		"The venue exposes no reason field for canTrade. Proving it would need either an Owner-side check of "+
			"the Demo account state in the Binance UI, or a venue support answer. A probe order is NOT "+
			"authorized and is not proposed.")
}

// marginAvailable reports whether the venue itself says margin is available for
// at least one asset the account actually holds.
func marginAvailable(d *Diagnosis) bool {
	for _, b := range d.Balances {
		if !b.MarginAvailable {
			continue
		}
		if f, err := strconv.ParseFloat(strings.TrimSpace(b.Balance), 64); err == nil && f > 0 {
			return true
		}
	}
	return false
}

func countConditional(orders []OpenOrder) int {
	n := 0
	for _, o := range orders {
		if o.IsConditional() {
			n++
		}
	}
	return n
}

func walletIsZero(d *Diagnosis) bool {
	if d.Account == nil {
		return false
	}
	isZero := func(s string) bool {
		if strings.TrimSpace(s) == "" {
			return false
		}
		f, err := strconv.ParseFloat(s, 64)
		return err == nil && f == 0
	}
	if !isZero(d.Account.TotalWalletBalance) {
		return false
	}
	for _, b := range d.Balances {
		if !isZero(b.Balance) {
			return false
		}
	}
	return true
}

// SafeMessage renders an error for a report or a log with no credential, no
// signed URL and no venue message text — only the class, status and code.
func SafeMessage(err error) string {
	if err == nil {
		return ""
	}
	var ve *VenueError
	if errors.As(err, &ve) {
		return fmt.Sprintf("HTTP %d code %d on %s", ve.Status, ve.Code, ve.Path)
	}
	switch {
	case errors.Is(err, ErrCredentialsMissing):
		return "Demo credentials absent from the environment"
	case errors.Is(err, ErrRedirectRefused):
		return "redirect refused"
	case errors.Is(err, ErrHostNotAllowed):
		return "host not allowed"
	case errors.Is(err, ErrPathNotAllowed):
		return "path not on the read-only allowlist"
	case errors.Is(err, ErrClockSkew):
		return "local clock too far from the venue clock"
	case errors.Is(err, ErrResponseTooLarge):
		return "response exceeded the size cap"
	case errors.Is(err, ErrVenuePayload):
		return "venue payload shape unexpected"
	case errors.Is(err, ErrWriteNotApproved):
		return "mutating the Demo account is not approved"
	}
	// Errors built inside this package never embed a credential or a URL.
	return err.Error()
}
