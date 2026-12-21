package market

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/testdb"
)

// TargetClass classifies a database target for write authorization.
type TargetClass string

const (
	// TargetNeonCloud is the Neon cloud target. Writes are NOT authorized in
	// this phase under any configuration.
	TargetNeonCloud TargetClass = "neon_cloud"
	// TargetLocalDev is the local development database. Market writes are
	// refused: development data is not a collection target here.
	TargetLocalDev TargetClass = "local_dev"
	// TargetApprovedDisposableTest is the approved disposable integration
	// target declared by QTRS_TEST_DB_APPROVED_IDENTITY.
	TargetApprovedDisposableTest TargetClass = "approved_disposable_test"
	// TargetUnknown is anything that could not be positively classified.
	TargetUnknown TargetClass = "unknown"
)

var (
	// ErrNeonWritesNotAuthorized rejects any market write to Neon.
	ErrNeonWritesNotAuthorized = errors.New("market: writes to the Neon target are not authorized in this phase")
	// ErrDevWritesNotAuthorized rejects market writes to the dev database.
	ErrDevWritesNotAuthorized = errors.New("market: writes to the development database are not authorized")
	// ErrUnknownTargetNotAuthorized fails closed for unclassified targets.
	ErrUnknownTargetNotAuthorized = errors.New("market: refusing to write to an unclassified database target")
	// ErrWritesDisabled is returned when the write pipeline is off.
	ErrWritesDisabled = errors.New("market: storage write pipeline is disabled")
	// ErrSeriesMissing is returned when a series row does not exist and writes
	// are disabled, so it cannot be created.
	ErrSeriesMissing = errors.New("market: series is not registered")
	// ErrMarkerAuthorizationFailed is returned when the connected database did
	// not prove disposable authorization.
	ErrMarkerAuthorizationFailed = errors.New("market: connected database did not prove disposable authorization")
	// ErrNoPool is returned when a store was built without a usable pool.
	ErrNoPool = errors.New("market: store has no database pool")
	// ErrWatermarkBackwards is returned when a committed batch would move a
	// watermark backwards, which concurrency must never be able to do.
	ErrWatermarkBackwards = errors.New("market: refusing to move a watermark backwards")
	// ErrUnitMismatch rejects mixing open-interest units in one batch.
	ErrUnitMismatch = errors.New("market: open interest batch mixes units")
)

// ClassifyTarget classifies a DSN without connecting to it.
//
// This is used for CLI preflight reporting only. It is NOT the write
// authorization path: see Store.WritesAuthorized, which classifies the pool
// that is actually connected and then requires database-side proof.
func ClassifyTarget(dsn, approvedIdentity string) (TargetClass, error) {
	target, err := testdb.ParseDSNTarget(dsn)
	if err != nil {
		// A TLS DSN (Neon) is rejected by ParseDSNTarget on purpose, so fall
		// back to a host-only inspection for classification.
		if host, ok := hostFromDSN(dsn); ok {
			if isNeonHost(host) {
				return TargetNeonCloud, nil
			}
		}
		return TargetUnknown, nil
	}
	return classifyTargetIdentity(target.Host, target.AsIdentity(), false, approvedIdentity), nil
}

// classifyTargetIdentity is the single classification rule used by both the
// DSN preflight and the connected-pool path, so the two cannot drift.
func classifyTargetIdentity(host string, id testdb.Identity, tls bool, approvedIdentity string) TargetClass {
	if isNeonHost(host) {
		return TargetNeonCloud
	}
	if tls {
		// The disposable target is defined as plain TCP with sslmode=disable.
		// A TLS target that is not Neon is something else entirely: fail closed
		// rather than guess. No SSL guard is weakened anywhere by this.
		return TargetUnknown
	}
	if strings.TrimSpace(approvedIdentity) != "" {
		if approved, perr := testdb.ParseIdentity(approvedIdentity); perr == nil {
			if id.Equal(approved) {
				return TargetApprovedDisposableTest
			}
		}
	}
	switch normalizeLoopback(host) {
	case "127.0.0.1", "::1":
		return TargetLocalDev
	}
	return TargetUnknown
}

func normalizeLoopback(host string) string {
	h := strings.ToLower(strings.TrimSpace(host))
	if h == "localhost" {
		return "127.0.0.1"
	}
	return h
}

func isNeonHost(host string) bool {
	h := strings.ToLower(strings.TrimSpace(host))
	return strings.HasSuffix(h, ".neon.tech")
}

func hostFromDSN(dsn string) (string, bool) {
	cfg, err := pgx.ParseConfig(strings.TrimSpace(dsn))
	if err != nil {
		return "", false
	}
	return cfg.Host, cfg.Host != ""
}

// StoreOptions configures a Store. The zero value authorizes nothing.
//
// There is deliberately no field for a target class: review finding D-5 was
// that a caller-supplied label could be a lie. The class is derived from the
// pool the store actually holds, and writes additionally require database-side
// proof via the unmodified internal/testdb guard.
type StoreOptions struct {
	// WritesEnabled must be set explicitly. It is never sufficient on its own.
	WritesEnabled bool
	// ApprovedIdentity is the QTRS_TEST_DB_APPROVED_IDENTITY value, in the
	// form host:port/database/user. An empty value authorizes nothing.
	ApprovedIdentity string

	// --- bounded Neon mode (review finding NMD-01) ---
	//
	// Permit is the Owner execution permit. It is nil in every ordinary build
	// and configuration path: a permit cannot be expressed in YAML, so naming
	// a Neon target and enabling a flag still authorizes nothing. When a
	// permit is present it unlocks exactly one class, for exactly the window,
	// configuration and target it names, and only after the live connection
	// proves the same identity and the approved migration.
	Permit *ExecutionPermit
	// ConfigSHA256 is the hash of the configuration file in force, compared
	// against the permit.
	ConfigSHA256 string
	// Window is the run's fixed window, compared against the permit.
	Window FixedWindow
	// Now is overridable for tests; nil means time.Now.
	Now func() time.Time
	// Ledger is the budget in force. When a permit is present, the store
	// requires it to carry exactly the approved ceilings.
	Ledger *Ledger
}

// Store reads and (when authorized) writes market data.
//
// The write pipeline is off by default. For a Neon target it can never be
// turned on in this phase, and no schema is ever created implicitly: the
// store never issues DDL and never calls a migrator.
type Store struct {
	pool  *pgxpool.Pool
	opts  StoreOptions
	class TargetClass

	mu       sync.Mutex
	authOnce bool // database-side authorization already proven
	// boundedConn holds the session that owns the exclusive bounded-run
	// advisory lock. It is released by ReleaseBounded, from a defer.
	boundedConn *pgxpool.Conn
}

// NewStore builds a store around an existing pool and classifies that pool's
// own target. The caller cannot declare the class.
func NewStore(pool *pgxpool.Pool, opts StoreOptions) *Store {
	s := &Store{pool: pool, opts: opts, class: TargetUnknown}
	s.class = classifyPoolWithPermit(pool, opts)
	return s
}

// classifyPool derives the target class from the pool's live configuration.
func classifyPool(pool *pgxpool.Pool, approvedIdentity string) TargetClass {
	if pool == nil {
		return TargetUnknown
	}
	cfg := pool.Config()
	if cfg == nil || cfg.ConnConfig == nil {
		return TargetUnknown
	}
	cc := cfg.ConnConfig
	host := strings.TrimSpace(cc.Host)
	if host == "" || strings.HasPrefix(host, "/") {
		// Unix sockets cannot be endpoint-verified; fail closed.
		return TargetUnknown
	}
	if len(cc.Fallbacks) > 0 {
		// A multi-host DSN could connect somewhere other than the host we
		// classified. Fail closed.
		return TargetUnknown
	}
	port := cc.Port
	if port == 0 {
		port = 5432
	}
	id := testdb.Identity{
		Host:     normalizeLoopback(host),
		Port:     fmt.Sprintf("%d", port),
		Database: strings.TrimSpace(cc.Database),
		User:     strings.TrimSpace(cc.User),
	}
	return classifyTargetIdentity(host, id, cc.TLSConfig != nil, approvedIdentity)
}

// poolFingerprint renders host:port/database/role for the pool actually held.
// It contains no password and no DSN.
func poolFingerprint(pool *pgxpool.Pool) (string, bool) {
	if pool == nil || pool.Config() == nil || pool.Config().ConnConfig == nil {
		return "", false
	}
	cc := pool.Config().ConnConfig
	host := strings.TrimSpace(cc.Host)
	if host == "" || strings.HasPrefix(host, "/") || len(cc.Fallbacks) > 0 {
		return "", false
	}
	port := cc.Port
	if port == 0 {
		port = 5432
	}
	return TargetFingerprintOf(host, port, cc.Database, cc.User), true
}

// classifyPoolWithPermit keeps the default-deny classification and upgrades a
// Neon pool to the bounded class ONLY when a permit names that exact pool.
func classifyPoolWithPermit(pool *pgxpool.Pool, opts StoreOptions) TargetClass {
	base := classifyPool(pool, opts.ApprovedIdentity)
	if base != TargetNeonCloud || opts.Permit == nil {
		return base
	}
	if err := opts.Permit.Validate(); err != nil {
		return base
	}
	fp, ok := poolFingerprint(pool)
	if !ok {
		return base
	}
	// EXACT comparison: database and role are case-sensitive identities, so a
	// case-folded match is not accepted (review finding BR-04). Only the host
	// is lowercased, because DNS is case-insensitive.
	if fp != strings.TrimSpace(opts.Permit.TargetFingerprint) {
		return base
	}
	if err := prevalidateBoundedConn(pool.Config().ConnConfig, opts.Permit); err != nil {
		return base
	}
	return TargetNeonBounded
}

// prevalidateBoundedConn performs every static target check WITHOUT dialing:
// direct (non-pooler) Neon host, full certificate and hostname verification
// against that exact host, no TLS fallback, no multi-host, no unix socket.
// Review finding BR-04: TLSConfig != nil was not enough, and a require-mode
// pool with InsecureSkipVerify or a pooler host was being upgraded.
func prevalidateBoundedConn(cc *pgx.ConnConfig, permit *ExecutionPermit) error {
	if cc == nil || permit == nil {
		return fmt.Errorf("%w: missing connection or permit", ErrTargetNotPrevalidated)
	}
	host := strings.ToLower(strings.TrimSpace(cc.Host))
	if host == "" || strings.HasPrefix(host, "/") {
		return fmt.Errorf("%w: unix socket or empty host", ErrTargetNotPrevalidated)
	}
	if len(cc.Fallbacks) > 0 {
		return fmt.Errorf("%w: multi-host or TLS-fallback DSN", ErrTargetNotPrevalidated)
	}
	if !strings.HasSuffix(host, ".neon.tech") {
		return fmt.Errorf("%w: not a Neon endpoint", ErrTargetNotPrevalidated)
	}
	if strings.Contains(host, "-pooler") {
		return fmt.Errorf("%w: pooler endpoint; only the direct endpoint is permitted", ErrTargetNotPrevalidated)
	}
	permitHost, err := ParseTargetFingerprint(permit.TargetFingerprint)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTargetNotPrevalidated, err)
	}
	if host != strings.ToLower(strings.TrimSpace(permitHost)) {
		return fmt.Errorf("%w: host differs from the approved host", ErrTargetNotPrevalidated)
	}
	tls := cc.TLSConfig
	if tls == nil {
		return fmt.Errorf("%w: TLS is not configured", ErrTargetNotPrevalidated)
	}
	if tls.InsecureSkipVerify {
		return fmt.Errorf("%w: certificate verification is disabled", ErrTargetNotPrevalidated)
	}
	if strings.ToLower(strings.TrimSpace(tls.ServerName)) != host {
		return fmt.Errorf("%w: TLS ServerName does not pin the approved host", ErrTargetNotPrevalidated)
	}
	return nil
}

