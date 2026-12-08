package schedule

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// ErrSingletonHeld reports that another scheduler process holds the lock.
var ErrSingletonHeld = errors.New("scheduler_already_running")

// Singleton is a kernel advisory lock that admits exactly one scheduler process per
// session directory.
//
// Reviewer C-4 / G-9: acquisition is decided by the lock result ALONE
// (syscall.Flock with LOCK_EX|LOCK_NB, the same primitive the ledger, session, permit
// and spool stores already use). A kernel lock is released by the OS when the holder
// dies, so stale file *content* is never grounds for takeover. The lock file is never
// truncated, recreated or unlinked, and its contents are never written: diagnostics go
// to a separate sidecar file so the lock inode is only ever opened and flocked.
//
// Platform: syscall.Flock is a Unix facility and is unavailable on Windows. This is
// consistent with the local, foreground, non-autostart design, and is stated plainly
// rather than discovered later.
type Singleton struct {
	file     *os.File
	path     string
	diagPath string
}

// SingletonDiagnostics is advisory holder identity. It is informational only and must
// never be used to decide whether the lock may be taken.
type SingletonDiagnostics struct {
	PID         int       `json:"pid"`
	BootID      string    `json:"boot_id,omitempty"`
	StartedAt   time.Time `json:"started_at"`
	SessionDir  string    `json:"session_dir,omitempty"`
	SchedulerID string    `json:"scheduler_id,omitempty"`
}

// SingletonLockName is the lock file inside the session directory.
const SingletonLockName = "scheduler.lock"

// SingletonDiagName holds advisory holder identity next to the lock.
const SingletonDiagName = "scheduler.lock.diag.json"

// AcquireSingleton takes the exclusive non-blocking lock in dir. On conflict it returns
// ErrSingletonHeld wrapped with any advisory diagnostics of the current holder; the
// caller must exit non-zero without claiming, sending or waiting.
func AcquireSingleton(dir string, diag SingletonDiagnostics) (*Singleton, error) {
	if dir == "" {
		return nil, errors.New("session dir required for scheduler lock")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lockPath := filepath.Join(dir, SingletonLockName)
	// O_CREATE only: an existing lock file is reused as-is. No O_TRUNC, no removal.
	f, err := os.OpenFile(lockPath, os.O_CREATE|os.O_RDONLY, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		holder := readSingletonDiagnostics(filepath.Join(dir, SingletonDiagName))
		_ = f.Close()
		return nil, fmt.Errorf("%w: lock=%s holder=%s: %v", ErrSingletonHeld, lockPath, holder, err)
	}
	s := &Singleton{file: f, path: lockPath, diagPath: filepath.Join(dir, SingletonDiagName)}
	if diag.PID == 0 {
		diag.PID = os.Getpid()
	}
	if diag.StartedAt.IsZero() {
		diag.StartedAt = time.Now().UTC()
	}
	diag.SessionDir = dir
	s.writeDiagnostics(diag)
	return s, nil
}

// writeDiagnostics records advisory holder identity in the sidecar file. Failures are
// ignored on purpose: diagnostics must never affect mutual exclusion.
func (s *Singleton) writeDiagnostics(diag SingletonDiagnostics) {
	raw, err := json.Marshal(diag)
	if err != nil {
		return
	}
	tmp := s.diagPath + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.diagPath)
}

func readSingletonDiagnostics(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "unknown"
	}
	var diag SingletonDiagnostics
	if json.Unmarshal(raw, &diag) != nil {
		return "unreadable"
	}
	return fmt.Sprintf("pid=%d started_at=%s", diag.PID, diag.StartedAt.UTC().Format(time.RFC3339))
}

// Path is the lock file path (diagnostics and tests).
func (s *Singleton) Path() string { return s.path }

// Release unlocks and closes the descriptor. The lock file itself is left in place:
// unlinking or recreating it would replace the inode and silently destroy mutual
// exclusion for any process that already opened it.
func (s *Singleton) Release() error {
	if s == nil || s.file == nil {
		return nil
	}
	err := syscall.Flock(int(s.file.Fd()), syscall.LOCK_UN)
	if cerr := s.file.Close(); err == nil {
		err = cerr
	}
	s.file = nil
	return err
}
