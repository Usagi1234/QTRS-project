package mvp

import (
	"strings"
	"testing"
	"time"
)

// readyState builds a state in which a new entry IS allowed, so each test can
// break exactly one thing and prove that one thing blocks.
func readyState(t *testing.T) (*Config, Snapshot, Exposure, Accounting, Prerequisites, Health) {
	t.Helper()
	cfg := freshConfig(t)
	yes := true
	cfg.TradingEnabled = &yes
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars)
	snap, err := BuildSnapshot(cfg, "XAUUSDT", tf, bars, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	exp := Exposure{State: SlotFree, Side: SideFlat}
	acc := Accounting{UTCDay: fixedNow.Format("2006-01-02"), SessionStartUTC: fixedNow.Add(-time.Minute)}
	pre := Prerequisites{
		CanTrade: true, CanTradeReported: true,
		LeverageVerified: *cfg.Account.ExpectedLeverage, MarginTypeVerified: cfg.Account.ExpectedMarginType,
		HedgeModeVerified: *cfg.Account.ExpectedHedgeMode, SymbolTradable: true,
		HedgeModeReported: true, MarginModeReported: true,
		ReconciledUTC: fixedNow.Add(-10 * time.Second), StandardOrdersSeen: true, ConditionalOrdersSeen: true,
	}
	h := Health{AIAvailable: true, DatabaseAvailable: true, FeedUsable: true, ControlState: ControlStarted}
	return cfg, snap, exp, acc, pre, h
}

func TestTheReadyStateAllowsANewEntry(t *testing.T) {
	cfg, s, e, a, p, h := readyState(t)
	g := EvaluateGate(cfg, s, e, a, p, h, fixedNow)
	if !g.NewEntryAllowed {
		t.Fatalf("the baseline must allow an entry, blockers: %v", g.EntryBlockers)
	}
	if !g.ExposureManagementAllowed {
		t.Fatal("exposure management must always be allowed")
	}
}

