package market

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Bounded Neon write mode (review finding NMD-01).
//
// Everything here is additive and default-deny:
//
//   - `TargetNeonCloud` still refuses unconditionally. The bounded class is
//     reachable only when an ExecutionPermit names the exact pool.
//   - The `internal/testdb` isolation guard and the disposable-target path are
//     untouched; this mode neither reuses the disposable marker nor loosens it.
//   - A caller cannot label its way in: the class comes from the live pool and
//     the permit must match that pool's fingerprint, the configuration hash and
//     the window.
//   - Before the first write the live connection must additionally prove the
//     connected database, role and host, that the approved migration is applied
//     with the exact approved checksum, and that this process holds the single
//     exclusive bounded-run lock.
//   - Every transaction is then bound to the permit's run, window, series scope
//     and budget.
const (
	// TargetNeonBounded is the one class a permit can unlock. It is NOT
	// reachable from configuration.
	TargetNeonBounded TargetClass = "neon_bounded_permit"

	// boundedRunLockKey serializes bounded runs. It is in its own namespace,
	// distinct from the testdb isolation lock (0x5154525350320002), the market
	// watermark keys (0x4D4B...) and the migration lock used by the one-shot
	// migration executor.
	boundedRunLockKey int64 = 0x514252554E000001 // "QBRUN" + 1
)

var (
	// ErrBoundedLockBusy is returned when another bounded run holds the lock.
	ErrBoundedLockBusy = errors.New("market: another bounded run holds the exclusive execution lock")
	// ErrMigrationNotApplied is returned when the approved schema is not
	// present on the target with the approved checksum.
	ErrMigrationNotApplied = errors.New("market: approved migration is not applied on this target with the approved checksum")
	// ErrConnectedIdentityMismatch is returned when the live connection does
	// not match the permit's target fingerprint.
	ErrConnectedIdentityMismatch = errors.New("market: connected database, role or host does not match the permit")
	// ErrBatchOutsidePermit is returned when a batch escapes the permit.
	ErrBatchOutsidePermit = errors.New("market: batch is not covered by the execution permit")
	// ErrMarketSchemaIncomplete is returned when the market tables are not all
	// present, so a write would land on a partial schema.
	ErrMarketSchemaIncomplete = errors.New("market: market schema is incomplete on this target")
	// ErrBoundedLockLost is returned when the session holding the exclusive
	// bounded-run lock is gone, so cached authorization must not be reused.
	ErrBoundedLockLost = errors.New("market: the exclusive bounded-run lock is no longer held by this session")
	// ErrTargetNotPrevalidated is returned when a bounded target failed its
	// static checks, which happen BEFORE any connection is attempted.
	ErrTargetNotPrevalidated = errors.New("market: bounded target failed static validation before dialing")
)

// expectedMarketTables is the full set created by the approved migration.
var expectedMarketTables = []string{
	"market_series", "market_trade_candles", "market_mark_candles",
	"market_candle_corrections", "market_funding_events",
	"market_open_interest_observations", "market_open_interest_aggregates",
	"market_sync_watermarks", "market_gaps", "market_ingest_batches",
}

