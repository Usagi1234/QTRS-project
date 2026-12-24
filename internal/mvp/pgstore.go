package mvp

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"qtrs/internal/market"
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
	"demo_ai_calls", "demo_fills", "demo_income_events", "demo_control_commands", "demo_position_episodes",
}

// demoSnapshotIndicatorColumns are the 6 columns the indicator persistence
// fix added to demo_snapshots (DMVP-Section-11, SDM-03). They are the ONE
// part of the schema this repository can write to without the table itself
// being missing: `CREATE TABLE IF NOT EXISTS` in the draft migration never
// adds a column to a table that was already installed from an OLDER copy of
// the same draft, so table presence alone proves nothing about them. Listed
// here, by name, so VerifySchema can tell "table missing" (apply the
// migration) apart from "table present but stale" (apply an additive
// ALTER, never assumed and never run by this repository) instead of letting
// the gap surface later as an opaque INSERT failure mid-session.
var demoSnapshotIndicatorColumns = []string{
	"sma_fast", "sma_slow", "atr", "rsi", "last_bar_range_bps", "trend_sign",
}

// PGStore is the pgx-backed Store.
type PGStore struct {
	db PGConn
	// fixture marks a store whose writes cannot be durable on their own: the
	// connection is a caller-owned transaction (pgx.Tx) or a connection type
	// that cannot open its own transaction. r2 reported such a store DURABLE,
	// and the engine sent an order while its intent existed only inside an
	// uncommitted outer transaction (R2-B).
	fixture bool
	// AllowFixtureSends is the explicit, test-only permission for a fixture
	// store to back an engine that sends to a SIMULATED venue. It is set only
	// by NewRollbackFixtureStore and never by production composition.
	AllowFixtureSends bool
	// lastWriteErr is the sanitized class of the latest failed write (a string).
	lastWriteErr atomic.Value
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
	s := &PGStore{db: db, PolicyVersion: policyVersion}
	if _, tx := db.(pgx.Tx); tx {
		s.fixture = true
	} else if _, ok := db.(txBeginner); !ok {
		s.fixture = true
	}
	return s, nil
}

// NewRollbackFixtureStore builds a store over a caller-owned transaction that
// the caller will ROLL BACK. It is non-durable by construction and says so; it
// only additionally permits an engine over a simulated venue to proceed, so a
// rolled-back fixture can exercise the recording path end to end.
func NewRollbackFixtureStore(tx pgx.Tx, policyVersion string) (*PGStore, error) {
	if tx == nil {
		return nil, ErrRepositoryTarget
	}
	s := &PGStore{db: tx, PolicyVersion: policyVersion, fixture: true, AllowFixtureSends: true}
	return s, nil
}

// txBeginner is what lets the store open and COMMIT its own transaction.
// *pgxpool.Pool and *pgx.Conn satisfy it.
type txBeginner interface {
	Begin(ctx context.Context) (pgx.Tx, error)
}

// Durable reports whether a write that returned nil is COMMITTED. It is false
// for a store inside a caller-owned transaction, whatever that transaction
// later does.
func (s *PGStore) Durable() bool { return !s.fixture }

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
	return s.verifySnapshotIndicatorColumns(ctx)
}