// TestEveryBlockerStopsNewEntriesAndNeverStopsManagement is the invariant the
// review amendments require, asserted one cause at a time.
func TestEveryBlockerStopsNewEntriesAndNeverStopsManagement(t *testing.T) {
	cases := []struct {
		name   string
		break_ func(*Config, *Snapshot, *Exposure, *Accounting, *Prerequisites, *Health)
		want   string
	}{
		{"trading disabled in policy", func(c *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, _ *Health) {
			no := false
			c.TradingEnabled = &no
		}, "trading_enabled is false"},
		{"the session is stopped", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, h *Health) {
			h.ControlState = ControlStopped
		}, "only /start admits new entries"},
		{"the session expired", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, h *Health) {
			h.SessionExpired = true
		}, "has expired"},
		{"the AI path is down", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, h *Health) {
			h.AIAvailable = false
		}, "AI decision path is unavailable"},
		{"the database is down", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, h *Health) {
			h.DatabaseAvailable = false
		}, "cannot be durably confirmed"},
		{"the feed is unusable", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, h *Health) {
			h.FeedUsable = false
		}, "feed is not usable"},
		{"the snapshot is not ready", func(_ *Config, s *Snapshot, _ *Exposure, _ *Accounting,
			_ *Prerequisites, _ *Health) {
			s.Readiness = Readiness{ReadyForNewEntry: false, Blockers: []string{"synthetic blocker"}}
		}, "synthetic blocker"},
		{"the symbol is not tradable", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.SymbolTradable = false
		}, "does not report the symbol as tradable"},
		{"leverage does not match", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.LeverageVerified = 21
		}, "not a setting this process may change"},
		{"margin type does not match", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.MarginTypeVerified = "ISOLATED"
		}, "verified margin type"},
		{"hedge mode does not match", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.HedgeModeVerified = true
		}, "verified hedge mode"},
		{"canTrade is reported false", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.CanTrade = false
		}, "not trade-capable"},
		{"the capability flag was absent from the payload", func(_ *Config, _ *Snapshot, _ *Exposure,
			_ *Accounting, p *Prerequisites, _ *Health) {
			p.CanTradeReported = false
			p.CanTrade = false
		}, "did not contain the trading-capability flag"},
		{"nothing was reconciled yet", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.ReconciledUTC = time.Time{}
		}, "have not been reconciled"},
		{"only standard orders were read", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.ConditionalOrdersSeen = false
		}, "reconciliation is incomplete"},
		{"the reconciliation is too old", func(_ *Config, _ *Snapshot, _ *Exposure, _ *Accounting,
			p *Prerequisites, _ *Health) {
			p.ReconciledUTC = fixedNow.Add(-24 * time.Hour)
		}, "older than max_data_age"},
		{"the slot holds a pending order", func(_ *Config, _ *Snapshot, e *Exposure, _ *Accounting,
			_ *Prerequisites, _ *Health) {
			e.State = SlotPending
		}, "no pyramiding"},
		{"the slot is ambiguous", func(_ *Config, _ *Snapshot, e *Exposure, _ *Accounting,
			_ *Prerequisites, _ *Health) {
			e.State = SlotAmbiguous
		}, "holds risk capacity until reconciliation"},
		{"the daily accounting belongs to another day", func(_ *Config, _ *Snapshot, _ *Exposure,
			a *Accounting, _ *Prerequisites, _ *Health) {
			a.UTCDay = "2000-01-01"
		}, "must be rolled before trading"},
		{"the daily loss limit is reached on the DAY base", func(c *Config, _ *Snapshot, _ *Exposure,
			a *Accounting, _ *Prerequisites, _ *Health) {
			// The day limit is measured on the DAY base only. Setting the
			// session base instead must not satisfy it, and vice versa: that
			// conflation is what let one number clear two different limits.
			a.DayRealizedQuote = -*c.Risk.MaxDailyLossQuote
		}, "UTC-day net loss"},
		{"the session loss limit is reached", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.RealizedQuote = -*c.Risk.MaxSessionLossQuote
		}, "session net loss"},
		{"the daily order limit is reached", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.OrdersToday = *c.Risk.MaxOrdersPerDay
		}, "daily order count"},
		{"the session order limit is reached", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.OrdersSession = *c.Risk.MaxOrdersPerSession
		}, "session order count"},
		{"the daily AI call budget is spent", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.AICallsToday = *c.AI.MaxCallsPerDay
		}, "daily AI call budget"},
		{"the session AI call budget is spent", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.AICallsSession = *c.AI.MaxCallsPerSession
		}, "session AI call budget"},
		{"the daily token budget is spent", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.AITokensToday = *c.AI.MaxTokensPerDay
		}, "daily AI token budget"},
		{"the daily cost budget is spent", func(c *Config, _ *Snapshot, _ *Exposure, a *Accounting,
			_ *Prerequisites, _ *Health) {
			a.AICostUSDToday = *c.AI.MaxCostPerDayUSD
		}, "daily AI cost budget"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			cfg, s, e, a, p, h := readyState(t)
			c.break_(cfg, &s, &e, &a, &p, &h)
			g := EvaluateGate(cfg, s, e, a, p, h, fixedNow)
			if g.NewEntryAllowed {
				t.Fatal("this condition must block a NEW entry")
			}
			if !strings.Contains(strings.Join(g.EntryBlockers, " | "), c.want) {
				t.Fatalf("the blocker must explain itself (%q): %v", c.want, g.EntryBlockers)
			}
			// The invariant: management is never switched off, whatever failed.
			if !g.ExposureManagementAllowed {
				t.Fatal("exposure management must remain allowed under every blocker")
			}
		})
	}
}

func TestPendingAndPartialSlotsHoldRiskCapacityUntilReconciliation(t *testing.T) {
	holding := []SlotState{
		SlotIntentDurable, SlotPending, SlotPartiallyFilled, SlotFilled, SlotAmbiguous, SlotClosing,
	}
	for _, s := range holding {
		if !s.HoldsCapacity() {
			t.Fatalf("%s must hold risk capacity", s)
		}
	}
	if SlotFree.HoldsCapacity() {
		t.Fatal("only FREE releases capacity")
	}
}