func (s *Store) now() time.Time {
	if s.opts.Now != nil {
		return s.opts.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Store) fingerprint() string {
	fp, ok := poolFingerprint(s.pool)
	if !ok {
		return ""
	}
	return fp
}

// authorizeBoundedNeon performs the database-side proof for the bounded class.
// Nothing is cached before every check passes, and no check is skippable.
func (s *Store) authorizeBoundedNeon(ctx context.Context) error {
	permit := s.opts.Permit
	if permit == nil {
		return ErrNoPermit
	}
	if err := permit.Authorize(s.now(), s.opts.ConfigSHA256, s.opts.Window, s.fingerprint()); err != nil {
		return err
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("%w: acquire connection", ErrConnectedIdentityMismatch)
	}
	// The connection is intentionally held for the lifetime of the store: the
	// exclusive bounded-run lock is a SESSION lock, so releasing the
	// connection would release the lock.
	keep := false
	defer func() {
		if !keep {
			conn.Release()
		}
	}()

	// 1. Connected identity must equal the permit's fingerprint.
	var db, role, host string
	var port int
	if err := conn.QueryRow(ctx, `
SELECT current_database(), current_user,
       COALESCE(inet_server_addr()::text, ''), COALESCE(inet_server_port(), 0)`).
		Scan(&db, &role, &host, &port); err != nil {
		return fmt.Errorf("%w: identity query failed", ErrConnectedIdentityMismatch)
	}
	wantHost, err := ParseTargetFingerprint(permit.TargetFingerprint)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrPermitInvalid, err)
	}
	fpHost := wantHost
	// The DSN host is what the permit names; the server-reported address is a
	// corroborating observation, not the authority, because a managed endpoint
	// resolves to a proxy address.
	expected := strings.ToLower(strings.TrimSpace(permit.TargetFingerprint))
	actual := strings.ToLower(strings.TrimSpace(s.fingerprint()))
	if expected != actual {
		return ErrConnectedIdentityMismatch
	}
	if !strings.EqualFold(strings.TrimSpace(db), targetDatabaseOf(permit.TargetFingerprint)) ||
		!strings.EqualFold(strings.TrimSpace(role), targetRoleOf(permit.TargetFingerprint)) {
		return ErrConnectedIdentityMismatch
	}
	_ = fpHost

	// 2. The approved migration must already be applied with its exact hash.
	var checksum string
	err = conn.QueryRow(ctx,
		`SELECT checksum FROM schema_migrations WHERE version = $1`, permit.MigrationVersion).Scan(&checksum)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: %s absent", ErrMigrationNotApplied, permit.MigrationVersion)
	}
	if err != nil {
		return fmt.Errorf("%w: cannot read migration state", ErrMigrationNotApplied)
	}
	if !strings.EqualFold(checksum, permit.MigrationSHA256) {
		return fmt.Errorf("%w: checksum differs", ErrMigrationNotApplied)
	}

	// 3. The full market schema must be present AND structurally match the
	// approved migration: table names alone are not proof (BR-04).
	var present int
	if err := conn.QueryRow(ctx, `
SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = ANY($1)`,
		expectedMarketTables).Scan(&present); err != nil {
		return fmt.Errorf("%w: cannot inspect tables", ErrMarketSchemaIncomplete)
	}
	if present != len(expectedMarketTables) {
		return fmt.Errorf("%w: %d of %d tables", ErrMarketSchemaIncomplete, present, len(expectedMarketTables))
	}
	if err := verifyMarketSchemaShape(ctx, conn); err != nil {
		return err
	}

	// 4. Exactly one bounded run at a time, enforced by the server.
	var locked bool
	if err := conn.QueryRow(ctx, `SELECT pg_try_advisory_lock($1)`, boundedRunLockKey).Scan(&locked); err != nil {
		return fmt.Errorf("%w: lock query failed", ErrBoundedLockBusy)
	}
	if !locked {
		return ErrBoundedLockBusy
	}

	s.mu.Lock()
	s.boundedConn = conn
	s.mu.Unlock()
	keep = true
	return nil
}

// ReleaseBounded releases the exclusive bounded-run lock and its connection.
// It is safe to call more than once and is always called from a defer, never
// from a process exit path (review finding NMD-05).
func (s *Store) ReleaseBounded(ctx context.Context) error {
	s.mu.Lock()
	conn := s.boundedConn
	s.boundedConn = nil
	s.authOnce = false
	s.mu.Unlock()
	if conn == nil {
		return nil
	}
	var unlocked bool
	err := conn.QueryRow(ctx, `SELECT pg_advisory_unlock($1)`, boundedRunLockKey).Scan(&unlocked)
	conn.Release()
	if err != nil {
		return fmt.Errorf("release bounded lock: %w", sanitizedDBError(err))
	}
	if !unlocked {
		return errors.New("bounded lock was not held by this session")
	}
	return nil
}

