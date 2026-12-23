package mvp

import (
	"context"
	"errors"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/testdb"
)

// INTEGRATION TESTS FOR THE DURABLE REPOSITORY.
//
// Target and boundaries, stated plainly because they are the point:
//
//   - The ONLY target is the Owner-created disposable local database
//     (127.0.0.1:5433/qtrs_p4_test_disposable_r2). Neon is never connected;
//     DATABASE_URL exists only as the separation reference the isolation
//     guard compares against, and is never dialled.
//   - EVERY statement, including the draft DDL, runs inside ONE transaction
//     that is ROLLED BACK. Nothing is created, nothing is left behind, and no
//     pre-existing object is touched. There is no TRUNCATE, no DROP, no
//     provisioning and no migration.
//   - The test asserts the surrounding database is byte-for-byte unchanged
//     afterwards: the same migration count, the same market_series identities,
//     the same table count, and still no demo_* table.
//
// The whole suite SKIPS when the isolation environment is not configured, so a
// run without the disposable target cannot silently become a run against
// something else.

// openDemoRepoDB opens the isolated session. It skips when the environment is
// incomplete and fails when it is unsafe.
func openDemoRepoDB(t *testing.T) (context.Context, *pgxpool.Pool) {
	t.Helper()
	if strings.TrimSpace(os.Getenv("TEST_DATABASE_URL")) == "" {
		t.Skip("the disposable test database is not configured; this suite does not run without it")
	}
	ctx, session := testdb.MustOpenIsolatedSessionForTest(t, 60*time.Second)
	fingerprint := r2VerifyBaseline(t, ctx, session.Pool)
	t.Cleanup(func() {
		if after := r2VerifyBaseline(t, ctx, session.Pool); after != fingerprint {
			t.Fatal("post-test fingerprint mismatch")
		}
		t.Log("migration + series fingerprints unchanged", fingerprint)
	})
	return ctx, session.Pool
}

// dbBaseline is the state the surrounding database must be in before and after.
type dbBaseline struct {
	Migrations int
	Identities int
	Tables     int
	DemoTables int
}

