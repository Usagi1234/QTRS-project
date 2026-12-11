package market

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Durable run journal (review finding BR-01).
//
// The r1 implementation had no durable record: a nil `-prior-usage` was always
// accepted as a fresh run, prior counters were trusted without validation,
// elapsed time was never restored, and the only persistence was an optional
// file written after the run finished. A restart could therefore obtain a
// fresh traffic and time allowance for the same approval.
//
// This journal is deliberately a single local file, not a distributed system:
//
//   - its path is DERIVED from the run identity, so a restart finds it even
//     when the caller supplies nothing;
//   - it is created with O_EXCL, so first use is provable;
//   - every update is written to a temp file in the same directory, fsynced,
//     atomically renamed, and the directory is fsynced, with every error
//     checked;
//   - one writer at a time is enforced by an O_EXCL lock file (no flock, so
//     the binary still cross-compiles for Windows);
//   - usage is persisted BEFORE the irreversible work it pays for;
//   - a record that is corrupt, foreign, stale, out of order or negative is
//     REFUSED, never repaired;
//   - a journal left open with reserved work in flight is crash-suspect and
//     fails closed. There is no refund, no reset, and no claim that a crashed
//     run can be resumed.
type Journal struct {
	mu       sync.Mutex
	path     string
	lockPath string
	rec      JournalRecord
	locked   bool
}

// JournalRecord is the persisted state. Checksum covers the payload.
type JournalRecord struct {
	// Identity: all of it must match for a journal to be reusable.
	RunKey            string   `json:"run_key"`
	RunID             string   `json:"run_id"`
	ApprovalID        string   `json:"approval_id"`
	TargetFingerprint string   `json:"target_fingerprint"`
	ConfigSHA256      string   `json:"config_sha256"`
	MigrationSHA256   string   `json:"migration_sha256"`
	Window            string   `json:"window"`
	Streams           []string `json:"streams"`
	BudgetFingerprint string   `json:"budget_fingerprint"`

	// Sequence increases by exactly one per persisted update.
	Sequence int `json:"sequence"`
	// Status is open while work may be in flight, closed after a clean finish.
	Status JournalStatus `json:"status"`
	// ExecuteCompleted and ReplayCompleted record the lifecycle inside ONE
	// approval: an execute may be followed by exactly one approved replay
	// under the SAME run, window, journal and cumulative allowance, while an
	// unauthorized repeat execute stays refused (review finding BR-01).
	ExecuteCompleted bool `json:"execute_completed"`
	ReplayCompleted  bool `json:"replay_completed"`
	// Phase is the phase this record was last opened for.
	Phase RunPhase `json:"phase"`

	CreatedUTC time.Time `json:"created_utc"`
	UpdatedUTC time.Time `json:"updated_utc"`
	// ElapsedNanos is cumulative across attempts, so a restart cannot buy a
	// fresh wall-clock allowance.
	ElapsedNanos int64 `json:"elapsed_nanos"`

	// Committed totals.
	Totals JournalTotals `json:"totals"`
	// InFlight is work reserved but not yet resolved. A non-zero value in a
	// journal that was not closed cleanly means a crash: fail closed.
	InFlight JournalTotals `json:"in_flight"`

	Checksum string `json:"checksum"`
}

// JournalTotals mirrors the ledger's countable resources.
type JournalTotals struct {
	LogicalCalls   int   `json:"logical_calls"`
	HTTPAttempts   int   `json:"http_attempts"`
	Retries        int   `json:"retries"`
	ReservedWeight int   `json:"reserved_weight"`
	DataRows       int   `json:"data_rows"`
	RevisionRows   int   `json:"revision_rows"`
	MetadataRows   int   `json:"metadata_rows"`
	Queries        int   `json:"queries"`
	EstimatedBytes int64 `json:"estimated_bytes"`
}

// JournalStatus is the lifecycle of one run record.
type JournalStatus string

const (
	JournalOpen   JournalStatus = "open"
	JournalClosed JournalStatus = "closed"
)

// RunPhase is the lifecycle phase a journal is opened for.
type RunPhase string

const (
	// PhaseExecute is the single authorized execution of the window.
	PhaseExecute RunPhase = "execute"
	// PhaseReplay is the single authorized bounded re-read of the same
	// window, under the same approval and the same cumulative allowance.
	PhaseReplay RunPhase = "replay"
)