// verifySnapshotIndicatorColumns is the column-level half of the schema
// check (SDM-03). demo_snapshots existing is not enough: a target that
// installed an EARLIER copy of the draft migration, before the indicator
// columns were added, has the table but not these columns, and
// RecordSnapshot's INSERT would otherwise be the first thing to discover
// that, mid-session, as an opaque "column does not exist". This read is
// metadata-only (information_schema), exactly like the table check above,
// and never ALTERs or assumes anything about a target it has not read.
func (s *PGStore) verifySnapshotIndicatorColumns(ctx context.Context) error {
	rows, err := s.db.Query(ctx, `
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = current_schema()
		   AND table_name = 'demo_snapshots'
		   AND column_name = ANY($1)`, demoSnapshotIndicatorColumns)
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
	for _, c := range demoSnapshotIndicatorColumns {
		if !found[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("%w: demo_snapshots is missing column(s) %s. The table exists but was installed "+
			"from an OLDER copy of the draft migration, before these columns were added; this repository "+
			"never ALTERs a table itself, so an additive migration (ADD COLUMN IF NOT EXISTS, never a "+
			"rewrite of the original draft) must be applied to THIS target before recording resumes",
			ErrSchemaMissing, strings.Join(missing, ", "))
	}
	return nil
}

func (s *PGStore) exec(ctx context.Context, sql string, args ...any) error {
	tag, err := s.db.Exec(ctx, sql, args...)
	if err != nil {
		s.noteWriteFailure(err)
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
	// The session records the ASSET it is bound to. Recovery compares that
	// recorded identity against the active asset and refuses to resume a
	// session recorded against another one, rather than inferring the identity
	// from whatever is configured at restart.
	return s.exec(ctx, `
		INSERT INTO demo_sessions (session_id, policy_version, started_at_utc, control_state,
		                           symbol, contract_type)
		VALUES ($1, $2, $3, 'STARTED', $4, $5)
 ON CONFLICT (session_id) DO NOTHING`,
		sessionID, version, utc(startedUTC), market.ActiveSymbol(), string(market.ActiveContractType()))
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
	args := []any{in.IntentID, in.SessionID, in.ClientOrderID, strings.ToUpper(in.Symbol), string(in.Side),
		qty, ref, stop, tp, nullText(in.DecisionNote), utc(created)}
	// A single statement owns both identities, including on the rollback path.
	statement := "WITH entry AS (" + insertIntentSQL + ` RETURNING intent_id,session_id,client_order_id,symbol,created_at_utc)
 INSERT INTO demo_position_episodes(episode_id,session_id,symbol,contract_type,intent_id,client_order_id,opened_at_utc)
 SELECT 'episode-'||intent_id,session_id,symbol,$12,intent_id,client_order_id,created_at_utc FROM entry`
	args = append(args, string(market.ActiveContractType()))
	if s.fixture {
		return s.exec(ctx, statement, args...)
	}
	err = s.commitOwn(ctx, statement, args...)
	if err != nil {
		s.noteWriteFailure(err)
	}
	return err
}

// commitOwn runs ONE statement in the store's OWN transaction and returns only
// after COMMIT answered. The raw commit error is returned unwrapped, so
// ClassifyCommit sees the transport or SQLSTATE that decides the verdict.
func (s *PGStore) commitOwn(ctx context.Context, sql string, args ...any) error {
	b, ok := s.db.(txBeginner)
	if !ok {
		return fmt.Errorf("%w: the connection cannot open its own transaction", ErrRecorderUnavailable)
	}
	if c, isConn := unwrapConn(s.db).(*pgx.Conn); isConn && c.PgConn().TxStatus() != 'I' {
		// A single connection already inside someone else's transaction: a
		// "commit" here would be a savepoint, not durability.
		return &pgconn.PgError{Code: "25001", Message: "the recording connection is already inside a transaction"}
	}
	// The intent transaction has its own client deadline as a whole (R2-A).
	ctx, cancel := context.WithTimeout(ctx, DefaultSQLOperationTimeout)
	defer cancel()
	tx, err := b.Begin(ctx)
	if err != nil {
		// Nothing was written: BEGIN itself failed.
		return &pgconn.PgError{Code: "25000", Message: "the intent transaction could not begin: " + err.Error()}
	}
	tag, err := tx.Exec(ctx, sql, args...)
	if err != nil {
		_ = tx.Rollback(context.WithoutCancel(ctx))
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) {
			return pgErr
		}
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	s.Writes += int(tag.RowsAffected())
	return nil
}

const insertIntentSQL = `
		INSERT INTO demo_entry_intents
			(intent_id, session_id, client_order_id, symbol, side, base_quantity, reference_price,
			 stop_price, take_profit_price, decision_note, created_at_utc)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`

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
//
// reason is the already-sanitized, already-classified error that caused the
// UNKNOWN outcome (see ClassifyVenueError's callers), stored in the existing
// status column so it survives this process exiting: without it, the only
// place the cause ever appeared was the in-memory log, which a restart loses
// (the gap identified while investigating session demo-1797858436929858000 /
// client qtrs-short-1797859894513250000, whose ENTRY_ACK_UNKNOWN row carries
// no cause at all).
func (s *PGStore) RecordUnknownAcknowledgement(ctx context.Context, clientOrderID, reason string,
	atUTC time.Time) error {
	return s.recordOrderEvent(ctx, "", clientOrderID, "ENTRY_ACK_UNKNOWN", reason, nil, nil, atUTC)
}

// classifyOrderOutcomeRow buckets ONE order identity's latest recorded
// event, PLUS any durable fill quantity proven for it (its own ack's
// filled_base_quantity added to demo_fills, by the caller), into exactly one
// OrderOutcomeSummary category.
//
// Proven fill evidence is checked FIRST and wins over every status string:
// a later cancellation, or a terse ACK status, never erases a durable fill
// that already happened (the "accepted order then cancel" and "partial fill
// then cancel" cases). It never reclassifies a historical UNKNOWN as
// accepted: a RESOLVED_* status (R7UE-01/02) only proves a later lookup,
// never the original outcome -- UNLESS a real fill was separately proven,
// in which case the fill evidence (not the resolved-flat status) is what
// decides it.
//
// status is matched against what PRODUCTION actually writes, not only this
// package's own synthesized tags: DemoVenue.send and CancelOrder write a
// bare "REJECTED" (venue_demo.go), while OpenEntry's typed-rejection path
// (terminalRejectionStatus) writes "REJECTED_TERMINAL|<code>" or
// "REJECTED_RETRYABLE|<code>" -- both must classify as rejected.
func classifyOrderOutcomeRow(kind, status string, filledBaseQty float64) string {
	if filledBaseQty > 0 {
		return "filled"
	}
	switch {
	case strings.HasSuffix(kind, "_ACK_UNKNOWN"), strings.HasSuffix(kind, "_SUBMITTED"):
		return "unknown"
	case strings.HasSuffix(kind, "_ACK"):
		switch {
		case strings.HasPrefix(status, "RESOLVED_"):
			return "unknown"
		case status == "REJECTED", strings.HasPrefix(status, "REJECTED_"):
			return "rejected"
		case strings.HasPrefix(status, "NOT_SENT"):
			return "not_sent"
		case strings.Contains(strings.ToUpper(status), "FILLED"):
			return "filled"
		default:
			return "accepted"
		}
	default:
		return "unknown"
	}
}

// classifyCancelOutcomeRow buckets ONE cancel OPERATION's latest recorded
// event (venue_demo.go's CancelOrder) into exactly one cancel-outcome
// category, kept separate from classifyOrderOutcomeRow's own order-identity
// bucket: "NOT_FOUND" is counted as a successful cancel because it is the
// state the caller wanted (nothing left to cancel, see CancelOrder), never
// as a rejection or an order outcome.
func classifyCancelOutcomeRow(kind, status string) string {
	switch kind {
	case "CANCEL_ACK":
		switch status {
		case "CANCELED", "NOT_FOUND":
			return "succeeded"
		case "REJECTED":
			return "rejected"
		default:
			return "unknown"
		}
	default: // CANCEL_SUBMITTED or CANCEL_ACK_UNKNOWN with no later resolution
		return "unknown"
	}
}

// OrderOutcomeSummaryForSession builds the session-scoped attempted/accepted/
// rejected/unknown/filled breakdown (OEF-02) from the EXISTING
// demo_order_events and demo_fills trail, across the entry, protection and
// exit families. Entry events are scoped by client_order_id, because an
// ENTRY_ACK/ENTRY_ACK_UNKNOWN row is written with intent_id NULL (see
// RecordAcknowledgement/RecordUnknownAcknowledgement) and so can never join
// demo_entry_intents through intent_id; the other families ARE scoped
// through intent_id, exactly as recoverOperations already does. The CTE is
// named "order_scoped" (not "entry_scoped"): its second UNION ALL branch
// already includes the protection and exit families too, through intent_id.
//
// CANCEL_* rows are EXCLUDED from the identity's own latest-status pick: a
// cancellation targets an EXISTING order's client_order_id (it is an
// operation on that identity, not a new order attempt), so including it
// would let a later CANCEL_ACK overwrite -- and so lose -- the original
// order's own accepted/rejected/unknown outcome from this summary
// (a cancelled order is still exactly as accepted, or as filled, as it ever
// was; cancellation never erases that). The identity itself is still
// counted exactly once, from its OWN family's latest non-cancel row. The
// cancel operation's OWN outcome is not discarded, though -- it is counted
// separately, below, into CancelAttempted/CancelSucceeded/CancelRejected/
// CancelUnknown/CancelNoSend, so a cancel that failed or never resolved is
// still visible.
//
// demo_fills is matched to an order identity two ways, neither of which
// trusts a single row in isolation:
//
//   - A fill WITH a client_order_id (the test/seed path) is attributed to
//     that identity ONLY when this session's own latest row for that exact
//     client_order_id also carries the fill's OWN symbol -- the client being
//     known to this session is not proof that a fill naming a DIFFERENT
//     symbol belongs to it, even before any venue_order_id is ever proven for
//     that identity. Beyond that, it is attributed UNLESS it conflicts with
//     proven evidence: if that same client_order_id has its OWN
//     durably-proven venue_order_id (from ANY of
//     its own historical rows, not just its latest one -- an ACK's
//     venue_order_id never changes, so an earlier proven value must not be
//     lost just because a later event in the same identity's trail happens
//     not to carry one) and it differs from this fill's venue_order_id, or if
//     ANY other client_order_id anywhere also carries this fill's exact
//     (venue_order_id, symbol) pair, the fill is NOT guessed onto the row's
//     stated client_order_id -- it is left unattributed and surfaces through
//     FillCoverageIncomplete instead.
//   - A fill with NO client_order_id (production's real path --
//     DemoVenue.recordTrades -> PGStore.RecordFill never sets one) is matched
//     by (venue_order_id, symbol) against this SESSION's own proven history,
//     but ONLY when that exact (venue_order_id, symbol) pair is claimed by
//     exactly one client_order_id GLOBALLY, across every session -- not just
//     within this one. Two different sessions whose own order identities
//     happen to share the same venue_order_id are a genuine ownership
//     conflict; checking only the current session's own rows can never see
//     that and would wrongly award the fill. An ambiguous or reused
//     venue_order_id is never guessed onto an order.
//
// Either way the matched quantity is added to that identity's own
// ack-reported filled_base_quantity, so a partial fill recorded by a LATER
// reconciliation -- including one recorded after the order was cancelled --
// still counts as Filled: proven fill evidence is never lost to a cancel or
// to a terse ACK status (see classifyOrderOutcomeRow). A fill row matched by
// client_order_id and one matched by venue_order_id can never be the same
// row (the match is partitioned by whether the row's own client_order_id is
// NULL), so a fill is never counted twice.
//
// Only the LATEST non-cancel row per client_order_id is read for the row's
// own kind/status/filled_base_quantity, so a retried reconciliation or a
// restart never double-counts an identity's own outcome.
func (s *PGStore) OrderOutcomeSummaryForSession(ctx context.Context, sessionID string) (OrderOutcomeSummary, error) {
	var out OrderOutcomeSummary
	if strings.TrimSpace(sessionID) == "" {
		return out, nil
	}
	const identityCTEs = `
		WITH order_scoped AS (
			SELECT e.client_order_id, e.kind, e.status, e.filled_base_quantity, e.event_id,
			       e.venue_order_id, i.symbol
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.client_order_id = e.client_order_id
			 WHERE e.kind LIKE 'ENTRY\_%' ESCAPE '\' AND e.kind NOT LIKE 'CANCEL\_%' ESCAPE '\'
			       AND i.session_id = $1
			 UNION ALL
			SELECT e.client_order_id, e.kind, e.status, e.filled_base_quantity, e.event_id,
			       e.venue_order_id, i.symbol
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.intent_id = e.intent_id
			 WHERE e.kind NOT LIKE 'ENTRY\_%' ESCAPE '\' AND e.kind NOT LIKE 'CANCEL\_%' ESCAPE '\'
			       AND i.session_id = $1
		), latest AS (
			SELECT DISTINCT ON (client_order_id) client_order_id, kind,
			       COALESCE(status, '') AS status, COALESCE(filled_base_quantity, 0) AS filled_base_quantity,
			       symbol
			  FROM order_scoped
			 ORDER BY client_order_id, event_id DESC
		), order_venue AS (
			-- Each identity's OWN proven venue_order_id, from ANY of its own
			-- historical rows -- not just its latest one. distinct_venues
			-- counts how many DIFFERENT venue_order_id values that SAME
			-- client_order_id has ever had; when it is more than one, the
			-- client's own history is self-conflicting (e.g. a stale or
			-- replayed ACK carrying a different venue_order_id than the one
			-- already proven), and MAX would silently pick one of the two
			-- contradicting values as if it were the client's unique proven
			-- identity. Callers must fail closed on distinct_venues > 1
			-- instead of trusting the MAX.
			SELECT client_order_id, MAX(venue_order_id) AS venue_order_id, MAX(symbol) AS symbol,
			       COUNT(DISTINCT venue_order_id) AS distinct_venues
			  FROM order_scoped
			 WHERE venue_order_id IS NOT NULL
			 GROUP BY client_order_id
		), global_scoped AS (
			-- The SAME identity/venue mapping, WITHOUT the session filter: used
			-- only to detect a venue_order_id claimed by more than one distinct
			-- client_order_id anywhere, including in a different session.
			SELECT e.client_order_id, e.venue_order_id, i.symbol
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.client_order_id = e.client_order_id
			 WHERE e.kind LIKE 'ENTRY\_%' ESCAPE '\' AND e.kind NOT LIKE 'CANCEL\_%' ESCAPE '\'
			 UNION ALL
			SELECT e.client_order_id, e.venue_order_id, i.symbol
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.intent_id = e.intent_id
			 WHERE e.kind NOT LIKE 'ENTRY\_%' ESCAPE '\' AND e.kind NOT LIKE 'CANCEL\_%' ESCAPE '\'
		), global_claims AS (
			SELECT venue_order_id, symbol, COUNT(DISTINCT client_order_id) AS claimants
			  FROM global_scoped
			 WHERE venue_order_id IS NOT NULL
			 GROUP BY venue_order_id, symbol
		), venue_identity AS (
			SELECT ov.client_order_id, ov.venue_order_id, ov.symbol
			  FROM order_venue ov
			  JOIN global_claims gc ON gc.venue_order_id = ov.venue_order_id AND gc.symbol = ov.symbol
			 WHERE gc.claimants = 1 AND ov.distinct_venues = 1
		), fills_scoped AS (
			SELECT client_order_id AS fc, venue_order_id AS fv, symbol AS fsym, base_quantity AS qty
			  FROM demo_fills
			 WHERE session_id = $1
		), fills_resolved AS (
			SELECT fs.qty,
			       CASE
			         WHEN fs.fc IS NOT NULL THEN
			           CASE
			             WHEN NOT EXISTS (
			                    SELECT 1 FROM latest ll
			                     WHERE ll.client_order_id = fs.fc AND ll.symbol = fs.fsym
			                  ) THEN NULL
			             WHEN ov.distinct_venues > 1 THEN NULL
			             WHEN ov.venue_order_id IS NOT NULL
			                  AND (ov.venue_order_id <> fs.fv OR ov.symbol <> fs.fsym) THEN NULL
			             WHEN EXISTS (
			                    SELECT 1 FROM global_scoped x
			                     WHERE x.venue_order_id = fs.fv AND x.symbol = fs.fsym
			                       AND x.client_order_id <> fs.fc
			                  ) THEN NULL
			             ELSE fs.fc
			           END
			         ELSE (
			           SELECT vi.client_order_id FROM venue_identity vi
			            WHERE vi.venue_order_id = fs.fv AND vi.symbol = fs.fsym
			         )
			       END AS client_order_id
			  FROM fills_scoped fs
			  LEFT JOIN order_venue ov ON ov.client_order_id = fs.fc
		), fills AS (
			SELECT client_order_id, sum(qty) AS qty
			  FROM fills_resolved
			 WHERE client_order_id IS NOT NULL
			 GROUP BY client_order_id
		)`
	rows, err := s.db.Query(ctx, identityCTEs+`
		SELECT l.kind, l.status, l.filled_base_quantity + COALESCE(f.qty, 0)
		  FROM latest l LEFT JOIN fills f ON f.client_order_id = l.client_order_id`, sessionID)
	if err != nil {
		return out, translateReadError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, status string
		var filled float64
		if err := rows.Scan(&kind, &status, &filled); err != nil {
			return out, err
		}
		out.Attempted++
		switch classifyOrderOutcomeRow(kind, status, filled) {
		case "accepted":
			out.Accepted++
		case "rejected":
			out.Rejected++
		case "not_sent":
			out.NotSent++
		case "filled":
			out.Filled++
		default:
			out.Unknown++
		}
	}
	if err := rows.Err(); err != nil {
		return out, err
	}

	incompleteRows, err := s.db.Query(ctx, identityCTEs+`
		SELECT 1 FROM fills_resolved WHERE client_order_id IS NULL LIMIT 1`, sessionID)
	if err != nil {
		return out, translateReadError(err)
	}
	out.FillCoverageIncomplete = incompleteRows.Next()
	incompleteRows.Close()
	if err := incompleteRows.Err(); err != nil {
		return out, err
	}

	// cancel_scoped carries every CANCEL_* row for this session, in event
	// order per identity -- not just the latest one -- so that a target
	// cancelled more than once still counts every attempt, not just its
	// final state. UNION (not UNION ALL) drops the exact-duplicate row an
	// ENTRY identity's CANCEL_* event would otherwise produce by matching
	// both join branches.
	cancelRows, err := s.db.Query(ctx, `
		WITH cancel_scoped AS (
			SELECT e.client_order_id, e.kind, COALESCE(e.status, '') AS status, e.event_id
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.client_order_id = e.client_order_id
			 WHERE e.kind LIKE 'CANCEL\_%' ESCAPE '\' AND i.session_id = $1
			 UNION
			SELECT e.client_order_id, e.kind, COALESCE(e.status, '') AS status, e.event_id
			  FROM demo_order_events e JOIN demo_entry_intents i ON i.intent_id = e.intent_id
			 WHERE e.kind LIKE 'CANCEL\_%' ESCAPE '\' AND i.session_id = $1
		)
		SELECT client_order_id, kind, status
		  FROM cancel_scoped
		 ORDER BY client_order_id, event_id`, sessionID)
	if err != nil {
		return out, translateReadError(err)
	}
	defer cancelRows.Close()

	// A CANCEL_SUBMITTED row is the only evidence a wire attempt actually
	// happened; it is always counted, and marks that identity as having
	// been attempted at least once (everAttempted), for the rest of its
	// trail. A CANCEL_ACK_UNKNOWN does NOT resolve the pending attempt --
	// it is not a final outcome, only a statement that the outcome is not
	// YET known -- so it leaves the pending count untouched; a later
	// CANCEL_ACK for the same identity is that SAME attempt's actual,
	// authoritative resolution, not a new event. Only a CANCEL_ACK (a real
	// terminal status) consumes a pending slot and is classified into
	// CancelSucceeded/CancelRejected.
	//
	// lastTerminal records the (kind, status) of the most recently resolved
	// terminal ACK per identity. Raw rows carry no per-attempt correlation,
	// so when a CANCEL_ACK arrives while a NEW attempt is pending and its
	// (kind, status) is IDENTICAL to the one that just resolved the PRIOR
	// attempt, it cannot be told apart from a genuine second success using
	// client_order_id alone -- it is as likely to be a replayed/duplicate
	// delivery of the earlier resolution. Guessing a success in that
	// genuinely ambiguous case would fabricate one; it is left pending
	// instead (surfacing as CancelUnknown once the trail ends, if nothing
	// else resolves it), matching this package's standing rule to report a
	// coverage gap rather than invent a result. DemoVenue.CancelOrder's own
	// call is synchronous (one CANCEL_SUBMITTED immediately followed by its
	// own outcome), so two attempts genuinely overlapping like this is not
	// a normal producer shape; this is a documented bound on what the
	// existing event rows can prove, not a new dedup framework.
	//
	// Once every pending slot for an identity has already been consumed,
	// any further CANCEL_ACK or CANCEL_ACK_UNKNOWN for it is either a
	// replayed/duplicate delivery of an already-resolved attempt
	// (everAttempted true: ignored entirely, never fabricating a new
	// count) or, when the identity was NEVER attempted at all, unexplained
	// history: the absence of a CANCEL_SUBMITTED is not, by itself, proof
	// that the operation was never sent -- only the venue's "trial absent"
	// no-send path (CANCEL_ACK/NOT_FOUND with no preceding
	// CANCEL_SUBMITTED) is positive, explicit no-send evidence and is
	// counted into CancelNoSend; any OTHER status with no preceding
	// CANCEL_SUBMITTED (e.g. an UNKNOWN or REJECTED whose attempt history
	// this session's trail does not carry) is counted into CancelUnknown
	// instead, never guessed as a no-send. This also sets
	// CancelCoverageIncomplete: that row proves nothing was actually
	// attempted, so folding it into CancelUnknown rather than
	// CancelAttempted means CancelAttempted is a LOWER BOUND, not a
	// complete count, and callers must say so rather than present the
	// breakdown as exhaustive. A SUBMITTED still pending once the trail
	// ends -- whether or not it saw an intervening ACK_UNKNOWN or an
	// ambiguous duplicate -- is a genuinely unresolved attempt, already
	// counted in CancelAttempted, and does not set this flag.
	pendingByClient := map[string]int{}
	everAttempted := map[string]bool{}
	lastTerminal := map[string]string{}
	for cancelRows.Next() {
		var client, kind, status string
		if err := cancelRows.Scan(&client, &kind, &status); err != nil {
			return out, err
		}
		switch kind {
		case "CANCEL_SUBMITTED":
			out.CancelAttempted++
			pendingByClient[client]++
			everAttempted[client] = true
		case "CANCEL_ACK":
			key := kind + "/" + status
			switch {
			case pendingByClient[client] > 0 && lastTerminal[client] == key:
				// Ambiguous: identical to the prior resolution while a new
				// attempt is pending. Do not guess; leave it pending.
			case pendingByClient[client] > 0:
				pendingByClient[client]--
				lastTerminal[client] = key
				switch classifyCancelOutcomeRow(kind, status) {
				case "succeeded":
					out.CancelSucceeded++
				case "rejected":
					out.CancelRejected++
				default:
					out.CancelUnknown++
				}
			case !everAttempted[client]:
				if status == "NOT_FOUND" {
					out.CancelNoSend++
				} else {
					out.CancelUnknown++
					out.CancelCoverageIncomplete = true
				}
			}
			// pending == 0 && everAttempted: a duplicate/replay of an
			// already-resolved attempt -- ignored entirely.
		case "CANCEL_ACK_UNKNOWN":
			if pendingByClient[client] == 0 && !everAttempted[client] {
				out.CancelUnknown++
				out.CancelCoverageIncomplete = true
			}
			// pending > 0: tentative, leaves the pending attempt open.
			// pending == 0 && everAttempted: duplicate -- ignored entirely.
		}
	}
	if err := cancelRows.Err(); err != nil {
		return out, err
	}
	for _, pending := range pendingByClient {
		out.CancelUnknown += pending
	}
	return out, nil
}

// EntryTrail is the recorded history of ONE entry identity, as the production
// recovery guard sees it. It is read before and after a settlement, so a
// settlement can be shown to have changed exactly what it claims to change and
// to have removed nothing (EXT-R4-02).
type EntryTrail struct {
	// IntentCommitted reports that the entry intent row exists.
	IntentCommitted bool
	// Unresolved reports that the production recovery guard would still return
	// this intent as an intent a restart must settle.
	Unresolved bool
	// Kinds is every recorded order-event kind of this identity, in order,
	// including the UNKNOWN and fault history, which a settlement must retain.
	Kinds []string
	// Statuses is the matching status text of each kind.
	Statuses []string
}

// EntryTrail reads the recorded history of one entry identity. It writes
// nothing.
func (s *PGStore) EntryTrail(ctx context.Context, clientOrderID string) (EntryTrail, error) {
	var out EntryTrail
	if strings.TrimSpace(clientOrderID) == "" {
		return out, fmt.Errorf("%w: an entry trail needs the stable client order id",
			ErrRecorderUnavailable)
	}
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM demo_entry_intents WHERE client_order_id = $1),
		       EXISTS (SELECT 1 FROM demo_entry_intents i
		                WHERE i.client_order_id = $1
		                  AND NOT EXISTS (SELECT 1 FROM demo_order_events e
		                                   WHERE e.client_order_id = i.client_order_id
		                                     AND e.kind IN ('ENTRY_ACK', 'PROTECTION_ACK', 'EXIT_ACK')))`,
		clientOrderID).Scan(&out.IntentCommitted, &out.Unresolved); err != nil {
		return out, translateReadError(err)
	}
	rows, err := s.db.Query(ctx, `
		SELECT kind, COALESCE(status, '') FROM demo_order_events
		 WHERE client_order_id = $1 ORDER BY event_id`, clientOrderID)
	if err != nil {
		return out, translateReadError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind, status string
		if err := rows.Scan(&kind, &status); err != nil {
			return out, err
		}
		out.Kinds = append(out.Kinds, kind)
		out.Statuses = append(out.Statuses, status)
	}
	return out, rows.Err()
}

// AbsentEntryEvidence is the identity-specific proof that ONE entry never
// reached the venue: the venue's own stable client-order-id lookup says no such
// order exists, a COMPLETE reconciliation proves the account flat with no order
// of this identity anywhere, and the package book holds no wire attempt for it.
// Nothing here is assumed: every field is filled from a real read, and a
// settlement is refused unless all of them hold (EXT-R4-02).
type AbsentEntryEvidence struct {
	IntentID      string
	ClientOrderID string
	// LookupSupported and LookupFound come from the venue's own history lookup
	// for EXACTLY this client order id.
	LookupSupported bool
	LookupFound     bool
	// FlatProven and PositionBaseQty come from a complete reconciliation.
	FlatProven      bool
	PositionBaseQty float64
	// OpenOrdersForID is how many open or orphan orders carry this identity.
	OpenOrdersForID int
	// WireAttempts is how many outbound order attempts the package book
	// recorded for this identity. A settlement requires zero.
	WireAttempts int
	// BookProvenNoSend is the store-only route (EXT-R4-02/N2c): there is no
	// venue leg in scope at all, and the persistent package book - which is
	// written and fsynced BEFORE every outbound attempt - holds no attempt of
	// any kind for this identity. It is set only when the book was really
	// readable, and it NEVER substitutes for a venue read in a case where an
	// order could have gone out: it says that no wire path was ever entered.
	BookProvenNoSend bool
	// Source names what produced the evidence, and AtUTC when it was read.
	Source string
	AtUTC  time.Time
}

// fingerprint is the short, stable digest of the evidence, recorded with the
// settlement so the row can be traced back to the reads that justified it.
func (ev AbsentEntryEvidence) fingerprint() string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%s|%v|%v|%v|%.8f|%d|%d|%v|%s|%s", ev.IntentID,
		ev.ClientOrderID, ev.LookupSupported, ev.LookupFound, ev.FlatProven, ev.PositionBaseQty,
		ev.OpenOrdersForID, ev.WireAttempts, ev.BookProvenNoSend, ev.Source,
		ev.AtUTC.UTC().Format(time.RFC3339Nano))))
	return fmt.Sprintf("%x", sum[:8])
}

// valid reports whether the evidence actually proves absence.
//
// Zero wire attempts, a named source and a real read time are required on every
// route. On top of that exactly one of two proofs must hold: the venue's own
// lookup of this identity reports no such order and a complete reconciliation
// proves the account flat with no order of this identity, OR the case has no
// venue leg at all and the persistent book proves no attempt was ever made.
func (ev AbsentEntryEvidence) valid() bool {
	base := strings.TrimSpace(ev.IntentID) != "" && strings.TrimSpace(ev.ClientOrderID) != "" &&
		ev.WireAttempts == 0 && !ev.AtUTC.IsZero() && strings.TrimSpace(ev.Source) != ""
	venueProven := ev.LookupSupported && !ev.LookupFound && ev.FlatProven &&
		ev.PositionBaseQty == 0 && ev.OpenOrdersForID == 0
	return base && (venueProven || ev.BookProvenNoSend)
}

// SettleAbsentEntry settles ONE unresolved entry through the ORDINARY recorded
// path, in the production vocabulary already used for a known-absent entry: an
// appended ENTRY_ACK row whose status says RESOLVED_ABSENT_NO_WIRE and carries
// the evidence fingerprint.
//
// It appends. It never updates or deletes a row, never touches another
// identity, and never resends anything: the UNKNOWN acknowledgement and any
// fault history of this identity stay exactly where they are, which is what
// lets a reviewer see that the intent was settled rather than erased
// (EXT-R4-02). A settlement is refused unless the evidence proves absence, the
// intent of exactly this client order id is committed, it is still unresolved,
// and no settlement of it exists yet.
func (s *PGStore) SettleAbsentEntry(ctx context.Context, ev AbsentEntryEvidence) error {
	if !ev.valid() {
		return fmt.Errorf("%w: the absence of %s is not proven, so it is not settled",
			ErrUnknownAck, ev.ClientOrderID)
	}
	var committed bool
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM demo_entry_intents
		                WHERE intent_id = $1 AND client_order_id = $2)`,
		ev.IntentID, ev.ClientOrderID).Scan(&committed); err != nil {
		return translateReadError(err)
	}
	if !committed {
		return fmt.Errorf("%w: no committed intent carries the identity %s/%s", ErrUnknownAck,
			ev.IntentID, ev.ClientOrderID)
	}
	trail, err := s.EntryTrail(ctx, ev.ClientOrderID)
	if err != nil {
		return err
	}
	if !trail.Unresolved {
		return fmt.Errorf("%w: the identity %s is not unresolved, so there is nothing to settle",
			ErrUnknownAck, ev.ClientOrderID)
	}
	// R7UE-02: ev.valid() above trusts the CALLER's claim that WireAttempts
	// is zero, and that claim came from an in-process counter that is
	// absent outside an EXT-001 trial. The durable book itself is checked
	// here too, independently of what the caller believed, so a caller
	// bug can never make this record a genuinely submitted entry as
	// never-sent.
	for _, k := range trail.Kinds {
		if k == "ENTRY_SUBMITTED" {
			return fmt.Errorf("%w: the durable book shows %s was actually submitted, so it cannot "+
				"be settled as never sent", ErrUnknownAck, ev.ClientOrderID)
		}
	}
	return s.recordOrderEvent(ctx, ev.IntentID, ev.ClientOrderID, "ENTRY_ACK",
		"RESOLVED_ABSENT_NO_WIRE|"+ev.fingerprint(), nil, nil, ev.AtUTC)
}

