package delivery

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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
	SpoolPending     = "pending"
	SpoolInFlight    = "in_flight"
	SpoolAccepted    = "accepted"
	SpoolQuarantined = "quarantined"
	SpoolRejected    = "rejected_permanent"
	SpoolRetryWait   = "retry_wait"
	SpoolFailed      = "failed"
	SpoolAmbiguous   = "ambiguous"
)

// ErrSpoolBusy means another delivery already holds in_flight (no POST).
var ErrSpoolBusy = errors.New("spool_in_flight_held")

// ErrSpoolTerminal means the record is terminal and must not mutate/POST.
var ErrSpoolTerminal = errors.New("spool_terminal")

var spoolTerminal = map[string]bool{
	SpoolAccepted:    true,
	SpoolRejected:    true,
	SpoolQuarantined: true,
	SpoolAmbiguous:   true,
	SpoolFailed:      true,
}

// Allowed Transition edges under flock (unknown edges refuse without mutate).
var spoolAllowed = map[string]map[string]bool{
	SpoolPending: {
		SpoolInFlight: true,
	},
	SpoolRetryWait: {
		SpoolInFlight: true,
	},
	SpoolInFlight: {
		SpoolAccepted:    true,
		SpoolRejected:    true,
		SpoolQuarantined: true,
		SpoolAmbiguous:   true,
		SpoolFailed:      true,
		SpoolRetryWait:   true,
		// N-1: restore prior pending after pre-HTTP gate refusal (never after HTTP).
		SpoolPending: true,
	},
}

// SpoolRecord is the durable pre-Backend delivery intent.
// Payload is stored base64-encoded so exact bytes survive JSON indentation.
type SpoolRecord struct {
	ReportID      string          `json:"report_id"`
	PayloadSHA256 string          `json:"payload_sha256"`
	PayloadB64    string          `json:"payload_b64"`
	Payload       []byte          `json:"-"`
	State         string          `json:"state"`
	Attempts      int             `json:"attempts"`
	NextAttemptAt *time.Time      `json:"next_attempt_at,omitempty"`
	LastError     string          `json:"last_error,omitempty"`
	BackendAck    json.RawMessage `json:"backend_ack,omitempty"`
	CreatedAt     time.Time       `json:"created_at"`
	UpdatedAt     time.Time       `json:"updated_at"`
}

// Spool is a filesystem-backed durable queue (0700 dir, 0600 files).
type Spool struct {
	Dir string
	Now func() time.Time
}

func (s *Spool) now() time.Time {
	if s != nil && s.Now != nil {
		return s.Now().UTC()
	}
	return time.Now().UTC()
}

func (s *Spool) Ensure() error {
	if s == nil || strings.TrimSpace(s.Dir) == "" {
		return errors.New("spool dir required")
	}
	return os.MkdirAll(s.Dir, 0o700)
}

func (s *Spool) pathFor(reportID string) string {
	safe := strings.Map(func(r rune) rune {
		switch {
		case r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		default:
			return '_'
		}
	}, reportID)
	return filepath.Join(s.Dir, safe+".json")
}

func (s *Spool) lockPath(reportID string) string {
	return s.pathFor(reportID) + ".lock"
}

// withReportLock flocks one report_id for Stage/Transition load-compare-write.
func (s *Spool) withReportLock(reportID string, fn func() error) error {
	if err := s.Ensure(); err != nil {
		return err
	}
	lp := s.lockPath(reportID)
	f, err := os.OpenFile(lp, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("spool lock: %w", err)
	}
	defer func() { _ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN) }()
	return fn()
}

func (s *Spool) loadUnlocked(reportID string) (*SpoolRecord, error) {
	raw, err := os.ReadFile(s.pathFor(reportID))
	if err != nil {
		return nil, err
	}
	var rec SpoolRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, err
	}
	payload, err := base64.StdEncoding.DecodeString(rec.PayloadB64)
	if err != nil {
		return nil, fmt.Errorf("spool payload decode: %w", err)
	}
	sum := sha256.Sum256(payload)
	if hex.EncodeToString(sum[:]) != rec.PayloadSHA256 {
		return nil, fmt.Errorf("spool payload hash mismatch for %s", reportID)
	}
	rec.Payload = payload
	return &rec, nil
}

