// Command qtrs-backtest replays the SMA + RSI rules over public XAUUSDT
// candles. It reads public market data only: no key, no account, no order and
// no database.
package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"strconv"
	"time"

	"qtrs/internal/backtest"
	"qtrs/internal/market"
	"qtrs/internal/mvp"
	"qtrs/internal/strategy"
)

func main() {
	if err := run(); err != nil {
		fmt.Fprintln(os.Stderr, "qtrs-backtest:", err)
		os.Exit(1)
	}
}

func run() error {
	path := flag.String("config", "configs/demo_mvp.session_xauusdt_rules.yaml", "runtime policy")
	days := flag.Int("days", 400, "days of history to request")
	fee := flag.Float64("fee-bps", 4, "fee per side")
	slip := flag.Float64("slippage-bps", 1, "assumed slippage per side")
	research := flag.Bool("research", false, "run the candidates of docs/STRATEGY_RESEARCH_2026-12-23.md")
	flag.Parse()
	cfg, err := mvp.LoadConfig(*path)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	bars, funding, err := load(ctx, cfg, *days)
	if err != nil {
		return err
	}
	if len(bars) < 100 {
		return fmt.Errorf("only %d candles available", len(bars))
	}
	c := cfg.Risk.Capital
	p := backtest.Params{StopBps: *cfg.Risk.StopDistanceBps, TakeProfitBps: *cfg.Risk.TakeProfitBps,
		FeeBps: *fee, SlippageBps: *slip, MaxHold: *c.MaxHoldingDuration - *c.CloseoutLead, Timeframe: 15 * time.Minute}
	fmt.Printf("XAUUSDT 15m  %s .. %s  %d candles  %d funding settlements\n",
		bars[0].Open.Format(time.DateOnly), bars[len(bars)-1].Open.Format(time.DateOnly), len(bars), len(funding))
	fmt.Printf("stop %.0f  target %.0f  fee %.1f  slippage %.1f (bps)  max hold %s\n\n",
		p.StopBps, p.TakeProfitBps, p.FeeBps, p.SlippageBps, p.MaxHold)

	if *research {
		runResearch(bars, funding, p)
		return nil
	}
	all := backtest.Run(bars, funding, p)
	cut := bars[len(bars)*7/10].Open
	var early, late, long, short []backtest.Trade
	for _, t := range all {
		if t.Entry.Before(cut) {
			early = append(early, t)
		} else {
			late = append(late, t)
		}
		if t.Long {
			long = append(long, t)
		} else {
			short = append(short, t)
		}
	}
	notional := *cfg.Risk.MaxPositionNotionalQuote
	fmt.Println("group         trades  win%  gross/trade  t(gross)  net/trade  t(net)    PF   net USDT  maxDD USDT")
	for _, g := range []struct {
		name string
		ts   []backtest.Trade
	}{{"all", all}, {"first 70%", early}, {"last 30%", late}, {"long", long}, {"short", short}} {
		s := backtest.Summarize(g.ts)
		fmt.Printf("%-12s %7d %5.1f %12.2f %9.2f %10.2f %7.2f %5.2f %10.2f %11.2f\n", g.name, s.Trades, s.WinRate*100,
			s.GrossMean, s.GrossTStat, s.NetMean, s.NetTStat, s.ProfitFactor, s.NetTotal/1e4*notional, s.MaxDrawdown/1e4*notional)
	}
	fmt.Println("\nexits:", backtest.Summarize(all).Reasons)
	fmt.Printf("gross and net are bps per trade; USDT assumes a fixed %.0f USDT position.\n", notional)
	fmt.Println("Not modelled: session limits, order caps, rejected orders, Demo-versus-public price basis.")
	return nil
}

