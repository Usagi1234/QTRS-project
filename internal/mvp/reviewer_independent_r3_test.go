// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r3 → r4.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r3-review/independent_r3_test.go
//   SHA-256 b65add9f67c22e9079c6ea2661b41cfe07e9cc835a6de7692d956dedd6871bd7
// described in DEMO_MVP_001_R3_INDEPENDENT_REVIEW.md
//   SHA-256 421bf923b2c6cc8eaa396cf0b622aca67bc9f4a22dc8c8ee64effe716796f1a0
// The properties in this file that FAILED against frozen r3 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment; only gofmt was applied. Do not weaken them.

package mvp

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"qtrs/internal/demo"
	"strings"
	"testing"
	"time"
)

// A successful fill followed by cancellation of the process context models
// SIGTERM arriving while the entry acknowledgement is in flight.
type r3ShutdownVenue struct {
	*SimVenue
	entered chan struct{}
}

func (v *r3ShutdownVenue) SubmitEntry(ctx context.Context, in Intent) (OrderAck, error) {
	ack, err := v.SimVenue.SubmitEntry(ctx, in)
	close(v.entered)
	<-ctx.Done()
	return ack, err
}
func (v *r3ShutdownVenue) SubmitProtection(ctx context.Context, in Intent, q float64) (OrderAck, error) {
	if err := ctx.Err(); err != nil {
		return OrderAck{}, err
	}
	return v.SimVenue.SubmitProtection(ctx, in, q)
}
func (v *r3ShutdownVenue) ClosePosition(ctx context.Context, s Side, q float64) (OrderAck, error) {
	if err := ctx.Err(); err != nil {
		return OrderAck{}, err
	}
	return v.SimVenue.ClosePosition(ctx, s, q)
}
func TestIndependentR3ShutdownMustNotClaimCleanWithUncoveredFill(t *testing.T) {
	l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Prepare(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	v := &r3ShutdownVenue{SimVenue: l.Venue, entered: make(chan struct{})}
	l.Runtime.eng.venue = v
	l.Runtime.sleep = sleepCtx
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: http.NotFoundHandler(), ShutdownGrace: time.Second,
			Loop: func(c context.Context) error { return l.Runtime.Run(c, nil, time.Second) }})
	}()
	select {
	case <-v.entered:
	case <-time.After(2 * time.Second):
		t.Fatal("entry not reached")
	}
	cancel()
	var result error
	select {
	case result = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("service did not stop")
	}
	pos, _ := v.Position(context.Background())
	exp := l.Runtime.eng.Exposure()
	t.Logf("serviceResult=%v actualQty=%v covered=%v calls=%v", result, pos.BaseQty, exp.Protection.CoveredBaseQty, v.MutatingCalls())
	if pos.BaseQty > 0 && !exp.Protection.Covers(pos.BaseQty) {
		t.Fatal("shutdown cancelled the entry cycle and returned with uncovered exposure; no protection or flatten completed")
	}
}

type r3CancelRejectVenue struct {
	*SimVenue
	cancels int
}

func (v *r3CancelRejectVenue) CancelOrder(context.Context, string) error {
	v.cancels++
	return &VenueRejection{Code: -2010, Terminal: true, Message: "permanent cancel refusal"}
}
func TestIndependentR3TerminalCancelMustLatchAcrossCycles(t *testing.T) {
	l, err := NewLoopback(loopbackConfig(t), ScenarioRestartWithExposure, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	l.Venue.SeedOrder(VenueOrder{ClientOrderID: "orphan-entry", OrderID: 9, Side: SideLong, Type: "LIMIT", Status: "NEW", OrigBaseQty: .002})
	v := &r3CancelRejectVenue{SimVenue: l.Venue}
	l.Runtime.eng.venue = v
	if err = l.Prepare(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		rep, err := l.Runtime.Step(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("cycle=%d action=%s emergency=%v", i, rep.Action, rep.Status.EmergencyExitRequired)
	}
	t.Logf("permanent cancels=%d remainingCalls=%v", v.cancels, v.MutatingCalls())
	if v.cancels != 1 {
		t.Fatal("unchanged terminal cancellation was resent on every runtime cycle")
	}
}

func TestIndependentR3KnownAbsentRecoveredExitMustReleaseVenueGuard(t *testing.T) {
	h := newHarness(t)
	reader := &fakeDemoReader{positions: []demo.Position{{Symbol: "BTCUSDT", PositionAmt: "0.002", EntryPrice: "100000", UnrealizedProfit: "0"}}}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) { return demo.OrderReport{}, false, nil }}
	v := demoVenue(t, reader, orderer)
	v.pendingExit = "qtrs-exit-proven-absent"
	h.eng.venue = v
	h.eng.SetRecoveredOperations([]UnresolvedIntent{{Operation: OpExit, ClientOrderID: v.pendingExit}})
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	t.Logf("after complete reconciliation unresolved=%v venuePending=%q", h.eng.RecoveredOperations(), v.pendingExit)
	for i := 0; i < 3; i++ {
		_, _ = v.ClosePosition(context.Background(), SideLong, .002)
	}
	if len(h.eng.RecoveredOperations()) == 0 && len(orderer.Placed) == 0 {
		t.Fatal("engine resolved proven absence but venue guard permanently blocks every subsequent emergency close")
	}
}

