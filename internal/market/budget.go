package market

import (
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Budget is the set of hard ceilings a bounded run may not exceed. Every
// field is a real limit, not a hint: in bounded mode a zero value is invalid
// rather than "unlimited" (review finding NMD-04, where a zero request budget
// silently meant no cap at all).
type Budget struct {
	// --- venue traffic ---
	// LogicalCalls counts intended endpoint calls.
	LogicalCalls int
	// HTTPAttempts counts actual transport attempts, including every retry
	// and every preflight or replay request.
	HTTPAttempts int
	// Retries counts retry attempts only, so a retry storm is visible
	// separately from first attempts.
	Retries int
	// ReservedWeight is the request weight this run may pre-charge in total.
	ReservedWeight int

	// --- time ---
	// WallClock bounds the whole execution, cancelling in-flight work.
	WallClock time.Duration
	// ConnectTimeout and StatementTimeout bound one connection and one
	// statement respectively.
	ConnectTimeout   time.Duration
	StatementTimeout time.Duration

	// --- database ---
	// DataRows counts inserted logical data rows (candles, funding events,
	// open-interest observations and aggregates).
	DataRows int
	// RevisionRows counts correction revisions.
	RevisionRows int
	// MetadataRows counts identity, watermark, gap and audit rows.
	MetadataRows int
	// Queries counts statements issued against the database.
	Queries int
	// MaxBatchRows is the strict upper bound on rows in one batch.
	MaxBatchRows int
	// RelationGrowthBytes is an ESTIMATED ceiling, pre-charged from a
	// per-row estimate. It is explicitly not a measured byte cap: see
	// BudgetContract for the stopping semantics this implies.
	RelationGrowthBytes int64
	// BytesPerDataRow and BytesPerMetadataRow are the estimates used to
	// pre-charge RelationGrowthBytes.
	BytesPerDataRow     int64
	BytesPerMetadataRow int64
}

var (
	// ErrBudgetInvalid is returned when a bounded-mode budget has a
	// non-positive ceiling.
	ErrBudgetInvalid = errors.New("market: bounded-mode budget must set every ceiling to a positive value")
	// ErrBudgetExceeded is returned when a ceiling would be crossed.
	ErrBudgetExceeded = errors.New("market: resource budget exceeded")
	// ErrWeightAccountingMismatch is returned when the venue's observed
	// weight disagrees with what was pre-charged beyond the allowed slack.
	ErrWeightAccountingMismatch = errors.New("market: weight accounting mismatch between pre-charge and observed headers")
	// ErrRetryHintBeyondDeadline is returned when a server-requested delay
	// would run past the run deadline, so waiting is impossible and retrying
	// earlier is forbidden.
	ErrRetryHintBeyondDeadline = errors.New("market: server retry delay exceeds the remaining run deadline")
	// ErrAmbiguousContinuation is returned when a restart cannot account for
	// what a previous attempt already consumed.
	ErrAmbiguousContinuation = errors.New("market: refusing an ambiguous continuation; prior usage is unknown")
	// ErrPriorUsageInvalid is returned for a negative or malformed prior
	// usage record. A record can never hand out credit.
	ErrPriorUsageInvalid = errors.New("market: prior usage record is invalid")
)

// BudgetContract states, in one place, what the byte ceiling does and does not
// promise. It is reported verbatim so no reader mistakes an estimate for a
// hard limit.
const BudgetContract = "Row, revision, metadata, query, batch-size, call, attempt, retry, weight and " +
	"wall-clock ceilings are HARD: they are checked before the work is done and the run stops when one " +
	"would be crossed. The relation-growth ceiling is DIFFERENT: it is pre-charged from a per-row byte " +
	"ESTIMATE, because actual on-disk growth (fill factor, index pages, TOAST, bloat) is only observable " +
	"after the fact. Overshoot of the byte estimate is therefore possible; the honest stopping contract is " +
	"that the hard row and batch ceilings bound the work, and the byte figure is a monitored estimate that " +
	"stops the run when its estimated total is reached. Observed sizes are measured separately before and " +
	"after, and a divergence is reported rather than hidden."

// Validate rejects a budget unusable for a bounded execution.
func (b Budget) Validate() error {
	type field struct {
		name string
		ok   bool
	}
	for _, f := range []field{
		{"logical_calls", b.LogicalCalls > 0},
		{"http_attempts", b.HTTPAttempts > 0},
		{"retries", b.Retries >= 0},
		{"reserved_weight", b.ReservedWeight > 0},
		{"wall_clock", b.WallClock > 0},
		{"connect_timeout", b.ConnectTimeout > 0},
		{"statement_timeout", b.StatementTimeout > 0},
		{"data_rows", b.DataRows > 0},
		{"revision_rows", b.RevisionRows >= 0},
		{"metadata_rows", b.MetadataRows > 0},
		{"queries", b.Queries > 0},
		{"max_batch_rows", b.MaxBatchRows > 0},
		{"relation_growth_bytes", b.RelationGrowthBytes > 0},
		{"bytes_per_data_row", b.BytesPerDataRow > 0},
		{"bytes_per_metadata_row", b.BytesPerMetadataRow > 0},
	} {
		if !f.ok {
			return fmt.Errorf("%w: %s", ErrBudgetInvalid, f.name)
		}
	}
	if b.HTTPAttempts < b.LogicalCalls {
		return fmt.Errorf("%w: http_attempts must be at least logical_calls", ErrBudgetInvalid)
	}
	return nil
}

// Usage is what a run has actually consumed. It is also the carry-over record
// a continuation must supply, so caps are never reset invisibly.
type Usage struct {
	RunID  string `json:"run_id"`
	Window string `json:"window"`

	LogicalCalls   int `json:"logical_calls"`
	HTTPAttempts   int `json:"http_attempts"`
	Retries        int `json:"retries"`
	ReservedWeight int `json:"reserved_weight_precharged"`
	// ObservedWeightMax is the highest value seen in the venue's own
	// cumulative weight header. The header counts the whole IP's usage over
	// the interval, NOT this run's, so it is reported as an observation and
	// never subtracted into a per-run figure.
	ObservedWeightMax int               `json:"observed_weight_header_max_ip_cumulative"`
	ObservedWeightHdr map[string]string `json:"observed_weight_headers_last"`

	DataRows     int `json:"data_rows"`
	RevisionRows int `json:"revision_rows"`
	MetadataRows int `json:"metadata_rows"`
	Queries      int `json:"queries"`
	// CleanupStatements counts statements run under the cleanup policy
	// (ROLLBACK, advisory unlock), which are never refused.
	CleanupStatements int `json:"cleanup_statements"`
	// QueryOverspend records how far cleanup pushed the query count past the
	// ceiling, so an overspend is disclosed instead of hidden.
	QueryOverspend int `json:"query_overspend"`

	EstimatedBytes int64 `json:"estimated_relation_growth_bytes"`

	Elapsed time.Duration `json:"elapsed"`
}

// Ledger enforces a Budget and records Usage. All checks happen before the
// work, so a refusal means the work did not happen.
type Ledger struct {
	mu     sync.Mutex
	budget Budget
	usage  Usage
	// inflight is capacity RESERVED but not yet resolved. Review finding
	// BR-02: without it, two overlapping reservations both passed because
	// each only compared committed totals.
	inflight Usage
	// journal persists usage before irreversible work (BR-01). It may be nil
	// only for plan-mode or pure unit use; bounded execution requires one.
	journal  *Journal
	started  time.Time
	deadline time.Time
	// weightSlack is how far observed cumulative weight may exceed the
	// pre-charge before the run aborts on an accounting mismatch. The header
	// is IP-cumulative, so slack must be generous; concurrency on the same IP
	// is unknown, which is exactly why no delta is treated as this run's cost.
	weightSlack int
	// durabilityErr latches the first journal write/fsync/close failure.
	// Once set, the run may not report completion (review finding BR-01: the
	// r2 code discarded settlement errors and still returned COMPLETED).
	durabilityErr error
}

// DurabilityError returns the latched journal failure, if any. A run that has
// one must not be reported as completed.
func (l *Ledger) DurabilityError() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.durabilityErr
}