var (
	// ErrJournalRequired is returned when a bounded execution has no journal.
	ErrJournalRequired = errors.New("market: bounded execution requires a durable run journal")
	// ErrJournalCorrupt is returned for an unreadable or tampered record.
	ErrJournalCorrupt = errors.New("market: run journal is corrupt or has an invalid checksum")
	// ErrJournalForeign is returned when the record belongs to another run,
	// window, target, configuration, approval or budget.
	ErrJournalForeign = errors.New("market: run journal belongs to a different run identity")
	// ErrJournalNegative is returned for a record claiming negative usage.
	ErrJournalNegative = errors.New("market: run journal contains negative usage")
	// ErrJournalStale is returned for an out-of-order or regressing sequence.
	ErrJournalStale = errors.New("market: run journal sequence is stale or out of order")
	// ErrJournalCrashAmbiguous is returned when a previous attempt left work
	// in flight. The run fails closed: resuming is NOT supported.
	ErrJournalCrashAmbiguous = errors.New("market: previous attempt left reserved work in flight; failing closed, resume is not supported")
	// ErrJournalBusy is returned when another writer holds the journal lock.
	ErrJournalBusy = errors.New("market: another run holds the journal lock, or a previous run did not release it")
	// ErrRunAlreadyCompleted is returned when a completed run is re-executed.
	ErrRunAlreadyCompleted = errors.New("market: this run and window already completed; re-execution is refused")
	// ErrJournalOverBudget is returned when restored usage already exceeds a
	// ceiling, so no further work may be authorized.
	ErrJournalOverBudget = errors.New("market: restored journal usage already exceeds a budget ceiling")
	// ErrReplayNotExecuted is returned when a replay is requested before the
	// execute phase completed.
	ErrReplayNotExecuted = errors.New("market: replay requires a completed execute phase for the same run and window")
	// ErrReplayAlreadyDone is returned when the single approved replay was
	// already used.
	ErrReplayAlreadyDone = errors.New("market: the approved replay for this run and window has already been used")
	// ErrJournalDurability is returned when a journal write, fsync or close
	// failed. It is latched: once durability is uncertain, the run may not
	// report completion.
	ErrJournalDurability = errors.New("market: run journal durability failure; refusing to report completion")
)

// RunIdentity is everything a journal record is bound to.
type RunIdentity struct {
	RunID             string
	ApprovalID        string
	TargetFingerprint string
	ConfigSHA256      string
	MigrationSHA256   string
	Window            FixedWindow
	Streams           []StreamKind
	Budget            Budget
}

