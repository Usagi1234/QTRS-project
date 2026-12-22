package mvp

import (
	"context"
	"testing"

	"qtrs/internal/demo"
)

func ruleConfig(t *testing.T, cfg *Config) *Config {
	t.Helper()
	no := false
	cfg.AI.Entry.Proposer, cfg.AI.Entry.Checker, cfg.AI.Entry.RequireAgreement = AdapterRule, AdapterClaude, &no
	cfg.AI.ProvidersEnabled, cfg.AI.Async = &no, nil
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestRuleModeDecidesWithoutAnyModel(t *testing.T) {
	cfg := ruleConfig(t, freshConfig(t))
	r, err := NewAIRunner(cfg, ProductionRegistry(cfg), nil)
	if err != nil {
		t.Fatal(err)
	}
	q := testEntryRequest()
	q.RequestedUTC = r.now()
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: q.Timeframe, LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}
	acc := Accounting{SessionID: q.SessionID}
	d := r.EntryDecisionNow(context.Background(), &acc, b)
	if d.Blocked || d.Action != ActionLong {
		t.Fatalf("got %+v", d)
	}
	if acc.AIUsageUnknownCalls != 0 || acc.AITokensToday != 0 || acc.AICostUSDToday != 0 {
		t.Fatalf("a rule must cost nothing: %+v", acc)
	}
}

func TestRuleModeRefusesAnyModelPath(t *testing.T) {
	yes := true
	for name, mut := range map[string]func(*Config){
		"providers": func(c *Config) { c.AI.ProvidersEnabled = &yes },
		"agreement": func(c *Config) { c.AI.Entry.RequireAgreement = &yes },
		"async":     func(c *Config) { c.AI.Async = &AsyncSubscriptionConfig{Enabled: &yes, SecretPath: "/x"} },
		"checker":   func(c *Config) { c.AI.Entry.Proposer, c.AI.Entry.Checker = AdapterGPT, AdapterRule },
	} {
		cfg := ruleConfig(t, freshConfig(t))
		mut(cfg)
		if cfg.Validate() == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestRuleModeComposesWithoutProvidersOrListener(t *testing.T) {
	cfg := newDiscordHarness(t).cfg
	*cfg.TradingEnabled = true
	ruleConfig(t, cfg)
	if err := ServiceSwitchesOn(cfg, true); err != nil {
		t.Fatal(err)
	}
	t.Setenv(demo.ExecutionApprovalEnvVar, demo.ExecutionApprovalValue)
	proc, err := ComposeDemo(cfg, demo.NewClient(nil), &PGStore{db: noIODatabase{}}, ModelBinding{}, ModelBinding{})
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := proc.Runtime.run.proposer.(RuleAdapter); !ok || len(proc.asyncServers) != 0 {
		t.Fatalf("proposer=%T listeners=%d", proc.Runtime.run.proposer, len(proc.asyncServers))
	}
}

// signalAdapter feeds the rules fixed indicators, so the whole runtime path is
// driven by the rule's own answer whatever the synthetic market does.
type signalAdapter struct {
	RuleAdapter
	in Brief
}

func (s *signalAdapter) with(b Brief) Brief {
	b.LastClose, b.SMAFast, b.SMASlow, b.ATR, b.RSI = s.in.LastClose, s.in.SMAFast, s.in.SMASlow, s.in.ATR, s.in.RSI
	return b
}
func (s *signalAdapter) ProposeEntry(c context.Context, b Brief) (RawResponse, error) {
	return s.RuleAdapter.ProposeEntry(c, s.with(b))
}
func (s *signalAdapter) ReviewPosition(c context.Context, b Brief) (RawResponse, error) {
	return s.RuleAdapter.ReviewPosition(c, s.with(b))
}

func TestRuleModeRunsTheWholeLifecycle(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ruleConfig(t, h.rt.cfg)
	a := &signalAdapter{in: Brief{LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}}
	h.rt.run.proposer = a
	h.command("/start")
	h.stepUntil(5, "rule entry filled and protected", filledAndProtected)
	h.step()
	if h.svc.Venue.Position() <= 0 {
		t.Fatal("an intact trend must be held")
	}
	a.in = Brief{LastClose: 3580, SMAFast: 3585, SMASlow: 3595, ATR: 10, RSI: 25}
	for i := 0; i < 3 && h.svc.Venue.Position() != 0; i++ {
		h.step()
	}
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("the reversal did not close cleanly: pos=%v stops=%v", h.svc.Venue.Position(), h.svc.Venue.OpenConditional())
	}
}