// PrevalidateBoundedTarget runs the static target checks on a DSN string
// before any connection is opened, so the CLI can refuse to dial at all.
// It parses the DSN in memory and returns only non-secret facts.
func PrevalidateBoundedTarget(dsn string, permit *ExecutionPermit) (fingerprint string, err error) {
	cc, perr := pgx.ParseConfig(strings.TrimSpace(dsn))
	if perr != nil {
		return "", fmt.Errorf("%w: unparseable DSN", ErrTargetNotPrevalidated)
	}
	port := cc.Port
	if port == 0 {
		port = 5432
	}
	fingerprint = TargetFingerprintOf(cc.Host, port, cc.Database, cc.User)
	if err := prevalidateBoundedConn(cc, permit); err != nil {
		return fingerprint, err
	}
	if fingerprint != strings.TrimSpace(permit.TargetFingerprint) {
		return fingerprint, fmt.Errorf("%w: fingerprint differs from the approved target", ErrTargetNotPrevalidated)
	}
	return fingerprint, nil
}

// TargetClass reports the class derived from the pool actually held.
func (s *Store) TargetClass() TargetClass { return s.class }

// classAuthorized applies the connection-independent part of the decision.
func (s *Store) classAuthorized() error {
	switch s.class {
	case TargetNeonCloud:
		return ErrNeonWritesNotAuthorized
	case TargetLocalDev:
		return ErrDevWritesNotAuthorized
	case TargetApprovedDisposableTest:
		if !s.opts.WritesEnabled {
			return ErrWritesDisabled
		}
		return nil
	case TargetNeonBounded:
		if !s.opts.WritesEnabled {
			return ErrWritesDisabled
		}
		if s.opts.Permit == nil {
			return ErrNoPermit
		}
		return s.opts.Permit.Authorize(s.now(), s.opts.ConfigSHA256, s.opts.Window, s.fingerprint())
	default:
		return ErrUnknownTargetNotAuthorized
	}
}

// WritesAuthorized reports whether writes may proceed.
//
// Two independent conditions must both hold:
//  1. the class derived from this pool is the approved disposable target and
//     the write pipeline is explicitly enabled; and
//  2. the live connection proves it, through the unmodified internal/testdb
//     guard: connected database/role, live TCP peer, a provisioning-owned
//     qtrs_isolation.disposable_marker of the required version that the runner
//     role cannot write, no template database and no superuser/CREATEDB role.
//
// A successful proof is cached; a failure is never cached, so a transient
// error cannot permanently disable the path and a passing check cannot be
// replayed from a different pool.
func (s *Store) WritesAuthorized(ctx context.Context) error {
	if err := s.classAuthorized(); err != nil {
		return err
	}
	if s.pool == nil {
		return ErrNoPool
	}
	s.mu.Lock()
	already := s.authOnce
	s.mu.Unlock()
	if already {
		return nil
	}
	if s.class == TargetNeonBounded {
		if err := s.authorizeBoundedNeon(ctx); err != nil {
			return err
		}
		s.mu.Lock()
		s.authOnce = true
		s.mu.Unlock()
		return nil
	}
	approved, err := testdb.ParseIdentity(s.opts.ApprovedIdentity)
	if err != nil {
		return fmt.Errorf("%w: %v", ErrMarkerAuthorizationFailed, err)
	}
	conn, err := s.pool.Acquire(ctx)
	if err != nil {
		return fmt.Errorf("%w: acquire connection: %v", ErrMarkerAuthorizationFailed, err)
	}
	defer conn.Release()
	if err := testdb.AuthorizeConnected(ctx, conn.Conn(), approved, testdb.DSNTarget{}); err != nil {
		return fmt.Errorf("%w: %v", ErrMarkerAuthorizationFailed, err)
	}
	s.mu.Lock()
	s.authOnce = true
	s.mu.Unlock()
	return nil
}

// ApplyResult reports what a batch actually did.
type ApplyResult struct {
	Inserted     int
	Duplicates   int
	Corrections  int
	GapsRecorded int
	// GapsResolved counts gaps this batch repaired, in the same transaction.
	GapsResolved int
	Watermark    Watermark
}

// Add merges another result (used when one call writes observations and
// aggregates in the same transaction).
func (r *ApplyResult) Add(o ApplyResult) {
	r.Inserted += o.Inserted
	r.Duplicates += o.Duplicates
	r.Corrections += o.Corrections
	r.GapsRecorded += o.GapsRecorded
	r.GapsResolved += o.GapsResolved
}

// streamCode gives each stream a stable small integer for lock keys.
func streamCode(s StreamKind) int64 {
	switch s {
	case StreamTradeCandles:
		return 1
	case StreamMarkCandles:
		return 2
	case StreamFunding:
		return 3
	case StreamOpenInterest:
		return 4
	default:
		return 0
	}
}

// watermarkLockKey builds the advisory-lock key that serializes one
// (series, stream) watermark. It is in its own numeric space, distinct from
// testdb.AdvisoryLockKey, so the two locks can never collide.
func watermarkLockKey(seriesID int64, stream StreamKind) int64 {
	const marketNamespace int64 = 0x4D4B // "MK"
	return (marketNamespace << 48) | (streamCode(stream) << 40) | (seriesID & 0xFFFFFFFFFF)
}

// stmtCount counts statements ACTUALLY issued inside one transaction, so a
// query ceiling is enforced against real statements instead of a formula
// (review finding BR-02). BEGIN and COMMIT are counted explicitly.
type stmtCount struct{ n int }

func (c *stmtCount) add(n int) {
	if c != nil {
		c.n += n
	}
}

func (c *stmtCount) total() int {
	if c == nil {
		return 0
	}
	return c.n
}

// countingTx wraps a transaction so every statement is counted AND charged
// against the ledger BEFORE it is issued, and so each statement carries the
// approved per-statement deadline (review findings BR-02 and BR-04).
type countingTx struct {
	pgx.Tx
	sc      *stmtCount
	ledger  *Ledger
	timeout time.Duration
}

// charge refuses the statement when the approved query allowance is spent.
func (t countingTx) charge(kind string) error {
	t.sc.add(1)
	if t.ledger == nil {
		return nil
	}
	return t.ledger.ChargeIssuedStatement(kind)
}

// deadline applies the approved per-statement timeout on the client side, so
// the bound holds even if a server-side startup parameter is ignored.
func (t countingTx) deadline(ctx context.Context) (context.Context, context.CancelFunc) {
	if t.timeout <= 0 {
		return ctx, func() {}
	}
	return context.WithTimeout(ctx, t.timeout)
}

func (t countingTx) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	if err := t.charge("exec"); err != nil {
		return pgconn.CommandTag{}, err
	}
	sctx, cancel := t.deadline(ctx)
	defer cancel()
	return t.Tx.Exec(sctx, sql, args...)
}

func (t countingTx) Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error) {
	if err := t.charge("query"); err != nil {
		return nil, err
	}
	// Rows outlive this call, so the per-statement deadline cannot be
	// cancelled here; the whole-run deadline still applies through ctx.
	return t.Tx.Query(ctx, sql, args...)
}

func (t countingTx) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	if err := t.charge("query_row"); err != nil {
		return errRow{err: err}
	}
	sctx, cancel := t.deadline(ctx)
	defer cancel()
	return t.Tx.QueryRow(sctx, sql, args...)
}

// errRow carries a refusal through the pgx.Row interface.
type errRow struct{ err error }

func (r errRow) Scan(...any) error { return r.err }

// batchWriter writes the rows of one batch inside the batch transaction.
type batchWriter func(ctx context.Context, tx pgx.Tx, seriesID int64) (ApplyResult, error)

