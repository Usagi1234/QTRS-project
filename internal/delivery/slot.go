package delivery

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const (
	SlotFree       = "free"
	SlotClaimed    = "claimed"
	SlotCollecting = "collecting"
	SlotStaged     = "staged"
	SlotDraining   = "draining"
	SlotDone       = "done"
	SlotGap        = "gap"
	SlotFailed     = "failed"
)

// ErrSlotConflict is a typed recoverable conflict (no auto-reclaim / no overlapping collection).
var ErrSlotConflict = errors.New("slot_conflict")

// SlotKey identifies a collection slot: workflow + asset + UTC boundary.
// v1 Bangkok paths continue to store BangkokSlotBoundary in BoundaryUTC.
// SlotKeyV2 / occurrence sessions store the exact occurrence_utc in BoundaryUTC (no Bangkok floor).
type SlotKey struct {
	WorkflowID  string    `json:"workflow_id"`
	Asset       string    `json:"asset"`
	BoundaryUTC time.Time `json:"boundary_utc"`
	KeyVersion  string    `json:"key_version,omitempty"`
}

// SlotKeyV2 builds an occurrence-keyed slot (R2). Does not apply Bangkok floor.
func SlotKeyV2(workflowID, asset string, occurrenceUTC time.Time) SlotKey {
	return SlotKey{WorkflowID: workflowID, Asset: asset, BoundaryUTC: occurrenceUTC.UTC(), KeyVersion: "v2"}
}

func (k SlotKey) String() string {
	prefix := ""
	if k.KeyVersion == "v2" {
		prefix = "v2|"
	}
	return fmt.Sprintf("%s%s|%s|%s", prefix, k.WorkflowID, k.Asset, k.BoundaryUTC.UTC().Format(time.RFC3339))
}

func (k SlotKey) fileName() string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_', r == ':':
			return r
		default:
			return '_'
		}
	}, k.String())
	return safe + ".json"
}

// SlotRecord freezes report identity per slot and tracks lease/fencing.
type SlotRecord struct {
	Key                SlotKey    `json:"key"`
	State              string     `json:"state"`
	ReportID           string     `json:"report_id,omitempty"`
	PayloadSHA256      string     `json:"payload_sha256,omitempty"`
	LeaseOwner         string     `json:"lease_owner,omitempty"`
	LeaseUntil         *time.Time `json:"lease_until,omitempty"`
	FenceToken         int64      `json:"fence_token"`
	CollectionTerminal bool       `json:"collection_terminal"`
	FailedOwner        string     `json:"failed_owner,omitempty"`
	FailureReason      string     `json:"failure_reason,omitempty"`
	FailureEvidence    string     `json:"failure_evidence,omitempty"`
	UpdatedAt          time.Time  `json:"updated_at"`
}

// SlotLedger is a durable filesystem ledger for collection slots.
type SlotLedger struct {
	Dir string
	Now func() time.Time
}

func (l *SlotLedger) now() time.Time {
	if l != nil && l.Now != nil {
		return l.Now().UTC()
	}
	return time.Now().UTC()
}

func (l *SlotLedger) Ensure() error {
	if l == nil || strings.TrimSpace(l.Dir) == "" {
		return errors.New("slot ledger dir required")
	}
	return os.MkdirAll(l.Dir, 0o700)
}

func (l *SlotLedger) path(key SlotKey) string {
	return filepath.Join(l.Dir, key.fileName())
}

func (l *SlotLedger) lockPath(key SlotKey) string {
	return l.path(key) + ".lock"
}

// globalLedgerLock serializes cross-boundary single-flight checks for one ledger dir.
func (l *SlotLedger) globalLockPath() string {
	return filepath.Join(l.Dir, "_ledger.lock")
}