func TestTheEmergencyExitIsRequiredAfterTheUnprotectedBoundAndIsIndependentOfAnyModel(t *testing.T) {
	cfg, s, e, a, p, h := readyState(t)
	cfg.Risk.FlattenPolicy.OnUnprotected = FlattenImmediately
	e = Exposure{State: SlotFilled, Side: SideLong, FilledBaseQty: 0.01,
		OpenedUTC: fixedNow.Add(-time.Hour)}
	e.Protection.UnprotectedSince = fixedNow.Add(-*cfg.Risk.FlattenPolicy.MaxUnprotectedDuration - time.Second)

	// Both models and the database are down, and the session is stopped: none
	// of that may prevent the deterministic exit.
	h = Health{ControlState: ControlStopped}
	g := EvaluateGate(cfg, s, e, a, p, h, fixedNow)
	if !g.EmergencyExitRequired {
		t.Fatal("an unprotected position beyond the bound must require the deterministic exit")
	}
	if !g.ExposureManagementAllowed {
		t.Fatal("management must be allowed so the exit can run")
	}
	if !strings.Contains(g.EmergencyReason, "without consulting any model") {
		t.Fatalf("the reason must state the independence: %q", g.EmergencyReason)
	}

	// HOLD_AND_ALERT governs what happens BEFORE the deadline, and nothing
	// more. It may alert and wait while the bound has not elapsed...
	cfg.Risk.FlattenPolicy.OnUnprotected = FlattenHoldAndLert
	waiting := e
	waiting.Protection.UnprotectedSince = fixedNow.Add(-time.Second)
	if g := EvaluateGate(cfg, s, waiting, a, p, h, fixedNow); g.EmergencyExitRequired {
		t.Fatal("HOLD_AND_ALERT may wait while the unprotected bound has not elapsed")
	}
	// ...but it CANNOT hold an unprotected position past the bound. An alerting
	// policy with no action after the deadline is an indefinite hold, which is
	// the loophole the independent review found.
	if g := EvaluateGate(cfg, s, e, a, p, h, fixedNow); !g.EmergencyExitRequired {
		t.Fatal("HOLD_AND_ALERT must not suppress the deterministic exit past the bound")
	}
}

func TestProtectionMustCoverTheActualFilledQuantity(t *testing.T) {
	p := ProtectionState{StopConfirmed: true, CoveredBaseQty: 0.001, StopPrice: 99500}
	if !p.Covers(0.001) {
		t.Fatal("protection sized exactly to the fill covers it")
	}
	if p.Covers(0.002) {
		t.Fatal("protection sized for an earlier, smaller fill does NOT cover a grown position")
	}
	if (ProtectionState{CoveredBaseQty: 10, StopPrice: 99500}).Covers(1) {
		t.Fatal("an unconfirmed stop covers nothing, whatever quantity it names")
	}
	// A stop with no usable trigger price is not protection either, however it
	// was acknowledged.
	if (ProtectionState{StopConfirmed: true, CoveredBaseQty: 10}).Covers(1) {
		t.Fatal("a stop with trigger price 0 covers nothing")
	}
	// A take-profit quantity is never protection: it is tracked, and it is kept
	// out of coverage entirely.
	if (ProtectionState{TakeProfitConfirmed: true, TakeProfitBaseQty: 10}).Covers(1) {
		t.Fatal("a profit target does not fire in an adverse move and never counts as a stop")
	}
}

func TestRiskUnitsCoverPendingAndFilledNotionalTogether(t *testing.T) {
	e := Exposure{PendingBaseQty: 0.002, FilledBaseQty: 0.003}
	if got := e.NotionalQuote(100000); got != 500 {
		t.Fatalf("pending plus filled notional %v, want 500", got)
	}
}

func TestAccountingIncludesFeesAndFunding(t *testing.T) {
	a := Accounting{RealizedQuote: -10, UnrealizedQuote: -5, FeesQuote: 2, FundingQuote: 1}
	if got := a.NetQuote(); got != -18 {
		t.Fatalf("net %v, want -18 (realized + unrealized - fees - funding)", got)
	}
	if got := a.LossQuote(); got != 18 {
		t.Fatalf("loss %v, want 18", got)
	}
	if (Accounting{RealizedQuote: 100}).LossQuote() != 0 {
		t.Fatal("a profit is not a loss")
	}
}

func TestQuoteMeasuresSpreadBasisAndSlippage(t *testing.T) {
	q := Quote{DemoBid: 99990, DemoAsk: 100010, PublicMark: 100500, DecisionPrice: 99000}
	if got := q.Mid(); got != 100000 {
		t.Fatalf("mid %v", got)
	}
	if got := q.SpreadBps(); got < 1.99 || got > 2.01 {
		t.Fatalf("spread %v bps, want about 2", got)
	}
	if got := q.BasisBps(); got < 49.9 || got > 50.1 {
		t.Fatalf("public-versus-Demo basis %v bps, want about 50", got)
	}
	if got := q.SlippageBps(); got < 100 {
		t.Fatalf("slippage from the decision price %v bps, want about 101", got)
	}
}