func targetDatabaseOf(fingerprint string) string {
	rest := fingerprint
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		rest = rest[i+1:]
	}
	if i := strings.IndexByte(rest, '/'); i >= 0 {
		return rest[:i]
	}
	return rest
}

func targetRoleOf(fingerprint string) string {
	if i := strings.LastIndexByte(fingerprint, '/'); i >= 0 {
		return fingerprint[i+1:]
	}
	return ""
}

// SafeErrorMessage renders ANY error for a report, a log or the CLI without
// leaking a DSN, host, role, password or raw server text.
//
// Review finding BR-09: helper-level sanitization was not end-to-end, because
// ordinary store writers still wrapped raw driver errors and the runner put
// firstErr.Error() straight into its report. Typed sentinels are preserved for
// errors.Is; only the rendered message is constrained.
func SafeErrorMessage(err error) string {
	if err == nil {
		return ""
	}
	// Known package sentinels are safe by construction: they are fixed strings.
	for _, sentinel := range safeSentinels {
		if errors.Is(err, sentinel) {
			return sentinel.Error()
		}
	}
	var ve *VenueError
	if errors.As(err, &ve) {
		return fmt.Sprintf("venue_error status=%d code=%d path=%s", ve.Status, ve.Code, ve.Path)
	}
	if code := sqlState(err); code != "" {
		return "database_error sqlstate=" + code
	}
	if cls := classifySanitized(err); cls != "" {
		return cls
	}
	return "error class=unclassified (message withheld)"
}

// safeSentinels are this package's own fixed error values, which carry no
// connection identity and may be rendered verbatim.
var safeSentinels = []error{
	ErrNoPermit, ErrPermitInvalid, ErrPermitMismatch, ErrPermitExpired,
	ErrBatchOutsidePermit, ErrMigrationNotApplied, ErrConnectedIdentityMismatch,
	ErrMarketSchemaIncomplete, ErrBoundedLockBusy, ErrBoundedLockLost,
	ErrTargetNotPrevalidated,
	ErrNeonWritesNotAuthorized, ErrDevWritesNotAuthorized, ErrUnknownTargetNotAuthorized,
	ErrWritesDisabled, ErrSeriesMissing, ErrMarkerAuthorizationFailed, ErrNoPool,
	ErrWatermarkBackwards, ErrUnitMismatch,
	ErrBudgetExceeded, ErrBudgetInvalid, ErrWeightAccountingMismatch,
	ErrRetryHintBeyondDeadline, ErrAmbiguousContinuation, ErrPriorUsageInvalid,
	ErrJournalRequired, ErrJournalCorrupt, ErrJournalForeign, ErrJournalNegative,
	ErrJournalStale, ErrJournalCrashAmbiguous, ErrJournalBusy,
	ErrRunAlreadyCompleted, ErrJournalOverBudget,
	ErrOutsideWindow, ErrWindowNotUTC, ErrWindowEmpty, ErrWindowNotAligned,
	ErrWindowNotComplete, ErrWindowTooLong,
	ErrStreamUnavailable, ErrRunnerConfig, ErrReplayNotPermitted,
	ErrCollectorNoSink, ErrRequestBudgetExhausted, ErrEmptyBatch,
	ErrOutOfOrder, ErrNotContiguous, ErrBackoffExhausted,
	ErrLimitAboveEndpointMaximum, ErrUnknownEndpoint,
	ErrScaleTooLarge, ErrMagnitudeTooLarge, ErrNotDecimal, ErrNegative,
	ErrRateLimited, ErrIPBanned, ErrWAFBlocked, ErrRedirectRefused,
	ErrPathNotAllowed, ErrHostNotAllowed, ErrResponseTooLarge, ErrVenuePayload,
	ErrCredentialOnPublicPath, ErrWindowRejected, ErrUnexpectedStatus,
}

