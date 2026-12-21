package mvp

import (
	"context"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strconv"
	"strings"
	"time"
)

type InventoryProof struct {
	Flat, Public, Funding      bool
	Leverage                   int
	Margin                     string
	Available, FeeBps          float64
	BalanceReceipt, FeeReceipt time.Time
}

func (t *ExtTrial) Inventory(ctx context.Context, c *demo.Client) (InventoryProof, error) {
	var out InventoryProof
	b := t.book
	if b.guard == nil || c == nil {
		return out, errTrial
	}
	b.bindDemo(c)
	pub := market.NewPublicClient()
	b.bindPublic(pub)
	return b.inventory(ctx, c, pub)
}
func (b *trialBook) inventory(ctx context.Context, c *demo.Client, pub *market.PublicClient) (InventoryProof, error) {
	var out InventoryProof
	c.BeforeRead = func(string) error { return b.reserveSafety("demo") }
	off, _, err := c.SyncClock(ctx)
	if err != nil || off.Abs() >= time.Second {
		return out, errTrial
	}
	inv, err := ReadAccountInventory(ctx, c)
	if err != nil || !inv.ReadOK || inv.ForeignExposureFound || inv.ActivePositionBaseQty != 0 || inv.ActiveStandardOrders != 0 || inv.ActiveConditionalOrders != 0 {
		return out, errTrial
	}
	out.Flat = true
	if b.phase != "setup" || b.windowLocked() != trialOpen {
		return out, nil
	}
	const sym = "XAUUSDT"
	started := b.now()
	a, err := c.Account(ctx)
	out.BalanceReceipt = b.now().UTC()
	if err != nil || !validReceipt(started, out.BalanceReceipt, b.now(), 3*time.Minute) || !a.CapabilityReported || !a.CanTrade {
		return out, errTrial
	}
	out.Available, err = strconv.ParseFloat(a.AvailableBalance, 64)
	if err != nil || isNaNOrInf(out.Available) || out.Available <= 6.25 {
		return out, errTrial
	}
	sc, err := c.SymbolConfig(ctx, sym)
	if err != nil || sc.Symbol != sym || sc.Leverage < 3 || sc.Leverage > 20 {
		return out, errTrial
	}
	out.Leverage = sc.Leverage
	out.Margin = strings.ToUpper(sc.MarginType)
	if out.Margin == "CROSS" {
		out.Margin = "CROSSED"
	}
	if out.Margin != "CROSSED" && out.Margin != "ISOLATED" {
		return out, errTrial
	}
	bracket, err := c.LeverageBracket(ctx, sym)
	if err != nil || bracket.Symbol != sym || bracket.MaxLeverage < sc.Leverage {
		return out, errTrial
	}
	out.FeeBps, err = observedFee(ctx, c)
	out.FeeReceipt = b.now().UTC()
	if err != nil {
		return out, errTrial
	}
	started = b.now()
	terms, err := c.FundingTerms(ctx, sym)
	end := b.now()
	if err != nil || end.Sub(started) > 5*time.Second || !terms.Next.After(end) || terms.Next.Sub(end) > terms.Interval {
		return out, errTrial
	}
	out.Funding = true
	pub.MaxRetries = 0
	pub.OnAttempt = func(_ string, l, n int, retry bool) error {
		if n != 0 || retry || l > 500 {
			return errTrial
		}
		return b.reserve("public")
	}
	info, err := pub.ExchangeInfo(ctx)
	if err != nil || info.Symbol != sym || info.ContractType != "TRADIFI_PERPETUAL" || info.Status != "TRADING" || info.BaseAsset != "XAU" || info.QuoteAsset != "USDT" {
		return out, errTrial
	}
	rest, err := NewPublicBars(pub, sym, "15m", b.now)
	if err != nil {
		return out, errTrial
	}
	last := b.now().UTC().Truncate(15 * time.Minute)
	bars, err := rest.ClosedBars(ctx, last.Add(-12*time.Hour), last.Add(-time.Millisecond))
	if err != nil || len(bars) != 48 {
		return out, errTrial
	}
	for i, v := range bars {
		if !v.CloseTimeExclusive.Equal(last.Add(time.Duration(i-47) * 15 * time.Minute)) {
			return out, errTrial
		}
	}
	mark, fund, oi := rest.Observations(ctx)
	if !mark.Present || !fund.Present || !oi.Present {
		return out, errTrial
	}
	q, err := NewDemoQuotes(c, sym, time.Now)
	if err != nil {
		return out, errTrial
	}
	// Bind the already observed S1 public mark, without an extra request.
	q.MarkPrice = func(context.Context) MarketObservation {
		if age := b.now().Sub(mark.AsOfUTC); age < 0 || age > 3*time.Minute {
			return MissingObservation("stale S1 mark")
		}
		return mark
	}
	if _, err = q.Quote(ctx, mark.Value); err != nil {
		return out, errTrial
	}
	out.Public = true
	return out, b.mark("s1", strconv.Itoa(sc.Leverage)+":"+out.Margin)
}

func readyDiagnosis(d demo.Diagnosis) bool {
	for _, s := range d.Steps {
		if s.Outcome != "OK" {
			return false
		}
	}
	return d.Host == demo.DemoHost && d.ClockOffsetMS > -1000 && d.ClockOffsetMS < 1000 && d.Account != nil && d.AccountV2 != nil && d.AccountV2.CapabilityReported && d.AccountV2.CanTrade &&
		(!d.Account.CapabilityReported || d.Account.CanTrade) && d.Trading != nil && !d.Trading.Locked && d.Modes != nil && d.Modes.DualSideReported && !d.Modes.DualSidePosition && d.Modes.MultiAssetsReported && !d.Modes.MultiAssetsMargin
}
