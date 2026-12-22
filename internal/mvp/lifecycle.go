package mvp

import (
	"context"
	"fmt"
	"qtrs/internal/demo"
	"qtrs/internal/market"
	"strconv"
	"strings"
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
	if _, rule := ad.(RuleAdapter); rule {
		kind = "rule"
	}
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
			if err == nil {
				// An answer with no usage is unusable, and its spend is UNKNOWN.
				err = ErrProviderUnavailable
			}
			// An error the provider path already reported is KEPT: overwriting
			// it hid the actual cause (a refused reservation, a transport class,
			// an HTTP status) from the audit row and the operator report.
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
	if err != nil && err != s.identityErr {
		return err
	}
	e := r.eng
	// THE ASSET OF THE OPEN SESSION IS NOT ASSUMED. A session recorded against
	// another asset is never resumed under this configuration: the recovery
	// REFUSES, reports the mismatch and takes NO market action of any kind.
	// Reconciliation above has already run, so existing exposure stays read and
	// protected; what is refused is resuming this run on foreign rows.
	if sym := strings.TrimSpace(s.OpenSessionSymbol); s.OpenSessionID != "" &&
		(!strings.EqualFold(sym, market.ActiveSymbol()) ||
			!strings.EqualFold(strings.TrimSpace(s.OpenSessionContractType),
				string(market.ActiveContractType()))) {
		e.auditFailure("recovery-asset")
		return fmt.Errorf(
			"%w: the open session %s was recorded against %s/%s, but the active asset is %s/%s; this run "+
				"does not resume a session of another asset and takes no market action",
			ErrConfigInvalid, orUnknown(s.OpenSessionID), sym,
			orUnknown(s.OpenSessionContractType), market.ActiveSymbol(),
			market.ActiveContractType())
	}
	// The episode anchor and its settlement evidence come back as their own
	// state, exactly as recorded. An unknown anchor refuses new entries; it
	// never re-anchors the clock and never abandons protection.
	// Preserve a verified in-process position if an unrelated orphan is
	// the only recording. Never replace it with a guessed parent.
	if s.identityErr != nil && r.eng.persistedIntent.ClientOrderID != "" {
		return s.identityErr
	}
	if s.Episode.Active && s.episodeIntent.IntentID != "" {
		i := s.episodeIntent
		if i.SessionID != s.OpenSessionID {
			return fmt.Errorf("%w: episode outside open session", ErrConfigInvalid)
		}
		e.persistedIntent = i
		if err := e.restoreReductions(ctx, db, i); err != nil {
			e.reductionConflict = true
			return fmt.Errorf("%w: reduction history: %v", ErrConfigInvalid, err)
		}
		e.exposure = Exposure{State: SlotAmbiguous, Side: i.Side, ClientID: i.ClientOrderID, IntentID: i.IntentID, PlannedStopPrice: i.StopPrice, PlannedTakeProfit: i.TakeProfit}
		if s.missingEpisode {
			if err := db.OpenEpisode(ctx, EpisodeRecord{EpisodeID: s.Episode.EpisodeID, SessionID: i.SessionID, IntentID: i.IntentID, ClientOrderID: i.ClientOrderID, OpenedUTC: i.CreatedUTC}); err != nil {
				e.auditFailure("missing episode repair")
				s.identityErr = fmt.Errorf("%w: cannot restore episode row", ErrConfigInvalid)
			}
		}
		if !s.Episode.FirstProvenFillUTC.IsZero() {
			if _, _, err := db.AnchorEpisodeFromFills(ctx, s.Episode.EpisodeID, i.SessionID, 0, s.EpisodeOpenedUTC); err != nil {
				e.auditFailure("anchor recovery")
			}
		}
	}
	r.episode = s.Episode
	r.episodeClient = s.EpisodeClient
	r.episodeSchedule = s.EpisodeSchedule
	r.episodeSettlements = s.EpisodeSettlementsEvidenced
	r.episodeSettlementsKnown = s.EpisodeSettlementsKnown
	r.episodeNote = s.EpisodeNote
	r.episodeSession = s.EpisodeSessionID
	r.episodeOpenedUTC = s.EpisodeOpenedUTC
	if s.EpisodeNote != "" {
		e.logf("episode recovery: %s", s.EpisodeNote)
	}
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
	// OrdersSession/EntryOrdersSession/ProtectiveOrdersSess are reset to zero
	// by the session-start path and otherwise only ever incremented in
	// memory (risk.go), so without this they silently read back as zero
	// after a restart even though the SAME session already has submissions
	// durably recorded (the real-order gap behind QTRS-DEMO-ORDER-EXECUTION
	// -FIX-001: /status reported "orders_session_all_attempts": 0 for a
	// session with a known ENTRY_SUBMITTED). Rebuild it from the durable
	// history for this session, the same way OrdersToday is rebuilt above.
	if s.OpenSessionID != "" {
		if err = db.db.QueryRow(ctx, `
			SELECT count(*), count(*) filter(where e.kind='ENTRY_SUBMITTED')
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.intent_id = e.intent_id
			 WHERE i.session_id = $1 AND e.kind LIKE '%_SUBMITTED'`,
			s.OpenSessionID).Scan(&e.accounting.OrdersSession, &e.accounting.EntryOrdersSession); err != nil {
			return err
		}
		e.accounting.ProtectiveOrdersSess = e.accounting.OrdersSession - e.accounting.EntryOrdersSession
	}
	// Terminal latches survive the restart; the first COMPLETE reconciliation
	// releases any whose exchange state has since changed (R2-D).
	for _, l := range s.Latches {
		e.RestoreLatch(l.Op, l.Fingerprint, "restored from the recorded latch", l.AtUTC)
	}
	// Protective client ids already used are never reused.
	for _, id := range s.ProtectionIDs {
		if n := protectionSeqOf(s.LatestIntentClientID, id); n >= 0 && n+1 > e.protSeq {
			e.protSeq = n + 1
		}
	}
	var entries, ops []UnresolvedIntent
	for _, u := range s.UnresolvedIntents {
		if u.Operation == "" || u.Operation == OpEntry {
			entries = append(entries, u)
		} else {
			ops = append(ops, u)
		}
	}
	e.SetRecoveredOperations(ops)
	if dv, ok := e.venue.(*DemoVenue); ok {
		for _, u := range ops {
			if u.Operation == OpExit {
				// The newest unknown exit is the one a new exit must not duplicate.
				dv.pendingExit = u.ClientOrderID
			}
		}
	}
	if len(entries) > 0 && s.Episode.Active && (len(entries) != 1 || entries[0].ClientOrderID != s.EpisodeClient) {
		return fmt.Errorf("%w: contradictory recovery parents", ErrConfigInvalid)
	}
	if len(entries) > 0 {
		u := entries[0]
		e.exposure = Exposure{State: SlotAmbiguous, ClientID: u.ClientOrderID, IntentID: u.IntentID, Side: u.Side, PendingBaseQty: u.BaseQty, PlannedStopPrice: u.StopPrice, PlannedTakeProfit: u.TakeProfit}
		if len(entries) > 1 {
			return ErrUnknownAck
		}
		// EXT-R4-02: an intent that was committed and then NEVER sent leaves
		// this slot AMBIGUOUS_UNKNOWN for ever, so a restart after the N2
		// connection-loss rehearsal — or after any crash between the commit and
		// the send — could never become ready again and no later stage was
		// reachable. It is settled here, at the real startup, through the
		// ORDINARY recorded path and only on identity-specific proof of
		// absence. A settlement that cannot be proven or cannot be recorded
		// leaves the slot AMBIGUOUS, which is the safe state, and says so.
		switch settled, serr := r.settleAbsentEntry(ctx, db, u); {
		case settled:
			e.exposure = Exposure{State: SlotFree, Side: SideFlat}
			e.logf("the unresolved entry %s was settled at startup as known-absent with zero wire "+
				"attempts, so the slot is FREE", u.ClientOrderID)
			if serr != nil {
				return serr
			}
		case serr != nil:
			e.auditFailure("startup-settlement")
			e.logf("the unresolved entry %s could NOT be settled (%v), so the slot stays AMBIGUOUS",
				u.ClientOrderID, serr)
		}
	}
	return s.identityErr
}