func (l *SlotLedger) withGlobalLock(fn func() error) error {
	if err := l.Ensure(); err != nil {
		return err
	}
	lp := l.globalLockPath()
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("ledger lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

// withSlotLock takes an exclusive cross-process flock around load-modify-write.
func (l *SlotLedger) withSlotLock(key SlotKey, fn func() error) error {
	if err := l.Ensure(); err != nil {
		return err
	}
	lp := l.lockPath(key)
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("slot lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (l *SlotLedger) writeAtomic(rec *SlotRecord) error {
	path := l.path(rec.Key)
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
	if dir, err := os.Open(l.Dir); err == nil {
		_ = dir.Sync()
		_ = dir.Close()
	}
	return nil
}

func (l *SlotLedger) loadUnlocked(key SlotKey) (*SlotRecord, error) {
	raw, err := os.ReadFile(l.path(key))
	if err != nil {
		return nil, err
	}
	var rec SlotRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

func (l *SlotLedger) Load(key SlotKey) (*SlotRecord, error) {
	var rec *SlotRecord
	err := l.withSlotLock(key, func() error {
		var e error
		rec, e = l.loadUnlocked(key)
		return e
	})
	return rec, err
}

// BangkokSlotBoundary returns the UTC instant of the Asia/Bangkok four-hour slot containing t.
func BangkokSlotBoundary(t time.Time) (time.Time, error) {
	loc, err := time.LoadLocation("Asia/Bangkok")
	if err != nil {
		return time.Time{}, err
	}
	local := t.In(loc)
	hour := (local.Hour() / 4) * 4
	boundary := time.Date(local.Year(), local.Month(), local.Day(), hour, 0, 0, 0, loc)
	return boundary.UTC(), nil
}

func slotConflict(msg string) error {
	return fmt.Errorf("%w: %s", ErrSlotConflict, msg)
}

// activeCollectionOpen reports claimed/collecting without collection_terminal.
func activeCollectionOpen(rec *SlotRecord) bool {
	if rec == nil {
		return false
	}
	if rec.CollectionTerminal {
		return false
	}
	return rec.State == SlotClaimed || rec.State == SlotCollecting
}

// findActiveOtherBoundary scans ledger for another open collection on same workflow+asset.
func (l *SlotLedger) findActiveOtherBoundary(key SlotKey) (*SlotRecord, error) {
	entries, err := os.ReadDir(l.Dir)
	if err != nil {
		return nil, err
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), "_") {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(l.Dir, e.Name()))
		if err != nil {
			continue
		}
		var rec SlotRecord
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if rec.Key.WorkflowID != key.WorkflowID || rec.Key.Asset != key.Asset {
			continue
		}
		if rec.Key.BoundaryUTC.UTC().Equal(key.BoundaryUTC.UTC()) && rec.Key.KeyVersion == key.KeyVersion {
			continue
		}
		if activeCollectionOpen(&rec) {
			cp := rec
			return &cp, nil
		}
	}
	return nil, nil
}

// Claim atomically claims a free slot for a unique invocation owner.
// Same-owner reclaim and expiry-only reclaim without a prior terminal collection are refused.
func (l *SlotLedger) Claim(key SlotKey, owner string, lease time.Duration) (*SlotRecord, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, fmt.Errorf("owner required (unique invocation id)")
	}
	var out *SlotRecord
	err := l.withGlobalLock(func() error {
		return l.withSlotLock(key, func() error {
			now := l.now()
			until := now.Add(lease)
			rec, err := l.loadUnlocked(key)
			if err != nil {
				if !os.IsNotExist(err) {
					return err
				}
				rec = &SlotRecord{Key: key, State: SlotFree, FenceToken: 0}
			}
			if rec.State == SlotDone || rec.State == SlotStaged || rec.State == SlotDraining || rec.State == SlotGap || rec.State == SlotFailed {
				return slotConflict(fmt.Sprintf("slot already %s (report_id=%s)", rec.State, rec.ReportID))
			}
			if activeCollectionOpen(rec) {
				if rec.LeaseOwner == owner {
					return slotConflict(fmt.Sprintf("same_owner_reclaim_refused owner=%s report_id=%s", owner, rec.ReportID))
				}
				if rec.LeaseUntil != nil && rec.LeaseUntil.After(now) {
					return slotConflict(fmt.Sprintf("slot leased by %s until %s", rec.LeaseOwner, rec.LeaseUntil.Format(time.RFC3339)))
				}
				// Expired lease alone is not reclaim authority without terminal collection proof.
				return slotConflict(fmt.Sprintf("expired_unproven_lease_refused owner=%s report_id=%s; manual verified recovery required", rec.LeaseOwner, rec.ReportID))
			}
			if other, err := l.findActiveOtherBoundary(key); err != nil {
				return err
			} else if other != nil {
				return slotConflict(fmt.Sprintf("cross_boundary_active workflow=%s asset=%s other_boundary=%s owner=%s",
					key.WorkflowID, key.Asset, other.Key.BoundaryUTC.UTC().Format(time.RFC3339), other.LeaseOwner))
			}
			if strings.TrimSpace(rec.ReportID) == "" {
				id, err := NewULID()
				if err != nil {
					return err
				}
				rec.ReportID = id
			}
			rec.State = SlotClaimed
			rec.LeaseOwner = owner
			rec.LeaseUntil = &until
			rec.FenceToken++
			rec.UpdatedAt = now
			if err := l.writeAtomic(rec); err != nil {
				return err
			}
			cp := *rec
			out = &cp
			return nil
		})
	})
	return out, err
}

// MarkCollecting atomically consumes a claimed handoff exactly once (single-use).
//
// Stage 1b of QTRS-P3-GO-SCHEDULER-DESIGN-001 R2: when the scheduler claims an
// occurrence before sending a signed webhook delivery, the graph verifier must CONSUME
// that handoff as its first action instead of merely reading it. Because SlotCollecting
// is otherwise never written, a read-only verifier predicate of state==claimed stays
// true for the whole collection window, so a replayed delivery carrying the legitimate
// report_id/lease_owner/fence_token would verify again and start a second paid run.
// This transition closes that window: the first delivery wins, every later one is
// refused here with ErrSlotConflict.
//
// The lease owner, lease deadline and fence token are intentionally left unchanged, so
// MarkStagedPayload and MarkFailed continue to work on the same collection fence.
func (l *SlotLedger) MarkCollecting(key SlotKey, owner string, fence int64, reportID string) (*SlotRecord, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, fmt.Errorf("owner required (lease owner from claim)")
	}
	var out *SlotRecord
	err := l.withSlotLock(key, func() error {
		rec, err := l.loadUnlocked(key)
		if err != nil {
			return err
		}
		if rec.CollectionTerminal {
			return slotConflict(fmt.Sprintf("slot already terminal %s (report_id=%s)", rec.State, rec.ReportID))
		}
		if rec.State == SlotCollecting {
			return slotConflict(fmt.Sprintf("handoff_already_consumed report_id=%s owner=%s", rec.ReportID, rec.LeaseOwner))
		}
		if rec.State != SlotClaimed {
			return slotConflict(fmt.Sprintf("slot state %s cannot mark-collecting (need claimed)", rec.State))
		}
		if rec.LeaseOwner != owner || rec.FenceToken != fence {
			return fmt.Errorf("slot fence mismatch")
		}
		if reportID = strings.TrimSpace(reportID); reportID != "" && rec.ReportID != reportID {
			return fmt.Errorf("report_id mismatch: claimed=%s handoff=%s", rec.ReportID, reportID)
		}
		rec.State = SlotCollecting
		rec.UpdatedAt = l.now()
		if err := l.writeAtomic(rec); err != nil {
			return err
		}
		cp := *rec
		out = &cp
		return nil
	})
	return out, err
}

