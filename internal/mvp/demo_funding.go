package mvp

import (
	"context"
	"time"

	"qtrs/internal/market"
)

// The only admissible source is the pinned Demo client. Read terms afresh
// for each decision. Count elapsed settlements from a separate bounded read.
type executionFunding struct{ p *DemoProcess }

func (d executionFunding) FundingScheduleRead(ctx context.Context, at time.Time, horizon time.Duration) FundingSchedule {
	p := d.p
	r := p.Runtime
	now := r.now
	start := now().UTC()
	age := *r.cfg.Risk.MaxDataAge
	symbol := r.cfg.Account.Symbol
	if symbol != market.ActiveSymbol() || horizon <= 0 || at.After(start) || start.Sub(at) > age {
		return FundingSchedule{}
	}
	ctx, cancel := context.WithTimeout(ctx, readBudget(age))
	defer cancel()
	terms, err := p.client.FundingTerms(ctx, symbol)
	if err != nil {
		return FundingSchedule{}
	}
	received := now().UTC()
	if !validReceipt(start, received, received, age) || !terms.Next.After(received) || terms.Next.Sub(received) > terms.Interval {
		return FundingSchedule{}
	}
	s := FundingSchedule{ReadOK: true, Label: EvidenceObserved, CapRateBps: terms.CapBps, ReceiptUTC: received, Symbol: symbol, Plane: "DEMO"}
	for t := terms.Next; len(s.NextSettlementsUTC) < 32; t = t.Add(terms.Interval) {
		s.NextSettlementsUTC = append(s.NextSettlementsUTC, t)
		if t.After(received.Add(horizon + age)) {
			break
		}
	}
	if r.episode.Active {
		history, e := p.client.SettlementTimes(ctx, symbol)
		end := now().UTC()
		if e != nil || len(history) == 0 || history[len(history)-1].After(end) || history[len(history)-1].Before(terms.Next.Add(-terms.Interval)) || !terms.Next.After(end) || !validReceipt(start, received, end, age) {
			return FundingSchedule{}
		}
		if !coversFunding(history, r.episode.FirstProvenFillUTC, terms.Interval) {
			return FundingSchedule{}
		}
		s.SettlementHistory = history
		s.HistoryReceiptUTC = end
	}
	if ctx.Err() != nil {
		return FundingSchedule{}
	}
	return s
}

func validReceipt(start, receipt, now time.Time, age time.Duration) bool {
	return !start.IsZero() && !receipt.Before(start) && !receipt.After(now) && now.Sub(start) <= age && receipt.Sub(start) <= 5*time.Second
}
func readBudget(age time.Duration) time.Duration {
	if age < 5*time.Second {
		return age
	}
	return 5 * time.Second
}

// A gap intersecting the episode cannot establish a zero settlement count.
// Never extrapolate missing rows from the forward schedule.
func coversFunding(history []time.Time, fill time.Time, interval time.Duration) bool {
	if len(history) == 0 || fill.IsZero() || history[0].After(fill) || interval <= 0 {
		return false
	}
	for i := 1; i < len(history); i++ {
		d := history[i].Sub(history[i-1])
		if d <= 0 || history[i].After(fill) && d > interval {
			return false
		}
	}
	return true
}
