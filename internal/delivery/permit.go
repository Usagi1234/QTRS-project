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

var (
	ErrPermitMissing   = errors.New("permit_missing")
	ErrPermitMismatch  = errors.New("permit_mismatch")
	ErrPermitImmutable = errors.New("permit_payload_sha_immutable")
	ErrPermitExpired   = errors.New("permit_expired")
)

// PermitRecord is issued at Claim; payload_sha256 bound once at mark-staged (F-3).
type PermitRecord struct {
	ReportID       string     `json:"report_id"`
	SessionID      string     `json:"session_id"`
	OccurrenceUTC  time.Time  `json:"occurrence_utc"`
	FenceToken     int64      `json:"fence_token"`
	LifecycleToken string     `json:"lifecycle_token"`
	PayloadSHA256  string     `json:"payload_sha256,omitempty"`
	IssuedUTC      time.Time  `json:"issued_utc"`
	Epoch          int64      `json:"epoch"`
	BoundAtUTC     *time.Time `json:"payload_bound_at_utc,omitempty"`
}

// PermitStore keeps permits beside the spool: <spoolDir>/permits/<report_id>.json
type PermitStore struct {
	SpoolDir string
	Now      func() time.Time
}

func (p *PermitStore) now() time.Time {
	if p != nil && p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p *PermitStore) dir() string {
	return filepath.Join(p.SpoolDir, "permits")
}

func (p *PermitStore) pathFor(reportID string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, reportID)
	return filepath.Join(p.dir(), safe+".json")
}

func (p *PermitStore) Ensure() error {
	if p == nil || strings.TrimSpace(p.SpoolDir) == "" {
		return errors.New("spool dir required for permits")
	}
	return os.MkdirAll(p.dir(), 0o700)
}