// BudgetFingerprint is a stable hash of every ceiling, so a journal cannot be
// reused under a different budget.
func BudgetFingerprint(b Budget) string {
	payload := fmt.Sprintf(
		"lc=%d|ha=%d|rt=%d|rw=%d|wc=%d|ct=%d|st=%d|dr=%d|rr=%d|mr=%d|q=%d|mbr=%d|rg=%d|bpd=%d|bpm=%d",
		b.LogicalCalls, b.HTTPAttempts, b.Retries, b.ReservedWeight,
		int64(b.WallClock), int64(b.ConnectTimeout), int64(b.StatementTimeout),
		b.DataRows, b.RevisionRows, b.MetadataRows, b.Queries, b.MaxBatchRows,
		b.RelationGrowthBytes, b.BytesPerDataRow, b.BytesPerMetadataRow)
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// Key is the deterministic run key. The journal file name is derived from it,
// which is what makes a restart find the same record without being told.
func (id RunIdentity) Key() string {
	streams := make([]string, 0, len(id.Streams))
	for _, s := range id.Streams {
		streams = append(streams, string(s))
	}
	sort.Strings(streams)
	payload := strings.Join([]string{
		"run=" + id.RunID,
		"approval=" + id.ApprovalID,
		"target=" + strings.ToLower(strings.TrimSpace(id.TargetFingerprint)),
		"config=" + strings.ToLower(id.ConfigSHA256),
		"migration=" + strings.ToLower(id.MigrationSHA256),
		"window=" + id.Window.String(),
		"streams=" + strings.Join(streams, ","),
		"budget=" + BudgetFingerprint(id.Budget),
	}, "\n")
	sum := sha256.Sum256([]byte(payload))
	return hex.EncodeToString(sum[:])
}

// JournalPathFor returns the deterministic file for a run identity.
func JournalPathFor(dir string, id RunIdentity) string {
	return filepath.Join(filepath.Clean(dir), "qtrs-run-"+id.Key()[:32]+".journal.json")
}

func (t JournalTotals) anyNegative() bool {
	return t.LogicalCalls < 0 || t.HTTPAttempts < 0 || t.Retries < 0 || t.ReservedWeight < 0 ||
		t.DataRows < 0 || t.RevisionRows < 0 || t.MetadataRows < 0 || t.Queries < 0 || t.EstimatedBytes < 0
}

func (t JournalTotals) isZero() bool { return t == JournalTotals{} }

func (r JournalRecord) computeChecksum() string {
	clone := r
	clone.Checksum = ""
	body, err := json.Marshal(clone)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// OpenJournal opens or creates the journal for a run identity, in the owner's
// directory. It returns the journal plus whether this is the first use.
//
// Mode semantics:
//
//	execute — a closed record for the same identity is refused as already
//	          completed; an open record with in-flight work fails closed.
//	replay  — the same rules apply; a replay is its own run identity because
//	          the mode is part of the run id the caller supplies.
func OpenJournal(dir string, id RunIdentity, phase RunPhase, now time.Time) (*Journal, bool, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, false, ErrJournalRequired
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, fmt.Errorf("%w: cannot create journal directory", ErrJournalRequired)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, false, fmt.Errorf("%w: cannot secure journal directory", ErrJournalRequired)
	}
	path := JournalPathFor(dir, id)
	j := &Journal{path: path, lockPath: path + ".lock"}

	// Single writer, portable: an exclusive lock file. A leftover lock means a
	// previous writer did not release it, which is exactly the ambiguity that
	// must fail closed.
	lf, err := os.OpenFile(j.lockPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, fmt.Errorf("%w: %s", ErrJournalBusy, filepath.Base(j.lockPath))
	}
	if _, werr := lf.WriteString(fmt.Sprintf("pid=%d\nstarted=%s\n", os.Getpid(), now.UTC().Format(time.RFC3339Nano))); werr != nil {
		_ = lf.Close()
		_ = os.Remove(j.lockPath)
		return nil, false, fmt.Errorf("%w: cannot write lock file", ErrJournalRequired)
	}
	if err := lf.Sync(); err != nil {
		_ = lf.Close()
		_ = os.Remove(j.lockPath)
		return nil, false, fmt.Errorf("%w: cannot fsync lock file", ErrJournalRequired)
	}
	if err := lf.Close(); err != nil {
		_ = os.Remove(j.lockPath)
		return nil, false, fmt.Errorf("%w: cannot close lock file", ErrJournalRequired)
	}
	j.locked = true

	release := func(e error) (*Journal, bool, error) {
		_ = j.Release()
		return nil, false, e
	}

	raw, rerr := os.ReadFile(path)
	if rerr != nil {
		if !os.IsNotExist(rerr) {
			return release(fmt.Errorf("%w: cannot read journal", ErrJournalCorrupt))
		}
		// First use: create exclusively, so a second "first use" is impossible.
		// A replay may also be the first use of a journal: an operator may
		// re-read a window that an earlier run wrote. What may never happen
		// is a SECOND execute or a second replay (see the reopen path).
		rec := JournalRecord{
			RunKey: id.Key(), RunID: id.RunID, ApprovalID: id.ApprovalID,
			TargetFingerprint: id.TargetFingerprint, ConfigSHA256: id.ConfigSHA256,
			MigrationSHA256: id.MigrationSHA256, Window: id.Window.String(),
			BudgetFingerprint: BudgetFingerprint(id.Budget),
			Sequence:          1, Status: JournalOpen, Phase: phase,
			CreatedUTC: now.UTC(), UpdatedUTC: now.UTC(),
		}
		for _, s := range id.Streams {
			rec.Streams = append(rec.Streams, string(s))
		}
		sort.Strings(rec.Streams)
		if err := j.createExclusive(rec); err != nil {
			return release(err)
		}
		j.rec = rec
		return j, true, nil
	}

	var rec JournalRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return release(fmt.Errorf("%w: unparseable", ErrJournalCorrupt))
	}
	if rec.Checksum == "" || rec.Checksum != rec.computeChecksum() {
		return release(fmt.Errorf("%w: checksum mismatch", ErrJournalCorrupt))
	}
	if rec.RunKey != id.Key() || rec.RunID != id.RunID || rec.Window != id.Window.String() ||
		!strings.EqualFold(rec.ConfigSHA256, id.ConfigSHA256) ||
		!strings.EqualFold(rec.TargetFingerprint, id.TargetFingerprint) ||
		rec.BudgetFingerprint != BudgetFingerprint(id.Budget) {
		return release(ErrJournalForeign)
	}
	if rec.Totals.anyNegative() || rec.InFlight.anyNegative() || rec.ElapsedNanos < 0 || rec.Sequence < 1 {
		return release(ErrJournalNegative)
	}
	if !rec.InFlight.isZero() {
		return release(fmt.Errorf("%w: in-flight %+v", ErrJournalCrashAmbiguous, rec.InFlight))
	}
	// Lifecycle inside one approval (review finding BR-01).
	switch phase {
	case PhaseExecute:
		if rec.ExecuteCompleted {
			return release(fmt.Errorf("%w: execute already completed at %s; only the approved replay may follow",
				ErrRunAlreadyCompleted, rec.UpdatedUTC.UTC().Format(time.RFC3339)))
		}
	case PhaseReplay:
		if rec.ReplayCompleted {
			return release(ErrReplayAlreadyDone)
		}
	default:
		return release(fmt.Errorf("%w: unknown phase %q", ErrJournalRequired, phase))
	}
	// Reopen the record for this phase, carrying every cumulative total.
	rec.Phase = phase
	rec.Status = JournalOpen
	// An open record with nothing in flight is a previous attempt that stopped
	// cleanly at a ceiling or an error. Its usage is carried forward.
	j.rec = rec
	return j, false, nil
}