// runBatch is the single atomic write path for every stream.
//
// Everything happens in ONE transaction per stream — never all series in one
// unbounded transaction:
//
//	advisory lock on (series, stream)  → serializes concurrent batches
//	series row resolved/created        → inside the transaction, so a rolled
//	                                     back batch leaves no orphan series
//	watermark read FOR UPDATE          → read-modify-write cannot interleave
//	rows written by the stream writer
//	gaps + batch audit row
//	watermark advanced CONDITIONALLY   → the UPDATE only fires when it moves
//	                                     strictly forward; otherwise the batch
//	                                     is rejected and rolled back
func (s *Store) runBatch(ctx context.Context, b Batch, gaps []Gap, rateHeaders map[string]string, write batchWriter) (ApplyResult, error) {
	var res ApplyResult
	if err := RequireSymbolInScope(b.Series.Symbol); err != nil {
		return res, err
	}
	if err := s.WritesAuthorized(ctx); err != nil {
		return res, err
	}
	if b.RowCount <= 0 {
		return res, ErrEmptyBatch
	}
	if strings.TrimSpace(b.ID) == "" {
		return res, fmt.Errorf("market: batch needs an identifier")
	}
	// Bounded mode binds EVERY transaction to the permit's run, window,
	// stream and series before any SQL is issued.
	if s.class == TargetNeonBounded {
		if err := s.bindBatchToPermit(b); err != nil {
			return res, err
		}
		// Bounded writes must carry a budget reservation: an unbudgeted write
		// is refused rather than performed (review finding BR-02).
		if b.Reserve == nil {
			return res, fmt.Errorf("%w: bounded write without a budget reservation", ErrBudgetExceeded)
		}
	}

	if err := s.chargeStatement("begin"); err != nil {
		return res, err
	}
	rawTx, err := s.beginWrite(ctx)
	if err != nil {
		return res, fmt.Errorf("begin batch: %w", sanitizedDBError(err))
	}
	sc := &stmtCount{n: 1} // BEGIN, already charged above
	tx := s.countingTx(rawTx, sc)
	committed := false
	// Cleanup is never refused, but it is recorded (cleanup policy).
	defer func() {
		if !committed {
			_ = rawTx.Rollback(ctx)
			sc.add(1)
			s.chargeCleanup("rollback")
			b.Reserve.Release(sc.total())
		}
	}()

	started := time.Now().UTC()

	seriesBefore, err := seriesExistsTx(ctx, tx, b.Series)
	if err != nil {
		return ApplyResult{}, err
	}
	seriesID, err := seriesIDTx(ctx, tx, b.Series, true)
	if err != nil {
		return ApplyResult{}, err
	}
	identityRows := 0
	if !seriesBefore {
		identityRows = 1
	}
	// Serialize same-series work before reading the watermark. Taken after the
	// series row exists so the key is stable; released at commit or rollback.
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1)`, watermarkLockKey(seriesID, b.Stream)); err != nil {
		return ApplyResult{}, fmt.Errorf("serialize watermark: %w", sanitizedDBError(err))
	}
	current, err := readWatermarkTx(ctx, tx, seriesID, b.Stream, true)
	if err != nil {
		return ApplyResult{}, err
	}
	current.Series = b.Series
	current.Stream = b.Stream

	written, err := write(ctx, tx, seriesID)
	if err != nil {
		return ApplyResult{}, err
	}
	res.Add(written)

	// Gaps are recorded BEFORE the checkpoint decision, because an explained
	// gap is exactly what allows the watermark to move past a span the venue
	// cannot supply. Without this, one recorded gap would freeze the stream
	// forever.
	for _, g := range gaps {
		n, err := recordGapTx(ctx, tx, seriesID, b, g)
		if err != nil {
			return ApplyResult{}, err
		}
		res.GapsRecorded += n
	}

	// Replay: the interval must already be covered by the watermark, and the
	// watermark is left exactly as it is.
	if b.Replay {
		if current.LastCompleteCloseExclusive.IsZero() {
			return ApplyResult{}, fmt.Errorf("%w: replay requires an existing watermark", ErrOutOfOrder)
		}
		if b.ToCloseExclusive.UTC().After(current.LastCompleteCloseExclusive) {
			return ApplyResult{}, fmt.Errorf("%w: replay window ends at %s, beyond the watermark %s",
				ErrOutOfOrder, b.ToCloseExclusive.UTC().Format(time.RFC3339),
				current.LastCompleteCloseExclusive.UTC().Format(time.RFC3339))
		}
		if err := recordBatchTx(ctx, tx, seriesID, b, rateHeaders, started); err != nil {
			return ApplyResult{}, err
		}
		resolved, err := resolveGapsTx(ctx, tx, seriesID, b, b.ResolveGapOpens)
		if err != nil {
			return ApplyResult{}, err
		}
		res.GapsResolved += resolved
		actual := DBPlan{
			DataRows: res.Inserted, RevisionRows: res.Corrections,
			MetadataRows: res.GapsRecorded + res.GapsResolved + identityRows + 1 + res.Corrections,
			Queries:      sc.total() + 1,
		}
		if err := b.Reserve.CheckActual(actual); err != nil {
			return ApplyResult{}, err
		}
		if err := s.chargeStatement("commit"); err != nil {
			return ApplyResult{}, err
		}
		if err := rawTx.Commit(ctx); err != nil {
			return ApplyResult{}, fmt.Errorf("commit replay batch: %w", sanitizedDBError(err))
		}
		committed = true
		sc.add(1)
		b.Reserve.Commit(actual)
		res.Watermark = current
		return res, nil
	}

	// A forward jump is permitted only when every window between the watermark
	// and this batch is covered by recorded gap rows. An unexplained hole is
	// still refused, so data is never silently skipped.
	allowGapAdvance := false
	if !current.LastCompleteCloseExclusive.IsZero() && b.FromOpen.After(current.LastCompleteCloseExclusive) {
		covered, cerr := gapsCoverSpan(ctx, tx, seriesID, current.LastCompleteCloseExclusive, b.FromOpen)
		if cerr != nil {
			return ApplyResult{}, cerr
		}
		allowGapAdvance = covered
	}
	next, err := Checkpoint{Current: current, AllowGapAdvance: allowGapAdvance}.Advance(b)
	if err != nil {
		return ApplyResult{}, err
	}

	if err := recordBatchTx(ctx, tx, seriesID, b, rateHeaders, started); err != nil {
		return ApplyResult{}, err
	}
	if err := advanceWatermarkTx(ctx, tx, seriesID, b.Stream, next); err != nil {
		return ApplyResult{}, err
	}
	resolved, err := resolveGapsTx(ctx, tx, seriesID, b, b.ResolveGapOpens)
	if err != nil {
		return ApplyResult{}, err
	}
	res.GapsResolved += resolved

	// The ACTUAL effect is checked against the ceilings while the transaction
	// is still open, so an over-budget batch rolls back instead of being
	// recorded after the fact (review finding BR-02).
	actual := DBPlan{
		DataRows: res.Inserted, RevisionRows: res.Corrections,
		// Metadata effect: gap rows + gap resolutions + a new identity row +
		// the watermark + the batch audit row + one correction-audit row per
		// correction (review finding BR-02).
		MetadataRows: res.GapsRecorded + res.GapsResolved + identityRows + 2 + res.Corrections,
		Queries:      sc.total() + 1,
	}
	if err := b.Reserve.CheckActual(actual); err != nil {
		return ApplyResult{}, err
	}

	if err := s.chargeStatement("commit"); err != nil {
		return ApplyResult{}, err
	}
	if err := rawTx.Commit(ctx); err != nil {
		return ApplyResult{}, fmt.Errorf("commit batch: %w", sanitizedDBError(err))
	}
	committed = true
	sc.add(1)
	b.Reserve.Commit(actual)
	res.Watermark = next
	return res, nil
}

// seriesExistsTx reports whether the identity row already exists, so a new
// identity row can be counted as the metadata row it is (review finding BR-02).
func seriesExistsTx(ctx context.Context, tx pgx.Tx, id SeriesIdentity) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM market_series
  WHERE exchange=$1 AND market_type=$2 AND symbol=$3 AND contract_type=$4
    AND series_kind=$5 AND timeframe=$6 AND environment=$7)`,
		string(id.Exchange), string(id.MarketType), id.Symbol, string(id.ContractType),
		string(id.SeriesKind), id.Timeframe, string(id.Environment)).Scan(&exists)
	if err != nil {
		return false, fmt.Errorf("check series: %w", sanitizedDBError(err))
	}
	return exists, nil
}

// resolveGapsTx marks gaps resolved INSIDE the repairing transaction, bound to
// the batch's stream, series kind and timeframe, and only when the data that
// proves the repair is actually present (review finding BR-07). A trade/1m
// arrival can therefore never resolve an open-interest/5m gap.
func resolveGapsTx(ctx context.Context, tx pgx.Tx, seriesID int64, b Batch, opens []time.Time) (int, error) {
	if len(opens) == 0 {
		return 0, nil
	}
	timeframe := b.Series.Timeframe
	if b.Stream == StreamOpenInterest && b.OpenInterestPeriod != "" {
		timeframe = b.OpenInterestPeriod
	}
	if timeframe == "" {
		return 0, fmt.Errorf("market: gap resolution requires an explicit timeframe")
	}

	supported := make([]time.Time, 0, len(opens))
	for _, open := range opens {
		ok, err := gapRepairSupportedTx(ctx, tx, seriesID, b, timeframe, open)
		if err != nil {
			return 0, err
		}
		if ok {
			supported = append(supported, open.UTC())
		}
	}
	if len(supported) == 0 {
		return 0, nil
	}
	ct, err := tx.Exec(ctx, `
UPDATE market_gaps
SET resolved_at_utc = NOW(),
    note = COALESCE(note || ' | ', '') || 'resolved by run ' || $5
WHERE series_id = $1
  AND timeframe = $2
  AND resolved_at_utc IS NULL
  AND window_open_utc = ANY($3)
  AND reason = ANY($4)`,
		seriesID, timeframe, supported,
		[]string{string(GapMissingBars), string(GapVenueHistoryUnavailable)},
		b.ID)
	if err != nil {
		return 0, fmt.Errorf("resolve gaps: %w", sanitizedDBError(err))
	}
	return int(ct.RowsAffected()), nil
}

// gapRepairSupportedTx verifies that the data proving a repair exists, in the
// table that belongs to this stream.
func gapRepairSupportedTx(ctx context.Context, tx pgx.Tx, seriesID int64, b Batch, timeframe string, open time.Time) (bool, error) {
	var exists bool
	var err error
	switch b.Stream {
	case StreamTradeCandles:
		if b.Series.SeriesKind != SeriesKindTrade || b.Series.Timeframe != timeframe {
			return false, nil
		}
		err = tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM market_trade_candles
  WHERE series_id=$1 AND open_time_utc=$2 AND superseded_at_utc IS NULL)`,
			seriesID, open.UTC()).Scan(&exists)
	case StreamMarkCandles:
		if b.Series.SeriesKind != SeriesKindMark || b.Series.Timeframe != timeframe {
			return false, nil
		}
		err = tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM market_mark_candles
  WHERE series_id=$1 AND open_time_utc=$2 AND superseded_at_utc IS NULL)`,
			seriesID, open.UTC()).Scan(&exists)
	case StreamOpenInterest:
		err = tx.QueryRow(ctx, `
SELECT EXISTS (SELECT 1 FROM market_open_interest_observations
  WHERE symbol=$1 AND period=$2 AND observed_event_at_utc=$3 AND superseded_at_utc IS NULL)`,
			b.Series.Symbol, timeframe, open.UTC()).Scan(&exists)
	default:
		// Funding has no expected windows, so it has no gaps to resolve.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check gap repair support: %w", sanitizedDBError(err))
	}
	return exists, nil
}

// beginWrite starts a write transaction. In bounded mode it uses the SAME
// connection that holds the exclusive run lock, and re-proves that the lock is
// still held by this session, so a dead lock session cannot keep writing on
// cached authorization (review finding BR-04).
func (s *Store) beginWrite(ctx context.Context) (pgx.Tx, error) {
	if s.class != TargetNeonBounded {
		return s.pool.BeginTx(ctx, pgx.TxOptions{})
	}
	s.mu.Lock()
	conn := s.boundedConn
	s.mu.Unlock()
	if conn == nil {
		return nil, ErrBoundedLockLost
	}
	if err := s.chargeStatement("lock_ownership_proof"); err != nil {
		return nil, err
	}
	var held bool
	if err := conn.QueryRow(ctx, `
SELECT EXISTS (
  SELECT 1 FROM pg_locks
  WHERE locktype = 'advisory' AND granted
    AND pid = pg_backend_pid()
    AND ((classid::bigint << 32) | objid::bigint) = $1)`, boundedRunLockKey).Scan(&held); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrBoundedLockLost, sanitizedDBError(err))
	}
	if !held {
		return nil, ErrBoundedLockLost
	}
	return conn.Begin(ctx)
}

// seriesIDTx resolves (and when allowed, registers) a series row inside the
// caller's transaction. It issues no DDL.
func seriesIDTx(ctx context.Context, tx pgx.Tx, id SeriesIdentity, allowCreate bool) (int64, error) {
	if err := id.Validate(); err != nil {
		return 0, err
	}
	var seriesID int64
	err := tx.QueryRow(ctx, `
SELECT series_id FROM market_series
WHERE exchange=$1 AND market_type=$2 AND symbol=$3 AND contract_type=$4
  AND series_kind=$5 AND timeframe=$6 AND environment=$7`,
		string(id.Exchange), string(id.MarketType), id.Symbol, string(id.ContractType),
		string(id.SeriesKind), id.Timeframe, string(id.Environment)).Scan(&seriesID)
	if err == nil {
		return seriesID, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return 0, fmt.Errorf("lookup series: %w", sanitizedDBError(err))
	}
	if !allowCreate {
		return 0, ErrSeriesMissing
	}
	err = tx.QueryRow(ctx, `
INSERT INTO market_series (exchange, market_type, symbol, contract_type, series_kind, timeframe, environment)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (exchange, market_type, symbol, contract_type, series_kind, timeframe, environment)
DO UPDATE SET exchange = EXCLUDED.exchange
RETURNING series_id`,
		string(id.Exchange), string(id.MarketType), id.Symbol, string(id.ContractType),
		string(id.SeriesKind), id.Timeframe, string(id.Environment)).Scan(&seriesID)
	if err != nil {
		return 0, fmt.Errorf("register series: %w", sanitizedDBError(err))
	}
	return seriesID, nil
}