// latchDurabilityLocked records the first durability failure.
func (l *Ledger) latchDurabilityLocked(err error) error {
	if err == nil {
		return nil
	}
	if l.durabilityErr == nil {
		l.durabilityErr = fmt.Errorf("%w: %v", ErrJournalDurability, err)
	}
	return l.durabilityErr
}

// NewLedger builds a ledger for a validated budget.
func NewLedger(b Budget, runID string, window FixedWindow, prior *Usage, now time.Time) (*Ledger, error) {
	if err := b.Validate(); err != nil {
		return nil, err
	}
	l := &Ledger{
		budget:      b,
		started:     now.UTC(),
		deadline:    now.UTC().Add(b.WallClock),
		weightSlack: b.ReservedWeight,
		usage: Usage{
			RunID:             runID,
			Window:            window.String(),
			ObservedWeightHdr: map[string]string{},
		},
	}
	if prior != nil {
		if prior.RunID != runID || prior.Window != window.String() {
			return nil, fmt.Errorf("%w: prior usage belongs to run %q window %q",
				ErrAmbiguousContinuation, prior.RunID, prior.Window)
		}
		// A prior record may never hand out credit, and it may never exceed a
		// ceiling: both are refusals, not clamped values (BR-01).
		if prior.LogicalCalls < 0 || prior.HTTPAttempts < 0 || prior.Retries < 0 ||
			prior.ReservedWeight < 0 || prior.DataRows < 0 || prior.RevisionRows < 0 ||
			prior.MetadataRows < 0 || prior.Queries < 0 || prior.EstimatedBytes < 0 ||
			prior.Elapsed < 0 {
			return nil, fmt.Errorf("%w: prior usage contains a negative value", ErrPriorUsageInvalid)
		}
		if prior.LogicalCalls > b.LogicalCalls || prior.HTTPAttempts > b.HTTPAttempts ||
			prior.Retries > b.Retries || prior.ReservedWeight > b.ReservedWeight ||
			prior.DataRows > b.DataRows || prior.RevisionRows > b.RevisionRows ||
			prior.MetadataRows > b.MetadataRows || prior.Queries > b.Queries ||
			prior.EstimatedBytes > b.RelationGrowthBytes || prior.Elapsed > b.WallClock {
			return nil, fmt.Errorf("%w: prior usage already exceeds a ceiling", ErrJournalOverBudget)
		}
		l.usage.LogicalCalls = prior.LogicalCalls
		l.usage.HTTPAttempts = prior.HTTPAttempts
		l.usage.Retries = prior.Retries
		l.usage.ReservedWeight = prior.ReservedWeight
		l.usage.DataRows = prior.DataRows
		l.usage.RevisionRows = prior.RevisionRows
		l.usage.MetadataRows = prior.MetadataRows
		l.usage.Queries = prior.Queries
		l.usage.EstimatedBytes = prior.EstimatedBytes
		// Cumulative time: a restart cannot buy a fresh wall-clock allowance.
		l.usage.Elapsed = prior.Elapsed
		l.deadline = now.UTC().Add(b.WallClock - prior.Elapsed)
	}
	return l, nil
}

