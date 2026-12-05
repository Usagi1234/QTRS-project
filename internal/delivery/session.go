package delivery

import (
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

// Compiled ceilings (C-1). Config may only lower effective values.
const (
	CompiledMaxItems           = 5
	CompiledLateness           = 15 * time.Minute
	CompiledPermitFinishWindow = CompiledLateness + 30*time.Minute // occurrence + L + bounded drain budget
	CompiledMinInterval        = time.Minute
	CompiledMaxSkipMissed      = 64
	SessionFileName            = "session.json"
	LifecycleAuthority         = "openbot_main_os_identity"
)

var (
	ErrSessionNotArmed  = errors.New("session_not_armed")
	ErrSessionCeiling   = errors.New("session_ceiling_refuse")
	ErrSessionDuplicate = errors.New("session_already_armed")
	ErrSessionLifecycle = errors.New("session_lifecycle_deny")
	ErrClockRewind      = errors.New("session_clock_rewind")
	ErrSkipLimit        = errors.New("session_skip_limit")
)

// SessionRecord is the durable armed-session file.
type SessionRecord struct {
	SessionID              string        `json:"session_id"`
	Epoch                  int64         `json:"epoch"`
	Armed                  bool          `json:"armed"`
	AnchorAt               time.Time     `json:"anchor_at"`
	Interval               time.Duration `json:"interval_ns"`
	Lateness               time.Duration `json:"lateness_ns"`
	MaxItems               int           `json:"max_items"`
	LifecycleAuthorityKind string        `json:"lifecycle_authority_kind"`
	LifecycleToken         string        `json:"lifecycle_token"`
	HostFingerprint        string        `json:"host_fingerprint,omitempty"`
	LastOccUTC             *time.Time    `json:"last_occurrence_utc,omitempty"`
	LastClockUTC           *time.Time    `json:"last_clock_utc,omitempty"`
	CreatedAt              time.Time     `json:"created_at"`
	UpdatedAt              time.Time     `json:"updated_at"`
	DisarmedAt             *time.Time    `json:"disarmed_at,omitempty"`
}

// SessionStore persists one session file under Dir.
type SessionStore struct {
	Dir   string
	Now   func() time.Time
	Clock Clock
}

func (s *SessionStore) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	if s != nil && s.Clock != nil {
		return s.Clock.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *SessionStore) path() string {
	return filepath.Join(s.Dir, SessionFileName)
}

func (s *SessionStore) Ensure() error {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return errors.New("session dir required")
	}
	return os.MkdirAll(s.Dir, 0o700)
}

func validateCeilings(maxItems int, lateness time.Duration) error {
	if maxItems < 1 {
		return fmt.Errorf("%w: max_items must be >=1", ErrSessionCeiling)
	}
	if maxItems > CompiledMaxItems {
		return fmt.Errorf("%w: max_items=%d > compiled ceiling %d (raise needs separate Owner source scope)", ErrSessionCeiling, maxItems, CompiledMaxItems)
	}
	if lateness <= 0 {
		return fmt.Errorf("%w: lateness must be >0", ErrSessionCeiling)
	}
	if lateness > CompiledLateness {
		return fmt.Errorf("%w: lateness=%s > compiled ceiling %s", ErrSessionCeiling, lateness, CompiledLateness)
	}
	return nil
}

// EffectiveCaps returns lowered-or-equal caps after ceiling check.
func EffectiveCaps(maxItems int, lateness time.Duration) (int, time.Duration, error) {
	if maxItems == 0 {
		maxItems = CompiledMaxItems
	}
	if lateness == 0 {
		lateness = CompiledLateness
	}
	if err := validateCeilings(maxItems, lateness); err != nil {
		return 0, 0, err
	}
	return maxItems, lateness, nil
}