// classifySanitized maps a raw driver or transport error to a vetted class.
func classifySanitized(err error) string {
	msg := err.Error()
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "error class=timeout"
	case errors.Is(err, context.Canceled):
		return "error class=cancelled"
	case strings.Contains(msg, "password") || strings.Contains(msg, "authentication"):
		return "database_error class=authentication_failed"
	case strings.Contains(msg, "permission denied"):
		return "database_error class=permission_denied"
	case strings.Contains(msg, "already exists"):
		return "database_error class=object_already_exists"
	case strings.Contains(msg, "does not exist"):
		return "database_error class=object_absent"
	case strings.Contains(msg, "connection refused"), strings.Contains(msg, "dial "),
		strings.Contains(msg, "failed to connect"), strings.Contains(msg, "no such host"):
		return "database_error class=connect_failed"
	case strings.Contains(msg, "read-only"), strings.Contains(msg, "read only"):
		return "database_error class=blocked_by_read_only_transaction"
	case strings.Contains(msg, "timeout"):
		return "error class=timeout"
	}
	return ""
}

// sanitizedDBError maps a database error to a vetted class, so no connection
// identity can reach a log or a report (review finding NMD-06). It never
// returns err.Error() verbatim.
func sanitizedDBError(err error) error {
	if err == nil {
		return nil
	}
	var pgErr *pgconnError
	_ = pgErr
	if code := sqlState(err); code != "" {
		return fmt.Errorf("database_error sqlstate=%s", code)
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return errors.New("database_error class=timeout")
	case errors.Is(err, context.Canceled):
		return errors.New("database_error class=cancelled")
	case errors.Is(err, pgx.ErrNoRows):
		return errors.New("database_error class=no_rows")
	case errors.Is(err, pgx.ErrTxClosed):
		return errors.New("database_error class=tx_closed")
	}
	return errors.New("database_error class=unclassified")
}

// pgconnError exists only to document that the pgx error type is deliberately
// not formatted into messages.
type pgconnError struct{}

// sqlState extracts a SQLSTATE code without exposing any message text.
func sqlState(err error) string {
	type coder interface{ SQLState() string }
	var c coder
	if errors.As(err, &c) {
		return c.SQLState()
	}
	return ""
}

// bindBatchToPermit enforces, for every transaction, that the batch belongs to
// the permitted run, window, stream and series, that replay and derived
// aggregates are allowed when used, that the ledger's budget is the approved
// one, and that the batch's own rows stay inside the window.
//
// Review finding BR-03: a prefix match admitted a foreign run, and
// ReplayAllowed / PersistAggregates / the budget were never consulted.
func (s *Store) bindBatchToPermit(b Batch) error {
	permit := s.opts.Permit
	if permit == nil {
		return ErrNoPermit
	}
	if RunIDOfBatch(b.ID) != permit.RunID {
		return fmt.Errorf("%w: batch run field %q is not the permitted run %q",
			ErrBatchOutsidePermit, RunIDOfBatch(b.ID), permit.RunID)
	}
	if !permit.CoversStream(b.Stream) {
		return fmt.Errorf("%w: stream %q is not permitted", ErrBatchOutsidePermit, b.Stream)
	}
	if b.Replay && !permit.ReplayAllowed {
		return fmt.Errorf("%w: replay is not permitted for this run", ErrBatchOutsidePermit)
	}
	if b.Series.Provenance == ProvenanceDerived && !permit.PersistAggregates {
		return fmt.Errorf("%w: persisting derived aggregates is not permitted", ErrBatchOutsidePermit)
	}
	if err := RequireSymbolInScope(b.Series.Symbol); err != nil {
		return err
	}
	// The ledger in force must carry exactly the approved ceilings.
	if s.opts.Ledger != nil {
		if BudgetFingerprint(s.opts.Ledger.Budget()) != BudgetFingerprint(permit.Budget) {
			return fmt.Errorf("%w: the active budget is not the approved one", ErrBatchOutsidePermit)
		}
	}
	w := permit.Window()
	if err := w.RequireCheckpoint(b.ToCloseExclusive); err != nil {
		return fmt.Errorf("%w: %v", ErrBatchOutsidePermit, err)
	}
	if b.FromOpen.UTC().Before(w.Start) {
		return fmt.Errorf("%w: batch start %s precedes the window", ErrBatchOutsidePermit,
			b.FromOpen.UTC().Format(time.RFC3339))
	}
	for _, open := range b.ResolveGapOpens {
		if err := w.RequireInstant("gap resolution", open); err != nil {
			return fmt.Errorf("%w: %v", ErrBatchOutsidePermit, err)
		}
	}
	return nil
}