// readWatermarkTx reads the watermark inside the transaction, optionally
// taking a row lock so a concurrent batch cannot read the same old value.
func readWatermarkTx(ctx context.Context, tx pgx.Tx, seriesID int64, stream StreamKind, forUpdate bool) (Watermark, error) {
	q := `
SELECT last_complete_close_exclusive_utc, last_batch_id, updated_at_utc
FROM market_sync_watermarks WHERE series_id=$1 AND stream_kind=$2`
	if forUpdate {
		q += ` FOR UPDATE`
	}
	var (
		last  *time.Time
		batch *string
		upd   time.Time
	)
	err := tx.QueryRow(ctx, q, seriesID, string(stream)).Scan(&last, &batch, &upd)
	if errors.Is(err, pgx.ErrNoRows) {
		return Watermark{Stream: stream}, nil
	}
	if err != nil {
		return Watermark{}, fmt.Errorf("read watermark: %w", sanitizedDBError(err))
	}
	w := Watermark{Stream: stream, UpdatedAt: upd}
	if last != nil {
		w.LastCompleteCloseExclusive = last.UTC()
	}
	if batch != nil {
		w.LastBatchID = *batch
	}
	return w, nil
}

// advanceWatermarkTx moves the watermark strictly forward or fails.
//
// The UPDATE carries its own monotonic condition, so even if two transactions
// somehow reached this point concurrently the later writer cannot lower the
// value: the conditional update returns no row and the batch is rejected.
func advanceWatermarkTx(ctx context.Context, tx pgx.Tx, seriesID int64, stream StreamKind, next Watermark) error {
	var stored time.Time
	err := tx.QueryRow(ctx, `
INSERT INTO market_sync_watermarks (series_id, stream_kind, last_complete_close_exclusive_utc, last_batch_id, updated_at_utc)
VALUES ($1,$2,$3,$4,NOW())
ON CONFLICT (series_id, stream_kind) DO UPDATE
SET last_complete_close_exclusive_utc = EXCLUDED.last_complete_close_exclusive_utc,
    last_batch_id = EXCLUDED.last_batch_id,
    updated_at_utc = NOW()
WHERE market_sync_watermarks.last_complete_close_exclusive_utc IS NULL
   OR market_sync_watermarks.last_complete_close_exclusive_utc < EXCLUDED.last_complete_close_exclusive_utc
RETURNING last_complete_close_exclusive_utc`,
		seriesID, string(stream), next.LastCompleteCloseExclusive, nullIfEmpty(next.LastBatchID)).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("%w: target %s", ErrWatermarkBackwards,
			next.LastCompleteCloseExclusive.UTC().Format(time.RFC3339Nano))
	}
	if err != nil {
		return fmt.Errorf("advance watermark: %w", sanitizedDBError(err))
	}
	return nil
}

// gapsCoverSpan reports whether recorded gap rows fully cover [from, to).
//
// The walk is exact: it starts at `from` and advances only through contiguous
// or overlapping gap windows. Any hole means the span is not explained, so the
// caller must refuse to advance rather than skip unknown data.
func gapsCoverSpan(ctx context.Context, tx pgx.Tx, seriesID int64, from, to time.Time) (bool, error) {
	if !to.After(from) {
		return true, nil
	}
	rows, err := tx.Query(ctx, `
SELECT window_open_utc, window_close_exclusive_utc
FROM market_gaps
WHERE series_id = $1 AND window_close_exclusive_utc > $2 AND window_open_utc < $3
ORDER BY window_open_utc`, seriesID, from.UTC(), to.UTC())
	if err != nil {
		return false, fmt.Errorf("read gap coverage: %w", sanitizedDBError(err))
	}
	defer rows.Close()

	cursor := from.UTC()
	for rows.Next() {
		var open, closeExcl time.Time
		if err := rows.Scan(&open, &closeExcl); err != nil {
			return false, fmt.Errorf("scan gap coverage: %w", err)
		}
		if open.UTC().After(cursor) {
			return false, nil // unexplained hole
		}
		if closeExcl.UTC().After(cursor) {
			cursor = closeExcl.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("gap coverage rows: %w", err)
	}
	return !cursor.Before(to.UTC()), nil
}

func recordGapTx(ctx context.Context, tx pgx.Tx, seriesID int64, b Batch, g Gap) (int, error) {
	tf := g.Series.Timeframe
	if tf == "" {
		tf = b.Series.Timeframe
	}
	ct, err := tx.Exec(ctx, `
INSERT INTO market_gaps (series_id, timeframe, window_open_utc, window_close_exclusive_utc, reason, expected_bars, present_bars)
VALUES ($1,$2,$3,$4,$5,$6,$7)
ON CONFLICT (series_id, timeframe, window_open_utc, reason) DO NOTHING`,
		seriesID, tf, g.WindowOpen.UTC(), g.WindowCloseExclusive.UTC(), string(g.Reason), g.ExpectedBars, g.PresentBars)
	if err != nil {
		return 0, fmt.Errorf("record gap: %w", sanitizedDBError(err))
	}
	return int(ct.RowsAffected()), nil
}

func recordBatchTx(ctx context.Context, tx pgx.Tx, seriesID int64, b Batch, rateHeaders map[string]string, started time.Time) error {
	reqSummary, err := json.Marshal(map[string]any{
		"stream":            string(b.Stream),
		"timeframe":         b.Series.Timeframe,
		"from_open_utc":     b.FromOpen.UTC().Format(time.RFC3339Nano),
		"to_close_excl_utc": b.ToCloseExclusive.UTC().Format(time.RFC3339Nano),
		"row_count":         b.RowCount,
	})
	if err != nil {
		return fmt.Errorf("encode batch summary: %w", err)
	}
	headers, err := json.Marshal(rateHeaders)
	if err != nil {
		return fmt.Errorf("encode rate headers: %w", err)
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO market_ingest_batches (batch_id, series_id, stream_kind, from_open_utc, to_close_exclusive_utc, row_count, request_summary, rate_headers, started_at_utc, finished_at_utc)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)
ON CONFLICT (batch_id) DO NOTHING`,
		b.ID, seriesID, string(b.Stream), b.FromOpen.UTC(), b.ToCloseExclusive.UTC(), b.RowCount,
		reqSummary, headers, started, time.Now().UTC()); err != nil {
		return fmt.Errorf("record batch: %w", sanitizedDBError(err))
	}
	return nil
}

// ---- trade candles ----

// ApplyTradeBatch writes trade candles, gaps, the batch audit row and the
// watermark in one transaction for this series and stream only.
//
// Idempotency: re-applying an identical batch inserts zero extra rows.
// A changed payload for an already-stored window is NOT overwritten; it is
// stored as a new revision, the previous revision is superseded, and the
// change is appended to market_candle_corrections.
func (s *Store) ApplyTradeBatch(ctx context.Context, b Batch, candles []TradeCandle, gaps []Gap, rateHeaders map[string]string) (ApplyResult, error) {
	if len(candles) == 0 {
		return ApplyResult{}, ErrEmptyBatch
	}
	if b.Series.SeriesKind != SeriesKindTrade || b.Stream != StreamTradeCandles {
		return ApplyResult{}, fmt.Errorf("market: trade batch carries kind %q stream %q",
			string(b.Series.SeriesKind), string(b.Stream))
	}
	for i, c := range candles {
		if err := c.Validate(); err != nil {
			return ApplyResult{}, fmt.Errorf("candle %d: %w", i, err)
		}
		if !c.IsFinal {
			return ApplyResult{}, fmt.Errorf("candle %d: refusing to store a non-final bar", i)
		}
		if c.Series.Key() != b.Series.Key() {
			return ApplyResult{}, fmt.Errorf("candle %d: series does not match the batch", i)
		}
	}
	refs := make([]payloadRef, 0, len(candles)+len(gaps))
	for _, c := range candles {
		refs = append(refs, payloadRef{label: "trade candle", kind: string(c.Series.SeriesKind),
			timeframe: c.Series.Timeframe, open: c.OpenTime, closeExclusive: c.CloseTimeExclusive})
	}
	for _, g := range gaps {
		refs = append(refs, payloadRef{label: "gap", open: g.WindowOpen, closeExclusive: g.WindowCloseExclusive})
	}
	if err := s.requirePayloadInPermit(b, refs); err != nil {
		return ApplyResult{}, err
	}
	return s.runBatch(ctx, b, gaps, rateHeaders, func(ctx context.Context, tx pgx.Tx, seriesID int64) (ApplyResult, error) {
		var res ApplyResult
		for _, c := range candles {
			ins, dup, corr, err := upsertTradeCandle(ctx, tx, seriesID, c, b.ID)
			if err != nil {
				return ApplyResult{}, err
			}
			res.Inserted += ins
			res.Duplicates += dup
			res.Corrections += corr
		}
		return res, nil
	})
}

func upsertTradeCandle(ctx context.Context, tx pgx.Tx, seriesID int64, c TradeCandle, batchID string) (inserted, duplicate, corrected int, err error) {
	var (
		exRev                               int32
		exOpen, exHigh, exLow, exClose      string
		exBase, exQuote, exTakerB, exTakerQ string
		exTrades                            int64
	)
	row := tx.QueryRow(ctx, `
SELECT revision, open_price::text, high_price::text, low_price::text, close_price::text,
       base_volume::text, quote_volume::text, taker_buy_base::text, taker_buy_quote::text, trade_count
FROM market_trade_candles
WHERE series_id=$1 AND open_time_utc=$2 AND superseded_at_utc IS NULL`,
		seriesID, c.OpenTime.UTC())
	scanErr := row.Scan(&exRev, &exOpen, &exHigh, &exLow, &exClose, &exBase, &exQuote, &exTakerB, &exTakerQ, &exTrades)
	switch {
	case errors.Is(scanErr, pgx.ErrNoRows):
		if err := insertTradeCandleRow(ctx, tx, seriesID, c, c.Revision, batchID); err != nil {
			return 0, 0, 0, err
		}
		return 1, 0, 0, nil
	case scanErr != nil:
		return 0, 0, 0, fmt.Errorf("read existing candle: %w", scanErr)
	}

	same := sameDec(exOpen, c.Open) && sameDec(exHigh, c.High) && sameDec(exLow, c.Low) &&
		sameDec(exClose, c.Close) && sameDec(exBase, c.BaseVolume) && sameDec(exQuote, c.QuoteVolume) &&
		sameDec(exTakerB, c.TakerBuyBase) && sameDec(exTakerQ, c.TakerBuyQuote) && exTrades == c.TradeCount
	if same {
		return 0, 1, 0, nil
	}

	newRev := exRev + 1
	prev, err := json.Marshal(map[string]any{
		"revision": exRev, "open": exOpen, "high": exHigh, "low": exLow, "close": exClose,
		"base_volume": exBase, "quote_volume": exQuote, "trade_count": exTrades,
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("encode previous payload: %w", err)
	}
	next, err := json.Marshal(map[string]any{
		"revision": newRev, "open": c.Open.String(), "high": c.High.String(), "low": c.Low.String(),
		"close": c.Close.String(), "base_volume": c.BaseVolume.String(),
		"quote_volume": c.QuoteVolume.String(), "trade_count": c.TradeCount,
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("encode new payload: %w", err)
	}
	// supersededAt is the correction instant, taken from the DB clock for the
	// whole statement set, and kept distinct from the venue-claimed
	// observation times carried on the row itself (review finding D-9).
	supersededAt, err := correctionInstant(ctx, tx, c.Temporal.ObservedAt)
	if err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.Exec(ctx, `
UPDATE market_trade_candles SET superseded_at_utc = $4
WHERE series_id=$1 AND open_time_utc=$2 AND revision=$3`,
		seriesID, c.OpenTime.UTC(), exRev, supersededAt); err != nil {
		return 0, 0, 0, fmt.Errorf("supersede candle: %w", err)
	}
	if err := insertTradeCandleRow(ctx, tx, seriesID, c, newRev, batchID); err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO market_candle_corrections (series_id, series_kind, open_time_utc, from_revision, to_revision, reason, previous_payload, new_payload, recorded_at_utc)
VALUES ($1,'trade',$2,$3,$4,$5,$6,$7,$8)`,
		seriesID, c.OpenTime.UTC(), exRev, newRev,
		"venue payload changed for an already stored window", prev, next, supersededAt); err != nil {
		return 0, 0, 0, fmt.Errorf("record correction: %w", err)
	}
	return 1, 0, 1, nil
}