// MarkStaged is removed as a zero-sha entrypoint. Call MarkStagedPayload with a non-empty payloadSHA256.
func (l *SlotLedger) MarkStaged(key SlotKey, owner string, fence int64, reportID string) error {
	return fmt.Errorf("MarkStaged without payload_sha256 is forbidden; use MarkStagedPayload")
}

// MarkStagedPayload freezes report_id and mandatory payload sha256 for exact-byte replay.
// Caller (CLI) must verify Spool.Load(reportID).PayloadSHA256 == payloadSHA256 and state pending before invoke.
func (l *SlotLedger) MarkStagedPayload(key SlotKey, owner string, fence int64, reportID, payloadSHA256 string) error {
	return l.withSlotLock(key, func() error {
		rec, err := l.loadUnlocked(key)
		if err != nil {
			return err
		}
		if rec.LeaseOwner != owner || rec.FenceToken != fence {
			return fmt.Errorf("slot fence mismatch")
		}
		if !rec.CollectionTerminal && rec.State != SlotClaimed && rec.State != SlotCollecting {
			return fmt.Errorf("slot not claimable for staging: %s", rec.State)
		}
		if strings.TrimSpace(reportID) == "" {
			return fmt.Errorf("report_id required")
		}
		payloadSHA256 = strings.TrimSpace(payloadSHA256)
		if payloadSHA256 == "" {
			return fmt.Errorf("payload_sha256 required")
		}
		if rec.ReportID != "" && rec.ReportID != reportID {
			return fmt.Errorf("report_id mismatch: claimed=%s staged=%s", rec.ReportID, reportID)
		}
		rec.ReportID = reportID
		rec.PayloadSHA256 = payloadSHA256
		rec.State = SlotStaged
		rec.CollectionTerminal = true
		rec.LeaseOwner = ""
		rec.LeaseUntil = nil
		rec.UpdatedAt = l.now()
		return l.writeAtomic(rec)
	})
}

