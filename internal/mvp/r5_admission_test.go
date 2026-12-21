package mvp

// QTRS-DEMO-MVP-001 r5: service-level admission and lookup-evidence
// regressions over the PRODUCTION Demo assembly (composeDemo over the stateful
// SyntheticVenue on 127.0.0.1, every request signed and verified), driven
// through the real RunService lifecycle with a real loopback listener.
//
// R4-01: the service shutdown signal must close entry admission at once,
// independent of the listener drain, while the in-flight cycle and the final
// bounded safety pass keep managing the exposure.
// R4-02: a well-formed lookup answer whose quantities describe no real order
// stays UNVERIFIED through the venue adapter, entry resolution and recovery.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"qtrs/internal/demo"
)

var r5Seq atomic.Int64

// r5Command sends one Owner command with a unique delivery identity.
func (h *synthHarness) r5Command(ctx context.Context, name string) CommandResult {
	cfg := h.rt.cfg
	cmd := Command{Name: name, UserID: cfg.Discord.OwnerUserID, ChannelID: cfg.Discord.ChannelID,
		GuildID: cfg.Discord.GuildID, InteractionID: fmt.Sprintf("r5-%s-%d", strings.Trim(name, "/"), r5Seq.Add(1)),
		AtUTC: h.now()}
	return h.rt.ctl.Handle(ctx, cmd)
}

// r5Service runs RunService with a real listener over the harness runtime.
type r5Service struct {
	ln     net.Listener
	cancel context.CancelFunc
	done   chan error
}

func startR5Service(t *testing.T, h *synthHarness, handler http.Handler, interval time.Duration,
	ctx context.Context, cancel context.CancelFunc) *r5Service {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	s := &r5Service{ln: ln, cancel: cancel, done: make(chan error, 1)}
	go func() {
		s.done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: handler, ShutdownGrace: 500 * time.Millisecond,
			SafetyBound: 2 * time.Second, Loop: func(c context.Context) error { return h.rt.Run(c, nil, interval) }})
	}()
	return s
}

func (s *r5Service) wait(t *testing.T) error {
	t.Helper()
	select {
	case err := <-s.done:
		return err
	case <-time.After(6 * time.Second):
		t.Fatal("RunService exceeded its shutdown bound")
		return nil
	}
}