func (j *Journal) createExclusive(rec JournalRecord) error {
	rec.Checksum = rec.computeChecksum()
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: cannot encode journal", ErrJournalCorrupt)
	}
	fh, err := os.OpenFile(j.path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return fmt.Errorf("%w: journal already exists", ErrJournalStale)
	}
	if _, err := fh.Write(append(body, '\n')); err != nil {
		_ = fh.Close()
		return fmt.Errorf("%w: cannot write journal", ErrJournalRequired)
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		return fmt.Errorf("%w: cannot fsync journal", ErrJournalRequired)
	}
	if err := fh.Close(); err != nil {
		return fmt.Errorf("%w: cannot close journal", ErrJournalRequired)
	}
	return j.syncDir()
}

func (j *Journal) syncDir() error {
	dir, err := os.Open(filepath.Dir(j.path))
	if err != nil {
		return fmt.Errorf("%w: cannot open journal directory", ErrJournalRequired)
	}
	serr := dir.Sync()
	cerr := dir.Close()
	if cerr != nil {
		return fmt.Errorf("%w: cannot close journal directory", ErrJournalDurability)
	}
	if serr != nil {
		// Reported, never discarded (review finding BR-01). On a filesystem
		// that does not support directory fsync this surfaces as a durability
		// failure rather than a silent assumption of durability.
		return fmt.Errorf("%w: directory fsync failed, so the rename is not proven durable", ErrJournalDurability)
	}
	return nil
}

// persist writes the record atomically: temp file, fsync, rename, dir fsync.
func (j *Journal) persist(rec JournalRecord) error {
	rec.Sequence = j.rec.Sequence + 1
	rec.Checksum = rec.computeChecksum()
	body, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return fmt.Errorf("%w: cannot encode journal", ErrJournalCorrupt)
	}
	tmp := j.path + ".tmp"
	fh, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return fmt.Errorf("%w: cannot open journal temp file", ErrJournalRequired)
	}
	if _, err := fh.Write(append(body, '\n')); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: cannot write journal temp file", ErrJournalRequired)
	}
	if err := fh.Sync(); err != nil {
		_ = fh.Close()
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: cannot fsync journal temp file", ErrJournalRequired)
	}
	if err := fh.Close(); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: cannot close journal temp file", ErrJournalRequired)
	}
	if err := os.Rename(tmp, j.path); err != nil {
		_ = os.Remove(tmp)
		return fmt.Errorf("%w: cannot replace journal", ErrJournalRequired)
	}
	if err := j.syncDir(); err != nil {
		return err
	}
	j.rec = rec
	return nil
}

// Reserve persists an in-flight reservation BEFORE the work it pays for.
func (j *Journal) Reserve(delta JournalTotals, elapsed time.Duration, now time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if delta.anyNegative() {
		return ErrJournalNegative
	}
	rec := j.rec
	rec.InFlight = addTotals(rec.InFlight, delta)
	rec.ElapsedNanos = maxInt64(rec.ElapsedNanos, int64(elapsed))
	rec.UpdatedUTC = now.UTC()
	rec.Status = JournalOpen
	return j.persist(rec)
}