// MarkGap records a missed slot without fabricating historical collection.
func (l *SlotLedger) MarkGap(key SlotKey) error {
	return l.withSlotLock(key, func() error {
		if _, err := l.loadUnlocked(key); err == nil {
			return fmt.Errorf("slot already exists")
		} else if !os.IsNotExist(err) {
			return err
		}
		rec := &SlotRecord{
			Key:       key,
			State:     SlotGap,
			UpdatedAt: l.now(),
		}
		return l.writeAtomic(rec)
	})
}

// BeginDrain marks staged slot for delivery without recollection.
// Active foreign drain leases are refused; fence advances on successful begin.
func (l *SlotLedger) BeginDrain(key SlotKey, owner string) (*SlotRecord, error) {
	owner = strings.TrimSpace(owner)
	if owner == "" {
		return nil, fmt.Errorf("owner required")
	}
	var out *SlotRecord
	err := l.withSlotLock(key, func() error {
		rec, err := l.loadUnlocked(key)
		if err != nil {
			return err
		}
		if rec.State != SlotStaged && rec.State != SlotDraining {
			return fmt.Errorf("slot not staged: %s", rec.State)
		}
		if strings.TrimSpace(rec.PayloadSHA256) == "" {
			return fmt.Errorf("slot not legally staged: missing payload_sha256 binding")
		}
		now := l.now()
		if rec.State == SlotDraining && rec.LeaseUntil != nil && rec.LeaseUntil.After(now) && rec.LeaseOwner != "" && rec.LeaseOwner != owner {
			return fmt.Errorf("slot drain leased by %s until %s", rec.LeaseOwner, rec.LeaseUntil.Format(time.RFC3339))
		}
		until := now.Add(2 * time.Minute)
		rec.State = SlotDraining
		rec.LeaseOwner = owner
		rec.LeaseUntil = &until
		rec.FenceToken++
		rec.UpdatedAt = now
		if err := l.writeAtomic(rec); err != nil {
			return err
		}
		cp := *rec
		out = &cp
		return nil
	})
	return out, err
}

// MarkDone completes delivery drain with owner+fence validation.
func (l *SlotLedger) MarkDone(key SlotKey, owner string, fence int64) error {
	return l.withSlotLock(key, func() error {
		rec, err := l.loadUnlocked(key)
		if err != nil {
			return err
		}
		if rec.LeaseOwner != owner || rec.FenceToken != fence {
			return fmt.Errorf("slot fence mismatch")
		}
		if rec.State != SlotDraining {
			return fmt.Errorf("slot not draining: %s", rec.State)
		}
		rec.State = SlotDone
		rec.LeaseOwner = ""
		rec.LeaseUntil = nil
		rec.UpdatedAt = l.now()
		return l.writeAtomic(rec)
	})
}

// MarkFailed records a verified terminal collection failure (owner+fence checked).
// Refuses unknown/in-flight/ambiguous delivery holds and immutable failed slots.
// Unblocks future boundaries only via CollectionTerminal; same slot remains unreclaimable.
func (l *SlotLedger) MarkFailed(key SlotKey, owner string, fence int64, reason, evidence string) error {
	owner = strings.TrimSpace(owner)
	reason = strings.TrimSpace(reason)
	evidence = strings.TrimSpace(evidence)
	if owner == "" || reason == "" {
		return fmt.Errorf("owner and reason required")
	}
	if evidence == "" {
		return fmt.Errorf("evidence required")
	}
	return l.withSlotLock(key, func() error {
		rec, err := l.loadUnlocked(key)
		if err != nil {
			return err
		}
		if rec.State == SlotFailed {
			return fmt.Errorf("slot already failed (immutable)")
		}
		if rec.State != SlotClaimed && rec.State != SlotCollecting {
			return fmt.Errorf("slot state %s cannot mark-failed (need verified stopped collection under lease)", rec.State)
		}
		if rec.LeaseOwner != owner || rec.FenceToken != fence {
			return fmt.Errorf("slot fence mismatch")
		}
		// Persist audit fields before clearing the live lease.
		rec.State = SlotFailed
		rec.CollectionTerminal = true
		rec.FailedOwner = owner
		rec.FailureReason = reason
		rec.FailureEvidence = evidence
		rec.LeaseOwner = ""
		rec.LeaseUntil = nil
		rec.UpdatedAt = l.now()
		return l.writeAtomic(rec)
	})
}