func (s *r5Service) post(t *testing.T) chan struct{} {
	done := make(chan struct{})
	go func() {
		defer close(done)
		c := http.Client{Timeout: 3 * time.Second}
		r, e := c.Post("http://"+s.ln.Addr().String()+"/interactions", "application/json", strings.NewReader("{}"))
		if e == nil {
			_, _ = io.Copy(io.Discard, r.Body)
			_ = r.Body.Close()
		}
	}()
	return done
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not reached: %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func hasBlocker(st *StatusReport, want string) bool {
	if st == nil {
		return false
	}
	for _, b := range st.EntryBlockers {
		if b == want {
			return true
		}
	}
	return false
}

// A /start delivered during the busy ingress drain, AFTER the service shutdown
// signal, is refused and does not reopen admission; the cycles that keep
// running during the drain submit no entry; /status reports the shutdown.
func TestR5ServiceDelayedStartDuringBusyDrainCannotReopenAdmission(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	var startRes, statusRes CommandResult
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		startRes = h.r5Command(r.Context(), "/start")
		statusRes = h.r5Command(r.Context(), "/status")
		w.WriteHeader(200)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := startR5Service(t, h, handler, 10*time.Millisecond, ctx, cancel)
	req := svc.post(t)
	<-entered
	cancel()
	waitFor(t, "the admission barrier closed", h.rt.ctl.shutdownBegun)
	close(release)
	<-req
	err := svc.wait(t)
	if err != nil {
		t.Fatalf("a flat shutdown was not clean: %v", err)
	}
	if startRes.Accepted || !strings.Contains(startRes.Refusal, "shutting down") {
		t.Fatalf("a /start after the shutdown signal was not refused: %+v", startRes)
	}
	if statusRes.Status == nil || statusRes.Status.NewEntryAllowed || !hasBlocker(statusRes.Status, shutdownBlocker) {
		t.Fatalf("/status during shutdown does not report the closed admission: %+v", statusRes.Status)
	}
	if m := h.svc.Venue.Mutations(); countPrefix(m, "SubmitEntry ") != 0 {
		t.Fatalf("an entry was submitted after the shutdown signal: %v", m)
	}
	if h.rt.Cycles == 0 {
		t.Fatal("no cycle ran during the drain, so the barrier was not exercised")
	}
	// The barrier is sticky: nothing after the service returned reopens it.
	if r := h.r5Command(context.Background(), "/start"); r.Accepted {
		t.Fatalf("a /start after shutdown was accepted: %+v", r)
	}
	h.assertSigned()
}

// The busy path: a /status that cannot take the cycle lock in time answers
// from the last locked snapshot, and still reports the shutdown blocker.
func TestR5BusyStatusReportsShutdownBlocker(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	_ = h.status()
	sig := make(chan struct{})
	close(sig)
	h.rt.ctl.bindAdmission(context.WithValue(context.Background(), admissionKey{}, (<-chan struct{})(sig)))
	h.rt.ctl.serial.Lock()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	r := h.r5Command(ctx, "/status")
	cancel()
	h.rt.ctl.serial.Unlock()
	if r.Status == nil || r.Status.NewEntryAllowed || !hasBlocker(r.Status, shutdownBlocker) {
		t.Fatalf("the busy /status hid the shutdown: %+v", r)
	}
	if g := h.rt.eng.CurrentGate(); g.NewEntryAllowed || !strings.Contains(strings.Join(g.EntryBlockers, ";"), shutdownBlocker) {
		t.Fatalf("the gate does not name the shutdown: %+v", g)
	}
}

// Concurrent /start and /stop storms racing the service shutdown signal, with
// cycles running throughout the drain: no entry is ever submitted after the
// signal, and the run ends clean over a flat exchange.
func TestR5StartStopRaceAgainstServiceSignal(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	entered, release := make(chan struct{}), make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-release
		w.WriteHeader(200)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc := startR5Service(t, h, handler, 5*time.Millisecond, ctx, cancel)
	req := svc.post(t)
	<-entered
	cancel()
	waitFor(t, "the admission barrier closed", h.rt.ctl.shutdownBegun)
	base := len(h.svc.Venue.Mutations())
	var wg sync.WaitGroup
	var accepted atomic.Int32
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			name := "/start"
			if i%2 == 1 {
				name = "/stop"
			}
			for j := 0; j < 5; j++ {
				c, cl := context.WithTimeout(context.Background(), 50*time.Millisecond)
				if r := h.r5Command(c, name); r.Accepted && name == "/start" && r.Status != nil && r.Status.NewEntryAllowed {
					accepted.Add(1)
				}
				cl()
				time.Sleep(time.Millisecond)
			}
		}(i)
	}
	wg.Wait()
	close(release)
	<-req
	if err := svc.wait(t); err != nil {
		t.Fatalf("a flat shutdown was not clean: %v", err)
	}
	if accepted.Load() != 0 {
		t.Fatalf("%d /start answers reported admission open during shutdown", accepted.Load())
	}
	if m := h.svc.Venue.Mutations()[base:]; countPrefix(m, "SubmitEntry ") != 0 {
		t.Fatalf("an entry was submitted after the shutdown signal: %v", m)
	}
	if st := h.status(); st.ControlState == ControlStarted || st.NewEntryAllowed {
		t.Fatalf("the runtime is left admitting after shutdown: %+v", st)
	}
}

// The service shutdown signal lands while the entry fill is being
// acknowledged: the fill is ACK-recorded and protected exactly once (the
// in-flight cycle and the bounded safety pass keep working), no second entry
// is admitted during the drain, and the shutdown is clean because the
// exchange proves the exposure covered.
func TestR5ServiceSignalDuringEntryAckProtectsWithoutNewEntry(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	entered, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() { close(entered) })
		<-release
		w.WriteHeader(200)
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var svcPtr atomic.Pointer[r5Service]
	ready := make(chan struct{})
	h.venue(func(v *SyntheticVenue) {
		v.onEntry = func() {
			// A command is mid-flight when the signal arrives: the drain is busy.
			<-ready
			svcPtr.Load().post(t)
			<-entered
			cancel()
		}
	})
	svc := startR5Service(t, h, handler, 5*time.Millisecond, ctx, cancel)
	svcPtr.Store(svc)
	close(ready)
	waitFor(t, "the admission barrier closed", h.rt.ctl.shutdownBegun)
	time.Sleep(50 * time.Millisecond) // several drain cycles with the barrier closed
	close(release)
	err := svc.wait(t)
	m := h.svc.Venue.Mutations()
	if err != nil {
		t.Fatalf("a covered shutdown was not clean: %v; venue: %v", err, m)
	}
	id := h.entryID()
	if countPrefix(m, "SubmitEntry ") != 1 || count(m, "SubmitProtection "+id+"-stop") != 1 {
		t.Fatalf("the ACK-race fill is not covered exactly once, or a new entry was admitted: %v", m)
	}
	h.venue(func(v *SyntheticVenue) {
		if a := v.algos[id+"-stop"]; a == nil || a.Status != "NEW" || v.posUnits == 0 {
			t.Fatalf("no working stop over the open fill: pos=%d stop=%+v", v.posUnits, a)
		}
	})
	h.assertSigned()
}

