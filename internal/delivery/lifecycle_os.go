package delivery

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	OpenBotMainExecutable = "/Applications/OpenBot.app/Contents/MacOS/OpenBot"
	FallbackOpenBotDBPath = "/Users/usagi/Library/Application Support/OpenBot/openbot.db"
	LifecycleExecTimeout  = 5 * time.Second
	PsPath                = "/bin/ps"
	LsofPath              = "/usr/sbin/lsof"
)

var ErrLifecycleDeny = errors.New("lifecycle_deny")

// ProcessIdentity is the public-OS main identity (no argv/env).
type ProcessIdentity struct {
	PID       int
	PPID      int
	LStartUTC string
	Exe       string
	BootID    string
	DBHolders []int
}

// LifecycleProbe abstracts OS exec for FakeClock/synthetic tests.
type LifecycleProbe interface {
	ReadIdentity(ctx context.Context) (*ProcessIdentity, error)
}

// OSLifecycleProbe uses absolute /bin/ps and /usr/sbin/lsof (C-6).
type OSLifecycleProbe struct {
	// Optional injectors for tests (when set, Skip real exec).
	PsOutput   string
	LsofOutput string
	BootID     string
	FailError  error
}

// DefaultOpenBotDBPath derives the reviewed database location from HOME.
// The constant fallback exists only for HOME-empty test environments.
func DefaultOpenBotDBPath() string {
	if home := os.Getenv("HOME"); home != "" {
		return filepath.Join(home, "Library/Application Support/OpenBot/openbot.db")
	}
	return FallbackOpenBotDBPath
}

func (p *OSLifecycleProbe) ReadIdentity(ctx context.Context) (*ProcessIdentity, error) {
	if p != nil && p.FailError != nil {
		return nil, fmt.Errorf("%w: %v", ErrLifecycleDeny, p.FailError)
	}
	ctx, cancel := context.WithTimeout(ctx, LifecycleExecTimeout)
	defer cancel()

	var psOut, lsofOut string
	var boot string
	if p != nil && (p.PsOutput != "" || p.LsofOutput != "") {
		psOut = p.PsOutput
		lsofOut = p.LsofOutput
		boot = p.BootID
	} else {
		psCmd := exec.CommandContext(ctx, PsPath, "-axo", "pid=,ppid=,lstart=,comm=")
		psCmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
		out, err := psCmd.Output()
		if err != nil {
			return nil, fmt.Errorf("%w: ps: %v", ErrLifecycleDeny, err)
		}
		psOut = string(out)
		lsofCmd := exec.CommandContext(ctx, LsofPath, "-Fpc", DefaultOpenBotDBPath())
		lsofCmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
		out, err = lsofCmd.Output()
		if err != nil {
			return nil, fmt.Errorf("%w: lsof: %v", ErrLifecycleDeny, err)
		}
		lsofOut = string(out)
		bootCmd := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "kern.bootsessionuuid")
		bootCmd.Env = []string{"LC_ALL=C", "TZ=UTC"}
		bout, err := bootCmd.Output()
		if err != nil {
			return nil, fmt.Errorf("%w: bootsessionuuid: %v", ErrLifecycleDeny, err)
		}
		boot = strings.TrimSpace(string(bout))
	}
	if strings.TrimSpace(boot) == "" {
		return nil, fmt.Errorf("%w: empty bootsessionuuid", ErrLifecycleDeny)
	}
	if strings.TrimSpace(psOut) == "" || strings.TrimSpace(lsofOut) == "" {
		return nil, fmt.Errorf("%w: empty process listing", ErrLifecycleDeny)
	}
	holders, err := parseLsofHolders(lsofOut)
	if err != nil {
		return nil, err
	}
	if len(holders) != 1 {
		return nil, fmt.Errorf("%w: openbot.db holders=%v want exactly 1", ErrLifecycleDeny, holders)
	}
	ident, err := parsePsMain(psOut)
	if err != nil {
		return nil, err
	}
	if holders[0] != ident.PID {
		return nil, fmt.Errorf("%w: openbot.db holders=%v main=%d", ErrLifecycleDeny, holders, ident.PID)
	}
	ident.DBHolders = holders
	ident.BootID = boot
	return ident, nil
}