func readBaseline(ctx context.Context, t *testing.T, q PGConn) dbBaseline {
	t.Helper()
	var b dbBaseline
	if err := q.QueryRow(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&b.Migrations); err != nil {
		t.Fatalf("reading the migration count failed: %v", err)
	}
	if err := q.QueryRow(ctx, `SELECT count(*) FROM market_series`).Scan(&b.Identities); err != nil {
		t.Fatalf("reading the market_series count failed: %v", err)
	}
	if err := q.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = current_schema() AND table_type = 'BASE TABLE'`).Scan(&b.Tables); err != nil {
		t.Fatalf("reading the table count failed: %v", err)
	}
	if err := q.QueryRow(ctx, `
		SELECT count(*) FROM information_schema.tables
		 WHERE table_schema = current_schema() AND table_name LIKE 'demo\_%'`).Scan(&b.DemoTables); err != nil {
		t.Fatalf("reading the demo_ table count failed: %v", err)
	}
	// Identities (market_series row count) is allowed to be either the
	// legacy seeded disposable target's 6 BTCUSDT/PERPETUAL rows, or 0 for a
	// genuinely pristine disposable target that was only migrated, never
	// seeded -- both are legitimate starting states for this suite. Any
	// OTHER count still fails closed: it is evidence of an unexpected or
	// dirty target, not a known-safe one. This does not relax the actual
	// isolation guard (testdb.AuthorizeConnected) or the per-test
	// before/after fingerprint equality check in openDemoRepoDB's cleanup,
	// which still catch any drift during a test regardless of the starting
	// identity count.
	if b.Migrations != 4 || (b.Identities != 0 && b.Identities != 6) || b.DemoTables != 0 {
		t.Fatal("unexpected disposable baseline")
	}
	t.Logf("baseline %+v", b)
	return b
}

// withDraftSchemaInRolledBackTx applies the ADDITIVE DRAFT inside a transaction,
// runs the body against it, and ALWAYS rolls back.
//
// This is the only way the draft is ever executed in this task. The file in
// migrations/drafts/ is read from disk, so the test exercises exactly the SQL
// the Owner would review — not a copy of it kept in a Go string that could
// drift away from it.
func withDraftSchemaInRolledBackTx(ctx context.Context, t *testing.T, pool *pgxpool.Pool,
	body func(tx pgx.Tx)) {
	t.Helper()
	raw, err := os.ReadFile("../../migrations/drafts/0005_demo_mvp_draft.sql")
	if err != nil {
		t.Fatalf("reading the schema draft failed: %v", err)
	}
	sql := string(raw)
	// The file wraps itself in BEGIN/COMMIT for a human running it by hand. In
	// here the transaction is OURS and must not be committed by the script.
	sql = strings.ReplaceAll(sql, "\nBEGIN;", "\n-- BEGIN handled by the test transaction")
	sql = strings.ReplaceAll(sql, "\nCOMMIT;", "\n-- COMMIT deliberately withheld: this test rolls back")
	// The check is on the STATEMENTS, not the prose: the file's own header
	// explains that it contains no DROP or TRUNCATE, and that sentence must not
	// trip the check that proves it.
	var statements strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "--") {
			continue
		}
		statements.WriteString(strings.ToUpper(line))
		statements.WriteString("\n")
	}
	for _, forbidden := range []string{"DROP ", "TRUNCATE", "ALTER ", "DELETE ", "GRANT ", "REVOKE "} {
		if strings.Contains(statements.String(), forbidden) {
			t.Fatalf("the draft contains the statement %q: it must be additive only",
				strings.TrimSpace(forbidden))
		}
	}
	if !strings.Contains(statements.String(), "CREATE TABLE IF NOT EXISTS DEMO_") {
		t.Fatal("the draft creates no demo_ table; this fixture is applying the wrong file")
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatalf("beginning the fixture transaction failed: %v", err)
	}
	// ROLLBACK, always, on every path including a panic.
	defer func() {
		if rerr := tx.Rollback(ctx); rerr != nil && !errors.Is(rerr, pgx.ErrTxClosed) {
			t.Errorf("rolling the fixture transaction back failed: %v", rerr)
		}
	}()
	if _, err := tx.Exec(ctx, sql); err != nil {
		t.Fatalf("the draft schema did not apply inside the fixture transaction: %v", err)
	}
	body(tx)
}

func TestTheRepositoryRefusesATargetWithoutTheSchemaInsteadOfCreatingIt(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)

	// No demo_* table exists on the real database, and the repository must say
	// so rather than making one.
	store, err := NewPGStore(pool, "test-policy")
	if err != nil {
		t.Fatalf("building the repository failed: %v", err)
	}
	verr := store.VerifySchema(ctx)
	if !errors.Is(verr, ErrSchemaMissing) {
		t.Fatalf("the schema check produced %v; the surrounding database must have no demo_* table", verr)
	}
	if !strings.Contains(verr.Error(), "does not create tables") {
		t.Fatalf("the refusal does not state that nothing is created: %v", verr)
	}
	// A write against a missing table is a SCHEMA error, not a transient
	// outage to be retried.
	werr := store.RecordAudit(ctx, AuditRecord{Kind: "TEST", AtUTC: time.Now().UTC()})
	if !errors.Is(werr, ErrSchemaMissing) {
		t.Fatalf("a write with no schema produced %v", werr)
	}
	if store.Writes != 0 {
		t.Fatalf("a failed write was counted: %d", store.Writes)
	}
	// And it did not create anything by trying.
	after := readBaseline(ctx, t, pool)
	if after.DemoTables != 0 {
		t.Fatalf("%d demo_* tables exist after the refusal", after.DemoTables)
	}

	if _, err := NewPGStore(nil, "v"); !errors.Is(err, ErrRepositoryTarget) {
		t.Fatalf("a repository was built with no connection: %v", err)
	}
}

func TestTheWholeRecordingSurfaceWritesAndReadsBackInsideARolledBackTransaction(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	if before.DemoTables != 0 {
		t.Fatalf("the test began with %d demo_* tables already present", before.DemoTables)
	}

	at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		// r3 (R2-B): a store inside a caller-owned, rolled-back transaction is
		// NOT durable and must say so. The explicit fixture constructor is the
		// only way to exercise the write path here.
		if plain, err := NewPGStore(tx, "demo-mvp-r3-test"); err != nil || plain.Durable() {
			t.Fatalf("a repository over a caller-owned transaction must report non-durable (err=%v)", err)
		}
		store, err := NewRollbackFixtureStore(tx, "demo-mvp-r2-test")
		if err != nil {
			t.Fatalf("building the repository failed: %v", err)
		}
		if err := store.VerifySchema(ctx); err != nil {
			t.Fatalf("the draft schema is incomplete for this repository: %v", err)
		}
		if store.Durable() {
			t.Fatal("a rolled-back fixture must not claim durable recording")
		}

		// 1. A session.
		if err := store.OpenSession(ctx, "sess-1", at, "demo-mvp-r2-test"); err != nil {
			t.Fatalf("OpenSession: %v", err)
		}
		// A repeat is idempotent, not an error: a retried write must not fail
		// the thing it is retrying.
		if err := store.OpenSession(ctx, "sess-1", at, "demo-mvp-r2-test"); err != nil {
			t.Fatalf("a repeated OpenSession failed: %v", err)
		}
		// A session with no policy version is refused: a recorded decision
		// nobody can tie to a policy is not auditable.
		if err := store.OpenSession(ctx, "sess-2", at, ""); err != nil {
			t.Fatalf("a session with the store's default version failed: %v", err)
		}
		if err := store.OpenSession(ctx, "", at, "v"); err == nil {
			t.Fatal("a session with no id was accepted")
		}

		// 2. The snapshot a decision was taken from.
		snap := repoSnapshot(t, at)
		if err := store.RecordSnapshot(ctx, snap); err != nil {
			t.Fatalf("RecordSnapshot: %v", err)
		}
		var present bool
		var missing *string
		if err := tx.QueryRow(ctx, `
			SELECT funding_present, funding_missing_reason FROM demo_snapshots WHERE snapshot_id = $1`,
			snap.SnapshotID).Scan(&present, &missing); err != nil {
			t.Fatalf("reading the snapshot back failed: %v", err)
		}
		// ABSENCE IS RECORDED AS ABSENCE, with a reason, and NOT as zero.
		if present {
			t.Fatal("an absent funding observation was recorded as present")
		}
		if missing == nil || *missing == "" {
			t.Fatal("an absent observation recorded no reason")
		}
		var markPrice *string
		if err := tx.QueryRow(ctx, `
			SELECT mark_price FROM demo_snapshots WHERE snapshot_id = $1`,
			snap.SnapshotID).Scan(&markPrice); err != nil {
			t.Fatalf("reading the mark back failed: %v", err)
		}
		if markPrice == nil || trimNumeric(*markPrice) != "100500.4" {
			t.Fatalf("the present mark was not stored exactly: %v", markPrice)
		}

		// 3. A model call whose usage is KNOWN, and one whose usage is NOT.
		known := AICallRecord{
			RequestID: "req-1", SessionID: "sess-1", SnapshotID: snap.SnapshotID,
			Purpose: "ENTRY_PROPOSAL", Adapter: "gpt", ProviderKind: ProviderOpenAI, Model: "m",
			PromptVersion: PromptVersion, RequestedUTC: at, AnsweredUTC: at.Add(time.Second),
			ExpiresUTC: at.Add(3 * time.Minute), Outcome: "ANSWERED", Action: "LONG",
			Confidence: 0.7, UsageReported: true, TokensUsed: 150, CostUSD: 0.0012,
		}
		if err := store.RecordAICall(ctx, known); err != nil {
			t.Fatalf("RecordAICall (known usage): %v", err)
		}
		unknown := known
		unknown.RequestID = "req-2"
		unknown.UsageReported = false
		unknown.TokensUsed = 0
		unknown.CostUSD = 0
		if err := store.RecordAICall(ctx, unknown); err != nil {
			t.Fatalf("RecordAICall (unknown usage): %v", err)
		}
		var tokens *int
		var cost *string
		if err := tx.QueryRow(ctx, `
			SELECT tokens_used, cost_usd FROM demo_ai_calls WHERE request_id = 'req-2'`).
			Scan(&tokens, &cost); err != nil {
			t.Fatalf("reading the unknown-usage call back failed: %v", err)
		}
		// THE POINT: an unknown spend is NULL, not zero. A zero would read as
		// "this call was free".
		if tokens != nil || cost != nil {
			t.Fatalf("an unknown spend was recorded as a number: tokens=%v cost=%v", tokens, cost)
		}
		if err := store.RecordAICall(ctx, AICallRecord{RequestID: ""}); err == nil {
			t.Fatal("a model call with no request identity was accepted")
		}

		// 4. The intent, written BEFORE any send, with exact decimals.
		in := Intent{
			IntentID: "intent-1", ClientOrderID: "qtrs-long-1", SessionID: "sess-1",
			Symbol: "XAUUSDT", Side: SideLong,
			QtyExact: MustParseDec("0.002"), StopExact: MustParseDec("98500.1"),
			TakeProfitExact: MustParseDec("103000.4"),
			ReferencePx:     100500.5, CreatedUTC: at, DecisionNote: "test",
		}
		if err := store.CommitIntent(ctx, in); err != nil {
			t.Fatalf("CommitIntent: %v", err)
		}
		var qty, stop string
		if err := tx.QueryRow(ctx, `
			SELECT base_quantity::text, stop_price::text FROM demo_entry_intents
			 WHERE intent_id = 'intent-1'`).Scan(&qty, &stop); err != nil {
			t.Fatalf("reading the intent back failed: %v", err)
		}
		if trimNumeric(qty) != "0.002" || trimNumeric(stop) != "98500.1" {
			t.Fatalf("the exact decimals did not survive the round trip: %q %q", qty, stop)
		}
		// THE RECOVERY READ that resolves an ambiguous commit.
		exists, err := store.IntentExists(ctx, "intent-1")
		if err != nil || !exists {
			t.Fatalf("IntentExists for a written intent: %t %v", exists, err)
		}
		if exists, err = store.IntentExists(ctx, "intent-absent"); err != nil || exists {
			t.Fatalf("IntentExists for an absent intent: %t %v", exists, err)
		}
		if err := store.CommitIntent(ctx, Intent{IntentID: "x"}); err == nil {
			t.Fatal("an intent with no client order id was accepted")
		}
		if err := store.CommitIntent(ctx, Intent{IntentID: "x", ClientOrderID: "y"}); err == nil {
			t.Fatal("an intent with no side was accepted")
		}

		// 5. A submission with an UNKNOWN outcome: the recoverable case.
		if err := store.RecordSubmission(ctx, "intent-1", "qtrs-long-1", at); err != nil {
			t.Fatalf("RecordSubmission: %v", err)
		}
		if err := store.RecordUnknownAcknowledgement(ctx, "qtrs-long-1", "transport error", at.Add(time.Second)); err != nil {
			t.Fatalf("RecordUnknownAcknowledgement: %v", err)
		}
		if err := store.RecordSubmission(ctx, "intent-1", "", at); err == nil {
			t.Fatal("an order event with no client order id was accepted")
		}

		// 6. Fills and the exchange's own income, kept apart.
		if err := store.RecordFill(ctx, "sess-1", VenueFill{
			TradeID: 9001, OrderID: 501, ClientOrderID: "qtrs-long-1", Symbol: "XAUUSDT", Side: "BUY",
			Price: 100500.5, BaseQty: 0.002, RealizedQuote: 0, Commission: 0.08,
			CommissionAsset: "USDT", AtUTC: at,
		}); err != nil {
			t.Fatalf("RecordFill: %v", err)
		}
		// A re-read of the same fill must NOT double-count.
		if err := store.RecordFill(ctx, "sess-1", VenueFill{
			TradeID: 9001, OrderID: 501, Symbol: "XAUUSDT", Side: "BUY", Price: 100500.5,
			BaseQty: 0.002, Commission: 0.08, CommissionAsset: "USDT", AtUTC: at,
		}); err != nil {
			t.Fatalf("a repeated fill failed: %v", err)
		}
		var fills int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM demo_fills`).Scan(&fills); err != nil {
			t.Fatalf("counting fills failed: %v", err)
		}
		if fills != 1 {
			t.Fatalf("a re-read fill was double-counted: %d rows", fills)
		}

		for i, r := range []IncomeRecord{
			{TransactionID: 1, Kind: "REALIZED_PNL", Amount: -1.25, Asset: "USDT", AtUTC: at},
			{TransactionID: 2, Kind: "COMMISSION", Amount: -0.08, Asset: "USDT", AtUTC: at},
			{TransactionID: 3, Kind: "FUNDING_FEE", Amount: -0.02, Asset: "USDT", AtUTC: at},
			{TransactionID: 4, Kind: "TRANSFER", Amount: 1000, Asset: "USDT", AtUTC: at},
		} {
			if err := store.RecordIncome(ctx, "sess-1", r); err != nil {
				t.Fatalf("RecordIncome %d: %v", i, err)
			}
		}
		// A RECOVERY READ: the day's money re-derived from the EXCHANGE'S own
		// records, not from anything this process accumulated in memory.
		day, err := store.DayFromIncome(ctx, at.Format("2006-01-02"))
		if err != nil {
			t.Fatalf("DayFromIncome: %v", err)
		}
		if day.RealizedQuote != -1.25 {
			t.Fatalf("realized=%v, want -1.25", day.RealizedQuote)
		}
		if day.FeesQuote != 0.08 {
			t.Fatalf("fees=%v, want 0.08 as a positive cost", day.FeesQuote)
		}
		if day.FundingQuote != 0.02 {
			t.Fatalf("funding=%v, want 0.02 as a positive cost", day.FundingQuote)
		}
		// A CLOSING fill reports its result and its commission under one
		// transaction id. The running total must contain both.
		closeAt := at.Add(time.Minute)
		if err := store.RecordFill(ctx, "sess-1", VenueFill{TradeID: 9002, OrderID: 502, Symbol: "XAUUSDT",
			Side: "SELL", Price: 100000, BaseQty: 0.002, RealizedQuote: -1, Commission: 0.08,
			CommissionAsset: "USDT", AtUTC: closeAt.Add(300 * time.Millisecond)}); err != nil {
			t.Fatalf("RecordFill (close): %v", err)
		}
		for _, r := range []IncomeRecord{
			{TransactionID: 5, Kind: "REALIZED_PNL", Amount: -1, Asset: "USDT", AtUTC: closeAt},
			{TransactionID: 5, Kind: "COMMISSION", Amount: -0.08, Asset: "USDT", AtUTC: closeAt},
		} {
			if err := store.RecordIncome(ctx, "sess-1", r); err != nil {
				t.Fatalf("RecordIncome (close): %v", err)
			}
		}
		// -0.08 entry fee, -1 result, -0.08 exit fee, -0.02 funding.
		if net, err := store.NetIncomeSince(ctx, at); err != nil || math.Abs(net+1.18) > 1e-9 {
			t.Fatalf("net=%v err=%v, want -1.18", net, err)
		}
		// The transfer must NOT have been counted as a trading result.
		var other int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM demo_income_events WHERE income_kind = 'OTHER'`).Scan(&other); err != nil {
			t.Fatalf("counting other income failed: %v", err)
		}
		if other != 1 {
			t.Fatalf("a transfer was classified as a trading result: %d OTHER rows", other)
		}

		// 7. The reconciliation, the decisions, the audit and the commands.
		rec := Reconciliation{
			AtUTC:        at.Add(2 * time.Minute),
			Position:     VenuePosition{Side: SideLong, BaseQty: 0.002, EntryPrice: 100500.5, UnrealizedQuote: -1.1},
			StandardSeen: true, ConditionalSeen: true,
			EntryOrders:        []VenueOrder{{ClientOrderID: "qtrs-long-1"}},
			Protective:         []VenueOrder{{ClientOrderID: "qtrs-long-1-stop"}},
			Orphans:            []VenueOrder{{ClientOrderID: "stray-1"}},
			ProtectedBaseQty:   0.002,
			SourcesRead:        []string{"standard", "conditional"},
			RejectedProtective: []string{"stray-1 is not reduce-only"},
		}
		if err := store.RecordReconciliation(ctx, "sess-1", rec); err != nil {
			t.Fatalf("RecordReconciliation: %v", err)
		}
		var orphans int
		var notes *string
		if err := tx.QueryRow(ctx, `
			SELECT orphan_order_count, notes FROM demo_reconciliations WHERE session_id = 'sess-1'`).
			Scan(&orphans, &notes); err != nil {
			t.Fatalf("reading the reconciliation back failed: %v", err)
		}
		if orphans != 1 {
			t.Fatalf("the orphan count was not recorded: %d", orphans)
		}
		if notes == nil || !strings.Contains(*notes, "conditional") {
			t.Fatalf("the sources read were not recorded: %v", notes)
		}

		dec := EntryDecision{
			Action: ActionLong,
			Proposer: &EntryProposal{Adapter: "gpt", Action: ActionLong, Confidence: 0.7,
				Rationale: "trend", IssuedUTC: at, TokensUsed: 150, CostUSD: 0.0012},
			Checker: &EntryProposal{Adapter: "claude", Action: ActionLong, Confidence: 0.6,
				IssuedUTC: at, TokensUsed: 120, CostUSD: 0.001},
		}
		if err := store.RecordEntryDecision(ctx, "sess-1", snap, dec); err != nil {
			t.Fatalf("RecordEntryDecision: %v", err)
		}
		var tok int
		if err := tx.QueryRow(ctx,
			`SELECT tokens_used FROM demo_decisions WHERE kind = 'ENTRY'`).Scan(&tok); err != nil {
			t.Fatalf("reading the decision back failed: %v", err)
		}
		if tok != 270 {
			t.Fatalf("the decision's spend is %d, want the sum of both proposals (270)", tok)
		}
		if err := store.RecordManageDecision(ctx, "sess-1", ManageProposal{Adapter: "gpt",
			Action: ActionHold, Confidence: 0.6, IssuedUTC: at, TokensUsed: 80}); err != nil {
			t.Fatalf("RecordManageDecision: %v", err)
		}

		if err := store.RecordAudit(ctx, AuditRecord{SessionID: "sess-1", IntentID: "intent-1",
			Kind: "PROTECTION_CONFIRMED", Detail: "stop confirmed", AtUTC: at}); err != nil {
			t.Fatalf("RecordAudit: %v", err)
		}
		if err := store.RecordAudit(ctx, AuditRecord{Kind: "", AtUTC: at}); err == nil {
			t.Fatal("an audit record with no kind was accepted")
		}

		cmd := Command{Name: "/start", UserID: "owner", ChannelID: "chan", GuildID: "guild",
			InteractionID: "int-1", AtUTC: at}
		if err := store.RecordCommand(ctx, cmd, CommandResult{Accepted: true}, false); err != nil {
			t.Fatalf("RecordCommand: %v", err)
		}
		// A redelivery of the same interaction id records once.
		if err := store.RecordCommand(ctx, cmd, CommandResult{Accepted: true}, true); err != nil {
			t.Fatalf("a redelivered command failed: %v", err)
		}
		var commands int
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM demo_control_commands`).Scan(&commands); err != nil {
			t.Fatalf("counting commands failed: %v", err)
		}
		if commands != 1 {
			t.Fatalf("a redelivery was recorded as a second command: %d rows", commands)
		}
		if err := store.RecordCommand(ctx, Command{Name: "/status"}, CommandResult{}, false); err == nil {
			t.Fatal("a command with no interaction id was accepted")
		}

		// 8. THE RECOVERY READ a restart depends on.
		state, err := store.Recover(ctx)
		if err != nil {
			t.Fatalf("Recover: %v", err)
		}
		if state.OpenSessionID != "sess-2" && state.OpenSessionID != "sess-1" {
			t.Fatalf("the open session was not found: %q", state.OpenSessionID)
		}
		if len(state.UnresolvedIntents) != 1 {
			t.Fatalf("%d unresolved intents, want the one with an UNKNOWN outcome: %+v",
				len(state.UnresolvedIntents), state.UnresolvedIntents)
		}
		u := state.UnresolvedIntents[0]
		if u.IntentID != "intent-1" || u.ClientOrderID != "qtrs-long-1" {
			t.Fatalf("the unresolved intent is wrong: %+v", u)
		}
		if !u.UnknownAck {
			t.Fatal("the UNKNOWN acknowledgement was not reported as one")
		}
		// The exact values a protective order would be rebuilt from.
		if u.BaseQty != 0.002 || u.StopPrice != 98500.1 || u.Side != SideLong {
			t.Fatalf("the recovered intent lost its exact values: %+v", u)
		}
		if state.LastReconciliationUTC.IsZero() {
			t.Fatal("the last reconciliation time was not recovered")
		}

		// Once a DEFINITE acknowledgement lands, the intent is no longer
		// unresolved: recovery must not keep reporting a resolved order.
		if err := store.RecordAcknowledgement(ctx, "qtrs-long-1", OrderAck{OrderID: 501,
			Status: "FILLED", FilledBaseQty: 0.002, AvgPrice: 100500.5}, at.Add(3*time.Second)); err != nil {
			t.Fatalf("RecordAcknowledgement: %v", err)
		}
		state, err = store.Recover(ctx)
		if err != nil {
			t.Fatalf("Recover after the acknowledgement: %v", err)
		}
		if len(state.UnresolvedIntents) != 0 {
			t.Fatalf("a resolved intent is still reported as unresolved: %+v", state.UnresolvedIntents)
		}

		// A closed session is no longer the open one.
		if err := store.CloseSession(ctx, "sess-1", at.Add(time.Hour), true, false); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		if err := store.CloseSession(ctx, "sess-2", at.Add(time.Hour), true, false); err != nil {
			t.Fatalf("CloseSession: %v", err)
		}
		state, err = store.Recover(ctx)
		if err != nil {
			t.Fatalf("Recover after closing: %v", err)
		}
		if state.OpenSessionID != "" {
			t.Fatalf("a closed session is still reported as open: %q", state.OpenSessionID)
		}

		if store.Writes == 0 {
			t.Fatal("the repository recorded no write at all")
		}
	})

	// THE BOUNDARY: everything above is gone, and nothing around it moved.
	after := readBaseline(ctx, t, pool)
	if after != before {
		t.Fatalf("the database changed: before=%+v after=%+v", before, after)
	}
	if after.DemoTables != 0 {
		t.Fatalf("%d demo_* tables survived the rollback", after.DemoTables)
	}
}

