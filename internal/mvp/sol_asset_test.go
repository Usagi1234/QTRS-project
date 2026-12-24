package mvp

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"qtrs/internal/market"
)

// useSOL loads the SOL policy, which makes SOL the active asset, and restores
// gold afterwards. Tests using it must not run in parallel.
func useSOL(t *testing.T) *Config { return useSOLPolicy(t, "5m_frequent") }

func useSOLPolicy(t *testing.T, name string) *Config {
	t.Helper()
	t.Cleanup(func() {
		if err := market.SelectActiveAsset("XAUUSDT"); err != nil {
			t.Error(err)
		}
		SyntheticSymbol = market.ActiveSymbol()
	})
	cfg, err := LoadConfig("../../configs/demo_mvp.session_solusdt_rules_" + name + ".yaml")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestThePolicyFileSelectsSOL(t *testing.T) {
	cfg := useSOL(t)
	a := market.ActiveAsset()
	if cfg.Account.Symbol != "SOLUSDT" || a.Symbol != "SOLUSDT" || a.ContractType != market.ContractTypePerpetual || a.BaseUnit != "SOL" {
		t.Fatalf("active asset %+v", a)
	}
	if err := market.RequireSymbolInScope("XAUUSDT"); !errors.Is(err, market.ErrSymbolOutOfScope) {
		t.Fatalf("gold must not be tradable while SOL is active: %v", err)
	}
	if g, err := market.LookupAsset("XAUUSDT"); err != nil || g.Role != market.AssetRoleHistorical || g.BaseUnit != "XAU" {
		t.Fatalf("gold rows must stay readable: %+v %v", g, err)
	}
	if _, err := market.RequireAssetPair("SOLUSDT", market.ContractTypeTradFiPerpetual); err == nil {
		t.Fatal("a cross-labelled SOL pair must be refused")
	}
	if p := advisorSystem("5m"); !strings.Contains(p, "SOLUSDT (SOL perpetual futures)") || strings.Contains(p, "gold") {
		t.Fatalf("the advisor is told the wrong asset: %.90s", p)
	}
	if ic := InstrumentContextFor("SOLUSDT", time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)); ic.SessionRegime != RegimeContinuous || ic.BaseUnit != "SOL" {
		t.Fatalf("instrument context %+v", ic)
	}
}

func TestOnlyApprovedAssetsCanBeSelected(t *testing.T) {
	for _, s := range []string{"BTCUSDT", "ETHUSDT", "solusdt", ""} {
		if err := market.SelectActiveAsset(s); !errors.Is(err, market.ErrSymbolOutOfScope) {
			t.Fatalf("%q must be refused: %v", s, err)
		}
	}
	if market.ActiveSymbol() != "XAUUSDT" {
		t.Fatal("a refused selection must change nothing")
	}
}

// SOL trades in 0.01 steps and its spread is judged by the same limit as gold.
func TestSOLOrderIsSizedNearFiftyAndAWideDemoBookIsRefused(t *testing.T) {
	cfg := useSOL(t)
	now := time.Date(2026, 12, 25, 3, 0, 0, 0, time.UTC)
	quote := func(bid, ask float64) Quote { return solQuote(now, bid, ask) }
	for _, side := range []EntryAction{ActionLong, ActionShort} {
		plan, err := PlanSubmission(cfg, side, quote(61.30, 61.31), FixtureCapital(cfg, now), now)
		if err != nil {
			t.Fatal(err)
		}
		if plan.NotionalQuote < 49.3 || plan.NotionalQuote > 50.3 {
			t.Fatalf("size %.2f is not near 50", plan.NotionalQuote)
		}
	}
	_, err := PlanSubmission(cfg, ActionLong, quote(61.30, 61.41), FixtureCapital(cfg, now), now)
	if err == nil || !strings.Contains(err.Error(), "exceeds max_spread_bps") {
		t.Fatalf("a wide Demo book must be refused: %v", err)
	}
}

