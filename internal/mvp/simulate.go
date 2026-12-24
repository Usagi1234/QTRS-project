package mvp

import (
	"context"
	"fmt"
	"time"

	"qtrs/internal/market"
)

// Offline end-to-end simulation.
//
// SimulateSession drives the entire approved sequence — /start with
// reconciliation, an AI entry decision, a sized submission, durable intent,
// entry, confirmed protection for the actually filled quantity, a HOLD cycle,
// a decided CLOSE, and a session close that requires confirmed flat — against
// SimVenue and MemoryStore.
//
// Nothing here can reach a network: the venue, the recorder and the adapters
// are all in-memory. The market data is synthetic and deterministic, so the
// same inputs always produce the same report. This is a mechanism test, NOT a
// backtest and NOT evidence of profitability; no profit claim is made or
// implied by any field below.

// SimulationReport is the full trace of one simulated session.
type SimulationReport struct {
	Scenario string `json:"scenario"`
	Note     string `json:"note"`

	ConfigVersion string `json:"config_version"`
	// TradingEnabledOverridden records that the simulation ran with an
	// in-memory policy overlay, so the on-disk policy stays safe.
	TradingEnabledOverridden bool `json:"trading_enabled_overridden_for_simulation"`

	Snapshot  Snapshot       `json:"snapshot"`
	Decision  EntryDecision  `json:"entry_decision"`
	Gate      Gate           `json:"risk_gate"`
	Plan      SubmissionPlan `json:"submission_plan"`
	Manage    string         `json:"management_decision"`
	Status    StatusReport   `json:"final_status"`
	VenueEnd  string         `json:"final_exchange_state"`
	Calls     []string       `json:"venue_mutating_calls"`
	AuditKind []string       `json:"audit_records"`
	Events    []string       `json:"engine_events"`
	Steps     []string       `json:"steps"`
	Failed    string         `json:"failure,omitempty"`
}

// SyntheticSymbol is the market synthetic bars are labelled with. Synthetic
// data is still bound to a symbol: an unlabelled bar is refused by validation
// exactly like a real one, so the simulation cannot take a shortcut a live feed
// does not have.
var SyntheticSymbol = market.ActiveSymbol()

// SyntheticBars builds a deterministic closed-bar warmup ending at
// lastCloseUTC, which is first ALIGNED DOWN to the timeframe grid. drift is the
// per-bar close increment, so a positive drift produces an uptrend and a
// negative one a downtrend.
func SyntheticBars(count int, tf time.Duration, lastCloseUTC time.Time, base, drift float64) []Bar {
	out := make([]Bar, 0, count)
	// Alignment is not cosmetic: a bar whose boundaries do not sit on the
	// timeframe grid is not a bar of that timeframe, and validation refuses it.
	lastCloseUTC = lastCloseUTC.UTC().Truncate(tf)
	for i := count - 1; i >= 0; i-- {
		closeAt := lastCloseUTC.Add(-time.Duration(i) * tf).UTC()
		openAt := closeAt.Add(-tf)
		c := base + drift*float64(count-1-i)
		o := c - drift
		hi, lo := c, o
		if o > c {
			hi, lo = o, c
		}
		// A deterministic, non-zero range so the volatility measure exists.
		hi += base * 0.0005
		lo -= base * 0.0005
		out = append(out, Bar{
			Symbol: SyntheticSymbol, Source: "synthetic-deterministic",
			OpenTimeUTC: openAt, CloseTimeExclusive: closeAt,
			Open: o, High: hi, Low: lo, Close: c, Volume: 10,
		})
	}
	return out
}

// TimeframeDuration maps the configured timeframe to a duration.
func TimeframeDuration(tf string) (time.Duration, error) {
	switch tf {
	case "1m":
		return time.Minute, nil
	case "5m":
		return 5 * time.Minute, nil
	case "15m":
		return 15 * time.Minute, nil
	case "1h":
		return time.Hour, nil
	case "4h":
		return 4 * time.Hour, nil
	default:
		return 0, fmt.Errorf("%w: feed.timeframe %q has no duration mapping", ErrConfigInvalid, tf)
	}
}

