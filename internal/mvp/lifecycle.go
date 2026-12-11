package mvp

import (
	"context"
	"fmt"
	"qtrs/internal/demo"
	"strconv"
	"time"
)

func (e *Engine) auditFailure(what string) {
	e.health.DatabaseAvailable = false
	e.AuditIncomplete = append(e.AuditIncomplete, what+" incomplete")
	e.lastError = what + " incomplete"
}

var errSpendBlocked = fmt.Errorf("%w: unbounded or exhausted provider budget", ErrProviderUnavailable)

func (r *AIRunner) invoke(ctx context.Context, a *Accounting, ad Adapter, b Brief, i int, manage bool) (RawResponse, error) {
	q := b.Context
	kind, model := "fixture", ad.Name()
	hp, paid := ad.(*HTTPProvider)
	if paid {
		if q.Validate() != nil || q.SessionID != a.SessionID || !r.now().Before(q.RequestedUTC.Add(q.TTL)) {
			return RawResponse{}, errSpendBlocked
		}
		kind, model = hp.Kind, hp.Model
		if a.AIUsageUnknownCalls > 0 || hp.MaxUSDPerToken <= 0 || isNaNOrInf(hp.MaxUSDPerToken) || a.AITokensToday+*r.cfg.AI.MaxTokensPerCall > *r.cfg.AI.MaxTokensPerDay || a.AICostUSDToday+float64(*r.cfg.AI.MaxTokensPerCall)*hp.MaxUSDPerToken > *r.cfg.AI.MaxCostPerDayUSD {
			return RawResponse{}, errSpendBlocked
		}
		hp.maxTotal = *r.cfg.AI.MaxTokensPerCall
	}
	var raw RawResponse
	var err error
	if manage {
		raw, err = ad.ReviewPosition(ctx, b)
	} else {
		raw, err = ad.ProposeEntry(ctx, b)
	}
	if paid {
		if raw.TokensUsed <= 0 {
			raw.UsageReported = false
			err = ErrProviderUnavailable
		}
		raw.CostUSD = float64(raw.TokensUsed) * hp.MaxUSDPerToken
	}
	if r.db != nil {
		outcome := "ANSWERED"
		if err != nil {
			outcome = "UNAVAILABLE"
		}
		purpose := q.Purpose
		if manage {
			purpose = "MANAGEMENT"
		}
		c := AICallRecord{RequestID: fmt.Sprintf("%s/%d", q.RequestID, i), SessionID: q.SessionID, SnapshotID: q.SnapshotID, PositionID: q.PositionID, Purpose: purpose, Adapter: ad.Name(), ProviderKind: kind, Model: model, PromptVersion: q.PromptVersion, SchemaVersion: "1", RequestedUTC: q.RequestedUTC, AnsweredUTC: r.now(), ExpiresUTC: q.RequestedUTC.Add(q.TTL), Outcome: outcome, Action: raw.Action, Confidence: raw.Confidence, Rationale: raw.Rationale, UsageReported: raw.UsageKnown(), TokensUsed: raw.TokensUsed, CostUSD: raw.CostUSD}
		if r.db.RecordAICall(ctx, c) != nil {
			r.auditFailed = true
			err = ErrRecorderUnavailable
		}
	}
	return raw, err
}

func (r *Runtime) restore(ctx context.Context) error {
	db := r.run.db
	if db == nil {
		return nil
	}
	if err := db.VerifySchema(ctx); err != nil {
		return err
	}
	s, err := db.Recover(ctx)
	if err != nil {
		return err
	}
	e := r.eng
	e.accounting.SessionID = s.OpenSessionID
	e.accounting.SessionStartUTC = s.OpenSessionStartedUTC
	day := r.now().UTC().Truncate(24 * time.Hour)
	e.accounting.UTCDay = day.Format("2006-01-02")
	if err = db.db.QueryRow(ctx, `SELECT count(*),coalesce(sum(tokens_used),0),coalesce(sum(cost_usd),0),count(*) filter(where not usage_reported) FROM demo_ai_calls WHERE requested_at_utc >= $1`, day).Scan(&e.accounting.AICallsToday, &e.accounting.AITokensToday, &e.accounting.AICostUSDToday, &e.accounting.AIUsageUnknownCalls); err != nil {
		return err
	}
	if err = db.db.QueryRow(ctx, `SELECT count(*),count(*) filter(where kind='ENTRY_SUBMITTED') FROM demo_order_events WHERE at_utc >= $1 AND kind LIKE '%_SUBMITTED'`, day).Scan(&e.accounting.OrdersToday, &e.accounting.EntryOrdersToday); err != nil {
		return err
	}
	e.accounting.ProtectiveOrdersToday = e.accounting.OrdersToday - e.accounting.EntryOrdersToday
	if len(s.UnresolvedIntents) > 0 {
		u := s.UnresolvedIntents[0]
		e.exposure = Exposure{State: SlotAmbiguous, ClientID: u.ClientOrderID, IntentID: u.IntentID, Side: u.Side, PendingBaseQty: u.BaseQty, PlannedStopPrice: u.StopPrice, PlannedTakeProfit: u.TakeProfit}
		if len(s.UnresolvedIntents) > 1 {
			return ErrUnknownAck
		}
	}
	return nil
}

func (v *DemoVenue) recordTrades(ctx context.Context, db *PGStore, id string, start time.Time) error {
	trades, ok := v.orderer.(interface {
		UserTrades(context.Context, time.Time, int) ([]demo.UserTrade, error)
	})
	if !ok {
		return ErrRecorderUnavailable
	}
	rows, err := trades.UserTrades(ctx, start, 1000)
	if err != nil || len(rows) >= 1000 {
		return ErrRecorderUnavailable
	}
	for _, t := range rows {
		f := VenueFill{TradeID: t.ID, OrderID: t.OrderID, Symbol: t.Symbol, Side: t.Side, CommissionAsset: t.CommissionAsset, IsMaker: t.Maker, AtUTC: time.UnixMilli(t.Time)}
		for dst, s := range map[*float64]string{&f.Price: t.Price, &f.BaseQty: t.Qty, &f.RealizedQuote: t.RealizedPnl, &f.Commission: t.Commission} {
			x, err := strconv.ParseFloat(s, 64)
			if err != nil || isNaNOrInf(x) {
				return ErrInvalidMarketData
			}
			*dst = x
		}
		if err = db.RecordFill(ctx, id, f); err != nil {
			return err
		}
	}
	return nil
}