func parseLsofHolders(out string) ([]int, error) {
	seen := map[int]struct{}{}
	var order []int
	var cur int
	for _, line := range strings.Split(out, "\n") {
		if line == "" {
			continue
		}
		switch line[0] {
		case 'p':
			pid, err := strconv.Atoi(line[1:])
			if err != nil {
				return nil, fmt.Errorf("%w: lsof pid parse", ErrLifecycleDeny)
			}
			cur = pid
			if _, ok := seen[pid]; !ok {
				seen[pid] = struct{}{}
				order = append(order, pid)
			}
		case 'c':
			_ = cur
		}
	}
	if len(order) == 0 {
		return nil, fmt.Errorf("%w: no lsof holders", ErrLifecycleDeny)
	}
	return order, nil
}

func parsePsMain(out string) (*ProcessIdentity, error) {
	type row struct {
		pid, ppid int
		lstart    string
		exe       string
	}
	var openbot []row
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		// pid ppid lstart(5 tokens) comm — lstart like: Sat Dec 5 07:00:00 2026
		fields := strings.Fields(line)
		if len(fields) < 8 {
			continue
		}
		pid, err := strconv.Atoi(fields[0])
		if err != nil {
			continue
		}
		ppid, err := strconv.Atoi(fields[1])
		if err != nil {
			return nil, fmt.Errorf("%w: ppid parse", ErrLifecycleDeny)
		}
		lstart := strings.Join(fields[2:7], " ")
		exe := strings.Join(fields[7:], " ")
		if exe != OpenBotMainExecutable {
			continue
		}
		openbot = append(openbot, row{pid: pid, ppid: ppid, lstart: lstart, exe: exe})
	}
	var mains []row
	for _, r := range openbot {
		if r.ppid == 1 {
			mains = append(mains, r)
		}
	}
	if len(mains) != 1 {
		return nil, fmt.Errorf("%w: OpenBot main count=%d want exactly 1", ErrLifecycleDeny, len(mains))
	}
	main := mains[0]
	// N-2: same-exe child with ppid==main is classified child (ignored). Foreign/orphan ppid ⇒ DENY.
	for _, r := range openbot {
		if r.pid == main.pid {
			continue
		}
		if r.ppid == main.pid {
			continue // local-server child
		}
		return nil, fmt.Errorf("%w: OpenBot exe with foreign/orphan ppid=%d pid=%d (main=%d)", ErrLifecycleDeny, r.ppid, r.pid, main.pid)
	}
	return &ProcessIdentity{PID: main.pid, PPID: main.ppid, LStartUTC: main.lstart, Exe: main.exe}, nil
}

// Token hashes pid|lstart|exe|boot (public OS identity).
func (id *ProcessIdentity) Token() string {
	if id == nil {
		return ""
	}
	raw := fmt.Sprintf("%d|%s|%s|%s", id.PID, id.LStartUTC, id.Exe, id.BootID)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

// EvaluateLifecycle compares live identity to stored token; ambiguity/deny as required.
func EvaluateLifecycle(probe LifecycleProbe, storedToken string) (liveToken string, ok bool, err error) {
	if probe == nil {
		return "", false, fmt.Errorf("%w: probe required", ErrLifecycleDeny)
	}
	ctx, cancel := context.WithTimeout(context.Background(), LifecycleExecTimeout)
	defer cancel()
	id, err := probe.ReadIdentity(ctx)
	if err != nil {
		return "", false, err
	}
	if id.PID <= 0 || id.PPID != 1 || id.LStartUTC == "" || id.Exe != OpenBotMainExecutable {
		return "", false, fmt.Errorf("%w: incomplete identity", ErrLifecycleDeny)
	}
	if len(id.DBHolders) != 1 || id.DBHolders[0] != id.PID {
		return "", false, fmt.Errorf("%w: holder!=main", ErrLifecycleDeny)
	}
	tok := id.Token()
	if storedToken != "" && tok != storedToken {
		return tok, false, nil
	}
	return tok, true, nil
}

// ParseSyntheticFixture builds an OSLifecycleProbe from fixture files/strings.
func ParseSyntheticFixture(ps, lsof, boot string) *OSLifecycleProbe {
	return &OSLifecycleProbe{PsOutput: ps, LsofOutput: lsof, BootID: boot}
}

// NormalizePsLine helps tests build LC_ALL=C style lines.
func NormalizePsLine(pid, ppid int, lstart, comm string) string {
	return fmt.Sprintf("%d %d %s %s", pid, ppid, lstart, comm)
}

// NormalizeLsofHolders builds -Fpc style output.
func NormalizeLsofHolders(pids []int, comm string) string {
	var b bytes.Buffer
	for _, p := range pids {
		fmt.Fprintf(&b, "p%d\nc%s\n", p, comm)
	}
	return b.String()
}