// goldPx is the reference price of the active asset in the offline fixtures.
// It is the observed XAUUSDT mark of 2026-12-13, used as a FIXTURE number only:
// no price is a forecast and none is approved.
const goldPx = 3734.86

// baseQuote is the active-asset quote fixture. Its filters are the venue's
// OBSERVED XAUUSDT/TRADIFI_PERPETUAL filters (tick 0.01, step 0.001, minQty
// 0.001, maxQty 600, market maxQty 60, MIN_NOTIONAL 5), not the BTC-shaped
// numbers the r2 fixtures carried: a size that is legal at a 0.0001 step can
// be illegal at a 0.001 step, so sizing proven against the wrong grid proves
// nothing about the asset actually being traded.
func baseQuote(px float64) Quote {
	spread := px * 0.0001
	return Quote{
		Symbol: "XAUUSDT", Source: "test-fixture",
		DemoBid: px - spread, DemoAsk: px + spread, PublicMark: px, DecisionPrice: px, AsOfUTC: fixedNow,
		Filters: FilterSet{
			Symbol: "XAUUSDT", ContractType: "TRADIFI_PERPETUAL", AsOfUTC: fixedNow,
			TickSize: MustParseDec("0.01"), StepSize: MustParseDec("0.001"),
			MinQty: MustParseDec("0.001"), MaxQty: MustParseDec("600"),
			MinNotional: MustParseDec("5"), MarketMaxQty: MustParseDec("60"),
		},
	}
}

func TestPlanSubmissionSizesFromRiskAndRespectsExchangeFilters(t *testing.T) {
	cfg, _, _, _, _, _ := readyState(t)
	plan, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow)
	if err != nil {
		t.Fatalf("PlanSubmission: %v", err)
	}
	if plan.Side != SideLong {
		t.Fatalf("side %s", plan.Side)
	}
	if plan.NotionalQuote > *cfg.Risk.MaxPositionNotionalQuote {
		t.Fatalf("notional %v exceeds the cap %v", plan.NotionalQuote, *cfg.Risk.MaxPositionNotionalQuote)
	}
	// The stop sits below the entry for a long, the take-profit above, and both
	// are on the exchange tick grid.
	if plan.StopPrice >= plan.ReferencePx || plan.TakeProfit <= plan.ReferencePx {
		t.Fatalf("protective prices are on the wrong side: %+v", plan)
	}
	for _, px := range []float64{plan.StopPrice, plan.TakeProfit} {
		if d, err := DecFromFloat(px, "price"); err != nil || !d.IsMultipleOf(MustParseDec("0.01")) {
			t.Fatalf("%v is not on the 0.01 tick grid", px)
		}
	}

	short, err := PlanSubmission(cfg, ActionShort, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow)
	if err != nil {
		t.Fatalf("PlanSubmission short: %v", err)
	}
	if short.StopPrice <= short.ReferencePx || short.TakeProfit >= short.ReferencePx {
		t.Fatalf("a short's stop is above and its take-profit below: %+v", short)
	}
}

func TestPlanSubmissionRefusesEverySubmissionTimeBound(t *testing.T) {
	cases := []struct {
		name string
		q    func() Quote
		want string
	}{
		{"a wide spread", func() Quote {
			q := baseQuote(goldPx)
			q.DemoBid, q.DemoAsk = 99000, 101000
			return q
		}, "spread"},
		{"the price moved since the decision", func() Quote {
			q := baseQuote(goldPx)
			q.DecisionPrice = 90000
			return q
		}, "moved"},
		{"a large public-versus-Demo basis", func() Quote {
			q := baseQuote(goldPx)
			q.PublicMark = 150000
			return q
		}, "basis"},
		{"a stale quote", func() Quote {
			q := baseQuote(goldPx)
			q.AsOfUTC = fixedNow.Add(-24 * time.Hour)
			return q
		}, "beyond max_data_age"},
		{"no quote at all", func() Quote { return Quote{AsOfUTC: fixedNow} }, "carries no symbol"},
		{"a quote for another market", func() Quote {
			q := baseQuote(goldPx)
			q.Symbol = "ETHUSDT"
			return q
		}, "not the configured"},
		{"filters with no read time", func() Quote {
			q := baseQuote(goldPx)
			q.Filters.AsOfUTC = time.Time{}
			return q
		}, "carries no read time"},
		{"a missing mandatory filter", func() Quote {
			q := baseQuote(goldPx)
			q.Filters.StepSize = DecZero
			return q
		}, "mandatory filter step_size is missing"},
		{"a price so high the risk budget cannot reach the minimum quantity", func() Quote {
			q := baseQuote(goldPx)
			q.Filters.MinQty = MustParseDec("1")
			return q
		}, "below the exchange minimum quantity"},
		{"a minimum notional above the notional cap", func() Quote {
			q := baseQuote(goldPx)
			q.Filters.MinNotional = MustParseDec("1000")
			return q
		}, "below the exchange minimum"},
	}
	cfg, _, _, _, _, _ := readyState(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := PlanSubmission(cfg, ActionLong, c.q(), FixtureCapital(cfg, fixedNow), fixedNow)
			if err == nil {
				t.Fatal("this submission must be refused rather than sent")
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the refusal must explain itself (%q): %v", c.want, err)
			}
		})
	}
}