// correctionInstant returns the instant a supersede is recorded at.
//
// It is the database clock (one authoritative source for all rows in the
// transaction), but never earlier than the observation that caused the
// correction, so an as-of reader can never see a revision superseded before
// its replacement was even observed.
func correctionInstant(ctx context.Context, tx pgx.Tx, observedAt time.Time) (time.Time, error) {
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT NOW()`).Scan(&now); err != nil {
		return time.Time{}, fmt.Errorf("read transaction clock: %w", err)
	}
	now = now.UTC()
	if !observedAt.IsZero() && observedAt.UTC().After(now) {
		return observedAt.UTC(), nil
	}
	return now, nil
}

func insertTradeCandleRow(ctx context.Context, tx pgx.Tx, seriesID int64, c TradeCandle, revision int32, batchID string) error {
	open, err := SQLNumeric("open", c.Open)
	if err != nil {
		return err
	}
	high, err := SQLNumeric("high", c.High)
	if err != nil {
		return err
	}
	low, err := SQLNumeric("low", c.Low)
	if err != nil {
		return err
	}
	closePx, err := SQLNumeric("close", c.Close)
	if err != nil {
		return err
	}
	baseVol, err := SQLNumeric("base_volume", c.BaseVolume)
	if err != nil {
		return err
	}
	quoteVol, err := SQLNumeric("quote_volume", c.QuoteVolume)
	if err != nil {
		return err
	}
	takerBase, err := SQLNumeric("taker_buy_base", c.TakerBuyBase)
	if err != nil {
		return err
	}
	takerQuote, err := SQLNumeric("taker_buy_quote", c.TakerBuyQuote)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
INSERT INTO market_trade_candles (
    series_id, open_time_utc, close_time_exclusive_utc, revision,
    open_price, high_price, low_price, close_price,
    base_volume, quote_volume, trade_count, taker_buy_base, taker_buy_quote,
    is_final, provenance, source_kind,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
    source_payload_sha256, batch_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22)
ON CONFLICT (series_id, open_time_utc, revision) DO NOTHING`,
		seriesID, c.OpenTime.UTC(), c.CloseTimeExclusive.UTC(), revision,
		open, high, low, closePx,
		baseVol, quoteVol, c.TradeCount, takerBase, takerQuote,
		c.IsFinal, string(c.Series.Provenance), string(c.Series.SourceKind),
		c.Temporal.SourceEventTime.UTC(), c.Temporal.ObservedAt.UTC(), c.Temporal.IngestedAt.UTC(), c.Temporal.AvailabilityAt.UTC(),
		c.SourcePayloadSHA, nullIfEmpty(batchID))
	if err != nil {
		return fmt.Errorf("insert candle: %w", err)
	}
	return nil
}

// ---- mark candles ----

// ApplyMarkBatch writes mark-price candles atomically for the mark stream.
// There is no volume column and no volume field: a mark series can never
// carry a fabricated traded volume.
func (s *Store) ApplyMarkBatch(ctx context.Context, b Batch, candles []MarkCandle, gaps []Gap, rateHeaders map[string]string) (ApplyResult, error) {
	if len(candles) == 0 {
		return ApplyResult{}, ErrEmptyBatch
	}
	if b.Series.SeriesKind != SeriesKindMark || b.Stream != StreamMarkCandles {
		return ApplyResult{}, fmt.Errorf("market: mark batch carries kind %q stream %q",
			string(b.Series.SeriesKind), string(b.Stream))
	}
	for i, c := range candles {
		if err := c.Validate(); err != nil {
			return ApplyResult{}, fmt.Errorf("mark candle %d: %w", i, err)
		}
		if !c.IsFinal {
			return ApplyResult{}, fmt.Errorf("mark candle %d: refusing to store a non-final bar", i)
		}
		if c.Series.Key() != b.Series.Key() {
			return ApplyResult{}, fmt.Errorf("mark candle %d: series does not match the batch", i)
		}
	}
	refs := make([]payloadRef, 0, len(candles)+len(gaps))
	for _, c := range candles {
		refs = append(refs, payloadRef{label: "mark candle", kind: string(c.Series.SeriesKind),
			timeframe: c.Series.Timeframe, open: c.OpenTime, closeExclusive: c.CloseTimeExclusive})
	}
	for _, g := range gaps {
		refs = append(refs, payloadRef{label: "gap", open: g.WindowOpen, closeExclusive: g.WindowCloseExclusive})
	}
	if err := s.requirePayloadInPermit(b, refs); err != nil {
		return ApplyResult{}, err
	}
	return s.runBatch(ctx, b, gaps, rateHeaders, func(ctx context.Context, tx pgx.Tx, seriesID int64) (ApplyResult, error) {
		var res ApplyResult
		for _, c := range candles {
			ins, dup, corr, err := upsertMarkCandle(ctx, tx, seriesID, c, b.ID)
			if err != nil {
				return ApplyResult{}, err
			}
			res.Inserted += ins
			res.Duplicates += dup
			res.Corrections += corr
		}
		return res, nil
	})
}