func TestIndependentR3ProtectionGrowthUsesUniqueSequencedIDs(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	in := h.intent("growth")
	if err := h.eng.OpenEntry(ctx, h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.EnsureProtection(ctx, in); err != nil {
		t.Fatal(err)
	}
	old := h.eng.Exposure()
	h.venue.SeedPosition(SideLong, 2*old.FilledBaseQty, old.EntryPrice)
	if _, err := h.eng.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.EnsureProtection(ctx, in); err != nil {
		t.Fatal(err)
	}
	exp := h.eng.Exposure()
	t.Logf("newQty=%v covered=%v ids=%v", exp.FilledBaseQty, exp.Protection.CoveredBaseQty, exp.Protection.StopOrderIDs)
	if !exp.Protection.Covers(exp.FilledBaseQty) || len(exp.Protection.StopOrderIDs) < 2 {
		t.Fatal("growth not topped up")
	}
}

// A full order lookup must be evidence about the exact requested identity.
func TestIndependentR3WrongIdentityLookupCannotResolveRecoveredExit(t *testing.T) {
	h := newHarness(t)
	reader := &fakeDemoReader{}
	orderer := &fakeDemoOrderer{lookup: func(string) (demo.OrderReport, bool, error) {
		return demo.OrderReport{ClientOrderID: "unrelated", Symbol: "OTHER", Status: "FILLED"}, true, nil
	}}
	h.eng.venue = demoVenue(t, reader, orderer)
	h.eng.SetRecoveredOperations([]UnresolvedIntent{{Operation: OpExit, ClientOrderID: "actual-unknown"}})
	if _, err := h.eng.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(h.eng.RecoveredOperations()) == 0 {
		t.Fatal("unrelated lookup response resolved the unknown exit")
	}
}

func TestIndependentR3IncompleteReadRetainsCapacityAndNoBlindProtection(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	in := h.intent("readfail")
	if err := h.eng.OpenEntry(ctx, h.plan, h.gate, in); err != nil {
		t.Fatal(err)
	}
	if err := h.eng.EnsureProtection(ctx, in); err != nil {
		t.Fatal(err)
	}
	before := len(h.venue.MutatingCalls())
	h.venue.ReadFailures = []error{errors.New("position down"), errors.New("position down")}
	_, _ = h.eng.Reconcile(ctx)
	_ = h.eng.EnsureProtection(ctx, in)
	if !h.eng.Exposure().State.HoldsCapacity() || h.eng.Exposure().Protection.StopConfirmed || len(h.venue.MutatingCalls()) != before {
		t.Fatal("incomplete reads freed capacity, confirmed coverage or blindly placed another stop")
	}
}

func TestIndependentR3SignedListenerBoundsBusyStatusAndStop(t *testing.T) {
	h := newDiscordHarness(t)
	timeout := 15 * time.Millisecond
	h.cfg.Discord.CommandTimeout = &timeout
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: h.recv, ShutdownGrace: time.Second, Loop: func(c context.Context) error { <-c.Done(); return c.Err() }})
	}()
	h.recv.ctl.serial.Lock()
	for _, name := range []string{"status", "stop"} {
		body := h.ownerBody("r3-wire-"+name, name)
		ts := fmt.Sprintf("%d", h.clock.Unix())
		sig := ed25519.Sign(h.priv, append([]byte(ts), body...))
		req, _ := http.NewRequest(http.MethodPost, "http://"+ln.Addr().String()+"/interactions", strings.NewReader(body))
		req.Header.Set("X-Signature-Ed25519", hex.EncodeToString(sig))
		req.Header.Set("X-Signature-Timestamp", ts)
		client := &http.Client{Timeout: time.Second}
		start := time.Now()
		res, err := client.Do(req)
		if err != nil {
			h.recv.ctl.serial.Unlock()
			t.Fatal(err)
		}
		data, _ := io.ReadAll(res.Body)
		res.Body.Close()
		elapsed := time.Since(start)
		t.Logf("signed /%s elapsed=%s status=%d response=%s", name, elapsed, res.StatusCode, string(data))
		if res.StatusCode != 200 || elapsed > 500*time.Millisecond {
			h.recv.ctl.serial.Unlock()
			t.Fatal("listener deadline failed")
		}
	}
	if !h.recv.ctl.stopPending.Load() {
		h.recv.ctl.serial.Unlock()
		t.Fatal("stop admission not immediate")
	}
	h.recv.ctl.serial.Unlock()
	deadline := time.Now().Add(time.Second)
	for h.recv.ctl.stopQueued.Load() {
		if time.Now().After(deadline) {
			t.Fatal("stop not applied")
		}
		time.Sleep(time.Millisecond)
	}
	h.recv.ctl.serial.Lock()
	state := h.engine.health.ControlState
	h.recv.ctl.serial.Unlock()
	if state != ControlStopped {
		t.Fatal("queued stop not applied")
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