// runResearch prints every variant against criteria fixed in advance.
func runResearch(bars []backtest.Bar, funding []backtest.Funding, p backtest.Params) {
	fmt.Println("variant                  trades  win%   gross  t(gross)     net  t(net)    PF  net@2x slip  periods+  maxDD bps  pass")
	from, span := bars[0].Open, bars[len(bars)-1].Open.Sub(bars[0].Open)+p.Timeframe
	for _, rules := range []strategy.Rules{strategy.RSIReversal, strategy.DayBreakout, strategy.USMomentum} {
		for _, pause := range []bool{false, true} {
			q := p
			q.Rules, q.PauseAfterStop = &rules, pause
			ts := backtest.Run(bars, funding, q)
			s := backtest.Summarize(ts)
			var per [6]float64
			for _, t := range ts {
				per[int(6*t.Entry.Sub(from)/span)] += t.NetBps
			}
			good := 0
			for _, v := range per {
				if v > 0 {
					good++
				}
			}
			q.SlippageBps *= 2
			d := backtest.Summarize(backtest.Run(bars, funding, q))
			name := rules.Name
			if pause {
				name += " +pause"
			}
			fmt.Printf("%-24s %6d %5.1f %7.2f %9.2f %7.2f %7.2f %5.2f %12.2f %7d/6 %10.0f  %v\n", name, s.Trades, s.WinRate*100,
				s.GrossMean, s.GrossTStat, s.NetMean, s.NetTStat, s.ProfitFactor, d.NetMean, good, s.MaxDrawdown,
				s.Trades >= 100 && s.NetMean > 0 && s.NetTStat > 2 && good >= 4 && d.NetMean > 0)
			fmt.Printf("    net bps by period %.0f  exits %v\n", per, s.Reasons)
		}
	}
}

func load(ctx context.Context, cfg *mvp.Config, days int) ([]backtest.Bar, []backtest.Funding, error) {
	const step = 15 * time.Minute
	tf, err := market.ParseTimeframe(cfg.Feed.Timeframe)
	if err != nil {
		return nil, nil, err
	}
	if tf.Duration != step {
		return nil, nil, fmt.Errorf("only 15m is supported, not %s", tf.Code)
	}
	cl := market.NewPublicClient()
	now := time.Now().UTC()
	start := now.AddDate(0, 0, -days).Truncate(step)
	var raw []mvp.Bar
	for from := start; from.Before(now); {
		to := from.Add(1000 * step)
		cs, err := cl.TradeKlines(ctx, tf, from.UnixMilli(), to.UnixMilli()-1, 1000)
		if err != nil {
			return nil, nil, err
		}
		for _, c := range cs {
			if c.CloseTimeExclusive.After(now) {
				continue
			}
			b := mvp.Bar{Symbol: market.ActiveSymbol(), OpenTimeUTC: c.OpenTime.UTC(), CloseTimeExclusive: c.CloseTimeExclusive.UTC(), Source: "public"}
			for _, f := range []struct {
				to *float64
				v  string
			}{{&b.Open, c.Open.String()}, {&b.High, c.High.String()}, {&b.Low, c.Low.String()}, {&b.Close, c.Close.String()}, {&b.Volume, c.BaseVolume.String()}} {
				if *f.to, err = strconv.ParseFloat(f.v, 64); err != nil {
					return nil, nil, err
				}
			}
			raw = append(raw, b)
		}
		from = to
	}
	// The indicators come from the SAME snapshot code the live bot uses.
	warm := *cfg.Feed.WarmupBars
	out := make([]backtest.Bar, len(raw))
	for i, b := range raw {
		out[i] = backtest.Bar{Open: b.OpenTimeUTC, O: b.Open, H: b.High, L: b.Low, C: b.Close}
		if i+1 < warm {
			continue
		}
		s, err := mvp.BuildSnapshot(cfg, b.Symbol, step, raw[i+1-warm:i+1], b.CloseTimeExclusive, false, false)
		if err != nil {
			return nil, nil, err
		}
		out[i].SMAFast, out[i].SMASlow, out[i].ATR, out[i].RSI = s.SMAFast, s.SMASlow, s.ATR, s.RSI
		out[i].Ready = s.Readiness.ReadyForNewEntry
	}
	var funding []backtest.Funding
	for from := start; from.Before(now); from = from.Add(30 * 24 * time.Hour) {
		fs, err := cl.FundingRates(ctx, from.UnixMilli(), from.Add(30*24*time.Hour).UnixMilli()-1, 1000)
		if err != nil {
			return nil, nil, err
		}
		for _, f := range fs {
			r, err := strconv.ParseFloat(f.FundingRate.String(), 64)
			if err != nil {
				return nil, nil, err
			}
			funding = append(funding, backtest.Funding{At: f.FundingTime.UTC(), Rate: r})
		}
	}
	return out, funding, nil
}
