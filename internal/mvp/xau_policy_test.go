package mvp

import (
	"context"
	"errors"
	"qtrs/internal/demo"
	"strings"
	"testing"
	"time"
)

type survey struct {
	family string
	calls  []string
}

func (s *survey) Positions(_ context.Context, symbol string) ([]demo.Position, error) {
	s.calls = append(s.calls, "P"+symbol)
	if s.family == "P" {
		return []demo.Position{{Symbol: "BTCUSDT", PositionAmt: "1"}}, nil
	}
	return nil, nil
}
func (s *survey) OpenOrders(_ context.Context, symbol string) ([]demo.OpenOrder, error) {
	s.calls = append(s.calls, "S"+symbol)
	if s.family == "S" {
		return foreignBook(), nil
	}
	return nil, nil
}
func foreignBook() []demo.OpenOrder {
	return []demo.OpenOrder{{Symbol: "BTCUSDT", ClientOrderID: "other", OrderID: 77, Status: "NEW"}}
}
func (s *survey) AccountAlgoOrders(_ context.Context) ([]demo.OpenOrder, error) {
	s.calls = append(s.calls, "A")
	switch s.family {
	case "A":
		return foreignBook(), nil
	case "error":
		return nil, errors.New("missing")
	case "cap":
		return make([]demo.OpenOrder, MaxInventoryRows), nil
	}
	return nil, nil
}
func TestXAUAccountWideInventory(t *testing.T) {
	for _, kind := range []string{"P", "S", "A", "error", "cap", ""} {
		s := &survey{family: kind}
		inv, e := ReadAccountInventory(context.Background(), s)
		if strings.Join(s.calls, "") != "PSA" {
			t.Fatal(s.calls)
		}
		if kind == "error" || kind == "cap" {
			if e == nil || inv.ReadOK {
				t.Fatal("incomplete accepted")
			}
			continue
		}
		if e != nil || !inv.ReadOK || inv.ForeignExposureFound != (kind != "") {
			t.Fatal(kind, inv, e)
		}
	}
}
func TestXAUCostAdmission(t *testing.T) {
	cfg, _, _, _, _, _ := readyState(t)
	now := fixedNow
	base := FixtureCapital(cfg, now)
	run := func(in AdmissionCapital, px float64, want bool) SubmissionPlan {
		t.Helper()
		p, e := PlanSubmission(cfg, ActionLong, baseQuote(px), in, now)
		if (e == nil) != want {
			t.Fatalf("want admission %t at %v got %v", want, px, e)
		}
		return p
	}
	p := run(base, 3734.86, true)
	a := p.Admission
	if p.QtyExact.String() != "0.014" || p.NotionalExact.String() != "52.28804" || a.StopLoss.String() != "0.5229" || a.AllIn.String() != "1.26800457" || a.MarginInitial.String() != "17.42934667" {
		t.Fatalf("q=%s N=%s stop=%s all=%s margin=%s", p.QtyExact, p.NotionalExact, a.StopLoss, a.AllIn, a.MarginInitial)
	}
	run(base, 60000, false)
	if got := run(base, 55000, true).QtyExact.String(); got != "0.001" {
		t.Fatal(got)
	}
	for _, l := range []int{1, 2, 3, 5, 20, 21, 50, 51} {
		in := base
		in.LeverageVerified = l
		run(in, goldPx, l >= 3 && l <= 50)
	}
	tight := 1.2
	budget := cfg.Risk.Capital.AllInPerTradeBudgetQuote
	cfg.Risk.Capital.AllInPerTradeBudgetQuote = &tight
	run(base, goldPx, false)
	cfg.Risk.Capital.AllInPerTradeBudgetQuote = budget
	in := base
	in.ForeignExposureFound = true
	run(in, goldPx, false)
	in = base
	in.FX.ObservedAtUTC = now.Add(-24*time.Hour - time.Second)
	run(in, goldPx, false)
	in = base
	fee := 5.01
	in.Costs.FeeBpsPerSide = &fee
	run(in, goldPx, false)
	in = base
	in.Reserved.PendingOrderMarginQuote = 7
	in.Reserved.EstimatedCostsQuote = 1
	run(in, goldPx, false)
	yes := true
	in.Reserved.PendingMarginReflected = &yes
	run(in, goldPx, true)
	in.Reserved.PendingMarginReflected = nil
	run(in, goldPx, false)
	in = base
	in.Reserved.UnknownAckMarginQuote = 7
	run(in, goldPx, false)
	in = base
	in.Funding.NextSettlementsUTC = []time.Time{now.Add(time.Hour), now.Add(4 * time.Hour)}
	run(in, goldPx, false)
	in.Funding.NextSettlementsUTC[1] = now.Add(4*time.Hour + time.Second)
	run(in, goldPx, true)
	in.Funding.SettledEvidenceKnown = false
	run(in, goldPx, false)
	in = base
	in.Funding.NextSettlementsUTC = []time.Time{now.Add(8 * time.Hour)}
	zero := 0
	cfg.Risk.Capital.MaxFundingSettlementsPerPosition = &zero
	if got := run(in, goldPx, true).Admission.AllIn.String(); got != "0.67976412" {
		t.Fatal(got)
	}
}
func TestXAUDeadlineUnknownExitKeepsExposure(t *testing.T) {
	ctx := context.Background()
	l, e := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if e != nil {
		t.Fatal(e)
	}
	if e = l.Prepare(ctx, true); e != nil {
		t.Fatal(e)
	}
	r := l.Runtime
	if _, e = r.Step(ctx); e != nil || r.eng.Exposure().FilledBaseQty <= 0 {
		t.Fatal(e, r.Actions)
	}
	r.episode.FirstProvenFillUTC = r.now().Add(-225 * time.Minute)
	l.Venue.CloseBehaviour = []SimBehaviour{{Outcome: SimUnknownAckLost}}
	rep, e := r.Step(ctx)
	if e != nil || !strings.Contains(rep.Detail, "closeout") || r.eng.Exposure().State == SlotFree || r.eng.Exposure().FilledBaseQty == 0 {
		t.Fatal(e, rep.Detail, r.Actions)
	}
	if !r.eng.Exposure().Protection.Covers(r.eng.Exposure().FilledBaseQty) {
		t.Fatal("unknown exit lost protection")
	}
}