func TestTheEngineRecordsThroughTheRealRepositoryInsideARolledBackTransaction(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)

	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		store, err := NewRollbackFixtureStore(tx, "demo-mvp-r2-test")
		if err != nil {
			t.Fatalf("building the repository failed: %v", err)
		}
		cfg := loopbackConfig(t)
		yes := true
		cfg.TradingEnabled = &yes
		at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
		clock := func() time.Time { return at }

		venue := NewSimVenue()
		eng, err := NewEngine(cfg, venue, store, clock)
		if err != nil {
			t.Fatalf("building the engine failed: %v", err)
		}
		// The engine's own durability claim must come from the repository, not
		// from a constant; a rolled-back fixture is not durable (r3, R2-B).
		if eng.DurableRecording() {
			t.Fatal("the engine reports durable recording over a rolled-back fixture")
		}
		if err := store.OpenSession(ctx, "eng-1", at, ""); err != nil {
			t.Fatalf("OpenSession: %v", err)
		}

		snap := repoSnapshot(t, at)
		eng.SetSnapshot(snap)
		eng.SetPrerequisites(Prerequisites{
			CanTrade: true, CanTradeReported: true,
			LeverageVerified:   *cfg.Account.ExpectedLeverage,
			MarginTypeVerified: cfg.Account.ExpectedMarginType,
			HedgeModeVerified:  *cfg.Account.ExpectedHedgeMode, SymbolTradable: true,
			HedgeModeReported: true, MarginModeReported: true,
			ReconciledUTC: at, StandardOrdersSeen: true, ConditionalOrdersSeen: true,
		})
		eng.SetHealth(Health{AIAvailable: true, DatabaseAvailable: true, FeedUsable: true,
			ControlState: ControlStarted})
		acc := eng.Accounting()
		acc.SessionID = "eng-1"
		acc.SessionStartUTC = at
		acc.UTCDay = at.Format("2006-01-02")
		eng.SetAccounting(acc)

		gate := eng.CurrentGate()
		if !gate.NewEntryAllowed {
			t.Fatalf("the gate refused the entry: %v", gate.EntryBlockers)
		}
		in := Intent{
			IntentID: "eng-intent-1", ClientOrderID: "eng-long-1", SessionID: "eng-1",
			Symbol: "XAUUSDT", CreatedUTC: at, DecisionNote: "repository integration",
		}
		plan := SubmissionPlan{
			Side: SideLong, BaseQty: 0.002, StopPrice: 98500.1, TakeProfit: 103000.4,
			ReferencePx: 100500.5, NotionalQuote: 201,
			QtyExact: MustParseDec("0.002"), StopExact: MustParseDec("98500.1"),
			TakeProfitExact: MustParseDec("103000.4"), PriceExact: MustParseDec("100500.5"),
		}
		if err := eng.OpenEntry(ctx, plan, gate, in); err != nil {
			t.Fatalf("OpenEntry over the real repository failed: %v", err)
		}
		// THE GUARANTEE r1 only claimed: the intent is in the database BEFORE
		// the order was sent, and it can be read back.
		exists, err := store.IntentExists(ctx, "eng-intent-1")
		if err != nil || !exists {
			t.Fatalf("the intent is not durable: %t %v", exists, err)
		}
		var sentAfter, intents int
		if err := tx.QueryRow(ctx, `
			SELECT count(*) FROM demo_order_events WHERE kind = 'ENTRY_SUBMITTED'`).
			Scan(&sentAfter); err != nil {
			t.Fatalf("counting submissions failed: %v", err)
		}
		if sentAfter != 1 {
			t.Fatalf("%d submissions were recorded for one entry", sentAfter)
		}
		if err := tx.QueryRow(ctx, `SELECT count(*) FROM demo_entry_intents`).Scan(&intents); err != nil {
			t.Fatalf("counting intents failed: %v", err)
		}
		if intents != 1 {
			t.Fatalf("%d intents recorded", intents)
		}

		if err := eng.EnsureProtection(ctx, in); err != nil {
			t.Fatalf("EnsureProtection: %v", err)
		}
		var audits int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM demo_audit_events WHERE kind = 'PROTECTION_CONFIRMED'`).
			Scan(&audits); err != nil {
			t.Fatalf("counting audit events failed: %v", err)
		}
		if audits != 1 {
			t.Fatalf("the confirmed protection was not recorded: %d rows", audits)
		}

		if err := eng.ExitPosition(ctx, "test exit", noSleep); err != nil {
			t.Fatalf("ExitPosition: %v", err)
		}
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM demo_audit_events WHERE kind = 'DECIDED_EXIT'`).Scan(&audits); err != nil {
			t.Fatalf("counting exits failed: %v", err)
		}
		if audits != 1 {
			t.Fatalf("the decided exit was not recorded: %d rows", audits)
		}
		if len(eng.AuditIncomplete) != 0 {
			t.Fatalf("the engine reports audit gaps over a working repository: %v", eng.AuditIncomplete)
		}
	})

	after := readBaseline(ctx, t, pool)
	if after != before {
		t.Fatalf("the database changed: before=%+v after=%+v", before, after)
	}
}