// Settle converts an in-flight reservation into committed totals (or discards
// it, when actual is the zero value and the work did not happen).
func (j *Journal) Settle(reserved, actual JournalTotals, elapsed time.Duration, now time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	if actual.anyNegative() {
		return ErrJournalNegative
	}
	rec := j.rec
	rec.InFlight = subTotals(rec.InFlight, reserved)
	if rec.InFlight.anyNegative() {
		return ErrJournalStale
	}
	rec.Totals = addTotals(rec.Totals, actual)
	rec.ElapsedNanos = maxInt64(rec.ElapsedNanos, int64(elapsed))
	rec.UpdatedUTC = now.UTC()
	return j.persist(rec)
}

// Close marks the current phase cleanly finished. The execute phase closing
// does NOT seal the run: the single approved replay may still follow under the
// same cumulative allowance. Closing the replay phase seals it.
func (j *Journal) Close(elapsed time.Duration, now time.Time) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	rec := j.rec
	if !rec.InFlight.isZero() {
		return fmt.Errorf("%w: cannot close with work in flight", ErrJournalCrashAmbiguous)
	}
	switch rec.Phase {
	case PhaseReplay:
		rec.ReplayCompleted = true
		rec.Status = JournalClosed
	default:
		rec.ExecuteCompleted = true
		// Deliberately left OPEN: an approved replay may follow.
		rec.Status = JournalOpen
	}
	rec.ElapsedNanos = maxInt64(rec.ElapsedNanos, int64(elapsed))
	rec.UpdatedUTC = now.UTC()
	return j.persist(rec)
}

// Release frees the single-writer lock. It is always called from a defer.
func (j *Journal) Release() error {
	if j == nil || !j.locked {
		return nil
	}
	j.locked = false
	if err := os.Remove(j.lockPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("%w: cannot remove journal lock", ErrJournalRequired)
	}
	return nil
}

// Record returns a copy of the persisted state.
func (j *Journal) Record() JournalRecord {
	j.mu.Lock()
	defer j.mu.Unlock()
	return j.rec
}

// Path is the journal file, for the receipt (path only, no secrets inside).
func (j *Journal) Path() string { return j.path }

// RestoredUsage converts committed totals into a Usage the ledger can adopt.
func (j *Journal) RestoredUsage(runID, window string) *Usage {
	rec := j.Record()
	return &Usage{
		RunID: runID, Window: window,
		LogicalCalls: rec.Totals.LogicalCalls, HTTPAttempts: rec.Totals.HTTPAttempts,
		Retries: rec.Totals.Retries, ReservedWeight: rec.Totals.ReservedWeight,
		DataRows: rec.Totals.DataRows, RevisionRows: rec.Totals.RevisionRows,
		MetadataRows: rec.Totals.MetadataRows, Queries: rec.Totals.Queries,
		EstimatedBytes: rec.Totals.EstimatedBytes,
		Elapsed:        time.Duration(rec.ElapsedNanos),
	}
}

func addTotals(a, b JournalTotals) JournalTotals {
	return JournalTotals{
		LogicalCalls: a.LogicalCalls + b.LogicalCalls, HTTPAttempts: a.HTTPAttempts + b.HTTPAttempts,
		Retries: a.Retries + b.Retries, ReservedWeight: a.ReservedWeight + b.ReservedWeight,
		DataRows: a.DataRows + b.DataRows, RevisionRows: a.RevisionRows + b.RevisionRows,
		MetadataRows: a.MetadataRows + b.MetadataRows, Queries: a.Queries + b.Queries,
		EstimatedBytes: a.EstimatedBytes + b.EstimatedBytes,
	}
}

func subTotals(a, b JournalTotals) JournalTotals {
	return JournalTotals{
		LogicalCalls: a.LogicalCalls - b.LogicalCalls, HTTPAttempts: a.HTTPAttempts - b.HTTPAttempts,
		Retries: a.Retries - b.Retries, ReservedWeight: a.ReservedWeight - b.ReservedWeight,
		DataRows: a.DataRows - b.DataRows, RevisionRows: a.RevisionRows - b.RevisionRows,
		MetadataRows: a.MetadataRows - b.MetadataRows, Queries: a.Queries - b.Queries,
		EstimatedBytes: a.EstimatedBytes - b.EstimatedBytes,
	}
}

func maxInt64(a, b int64) int64 {
	if a > b {
		return a
	}
	return b
}
