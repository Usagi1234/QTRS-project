package mvp

import (
	"math"
	"strings"
	"testing"
)

const fiveMinutePolicy = "../../configs/demo_mvp.session_xauusdt_rules_5m.yaml"

func fiveMinuteConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig(fiveMinutePolicy)
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestFiveMinutePolicyKeepsTheOwnerLimits(t *testing.T) {
	c := fiveMinuteConfig(t)
	if c.Feed.Timeframe != "5m" || *c.Account.ExpectedLeverage != 20 || *c.Risk.MaxPositionNotionalQuote != 60 ||
		*c.Risk.MaxDailyLossQuote != 5 || *c.Risk.MaxTotalLossQuote != 10 || *c.Risk.RiskPerTradeQuote != 0.55 {
		t.Fatal("the policy does not match the Owner's limits")
	}
	// One evaluation per candle: due again before the next close, but only
	// after the last candle is too old to enter on.
	if tf, _ := TimeframeDuration(c.Feed.Timeframe); *c.AI.ProposalInterval >= tf || *c.AI.ProposalInterval <= *c.Risk.MaxDataAge {
		t.Fatal("the evaluation cadence does not fit a 5m candle")
	}
}

func TestLineStopSitsBeyondTheSlowAverage(t *testing.T) {
	cfg := fiveMinuteConfig(t)
	for _, c := range []struct {
		name          string
		action        EntryAction
		slow, atr     float64
		stop, targetR float64
	}{
		{"long", ActionLong, 3992, 4, 25, 1.5},           // 8 to the line + half an ATR = 10 of 4000
		{"short", ActionShort, 4008, 4, 25, 1.5},         //
		{"too close", ActionLong, 3999.5, 1, 10, 1.5},    // floor
		{"too far", ActionLong, 3900, 4, 100, 1.5},       // widest
		{"against trend", ActionLong, 4008, 4, 100, 1.5}, // no line below
		{"no indicator", ActionLong, 0, 0, 100, 1.5},
	} {
		p := entryPolicy(cfg, Snapshot{LastClose: 4000, SMASlow: c.slow, ATR: c.atr}, c.action)
		if math.Abs(*p.Risk.StopDistanceBps-c.stop) > 1e-9 || math.Abs(*p.Risk.TakeProfitBps-c.stop*c.targetR) > 1e-9 {
			t.Errorf("%s: stop %.4f target %.4f", c.name, *p.Risk.StopDistanceBps, *p.Risk.TakeProfitBps)
		}
	}
	if *cfg.Risk.StopDistanceBps != 100 || *cfg.Risk.TakeProfitBps != 150 {
		t.Fatal("the loaded policy was modified")
	}
}

func TestLineStopSizesInsideEveryLimitAtTwentyTimesLeverage(t *testing.T) {
	cfg := fiveMinuteConfig(t)
	q := baseQuote(goldPx)
	for _, a := range []EntryAction{ActionLong, ActionShort} {
		sign := 1.0
		if a == ActionShort {
			sign = -1
		}
		for _, bps := range []float64{0.5, 5, 20, 60, 300} {
			s := Snapshot{LastClose: goldPx, SMASlow: goldPx * (1 - sign*bps/1e4), ATR: goldPx * 10 / 1e4}
			p := entryPolicy(cfg, s, a)
			plan, err := PlanSubmission(p, a, q, FixtureCapital(cfg, fixedNow), fixedNow)
			if err != nil {
				t.Fatalf("%s %v bps: %v", a, bps, err)
			}
			n, loss := plan.NotionalExact.Float(), plan.Admission.StopLoss.Float()
			if n > 60 || loss > 0.55 {
				t.Fatalf("%s %v bps: notional %v stop loss %v", a, bps, n, loss)
			}
			got := sign * (plan.PriceExact.Float() - plan.StopExact.Float()) / plan.PriceExact.Float() * 1e4
			if math.Abs(got-*p.Risk.StopDistanceBps) > 0.1 {
				t.Fatalf("%s: placed stop %.3f bps, wanted %.3f", a, got, *p.Risk.StopDistanceBps)
			}
		}
	}
}

func TestLineStopRefusesUnusableSettings(t *testing.T) {
	for _, l := range []LineStop{{-1, 10, 1.5}, {0.5, 1, 1.5}, {0.5, 101, 1.5}, {0.5, 10, 0}, {math.NaN(), 10, 1.5}} {
		cfg := fiveMinuteConfig(t)
		cfg.Risk.LineStop = &l
		if cfg.validateLineStop() == nil {
			t.Errorf("%+v was accepted", l)
		}
	}
}

func TestAdvisorNamesTheConfiguredTimeframe(t *testing.T) {
	cfg := fiveMinuteConfig(t)
	a := &Advisor{cfg: cfg, pol: cfg.Advisor, tf: 5 * 60e9, hold: 4 * 3600e9}
	user, _, err := a.request(advisorInput{}, nil)
	if err != nil || !strings.Contains(user, `"candles_5m"`) || !strings.Contains(user, `"indicators_5m"`) ||
		strings.Contains(user, "15m") || strings.Contains(advisorSystem("5m"), "15m") {
		t.Fatalf("the question names the wrong timeframe: %v %s", err, user)
	}
}