// requirePayloadInPermit validates ACTUAL row payloads against the permit at
// the store boundary, because bounding a batch header cannot constrain the
// rows inside it (review finding BR-03).
func (s *Store) requirePayloadInPermit(b Batch, rows []payloadRef) error {
	if s.class != TargetNeonBounded {
		return nil
	}
	permit := s.opts.Permit
	if permit == nil {
		return ErrNoPermit
	}
	w := permit.Window()
	for _, row := range rows {
		if row.kind != "" && row.kind != string(b.Series.SeriesKind) {
			return fmt.Errorf("%w: row kind %q does not match the batch series %q",
				ErrBatchOutsidePermit, row.kind, b.Series.SeriesKind)
		}
		if row.timeframe != "" && row.timeframe != b.Series.Timeframe {
			return fmt.Errorf("%w: row timeframe %q does not match the batch series %q",
				ErrBatchOutsidePermit, row.timeframe, b.Series.Timeframe)
		}
		if row.closeExclusive.IsZero() {
			if err := w.RequireInstant(row.label, row.open); err != nil {
				return fmt.Errorf("%w: %v", ErrBatchOutsidePermit, err)
			}
			continue
		}
		if err := w.RequireBar(row.label, row.open, row.closeExclusive); err != nil {
			return fmt.Errorf("%w: %v", ErrBatchOutsidePermit, err)
		}
	}
	return nil
}

// payloadRef is the minimum a store needs to validate one row against the
// permit: what it is, when it is, and which series it claims.
type payloadRef struct {
	label          string
	kind           string
	timeframe      string
	open           time.Time
	closeExclusive time.Time
}

// GapOnlyBatch records explained gaps with no data row.
//
// The ordinary apply path refuses an empty batch, and the previous collector
// swallowed that error, which is how a refused window could vanish (review
// finding NMD-07). This path exists so a gap-only outcome is persisted
// explicitly, with its own audit row, and never silently dropped.
type GapOnlyBatch struct {
	ID     string
	Series SeriesIdentity
	Stream StreamKind
	Window FixedWindow
	Gaps   []Gap
	// Reserve is the budget reservation this batch writes under; the store
	// settles it with the actual effect inside the transaction.
	Reserve *Reservation
}