// notFoundFlatFingerprint is the short, stable digest of the evidence that an
// UNKNOWN-acknowledged entry does not exist at the venue right now, recorded
// with the settlement so the row can be traced back to the reads that
// justified it.
func notFoundFlatFingerprint(clientOrderID string, positionBaseQty float64, openOrdersForID int,
	atUTC time.Time) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%.8f|%d|%s", clientOrderID, positionBaseQty,
		openOrdersForID, atUTC.UTC().Format(time.RFC3339Nano))))
	return fmt.Sprintf("%x", sum[:8])
}

// RecordResolvedNotFoundFlat settles ONE entry whose acknowledgement was
// UNKNOWN through the ORDINARY recorded path, in the production vocabulary
// already used for a settled entry: an appended ENTRY_ACK row, exactly like
// SettleAbsentEntry's, but with a status that says RESOLVED_NOT_FOUND_
// CURRENT_FLAT rather than RESOLVED_ABSENT_NO_WIRE (R7UE-01/02).
//
// The distinction is deliberate and must stay truthful: SettleAbsentEntry
// claims the identity was NEVER sent (zero wire attempts). This method is
// reached only from ResolveUnknownEntry, which only ever runs on a slot that
// is already AMBIGUOUS -- meaning a wire attempt for this identity genuinely
// happened. What is proven here is only that the venue's own lookup now
// reports no such order and the account is currently flat, never that
// nothing was ever sent.
//
// It appends, never updates or deletes, and is idempotent: an identity
// already resolved (by this method, by SettleAbsentEntry, or by a real
// acknowledgement) is a no-op, so a restart or a repeated call never
// double-appends.
func (s *PGStore) RecordResolvedNotFoundFlat(ctx context.Context, intentID, clientOrderID string,
	positionBaseQty float64, openOrdersForID int, atUTC time.Time) error {
	// R7UE-01A: EntryTrail is keyed by clientOrderID alone, so it proves SOME
	// intent exists for this client order id but not that intentID is the
	// SAME committed pair. Without this explicit pair check, a caller bug
	// could supply a wrong-but-real intentID for a right clientOrderID and
	// have it accepted, exactly like SettleAbsentEntry already guards
	// against. Any mismatch, or a failure while checking it, must fail
	// closed: never append, never treat as an idempotent no-op.
	var committed bool
	if err := s.db.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM demo_entry_intents
		                WHERE intent_id = $1 AND client_order_id = $2)`,
		intentID, clientOrderID).Scan(&committed); err != nil {
		return translateReadError(err)
	}
	if !committed {
		return fmt.Errorf("%w: no committed intent carries the identity %s/%s", ErrUnknownAck,
			intentID, clientOrderID)
	}
	trail, err := s.EntryTrail(ctx, clientOrderID)
	if err != nil {
		return err
	}
	if !trail.IntentCommitted {
		return fmt.Errorf("%w: no committed intent carries client order id %s", ErrUnknownAck,
			clientOrderID)
	}
	if !trail.Unresolved {
		return nil
	}
	fp := notFoundFlatFingerprint(clientOrderID, positionBaseQty, openOrdersForID, atUTC)
	return s.recordOrderEvent(ctx, intentID, clientOrderID, "ENTRY_ACK",
		"RESOLVED_NOT_FOUND_CURRENT_FLAT|"+fp, nil, nil, atUTC)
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

// --- Position episodes (XAU Group F) ---------------------------------------
//
// THE HOLDING CLOCK BELONGS TO AN EPISODE, NOT TO A SESSION.
//
// The holding deadline runs from the first PROVEN fill of the current
// run-owned position episode. A session-wide MIN(filled_at_utc) would anchor a
// new position on a fill belonging to a position that is already closed, which
// is why the anchor is written and read per episode, bound to a provable
// intent, client order id, session and symbol.
//
// The settlement count is separate evidence, never derived from a fill
// timestamp and never from the latest funding rate. The absence of a funding
// income row is NOT proof that no settlement occurred, so an episode whose
// evidence cannot be restored is restored as UNKNOWN, which refuses every new
// entry while protection and reconciliation keep running.

// OpenEpisode records a NEW position episode, before any fill is proven.
func (s *PGStore) OpenEpisode(ctx context.Context, ep EpisodeRecord) error {
	if strings.TrimSpace(ep.EpisodeID) == "" || strings.TrimSpace(ep.SessionID) == "" {
		return fmt.Errorf("%w: an episode needs its own id and the session it belongs to",
			ErrRecorderUnavailable)
	}
	if ep.IntentID == "" || ep.ClientOrderID == "" {
		return ErrConfigInvalid
	}
	if ep.OpenedUTC.IsZero() {
		return fmt.Errorf("%w: an episode needs an open time", ErrRecorderUnavailable)
	}
	var venueOrder any
	if ep.VenueOrderID != 0 {
		venueOrder = ep.VenueOrderID
	}
	return s.exec(ctx, `
		INSERT INTO demo_position_episodes
			(episode_id, session_id, symbol, contract_type, intent_id, client_order_id,
			 venue_order_id, opened_at_utc, settlements_evidenced, settlement_evidence_known)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, 0, FALSE)`,
		ep.EpisodeID, ep.SessionID, market.ActiveSymbol(), string(market.ActiveContractType()),
		nullText(ep.IntentID), nullText(ep.ClientOrderID), venueOrder, utc(ep.OpenedUTC))
}

// AnchorEpisodeFromFills anchors the episode on the EARLIEST recorded fill row
// that belongs to it, so the holding clock starts from PROVEN exposure and from
// the row's own identity rather than from any local timestamp.
//
// Identity: the fills of the episode's own venue order when that id is known,
// otherwise an exact client identity or recorded entry acknowledgement. The write is
// still conditional on the anchor being unset, so a later fill — a partial top
// up, or a protective fill — never moves the clock forward.
//
// No recorded fill yet is NOT an error: it reports anchored=false, and the
// episode stays unanchored until the venue proves a fill.
func (s *PGStore) AnchorEpisodeFromFills(ctx context.Context, episodeID, sessionID string,
	venueOrderID int64, openedUTC time.Time) (time.Time, bool, error) {
	if strings.TrimSpace(episodeID) == "" || strings.TrimSpace(sessionID) == "" {
		return time.Time{}, false, fmt.Errorf(
			"%w: anchoring an episode needs its id and its session", ErrRecorderUnavailable)
	}
	var order any
	if venueOrderID != 0 {
		order = venueOrderID
	}
	var opened any
	if !openedUTC.IsZero() {
		opened = utc(openedUTC)
	}
	var at time.Time
	err := s.db.QueryRow(ctx, `
		UPDATE demo_position_episodes AS e
		   SET first_proven_fill_utc = f.filled_at_utc, venue_trade_id = f.venue_trade_id, venue_order_id=f.venue_order_id
		  FROM (SELECT d.venue_trade_id, d.filled_at_utc,d.venue_order_id
 FROM demo_fills d JOIN demo_position_episodes p ON p.episode_id=$1 AND p.session_id=d.session_id AND p.symbol=d.symbol
 JOIN demo_entry_intents i ON i.intent_id=p.intent_id AND i.session_id=p.session_id AND i.symbol=p.symbol AND i.client_order_id=p.client_order_id
 AND (p.venue_order_id IS NULL OR p.venue_order_id=d.venue_order_id)
 AND (d.client_order_id IS NULL OR d.client_order_id=i.client_order_id)
 AND NOT EXISTS(SELECT 1 FROM demo_order_events ack WHERE ack.kind='ENTRY_ACK' AND ack.client_order_id=i.client_order_id AND ack.venue_order_id IS NOT NULL AND ack.venue_order_id<>d.venue_order_id)
 AND (d.client_order_id=i.client_order_id OR p.venue_order_id=d.venue_order_id OR $4::BIGINT=d.venue_order_id OR EXISTS
 (SELECT 1 FROM demo_order_events a WHERE a.client_order_id=i.client_order_id AND a.kind='ENTRY_ACK' AND a.venue_order_id=d.venue_order_id))
		         WHERE d.session_id = $2 AND d.symbol = $3 AND p.closed_at_utc IS NULL AND d.filled_at_utc>=p.opened_at_utc
		           AND ($4::BIGINT IS NULL OR d.venue_order_id = $4::BIGINT)
		           AND ($5::TIMESTAMPTZ IS NULL OR filled_at_utc >= $5::TIMESTAMPTZ)
		         ORDER BY d.filled_at_utc, d.venue_trade_id
		         LIMIT 1) AS f
		 WHERE e.episode_id = $1
		   AND e.first_proven_fill_utc IS NULL
		RETURNING e.first_proven_fill_utc`,
		episodeID, sessionID, market.ActiveSymbol(), order, opened).Scan(&at)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return time.Time{}, false, nil
	case err != nil:
		return time.Time{}, false, translatePGError(err)
	}
	return at.UTC(), true, nil
}

// RecordEpisodeSettlements records the EVIDENCED settlement count and the
// schedule that count was made against.
//
// known=false records UNKNOWN explicitly. That is a different fact from zero
// settlements, and it is the fact that refuses new entries.
func (s *PGStore) RecordEpisodeSettlements(ctx context.Context, episodeID string, count int,
	known bool, schedule []time.Time, readAtUTC time.Time) error {
	if strings.TrimSpace(episodeID) == "" {
		return fmt.Errorf("%w: settlement evidence needs the episode id", ErrRecorderUnavailable)
	}
	if count < 0 {
		return fmt.Errorf("%w: a negative settlement count is not evidence", ErrRecorderUnavailable)
	}
	var sched any
	if len(schedule) > 0 {
		parts := make([]string, 0, len(schedule))
		for _, t := range schedule {
			parts = append(parts, t.UTC().Format(time.RFC3339))
		}
		sched = strings.Join(parts, ",")
	}
	var readAt any
	if !readAtUTC.IsZero() {
		readAt = utc(readAtUTC)
	}
	return s.exec(ctx, `
		UPDATE demo_position_episodes
		   SET settlements_evidenced = $2, settlement_evidence_known = $3,
		       settlement_schedule = $4, schedule_read_at_utc = $5
		 WHERE episode_id = $1`,
		episodeID, count, known, sched, readAt)
}

// CloseEpisode records that an episode is over. It does not delete it: the
// closed episode's anchor must stay readable, and must never anchor the next.
func (s *PGStore) CloseEpisode(ctx context.Context, episodeID string, closedUTC time.Time,
	reason string) error {
	if strings.TrimSpace(episodeID) == "" {
		return fmt.Errorf("%w: closing an episode needs its id", ErrRecorderUnavailable)
	}
	return s.exec(ctx, `
		UPDATE demo_position_episodes
		   SET closed_at_utc = $2, close_reason = $3
		 WHERE episode_id = $1
		   AND closed_at_utc IS NULL`,
		episodeID, utc(closedUTC), nullText(reason))
}

// EpisodeRecord is one position episode as it is written.
type EpisodeRecord struct {
	EpisodeID     string
	SessionID     string
	IntentID      string
	ClientOrderID string
	VenueOrderID  int64
	OpenedUTC     time.Time
}

// OpenEpisodeState is the OPEN episode as recovery reads it back.
type OpenEpisodeState struct {
	EpisodeID               string
	SessionID               string
	Symbol                  string
	ContractType            string
	IntentID                string
	ClientOrderID           string
	OpenedUTC               time.Time
	FirstProvenFillUTC      time.Time
	SettlementsEvidenced    int
	SettlementEvidenceKnown bool
	ScheduleUTC             []time.Time
	ScheduleReadAtUTC       time.Time
}

// openEpisode reads the single open episode, if there is one. It writes
// nothing. More than one open episode is a contradiction of the one-position
// scope and is reported rather than resolved by picking one.
func (s *PGStore) openEpisode(ctx context.Context) (*OpenEpisodeState, error) {
	rows, err := s.db.Query(ctx, `
		SELECT episode_id, session_id, symbol, contract_type, COALESCE(intent_id, ''),
		       COALESCE(client_order_id, ''), opened_at_utc, first_proven_fill_utc,
		       settlements_evidenced, settlement_evidence_known, settlement_schedule,
		       schedule_read_at_utc
		  FROM demo_position_episodes p
   WHERE closed_at_utc IS NULL AND symbol=$1 AND contract_type=$2
     AND EXISTS (SELECT 1 FROM demo_entry_intents i
       WHERE i.intent_id=p.intent_id AND i.client_order_id=p.client_order_id
         AND i.session_id=p.session_id AND i.symbol=p.symbol)
   ORDER BY opened_at_utc DESC`, market.ActiveSymbol(), string(market.ActiveContractType()))
	if err != nil {
		return nil, translateReadError(err)
	}
	defer rows.Close()
	var found []*OpenEpisodeState
	for rows.Next() {
		var ep OpenEpisodeState
		var fill, readAt *time.Time
		var sched *string
		if err := rows.Scan(&ep.EpisodeID, &ep.SessionID, &ep.Symbol, &ep.ContractType, &ep.IntentID,
			&ep.ClientOrderID, &ep.OpenedUTC, &fill, &ep.SettlementsEvidenced,
			&ep.SettlementEvidenceKnown, &sched, &readAt); err != nil {
			return nil, err
		}
		ep.OpenedUTC = ep.OpenedUTC.UTC()
		if fill != nil {
			ep.FirstProvenFillUTC = fill.UTC()
		}
		if readAt != nil {
			ep.ScheduleReadAtUTC = readAt.UTC()
		}
		if sched != nil && strings.TrimSpace(*sched) != "" {
			for _, part := range strings.Split(*sched, ",") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				t, perr := time.Parse(time.RFC3339, part)
				if perr != nil {
					// A schedule that cannot be parsed is NOT silently
					// dropped: the evidence is unusable, so it is unknown.
					ep.SettlementEvidenceKnown = false
					ep.ScheduleUTC = nil
					break
				}
				ep.ScheduleUTC = append(ep.ScheduleUTC, t.UTC())
			}
		}
		if ep.Symbol != market.ActiveSymbol() || ep.ContractType != string(market.ActiveContractType()) || ep.ClientOrderID == "" || ep.IntentID == "" {
			return nil, errors.New("episode identity mismatch")
		}
		if len(ep.ScheduleUTC) == 0 || ep.ScheduleReadAtUTC.IsZero() {
			ep.SettlementEvidenceKnown = false
		}
		found = append(found, &ep)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		return found[0], nil
	default:
		return nil, fmt.Errorf(
			"mvp: %d position episodes are recorded open at once, which contradicts the single-position "+
				"scope; the holding anchor is treated as UNKNOWN until this is reconciled", len(found))
	}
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
			 data_age_ms, last_close, sma_fast, sma_slow, atr, rsi, last_bar_range_bps, trend_sign,
			 ready_for_new_entry, blockers, warnings,
			 funding_present, funding_rate, funding_as_of_utc, funding_source, funding_missing_reason,
			 open_interest_present, open_interest_base, open_interest_as_of_utc, open_interest_source,
			 open_interest_missing,
			 mark_present, mark_price, mark_as_of_utc, mark_source, mark_missing_reason,
			 created_at_utc)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
		        $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33, $34)
		ON CONFLICT (snapshot_id) DO NOTHING`,
		snap.SnapshotID, strings.ToUpper(snap.Symbol), snap.Timeframe, utc(snap.AsOfUTC),
		utc(snap.LastClosedCloseUTC), snap.BarsUsed, snap.RejectedBars,
		snap.DataAge.Milliseconds(), lastClose,
		mustDecStr(snap.SMAFast), mustDecStr(snap.SMASlow), mustDecStr(snap.ATR), mustDecStr(snap.RSI),
		mustDecStr(snap.RangeBps), snap.TrendSign,
		snap.Readiness.ReadyForNewEntry,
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
	identityErr    error
	episodeIntent  Intent
	missingEpisode bool
	// OpenSessionID is the session that was never closed, if any.
	OpenSessionID string
	// OpenSessionStartedUTC is when it started.
	OpenSessionStartedUTC time.Time
	// UnresolvedIntents are intents with a submission recorded and NO known
	// outcome. Each one is an order that may be live at the venue.
	UnresolvedIntents []UnresolvedIntent
	// LastReconciliationUTC is when the exchange was last proven.
	LastReconciliationUTC time.Time
	// Latches are the terminal-outcome latches still LATCHED at the last write.
	Latches []RecoveredLatch
	// ProtectionIDs are the protective client ids already submitted for the
	// most recent intent, so a restart never reuses one.
	ProtectionIDs []string
	// LatestIntentClientID is the entry client id of the most recent intent
	// with recorded order events.
	LatestIntentClientID string
	// OpenSessionSymbol and OpenSessionContractType are the ASSET the open
	// session was recorded against. They are compared with the active asset;
	// a mismatch refuses to resume and takes no market action. They are never
	// filled in from the current configuration.
	OpenSessionSymbol       string
	OpenSessionContractType string
	// Episode is the holding anchor and settlement evidence of the open
	// position episode, restored as its own state. An open episode whose
	// anchor or settlement evidence could not be restored comes back with
	// Known false, which refuses every new entry while protection and
	// reconciliation continue.
	Episode EpisodeAnchor
	// EpisodeSettlementsEvidenced is the evidenced settlement count of that
	// episode, and EpisodeSchedule is the schedule the count was made
	// against, as it was read.
	EpisodeSettlementsEvidenced int
	EpisodeSettlementsKnown     bool
	EpisodeSchedule             []time.Time
	// EpisodeSessionID and EpisodeOpenedUTC identify the episode's own fill
	// rows, so a restart can still anchor an episode that was opened before
	// the process died and filled while it was down.
	EpisodeClient    string
	EpisodeSessionID string
	EpisodeOpenedUTC time.Time
	// EpisodeNote states, in words, why the episode state is what it is. It is
	// reported rather than resolved silently.
	EpisodeNote string
}