func upsertMarkCandle(ctx context.Context, tx pgx.Tx, seriesID int64, c MarkCandle, batchID string) (inserted, duplicate, corrected int, err error) {
	var (
		exRev                          int32
		exOpen, exHigh, exLow, exClose string
	)
	row := tx.QueryRow(ctx, `
SELECT revision, open_price::text, high_price::text, low_price::text, close_price::text
FROM market_mark_candles
WHERE series_id=$1 AND open_time_utc=$2 AND superseded_at_utc IS NULL`,
		seriesID, c.OpenTime.UTC())
	scanErr := row.Scan(&exRev, &exOpen, &exHigh, &exLow, &exClose)
	switch {
	case errors.Is(scanErr, pgx.ErrNoRows):
		if err := insertMarkCandleRow(ctx, tx, seriesID, c, c.Revision, batchID); err != nil {
			return 0, 0, 0, err
		}
		return 1, 0, 0, nil
	case scanErr != nil:
		return 0, 0, 0, fmt.Errorf("read existing mark candle: %w", scanErr)
	}

	if sameDec(exOpen, c.Open) && sameDec(exHigh, c.High) && sameDec(exLow, c.Low) && sameDec(exClose, c.Close) {
		return 0, 1, 0, nil
	}

	newRev := exRev + 1
	prev, err := json.Marshal(map[string]any{
		"revision": exRev, "open": exOpen, "high": exHigh, "low": exLow, "close": exClose,
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("encode previous payload: %w", err)
	}
	next, err := json.Marshal(map[string]any{
		"revision": newRev, "open": c.Open.String(), "high": c.High.String(),
		"low": c.Low.String(), "close": c.Close.String(),
	})
	if err != nil {
		return 0, 0, 0, fmt.Errorf("encode new payload: %w", err)
	}
	supersededAt, err := correctionInstant(ctx, tx, c.Temporal.ObservedAt)
	if err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.Exec(ctx, `
UPDATE market_mark_candles SET superseded_at_utc = $4
WHERE series_id=$1 AND open_time_utc=$2 AND revision=$3`,
		seriesID, c.OpenTime.UTC(), exRev, supersededAt); err != nil {
		return 0, 0, 0, fmt.Errorf("supersede mark candle: %w", err)
	}
	if err := insertMarkCandleRow(ctx, tx, seriesID, c, newRev, batchID); err != nil {
		return 0, 0, 0, err
	}
	if _, err := tx.Exec(ctx, `
INSERT INTO market_candle_corrections (series_id, series_kind, open_time_utc, from_revision, to_revision, reason, previous_payload, new_payload, recorded_at_utc)
VALUES ($1,'mark',$2,$3,$4,$5,$6,$7,$8)`,
		seriesID, c.OpenTime.UTC(), exRev, newRev,
		"venue mark payload changed for an already stored window", prev, next, supersededAt); err != nil {
		return 0, 0, 0, fmt.Errorf("record mark correction: %w", err)
	}
	return 1, 0, 1, nil
}

func insertMarkCandleRow(ctx context.Context, tx pgx.Tx, seriesID int64, c MarkCandle, revision int32, batchID string) error {
	open, err := SQLNumeric("open", c.Open)
	if err != nil {
		return err
	}
	high, err := SQLNumeric("high", c.High)
	if err != nil {
		return err
	}
	low, err := SQLNumeric("low", c.Low)
	if err != nil {
		return err
	}
	closePx, err := SQLNumeric("close", c.Close)
	if err != nil {
		return err
	}
	_, err = tx.Exec(ctx, `
INSERT INTO market_mark_candles (
    series_id, open_time_utc, close_time_exclusive_utc, revision,
    open_price, high_price, low_price, close_price,
    is_final, provenance, source_kind,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
    source_payload_sha256, batch_id)
VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (series_id, open_time_utc, revision) DO NOTHING`,
		seriesID, c.OpenTime.UTC(), c.CloseTimeExclusive.UTC(), revision,
		open, high, low, closePx,
		c.IsFinal, string(c.Series.Provenance), string(c.Series.SourceKind),
		c.Temporal.SourceEventTime.UTC(), c.Temporal.ObservedAt.UTC(), c.Temporal.IngestedAt.UTC(), c.Temporal.AvailabilityAt.UTC(),
		c.SourcePayloadSHA, nullIfEmpty(batchID))
	if err != nil {
		return fmt.Errorf("insert mark candle: %w", err)
	}
	return nil
}

// ---- funding events ----

// ApplyFundingBatch writes actual funding events atomically.
//
// Funding is symbol-scoped at the venue, so the rows are not series rows. The
// watermark for this stream is anchored to the symbol's trade/1m series row,
// which is the registered identity for the instrument; the anchor is
// bookkeeping only and never turns funding into OHLCV.
func (s *Store) ApplyFundingBatch(ctx context.Context, b Batch, events []FundingEvent, rateHeaders map[string]string) (ApplyResult, error) {
	if len(events) == 0 {
		return ApplyResult{}, ErrEmptyBatch
	}
	if b.Stream != StreamFunding {
		return ApplyResult{}, fmt.Errorf("market: funding batch carries stream %q", string(b.Stream))
	}
	for i, e := range events {
		if err := e.Validate(); err != nil {
			return ApplyResult{}, fmt.Errorf("funding event %d: %w", i, err)
		}
		if e.Environment == EnvironmentDemoExecution || e.SourceKind == SourceDemoRESTPrivate {
			return ApplyResult{}, ErrDemoAsPublicHistory
		}
	}
	refs := make([]payloadRef, 0, len(events))
	for _, e := range events {
		refs = append(refs, payloadRef{label: "funding event", open: e.FundingTime})
	}
	if err := s.requirePayloadInPermit(b, refs); err != nil {
		return ApplyResult{}, err
	}
	return s.runBatch(ctx, b, nil, rateHeaders, func(ctx context.Context, tx pgx.Tx, _ int64) (ApplyResult, error) {
		var res ApplyResult
		for _, e := range events {
			ins, dup, err := upsertFundingEvent(ctx, tx, e, b.ID)
			if err != nil {
				return ApplyResult{}, err
			}
			res.Inserted += ins
			res.Duplicates += dup
		}
		return res, nil
	})
}

func upsertFundingEvent(ctx context.Context, tx pgx.Tx, e FundingEvent, batchID string) (inserted, duplicate int, err error) {
	rate, err := SQLFundingRate("funding_rate", e.FundingRate)
	if err != nil {
		return 0, 0, err
	}
	var markPx any
	if e.MarkPrice != nil {
		s, err := SQLNumeric("mark_price", *e.MarkPrice)
		if err != nil {
			return 0, 0, err
		}
		markPx = s
	}
	var interval any
	if e.IntervalSincePreviousSeconds != nil {
		interval = *e.IntervalSincePreviousSeconds
	}
	ct, err := tx.Exec(ctx, `
INSERT INTO market_funding_events (
    exchange, market_type, symbol, contract_type, environment, source_kind,
    settlement_kind, funding_time_utc, funding_rate, mark_price,
    interval_since_previous_seconds, revision,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
    source_payload_sha256, batch_id)
VALUES ('binance',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (symbol, market_type, contract_type, environment, settlement_kind, funding_time_utc, revision)
DO NOTHING`,
		string(e.MarketType), e.Symbol, string(e.ContractType), string(e.Environment), string(e.SourceKind),
		string(e.Settlement), e.FundingTime.UTC(), rate, markPx, interval, e.Revision,
		e.Temporal.SourceEventTime.UTC(), e.Temporal.ObservedAt.UTC(), e.Temporal.IngestedAt.UTC(), e.Temporal.AvailabilityAt.UTC(),
		e.SourcePayloadSHA, nullIfEmpty(batchID))
	if err != nil {
		return 0, 0, fmt.Errorf("insert funding event: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return 0, 1, nil
	}
	return 1, 0, nil
}

// ---- open interest ----

// ApplyOpenInterestBatch writes venue observations and, separately, locally
// derived aggregates, in one transaction for the open-interest stream.
//
// Observations and aggregates go to different tables, both carry an explicit
// unit, and a batch that mixes units is rejected rather than silently summed.
func (s *Store) ApplyOpenInterestBatch(ctx context.Context, b Batch, obs []OpenInterestObservation, aggs []OpenInterestAggregate, gaps []Gap, rateHeaders map[string]string) (ApplyResult, error) {
	if len(obs) == 0 && len(aggs) == 0 {
		return ApplyResult{}, ErrEmptyBatch
	}
	if b.Stream != StreamOpenInterest {
		return ApplyResult{}, fmt.Errorf("market: open interest batch carries stream %q", string(b.Stream))
	}
	var unit OIUnit
	for i, o := range obs {
		if err := o.Validate(); err != nil {
			return ApplyResult{}, fmt.Errorf("open interest observation %d: %w", i, err)
		}
		if unit == "" {
			unit = o.Unit
		} else if o.Unit != unit {
			return ApplyResult{}, ErrUnitMismatch
		}
	}
	for i, a := range aggs {
		if err := a.Validate(); err != nil {
			return ApplyResult{}, fmt.Errorf("open interest aggregate %d: %w", i, err)
		}
		if unit != "" && a.Unit != unit {
			return ApplyResult{}, ErrUnitMismatch
		}
	}
	refs := make([]payloadRef, 0, len(obs)+len(aggs)+len(gaps))
	for _, o := range obs {
		refs = append(refs, payloadRef{label: "open interest observation", open: o.ObservedEventAt})
	}
	for _, a := range aggs {
		refs = append(refs, payloadRef{label: "open interest aggregate",
			open: a.WindowOpen, closeExclusive: a.WindowCloseExclusive})
	}
	for _, g := range gaps {
		refs = append(refs, payloadRef{label: "gap", open: g.WindowOpen, closeExclusive: g.WindowCloseExclusive})
	}
	if err := s.requirePayloadInPermit(b, refs); err != nil {
		return ApplyResult{}, err
	}
	return s.runBatch(ctx, b, gaps, rateHeaders, func(ctx context.Context, tx pgx.Tx, _ int64) (ApplyResult, error) {
		var res ApplyResult
		for _, o := range obs {
			ins, dup, err := upsertOIObservation(ctx, tx, o, b.ID)
			if err != nil {
				return ApplyResult{}, err
			}
			res.Inserted += ins
			res.Duplicates += dup
		}
		for _, a := range aggs {
			ins, dup, err := upsertOIAggregate(ctx, tx, a)
			if err != nil {
				return ApplyResult{}, err
			}
			res.Inserted += ins
			res.Duplicates += dup
		}
		return res, nil
	})
}

func upsertOIObservation(ctx context.Context, tx pgx.Tx, o OpenInterestObservation, batchID string) (inserted, duplicate int, err error) {
	var base, quote any
	if o.OpenInterestBase != nil {
		s, err := SQLNumeric("open_interest_base", *o.OpenInterestBase)
		if err != nil {
			return 0, 0, err
		}
		base = s
	}
	if o.OpenInterestQuote != nil {
		s, err := SQLNumeric("open_interest_quote", *o.OpenInterestQuote)
		if err != nil {
			return 0, 0, err
		}
		quote = s
	}
	ct, err := tx.Exec(ctx, `
INSERT INTO market_open_interest_observations (
    exchange, market_type, symbol, contract_type, environment, source_kind,
    period, observed_event_at_utc, open_interest_base, open_interest_quote,
    unit, revision,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
    source_payload_sha256, batch_id)
VALUES ('binance',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (symbol, market_type, contract_type, period, observed_event_at_utc, unit, revision)
DO NOTHING`,
		string(o.MarketType), o.Symbol, string(o.ContractType), string(o.Environment), string(o.SourceKind),
		o.Period, o.ObservedEventAt.UTC(), base, quote, string(o.Unit), o.Revision,
		o.Temporal.SourceEventTime.UTC(), o.Temporal.ObservedAt.UTC(), o.Temporal.IngestedAt.UTC(), o.Temporal.AvailabilityAt.UTC(),
		o.SourcePayloadSHA, nullIfEmpty(batchID))
	if err != nil {
		return 0, 0, fmt.Errorf("insert open interest observation: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return 0, 1, nil
	}
	return 1, 0, nil
}

func upsertOIAggregate(ctx context.Context, tx pgx.Tx, a OpenInterestAggregate) (inserted, duplicate int, err error) {
	first, err := SQLNumeric("first", a.First)
	if err != nil {
		return 0, 0, err
	}
	last, err := SQLNumeric("last", a.Last)
	if err != nil {
		return 0, 0, err
	}
	minV, err := SQLNumeric("min", a.Min)
	if err != nil {
		return 0, 0, err
	}
	maxV, err := SQLNumeric("max", a.Max)
	if err != nil {
		return 0, 0, err
	}
	ct, err := tx.Exec(ctx, `
INSERT INTO market_open_interest_aggregates (
    exchange, market_type, symbol, contract_type, timeframe,
    window_open_utc, window_close_exclusive_utc, unit, observation_count,
    first_value, last_value, min_value, max_value, provenance,
    source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc)
VALUES ('binance',$1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17)
ON CONFLICT (symbol, market_type, contract_type, timeframe, window_open_utc, unit)
DO NOTHING`,
		string(a.MarketType), a.Symbol, string(a.ContractType), a.Timeframe,
		a.WindowOpen.UTC(), a.WindowCloseExclusive.UTC(), string(a.Unit), a.ObservationCount,
		first, last, minV, maxV, string(a.Provenance),
		a.Temporal.SourceEventTime.UTC(), a.Temporal.ObservedAt.UTC(), a.Temporal.IngestedAt.UTC(), a.Temporal.AvailabilityAt.UTC())
	if err != nil {
		return 0, 0, fmt.Errorf("insert open interest aggregate: %w", err)
	}
	if ct.RowsAffected() == 0 {
		return 0, 1, nil
	}
	return 1, 0, nil
}

func nullIfEmpty(s string) any {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return s
}

func sameDec(stored string, incoming Dec) bool {
	d, err := ParseDec(stored)
	if err != nil {
		return false
	}
	return EqualDec(d, incoming)
}

// ---- read-only structured interfaces ----

// Snapshot is a point-in-time, read-only view of one trade series.
type Snapshot struct {
	Series SeriesIdentity
	AsOf   time.Time
	// Candles contains only rows whose availability_at <= AsOf, at their
	// current revision as of that instant.
	Candles []TradeCandle
	// LatestCloseExclusive is the newest window end included.
	LatestCloseExclusive time.Time
	// StalenessSeconds is AsOf minus LatestCloseExclusive, or -1 when empty.
	StalenessSeconds int64
	// Units documents what the numbers mean for a consumer.
	Units SnapshotUnits
}

// MarkSnapshot is a point-in-time view of one mark series. It is a distinct
// type with no volume anywhere, so a consumer cannot mistake it for traded
// activity.
type MarkSnapshot struct {
	Series               SeriesIdentity
	AsOf                 time.Time
	Candles              []MarkCandle
	LatestCloseExclusive time.Time
	StalenessSeconds     int64
	Units                SnapshotUnits
}

// FundingSnapshot is a point-in-time view of actual funding events.
type FundingSnapshot struct {
	Symbol           string
	AsOf             time.Time
	Events           []FundingEvent
	LatestFundingAt  time.Time
	StalenessSeconds int64
	// IntervalSecondsObserved lists the distinct observed intervals between
	// consecutive events, so a consumer can see the real cadence instead of
	// assuming a fixed schedule.
	IntervalSecondsObserved []int64
	Units                   SnapshotUnits
}

// OpenInterestSnapshot is a point-in-time view of venue observations.
type OpenInterestSnapshot struct {
	Symbol           string
	Period           string
	Unit             OIUnit
	AsOf             time.Time
	Observations     []OpenInterestObservation
	LatestObservedAt time.Time
	StalenessSeconds int64
	Units            SnapshotUnits
}

// OpenInterestAggregateSnapshot is a point-in-time view of locally derived
// aggregates. It is a separate type from the observation snapshot so the two
// can never be confused by a consumer.
type OpenInterestAggregateSnapshot struct {
	Symbol               string
	Timeframe            string
	Unit                 OIUnit
	AsOf                 time.Time
	Aggregates           []OpenInterestAggregate
	LatestCloseExclusive time.Time
	StalenessSeconds     int64
	Units                SnapshotUnits
}

// SnapshotUnits names the unit of every numeric field served.
type SnapshotUnits struct {
	Price        string
	BaseVolume   string
	QuoteVolume  string
	FundingRate  string
	OpenInterest string
	TimeBasis    string
}

// unitsOf resolves the base and quote unit names of the asset a ROW or REQUEST
// names. Units are never taken from the active asset: a BTC row read back
// through this reader reports BTC units, and an XAU row reports XAU units, so
// stored history can never be relabelled by a later asset change. An
// unrecognised symbol yields explicitly unknown units rather than a guess.
func unitsOf(symbol string) (base, quote string) {
	a, err := LookupAsset(symbol)
	if err != nil {
		return "unknown base unit (unrecognised symbol)", "unknown quote unit (unrecognised symbol)"
	}
	return a.BaseUnit, a.QuoteUnit
}

// DefaultUnits describes a trade series, with units taken from the identity of
// the series being read.
func DefaultUnits(id SeriesIdentity) SnapshotUnits {
	base, quote := unitsOf(id.Symbol)
	return SnapshotUnits{
		Price:       quote + " per " + base,
		BaseVolume:  base,
		QuoteVolume: quote,
		TimeBasis:   "UTC, open inclusive, close exclusive",
	}
}

// MarkUnits describes a mark series, with units taken from the identity of the
// series being read. There is no volume unit because a mark series has no
// volume at all.
func MarkUnits(id SeriesIdentity) SnapshotUnits {
	base, quote := unitsOf(id.Symbol)
	return SnapshotUnits{
		Price:     quote + " per " + base + " (mark price, not traded price)",
		TimeBasis: "UTC, open inclusive, close exclusive",
	}
}

// FundingUnits describes funding rows for the symbol being read.
func FundingUnits(symbol string) SnapshotUnits {
	base, quote := unitsOf(symbol)
	return SnapshotUnits{
		Price:       quote + " per " + base + " (mark price at funding, when supplied)",
		FundingRate: "fraction per funding event (not annualized, not a percentage)",
		TimeBasis:   "UTC instants of actual venue funding events; interval observed, never assumed",
	}
}

// OpenInterestUnits describes open-interest rows of the given unit for the
// symbol being read.
func OpenInterestUnits(symbol string, u OIUnit) SnapshotUnits {
	base, quote := unitsOf(symbol)
	unit := "unknown"
	switch u {
	case OIUnitBaseContracts:
		unit = base + " (base contracts)"
	case OIUnitQuoteUSDT:
		unit = quote + " (quote notional)"
	}
	return SnapshotUnits{
		OpenInterest: unit,
		TimeBasis:    "UTC; observations are venue instants, aggregates are finalized UTC windows",
	}
}

// SnapshotReader is the read-only interface exposed to downstream phases.
// No method mutates, and every implementation uses a read-only transaction.
type SnapshotReader interface {
	TradeCandlesAsOf(ctx context.Context, id SeriesIdentity, from, toExclusive, asOf time.Time) (Snapshot, error)
	MarkCandlesAsOf(ctx context.Context, id SeriesIdentity, from, toExclusive, asOf time.Time) (MarkSnapshot, error)
	FundingEventsAsOf(ctx context.Context, symbol string, from, toExclusive, asOf time.Time) (FundingSnapshot, error)
	OpenInterestAsOf(ctx context.Context, symbol, period string, unit OIUnit, from, toExclusive, asOf time.Time) (OpenInterestSnapshot, error)
	OpenInterestAggregatesAsOf(ctx context.Context, symbol, timeframe string, unit OIUnit, from, toExclusive, asOf time.Time) (OpenInterestAggregateSnapshot, error)
}

// readOnlyTx opens a read-only transaction for snapshot reads.
func (s *Store) readOnlyTx(ctx context.Context) (pgx.Tx, error) {
	if s.pool == nil {
		return nil, ErrNoPool
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{AccessMode: pgx.ReadOnly})
	if err != nil {
		return nil, fmt.Errorf("begin read-only snapshot: %w", err)
	}
	return tx, nil
}

// TradeCandlesAsOf returns finalized trade candles visible at asOf.
func (s *Store) TradeCandlesAsOf(ctx context.Context, id SeriesIdentity, from, toExclusive, asOf time.Time) (Snapshot, error) {
	out := Snapshot{Series: id, AsOf: asOf.UTC(), StalenessSeconds: -1, Units: DefaultUnits(id)}
	if err := id.Validate(); err != nil {
		return out, err
	}
	if id.SeriesKind != SeriesKindTrade {
		return out, fmt.Errorf("market: trade snapshot requested for series kind %q", string(id.SeriesKind))
	}
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
SELECT c.open_time_utc, c.close_time_exclusive_utc, c.revision,
       c.open_price::text, c.high_price::text, c.low_price::text, c.close_price::text,
       c.base_volume::text, c.quote_volume::text, c.trade_count,
       c.taker_buy_base::text, c.taker_buy_quote::text,
       c.provenance, c.source_kind,
       c.source_event_time_utc, c.observed_at_utc, c.ingested_at_utc, c.availability_at_utc,
       c.source_payload_sha256
FROM market_trade_candles c
JOIN market_series s ON s.series_id = c.series_id
WHERE s.exchange=$1 AND s.market_type=$2 AND s.symbol=$3 AND s.contract_type=$4
  AND s.series_kind=$5 AND s.timeframe=$6 AND s.environment=$7
  AND c.open_time_utc >= $8 AND c.open_time_utc < $9
  AND c.availability_at_utc <= $10
  AND c.is_final
  AND (c.superseded_at_utc IS NULL OR c.superseded_at_utc > $10)
ORDER BY c.open_time_utc, c.revision DESC`,
		string(id.Exchange), string(id.MarketType), id.Symbol, string(id.ContractType),
		string(id.SeriesKind), id.Timeframe, string(id.Environment),
		from.UTC(), toExclusive.UTC(), asOf.UTC())
	if err != nil {
		return out, fmt.Errorf("query snapshot: %w", err)
	}
	defer rows.Close()

	seenOpen := map[int64]bool{}
	for rows.Next() {
		var (
			openT, closeT, srcT, obsT, ingT, availT                  time.Time
			rev                                                      int32
			o, h, l, cl, bv, qv, tb, tq, provenance, sourceKind, sha string
			trades                                                   int64
		)
		if err := rows.Scan(&openT, &closeT, &rev, &o, &h, &l, &cl, &bv, &qv, &trades, &tb, &tq,
			&provenance, &sourceKind, &srcT, &obsT, &ingT, &availT, &sha); err != nil {
			return out, fmt.Errorf("scan snapshot row: %w", err)
		}
		// Highest visible revision wins; later duplicates for the same window
		// are older revisions because of the ORDER BY.
		if seenOpen[openT.UTC().UnixMilli()] {
			continue
		}
		seenOpen[openT.UTC().UnixMilli()] = true

		series := id
		series.Provenance = Provenance(provenance)
		series.SourceKind = SourceKind(sourceKind)
		candle := TradeCandle{
			Series:             series,
			OpenTime:           openT.UTC(),
			CloseTimeExclusive: closeT.UTC(),
			TradeCount:         trades,
			IsFinal:            true,
			Revision:           rev,
			SourcePayloadSHA:   sha,
			Temporal: Temporal{SourceEventTime: srcT.UTC(), ObservedAt: obsT.UTC(),
				IngestedAt: ingT.UTC(), AvailabilityAt: availT.UTC()},
		}
		for _, f := range []struct {
			dst *Dec
			src string
		}{
			{&candle.Open, o}, {&candle.High, h}, {&candle.Low, l}, {&candle.Close, cl},
			{&candle.BaseVolume, bv}, {&candle.QuoteVolume, qv},
			{&candle.TakerBuyBase, tb}, {&candle.TakerBuyQuote, tq},
		} {
			v, perr := ParseDec(f.src)
			if perr != nil {
				return out, perr
			}
			*f.dst = v
		}
		out.Candles = append(out.Candles, candle)
		if closeT.UTC().After(out.LatestCloseExclusive) {
			out.LatestCloseExclusive = closeT.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("snapshot rows: %w", err)
	}
	if !out.LatestCloseExclusive.IsZero() {
		out.StalenessSeconds = int64(out.AsOf.Sub(out.LatestCloseExclusive) / time.Second)
	}
	return out, nil
}

// MarkCandlesAsOf returns finalized mark candles visible at asOf.
func (s *Store) MarkCandlesAsOf(ctx context.Context, id SeriesIdentity, from, toExclusive, asOf time.Time) (MarkSnapshot, error) {
	out := MarkSnapshot{Series: id, AsOf: asOf.UTC(), StalenessSeconds: -1, Units: MarkUnits(id)}
	if err := id.Validate(); err != nil {
		return out, err
	}
	if id.SeriesKind != SeriesKindMark {
		return out, fmt.Errorf("market: mark snapshot requested for series kind %q", string(id.SeriesKind))
	}
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
SELECT c.open_time_utc, c.close_time_exclusive_utc, c.revision,
       c.open_price::text, c.high_price::text, c.low_price::text, c.close_price::text,
       c.provenance, c.source_kind,
       c.source_event_time_utc, c.observed_at_utc, c.ingested_at_utc, c.availability_at_utc,
       c.source_payload_sha256
FROM market_mark_candles c
JOIN market_series s ON s.series_id = c.series_id
WHERE s.exchange=$1 AND s.market_type=$2 AND s.symbol=$3 AND s.contract_type=$4
  AND s.series_kind=$5 AND s.timeframe=$6 AND s.environment=$7
  AND c.open_time_utc >= $8 AND c.open_time_utc < $9
  AND c.availability_at_utc <= $10
  AND c.is_final
  AND (c.superseded_at_utc IS NULL OR c.superseded_at_utc > $10)
ORDER BY c.open_time_utc, c.revision DESC`,
		string(id.Exchange), string(id.MarketType), id.Symbol, string(id.ContractType),
		string(id.SeriesKind), id.Timeframe, string(id.Environment),
		from.UTC(), toExclusive.UTC(), asOf.UTC())
	if err != nil {
		return out, fmt.Errorf("query mark snapshot: %w", err)
	}
	defer rows.Close()

	seen := map[int64]bool{}
	for rows.Next() {
		var (
			openT, closeT, srcT, obsT, ingT, availT  time.Time
			rev                                      int32
			o, h, l, cl, provenance, sourceKind, sha string
		)
		if err := rows.Scan(&openT, &closeT, &rev, &o, &h, &l, &cl,
			&provenance, &sourceKind, &srcT, &obsT, &ingT, &availT, &sha); err != nil {
			return out, fmt.Errorf("scan mark snapshot row: %w", err)
		}
		if seen[openT.UTC().UnixMilli()] {
			continue
		}
		seen[openT.UTC().UnixMilli()] = true

		series := id
		series.Provenance = Provenance(provenance)
		series.SourceKind = SourceKind(sourceKind)
		candle := MarkCandle{
			Series:             series,
			OpenTime:           openT.UTC(),
			CloseTimeExclusive: closeT.UTC(),
			IsFinal:            true,
			Revision:           rev,
			SourcePayloadSHA:   sha,
			Temporal: Temporal{SourceEventTime: srcT.UTC(), ObservedAt: obsT.UTC(),
				IngestedAt: ingT.UTC(), AvailabilityAt: availT.UTC()},
		}
		for _, f := range []struct {
			dst *Dec
			src string
		}{{&candle.Open, o}, {&candle.High, h}, {&candle.Low, l}, {&candle.Close, cl}} {
			v, perr := ParseDec(f.src)
			if perr != nil {
				return out, perr
			}
			*f.dst = v
		}
		out.Candles = append(out.Candles, candle)
		if closeT.UTC().After(out.LatestCloseExclusive) {
			out.LatestCloseExclusive = closeT.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("mark snapshot rows: %w", err)
	}
	if !out.LatestCloseExclusive.IsZero() {
		out.StalenessSeconds = int64(out.AsOf.Sub(out.LatestCloseExclusive) / time.Second)
	}
	return out, nil
}

// FundingEventsAsOf returns settled funding events visible at asOf.
func (s *Store) FundingEventsAsOf(ctx context.Context, symbol string, from, toExclusive, asOf time.Time) (FundingSnapshot, error) {
	out := FundingSnapshot{Symbol: symbol, AsOf: asOf.UTC(), StalenessSeconds: -1, Units: FundingUnits(symbol)}
	// A READ may name the active asset or a historical read-only asset; only
	// collection and writing are active-only.
	if _, err := LookupAsset(symbol); err != nil {
		return out, err
	}
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
SELECT funding_time_utc, funding_rate::text, mark_price::text, settlement_kind,
       interval_since_previous_seconds, revision, source_kind, environment, market_type, contract_type,
       source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
       COALESCE(source_payload_sha256, '')
FROM market_funding_events
WHERE symbol=$1
  AND funding_time_utc >= $2 AND funding_time_utc < $3
  AND availability_at_utc <= $4
  AND (superseded_at_utc IS NULL OR superseded_at_utc > $4)
ORDER BY funding_time_utc, revision DESC`,
		symbol, from.UTC(), toExclusive.UTC(), asOf.UTC())
	if err != nil {
		return out, fmt.Errorf("query funding snapshot: %w", err)
	}
	defer rows.Close()

	seen := map[string]bool{}
	intervals := map[int64]bool{}
	for rows.Next() {
		var (
			fundingAt, srcT, obsT, ingT, availT     time.Time
			rate                                    string
			markPx                                  *string
			settlement, sourceKind, env, mkt, ctype string
			interval                                *int64
			rev                                     int32
			sha                                     string
		)
		if err := rows.Scan(&fundingAt, &rate, &markPx, &settlement, &interval, &rev,
			&sourceKind, &env, &mkt, &ctype, &srcT, &obsT, &ingT, &availT, &sha); err != nil {
			return out, fmt.Errorf("scan funding row: %w", err)
		}
		key := fmt.Sprintf("%d|%s", fundingAt.UTC().UnixMilli(), settlement)
		if seen[key] {
			continue
		}
		seen[key] = true

		e := FundingEvent{
			Symbol:                       symbol,
			MarketType:                   MarketType(mkt),
			ContractType:                 ContractType(ctype),
			Environment:                  Environment(env),
			SourceKind:                   SourceKind(sourceKind),
			FundingTime:                  fundingAt.UTC(),
			Settlement:                   FundingSettlement(settlement),
			IntervalSincePreviousSeconds: interval,
			Revision:                     rev,
			SourcePayloadSHA:             sha,
			Temporal: Temporal{SourceEventTime: srcT.UTC(), ObservedAt: obsT.UTC(),
				IngestedAt: ingT.UTC(), AvailabilityAt: availT.UTC()},
		}
		v, perr := ParseDec(rate)
		if perr != nil {
			return out, perr
		}
		e.FundingRate = v
		if markPx != nil {
			mp, perr := ParseDec(*markPx)
			if perr != nil {
				return out, perr
			}
			e.MarkPrice = &mp
		}
		if interval != nil {
			intervals[*interval] = true
		}
		out.Events = append(out.Events, e)
		if fundingAt.UTC().After(out.LatestFundingAt) {
			out.LatestFundingAt = fundingAt.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("funding rows: %w", err)
	}
	for v := range intervals {
		out.IntervalSecondsObserved = append(out.IntervalSecondsObserved, v)
	}
	sortInt64(out.IntervalSecondsObserved)
	if !out.LatestFundingAt.IsZero() {
		out.StalenessSeconds = int64(out.AsOf.Sub(out.LatestFundingAt) / time.Second)
	}
	return out, nil
}

func sortInt64(v []int64) {
	for i := 1; i < len(v); i++ {
		for j := i; j > 0 && v[j-1] > v[j]; j-- {
			v[j-1], v[j] = v[j], v[j-1]
		}
	}
}

// OpenInterestAsOf returns venue open-interest observations visible at asOf.
func (s *Store) OpenInterestAsOf(ctx context.Context, symbol, period string, unit OIUnit, from, toExclusive, asOf time.Time) (OpenInterestSnapshot, error) {
	out := OpenInterestSnapshot{Symbol: symbol, Period: period, Unit: unit,
		AsOf: asOf.UTC(), StalenessSeconds: -1, Units: OpenInterestUnits(symbol, unit)}
	if _, err := LookupAsset(symbol); err != nil {
		return out, err
	}
	if unit != OIUnitBaseContracts && unit != OIUnitQuoteUSDT {
		return out, fmt.Errorf("market: open interest snapshot needs an explicit unit")
	}
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
SELECT observed_event_at_utc, open_interest_base::text, open_interest_quote::text,
       revision, source_kind, environment, market_type, contract_type,
       source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc,
       COALESCE(source_payload_sha256, '')
FROM market_open_interest_observations
WHERE symbol=$1 AND period=$2 AND unit=$3
  AND observed_event_at_utc >= $4 AND observed_event_at_utc < $5
  AND availability_at_utc <= $6
  AND (superseded_at_utc IS NULL OR superseded_at_utc > $6)
ORDER BY observed_event_at_utc, revision DESC`,
		symbol, period, string(unit), from.UTC(), toExclusive.UTC(), asOf.UTC())
	if err != nil {
		return out, fmt.Errorf("query open interest snapshot: %w", err)
	}
	defer rows.Close()

	seen := map[int64]bool{}
	for rows.Next() {
		var (
			eventAt, srcT, obsT, ingT, availT time.Time
			base, quote                       *string
			rev                               int32
			sourceKind, env, mkt, ctype, sha  string
		)
		if err := rows.Scan(&eventAt, &base, &quote, &rev, &sourceKind, &env, &mkt, &ctype,
			&srcT, &obsT, &ingT, &availT, &sha); err != nil {
			return out, fmt.Errorf("scan open interest row: %w", err)
		}
		if seen[eventAt.UTC().UnixMilli()] {
			continue
		}
		seen[eventAt.UTC().UnixMilli()] = true

		o := OpenInterestObservation{
			Symbol:           symbol,
			MarketType:       MarketType(mkt),
			ContractType:     ContractType(ctype),
			Environment:      Environment(env),
			SourceKind:       SourceKind(sourceKind),
			Period:           period,
			ObservedEventAt:  eventAt.UTC(),
			Unit:             unit,
			Revision:         rev,
			SourcePayloadSHA: sha,
			Temporal: Temporal{SourceEventTime: srcT.UTC(), ObservedAt: obsT.UTC(),
				IngestedAt: ingT.UTC(), AvailabilityAt: availT.UTC()},
		}
		if base != nil {
			v, perr := ParseDec(*base)
			if perr != nil {
				return out, perr
			}
			o.OpenInterestBase = &v
		}
		if quote != nil {
			v, perr := ParseDec(*quote)
			if perr != nil {
				return out, perr
			}
			o.OpenInterestQuote = &v
		}
		out.Observations = append(out.Observations, o)
		if eventAt.UTC().After(out.LatestObservedAt) {
			out.LatestObservedAt = eventAt.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("open interest rows: %w", err)
	}
	if !out.LatestObservedAt.IsZero() {
		out.StalenessSeconds = int64(out.AsOf.Sub(out.LatestObservedAt) / time.Second)
	}
	return out, nil
}

// OpenInterestAggregatesAsOf returns locally derived aggregates visible at asOf.
func (s *Store) OpenInterestAggregatesAsOf(ctx context.Context, symbol, timeframe string, unit OIUnit, from, toExclusive, asOf time.Time) (OpenInterestAggregateSnapshot, error) {
	out := OpenInterestAggregateSnapshot{Symbol: symbol, Timeframe: timeframe, Unit: unit,
		AsOf: asOf.UTC(), StalenessSeconds: -1, Units: OpenInterestUnits(symbol, unit)}
	if _, err := LookupAsset(symbol); err != nil {
		return out, err
	}
	if _, err := ParseTimeframe(timeframe); err != nil {
		return out, err
	}
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	rows, err := tx.Query(ctx, `
SELECT window_open_utc, window_close_exclusive_utc, observation_count,
       first_value::text, last_value::text, min_value::text, max_value::text,
       provenance, market_type, contract_type,
       source_event_time_utc, observed_at_utc, ingested_at_utc, availability_at_utc
FROM market_open_interest_aggregates
WHERE symbol=$1 AND timeframe=$2 AND unit=$3
  AND window_open_utc >= $4 AND window_open_utc < $5
  AND availability_at_utc <= $6
ORDER BY window_open_utc`,
		symbol, timeframe, string(unit), from.UTC(), toExclusive.UTC(), asOf.UTC())
	if err != nil {
		return out, fmt.Errorf("query open interest aggregates: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var (
			openT, closeT, srcT, obsT, ingT, availT time.Time
			count                                   int
			first, last, minV, maxV                 string
			provenance, mkt, ctype                  string
		)
		if err := rows.Scan(&openT, &closeT, &count, &first, &last, &minV, &maxV,
			&provenance, &mkt, &ctype, &srcT, &obsT, &ingT, &availT); err != nil {
			return out, fmt.Errorf("scan open interest aggregate: %w", err)
		}
		a := OpenInterestAggregate{
			Symbol:               symbol,
			MarketType:           MarketType(mkt),
			ContractType:         ContractType(ctype),
			Timeframe:            timeframe,
			WindowOpen:           openT.UTC(),
			WindowCloseExclusive: closeT.UTC(),
			Unit:                 unit,
			ObservationCount:     count,
			Provenance:           Provenance(provenance),
			Temporal: Temporal{SourceEventTime: srcT.UTC(), ObservedAt: obsT.UTC(),
				IngestedAt: ingT.UTC(), AvailabilityAt: availT.UTC()},
		}
		for _, f := range []struct {
			dst *Dec
			src string
		}{{&a.First, first}, {&a.Last, last}, {&a.Min, minV}, {&a.Max, maxV}} {
			v, perr := ParseDec(f.src)
			if perr != nil {
				return out, perr
			}
			*f.dst = v
		}
		out.Aggregates = append(out.Aggregates, a)
		if closeT.UTC().After(out.LatestCloseExclusive) {
			out.LatestCloseExclusive = closeT.UTC()
		}
	}
	if err := rows.Err(); err != nil {
		return out, fmt.Errorf("open interest aggregate rows: %w", err)
	}
	if !out.LatestCloseExclusive.IsZero() {
		out.StalenessSeconds = int64(out.AsOf.Sub(out.LatestCloseExclusive) / time.Second)
	}
	return out, nil
}

// Watermarks returns the current watermark for a series and stream, without
// creating anything: a missing series is reported, not registered.
func (s *Store) Watermarks(ctx context.Context, id SeriesIdentity, stream StreamKind) (Watermark, error) {
	tx, err := s.readOnlyTx(ctx)
	if err != nil {
		return Watermark{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	seriesID, err := seriesIDTx(ctx, tx, id, false)
	if err != nil {
		return Watermark{}, err
	}
	w, err := readWatermarkTx(ctx, tx, seriesID, stream, false)
	if err != nil {
		return Watermark{}, err
	}
	w.Series = id
	return w, nil
}

// Gaps returns recorded gaps for a series, newest window last.
func (s *Store) Gaps(ctx context.Context, id SeriesIdentity, from, toExclusive time.Time) ([]Gap, error) {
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
SELECT timeframe, window_open_utc, window_close_exclusive_utc, reason, expected_bars, present_bars
FROM market_gaps
WHERE series_id=$1 AND window_open_utc >= $2 AND window_open_utc < $3
ORDER BY window_open_utc, reason`, seriesID, from.UTC(), toExclusive.UTC())
	if err != nil {
		return nil, fmt.Errorf("query gaps: %w", err)
	}
	defer rows.Close()

	var out []Gap
	for rows.Next() {
		var (
			tf, reason      string
			openT, closeT   time.Time
			expected, prese int
		)
		if err := rows.Scan(&tf, &openT, &closeT, &reason, &expected, &prese); err != nil {
			return nil, fmt.Errorf("scan gap: %w", err)
		}
		g := Gap{
			Series:               id,
			WindowOpen:           openT.UTC(),
			WindowCloseExclusive: closeT.UTC(),
			Reason:               GapReason(reason),
			ExpectedBars:         expected,
			PresentBars:          prese,
		}
		g.Series.Timeframe = tf
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("gap rows: %w", err)
	}
	return out, nil
}

var _ SnapshotReader = (*Store)(nil)