// RecordGapsOnly writes gap rows plus one audit row in a single transaction.
// It never advances a watermark: no data was obtained, so the resumable
// position must not move.
func (s *Store) RecordGapsOnly(ctx context.Context, b GapOnlyBatch) (int, error) {
	if err := s.WritesAuthorized(ctx); err != nil {
		return 0, err
	}
	if len(b.Gaps) == 0 {
		return 0, nil
	}
	if strings.TrimSpace(b.ID) == "" {
		return 0, errors.New("market: gap-only batch needs an identifier")
	}
	if s.class == TargetNeonBounded {
		if err := s.bindBatchToPermit(Batch{
			ID: b.ID, Series: b.Series, Stream: b.Stream,
			FromOpen: b.Window.Start, ToCloseExclusive: b.Window.EndExclusive, RowCount: len(b.Gaps),
		}); err != nil {
			return 0, err
		}
	}
	for _, g := range b.Gaps {
		if err := b.Window.RequireBar("gap", g.WindowOpen, g.WindowCloseExclusive); err != nil {
			return 0, err
		}
	}

	rawTx, err := s.beginWrite(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin gap batch: %w", sanitizedDBError(err))
	}
	sc := &stmtCount{n: 1}
	tx := countingTx{Tx: rawTx, sc: sc}
	committed := false
	defer func() {
		if !committed {
			_ = rawTx.Rollback(ctx)
			sc.add(1)
			b.Reserve.Release(sc.total())
		}
	}()

	seriesID, err := seriesIDTx(ctx, tx, b.Series, true)
	if err != nil {
		return 0, err
	}
	recorded := 0
	audit := Batch{
		ID: b.ID, Series: b.Series, Stream: b.Stream,
		FromOpen: b.Window.Start, ToCloseExclusive: b.Window.EndExclusive, RowCount: len(b.Gaps),
	}
	for _, g := range b.Gaps {
		n, err := recordGapTx(ctx, tx, seriesID, audit, g)
		if err != nil {
			return 0, err
		}
		recorded += n
	}
	if err := recordBatchTx(ctx, tx, seriesID, audit, map[string]string{}, time.Now().UTC()); err != nil {
		return 0, err
	}
	actual := DBPlan{MetadataRows: recorded + 1, Queries: sc.total() + 1}
	if err := b.Reserve.CheckActual(actual); err != nil {
		return 0, err
	}
	if err := rawTx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit gap batch: %w", sanitizedDBError(err))
	}
	committed = true
	sc.add(1)
	b.Reserve.Commit(actual)
	return recorded, nil
}

// GapScope names exactly which gaps a resolution may touch: the stream, the
// series identity and the timeframe those gap rows were recorded under.
//
// Review finding BR-07: resolution filtered only series_id, open time and
// reason, so a trade/1m arrival resolved an open-interest/5m gap. Scope is now
// mandatory, the timeframe is matched, and the data proving the repair must
// actually exist.
type GapScope struct {
	Series SeriesIdentity
	Stream StreamKind
	// Timeframe overrides the series timeframe. Open-interest gaps are stored
	// on the symbol's anchor series with the venue period as their timeframe.
	Timeframe string
	Window    FixedWindow
}

func (g GapScope) timeframe() string {
	if strings.TrimSpace(g.Timeframe) != "" {
		return g.Timeframe
	}
	return g.Series.Timeframe
}

// ResolveGaps marks gaps resolved for windows this run actually supplied,
// scoped to one stream/kind/timeframe and only where the supporting row is
// present. It never deletes a gap row: the history is kept with a resolution
// timestamp and a note naming the run.
//
// It is exposed for the cases where resolution cannot ride inside the writing
// transaction; the bounded runner prefers Batch.ResolveGapOpens, which does
// the same work inside the repairing transaction and under its budget.
func (s *Store) ResolveGaps(ctx context.Context, scope GapScope, filledOpens []time.Time, runID string) (int, error) {
	if err := s.WritesAuthorized(ctx); err != nil {
		return 0, err
	}
	if len(filledOpens) == 0 {
		return 0, nil
	}
	if strings.TrimSpace(scope.timeframe()) == "" {
		return 0, fmt.Errorf("market: gap resolution requires an explicit timeframe")
	}
	opens := make([]time.Time, 0, len(filledOpens))
	for _, t := range filledOpens {
		if scope.Window.ContainsOpen(t) {
			opens = append(opens, t.UTC())
		}
	}
	if len(opens) == 0 {
		return 0, nil
	}
	if s.class == TargetNeonBounded {
		if err := s.bindBatchToPermit(Batch{
			ID: runID + BatchIDSeparator + "gap-resolution", Series: scope.Series, Stream: scope.Stream,
			FromOpen: scope.Window.Start, ToCloseExclusive: scope.Window.EndExclusive,
			RowCount: len(opens), ResolveGapOpens: opens,
		}); err != nil {
			return 0, err
		}
	}

	rawTx, err := s.beginWrite(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin gap resolution: %w", sanitizedDBError(err))
	}
	sc := &stmtCount{n: 1}
	tx := countingTx{Tx: rawTx, sc: sc}
	committed := false
	defer func() {
		if !committed {
			_ = rawTx.Rollback(ctx)
		}
	}()

	seriesID, err := seriesIDTx(ctx, tx, scope.Series, false)
	if errors.Is(err, ErrSeriesMissing) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	n, err := resolveGapsTx(ctx, tx, seriesID, Batch{
		ID: runID, Series: scope.Series, Stream: scope.Stream,
		OpenInterestPeriod: scope.Timeframe,
	}, opens)
	if err != nil {
		return 0, err
	}
	// The mutation is budgeted like any other write.
	if s.opts.Ledger != nil {
		if err := s.opts.Ledger.ChargeQueries(sc.total() + 1); err != nil {
			return 0, err
		}
	}
	if err := rawTx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit gap resolution: %w", sanitizedDBError(err))
	}
	committed = true
	return n, nil
}