func TestPlanSubmissionRefusesAnUnsubmittableAction(t *testing.T) {
	cfg, _, _, _, _, _ := readyState(t)
	for _, a := range []EntryAction{ActionNoTrade, EntryAction("HOLD"), EntryAction("")} {
		if _, err := PlanSubmission(cfg, a, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow); err == nil {
			t.Fatalf("%s is not a submittable action", a)
		}
	}
}

func TestTheExchangeFiltersAreRereadAtSubmissionNotCached(t *testing.T) {
	cfg, _, _, _, _, _ := readyState(t)
	// The same policy, two different exchange states: the second refuses.
	if _, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow); err != nil {
		t.Fatalf("the first submission is fine: %v", err)
	}
	tightened := baseQuote(goldPx)
	tightened.Filters.MinNotional = MustParseDec("500")
	if _, err := PlanSubmission(cfg, ActionLong, tightened, FixtureCapital(cfg, fixedNow), fixedNow); err == nil {
		t.Fatal("a tightened exchange minimum must be respected at submission time")
	}
}

func TestAnUnstatedPositionOrMarginModeIsUnverifiedNotOff(t *testing.T) {
	cfg, snap, exp, acc, base, health := readyState(t)

	// The baseline: both modes STATED, and the gate admits an entry.
	if g := EvaluateGate(cfg, snap, exp, acc, base, health, fixedNow); !g.NewEntryAllowed {
		t.Fatalf("the baseline prerequisite set was refused: %v", g.EntryBlockers)
	}

	// An omitted dualSidePosition decodes to false in Go. With the approved
	// hedge mode ALSO false, the VALUE matches and the check would pass on a
	// field the venue never sent — which is the whole defect.
	if *cfg.Account.ExpectedHedgeMode {
		t.Fatal("this test needs the approved hedge mode to be false, which is where the defect hides")
	}
	unstated := base
	unstated.HedgeModeReported = false
	unstated.HedgeModeVerified = false
	g := EvaluateGate(cfg, snap, exp, acc, unstated, health, fixedNow)
	if g.NewEntryAllowed {
		t.Fatal("an unstated position mode was accepted as a confirmed one-way mode")
	}
	if !blockerMentions(g, "UNVERIFIED") {
		t.Fatalf("the refusal does not say the mode is unverified: %v", g.EntryBlockers)
	}
	// It must never stop exposure management.
	if !g.ExposureManagementAllowed {
		t.Fatal("an unverified mode withdrew exposure management")
	}

	unstatedMargin := base
	unstatedMargin.MarginModeReported = false
	if g := EvaluateGate(cfg, snap, exp, acc, unstatedMargin, health,
		fixedNow); g.NewEntryAllowed {
		t.Fatal("an unstated margin mode was accepted")
	}

	verifiedOnMargin := base
	verifiedOnMargin.MarginModeReported = true
	verifiedOnMargin.MarginModeVerified = true
	if g := EvaluateGate(cfg, snap, exp, acc, verifiedOnMargin, health,
		fixedNow); g.NewEntryAllowed {
		t.Fatal("a venue-confirmed multi-assets margin mode was accepted")
	}
}

func blockerMentions(g Gate, want string) bool {
	for _, b := range g.EntryBlockers {
		if strings.Contains(b, want) {
			return true
		}
	}
	return false
}