// settleAbsentEntry settles the one unresolved entry of a restart when, and
// only when, every piece of identity-specific evidence says it never reached
// the venue:
//
//   - the package book recorded NO wire attempt for this exact identity,
//   - the venue's own stable client-order-id history lookup, which is the
//     authority on an order that was accepted and then filled or cancelled,
//     reports that no such order exists,
//   - a COMPLETE reconciliation proves the account flat, with no open or orphan
//     order carrying this identity.
//
// The production recovery guard is read BEFORE and AFTER the settlement, and
// the settlement is accepted only if the guard stops returning this intent AND
// every previously recorded event of the identity — including the UNKNOWN
// acknowledgement and any fault history — is still there. Nothing is resent,
// nothing is deleted, and no rehearsal row gets an exemption inside the guard.
func (r *Runtime) settleAbsentEntry(ctx context.Context, db *PGStore,
	u UnresolvedIntent) (bool, error) {
	if db == nil || u.ClientOrderID == "" || u.IntentID == "" {
		return false, nil
	}
	ev := AbsentEntryEvidence{IntentID: u.IntentID, ClientOrderID: u.ClientOrderID,
		AtUTC: r.now().UTC(), Source: "startup-recovery"}
	// An UNKNOWN that the book shows as really attempted on the wire is NOT
	// settled here: that one needs the exchange's own answer, not an
	// absence. R7UE-02: this used to be computed ONLY from the in-process
	// EXT-001 trial counter, which is nil outside a trial run, so every
	// ordinary session silently skipped the check and could reach
	// "NO_WIRE" for an identity the durable book itself shows was actually
	// submitted. The durable book is now the authority for every session,
	// trial or not; the trial counter is kept as an additional, stricter
	// check for a rehearsal attempt that has not reached the book yet.
	before, berr := db.EntryTrail(ctx, u.ClientOrderID)
	if berr != nil {
		return false, berr
	}
	for _, k := range before.Kinds {
		if k == "ENTRY_SUBMITTED" {
			ev.WireAttempts++
		}
	}
	if t := r.ctl.trial; t != nil {
		if n := t.wireAttemptsFor(u.ClientOrderID); n > ev.WireAttempts {
			ev.WireAttempts = n
		}
	}
	if ev.WireAttempts > 0 {
		return false, nil
	}
	lk, ok := r.eng.venue.(VenueOrderLookup)
	if !ok {
		return false, nil
	}
	ev.LookupSupported = true
	o, found, lerr := lk.OrderByClientID(ctx, u.ClientOrderID)
	if lerr != nil {
		// A failed lookup is not an absence. The slot stays AMBIGUOUS.
		return false, fmt.Errorf("%w: the history lookup for %s failed: %v", ErrUnknownAck,
			u.ClientOrderID, lerr)
	}
	if found {
		ev.LookupFound = true
		return false, nil
	}
	_ = o
	rec, rerr := r.eng.Reconcile(ctx)
	if rerr != nil {
		return false, rerr
	}
	ev.FlatProven = rec.FlatProven
	ev.PositionBaseQty = rec.Position.BaseQty
	for _, vo := range append(append([]VenueOrder{}, rec.EntryOrders...),
		append(rec.Orphans, rec.Protective...)...) {
		if vo.ClientOrderID == u.ClientOrderID {
			ev.OpenOrdersForID++
		}
	}
	if !ev.valid() {
		return false, nil
	}
	// before was already read above (and nothing has written to this
	// identity's history since, as no record has been appended yet), so
	// its Unresolved/IntentCommitted fields are still current here.
	if !before.Unresolved || !before.IntentCommitted {
		return false, nil
	}
	if err := db.SettleAbsentEntry(ctx, ev); err != nil {
		return false, err
	}
	after, aerr := db.EntryTrail(ctx, u.ClientOrderID)
	if aerr != nil {
		return false, aerr
	}
	if after.Unresolved {
		return false, fmt.Errorf("%w: %s is still unresolved after its settlement", ErrUnknownAck,
			u.ClientOrderID)
	}
	if len(after.Kinds) < len(before.Kinds)+1 {
		return false, fmt.Errorf("%w: the recorded history of %s shrank during its settlement",
			ErrUnknownAck, u.ClientOrderID)
	}
	for i, k := range before.Kinds {
		if after.Kinds[i] != k || after.Statuses[i] != before.Statuses[i] {
			return false, fmt.Errorf("%w: the recorded history of %s changed during its settlement",
				ErrUnknownAck, u.ClientOrderID)
		}
	}
	// The settlement is recorded as an audit event too, so it appears in the
	// ordinary trail an operator reads. A failed audit write is reported and
	// does not undo a settlement the guard has already accepted.
	if err := db.RecordAudit(ctx, AuditRecord{SessionID: u.SessionID, IntentID: u.IntentID,
		Kind: "EXT_ENTRY_SETTLED_ABSENT", Detail: "startup settlement of a committed intent with no " +
			"wire attempt, proven absent by the venue history lookup and a complete flat " +
			"reconciliation; evidence " + ev.fingerprint(), AtUTC: ev.AtUTC}); err != nil {
		r.eng.auditFailure("startup-settlement-audit")
		return true, fmt.Errorf("%w: settlement audit: %v", ErrRecorderUnavailable, err)
	}
	return true, nil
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
		if t.Symbol != v.symbol || t.OrderID <= 0 || t.ID <= 0 {
			return ErrInvalidMarketData
		}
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

// verifiedRecoveryOwner requires an independently matched entry, not merely
// an aggregate position on the configured symbol.
func (e *Engine) verifiedRecoveryOwner(ctx context.Context) bool {
	in, x := e.persistedIntent, e.exposure
	if e.readIncomplete || in.Symbol != market.ActiveSymbol() || in.SessionID == "" || in.SessionID != e.accounting.SessionID || in.IntentID == "" || in.IntentID != x.IntentID || in.ClientOrderID == "" || in.ClientOrderID != x.ClientID || in.Side != x.Side {
		return false
	}
	lookup, ok := e.venue.(VenueOrderLookup)
	if !ok {
		return false
	}
	o, found, err := lookup.OrderByClientID(ctx, in.ClientOrderID)
	return err == nil && found && o.OrderID > 0 && o.ClientOrderID == in.ClientOrderID && o.Side == in.Side && !o.ReduceOnly && !o.ClosePosition && o.OrigBaseQty == in.BaseQty && e.verifiedRemainder(ctx, lookup, o, x)
}
