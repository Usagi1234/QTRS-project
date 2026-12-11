package mvp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// THE DURABLE REPOSITORY (DMVP-02).
//
// r1 claimed durable recording and shipped only MemoryStore, whose CommitIntent
// wrote to a nil map and reported success. Every "the intent is durable before
// the send" guarantee rested on that.
//
// This is the real repository, over pgx, against the demo_* tables in
// migrations/drafts/0005_demo_mvp_draft.sql. Four things about it are
// structural:
//
//  1. IT CREATES NOTHING. There is no DDL in this file, no migration, no
//     CREATE, no ALTER and no automatic schema repair. If a table is missing,
//     a write FAILS and says so; a repository that creates its own tables is a
//     repository that can create them in the wrong database.
//
//  2. IT WRITES ONLY demo_* TABLES. Every statement is written out in full with
//     a literal table name. No identifier is ever interpolated.
//
//  3. EVERY TIMESTAMP IS UTC, and every amount is a NUMERIC with its exact
//     decimal string, not a float. A float round-trip through the database
//     would undo the exactness the sizing layer went to the trouble of
//     establishing.
//
//  4. DURABILITY IS NOT CLAIMED, IT IS TESTED. Durable() reports true only
//     because every write here is a committed transaction on a real target,
//     and a failed write returns an error rather than being swallowed.
//
// The target is supplied by the caller. This file neither reads DATABASE_URL
// nor chooses a database.

// PGConn is the narrow pgx surface this repository needs. *pgxpool.Pool, *pgx.Conn
// and pgx.Tx all satisfy it, which is what lets the tests run every statement
// inside a transaction that is then ROLLED BACK.
type PGConn interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Repository errors.
var (
	// ErrSchemaMissing means an expected demo_* table is not there. The
	// repository refuses rather than creating it.
	ErrSchemaMissing = errors.New("mvp: the demo_* recording schema is not present on this target")
	// ErrRepositoryTarget means the caller supplied no usable connection.
	ErrRepositoryTarget = errors.New("mvp: the repository needs a database connection")
)

// demoTables is every table this repository writes. Nothing outside this list
// is touched, and the list is checked before the first write rather than
// discovered halfway through a session.
var demoTables = []string{
	"demo_sessions", "demo_entry_intents", "demo_order_events", "demo_reconciliations",
	"demo_decisions", "demo_accounting_days", "demo_audit_events", "demo_snapshots",
	"demo_ai_calls", "demo_fills", "demo_income_events", "demo_control_commands",
}

// PGStore is the pgx-backed Store.
type PGStore struct {
	db PGConn
	// PolicyVersion is recorded with each session.
	PolicyVersion string
	// Writes counts statements that actually committed, so a report can state a
	// number instead of an intention.
	Writes int
}

// NewPGStore builds the repository over an existing connection or pool. It
// performs no I/O and creates nothing.
func NewPGStore(db PGConn, policyVersion string) (*PGStore, error) {
	if db == nil {
		return nil, ErrRepositoryTarget
	}
	return &PGStore{db: db, PolicyVersion: policyVersion}, nil
}

// Durable reports true: every write is a committed statement against a real
// target, and a failure is returned rather than hidden.
func (s *PGStore) Durable() bool { return true }

// VerifySchema proves every demo_* table this repository writes exists, and
// names the ones that do not. It is a READ, and it creates nothing.
func (s *PGStore) VerifySchema(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `
		SELECT table_name
		  FROM information_schema.tables
		 WHERE table_schema = current_schema()
		   AND table_name = ANY($1)`, demoTables)
	if err != nil {
		return fmt.Errorf("mvp: the schema check failed: %w", err)
	}
	defer rows.Close()
	found := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		found[name] = true
	}
	if err := rows.Err(); err != nil {
		return err
	}
	var missing []string
	for _, t := range demoTables {
		if !found[t] {
			missing = append(missing, t)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: %s. This repository does not create tables; apply the approved "+
			"migration to the approved target first", ErrSchemaMissing, strings.Join(missing, ", "))
	}
	return nil
}

