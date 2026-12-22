package mvp

import (
	"context"
	"strings"
	"testing"
	"time"
)

func loadRules(t *testing.T) *Config {
	t.Helper()
	c, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestUSDCapitalNeedsNoExchangeRate(t *testing.T) {
	c, now := loadRules(t), time.Date(2026, 12, 23, 1, 0, 0, 0, time.UTC)
	in := FixtureCapital(c, now)
	in.FX = FXRate{}
	margin := 4999.5
	in.AvailableMarginQuote = &margin
	capital, _, _, usable, err := usableCapital(c, in, now)
	if err != nil {
		t.Fatal(err)
	}
	if capital.String() != "30" || usable.String() != "23.75" {
		t.Fatalf("capital=%s usable=%s: a large Demo wallet must not enlarge the capital", capital, usable)
	}
	margin = 10
	if _, _, _, usable, err = usableCapital(c, in, now); err != nil || usable.String() != "3.75" {
		t.Fatalf("a smaller wallet must bound the capital: usable=%s err=%v", usable, err)
	}
}

func TestUSDCapitalRefusesAmbiguousPolicies(t *testing.T) {
	thb, rate, day := 1000.0, 34.17, 24*time.Hour
	for name, change := range map[string]func(*CapitalPolicy){
		"both currencies": func(p *CapitalPolicy) { p.CapitalTHB = &thb },
		"an unused rate":  func(p *CapitalPolicy) { p.FXRateTHBPerUSD = &rate },
		"unused validity": func(p *CapitalPolicy) { p.FXRateValidity = &day },
		"no capital":      func(p *CapitalPolicy) { p.CapitalUSD = nil },
		"zero capital":    func(p *CapitalPolicy) { p.CapitalUSD = new(float64) },
		"reserve too big": func(p *CapitalPolicy) { v := 6.25; p.CapitalUSD = &v },
	} {
		c := loadRules(t)
		change(c.Risk.Capital)
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "risk.capital.capital_") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// The production capital read, against the synthetic venue: no rate configured.
func TestUSDCapitalReachesTheProductionRead(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	defer h.stop()
	usd, p := 30.0, h.svc.Process.Runtime.cfg.Risk.Capital
	p.CapitalTHB, p.FXRateTHBPerUSD, p.FXRateObservedAtUTC, p.FXRateSource, p.FXRateValidity = nil, nil, nil, nil, nil
	if _, err := h.svc.Process.capitalInputs(context.Background()); err == nil {
		t.Fatal("a policy without USD capital or a rate was accepted")
	}
	p.CapitalUSD = &usd
	in, err := h.svc.Process.capitalInputs(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if capital, _, _, _, err := usableCapital(h.svc.Process.Runtime.cfg, in, h.now()); err != nil || capital.String() != "30" {
		t.Fatalf("capital=%s err=%v", capital, err)
	}
}
