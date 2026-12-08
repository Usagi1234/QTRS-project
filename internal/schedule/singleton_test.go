package schedule

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

// Test 12 + 20 — acquisition is decided by the kernel lock alone, the lock file is never
// truncated, recreated or unlinked, and stale content is never grounds for takeover.
func TestSingletonAdmitsOneHolderAndNeverReplacesTheLockFile(t *testing.T) {
	dir := t.TempDir()
	lockPath := filepath.Join(dir, SingletonLockName)

	// Pre-existing, stale-looking lock file content must not be destroyed or trusted.
	if err := os.WriteFile(lockPath, []byte("stale content from a dead process\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	before, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	beforeIno := before.Sys().(*syscall.Stat_t).Ino

	first, err := AcquireSingleton(dir, SingletonDiagnostics{SchedulerID: "sched-a"})
	if err != nil {
		t.Fatalf("first acquire=%v", err)
	}

	if _, err := AcquireSingleton(dir, SingletonDiagnostics{SchedulerID: "sched-b"}); !errors.Is(err, ErrSingletonHeld) {
		t.Fatalf("second acquire=%v want ErrSingletonHeld", err)
	}

	after, err := os.Stat(lockPath)
	if err != nil {
		t.Fatal(err)
	}
	if after.Sys().(*syscall.Stat_t).Ino != beforeIno {
		t.Fatalf("lock inode was replaced: mutual exclusion would be destroyed")
	}
	if after.Size() != before.Size() {
		t.Fatalf("lock file content was modified: size %d -> %d", before.Size(), after.Size())
	}

	// Diagnostics live in a separate sidecar and are advisory only.
	diag, err := os.ReadFile(filepath.Join(dir, SingletonDiagName))
	if err != nil {
		t.Fatalf("diagnostics sidecar missing: %v", err)
	}
	if len(diag) == 0 {
		t.Fatalf("diagnostics sidecar empty")
	}

	if err := first.Release(); err != nil {
		t.Fatalf("release=%v", err)
	}
	second, err := AcquireSingleton(dir, SingletonDiagnostics{SchedulerID: "sched-b"})
	if err != nil {
		t.Fatalf("acquire after release=%v", err)
	}
	if err := second.Release(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("the lock file must survive release: %v", err)
	}
}

// An empty directory argument is refused rather than silently defaulting.
func TestSingletonRequiresDir(t *testing.T) {
	if _, err := AcquireSingleton("", SingletonDiagnostics{}); err == nil {
		t.Fatalf("empty dir must be refused")
	}
}
