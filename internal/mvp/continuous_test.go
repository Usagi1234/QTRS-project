package mvp

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// continuousHarness is a rule-based runtime in continuous mode, as one process
// sees it. The state file is what a restart reads.
func continuousHarness(t *testing.T, prev *synthHarness, path string, store *PGStore) (*synthHarness, *recordingNotifier) {
	t.Helper()
	h := synthWithSQL(t, ScenarioNominal, prev, store)
	total, since, day := 10.24, h.now().Add(-time.Hour), 24*time.Hour
	r := h.rt.cfg.Risk
	r.Continuous, r.MaxTotalLossQuote, r.TotalLossSinceUTC, r.MaxSessionDuration = true, &total, &since, &day
	ruleConfig(t, h.rt.cfg)
	h.rt.run.proposer = &signalAdapter{in: Brief{LastClose: 3600, SMAFast: 3600, SMASlow: 3600, ATR: 10, RSI: 50}}
	rn := &recordingNotifier{}
	h.rt.notify = rn
	raw, _ := os.ReadFile(path)
	h.rt.bindContinuous(path, strings.TrimSpace(string(raw)) == RunStateRun)
	return h, rn
}

func runState(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(b))
}

func TestContinuousResumesAfterARestartUntilStop(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "state")
	h, _ := continuousHarness(t, nil, path, nil)
	h.step()
	if h.rt.keepRunning(ctx); h.status().ControlState != ControlStopped {
		t.Fatal("it traded before the first /start")
	}
	h.command("/start")
	if runState(t, path) != RunStateRun {
		t.Fatal("/start was not remembered")
	}
	h2, rn := continuousHarness(t, h, path, nil)
	h2.step()
	h2.rt.keepRunning(ctx)
	if h2.status().ControlState != ControlStarted || rn.count() != 1 {
		t.Fatalf("a restart did not resume: %v", rn.kinds)
	}
	h2.command("/stop")
	h3, _ := continuousHarness(t, h2, path, nil)
	h3.step()
	h3.rt.keepRunning(ctx)
	if runState(t, path) != RunStateIdle || h3.status().ControlState != ControlStopped {
		t.Fatal("it resumed after /stop")
	}
}

func TestContinuousResumesByItselfAfterATransientStop(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "state")
	h, _ := continuousHarness(t, nil, path, nil)
	h.command("/start")
	h.rt.eng.Stop() // what a failed exchange read does
	h.step()
	h.rt.keepRunning(ctx)
	if h.status().ControlState != ControlStarted {
		t.Fatal("one failed read ended trading for good")
	}
}

func TestContinuousSessionEndsWithTheUTCDayButNotWithAPosition(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	h, _ := continuousHarness(t, nil, path, nil)
	h.rt.run.proposer = &signalAdapter{in: Brief{LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}}
	h.command("/start")
	h.stepUntil(5, "rule entry", filledAndProtected)
	h.rt.eng.accounting.SessionStartUTC = h.now().Add(-23 * time.Hour) // yesterday, under 24h
	if h.rt.ctl.ExpireSessionIfDue() {
		t.Fatal("the day change would close an open position")
	}
	h.closeAtVenue("")
	for i := 0; i < 3 && !h.rt.eng.sessionFinalized; i++ {
		h.step()
	}
	if !h.rt.eng.sessionFinalized || !h.rt.eng.health.SessionExpired || h.svc.Venue.Position() != 0 {
		t.Fatal("yesterday's session did not end once flat")
	}
	if runState(t, path) != RunStateRun {
		t.Fatal("the next day would wait for /start")
	}
}

func TestContinuousRestartsForARecordingGapOnlyWhenFlat(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "state")
	h, _ := continuousHarness(t, nil, path, nil)
	h.rt.run.proposer = &signalAdapter{in: Brief{LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}}
	h.command("/start")
	h.stepUntil(5, "rule entry", filledAndProtected)
	h.rt.eng.auditFailure("fills")
	if why := h.rt.keepRunning(ctx); why != "" {
		t.Fatal("restarted with a position open:", why)
	}
	h.closeAtVenue("")
	for i := 0; i < 3 && h.rt.eng.exposure.State != SlotFree; i++ {
		h.step()
	}
	if h.rt.keepRunning(ctx) == "" {
		t.Fatal("a recording gap was not repaired")
	}
}

func TestTheLossLimitsPauseTheDayAndStopTheTotal(t *testing.T) {
	ctx, path := context.Background(), filepath.Join(t.TempDir(), "state")
	h, rn := continuousHarness(t, nil, path, nil)
	h.command("/start")
	h.step()
	e := h.rt.eng
	e.accounting.DayRealizedQuote = -*h.rt.cfg.Risk.MaxDailyLossQuote
	h.rt.keepRunning(ctx)
	h.rt.keepRunning(ctx)
	if runState(t, path) != RunStateRun || rn.count() != 1 || rn.kinds[0] != "พักเทรดวันนี้" || e.CurrentGate().NewEntryAllowed {
		t.Fatalf("daily limit: %v", rn.kinds)
	}
	e.totalNet, e.totalKnown = -10.24, true
	h.rt.keepRunning(ctx)
	if runState(t, path) != RunStateIdle || h.status().ControlState != ControlStopped || rn.kinds[rn.count()-1] != "หยุดเทรด" {
		t.Fatalf("total limit: %v", rn.kinds)
	}
	if r := h.r5Command(ctx, "/start"); r.Accepted || !strings.Contains(r.Refusal, "total loss") {
		t.Fatalf("/start ignored the total limit: %+v", r)
	}
	e.totalKnown = false
	if why := e.totalLossBlocker(); why == "" {
		t.Fatal("an unreadable total must block entries")
	}
}

func TestAnEmergencyHaltIsNotResumedAutomatically(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state")
	h, _ := continuousHarness(t, nil, path, nil)
	h.command("/start")
	h.step()
	h.rt.eng.haltReason = "test"
	h.rt.keepRunning(context.Background())
	if runState(t, path) != RunStateIdle || h.status().ControlState != ControlStopped {
		t.Fatal("an emergency halt must wait for the Owner")
	}
}

func TestTheShippedRulesConfigIsContinuousWithTheOwnerLimits(t *testing.T) {
	c, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	r := c.Risk
	if !r.Continuous || *r.MaxDailyLossQuote != 5 || *r.MaxSessionLossQuote != 5 || *r.MaxTotalLossQuote != 10 {
		t.Fatalf("%+v", r)
	}
	r.MaxTotalLossQuote = nil
	if err := c.Validate(); !errors.Is(err, ErrConfigInvalid) && err == nil {
		t.Fatal("continuous mode without a total loss limit was accepted")
	}
}

// EXIT is also written when Windows shuts down, so it must not hide whether the
// bot was trading.
func TestExitKeepsTheLastIntent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "run_state")
	intent := filepath.Join(filepath.Dir(path), RunIntentFile)
	h, _ := continuousHarness(t, nil, path, nil)
	p := &DemoProcess{Runtime: h.rt}
	for _, c := range []struct{ command, want string }{{"/start", RunStateRun}, {"/stop", RunStateIdle}} {
		h.command(c.command)
		if err := p.MarkExit(); err != nil {
			t.Fatal(err)
		}
		if runState(t, path) != RunStateExit || runState(t, intent) != c.want {
			t.Fatalf("%s: state %s, intent %s", c.command, runState(t, path), runState(t, intent))
		}
	}
}