// RecoveredLatch is one persisted terminal-outcome latch.
type RecoveredLatch struct {
	Op          string
	Fingerprint string
	AtUTC       time.Time
}

// Recovered operation families. An UnresolvedIntent with an empty Operation is
// an ENTRY (the r2 meaning, kept for compatibility).
const (
	OpEntry      = "ENTRY"
	OpExit       = "EXIT"
	OpProtection = "PROTECTION"
	OpCancel     = "CANCEL"
)

// UnresolvedIntent is an intent whose order outcome is not known.
type UnresolvedIntent struct {
	Symbol        string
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
	// Operation is the family of the unresolved order: ENTRY, EXIT,
	// PROTECTION or CANCEL. r2 recovered entries only, so an UNKNOWN exit was
	// forgotten at restart (R2-D). For a non-entry operation ClientOrderID is
	// the operation's own client id and the intent fields describe its parent
	// intent when one was recorded.
	Operation string
	// LatestAtUTC is when the operation's latest event was recorded.
	LatestAtUTC time.Time
}

// RecordLatch persists one latch transition (R2-D).
func (s *PGStore) RecordLatch(ctx context.Context, intentID, op, state string, atUTC time.Time) error {
	return s.recordOrderEvent(ctx, intentID, op, "TERMINAL_LATCH", state, nil, nil, atUTC)
}