func (p *PermitStore) withLock(reportID string, fn func() error) error {
	if err := p.Ensure(); err != nil {
		return err
	}
	lp := p.pathFor(reportID) + ".lock"
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("permit lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (p *PermitStore) writeAtomic(rec *PermitRecord) error {
	path := p.pathFor(rec.ReportID)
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
	return os.Rename(tmp, path)
}

func (p *PermitStore) loadUnlocked(reportID string) (*PermitRecord, error) {
	raw, err := os.ReadFile(p.pathFor(reportID))
	if err != nil {
		return nil, err
	}
	var rec PermitRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// Issue creates a permit at Claim time (payload_sha256 empty until mark-staged).
func (p *PermitStore) Issue(rec PermitRecord) (*PermitRecord, error) {
	rec.ReportID = strings.TrimSpace(rec.ReportID)
	if rec.ReportID == "" {
		return nil, fmt.Errorf("report_id required")
	}
	if strings.TrimSpace(rec.SessionID) == "" {
		return nil, fmt.Errorf("session_id required")
	}
	if rec.OccurrenceUTC.IsZero() {
		return nil, fmt.Errorf("occurrence_utc required")
	}
	if strings.TrimSpace(rec.LifecycleToken) == "" {
		return nil, fmt.Errorf("lifecycle_token required")
	}
	rec.PayloadSHA256 = ""
	rec.BoundAtUTC = nil
	rec.IssuedUTC = p.now()
	if rec.Epoch == 0 {
		rec.Epoch = rec.IssuedUTC.UnixNano()
	}
	var out *PermitRecord
	err := p.withLock(rec.ReportID, func() error {
		if _, err := p.loadUnlocked(rec.ReportID); err == nil {
			return fmt.Errorf("%w: report_id=%s already issued", ErrPermitMismatch, rec.ReportID)
		} else if !os.IsNotExist(err) {
			return err
		}
		cp := rec
		if err := p.writeAtomic(&cp); err != nil {
			return err
		}
		out = &cp
		return nil
	})
	return out, err
}

// BindPayloadSHA writes payload_sha256 once at mark-staged; later changes refuse (F-3).
func (p *PermitStore) BindPayloadSHA(reportID, payloadSHA string) (*PermitRecord, error) {
	reportID = strings.TrimSpace(reportID)
	payloadSHA = strings.TrimSpace(payloadSHA)
	if reportID == "" || payloadSHA == "" {
		return nil, fmt.Errorf("report_id and payload_sha256 required")
	}
	var out *PermitRecord
	err := p.withLock(reportID, func() error {
		rec, err := p.loadUnlocked(reportID)
		if err != nil {
			if os.IsNotExist(err) {
				return ErrPermitMissing
			}
			return err
		}
		if rec.PayloadSHA256 != "" {
			if rec.PayloadSHA256 != payloadSHA {
				return fmt.Errorf("%w: existing=%s new=%s", ErrPermitImmutable, rec.PayloadSHA256, payloadSHA)
			}
			cp := *rec
			out = &cp
			return nil
		}
		now := p.now()
		rec.PayloadSHA256 = payloadSHA
		rec.BoundAtUTC = &now
		if err := p.writeAtomic(rec); err != nil {
			return err
		}
		cp := *rec
		out = &cp
		return nil
	})
	return out, err
}

// PermitValidation enables the full delivery-time session and live-lifecycle gate.
// Callers that only inspect/bind a permit (for example mark-staged) omit it.
type PermitValidation struct {
	Sessions *SessionStore
	Probe    LifecycleProbe

	// RequireArmed demands rec.Armed == true with NO Stop-finish exception.
	//
	// The Stop-finish exception below exists so that work already BEGUN may finish, which
	// is correct for mark-staged and begin-drain. A FIRST consume (mark-collecting) BEGINS
	// work, so it must be strictly stricter: an occurrence handed off before a Stop must
	// not start a collection on a session the Owner has already stopped. The zero value is
	// false, so every existing caller keeps its current behaviour unchanged.
	RequireArmed bool
}

// RequirePermit loads and validates immutable binding fields. When delivery
// validation is supplied, all authority fields and the live session are required.
func (p *PermitStore) RequirePermit(want PermitRecord, requirePayloadBound bool, validation ...PermitValidation) (*PermitRecord, error) {
	want.ReportID = strings.TrimSpace(want.ReportID)
	if want.ReportID == "" {
		return nil, fmt.Errorf("report_id required")
	}
	var out *PermitRecord
	err := p.withLock(want.ReportID, func() error {
		rec, err := p.loadUnlocked(want.ReportID)
		if err != nil {
			if os.IsNotExist(err) {
				return ErrPermitMissing
			}
			return err
		}
		if want.SessionID != "" && rec.SessionID != want.SessionID {
			return fmt.Errorf("%w: session_id", ErrPermitMismatch)
		}
		if !want.OccurrenceUTC.IsZero() && !rec.OccurrenceUTC.UTC().Equal(want.OccurrenceUTC.UTC()) {
			return fmt.Errorf("%w: occurrence_utc", ErrPermitMismatch)
		}
		if want.FenceToken != 0 && rec.FenceToken != want.FenceToken {
			return fmt.Errorf("%w: fence_token", ErrPermitMismatch)
		}
		if want.LifecycleToken != "" && rec.LifecycleToken != want.LifecycleToken {
			return fmt.Errorf("%w: lifecycle_token", ErrPermitMismatch)
		}
		if want.Epoch != 0 && rec.Epoch != want.Epoch {
			return fmt.Errorf("%w: epoch", ErrPermitMismatch)
		}
		if requirePayloadBound {
			if strings.TrimSpace(rec.PayloadSHA256) == "" {
				return fmt.Errorf("%w: payload_sha256 not bound", ErrPermitMissing)
			}
			if want.PayloadSHA256 != "" && rec.PayloadSHA256 != want.PayloadSHA256 {
				return fmt.Errorf("%w: payload_sha256", ErrPermitMismatch)
			}
		}
		cp := *rec
		out = &cp
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(validation) > 0 {
		if len(validation) != 1 || validation[0].Sessions == nil || validation[0].Probe == nil {
			return nil, fmt.Errorf("%w: session store and lifecycle probe required", ErrPermitMismatch)
		}
		if want.SessionID == "" || want.OccurrenceUTC.IsZero() || want.FenceToken <= 0 ||
			want.Epoch == 0 || want.LifecycleToken == "" {
			return nil, fmt.Errorf("%w: complete session_id, occurrence, fence, epoch, and lifecycle binding required", ErrPermitMismatch)
		}
		if err := validation[0].Sessions.validatePermitForDelivery(out, validation[0].Probe, validation[0].RequireArmed); err != nil {
			return nil, err
		}
	}
	return out, err
}

func (s *SessionStore) validatePermitForDelivery(permit *PermitRecord, probe LifecycleProbe, requireArmed bool) error {
	return s.withLock(func() error {
		rec, err := s.loadUnlocked()
		if err != nil {
			return err
		}
		if permit == nil || rec.SessionID != permit.SessionID || rec.Epoch == 0 || rec.Epoch != permit.Epoch {
			return fmt.Errorf("%w: stale or foreign session epoch", ErrPermitMismatch)
		}
		if permit.FenceToken <= 0 || permit.OccurrenceUTC.IsZero() || permit.LifecycleToken == "" ||
			permit.LifecycleToken != rec.LifecycleToken {
			return fmt.Errorf("%w: incomplete permit authority binding", ErrPermitMismatch)
		}
		if rec.Interval < CompiledMinInterval || permit.OccurrenceUTC.Before(rec.AnchorAt) ||
			permit.OccurrenceUTC.Sub(rec.AnchorAt)%rec.Interval != 0 {
			return fmt.Errorf("%w: occurrence not on stored session grid", ErrPermitMismatch)
		}
		if rec.LastOccUTC == nil || permit.OccurrenceUTC.After(rec.LastOccUTC.UTC()) {
			return fmt.Errorf("%w: occurrence was not accepted by stored session", ErrPermitMismatch)
		}
		now := s.now()
		deadline := permit.OccurrenceUTC.UTC().Add(CompiledPermitFinishWindow)
		if now.After(deadline) {
			return fmt.Errorf("%w: deadline=%s now=%s", ErrPermitExpired, deadline.Format(time.RFC3339), now.Format(time.RFC3339))
		}
		if !rec.Armed {
			// A FIRST consume may never ride the Stop-finish exception: permits are issued
			// at claim time, so an unconsumed handoff always satisfies
			// IssuedUTC <= DisarmedAt and would otherwise start new work on a stopped
			// session.
			if requireArmed {
				return fmt.Errorf("%w: session is not armed; a first consume requires an armed session (no Stop-finish exception)", ErrPermitMismatch)
			}
			if rec.DisarmedAt == nil || rec.DisarmedAt.Before(permit.IssuedUTC) {
				return fmt.Errorf("%w: session disarmed without valid Stop-finish state", ErrPermitMismatch)
			}
		}
		live, ok, lifecycleErr := EvaluateLifecycle(probe, rec.LifecycleToken)
		if lifecycleErr != nil || !ok || live == "" || live != permit.LifecycleToken {
			if disarmErr := s.disarmUnlocked(rec, now); disarmErr != nil {
				return fmt.Errorf("%w: lifecycle deny and disarm persistence failed: %v", ErrPermitMismatch, disarmErr)
			}
			return fmt.Errorf("%w: live lifecycle mismatch: %v", ErrPermitMismatch, lifecycleErr)
		}
		return nil
	})
}

// Load returns the permit if present.
func (p *PermitStore) Load(reportID string) (*PermitRecord, error) {
	var out *PermitRecord
	err := p.withLock(reportID, func() error {
		rec, err := p.loadUnlocked(reportID)
		if err != nil {
			return err
		}
		cp := *rec
		out = &cp
		return nil
	})
	return out, err
}