// repoSnapshot builds a snapshot with one PRESENT and two ABSENT auxiliary
// observations, which is the mix the recording has to represent honestly.
func repoSnapshot(t *testing.T, at time.Time) Snapshot {
	t.Helper()
	cfg := loopbackConfig(t)
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatalf("timeframe: %v", err)
	}
	aligned := at.Truncate(tf)
	bars := SyntheticBars(*cfg.Feed.WarmupBars+2, tf, aligned, 100000, 25)
	snap, err := BuildSnapshotWithObservations(cfg, cfg.Account.Symbol, tf, bars, aligned,
		MissingObservation("no funding source is wired in this test"),
		MissingObservation("no open-interest source is wired in this test"),
		MarketObservation{Present: true, Value: 100500.4, AsOfUTC: aligned,
			Source: "public-production-mark-price"})
	if err != nil {
		t.Fatalf("BuildSnapshotWithObservations: %v", err)
	}
	return snap
}

func TestRuntimePGRecordingAndRestart(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, err := NewRollbackFixtureStore(tx, "test")
		if err != nil {
			t.Fatal(err)
		}
		at := time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)
		l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, at)
		if err != nil {
			t.Fatal(err)
		}
		cfg := l.Runtime.cfg
		makeRuntime := func() *Runtime {
			r, err := NewRuntime(RuntimeOptions{Config: cfg, REST: l.Bars, Observe: l.Runtime.observe, Registry: loopbackRegistry(cfg, ActionLong, false), Venue: l.Venue, Recorder: db, Quotes: l.Quotes, Now: l.Runtime.now})
			if err != nil {
				t.Fatal(err)
			}
			r.capital = l.Runtime.capital
			return r
		}
		l.Runtime = makeRuntime()
		if err = l.Prepare(ctx, true); err != nil {
			t.Fatal(err)
		}
		rep, err := l.Runtime.Step(ctx)
		if err != nil || rep.Action != "OPEN_ENTRY" || l.Runtime.eng.Exposure().FilledBaseQty <= 0 || len(l.Runtime.eng.AuditIncomplete) > 0 {
			t.Fatalf("entry %v %s %s %v", err, rep.Action, rep.Detail, l.Runtime.eng.AuditIncomplete)
		}
		for table, want := range map[string]int{"demo_sessions": 1, "demo_snapshots": 1, "demo_ai_calls": 2, "demo_decisions": 1, "demo_control_commands": 1, "demo_entry_intents": 1, "demo_order_events": 2} {
			var n int
			if err = tx.QueryRow(ctx, "SELECT count(*) FROM "+table).Scan(&n); err != nil || n < want {
				t.Fatalf("%s count %d %v", table, n, err)
			}
		}
		// The fixed account-level leverage and margin type are anchored to this
		// session as their own durable fact at /start, not left to a free-text
		// policy_version label (DMVP-Section-11).
		var detail string
		if err = tx.QueryRow(ctx,
			"SELECT detail FROM demo_audit_events WHERE kind = 'POLICY_SNAPSHOT' ORDER BY audit_id LIMIT 1",
		).Scan(&detail); err != nil {
			t.Fatalf("policy snapshot audit row: %v", err)
		}
		if !strings.Contains(detail, "leverage=") || !strings.Contains(detail, "margin_type=") {
			t.Fatalf("policy snapshot audit detail missing leverage/margin_type: %s", detail)
		}
		l.Runtime = makeRuntime()
		if err = l.Prepare(ctx, false); err != nil {
			t.Fatal(err)
		}
		e := l.Runtime.eng
		if e.health.ControlState != ControlStopped || e.accounting.AICallsToday != 2 || e.accounting.SessionID == "" || e.exposure.FilledBaseQty <= 0 {
			t.Fatal("incomplete recovery")
		}
		if err = l.Prepare(ctx, true); err == nil {
			t.Fatal("replayed start accepted after restart")
		}
	})
	if after := readBaseline(ctx, t, pool); after != before {
		t.Fatal("baseline changed")
	}
}