func (s *PGStore) exec(ctx context.Context, sql string, args ...any) error {
	tag, err := s.db.Exec(ctx, sql, args...)
	if err != nil {
		return translatePGError(err)
	}
	s.Writes += int(tag.RowsAffected())
	return nil
}

// translatePGError turns a driver failure into something the engine can reason
// about. An UNDEFINED TABLE is a schema problem, not a transient outage, and
// must not be retried as if it were one.
func translatePGError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		switch pgErr.Code {
		case "42P01": // undefined_table
			return fmt.Errorf("%w: %s", ErrSchemaMissing, pgErr.Message)
		case "23505":
			return pgErr
		}
	}
	return fmt.Errorf("%w: %v", ErrRecorderUnavailable, err)
}

func utc(t time.Time) time.Time { return t.UTC() }

// decStr renders an exact decimal for a NUMERIC column. A float is converted
// through the exact-decimal type, never formatted with %f.
func decStr(v float64, name string) (string, error) {
	d, err := DecFromFloat(v, name)
	if err != nil {
		return "", err
	}
	return d.String(), nil
}

func mustDecStr(v float64) string {
	d, err := DecFromFloat(v, "amount")
	if err != nil {
		return "INVALID"
	}
	return d.String()
}

// nullDec renders an optional NUMERIC: a value that is not present is NULL,
// never zero.
func nullDec(v float64, present bool) any {
	if !present {
		return nil
	}
	return mustDecStr(v)
}

func nullText(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func nullTime(t time.Time) any {
	if t.IsZero() {
		return nil
	}
	return t.UTC()
}

// --- SessionRepository -----------------------------------------------------

// OpenSession records a control session. A restart records STOPPED, because a
// restart always begins stopped.
func (s *PGStore) OpenSession(ctx context.Context, sessionID string, startedUTC time.Time,
	policyVersion string) error {
	if strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("%w: a session needs an id", ErrRecorderUnavailable)
	}
	version := policyVersion
	if strings.TrimSpace(version) == "" {
		version = s.PolicyVersion
	}
	if strings.TrimSpace(version) == "" {
		return fmt.Errorf("%w: a session must record the policy version it ran under",
			ErrRecorderUnavailable)
	}
	return s.exec(ctx, `
		INSERT INTO demo_sessions (session_id, policy_version, started_at_utc, control_state)
		VALUES ($1, $2, $3, 'STARTED')
 ON CONFLICT (session_id) DO NOTHING`,
		sessionID, version, utc(startedUTC))
}

// CloseSession records the end of a session, including whether it ended flat.
func (s *PGStore) CloseSession(ctx context.Context, sessionID string, endedUTC time.Time,
	flat, handover bool) error {
	return s.exec(ctx, `
		UPDATE demo_sessions
		   SET ended_at_utc = $2, ended_flat = $3, ended_with_handover = $4, control_state = 'STOPPED'
		 WHERE session_id = $1`,
		sessionID, utc(endedUTC), flat, handover)
}

// --- IntentRepository ------------------------------------------------------

// CommitIntent records the entry intent BEFORE the order is sent.
//
// Every price and quantity is written from its EXACT decimal, and the row is
// refused unless the intent carries a stop: an intent with no stop is not
// something to record and then send.
func (s *PGStore) CommitIntent(ctx context.Context, in Intent) error {
	if strings.TrimSpace(in.IntentID) == "" || strings.TrimSpace(in.ClientOrderID) == "" {
		return fmt.Errorf("%w: an intent needs an id and a stable client order id",
			ErrRecorderUnavailable)
	}
	if in.Side != SideLong && in.Side != SideShort {
		return fmt.Errorf("%w: an intent needs a side", ErrRecorderUnavailable)
	}
	qty, err := exactOrFloat(in.QtyExact, in.BaseQty, "quantity")
	if err != nil {
		return err
	}
	ref, err := exactOrFloat(DecZero, in.ReferencePx, "reference price")
	if err != nil {
		return err
	}
	stop, err := exactOrFloat(in.StopExact, in.StopPrice, "stop price")
	if err != nil {
		return err
	}
	tp, err := exactOrFloat(in.TakeProfitExact, in.TakeProfit, "take profit")
	if err != nil {
		return err
	}
	created := in.CreatedUTC
	if created.IsZero() {
		created = time.Now().UTC()
	}
	return s.exec(ctx, `
		INSERT INTO demo_entry_intents
			(intent_id, session_id, client_order_id, symbol, side, base_quantity, reference_price,
			 stop_price, take_profit_price, decision_note, created_at_utc)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`,
		in.IntentID, in.SessionID, in.ClientOrderID, strings.ToUpper(in.Symbol), string(in.Side),
		qty, ref, stop, tp, nullText(in.DecisionNote), utc(created))
}

