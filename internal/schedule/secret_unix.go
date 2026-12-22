//go:build !windows

package schedule

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"syscall"
)

// LoadSecret reads the scheduler-only signing secret, fail-closed on every doubt.
//
// Hardening (QTRS-P3-SCHEDULER-HARDEN-001 item 1). The validation is performed on the
// OPEN DESCRIPTOR, not on the path, so there is no Lstat+ReadFile TOCTOU window: the
// bytes returned always come from the very inode that passed every check.
//
//  1. opened with O_NOFOLLOW|O_CLOEXEC, so a symlink at the final component is refused
//     by the kernel instead of being followed;
//  2. Fstat on that descriptor must report a REGULAR file;
//  3. the permission bits must be EXACTLY 0600 - not merely "no group/other bits",
//     so 0700, 0400 and friends are refused;
//  4. the file owner must equal the current EFFECTIVE uid;
//  5. the link count must be 1, so a hardlink alias to another file is refused;
//  6. the descriptor's device+inode must differ from every excluded path (the producer
//     CLI env file and any other caller-supplied alias), which catches hardlinks,
//     symlinked directories and ".." paths that resolve to the same inode. A declared
//     exclusion whose metadata cannot be read is itself a refusal (HARDEN-M2): the
//     distinctness claim is only ever made when the comparison actually took place.
//     What this does NOT establish: that the declared path is the installation's real
//     producer env file. The declaration is operator-asserted;
//  7. the read is bounded by SecretMaxBytes.
//
// The file is NEVER created by the scheduler, never logged, never placed in argv and
// never written into any artifact. Excluded paths are compared by metadata only - their
// contents are never read.
func LoadSecret(path string, excludedPaths ...string) ([]byte, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("scheduler secret file path required (fail closed)")
	}
	// O_NOFOLLOW makes the kernel refuse a symlinked final component; opening first and
	// validating the descriptor removes the path-revalidation race entirely.
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("scheduler secret unavailable (fail closed; symlinks refused): %w", err)
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, fmt.Errorf("scheduler secret unstattable (fail closed): %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("scheduler secret must be a regular file, found mode %s (fail closed)", info.Mode())
	}
	if perm := info.Mode().Perm(); perm != 0o600 {
		return nil, fmt.Errorf("scheduler secret file must be exactly 0600, found %#o (fail closed)", perm)
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return nil, errors.New("scheduler secret ownership unverifiable on this platform (fail closed)")
	}
	if int(st.Uid) != os.Geteuid() {
		return nil, fmt.Errorf("scheduler secret must be owned by the running user (uid mismatch; fail closed)")
	}
	if st.Nlink != 1 {
		return nil, fmt.Errorf("scheduler secret has %d links; hardlink aliases are refused (fail closed)", st.Nlink)
	}
	for _, excluded := range excludedPaths {
		if strings.TrimSpace(excluded) == "" {
			continue
		}
		// Metadata only: the excluded file is never opened or read.
		//
		// HARDEN-M2: a declared exclusion that cannot be stat'ed FAILS CLOSED. Previously
		// this branch did `continue`, so a mistyped, deleted or permission-invisible
		// producer path satisfied the required-flag check yet silently produced no
		// exclusion at all - the guarantee did not match the wording. Refusing here makes
		// the enforced statement true: the comparison either happened, or nothing is sent.
		einfo, serr := os.Stat(excluded)
		if serr != nil {
			return nil, fmt.Errorf("declared producer/excluded path cannot be inspected, so the scheduler secret cannot be proven distinct from it (fail closed): %w", serr)
		}
		est, ok := einfo.Sys().(*syscall.Stat_t)
		if !ok {
			return nil, errors.New("declared producer/excluded path yields no device+inode metadata on this platform, so distinctness is unprovable (fail closed)")
		}
		if est.Dev == st.Dev && est.Ino == st.Ino {
			return nil, errors.New("scheduler secret resolves to an excluded file (producer env or alias); a separate scheduler-only secret is required (fail closed)")
		}
	}

	raw, err := io.ReadAll(io.LimitReader(f, SecretMaxBytes+1))
	if err != nil {
		return nil, fmt.Errorf("scheduler secret unreadable (fail closed): %w", err)
	}
	if len(raw) > SecretMaxBytes {
		return nil, fmt.Errorf("scheduler secret larger than %d bytes (fail closed)", SecretMaxBytes)
	}
	secret := []byte(strings.TrimSpace(string(raw)))
	if len(secret) < SecretMinLen {
		return nil, fmt.Errorf("scheduler secret shorter than %d bytes (fail closed)", SecretMinLen)
	}
	return secret, nil
}
