package mvp

import (
	"strconv"
	"strings"
	"testing"
)

// The leverage truth table.
//
// Two different questions are asked at every leverage, and r2 could not tell
// them apart because it had only one answer:
//
//   - the CASH predicate: can this capital carry this size at this leverage,
//     once the stop loss, fees, slippage and one funding settlement are paid
//     out of the same budget;
//   - the POLICY result: is this leverage inside the approved experimental
//     range at all.
//
// They are not the same. At L1 the cash arithmetic may well be comfortable
// precisely because the size collapses, and a build that reported "affordable"
// would be answering the wrong question. The policy refuses L1 and L2 on the
// range alone, before any arithmetic is consulted.
func TestLeverageTruthTableSeparatesTheCashPredicateFromThePolicyResult(t *testing.T) {
	body := exampleYAML(t)
	const shipped = "expected_leverage: 3"
	if !strings.Contains(body, shipped) {
		t.Fatalf("the example no longer contains %q; update this test", shipped)
	}
	cases := []struct {
		leverage     int
		policyAdmits bool
	}{
		{1, false}, {2, false}, {3, true}, {5, true}, {10, true}, {20, true}, {50, true}, {51, false},
	}
	for _, c := range cases {
		t.Run(leverageName(c.leverage), func(t *testing.T) {
			// POLICY: the configuration itself either loads or is refused.
			patched := strings.Replace(body, shipped, "expected_leverage: "+strconv.Itoa(c.leverage), 1)
			cfg, err := LoadConfig(writeTemp(t, patched))
			if c.policyAdmits && err != nil {
				t.Fatalf("L%d is inside the approved range and must load: %v", c.leverage, err)
			}
			if !c.policyAdmits {
				if err == nil {
					t.Fatalf("L%d is outside the approved experimental range and must be refused",
						c.leverage)
				}
				if !strings.Contains(err.Error(), "account.expected_leverage") {
					t.Fatalf("the refusal must name the field it is about, got: %v", err)
				}
				// The policy result is REFUSE regardless of what the cash
				// arithmetic would have said, so there is nothing further to
				// evaluate: no plan is produced at all.
				return
			}

			// CASH: with the policy satisfied, the arithmetic must still hold,
			// and the plan must be sized rather than merely "allowed".
			yes := true
			cfg.TradingEnabled = &yes
			plan, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, fixedNow),
				fixedNow)
			if err != nil {
				t.Fatalf("L%d: the cash predicate must hold for the experimental defaults: %v",
					c.leverage, err)
			}
			if !plan.Admission.CashPredicate {
				t.Fatalf("L%d: a produced plan must carry the cash predicate it passed", c.leverage)
			}
			if plan.QtyExact.Cmp(MustParseDec("0")) <= 0 {
				t.Fatalf("L%d: an admitted plan must carry a positive quantity: %s", c.leverage,
					plan.QtyExact)
			}
			// Higher leverage raises only the CARRYING capacity. It never
			// raises the risk budget, so the stop loss stays inside it.
			if plan.Admission.StopLoss.Cmp(MustParseDec("0.55")) > 0 {
				t.Fatalf("L%d: the realised stop loss %s exceeded risk_per_trade_quote", c.leverage,
					plan.Admission.StopLoss)
			}
		})
	}
}

// Small capital RESIZES. It does not refuse, and it does not quietly borrow
// capacity it does not have: at a usable 10.75 quote the carrying capacity, not
// the risk budget, is what binds, and the size lands on the venue's 0.001 step.
func TestSmallCapitalResizesToTheCarryingCapacityOnTheVenueStep(t *testing.T) {
	cfg := freshConfig(t)
	yes := true
	cfg.TradingEnabled = &yes
	// 17.00 quote of capital at the fixture rate.
	small := 17.0 * fixtureFXRate
	cfg.Risk.Capital.CapitalTHB = &small

	plan, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow)
	if err != nil {
		t.Fatalf("a small capital must resize, not refuse: %v", err)
	}
	if got := plan.Admission.UsableQuote; got.Cmp(MustParseDec("10.75")) != 0 {
		t.Fatalf("usable must be min(17, 17) less the 6.25 reserve = 10.75, got %s", got)
	}
	if got := plan.QtyExact; got.Cmp(MustParseDec("0.008")) != 0 {
		t.Fatalf("the size must floor to the 0.001 step at the carrying capacity, want 0.008, got %s", got)
	}
	// Everything this entry needs must still fit inside that usable figure.
	needed, err := plan.Admission.MarginInitial.Add(plan.Admission.AllIn)
	if err != nil {
		t.Fatalf("add: %v", err)
	}
	if needed.Cmp(plan.Admission.UsableQuote) > 0 {
		t.Fatalf("initial margin plus the all-in estimate %s must fit the usable %s", needed,
			plan.Admission.UsableQuote)
	}
}

// Price and quantity live on the venue's grid, exactly. A stop that is not on
// the tick is rejected by the venue, and a quantity that is not on the step is
// either rejected or silently truncated — and a silently truncated quantity is
// an unprotected one.
func TestTheActiveAssetPlanLandsExactlyOnTheVenueTickAndStep(t *testing.T) {
	cfg := freshConfig(t)
	yes := true
	cfg.TradingEnabled = &yes
	plan, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow)
	if err != nil {
		t.Fatalf("PlanSubmission: %v", err)
	}
	step := MustParseDec("0.001")
	tick := MustParseDec("0.01")
	onGrid := func(v Dec, grid Dec) bool {
		floored, ferr := v.FloorToStep(grid)
		if ferr != nil {
			t.Fatalf("floor %s to %s: %v", v, grid, ferr)
		}
		return floored.Cmp(v) == 0
	}
	if !onGrid(plan.QtyExact, step) {
		t.Fatalf("quantity %s is not on the 0.001 step", plan.QtyExact)
	}
	for name, px := range map[string]Dec{
		"reference": plan.PriceExact, "stop": plan.StopExact, "take profit": plan.TakeProfitExact,
	} {
		if !onGrid(px, tick) {
			t.Fatalf("the %s price %s is not on the 0.01 tick", name, px)
		}
	}
	if plan.NotionalExact.Cmp(MustParseDec("5")) < 0 {
		t.Fatalf("the notional %s is below the venue MIN_NOTIONAL of 5", plan.NotionalExact)
	}
	if plan.QtyExact.Cmp(MustParseDec("0.001")) < 0 {
		t.Fatalf("the quantity %s is below the venue minQty of 0.001", plan.QtyExact)
	}
	if plan.QtyExact.Cmp(MustParseDec("60")) > 0 {
		t.Fatalf("the quantity %s is above the venue market maxQty of 60", plan.QtyExact)
	}
}

func leverageName(l int) string { return "L" + strconv.Itoa(l) }