// Stage writes exact payload bytes under report_id with atomic rename + fsync.
// Same report_id + same sha is a non-mutating no-op (returns the existing record).
// Different bytes or hash always error. Accepted/terminal records are never reset.
func (s *Spool) Stage(reportID string, payload []byte) (*SpoolRecord, error) {
	var out *SpoolRecord
	err := s.withReportLock(reportID, func() error {
		sum := sha256.Sum256(payload)
		wantSHA := hex.EncodeToString(sum[:])
		existing, err := s.loadUnlocked(reportID)
		if err == nil {
			if existing.PayloadSHA256 != wantSHA || !bytesEqual(existing.Payload, payload) {
				return fmt.Errorf("spool stage refused: report_id=%s existing_sha=%s new_sha=%s state=%s", reportID, existing.PayloadSHA256, wantSHA, existing.State)
			}
			out = existing
			return nil
		}
		if !os.IsNotExist(err) {
			return err
		}
		now := s.now()
		rec := &SpoolRecord{
			ReportID:      reportID,
			PayloadSHA256: wantSHA,
			PayloadB64:    base64.StdEncoding.EncodeToString(payload),
			Payload:       append([]byte(nil), payload...),
			State:         SpoolPending,
			Attempts:      0,
			CreatedAt:     now,
			UpdatedAt:     now,
		}
		if err := s.writeAtomic(rec); err != nil {
			return err
		}
		out = rec
		return nil
	})
	return out, err
}

func bytesEqual(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *Spool) writeAtomic(rec *SpoolRecord) error {
	if len(rec.Payload) > 0 {
		rec.PayloadB64 = base64.StdEncoding.EncodeToString(rec.Payload)
		sum := sha256.Sum256(rec.Payload)
		rec.PayloadSHA256 = hex.EncodeToString(sum[:])
	}
	path := s.pathFor(rec.ReportID)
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

// Load reads a spool record by report_id under the report flock.
func (s *Spool) Load(reportID string) (*SpoolRecord, error) {
	var rec *SpoolRecord
	err := s.withReportLock(reportID, func() error {
		var e error
		rec, e = s.loadUnlocked(reportID)
		return e
	})
	return rec, err
}

// Transition fences state changes; payload bytes never regenerate.
// Terminal states and unknown edges refuse without mutating the record.
func (s *Spool) Transition(reportID, from, to string, mutate func(*SpoolRecord)) error {
	return s.withReportLock(reportID, func() error {
		rec, err := s.loadUnlocked(reportID)
		if err != nil {
			return err
		}
		if spoolTerminal[rec.State] {
			return fmt.Errorf("%w: refuse leave %s", ErrSpoolTerminal, rec.State)
		}
		if rec.State != from {
			return fmt.Errorf("spool state fence: want %s have %s", from, rec.State)
		}
		if from == SpoolInFlight && to == SpoolInFlight {
			return fmt.Errorf("%w: in_flight→in_flight forbidden", ErrSpoolBusy)
		}
		allowed := spoolAllowed[from]
		if allowed == nil || !allowed[to] {
			return fmt.Errorf("spool unknown edge refused: %s→%s", from, to)
		}
		if mutate != nil {
			mutate(rec)
		}
		rec.State = to
		rec.UpdatedAt = s.now()
		return s.writeAtomic(rec)
	})
}

// AcquireInFlight atomically moves pending/retry_wait → in_flight under the report flock.
// Returns kind: proceed | accepted | busy | terminal. Never POSTs.
func (s *Spool) AcquireInFlight(reportID string, attempt int) (kind string, rec *SpoolRecord, err error) {
	err = s.withReportLock(reportID, func() error {
		cur, e := s.loadUnlocked(reportID)
		if e != nil {
			return e
		}
		switch cur.State {
		case SpoolAccepted:
			cp := *cur
			rec = &cp
			kind = "accepted"
			return nil
		case SpoolRejected, SpoolQuarantined, SpoolAmbiguous, SpoolFailed:
			cp := *cur
			rec = &cp
			kind = "terminal"
			return fmt.Errorf("%w: state=%s", ErrSpoolTerminal, cur.State)
		case SpoolInFlight:
			cp := *cur
			rec = &cp
			kind = "busy"
			return ErrSpoolBusy
		case SpoolPending, SpoolRetryWait:
			cur.Attempts = attempt
			cur.State = SpoolInFlight
			cur.UpdatedAt = s.now()
			if e := s.writeAtomic(cur); e != nil {
				return e
			}
			cp := *cur
			rec = &cp
			kind = "proceed"
			return nil
		default:
			return fmt.Errorf("spool unknown state %s", cur.State)
		}
	})
	return kind, rec, err
}

// ListStates returns report IDs for a given state.
func (s *Spool) ListStates(state string) ([]string, error) {
	if err := s.Ensure(); err != nil {
		return nil, err
	}
	entries, err := os.ReadDir(s.Dir)
	if err != nil {
		return nil, err
	}
	var ids []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		rec, err := s.Load(strings.TrimSuffix(e.Name(), ".json"))
		if err != nil {
			continue
		}
		if rec.State == state {
			ids = append(ids, rec.ReportID)
		}
	}
	return ids, nil
}