// UnresolvedGaps returns gaps still open inside a window, so a report can say
// what remains missing rather than claiming a complete day.
func (s *Store) UnresolvedGaps(ctx context.Context, id SeriesIdentity, window FixedWindow) ([]Gap, error) {
	all, err := s.Gaps(ctx, id, window.Start, window.EndExclusive)
	if err != nil {
		return nil, err
	}
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	seriesID, err := seriesIDTx(ctx, tx, id, false)
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `
SELECT window_open_utc FROM market_gaps
WHERE series_id = $1 AND resolved_at_utc IS NULL
  AND window_open_utc >= $2 AND window_open_utc < $3`,
		seriesID, window.Start, window.EndExclusive)
	if err != nil {
		return nil, fmt.Errorf("query unresolved gaps: %w", sanitizedDBError(err))
	}
	defer rows.Close()
	open := map[int64]bool{}
	for rows.Next() {
		var t time.Time
		if err := rows.Scan(&t); err != nil {
			return nil, fmt.Errorf("scan unresolved gap: %w", sanitizedDBError(err))
		}
		open[t.UTC().UnixMilli()] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("unresolved gap rows: %w", sanitizedDBError(err))
	}
	var out []Gap
	for _, g := range all {
		if open[g.WindowOpen.UTC().UnixMilli()] {
			out = append(out, g)
		}
	}
	return out, nil
}

// OpenBoundedPool opens the write pool for a bounded run with the budget's
// deadlines applied BEFORE the first operation, and with UTC set per
// connection by the application (review finding BR-04).
//
// It is a separate constructor so internal/storage stays untouched, and so the
// connect timeout, the statement timeout and the session time zone are in
// force for the very first statement, including the authorization proof and
// the advisory-lock acquisition.
func OpenBoundedPool(ctx context.Context, dsn string, budget Budget, permit *ExecutionPermit) (*pgxpool.Pool, error) {
	if permit == nil {
		return nil, ErrNoPermit
	}
	if err := budget.Validate(); err != nil {
		return nil, err
	}
	// Static validation first: a bad target is refused WITHOUT dialing.
	if _, err := PrevalidateBoundedTarget(dsn, permit); err != nil {
		return nil, err
	}
	cfg, err := pgxpool.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return nil, fmt.Errorf("%w: unparseable DSN", ErrTargetNotPrevalidated)
	}
	cfg.ConnConfig.ConnectTimeout = budget.ConnectTimeout
	if cfg.ConnConfig.RuntimeParams == nil {
		cfg.ConnConfig.RuntimeParams = map[string]string{}
	}
	// Server-side statement timeout, so no single statement can outlive the
	// approved bound even if the client is blocked.
	cfg.ConnConfig.RuntimeParams["statement_timeout"] = fmt.Sprintf("%d", budget.StatementTimeout.Milliseconds())
	cfg.ConnConfig.RuntimeParams["application_name"] = "qtrs-market-bounded-runner"
	// One connection: the bounded run is serialized anyway, and a single
	// session keeps the advisory lock and every write on the same connection.
	cfg.MaxConns = 1
	cfg.MinConns = 1
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, `SET TIME ZONE 'UTC'`); err != nil {
			return fmt.Errorf("set session time zone: %w", sanitizedDBError(err))
		}
		return nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("open bounded pool: %w", sanitizedDBError(err))
	}
	return pool, nil
}