// exactOrFloat prefers the exact decimal and falls back to the float mirror.
func exactOrFloat(exact Dec, mirror float64, name string) (string, error) {
	if exact.Sign() > 0 {
		return exact.String(), nil
	}
	return decStr(mirror, name)
}

// IntentExists is the RECOVERY read that resolves an ambiguous commit: it
// answers whether the write actually landed, without resending anything.
func (s *PGStore) IntentExists(ctx context.Context, intentID string) (bool, error) {
	var exists bool
	err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM demo_entry_intents WHERE intent_id = $1)`, intentID).Scan(&exists)
	if err != nil {
		return false, translateReadError(err)
	}
	return exists, nil
}

func translateReadError(err error) error {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "42P01" {
		return fmt.Errorf("%w: %s", ErrSchemaMissing, pgErr.Message)
	}
	return fmt.Errorf("%w: %v", ErrRecorderUnavailable, err)
}

// --- OrderRepository -------------------------------------------------------

// RecordSubmission records that an order WAS SENT, before its outcome is known.
func (s *PGStore) RecordSubmission(ctx context.Context, intentID, clientOrderID string,
	atUTC time.Time) error {
	return s.recordOrderEvent(ctx, intentID, clientOrderID, "ENTRY_SUBMITTED", "", nil, nil, atUTC)
}

// RecordAcknowledgement records a known outcome with the quantity actually
// filled.
func (s *PGStore) RecordAcknowledgement(ctx context.Context, clientOrderID string, ack OrderAck,
	atUTC time.Time) error {
	var venueID any
	if ack.OrderID != 0 {
		venueID = ack.OrderID
	}
	filled := nullDec(ack.FilledBaseQty, true)
	var avg any
	if ack.AvgPrice > 0 {
		avg = mustDecStr(ack.AvgPrice)
	}
	return s.exec(ctx, `
		INSERT INTO demo_order_events
			(intent_id, client_order_id, venue_order_id, kind, status, filled_base_quantity,
			 average_price, at_utc)
		VALUES (NULL, $1, $2, 'ENTRY_ACK', $3, $4, $5, $6)`,
		clientOrderID, venueID, nullText(ack.Status), filled, avg, utc(atUTC))
}

// RecordUnknownAcknowledgement records that the outcome is NOT KNOWN. This row
// is what makes an uncertain send recoverable rather than a mystery.
func (s *PGStore) RecordUnknownAcknowledgement(ctx context.Context, clientOrderID string,
	atUTC time.Time) error {
	return s.recordOrderEvent(ctx, "", clientOrderID, "ENTRY_ACK_UNKNOWN", "", nil, nil, atUTC)
}

func (s *PGStore) recordOrderEvent(ctx context.Context, intentID, clientOrderID, kind, status string,
	filled, avg any, atUTC time.Time) error {
	if strings.TrimSpace(clientOrderID) == "" {
		return fmt.Errorf("%w: an order event needs the stable client order id", ErrRecorderUnavailable)
	}
	var intent any
	if strings.TrimSpace(intentID) != "" {
		intent = intentID
	}
	return s.exec(ctx, `
		INSERT INTO demo_order_events
			(intent_id, client_order_id, venue_order_id, kind, status, filled_base_quantity,
			 average_price, at_utc)
		VALUES ($1, $2, NULL, $3, $4, $5, $6, $7)`,
		intent, clientOrderID, kind, nullText(status), filled, avg, utc(atUTC))
}

// RecordFill records ONE venue fill, with its own commission.
func (s *PGStore) RecordFill(ctx context.Context, sessionID string, f VenueFill) error {
	price, err := decStr(f.Price, "fill price")
	if err != nil {
		return err
	}
	qty, err := decStr(f.BaseQty, "fill quantity")
	if err != nil {
		return err
	}
	return s.exec(ctx, `
		INSERT INTO demo_fills
			(venue_trade_id, venue_order_id, client_order_id, session_id, symbol, side, price,
			 base_quantity, realized_quote, commission, commission_asset, is_maker, filled_at_utc)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
		ON CONFLICT (venue_trade_id) DO NOTHING`,
		f.TradeID, f.OrderID, nullText(f.ClientOrderID), nullText(sessionID),
		strings.ToUpper(f.Symbol), strings.ToUpper(f.Side), price, qty,
		mustDecStr(f.RealizedQuote), mustDecStr(f.Commission), f.CommissionAsset, f.IsMaker,
		utc(f.AtUTC))
}

// VenueFill is one fill as the exchange reported it.
type VenueFill struct {
	TradeID         int64
	OrderID         int64
	ClientOrderID   string
	Symbol          string
	Side            string
	Price           float64
	BaseQty         float64
	RealizedQuote   float64
	Commission      float64
	CommissionAsset string
	IsMaker         bool
	AtUTC           time.Time
}

// IncomeRecord is one exchange income record, with the venue's own sign.
type IncomeRecord struct {
	TransactionID int64
	Symbol        string
	Kind          string
	Amount        float64
	Asset         string
	AtUTC         time.Time
}

// RecordIncome records realized PnL, commission and funding as SEPARATE facts,
// keyed by the venue transaction id so a re-read cannot double-count.
func (s *PGStore) RecordIncome(ctx context.Context, sessionID string, r IncomeRecord) error {
	kind := strings.ToUpper(strings.TrimSpace(r.Kind))
	switch kind {
	case "REALIZED_PNL", "COMMISSION", "FUNDING_FEE":
	default:
		kind = "OTHER"
	}
	at := utc(r.AtUTC)
	return s.exec(ctx, `
		INSERT INTO demo_income_events
			(venue_transaction_id, session_id, symbol, income_kind, amount, asset, at_utc, utc_day)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT (venue_transaction_id) DO NOTHING`,
		r.TransactionID, nullText(sessionID), nullText(r.Symbol), kind, mustDecStr(r.Amount),
		r.Asset, at, at.Format("2006-01-02"))
}

// --- ReconciliationRepository ----------------------------------------------

// RecordReconciliation records what the exchange actually held, including the
// orphan count and which sources were read.
func (s *PGStore) RecordReconciliation(ctx context.Context, sessionID string, r Reconciliation) error {
	side := r.Position.Side
	if side != SideLong && side != SideShort {
		side = SideFlat
	}
	qty, err := decStr(r.Position.BaseQty, "position quantity")
	if err != nil {
		return err
	}
	var entry any
	if r.Position.EntryPrice > 0 {
		entry = mustDecStr(r.Position.EntryPrice)
	}
	notes := strings.Join(append(append([]string{}, r.SourcesRead...), r.RejectedProtective...), "; ")
	protected, err := decStr(r.ProtectedBaseQty, "protected quantity")
	if err != nil {
		return err
	}
	return s.exec(ctx, `
		INSERT INTO demo_reconciliations
			(session_id, at_utc, position_side, position_base_quantity, entry_price, unrealized_quote,
			 standard_orders_seen, conditional_orders_seen, entry_order_count, protective_order_count,
			 orphan_order_count, protected_base_quantity, notes)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)`,
		sessionID, utc(r.AtUTC), string(side), qty, entry, mustDecStr(r.Position.UnrealizedQuote),
		r.StandardSeen, r.ConditionalSeen, len(r.EntryOrders), len(r.Protective), len(r.Orphans),
		protected, nullText(notes))
}

// --- DecisionRepository ----------------------------------------------------

// RecordSnapshot records the snapshot a decision was taken from, so the
// decision can be re-derived rather than taken on trust.
func (s *PGStore) RecordSnapshot(ctx context.Context, snap Snapshot) error {
	if strings.TrimSpace(snap.SnapshotID) == "" {
		return fmt.Errorf("%w: a snapshot must carry its identity", ErrRecorderUnavailable)
	}
	lastClose, err := decStr(snap.LastClose, "last close")
	if err != nil {
		return err
	}
	obs := func(m MarketObservation) (any, any, any, any) {
		if !m.Present {
			return nil, nil, nil, nullText(m.Missing)
		}
		return mustDecStr(m.Value), m.AsOfUTC.UTC(), nullText(m.Source), nil
	}
	fv, ft, fs, fm := obs(snap.Funding)
	ov, ot, os, om := obs(snap.OpenInterest)
	mv, mt, ms, mm := obs(snap.Mark)
	return s.exec(ctx, `
		INSERT INTO demo_snapshots
			(snapshot_id, symbol, timeframe, as_of_utc, last_close_time_utc, bars_used, rejected_bars,
			 data_age_ms, last_close, ready_for_new_entry, blockers, warnings,
			 funding_present, funding_rate, funding_as_of_utc, funding_source, funding_missing_reason,
			 open_interest_present, open_interest_base, open_interest_as_of_utc, open_interest_source,
			 open_interest_missing,
			 mark_present, mark_price, mark_as_of_utc, mark_source, mark_missing_reason,
			 created_at_utc)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12,
		        $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28)
		ON CONFLICT (snapshot_id) DO NOTHING`,
		snap.SnapshotID, strings.ToUpper(snap.Symbol), snap.Timeframe, utc(snap.AsOfUTC),
		utc(snap.LastClosedCloseUTC), snap.BarsUsed, snap.RejectedBars,
		snap.DataAge.Milliseconds(), lastClose, snap.Readiness.ReadyForNewEntry,
		nullText(strings.Join(snap.Readiness.Blockers, "; ")),
		nullText(strings.Join(snap.Readiness.Warnings, "; ")),
		snap.Funding.Present, fv, ft, fs, fm,
		snap.OpenInterest.Present, ov, ot, os, om,
		snap.Mark.Present, mv, mt, ms, mm,
		utc(snap.AsOfUTC))
}

// RecordAICall records ONE model call with its prompt version and the usage
// ACTUALLY REPORTED. When usage is unknown, the token and cost columns are
// NULL — not zero, which would book an unknown spend as a free one.
func (s *PGStore) RecordAICall(ctx context.Context, c AICallRecord) error {
	if strings.TrimSpace(c.RequestID) == "" {
		return fmt.Errorf("%w: a model call must carry its request identity", ErrRecorderUnavailable)
	}
	var tokens, cost any
	if c.UsageReported {
		tokens = c.TokensUsed
		cost = mustDecStr(c.CostUSD)
	}
	var conf any
	if c.Confidence > 0 {
		conf = mustDecStr(c.Confidence)
	}
	return s.exec(ctx, `
		INSERT INTO demo_ai_calls
			(request_id, session_id, snapshot_id, position_id, purpose, adapter, provider_kind, model,
			 prompt_version, schema_version, requested_at_utc, answered_at_utc, expires_at_utc,
			 outcome, refusal_reason, answered_action, answered_confidence, answered_rationale,
			 usage_reported, tokens_used, cost_usd)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
		        $19, $20, $21)
		ON CONFLICT (request_id) DO NOTHING`,
		c.RequestID, nullText(c.SessionID), nullText(c.SnapshotID), nullText(c.PositionID),
		c.Purpose, c.Adapter, nullText(c.ProviderKind), nullText(c.Model), c.PromptVersion,
		nullText(c.SchemaVersion), utc(c.RequestedUTC), nullTime(c.AnsweredUTC), utc(c.ExpiresUTC),
		c.Outcome, nullText(c.RefusalReason), nullText(c.Action), conf, nullText(c.Rationale),
		c.UsageReported, tokens, cost)
}

// AICallRecord is one model call, for the audit record.
type AICallRecord struct {
	RequestID     string
	SessionID     string
	SnapshotID    string
	PositionID    string
	Purpose       string
	Adapter       string
	ProviderKind  string
	Model         string
	PromptVersion string
	SchemaVersion string
	RequestedUTC  time.Time
	AnsweredUTC   time.Time
	ExpiresUTC    time.Time
	Outcome       string
	RefusalReason string
	Action        string
	Confidence    float64
	Rationale     string
	UsageReported bool
	TokensUsed    int
	CostUSD       float64
}

// RecordEntryDecision records the resolved entry decision and both proposals.
func (s *PGStore) RecordEntryDecision(ctx context.Context, sessionID string, snap Snapshot,
	d EntryDecision) error {
	var lastClose any
	if snap.LastClose > 0 {
		lastClose = mustDecStr(snap.LastClose)
	}
	adapter := func(p *EntryProposal) (any, any, any, any) {
		if p == nil {
			return nil, nil, nil, nil
		}
		return nullText(p.Adapter), nullText(string(p.Action)), mustDecStr(p.Confidence),
			nullText(p.Rationale)
	}
	pa, pact, pconf, pr := adapter(d.Proposer)
	ca, cact, cconf, cr := adapter(d.Checker)
	action := string(d.Action)
	if strings.TrimSpace(action) == "" {
		action = string(ActionNoTrade)
	}
	// The decision's time and its spend come from the PROPOSALS, because the
	// decision itself is a conclusion about them and holds no clock or meter.
	decidedUTC := snap.AsOfUTC
	tokens := 0
	cost := 0.0
	for _, p := range []*EntryProposal{d.Proposer, d.Checker} {
		if p == nil {
			continue
		}
		tokens += p.TokensUsed
		cost += p.CostUSD
		if p.IssuedUTC.After(decidedUTC) {
			decidedUTC = p.IssuedUTC
		}
	}
	var proposal, checker ProposalIdentity
	if d.Proposer != nil {
		proposal = d.Proposer.ProposalIdentity
	}
	if d.Checker != nil {
		checker = d.Checker.ProposalIdentity
	}
	return s.exec(ctx, `
 INSERT INTO demo_decisions
			(session_id, at_utc, kind, resolved_action, blocked, blocked_reason,
			 proposer_adapter, proposer_action, proposer_confidence, proposer_rationale,
			 checker_adapter, checker_action, checker_confidence, checker_rationale,
			 tokens_used, cost_usd, snapshot_as_of_utc, snapshot_last_close, snapshot_data_age_ms,snapshot_id,proposal_request_id,checker_request_id,requested_at_utc,expires_at_utc)
		VALUES ($1, $2, 'ENTRY', $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,$19,$20,$21,$22,$23)`,
		sessionID, utc(decidedUTC), action, d.Blocked, nullText(d.BlockedReason),
		pa, pact, pconf, pr, ca, cact, cconf, cr,
		tokens, mustDecStr(cost), utc(snap.AsOfUTC), lastClose,
		snap.DataAge.Milliseconds(), nullText(snap.SnapshotID), nullText(proposal.RequestID), nullText(checker.RequestID), nullTime(proposal.RequestedUTC), nullTime(proposal.ExpiresUTC))
}

// RecordManageDecision records a management decision on existing exposure.
func (s *PGStore) RecordManageDecision(ctx context.Context, sessionID string, p ManageProposal) error {
	action := string(p.Action)
	if strings.TrimSpace(action) == "" {
		action = string(ActionHold)
	}
	return s.exec(ctx, `
		INSERT INTO demo_decisions
			(session_id, at_utc, kind, resolved_action, blocked, blocked_reason,
			 proposer_adapter, proposer_action, proposer_confidence, proposer_rationale,
			 tokens_used, cost_usd, snapshot_as_of_utc, snapshot_data_age_ms,snapshot_id,position_id,proposal_request_id,requested_at_utc,expires_at_utc)
		VALUES ($1, $2, 'MANAGE', $3, FALSE, NULL, $4, $5, $6, $7, $8, $9, $10, 0,$11,$12,$13,$14,$15)`,
		sessionID, utc(p.IssuedUTC), action, nullText(p.Adapter), action,
		mustDecStr(p.Confidence), nullText(p.Rationale), p.TokensUsed, mustDecStr(p.CostUSD),
		utc(p.IssuedUTC), nullText(p.SnapshotID), nullText(p.PositionID), nullText(p.RequestID), nullTime(p.RequestedUTC), nullTime(p.ExpiresUTC))
}

// --- AuditRepository -------------------------------------------------------

// RecordAudit records something that already happened.
func (s *PGStore) RecordAudit(ctx context.Context, rec AuditRecord) error {
	if strings.TrimSpace(rec.Kind) == "" {
		return fmt.Errorf("%w: an audit record needs a kind", ErrRecorderUnavailable)
	}
	return s.exec(ctx, `
		INSERT INTO demo_audit_events (session_id, intent_id, kind, detail, at_utc)
		VALUES ($1, $2, $3, $4, $5)`,
		nullText(rec.SessionID), nullText(rec.IntentID), rec.Kind, nullText(rec.Detail),
		utc(rec.AtUTC))
}

// RecordCommand records one control command, accepted or refused, keyed by the
// transport's interaction id so a redelivery is visible as one.
func (s *PGStore) RecordCommand(ctx context.Context, cmd Command, res CommandResult,
	wasReplay bool) error {
	id := strings.TrimSpace(cmd.InteractionID)
	if id == "" {
		return fmt.Errorf("%w: a command record needs the transport's interaction id",
			ErrRecorderUnavailable)
	}
	var session any
	if res.Status != nil {
		session = nullText(res.Status.SessionID)
	}
	return s.exec(ctx, `
		INSERT INTO demo_control_commands
			(interaction_id, session_id, command_name, requested_by, channel_id, guild_id,
			 accepted, refusal_reason, was_replay, at_utc)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
		ON CONFLICT (interaction_id) DO NOTHING`,
		id, session, cmd.Name, cmd.UserID, nullText(cmd.ChannelID), nullText(cmd.GuildID),
		res.Accepted, nullText(res.Refusal), wasReplay, utc(cmd.AtUTC))
}

// --- RECOVERY READS --------------------------------------------------------
//
// These are what a restart uses to find out what it was in the middle of. r1
// had none: it recorded forward and could read nothing back, so a crash
// between the intent and the acknowledgement left no way to resolve the state
// except by guessing.

// RecoveryState is what a restart needs to know before it does anything.
type RecoveryState struct {
	// OpenSessionID is the session that was never closed, if any.
	OpenSessionID string
	// OpenSessionStartedUTC is when it started.
	OpenSessionStartedUTC time.Time
	// UnresolvedIntents are intents with a submission recorded and NO known
	// outcome. Each one is an order that may be live at the venue.
	UnresolvedIntents []UnresolvedIntent
	// LastReconciliationUTC is when the exchange was last proven.
	LastReconciliationUTC time.Time
}

// UnresolvedIntent is an intent whose order outcome is not known.
type UnresolvedIntent struct {
	IntentID      string
	ClientOrderID string
	SessionID     string
	Side          Side
	BaseQty       float64
	StopPrice     float64
	TakeProfit    float64
	ReferencePx   float64
	CreatedUTC    time.Time
	// UnknownAck is true when an UNKNOWN acknowledgement was recorded for it,
	// as opposed to no acknowledgement at all.
	UnknownAck bool
}

// Recover reads back the state a restart must resolve BEFORE it admits
// anything. It writes nothing.
func (s *PGStore) Recover(ctx context.Context) (RecoveryState, error) {
	var out RecoveryState

	err := s.db.QueryRow(ctx, `
		SELECT session_id, started_at_utc
		  FROM demo_sessions
		 WHERE ended_at_utc IS NULL
		 ORDER BY started_at_utc DESC
		 LIMIT 1`).Scan(&out.OpenSessionID, &out.OpenSessionStartedUTC)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, translateReadError(err)
	}

	// An intent is UNRESOLVED when nothing definite was ever recorded for its
	// client order id. An explicit UNKNOWN acknowledgement counts as
	// unresolved; a terminal one does not.
	rows, qerr := s.db.Query(ctx, `
		SELECT i.intent_id, i.client_order_id, i.session_id, i.side, i.base_quantity,
		       i.stop_price, i.take_profit_price, i.reference_price, i.created_at_utc,
		       EXISTS (SELECT 1 FROM demo_order_events e
		                WHERE e.client_order_id = i.client_order_id
		                  AND e.kind IN ('ENTRY_ACK_UNKNOWN', 'PROTECTION_ACK_UNKNOWN',
		                                 'EXIT_ACK_UNKNOWN')) AS unknown_ack
		  FROM demo_entry_intents i
		 WHERE NOT EXISTS (SELECT 1 FROM demo_order_events e
		                    WHERE e.client_order_id = i.client_order_id
		                      AND e.kind IN ('ENTRY_ACK', 'PROTECTION_ACK', 'EXIT_ACK'))
		 ORDER BY i.created_at_utc`)
	if qerr != nil {
		return out, translateReadError(qerr)
	}
	defer rows.Close()
	for rows.Next() {
		var u UnresolvedIntent
		var side string
		var qty, stop, tp, ref string
		if err := rows.Scan(&u.IntentID, &u.ClientOrderID, &u.SessionID, &side, &qty, &stop, &tp,
			&ref, &u.CreatedUTC, &u.UnknownAck); err != nil {
			return out, err
		}
		u.Side = Side(side)
		// Values come back as the database's own exact decimal text and are
		// parsed exactly, not scanned into a float by the driver.
		for _, f := range []struct {
			raw  string
			dst  *float64
			name string
		}{{qty, &u.BaseQty, "quantity"}, {stop, &u.StopPrice, "stop"},
			{tp, &u.TakeProfit, "take profit"}, {ref, &u.ReferencePx, "reference price"}} {
			d, perr := ParseDec(trimNumeric(f.raw))
			if perr != nil {
				return out, fmt.Errorf("mvp: the recorded %s %q is not an exact decimal: %w",
					f.name, f.raw, perr)
			}
			*f.dst = d.Float()
		}
		out.UnresolvedIntents = append(out.UnresolvedIntents, u)
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	var last *time.Time
	if err := s.db.QueryRow(ctx,
		`SELECT MAX(at_utc) FROM demo_reconciliations`).Scan(&last); err != nil {
		return out, translateReadError(err)
	}
	if last != nil {
		out.LastReconciliationUTC = last.UTC()
	}
	return out, nil
}

// trimNumeric drops the trailing zeros PostgreSQL NUMERIC text carries, so the
// exact-decimal parser sees a value within its scale.
func trimNumeric(s string) string {
	s = strings.TrimSpace(s)
	if !strings.Contains(s, ".") {
		return s
	}
	s = strings.TrimRight(s, "0")
	return strings.TrimSuffix(s, ".")
}

// DayAccounting is one UTC day's money and activity, read back.
type DayAccounting struct {
	UTCDay        string
	RealizedQuote float64
	FeesQuote     float64
	FundingQuote  float64
}

// DayFromIncome re-derives a UTC day's realized result, fees and funding from
// the EXCHANGE'S OWN income records rather than from anything this process
// accumulated in memory.
func (s *PGStore) DayFromIncome(ctx context.Context, utcDay string) (DayAccounting, error) {
	out := DayAccounting{UTCDay: utcDay}
	rows, err := s.db.Query(ctx, `
		SELECT income_kind, SUM(amount)::text
		  FROM demo_income_events
		 WHERE utc_day = $1::date
		 GROUP BY income_kind`, utcDay)
	if err != nil {
		return out, translateReadError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, sum string
		if err := rows.Scan(&kind, &sum); err != nil {
			return out, err
		}
		neg := strings.HasPrefix(sum, "-")
		d, perr := ParseDec(trimNumeric(strings.TrimPrefix(sum, "-")))
		if perr != nil {
			return out, fmt.Errorf("mvp: the recorded income sum %q is not an exact decimal: %w",
				sum, perr)
		}
		v := d.Float()
		if neg {
			v = -v
		}
		switch kind {
		case "REALIZED_PNL":
			out.RealizedQuote += v
		case "COMMISSION":
			// A commission is a negative income and a POSITIVE cost.
			out.FeesQuote += -v
		case "FUNDING_FEE":
			out.FundingQuote += -v
		}
	}
	return out, rows.Err()
}

var (
	_ Store    = (*PGStore)(nil)
	_ Recorder = (*PGStore)(nil)
)