// Recover reads back the state a restart must resolve BEFORE it admits
// anything. It writes nothing.
func (s *PGStore) Recover(ctx context.Context) (RecoveryState, error) {
	var out RecoveryState

	var mismatched bool
	// Rows of the OTHER approved asset are history once their session has ended:
	// the Owner moved from gold to SOL and the gold rows stay (2026-12-25). An
	// open session, an unlabelled row or any other pair still blocks.
	if err := s.db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM demo_sessions WHERE (symbol IS DISTINCT FROM $1 OR contract_type IS DISTINCT FROM $2)
   AND (ended_at_utc IS NULL OR ((symbol='XAUUSDT' AND contract_type='TRADIFI_PERPETUAL') OR (symbol='SOLUSDT' AND contract_type='PERPETUAL')) IS NOT TRUE))
 OR EXISTS(SELECT 1 FROM demo_entry_intents e LEFT JOIN demo_sessions d ON d.session_id=e.session_id WHERE e.symbol IS DISTINCT FROM $1
   AND (d.ended_at_utc IS NULL OR d.symbol IS DISTINCT FROM e.symbol))
 OR EXISTS(SELECT 1 FROM demo_position_episodes p LEFT JOIN demo_entry_intents i ON i.intent_id=p.intent_id
 WHERE p.closed_at_utc IS NULL AND (i.intent_id IS NULL OR i.client_order_id IS DISTINCT FROM p.client_order_id OR i.session_id IS DISTINCT FROM p.session_id OR i.symbol IS DISTINCT FROM p.symbol OR p.contract_type IS DISTINCT FROM $2))`, market.ActiveSymbol(), string(market.ActiveContractType())).Scan(&mismatched); err != nil {
		return out, translateReadError(err)
	}
	if mismatched {
		out.identityErr = fmt.Errorf("%w: foreign or unidentified recording", ErrConfigInvalid)
	}
	err := s.db.QueryRow(ctx, `
  SELECT session_id, started_at_utc, symbol, contract_type
		  FROM demo_sessions
		 WHERE ended_at_utc IS NULL AND symbol=$1 AND contract_type=$2
   ORDER BY started_at_utc DESC LIMIT 1`, market.ActiveSymbol(), string(market.ActiveContractType())).Scan(&out.OpenSessionID, &out.OpenSessionStartedUTC, &out.OpenSessionSymbol,
		&out.OpenSessionContractType)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return out, translateReadError(err)
	}

	// An intent is UNRESOLVED when nothing definite was ever recorded for its
	// client order id. An explicit UNKNOWN acknowledgement counts as
	// unresolved; a terminal one does not.
	rows, qerr := s.db.Query(ctx, `
		SELECT i.intent_id, i.client_order_id, i.session_id, i.symbol,i.side, i.base_quantity,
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
		u := UnresolvedIntent{Operation: OpEntry}
		var side string
		var qty, stop, tp, ref string
		if err := rows.Scan(&u.IntentID, &u.ClientOrderID, &u.SessionID, &u.Symbol, &side, &qty, &stop, &tp,
			&ref, &u.CreatedUTC, &u.UnknownAck); err != nil {
			return out, err
		}
		if u.Symbol != market.ActiveSymbol() || u.SessionID == "" || u.SessionID != out.OpenSessionID {
			out.identityErr = fmt.Errorf("%w: unidentified recovery operation %s", ErrConfigInvalid, u.ClientOrderID)
			continue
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

	if err := s.recoverOperations(ctx, &out); err != nil {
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

	// The episode anchor and the settlement evidence are restored SEPARATELY
	// and are never reconstructed from a fill timestamp. A read failure, a
	// contradictory state or missing evidence all come back as UNKNOWN, which
	// blocks new entries without abandoning anything already open.
	ep, eerr := s.openEpisode(ctx)
	if eerr != nil {
		out.identityErr = fmt.Errorf("%w: unresolved episode identity: %v", ErrConfigInvalid, eerr)
	}
	if eerr == nil && ep == nil {
		// Legacy snapshots: a durable intent remains evidence even after its ACK
		// leaves the unresolved list. Never associate an arbitrary latest order.
		candidates, err := s.db.Query(ctx, `SELECT i.intent_id,i.client_order_id,i.session_id,i.symbol,i.created_at_utc
 FROM demo_entry_intents i
 WHERE NOT EXISTS (SELECT 1 FROM demo_position_episodes p WHERE p.intent_id=i.intent_id)
 AND NOT EXISTS(SELECT 1 FROM demo_order_events a WHERE a.client_order_id=i.client_order_id AND a.kind='ENTRY_ACK' AND a.status LIKE 'RESOLVED_ABSENT_NO_WIRE|%')
 LIMIT 2`)
		if err != nil {
			return out, err
		}
		for candidates.Next() {
			var c OpenEpisodeState
			if err := candidates.Scan(&c.IntentID, &c.ClientOrderID, &c.SessionID, &c.Symbol, &c.OpenedUTC); err != nil {
				candidates.Close()
				return out, err
			}
			out.missingEpisode = true
			if ep != nil || c.SessionID != out.OpenSessionID || c.Symbol != market.ActiveSymbol() {
				candidates.Close()
				return out, fmt.Errorf("%w: unresolved episode identity", ErrConfigInvalid)
			}
			c.EpisodeID = "episode-" + c.IntentID
			ep = &c
		}
		candidates.Close()
		if err := candidates.Err(); err != nil {
			return out, err
		}
	}
	if ep != nil && eerr == nil {
		i := &out.episodeIntent
		var qty, stop, take string
		err := s.db.QueryRow(ctx, `SELECT i.intent_id,i.client_order_id,i.session_id,i.symbol,i.side,i.base_quantity::text,i.reference_price::float8,i.stop_price::text,i.take_profit_price::text,i.created_at_utc
 FROM demo_entry_intents i WHERE i.intent_id=$1 AND i.session_id=$2 AND i.client_order_id=$3 AND i.symbol=$4`, ep.IntentID, ep.SessionID, ep.ClientOrderID, market.ActiveSymbol()).Scan(&i.IntentID, &i.ClientOrderID, &i.SessionID, &i.Symbol, &i.Side, &qty, &i.ReferencePx, &stop, &take, &i.CreatedUTC)
		if err != nil {
			return out, fmt.Errorf("%w: incomplete episode parent: %v", ErrConfigInvalid, err)
		}
		// The Demo order builder requires exact decimals, not just report mirrors.
		for _, v := range []struct {
			raw    string
			exact  *Dec
			mirror *float64
		}{
			{qty, &i.QtyExact, &i.BaseQty}, {stop, &i.StopExact, &i.StopPrice}, {take, &i.TakeProfitExact, &i.TakeProfit},
		} {
			d, e := ParseDec(trimNumeric(v.raw))
			if e != nil || d.Sign() <= 0 {
				return out, fmt.Errorf("%w: invalid recovered order terms", ErrConfigInvalid)
			}
			*v.exact = d
			*v.mirror = d.Float()
		}
		if ep.FirstProvenFillUTC.IsZero() {
			// A fill can already be durable while its anchor update is missing.
			var earliest *time.Time
			err = s.db.QueryRow(ctx, `SELECT min(f.filled_at_utc) FROM demo_fills f WHERE f.session_id=$1 AND f.symbol=$2 AND f.filled_at_utc >= $3
 AND (f.client_order_id=$4 OR (f.client_order_id IS NULL AND EXISTS(SELECT 1 FROM demo_order_events a WHERE a.kind='ENTRY_ACK' AND a.client_order_id=$4 AND a.venue_order_id=f.venue_order_id)))
 AND NOT EXISTS (SELECT 1 FROM demo_order_events a WHERE a.kind='ENTRY_ACK' AND a.client_order_id=$4 AND a.venue_order_id IS NOT NULL AND a.venue_order_id<>f.venue_order_id)
 AND NOT EXISTS (SELECT 1 FROM demo_position_episodes p WHERE p.intent_id=$5 AND p.venue_order_id IS NOT NULL AND p.venue_order_id<>f.venue_order_id)`, i.SessionID, i.Symbol, ep.OpenedUTC, i.ClientOrderID, i.IntentID).Scan(&earliest)
			if err != nil {
				return out, err
			}
			if earliest != nil {
				ep.FirstProvenFillUTC = earliest.UTC()
			}
		}
	}
	switch {
	case eerr != nil:
		out.Episode = EpisodeAnchor{Active: true, Known: false}
		out.EpisodeNote = eerr.Error()
	case ep == nil:
		out.Episode = EpisodeAnchor{Active: false, Known: true}
		out.EpisodeSettlementsKnown = true
		out.EpisodeNote = "no position episode is recorded open"

	default:
		out.Episode = EpisodeAnchor{
			Active:             true,
			Known:              !ep.FirstProvenFillUTC.IsZero() && ep.SettlementEvidenceKnown,
			EpisodeID:          ep.EpisodeID,
			FirstProvenFillUTC: ep.FirstProvenFillUTC,
			Symbol:             ep.Symbol,
		}
		out.EpisodeSettlementsEvidenced = ep.SettlementsEvidenced
		out.EpisodeSettlementsKnown = ep.SettlementEvidenceKnown
		out.EpisodeSchedule = ep.ScheduleUTC
		out.EpisodeClient = ep.ClientOrderID
		out.EpisodeSessionID = ep.SessionID
		out.EpisodeOpenedUTC = ep.OpenedUTC
		switch {
		case ep.FirstProvenFillUTC.IsZero():
			out.EpisodeNote = "episode " + ep.EpisodeID + " has no proven fill row, so its exposure is " +
				"unproven: reconcile first and admit nothing new. The clock is not re-anchored."
		case !ep.SettlementEvidenceKnown:
			out.EpisodeNote = "episode " + ep.EpisodeID + " has no restorable settlement evidence, so the " +
				"count is UNKNOWN: no new entry is admitted and the exposure keeps its protection."
		default:
			out.EpisodeNote = "episode " + ep.EpisodeID + " restored: anchor " +
				ep.FirstProvenFillUTC.Format(time.RFC3339) + ", settlements evidenced " +
				fmt.Sprint(ep.SettlementsEvidenced)
		}
	}
	return out, out.identityErr
}

// recoverOperations reads the NON-ENTRY operations whose latest recorded event
// is a submission or an UNKNOWN outcome, the active latches, and the protective
// ids already used. It writes nothing.
func (s *PGStore) recoverOperations(ctx context.Context, out *RecoveryState) error {
	rows, err := s.db.Query(ctx, `
		WITH latest AS (
			SELECT DISTINCT ON (e.client_order_id, split_part(e.kind, '_', 1))
			       e.client_order_id, split_part(e.kind, '_', 1) AS family, e.kind, e.intent_id, e.at_utc
			  FROM demo_order_events e
			 WHERE split_part(e.kind, '_', 1) IN ('EXIT', 'PROTECTION', 'CANCEL')
			 ORDER BY e.client_order_id, split_part(e.kind, '_', 1), e.event_id DESC)
		SELECT l.client_order_id, l.family, l.kind LIKE '%_UNKNOWN', l.at_utc,
		       COALESCE(i.intent_id, ''), COALESCE(i.session_id, ''), COALESCE(i.symbol,''),COALESCE(i.side, ''),
		       COALESCE(i.base_quantity::text, '0'), COALESCE(i.created_at_utc, l.at_utc)
		  FROM latest l
		  LEFT JOIN demo_entry_intents i ON i.intent_id = l.intent_id
		 WHERE l.kind LIKE '%_SUBMITTED' OR l.kind LIKE '%_ACK_UNKNOWN'
		 ORDER BY l.at_utc`)
	if err != nil {
		return translateReadError(err)
	}
	for rows.Next() {
		var u UnresolvedIntent
		var side, qty string
		if err := rows.Scan(&u.ClientOrderID, &u.Operation, &u.UnknownAck, &u.LatestAtUTC, &u.IntentID,
			&u.SessionID, &u.Symbol, &side, &qty, &u.CreatedUTC); err != nil {
			rows.Close()
			return err
		}
		if u.Symbol != market.ActiveSymbol() || u.SessionID == "" || u.SessionID != out.OpenSessionID {
			out.identityErr = fmt.Errorf("%w: unidentified recovery operation %s", ErrConfigInvalid, u.ClientOrderID)
			continue
		}
		u.Side = Side(side)
		if d, perr := ParseDec(trimNumeric(qty)); perr == nil {
			u.BaseQty = d.Float()
		}
		out.UnresolvedIntents = append(out.UnresolvedIntents, u)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	lrows, err := s.db.Query(ctx, `
		SELECT DISTINCT ON (client_order_id) client_order_id, COALESCE(status, ''), at_utc
		  FROM demo_order_events
		 WHERE kind = 'TERMINAL_LATCH'
		 ORDER BY client_order_id, event_id DESC`)
	if err != nil {
		return translateReadError(err)
	}
	for lrows.Next() {
		var op, state string
		var at time.Time
		if err := lrows.Scan(&op, &state, &at); err != nil {
			lrows.Close()
			return err
		}
		if fp, ok := strings.CutPrefix(state, "LATCHED|"); ok {
			out.Latches = append(out.Latches, RecoveredLatch{Op: op, Fingerprint: fp, AtUTC: at.UTC()})
		}
	}
	lrows.Close()
	if err := lrows.Err(); err != nil {
		return err
	}

	var latestIntent, entryClient string
	err = s.db.QueryRow(ctx, `
		SELECT i.intent_id, i.client_order_id
		  FROM demo_order_events e JOIN demo_entry_intents i ON i.intent_id = e.intent_id
		 ORDER BY e.event_id DESC LIMIT 1`).Scan(&latestIntent, &entryClient)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if err != nil {
		return translateReadError(err)
	}
	out.LatestIntentClientID = entryClient
	prows, err := s.db.Query(ctx, `
		SELECT DISTINCT client_order_id FROM demo_order_events
		 WHERE kind = 'PROTECTION_SUBMITTED' AND intent_id = $1`, latestIntent)
	if err != nil {
		return translateReadError(err)
	}
	defer prows.Close()
	for prows.Next() {
		var id string
		if err := prows.Scan(&id); err != nil {
			return err
		}
		out.ProtectionIDs = append(out.ProtectionIDs, id)
	}
	return prows.Err()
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