func (s *SessionStore) withLock(fn func() error) error {
	if err := s.Ensure(); err != nil {
		return err
	}
	lp := s.path() + ".lock"
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("session lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (s *SessionStore) loadUnlocked() (*SessionRecord, error) {
	raw, err := os.ReadFile(s.path())
	if err != nil {
		return nil, err
	}
	var rec SessionRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (s *SessionStore) writeAtomic(rec *SessionRecord) error {
	path := s.path()
	tmp := fmt.Sprintf("%s.tmp.%d.%d", path, os.Getpid(), time.Now().UnixNano())
	raw, err := json.MarshalIndent(rec, "", "  ")
	if err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		_ = os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if dir, err := os.Open(s.Dir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func newSessionEpoch() (int64, error) {
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return 0, fmt.Errorf("session epoch entropy: %w", err)
	}
	epoch := int64(binary.BigEndian.Uint64(raw[:]) & uint64(^uint64(0)>>1))
	if epoch == 0 {
		epoch = 1
	}
	return epoch, nil
}

// ArmOptions configures a person-context arm (procedural; not machine-proved — C-7).
type ArmOptions struct {
	SessionID       string
	AnchorAt        time.Time
	Interval        time.Duration
	Lateness        time.Duration
	MaxItems        int
	LifecycleToken  string
	HostFingerprint string
}

// Arm writes an armed session. Duplicate Start while armed refuses.
func (s *SessionStore) Arm(opts ArmOptions) (*SessionRecord, error) {
	maxItems, lateness, err := EffectiveCaps(opts.MaxItems, opts.Lateness)
	if err != nil {
		return nil, err
	}
	if opts.Interval < CompiledMinInterval {
		return nil, fmt.Errorf("interval must be >= %s", CompiledMinInterval)
	}
	if opts.AnchorAt.IsZero() {
		return nil, fmt.Errorf("anchor_at required")
	}
	if strings.TrimSpace(opts.LifecycleToken) == "" {
		return nil, fmt.Errorf("lifecycle_token required")
	}
	sid := strings.TrimSpace(opts.SessionID)
	if sid == "" {
		id, err := NewULID()
		if err != nil {
			return nil, err
		}
		sid = id
	}
	var out *SessionRecord
	err = s.withLock(func() error {
		if existing, e := s.loadUnlocked(); e == nil && existing.Armed {
			return fmt.Errorf("%w: session_id=%s", ErrSessionDuplicate, existing.SessionID)
		} else if e != nil && !os.IsNotExist(e) {
			return e
		}
		now := s.now()
		epoch, err := newSessionEpoch()
		if err != nil {
			return err
		}
		rec := &SessionRecord{
			SessionID:              sid,
			Epoch:                  epoch,
			Armed:                  true,
			AnchorAt:               opts.AnchorAt.UTC(),
			Interval:               opts.Interval,
			Lateness:               lateness,
			MaxItems:               maxItems,
			LifecycleAuthorityKind: LifecycleAuthority,
			LifecycleToken:         opts.LifecycleToken,
			HostFingerprint:        opts.HostFingerprint,
			CreatedAt:              now,
			UpdatedAt:              now,
		}
		cp := *rec
		last := now
		cp.LastClockUTC = &last
		rec.LastClockUTC = &last
		if err := s.writeAtomic(rec); err != nil {
			return err
		}
		out = &cp
		return nil
	})
	return out, err
}

// Disarm is allowed from any turn (fail-safe).
func (s *SessionStore) Disarm() (*SessionRecord, error) {
	var out *SessionRecord
	err := s.withLock(func() error {
		rec, err := s.loadUnlocked()
		if err != nil {
			if os.IsNotExist(err) {
				return ErrSessionNotArmed
			}
			return err
		}
		rec.Armed = false
		now := s.now()
		if rec.DisarmedAt == nil {
			disarmed := now
			rec.DisarmedAt = &disarmed
		}
		rec.UpdatedAt = now
		if err := s.writeAtomic(rec); err != nil {
			return err
		}
		cp := *rec
		out = &cp
		return nil
	})
	return out, err
}

// Load returns the current session file (armed or not).
func (s *SessionStore) Load() (*SessionRecord, error) {
	var out *SessionRecord
	err := s.withLock(func() error {
		rec, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		cp := *rec
		out = &cp
		return nil
	})
	return out, err
}

// CheckResult is the outcome of an armed session check before claim.
type CheckResult struct {
	Session    *SessionRecord
	Occurrence time.Time
	SkipMissed []time.Time
	Accepted   bool
	Reason     string
}

// DeriveOccurrence returns the time-grid occurrence for now relative to anchor/interval.
func DeriveOccurrence(anchor time.Time, interval time.Duration, now time.Time) time.Time {
	anchor = anchor.UTC()
	now = now.UTC()
	if now.Before(anchor) {
		return anchor
	}
	elapsed := now.Sub(anchor)
	n := elapsed / interval
	return anchor.Add(n * interval)
}

func (s *SessionStore) disarmUnlocked(rec *SessionRecord, now time.Time) error {
	rec.Armed = false
	if rec.DisarmedAt == nil {
		disarmed := now
		rec.DisarmedAt = &disarmed
	}
	rec.UpdatedAt = now
	return s.writeAtomic(rec)
}

func (s *SessionStore) checkArmedUnlocked(rec *SessionRecord, currentToken string, lifecycleOK bool) (*CheckResult, error) {
	if rec == nil || !rec.Armed {
		return nil, ErrSessionNotArmed
	}
	now := s.now()
	if rec.LastClockUTC != nil && now.Before(rec.LastClockUTC.UTC()) {
		return nil, fmt.Errorf("%w: now=%s last=%s", ErrClockRewind, now.Format(time.RFC3339), rec.LastClockUTC.UTC().Format(time.RFC3339))
	}
	if rec.Interval < CompiledMinInterval {
		return nil, fmt.Errorf("%w: interval=%s below minimum %s", ErrSessionCeiling, rec.Interval, CompiledMinInterval)
	}
	if strings.TrimSpace(currentToken) == "" || !lifecycleOK || currentToken != rec.LifecycleToken {
		if err := s.disarmUnlocked(rec, now); err != nil {
			return nil, fmt.Errorf("%w: lifecycle deny and disarm persistence failed: %v", ErrSessionLifecycle, err)
		}
		return nil, fmt.Errorf("%w: lifecycle token empty, mismatch, or deny", ErrSessionLifecycle)
	}
	if now.Before(rec.AnchorAt.UTC()) {
		rec.LastClockUTC = &now
		rec.UpdatedAt = now
		if err := s.writeAtomic(rec); err != nil {
			return nil, err
		}
		cp := *rec
		return &CheckResult{Session: &cp, Occurrence: rec.AnchorAt.UTC(), Accepted: false, Reason: "not_due"}, nil
	}

	occ := DeriveOccurrence(rec.AnchorAt, rec.Interval, now)
	skipCount := int64(0)
	if rec.LastOccUTC != nil {
		next := rec.LastOccUTC.UTC().Add(rec.Interval)
		if next.Before(occ) {
			skipCount = int64(occ.Sub(next) / rec.Interval)
			if next.Add(time.Duration(skipCount) * rec.Interval).Before(occ) {
				skipCount++
			}
		}
	}
	late := now.Sub(occ)
	accepted := late <= rec.Lateness
	if !accepted {
		skipCount++
	}
	if skipCount > CompiledMaxSkipMissed {
		return nil, fmt.Errorf("%w: missed=%d max=%d", ErrSkipLimit, skipCount, CompiledMaxSkipMissed)
	}
	skipped := make([]time.Time, 0, skipCount)
	if rec.LastOccUTC != nil {
		for next := rec.LastOccUTC.UTC().Add(rec.Interval); next.Before(occ); next = next.Add(rec.Interval) {
			skipped = append(skipped, next)
		}
	}
	reason := "ok"
	if !accepted {
		reason = "lateness_exceeded"
		skipped = append(skipped, occ)
	}
	rec.LastClockUTC = &now
	rec.UpdatedAt = now
	if err := s.writeAtomic(rec); err != nil {
		return nil, err
	}
	cp := *rec
	return &CheckResult{Session: &cp, Occurrence: occ, SkipMissed: skipped, Accepted: accepted, Reason: reason}, nil
}

// CheckArmed validates lifecycle + clock policy and computes the next acceptable occurrence.
// Empty currentToken is always a lifecycle denial.
func (s *SessionStore) CheckArmed(currentToken string, lifecycleOK bool) (*CheckResult, error) {
	var out *CheckResult
	err := s.withLock(func() error {
		rec, err := s.loadUnlocked()
		if err != nil {
			if os.IsNotExist(err) {
				return ErrSessionNotArmed
			}
			return err
		}
		out, err = s.checkArmedUnlocked(rec, currentToken, lifecycleOK)
		return err
	})
	return out, err
}

// MarkOccurrenceAccepted records last accepted occurrence after a successful claim.
func (s *SessionStore) MarkOccurrenceAccepted(occ time.Time) error {
	return s.withLock(func() error {
		rec, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		o := occ.UTC()
		rec.LastOccUTC = &o
		now := s.now()
		rec.LastClockUTC = &now
		rec.UpdatedAt = now
		return s.writeAtomic(rec)
	})
}

// OccurrenceClaimOptions binds all authority used by a v2 claim.
type OccurrenceClaimOptions struct {
	Probe      LifecycleProbe
	CallerUTC  time.Time
	WorkflowID string
	Asset      string
	Owner      string
	Lease      time.Duration
	Ledger     *SlotLedger
	Permits    *PermitStore
}

// ClaimOccurrence keeps the authority decision and durable claim in one lock order:
// session lock -> lifecycle probe -> ledger global/slot locks -> permit lock.
// No code holding a ledger or permit lock may acquire the session lock.
func (s *SessionStore) ClaimOccurrence(opts OccurrenceClaimOptions) (*SlotRecord, *CheckResult, error) {
	if opts.Ledger == nil || opts.Permits == nil || opts.Probe == nil {
		return nil, nil, fmt.Errorf("occurrence claim requires ledger, permit store, and lifecycle probe")
	}
	var claimed *SlotRecord
	var check *CheckResult
	err := s.withLock(func() error {
		rec, err := s.loadUnlocked()
		if err != nil {
			if os.IsNotExist(err) {
				return ErrSessionNotArmed
			}
			return err
		}
		if !rec.Armed {
			return ErrSessionNotArmed
		}
		live, ok, lifecycleErr := EvaluateLifecycle(opts.Probe, rec.LifecycleToken)
		if lifecycleErr != nil || !ok {
			now := s.now()
			if disarmErr := s.disarmUnlocked(rec, now); disarmErr != nil {
				return fmt.Errorf("%w: lifecycle=%v disarm=%v", ErrSessionLifecycle, lifecycleErr, disarmErr)
			}
			if lifecycleErr != nil {
				return fmt.Errorf("%w: %v", ErrSessionLifecycle, lifecycleErr)
			}
			return fmt.Errorf("%w: live token mismatch", ErrSessionLifecycle)
		}
		check, err = s.checkArmedUnlocked(rec, live, ok)
		if err != nil {
			return err
		}
		for _, missed := range check.SkipMissed {
			key := SlotKeyV2(opts.WorkflowID, opts.Asset, missed)
			if err := opts.Ledger.MarkGap(key); err != nil {
				existing, loadErr := opts.Ledger.Load(key)
				if loadErr != nil || existing.State != SlotGap {
					return fmt.Errorf("mark skipped occurrence %s: %w", missed.Format(time.RFC3339), err)
				}
			}
		}
		if !check.Accepted {
			return fmt.Errorf("occurrence refused: %s", check.Reason)
		}
		if !opts.CallerUTC.UTC().Equal(check.Occurrence.UTC()) {
			return fmt.Errorf("caller occurrence %s does not equal authoritative occurrence %s",
				opts.CallerUTC.UTC().Format(time.RFC3339), check.Occurrence.UTC().Format(time.RFC3339))
		}
		claimed, err = opts.Ledger.Claim(SlotKeyV2(opts.WorkflowID, opts.Asset, check.Occurrence), opts.Owner, opts.Lease)
		if err != nil {
			return err
		}
		if _, err := opts.Permits.Issue(PermitRecord{
			ReportID:       claimed.ReportID,
			SessionID:      rec.SessionID,
			OccurrenceUTC:  check.Occurrence,
			FenceToken:     claimed.FenceToken,
			LifecycleToken: live,
			Epoch:          rec.Epoch,
		}); err != nil {
			return err
		}
		o := check.Occurrence.UTC()
		rec.LastOccUTC = &o
		now := s.now()
		rec.LastClockUTC = &now
		rec.UpdatedAt = now
		if err := s.writeAtomic(rec); err != nil {
			return fmt.Errorf("mark occurrence accepted: %w", err)
		}
		return nil
	})
	return claimed, check, err
}

// RefuseRaiseConfig returns error if env/config attempts to raise ceilings or disable precheck.
func RefuseRaiseConfig(maxItems int, lateness time.Duration, precheckMode string) error {
	mode := strings.TrimSpace(strings.ToLower(precheckMode))
	if mode == "off" {
		return fmt.Errorf("%w: PRECHECK_MODE=off forbidden", ErrSessionCeiling)
	}
	if maxItems > CompiledMaxItems {
		return fmt.Errorf("%w: max_items raise forbidden", ErrSessionCeiling)
	}
	if lateness > CompiledLateness {
		return fmt.Errorf("%w: lateness raise forbidden", ErrSessionCeiling)
	}
	return nil
}