func TestSOLSchemaDraftAdmitsExactlyGoldAndSOL(t *testing.T) {
	raw, err := os.ReadFile("../../migrations/drafts/0007_sol_asset_draft.sql")
	if err != nil {
		t.Fatal(err)
	}
	sql := string(raw)
	if n := strings.Count(sql, "\nALTER TABLE demo_"); n != 5 {
		t.Fatalf("%d tables", n)
	}
	for _, bad := range []string{"DELETE", "TRUNCATE", "DROP TABLE", "UPDATE", "INSERT", "BTCUSDT"} {
		if strings.Contains(sql, bad) {
			t.Fatalf("the draft must not contain %s", bad)
		}
	}
}

func solQuote(now time.Time, bid, ask float64) Quote {
	return Quote{Symbol: "SOLUSDT", Source: "test", DemoBid: bid, DemoAsk: ask, PublicMark: 61.30,
		DecisionPrice: 61.30, AsOfUTC: now, Filters: FilterSet{
			Symbol: "SOLUSDT", ContractType: "PERPETUAL", AsOfUTC: now,
			TickSize: MustParseDec("0.01"), StepSize: MustParseDec("0.01"),
			MinQty: MustParseDec("0.01"), MaxQty: MustParseDec("1000000"),
			MinNotional: MustParseDec("5"), MarketMaxQty: MustParseDec("6000"),
		}}
}

func TestSOLTrendPolicyKeepsTheOwnersLimitsAtTheWidestStop(t *testing.T) {
	c := useSOLPolicy(t, "4h_trend")
	if !c.Strategy.trend() || *c.Risk.Capital.CapitalUSD != 100 || *c.Risk.Capital.AllInPerTradeBudgetQuote != 5 ||
		*c.Account.ExpectedLeverage != 20 || *c.Risk.MaxDailyLossQuote != 25 || *c.Risk.MaxTotalLossQuote != 10 || *c.Risk.MaxSpreadBps != 5 {
		t.Fatal("the policy does not match the Owner's limits")
	}
	if *c.Risk.MaxDataAge < 4**c.AI.ProposalInterval {
		t.Fatal("a signal refused for a wide Demo book must be judged again while it is fresh")
	}
	now := time.Date(2026, 12, 25, 4, 1, 0, 0, time.UTC)
	for _, a := range []EntryAction{ActionLong, ActionShort} {
		for _, stop := range []float64{350, 850} {
			plan, err := PlanSubmission(withExits(c, stop, 2*stop), a, solQuote(now, 61.30, 61.31), FixtureCapital(c, now), now)
			if err != nil || plan.NotionalQuote < 49.3 || plan.NotionalQuote > 50.3 {
				t.Fatalf("%s stop %.0f: size %.2f, %v", a, stop, plan.NotionalQuote, err)
			}
		}
	}
}

// A 4h signal lives for a few minutes, so a book that is too wide at first must
// leave the same candle open for another try a minute later.
func TestAnEntryRefusedForAWideBookIsTriedAgainOnTheSameCandle(t *testing.T) {
	h, _, rn := buttonRig(t, upBrief)
	minute := time.Minute
	h.rt.cfg.AI.ProposalInterval = &minute
	limit, tight := h.rt.cfg.Risk.MaxSpreadBps, 0.0001
	try := func() {
		h.clock.Add(int64(minute))
		if _, err := h.rt.Step(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	candle := h.now().Truncate(h.tf)
	h.rt.cfg.Risk.MaxSpreadBps = &tight
	try()
	if h.svc.Venue.Position() != 0 || !strings.Contains(strings.Join(h.rt.Actions, "\n"), "exceeds max_spread_bps") {
		t.Fatalf("not refused for the spread: %v %s", h.rt.Actions, titles(rn))
	}
	h.rt.cfg.Risk.MaxSpreadBps = limit
	try()
	if h.svc.Venue.Position() <= 0 || !h.now().Truncate(h.tf).Equal(candle) {
		t.Fatalf("the same candle was not tried again: %v", h.rt.Actions)
	}
}
