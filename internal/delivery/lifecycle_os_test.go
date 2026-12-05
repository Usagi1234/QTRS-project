package delivery

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
)

func syntheticLifecycle(pid int, lstart, boot string, holders []int) *OSLifecycleProbe {
	ps := NormalizePsLine(pid, 1, lstart, "/Applications/OpenBot.app/Contents/MacOS/OpenBot")
	return ParseSyntheticFixture(ps, NormalizeLsofHolders(holders, "OpenBot"), boot)
}

func TestOSLifecycleSyntheticIdentityAndToken(t *testing.T) {
	probe := syntheticLifecycle(4242, "Sat Dec 5 07:00:00 2026", "boot-a", []int{4242})
	id, err := probe.ReadIdentity(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if id.PID != 4242 || id.PPID != 1 || id.BootID != "boot-a" || len(id.DBHolders) != 1 {
		t.Fatalf("identity=%+v", id)
	}
	token, ok, err := EvaluateLifecycle(probe, "")
	if err != nil || !ok || token == "" {
		t.Fatalf("token=%q ok=%v err=%v", token, ok, err)
	}
	if live, ok, err := EvaluateLifecycle(probe, token); err != nil || !ok || live != token {
		t.Fatalf("same identity token=%q ok=%v err=%v", live, ok, err)
	}
}

func TestOSLifecycleRestartPIDReuseAndBootChangeDeny(t *testing.T) {
	base := syntheticLifecycle(4242, "Sat Dec 5 07:00:00 2026", "boot-a", []int{4242})
	stored, ok, err := EvaluateLifecycle(base, "")
	if err != nil || !ok {
		t.Fatal(err)
	}
	cases := []*OSLifecycleProbe{
		syntheticLifecycle(4243, "Sat Dec 5 07:01:00 2026", "boot-a", []int{4243}),
		syntheticLifecycle(4242, "Sat Dec 5 08:00:00 2026", "boot-a", []int{4242}),
		syntheticLifecycle(4242, "Sat Dec 5 07:00:00 2026", "boot-b", []int{4242}),
	}
	for i, probe := range cases {
		if live, ok, err := EvaluateLifecycle(probe, stored); err != nil || ok || live == stored {
			t.Fatalf("case %d live=%q ok=%v err=%v", i, live, ok, err)
		}
	}
}

func TestOSLifecycleHolderAndMalformedFixturesDeny(t *testing.T) {
	cases := []*OSLifecycleProbe{
		{PsOutput: "bad", LsofOutput: "p4242\ncOpenBot\n", BootID: "boot"},
		syntheticLifecycle(4242, "Sat Dec 5 07:00:00 2026", "boot", []int{4242, 4243}),
		{PsOutput: "4242 1 Sat Dec 5", LsofOutput: "p4242\ncOpenBot\n", BootID: "boot"},
		{PsOutput: "valid", LsofOutput: "pnot-a-pid\n", BootID: "boot"},
	}
	for i, probe := range cases {
		if _, _, err := EvaluateLifecycle(probe, "stored"); !errors.Is(err, ErrLifecycleDeny) {
			t.Fatalf("case %d error=%v", i, err)
		}
	}
}

func TestOSLifecycleRequiresOneExactMainAndExclusiveHolder(t *testing.T) {
	main := NormalizePsLine(4242, 1, "Sat Dec 5 07:00:00 2026", OpenBotMainExecutable)
	child := NormalizePsLine(4243, 4242, "Sat Dec 5 07:00:01 2026", OpenBotMainExecutable)
	allowed := &OSLifecycleProbe{
		PsOutput:   main + "\n" + child,
		LsofOutput: NormalizeLsofHolders([]int{4242}, "OpenBot"),
		BootID:     "boot",
	}
	if _, ok, err := EvaluateLifecycle(allowed, ""); err != nil || !ok {
		t.Fatalf("main plus same-exe child must be allowed: ok=%v err=%v", ok, err)
	}

	cases := []*OSLifecycleProbe{
		{
			PsOutput:   main + "\n" + NormalizePsLine(5000, 1, "Sat Dec 5 07:01:00 2026", "/usr/bin/sqlite3"),
			LsofOutput: NormalizeLsofHolders([]int{5000}, "sqlite3"), BootID: "boot",
		},
		{
			PsOutput:   main + "\n" + NormalizePsLine(4243, 1, "Sat Dec 5 07:01:00 2026", OpenBotMainExecutable),
			LsofOutput: NormalizeLsofHolders([]int{4242}, "OpenBot"), BootID: "boot",
		},
		{
			PsOutput:   NormalizePsLine(4242, 99, "Sat Dec 5 07:00:00 2026", OpenBotMainExecutable),
			LsofOutput: NormalizeLsofHolders([]int{4242}, "OpenBot"), BootID: "boot",
		},
		{
			PsOutput:   main + "\n" + NormalizePsLine(4243, 9999, "Sat Dec 5 07:01:00 2026", OpenBotMainExecutable),
			LsofOutput: NormalizeLsofHolders([]int{4242}, "OpenBot"), BootID: "boot",
		},
	}
	for i, probe := range cases {
		if _, _, err := EvaluateLifecycle(probe, ""); !errors.Is(err, ErrLifecycleDeny) {
			t.Fatalf("case %d unexpectedly allowed: %v", i, err)
		}
	}
}

func TestOSLifecycleEmptyBootIDDeny(t *testing.T) {
	probe := syntheticLifecycle(4242, "Sat Dec 5 07:00:00 2026", "", []int{4242})
	if _, _, err := EvaluateLifecycle(probe, ""); !errors.Is(err, ErrLifecycleDeny) {
		t.Fatalf("empty boot ID error=%v", err)
	}
}

func TestDefaultOpenBotDBPathUsesHOME(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	want := filepath.Join(home, "Library/Application Support/OpenBot/openbot.db")
	if got := DefaultOpenBotDBPath(); got != want {
		t.Fatalf("path=%q want=%q", got, want)
	}
	t.Setenv("HOME", "")
	if got := DefaultOpenBotDBPath(); got != FallbackOpenBotDBPath {
		t.Fatalf("fallback=%q", got)
	}
}

type lifecycleErrorProbe struct{ err error }

func (p lifecycleErrorProbe) ReadIdentity(context.Context) (*ProcessIdentity, error) {
	return nil, p.err
}

func TestOSLifecycleExecFailureAndTimeoutDeny(t *testing.T) {
	fail := &OSLifecycleProbe{FailError: errors.New("exec failed")}
	if _, _, err := EvaluateLifecycle(fail, "stored"); !errors.Is(err, ErrLifecycleDeny) {
		t.Fatalf("FailError=%v", err)
	}
	if _, _, err := EvaluateLifecycle(lifecycleErrorProbe{err: context.DeadlineExceeded}, "stored"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("timeout=%v", err)
	}
}

func TestOSLifecycleRealOSSkipped(t *testing.T) {
	t.Skip("real OS lifecycle not in unit suite")
}