// AttachJournal binds a durable journal. Every reservation is persisted before
// the work it pays for, and settled after it resolves.
func (l *Ledger) AttachJournal(j *Journal) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.journal = j
}

// HasJournal reports whether durable accounting is in force.
func (l *Ledger) HasJournal() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.journal != nil
}

// elapsedLocked is the cumulative spend including this process's run.
func (l *Ledger) elapsedLocked() time.Duration {
	return l.usage.Elapsed + time.Since(l.started)
}

// Snapshot returns the current usage.
func (l *Ledger) Snapshot() Usage {
	l.mu.Lock()
	defer l.mu.Unlock()
	u := l.usage
	u.Elapsed = l.elapsedLocked()
	hdr := make(map[string]string, len(l.usage.ObservedWeightHdr))
	for k, v := range l.usage.ObservedWeightHdr {
		hdr[k] = v
	}
	u.ObservedWeightHdr = hdr
	return u
}

// Budget returns the enforced ceilings.
func (l *Ledger) Budget() Budget { return l.budget }

// Deadline is the instant the run must have finished by.
func (l *Ledger) Deadline() time.Time { return l.deadline }

// Remaining returns the time left before the deadline.
func (l *Ledger) Remaining(now time.Time) time.Duration { return l.deadline.Sub(now.UTC()) }

