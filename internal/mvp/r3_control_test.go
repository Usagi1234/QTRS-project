package mvp

// r3 developer tests for R2-E: a signed command is answered within its own
// deadline even while a runtime cycle holds the serial lock.

import (
	"context"
	"testing"
	"time"
)

func TestR3StopDuringACycleIsAnsweredPromptlyAndAppliedAfter(t *testing.T) {
	h := newHarness(t)
	h.ctl.serial.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	start := time.Now()
	res := h.ctl.Handle(ctx, h.owner("/stop"))
	cancel()
	if d := time.Since(start); d > 500*time.Millisecond {
		t.Fatalf("/stop took %v while the cycle held the lock", d)
	}
	if !res.Accepted {
		t.Fatalf("/stop mid-cycle was not accepted: %+v", res)
	}
	if err := h.eng.OpenEntry(context.Background(), h.plan, h.gate, h.intent("after-stop")); err == nil {
		t.Fatal("an entry was admitted after /stop was accepted mid-cycle")
	}
	h.ctl.serial.Unlock()
	deadline := time.Now().Add(2 * time.Second)
	// The engine state is read under the serial lock, as the runtime does.
	state := func() string {
		h.ctl.serial.Lock()
		defer h.ctl.serial.Unlock()
		return h.eng.health.ControlState
	}
	for st := state(); st != ControlStopped; st = state() {
		if time.Now().After(deadline) {
			t.Fatalf("STOPPED was not applied after the cycle released the lock (state %s)", st)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestR3NonStopCommandMidCycleChangesNothing(t *testing.T) {
	h := newHarness(t)
	before := h.eng.health.ControlState
	h.ctl.serial.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	res := h.ctl.Handle(ctx, h.owner("/start"))
	cancel()
	h.ctl.serial.Unlock()
	if res.Accepted || res.Refusal == "" {
		t.Fatalf("a mid-cycle /start was not refused: %+v", res)
	}
	if h.eng.health.ControlState != before {
		t.Fatal("a refused mid-cycle command changed the control state")
	}
}

func TestR3WaitingCommandQueueIsBounded(t *testing.T) {
	h := newHarness(t)
	h.ctl.serial.Lock()
	bg, cancel := context.WithCancel(context.Background())
	done := make(chan struct{}, maxWaitingCommands)
	// Commands are built before the goroutines start: the harness command
	// builder is not concurrency-safe (it numbers interactions).
	for i := 0; i < maxWaitingCommands; i++ {
		cmd := h.owner("/status")
		go func() { h.ctl.Handle(bg, cmd); done <- struct{}{} }()
	}
	extra := h.owner("/status")
	deadline := time.Now().Add(2 * time.Second)
	for h.ctl.waiting.Load() < maxWaitingCommands {
		if time.Now().After(deadline) {
			t.Fatal("the waiters never queued")
		}
		time.Sleep(time.Millisecond)
	}
	start := time.Now()
	res := h.ctl.Handle(context.Background(), extra)
	if time.Since(start) > 200*time.Millisecond {
		t.Fatal("a command beyond the queue bound waited for the lock")
	}
	if !res.Accepted {
		t.Fatalf("/status beyond the queue bound was not answered from the snapshot: %+v", res)
	}
	cancel()
	h.ctl.serial.Unlock()
	for i := 0; i < maxWaitingCommands; i++ {
		<-done
	}
}