func TestXAUStreamEnvelopeAndDST(t *testing.T) {
	f, _, tf := newTestFeed(t, &fixtureREST{})
	b := SyntheticBars(1, tf, fixedNow.Add(-tf), 3734, 1)[0]
	good := string(klinePayload(b, "15m", true, true))
	for _, bad := range []string{strings.Replace(good, "xauusdt", "btcusdt", 1), strings.Replace(good, "XAUUSDT", "BTCUSDT", 1), strings.Replace(good, `"data":{`, `"data":{"s":"BTCUSDT",`, 1)} {
		if _, e := f.Apply(StreamMessage(bad)); e == nil || len(f.Bars()) != 0 {
			t.Fatal(bad)
		}
	}
	for _, x := range []struct{ stamp, zone string }{{"2026-03-08T06:59:59Z", "EST"}, {"2026-03-08T07:00:00Z", "EDT"}, {"2026-11-01T05:59:59Z", "EDT"}, {"2026-11-01T06:00:00Z", "EST"}} {
		at, e := time.Parse(time.RFC3339, x.stamp)
		if e != nil {
			t.Fatal(e)
		}
		if _, _, local := IndexSessionRegime(at); !strings.Contains(local, x.zone) {
			t.Fatal(local)
		}
	}
}
func TestXAUFilterFailures(t *testing.T) {
	cfg, _, _, _, _, _ := readyState(t)
	for _, mut := range []func(*FilterSet){func(f *FilterSet) { f.Symbol = "BTCUSDT" }, func(f *FilterSet) { f.ContractType = "PERPETUAL" }, func(f *FilterSet) { f.ContractType = "" }, func(f *FilterSet) { f.MarketMaxQty = DecZero }, func(f *FilterSet) { f.MinNotional = DecZero }} {
		q := baseQuote(goldPx)
		mut(&q.Filters)
		if _, e := PlanSubmission(cfg, ActionLong, q, FixtureCapital(cfg, fixedNow), fixedNow); e == nil {
			t.Fatal(q.Filters)
		}
	}
}