// CheckDeadline fails when the wall-clock ceiling is spent.
func (l *Ledger) CheckDeadline(now time.Time) error {
	if !now.UTC().Before(l.deadline) {
		return fmt.Errorf("%w: wall_clock %s", ErrBudgetExceeded, l.budget.WallClock)
	}
	return nil
}

// ReserveCall charges one LOGICAL call. It deliberately no longer charges
// weight: weight is charged per transport attempt, so a retry cannot ride for
// free (review finding BR-05).
func (l *Ledger) ReserveCall(path string, limit int) (weight int, conservative bool, err error) {
	weight, conservative, err = WeightFor(path, limit)
	if err != nil {
		return 0, false, err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.usage.LogicalCalls+l.inflight.LogicalCalls+1 > l.budget.LogicalCalls {
		return 0, false, fmt.Errorf("%w: logical_calls %d", ErrBudgetExceeded, l.budget.LogicalCalls)
	}
	// Enough weight must remain for at least one attempt of this call, so a
	// call is never started that cannot legally be issued.
	if l.usage.ReservedWeight+l.inflight.ReservedWeight+weight > l.budget.ReservedWeight {
		return 0, false, fmt.Errorf("%w: reserved_weight %d (one attempt needs %d)",
			ErrBudgetExceeded, l.budget.ReservedWeight, weight)
	}
	if err := l.journalReserveLocked(JournalTotals{LogicalCalls: 1}); err != nil {
		return 0, false, err
	}
	l.usage.LogicalCalls++
	if err := l.journalSettleLocked(JournalTotals{LogicalCalls: 1}, JournalTotals{LogicalCalls: 1}); err != nil {
		return 0, false, err
	}
	return weight, conservative, nil
}

// ReserveAttempt atomically charges one transport attempt, its retry bucket
// and its WEIGHT, at the moment the HTTP request is about to be issued. Every
// attempt pays, including failed attempts, preflights and replay traffic.
//
// Durable first: the journal is updated before the request goes out, so a
// crash cannot hide spent traffic.
func (l *Ledger) ReserveAttempt(path string, limit int, isRetry bool) error {
	weight, _, err := WeightFor(path, limit)
	if err != nil {
		return err
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.usage.HTTPAttempts+l.inflight.HTTPAttempts+1 > l.budget.HTTPAttempts {
		return fmt.Errorf("%w: http_attempts %d", ErrBudgetExceeded, l.budget.HTTPAttempts)
	}
	if isRetry && l.usage.Retries+l.inflight.Retries+1 > l.budget.Retries {
		return fmt.Errorf("%w: retries %d", ErrBudgetExceeded, l.budget.Retries)
	}
	if l.usage.ReservedWeight+l.inflight.ReservedWeight+weight > l.budget.ReservedWeight {
		return fmt.Errorf("%w: reserved_weight %d (this attempt needs %d)",
			ErrBudgetExceeded, l.budget.ReservedWeight, weight)
	}
	delta := JournalTotals{HTTPAttempts: 1, ReservedWeight: weight}
	if isRetry {
		delta.Retries = 1
	}
	if err := l.journalReserveLocked(delta); err != nil {
		return err
	}
	l.usage.HTTPAttempts++
	l.usage.ReservedWeight += weight
	if isRetry {
		l.usage.Retries++
	}
	// An attempt is irreversible once issued: settle immediately, never refund.
	return l.journalSettleLocked(delta, delta)
}

func (l *Ledger) journalReserveLocked(delta JournalTotals) error {
	if l.journal == nil {
		return nil
	}
	if err := l.journal.Reserve(delta, l.elapsedLocked(), time.Now()); err != nil {
		return l.latchDurabilityLocked(err)
	}
	return nil
}

// journalSettleLocked settles a reservation durably. A failure is LATCHED and
// returned: the in-flight record stays, and the run cannot claim completion.
func (l *Ledger) journalSettleLocked(reserved, actual JournalTotals) error {
	if l.journal == nil {
		return nil
	}
	if err := l.journal.Settle(reserved, actual, l.elapsedLocked(), time.Now()); err != nil {
		return l.latchDurabilityLocked(err)
	}
	return nil
}

// ObserveWeightHeaders records the venue's own counters and aborts when they
// are implausibly far above what this run pre-charged.
func (l *Ledger) ObserveWeightHeaders(hdr map[string]string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	max := 0
	for k, v := range hdr {
		l.usage.ObservedWeightHdr[k] = v
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil && n > max {
			max = n
		}
	}
	if max > l.usage.ObservedWeightMax {
		l.usage.ObservedWeightMax = max
	}
	// The header is cumulative for the whole IP over the interval and other
	// processes may share it, so this is a sanity bound, not an equality test.
	if l.usage.ObservedWeightMax > l.usage.ReservedWeight+l.weightSlack {
		return fmt.Errorf("%w: observed %d, pre-charged %d, slack %d",
			ErrWeightAccountingMismatch, l.usage.ObservedWeightMax, l.usage.ReservedWeight, l.weightSlack)
	}
	return nil
}

// RetryDelay returns how long to wait before a retry: never less than the
// server's own hint, and an error when that hint cannot fit in the remaining
// deadline. It deliberately does NOT cap the hint with a local maximum, which
// is the defect NMD-04 described (retrying earlier than the server asked).
func (l *Ledger) RetryDelay(serverHint, localBackoff time.Duration, now time.Time) (time.Duration, error) {
	wait := localBackoff
	if serverHint > wait {
		wait = serverHint
	}
	if wait <= 0 {
		return 0, nil
	}
	if remaining := l.Remaining(now); wait >= remaining {
		return 0, fmt.Errorf("%w: hint %s, remaining %s", ErrRetryHintBeyondDeadline, wait, remaining)
	}
	return wait, nil
}

// DBPlan is the pre-SQL declaration of what one batch intends to write.
type DBPlan struct {
	DataRows     int
	RevisionRows int
	MetadataRows int
	Queries      int
}

// Rows is the total row count of the plan.
func (p DBPlan) Rows() int { return p.DataRows + p.RevisionRows + p.MetadataRows }

// Reservation is a granted DB plan, which must be either committed or
// released. Releasing on rollback is what keeps the ledger honest when a
// transaction fails.
type Reservation struct {
	// plan and bytes track the CURRENT in-flight hold, which CheckActual may
	// replace with the actual effect.
	plan  DBPlan
	bytes int64
	// journalPlan and journalBytes are what was durably reserved, so the
	// journal is always settled against its own original reservation. Without
	// this split, a hold replaced by CheckActual left durable residue in
	// flight and the run could never close cleanly.
	journalPlan  DBPlan
	journalBytes int64
	ledger       *Ledger
	resolved     bool
}

// ReserveDB reserves capacity against every database ceiling BEFORE any SQL
// runs. The reservation is held in flight, so a second overlapping reservation
// cannot spend the same remaining allowance (review finding BR-02).
func (l *Ledger) ReserveDB(plan DBPlan) (*Reservation, error) {
	if plan.Rows() > l.budget.MaxBatchRows {
		return nil, fmt.Errorf("%w: max_batch_rows %d, plan %d",
			ErrBudgetExceeded, l.budget.MaxBatchRows, plan.Rows())
	}
	bytes := l.bytesFor(plan)

	l.mu.Lock()
	defer l.mu.Unlock()
	if err := l.checkDBLocked(plan, bytes); err != nil {
		return nil, err
	}
	if err := l.journalReserveLocked(journalOf(plan, bytes)); err != nil {
		return nil, err
	}
	l.inflight.DataRows += plan.DataRows
	l.inflight.RevisionRows += plan.RevisionRows
	l.inflight.MetadataRows += plan.MetadataRows
	l.inflight.Queries += plan.Queries
	l.inflight.EstimatedBytes += bytes
	return &Reservation{plan: plan, bytes: bytes,
		journalPlan: plan, journalBytes: bytes, ledger: l}, nil
}

func (l *Ledger) bytesFor(plan DBPlan) int64 {
	return int64(plan.DataRows+plan.RevisionRows)*l.budget.BytesPerDataRow +
		int64(plan.MetadataRows)*l.budget.BytesPerMetadataRow
}

// checkDBLocked compares committed PLUS in-flight usage against the ceilings.
func (l *Ledger) checkDBLocked(plan DBPlan, bytes int64) error {
	if l.usage.DataRows+l.inflight.DataRows+plan.DataRows > l.budget.DataRows {
		return fmt.Errorf("%w: data_rows %d", ErrBudgetExceeded, l.budget.DataRows)
	}
	if l.usage.RevisionRows+l.inflight.RevisionRows+plan.RevisionRows > l.budget.RevisionRows {
		return fmt.Errorf("%w: revision_rows %d", ErrBudgetExceeded, l.budget.RevisionRows)
	}
	if l.usage.MetadataRows+l.inflight.MetadataRows+plan.MetadataRows > l.budget.MetadataRows {
		return fmt.Errorf("%w: metadata_rows %d", ErrBudgetExceeded, l.budget.MetadataRows)
	}
	if l.usage.Queries+l.inflight.Queries+plan.Queries > l.budget.Queries {
		return fmt.Errorf("%w: queries %d", ErrBudgetExceeded, l.budget.Queries)
	}
	if l.usage.EstimatedBytes+l.inflight.EstimatedBytes+bytes > l.budget.RelationGrowthBytes {
		return fmt.Errorf("%w: estimated relation growth %d bytes",
			ErrBudgetExceeded, l.budget.RelationGrowthBytes)
	}
	return nil
}

func journalOf(plan DBPlan, bytes int64) JournalTotals {
	return JournalTotals{
		DataRows: plan.DataRows, RevisionRows: plan.RevisionRows,
		MetadataRows: plan.MetadataRows, Queries: plan.Queries, EstimatedBytes: bytes,
	}
}

// CheckActual re-verifies an ACTUAL write effect against the ceilings while a
// reservation is held. It is called inside the writing transaction, before the
// commit, so a batch whose real effect exceeds a ceiling is rolled back
// instead of being recorded afterwards (BR-02).
func (r *Reservation) CheckActual(actual DBPlan) error {
	if r == nil {
		// No ledger is attached, so there is no ceiling to check. Bounded
		// execution refuses a batch without a reservation separately, in the
		// store, so this cannot silently skip an approved limit.
		return nil
	}
	if r.resolved {
		return fmt.Errorf("%w: reservation already resolved", ErrBudgetExceeded)
	}
	l := r.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	if actual.Rows() > l.budget.MaxBatchRows {
		return fmt.Errorf("%w: max_batch_rows %d, actual %d",
			ErrBudgetExceeded, l.budget.MaxBatchRows, actual.Rows())
	}
	// Compare against usage plus the OTHER in-flight reservations, i.e. this
	// reservation's own hold is replaced by its actual effect.
	otherInflight := Usage{
		DataRows:       l.inflight.DataRows - r.plan.DataRows,
		RevisionRows:   l.inflight.RevisionRows - r.plan.RevisionRows,
		MetadataRows:   l.inflight.MetadataRows - r.plan.MetadataRows,
		Queries:        l.inflight.Queries - r.plan.Queries,
		EstimatedBytes: l.inflight.EstimatedBytes - r.bytes,
	}
	bytes := l.bytesFor(actual)
	if l.usage.DataRows+otherInflight.DataRows+actual.DataRows > l.budget.DataRows {
		return fmt.Errorf("%w: data_rows %d (actual effect)", ErrBudgetExceeded, l.budget.DataRows)
	}
	if l.usage.RevisionRows+otherInflight.RevisionRows+actual.RevisionRows > l.budget.RevisionRows {
		return fmt.Errorf("%w: revision_rows %d (actual effect)", ErrBudgetExceeded, l.budget.RevisionRows)
	}
	if l.usage.MetadataRows+otherInflight.MetadataRows+actual.MetadataRows > l.budget.MetadataRows {
		return fmt.Errorf("%w: metadata_rows %d (actual effect)", ErrBudgetExceeded, l.budget.MetadataRows)
	}
	if l.usage.EstimatedBytes+otherInflight.EstimatedBytes+bytes > l.budget.RelationGrowthBytes {
		return fmt.Errorf("%w: estimated relation growth %d bytes (actual effect)",
			ErrBudgetExceeded, l.budget.RelationGrowthBytes)
	}
	// The ACTUAL effect now REPLACES this reservation's hold and is held until
	// commit, so a concurrent reservation cannot pass its own check against
	// capacity this one has already claimed (review finding BR-02: two
	// reservations each grew to 8 and both committed 16 against 10).
	l.inflight.DataRows = otherInflight.DataRows + actual.DataRows
	l.inflight.RevisionRows = otherInflight.RevisionRows + actual.RevisionRows
	l.inflight.MetadataRows = otherInflight.MetadataRows + actual.MetadataRows
	l.inflight.EstimatedBytes = otherInflight.EstimatedBytes + bytes
	r.plan.DataRows = actual.DataRows
	r.plan.RevisionRows = actual.RevisionRows
	r.plan.MetadataRows = actual.MetadataRows
	r.bytes = bytes
	return nil
}

// Commit converts a reservation into recorded usage and frees its in-flight
// hold. actual is what the transaction really wrote.
func (r *Reservation) Commit(actual DBPlan) {
	if r == nil || r.resolved {
		return
	}
	r.resolved = true
	l := r.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	use := actual
	if use.Rows() == 0 && use.Queries == 0 {
		use = r.plan
	}
	l.releaseInflightLocked(r)
	l.usage.DataRows += use.DataRows
	l.usage.RevisionRows += use.RevisionRows
	l.usage.MetadataRows += use.MetadataRows
	// Queries are charged per issued statement, not here.
	l.usage.EstimatedBytes += l.bytesFor(use)
	settled := use
	settled.Queries = 0
	_ = l.journalSettleLocked(journalOf(r.journalPlan, r.journalBytes), journalOf(settled, l.bytesFor(use)))
}

// Release discards a reservation after a rollback. Statements the failed
// attempt actually issued are still charged — a rollback does not refund
// spent queries — and the row hold is freed.
func (r *Reservation) Release(queriesIssued int) {
	if r == nil || r.resolved {
		return
	}
	r.resolved = true
	l := r.ledger
	l.mu.Lock()
	defer l.mu.Unlock()
	l.releaseInflightLocked(r)
	// Statements were already charged as they were issued; a rollback refunds
	// nothing but adds nothing twice either.
	_ = queriesIssued
	_ = l.journalSettleLocked(journalOf(r.journalPlan, r.journalBytes), JournalTotals{})
}

func (l *Ledger) releaseInflightLocked(r *Reservation) {
	l.inflight.DataRows -= r.plan.DataRows
	l.inflight.RevisionRows -= r.plan.RevisionRows
	l.inflight.MetadataRows -= r.plan.MetadataRows
	l.inflight.Queries -= r.plan.Queries
	l.inflight.EstimatedBytes -= r.bytes
}

// Plan returns the reserved plan, for reporting.
func (r *Reservation) Plan() DBPlan { return r.plan }

// ChargeIssuedStatement charges ONE statement at the moment it is about to be
// issued, and refuses when the approved query allowance is spent.
//
// Review finding BR-02: the counting wrappers incremented but never refused,
// so ten statements ran against a ceiling of two. Statements are now the
// authoritative query cost: reservations hold an admission estimate only, and
// Commit/Release no longer add query usage.
func (l *Ledger) ChargeIssuedStatement(kind string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.usage.Queries+1 > l.budget.Queries {
		return fmt.Errorf("%w: queries %d (statement %s refused before it was issued)",
			ErrBudgetExceeded, l.budget.Queries, kind)
	}
	l.usage.Queries++
	return nil
}

// ChargeCleanupStatement records a statement that must always be allowed to
// run — a ROLLBACK or an advisory unlock — even when the allowance is spent.
//
// Cleanup policy, stated explicitly: cleanup is never refused, because
// refusing it would leave a transaction or a lock dangling. Its cost is still
// recorded, and the overspend is visible in the report rather than hidden.
func (l *Ledger) ChargeCleanupStatement(kind string) (overspent bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.usage.Queries++
	l.usage.CleanupStatements++
	if l.usage.Queries > l.budget.Queries {
		l.usage.QueryOverspend = l.usage.Queries - l.budget.Queries
		return true
	}
	return false
}

// ChargeQueries records standalone statements such as preflight reads.
func (l *Ledger) ChargeQueries(n int) error {
	if n < 0 {
		return fmt.Errorf("%w: negative query count", ErrPriorUsageInvalid)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.usage.Queries+l.inflight.Queries+n > l.budget.Queries {
		return fmt.Errorf("%w: queries %d", ErrBudgetExceeded, l.budget.Queries)
	}
	delta := JournalTotals{Queries: n}
	if err := l.journalReserveLocked(delta); err != nil {
		return err
	}
	l.usage.Queries += n
	return l.journalSettleLocked(delta, delta)
}

// InFlight exposes the current reservations, for tests and reports.
func (l *Ledger) InFlight() Usage {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.inflight
}

// Report renders the ledger for a receipt, with the contract text attached.
func (l *Ledger) Report() map[string]any {
	u := l.Snapshot()
	keys := make([]string, 0, len(u.ObservedWeightHdr))
	for k := range u.ObservedWeightHdr {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return map[string]any{
		"budget_contract": BudgetContract,
		"ceilings": map[string]any{
			"logical_calls": l.budget.LogicalCalls, "http_attempts": l.budget.HTTPAttempts,
			"retries": l.budget.Retries, "reserved_weight": l.budget.ReservedWeight,
			"wall_clock":        l.budget.WallClock.String(),
			"connect_timeout":   l.budget.ConnectTimeout.String(),
			"statement_timeout": l.budget.StatementTimeout.String(),
			"data_rows":         l.budget.DataRows, "revision_rows": l.budget.RevisionRows,
			"metadata_rows": l.budget.MetadataRows, "queries": l.budget.Queries,
			"max_batch_rows":                  l.budget.MaxBatchRows,
			"relation_growth_bytes_estimated": l.budget.RelationGrowthBytes,
		},
		"usage": map[string]any{
			"logical_calls": u.LogicalCalls, "http_attempts": u.HTTPAttempts,
			"retries": u.Retries, "reserved_weight_precharged": u.ReservedWeight,
			"observed_weight_header_max_ip_cumulative": u.ObservedWeightMax,
			"observed_weight_header_keys":              keys,
			"data_rows":                                u.DataRows, "revision_rows": u.RevisionRows,
			"metadata_rows": u.MetadataRows, "queries": u.Queries,
			"estimated_relation_growth_bytes": u.EstimatedBytes,
			"elapsed":                         u.Elapsed.String(),
		},
	}
}

// BelongsTo reports whether this reservation was issued by the given ledger.
// Review finding BR-03: a non-nil reservation alone is not proof that it
// belongs to the approved budget.
func (r *Reservation) BelongsTo(l *Ledger) bool {
	if r == nil || l == nil {
		return false
	}
	return r.ledger == l
}