// simulationPolicy copies the loaded policy and enables trading IN MEMORY ONLY.
// The on-disk policy is never modified, and the venue remains the simulated
// one, so this cannot cause a real order.
func simulationPolicy(cfg *Config) *Config {
	c := *cfg
	risk := *cfg.Risk
	fp := *cfg.Risk.FlattenPolicy
	risk.FlattenPolicy = &fp
	c.Risk = &risk
	ai := *cfg.AI
	ep := *cfg.AI.Entry
	ai.Entry = &ep
	c.AI = &ai
	enabled := true
	c.TradingEnabled = &enabled
	return &c
}

// SimulateSession runs one deterministic LONG or SHORT session end to end.
func SimulateSession(ctx context.Context, cfg *Config, side EntryAction, now time.Time) (SimulationReport, error) {
	rep := SimulationReport{
		Scenario: fmt.Sprintf("%s entry -> confirmed protection -> HOLD -> decided CLOSE -> flat session close",
			side),
		Note: "OFFLINE SIMULATION against an in-memory venue. No network call, no real Demo order and no " +
			"profit claim: this exercises the control, risk and reconciliation mechanism only.",
		ConfigVersion:            cfg.ConfigVersion,
		TradingEnabledOverridden: !*cfg.TradingEnabled,
	}
	step := func(f string, a ...any) { rep.Steps = append(rep.Steps, fmt.Sprintf(f, a...)) }
	fail := func(err error) (SimulationReport, error) {
		rep.Failed = err.Error()
		return rep, err
	}

	if side != ActionLong && side != ActionShort {
		return fail(fmt.Errorf("mvp: the simulation needs LONG or SHORT, not %s", side))
	}
	sim := simulationPolicy(cfg)
	tf, err := TimeframeDuration(sim.Feed.Timeframe)
	if err != nil {
		return fail(err)
	}
	// The simulated clock is aligned to the timeframe grid. Synthetic bars must
	// satisfy exactly the same alignment and finality validation as real ones,
	// so the simulation cannot pass on data a live feed would refuse.
	nowUTC := now.UTC().Truncate(tf)

	// 1. Synthetic, deterministic market data whose trend matches the scenario.
	// The active asset's own price scale: see synBasePx.
	const base = synBasePx
	drift := synDriftPerBar
	if side == ActionShort {
		drift = -synDriftPerBar
	}
	warmup := *sim.Feed.WarmupBars
	if warmup < MinWarmupBars {
		warmup = MinWarmupBars
	}
	bars := SyntheticBars(warmup+4, tf, nowUTC, base, drift)
	snap, err := BuildSnapshot(sim, sim.Account.Symbol, tf, bars, nowUTC, false, false)
	if err != nil {
		return fail(err)
	}
	rep.Snapshot = snap
	if !snap.Readiness.ReadyForNewEntry {
		return fail(fmt.Errorf("mvp: the synthetic snapshot is not ready: %v", snap.Readiness.Blockers))
	}
	step("built a snapshot from %d closed bars; readiness=%t, warnings=%d",
		snap.BarsUsed, snap.Readiness.ReadyForNewEntry, len(snap.Readiness.Warnings))

	// 2. Engine over the simulated venue and the in-memory recorder.
	venue := NewSimVenue()
	store := NewMemoryStore()
	clock := func() time.Time { return nowUTC }
	eng, err := NewEngine(sim, venue, store, clock)
	if err != nil {
		return fail(err)
	}
	ctl, err := NewController(sim, eng, clock)
	if err != nil {
		return fail(err)
	}

	// Account prerequisites are READS. The simulation states what a verified
	// account would look like; it changes no setting anywhere.
	eng.SetPrerequisites(Prerequisites{
		CanTrade: true, CanTradeReported: true,
		LeverageVerified: *sim.Account.ExpectedLeverage, MarginTypeVerified: sim.Account.ExpectedMarginType,
		HedgeModeVerified: *sim.Account.ExpectedHedgeMode, SymbolTradable: true,
		// The venue STATED both modes: presence is part of the prerequisite.
		HedgeModeReported: true, MarginModeReported: true,
	})
	eng.SetHealth(Health{AIAvailable: true, DatabaseAvailable: true, FeedUsable: true,
		ControlState: ControlStopped})
	// The engine revalidates the FULL gate at submission, so it is given the
	// snapshot the decision was made from.
	eng.SetSnapshot(snap)

	owner := Command{UserID: sim.Discord.controlCaller(), ChannelID: sim.Discord.ChannelID, AtUTC: nowUTC}

	// 3. /start reconciles positions AND orders before any entry.
	start := owner
	start.Name = "/start"
	if r := ctl.Handle(ctx, start); !r.Accepted {
		return fail(fmt.Errorf("mvp: /start was refused: %s", r.Refusal))
	}
	step("/start accepted after reconciling positions, standard orders, conditional orders and orphans")

	// A duplicate /start must change nothing.
	if r := ctl.Handle(ctx, start); !r.Accepted {
		return fail(fmt.Errorf("mvp: the duplicate /start was refused: %s", r.Refusal))
	}
	step("a duplicate /start was accepted idempotently and opened no second session")

	// 4. The AI entry decision, from deterministic offline fakes.
	reg := Registry{
		sim.AI.Entry.Proposer: &FakeAdapter{AdapterName: sim.AI.Entry.Proposer,
			EntryScript: []FakeReply{{Response: RawResponse{Action: string(side), Confidence: 0.7,
				Rationale: "offline deterministic fake", TokensUsed: 100, CostUSD: 0,
				UsageReported: true}}},
			ManageScript: []FakeReply{
				{Response: RawResponse{Action: string(ActionHold), Confidence: 0.6, TokensUsed: 80,
					UsageReported: true}},
				{Response: RawResponse{Action: string(ActionClose), Confidence: 0.9, TokensUsed: 80,
					UsageReported: true}},
			}},
		sim.AI.Entry.Checker: &FakeAdapter{AdapterName: sim.AI.Entry.Checker,
			EntryScript: []FakeReply{{Response: RawResponse{Action: string(side), Confidence: 0.6,
				Rationale: "offline deterministic fake", TokensUsed: 100, CostUSD: 0,
				UsageReported: true}}}},
	}
	runner, err := NewAIRunner(sim, reg, clock)
	if err != nil {
		return fail(err)
	}
	acc := eng.Accounting()
	// The brief carries the internal request identity, so the answer can be
	// bound to this exact snapshot and session. The identity is not serialized
	// to the provider.
	entryBrief := BriefFor(sim, snap)
	entryBrief.Context = NewAIRequest(PurposeEntryProposal, snap, acc.SessionID, "", nowUTC,
		*sim.AI.MaxStaleness)
	dec := runner.EntryDecisionNow(ctx, &acc, entryBrief)
	eng.SetAccounting(acc)
	rep.Decision = dec
	if dec.Blocked || dec.Action != side {
		return fail(fmt.Errorf("mvp: the entry decision did not resolve to %s: blocked=%t reason=%s",
			side, dec.Blocked, dec.BlockedReason))
	}
	step("the proposer and the checker agreed on %s; the decision is not blocked", dec.Action)

	// 5. The risk gate, then submission-time sizing against live filters.
	gate := EvaluateGate(sim, snap, eng.Exposure(), eng.Accounting(), eng.Prerequisites(), eng.Health(), nowUTC)
	rep.Gate = gate
	if !gate.NewEntryAllowed {
		return fail(fmt.Errorf("mvp: the risk gate refused the simulated entry: %v", gate.EntryBlockers))
	}
	last := snap.LastClose
	// The simulated filters are the ones actually observed on the Demo plane for
	// the ACTIVE asset (XAUUSDT TRADIFI_PERPETUAL, observed 2026-12-13T05:18Z),
	// written as exact decimal strings exactly as the venue publishes them.
	// They are a fixture, not a live read.
	quote := Quote{
		Symbol: sim.Account.Symbol, Source: "offline-simulation",
		DemoBid: last - synHalfSpread, DemoAsk: last + synHalfSpread, PublicMark: last,
		DecisionPrice: last, AsOfUTC: nowUTC,
		Filters: FilterSet{
			Symbol: sim.Account.Symbol, ContractType: string(market.ActiveContractType()), AsOfUTC: nowUTC,
			TickSize: MustParseDec("0.01"), StepSize: MustParseDec("0.001"),
			MinQty: MustParseDec("0.001"), MaxQty: MustParseDec("600"),
			MinNotional: MustParseDec("5"), MarketMaxQty: MustParseDec("60"),
		},
	}
	// The capital inputs are an OFFLINE FIXTURE, labelled as such: the
	// simulator proves the admission arithmetic runs end to end, not that any
	// real account could carry the position.
	plan, err := PlanSubmission(sim, dec.Action, quote, FixtureCapital(sim, nowUTC), nowUTC)
	if err != nil {
		return fail(err)
	}
	rep.Plan = plan
	step("sized %.8f base at %.2f (notional %.2f) with a stop at %.2f and a take-profit at %.2f, "+
		"re-checking the exchange filters and the price at submission",
		plan.BaseQty, plan.ReferencePx, plan.NotionalQuote, plan.StopPrice, plan.TakeProfit)

	// 6. Durable intent, then the entry.
	in := Intent{
		IntentID: "sim-intent-1", ClientOrderID: "sim-entry-1", SessionID: eng.Accounting().SessionID,
		Symbol: sim.Account.Symbol, DecisionNote: "offline simulation",
	}
	if err := eng.OpenEntry(ctx, plan, gate, in); err != nil {
		return fail(err)
	}
	if got := eng.Exposure().State; got != SlotFilled {
		return fail(fmt.Errorf("mvp: the simulated entry left the slot %s, not FILLED", got))
	}
	step("the in-memory fixture recorded the intent BEFORE the send; the venue filled %.8f",
		eng.Exposure().FilledBaseQty)

	// 7. Protection, confirmed for the quantity that is actually filled.
	if err := eng.EnsureProtection(ctx, in); err != nil {
		return fail(err)
	}
	if unp, _ := eng.Unprotected(); unp {
		return fail(fmt.Errorf("mvp: the position is still EMERGENCY_UNPROTECTED after protection"))
	}
	step("native protection was confirmed for the actual filled quantity %.8f", eng.Exposure().FilledBaseQty)

	// 8. One HOLD cycle, then a decided CLOSE — both through the SAME runner as
	//    the entry decision, so every management call is counted against the
	//    same cadence, retry, token and cost budgets.
	askManage := func() (ManageProposal, error) {
		nowUTC = nowUTC.Add(*sim.AI.ProposalInterval)
		exp := eng.Exposure()
		mb, berr := BriefForPosition(sim, snap, exp, nowUTC)
		if berr != nil {
			return ManageProposal{}, berr
		}
		mb.Context = NewAIRequest(PurposeManagement, snap, eng.Accounting().SessionID, exp.PositionID,
			nowUTC, *sim.AI.MaxStaleness)
		a := eng.Accounting()
		p, perr := runner.ManageDecisionNow(ctx, &a, mb.Context, mb)
		eng.SetAccounting(a)
		return p, perr
	}
	hold, err := askManage()
	if err != nil {
		return fail(err)
	}
	if hold.Action != ActionHold {
		return fail(fmt.Errorf("mvp: the first management decision was %s, not HOLD", hold.Action))
	}
	step("the management decision was HOLD; the position stayed open and protected")

	closeDec, err := askManage()
	if err != nil {
		return fail(err)
	}
	rep.Manage = string(closeDec.Action)
	if closeDec.Action != ActionClose {
		return fail(fmt.Errorf("mvp: the second management decision was %s, not CLOSE", closeDec.Action))
	}
	if err := eng.ExitPosition(ctx, "the management decision was CLOSE", noSleep); err != nil {
		return fail(err)
	}
	step("the decided exit closed the position through the same bounded machinery as the emergency exit")

	// 9. /status, then a session close that requires confirmed flat.
	st := ctl.Status(ctx)
	rep.Status = st
	closeCmd := owner
	closeCmd.Name = "/close-session"
	if r := ctl.Handle(ctx, closeCmd); !r.Accepted {
		return fail(fmt.Errorf("mvp: the session close was refused: %s", r.Refusal))
	}
	step("/close-session confirmed flat with no residual entry order")

	rep.Status = ctl.Status(ctx)
	rep.VenueEnd = venue.State()
	rep.Calls = venue.MutatingCalls()
	rep.AuditKind = store.AuditKinds()
	rep.Events = eng.Events
	return rep, nil
}

func noSleep(context.Context, time.Duration) error { return nil }