// The service shutdown signal lands while the hard stop is being
// acknowledged: the stop is recorded and stays working, the position is NOT
// flattened by shutdown, no new entry is admitted, and the run ends clean.
func TestR5ServiceSignalDuringProtectionAckKeepsStopWithoutNewEntry(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.command("/start")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.venue(func(v *SyntheticVenue) { v.onProtect = cancel })
	svc := startR5Service(t, h, http.NotFoundHandler(), 5*time.Millisecond, ctx, cancel)
	err := svc.wait(t)
	m := h.svc.Venue.Mutations()
	if err != nil {
		t.Fatalf("a covered shutdown was not clean: %v; venue: %v", err, m)
	}
	id := h.entryID()
	if countPrefix(m, "SubmitEntry ") != 1 || count(m, "SubmitProtection "+id+"-stop") != 1 ||
		countPrefix(m, "ClosePosition ") != 0 {
		t.Fatalf("protection-ACK race: duplicated, flattened or re-entered: %v", m)
	}
	if st := h.status(); st.FilledBaseQty == 0 || !st.Protected {
		t.Fatalf("the recorded state lost the stop: %+v", st)
	}
	h.assertSigned()
}

// R4-02 downstream guard through the production assembly: a lookup answer
// whose executed quantity exceeds its original quantity is UNVERIFIED at the
// venue adapter, so the unknown entry is resolved ONLY from the independent
// position read (never from the bogus 0.015 fill) and never resent, and a
// recovered exit is not resolved from it. Once the venue answers
// consistently, recovery resolves.
func TestR5InconsistentLookupQuantityStaysUnverifiedDownstream(t *testing.T) {
	h := newSynthHarness(t, ScenarioUnknownEntry, nil)
	corrupt := func(row map[string]any) { row["origQty"], row["executedQty"] = "0.014", "0.015" }
	h.venue(func(v *SyntheticVenue) { v.lookupCorrupt = corrupt })
	h.command("/start")
	for i := 0; i < 4 && countPrefix(h.svc.Venue.Mutations(), "SubmitEntry ") == 0; i++ {
		h.step()
	}
	id := h.entryID()
	if _, found, err := h.rt.eng.venue.(VenueOrderLookup).OrderByClientID(context.Background(), id); found ||
		!errors.Is(err, demo.ErrLookupUnverified) {
		t.Fatalf("the adapter accepted inconsistent quantities: found=%t err=%v", found, err)
	}
	h.step()
	h.step()
	st := h.status()
	m := h.svc.Venue.Mutations()
	if pos := h.svc.Venue.Position(); st.FilledBaseQty != pos || st.FilledBaseQty != 0.014 || !st.Protected || countPrefix(m, "SubmitEntry ") != 1 {
		t.Fatalf("inconsistent evidence was used: filled=%.8f venue position=%.8f venue=%v", st.FilledBaseQty, pos, m)
	}
	if res, ok := h.rt.eng.resolveOne(context.Background(), UnresolvedIntent{Operation: OpExit, ClientOrderID: id}); ok {
		t.Fatalf("recovery resolved an operation from inconsistent evidence: %s", res)
	}
	h.venue(func(v *SyntheticVenue) { v.lookupCorrupt = nil })
	if res, ok := h.rt.eng.resolveOne(context.Background(), UnresolvedIntent{Operation: OpExit, ClientOrderID: id}); !ok || res != "RESOLVED_FILLED" {
		t.Fatalf("consistent evidence did not resolve: %s %t", res, ok)
	}
	if countPrefix(h.svc.Venue.Mutations(), "SubmitEntry ") != 1 {
		t.Fatalf("the unknown entry was resent: %v", h.svc.Venue.Mutations())
	}
	h.assertSigned()
}