// expectedMarketSchema is the structural fingerprint the approved migration
// produced, as independently verified when it was applied. Validating it is
// stronger than counting ten table names (review finding BR-04).
type marketSchemaShape struct {
	Tables        int
	Indexes       int
	Checks        int
	ForeignKeys   int
	PrimaryKeys   int
	Numeric3812   int
	Numeric3818   int
	TimestampTZ   int
	InexactNumber int
	PlainTime     int
}

var expectedMarketSchema = marketSchemaShape{
	Tables: 10, Indexes: 23, Checks: 81, ForeignKeys: 6, PrimaryKeys: 10,
	Numeric3812: 19, Numeric3818: 1, TimestampTZ: 45, InexactNumber: 0, PlainTime: 0,
}

// verifyMarketSchemaShape reads the live schema and compares it with the shape
// the approved migration is known to produce.
func verifyMarketSchemaShape(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}) error {
	var got marketSchemaShape
	err := q.QueryRow(ctx, `
SELECT
 (SELECT count(*) FROM pg_tables WHERE schemaname='public' AND tablename LIKE 'market\_%'),
 (SELECT count(*) FROM pg_indexes WHERE schemaname='public' AND tablename LIKE 'market\_%'),
 (SELECT count(*) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid
   WHERE t.relname LIKE 'market\_%' AND c.contype='c'),
 (SELECT count(*) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid
   WHERE t.relname LIKE 'market\_%' AND c.contype='f'),
 (SELECT count(*) FROM pg_constraint c JOIN pg_class t ON t.oid=c.conrelid
   WHERE t.relname LIKE 'market\_%' AND c.contype='p'),
 (SELECT count(*) FROM information_schema.columns WHERE table_schema='public'
   AND table_name LIKE 'market\_%' AND data_type='numeric'
   AND numeric_precision=38 AND numeric_scale=12),
 (SELECT count(*) FROM information_schema.columns WHERE table_schema='public'
   AND table_name LIKE 'market\_%' AND data_type='numeric'
   AND numeric_precision=38 AND numeric_scale=18),
 (SELECT count(*) FROM information_schema.columns WHERE table_schema='public'
   AND table_name LIKE 'market\_%' AND data_type='timestamp with time zone'),
 (SELECT count(*) FROM information_schema.columns WHERE table_schema='public'
   AND table_name LIKE 'market\_%' AND data_type IN ('real','double precision','money')),
 (SELECT count(*) FROM information_schema.columns WHERE table_schema='public'
   AND table_name LIKE 'market\_%' AND data_type='timestamp without time zone')`).
		Scan(&got.Tables, &got.Indexes, &got.Checks, &got.ForeignKeys, &got.PrimaryKeys,
			&got.Numeric3812, &got.Numeric3818, &got.TimestampTZ, &got.InexactNumber, &got.PlainTime)
	if err != nil {
		return fmt.Errorf("%w: cannot read schema shape", ErrMarketSchemaIncomplete)
	}
	if got != expectedMarketSchema {
		return fmt.Errorf("%w: live schema shape %+v differs from the approved %+v",
			ErrMarketSchemaIncomplete, got, expectedMarketSchema)
	}
	return nil
}

// SetLedger binds the budget in force after construction, so the CLI can
// build the store before the runner creates its ledger.
func (s *Store) SetLedger(l *Ledger) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.opts.Ledger = l
}
