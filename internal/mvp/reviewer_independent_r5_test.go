// ADOPTED INDEPENDENT REVIEW PROPERTIES — QTRS-DEMO-MVP-001 / r5 → r6.
//
// PROVENANCE. Written by the independent Reviewer, not the Developer. Source:
//   /Users/usagi/OpenBot/Agents/agent-dc6fee8d-e0ed-4459-80de-615f3963ed1f/tmp/demo-mvp-r5-review/independent_r5_test.go
//   SHA-256 41716592ababfc9390576480b588a665f85c35dbd6715c616a478cff1467310f
// described in DEMO_MVP_001_R5_INDEPENDENT_REVIEW.md
//   SHA-256 b922a689db4a7e323191886b2d5d381ffd8ad92f78f4c8362171f078c31365a5
// The properties in this file that FAILED against frozen r5 are recorded in
// that report. Bodies, inputs and assertions are byte-identical to the source
// after this comment. Do not weaken them.

package mvp

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

// Logf is synchronous and the production CLI writes stderr synchronously.
// Pause only at the notification proving that RunService HAS observed the
// shutdown signal. No entry gate or entry send has run before that point.
func TestIndependentR5ObservedSignalMustCloseAdmissionBeforeLogging(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ln, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	signalObserved, releaseLog, loopReady, runCycle := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
	entrySent := make(chan struct{})
	var entryOnce sync.Once
	var logOnce sync.Once
	h.venue(func(v *SyntheticVenue) { v.onEntry = func() { entryOnce.Do(func() { close(entrySent) }) } })
	done := make(chan error, 1)
	go func() {
		done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: http.NotFoundHandler(), ShutdownGrace: 100 * time.Millisecond, SafetyBound: time.Second,
			Logf: func(format string, args ...any) {
				if format == "service: shutdown requested" {
					logOnce.Do(func() { close(signalObserved) })
					<-releaseLog
				}
			},
			Loop: func(c context.Context) error {
				h.rt.ctl.bindAdmission(c)
				close(loopReady)
				<-runCycle
				return h.rt.Run(c, nil, time.Second)
			}})
	}()
	select {
	case <-loopReady:
	case <-time.After(time.Second):
		t.Fatal("loop signal not bound")
	}
	cancel()
	select {
	case <-signalObserved:
	case <-time.After(time.Second):
		t.Fatal("service did not observe cancellation")
	}
	// This is a NEW /start after the service has observed the shutdown signal.
	start := h.r5Command(context.Background(), "/start")
	blocked := h.rt.ctl.entryBlocked()
	close(runCycle)
	select {
	case <-entrySent:
	case <-time.After(100 * time.Millisecond):
	}
	close(releaseLog)
	select {
	case e = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("service bound exceeded")
	}
	calls := h.svc.Venue.Mutations()
	t.Logf("signal observed before /start and before ALL entry gates: startAccepted=%v blocked=%v result=%v calls=%v", start.Accepted, blocked, e, calls)
	if start.Accepted || !blocked || countPrefix(calls, "SubmitEntry ") != 0 {
		t.Fatal("synchronous shutdown logging delayed admission closure and admitted a new entry after the service observed shutdown")
	}
	h.assertSigned()
}

func TestIndependentR5EveryServiceExitCauseClosesAdmissionBeforeDrain(t *testing.T) {
	for _, cause := range []string{"listener failure", "loop failure"} {
		t.Run(cause, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			ln, e := net.Listen("tcp", "127.0.0.1:0")
			if e != nil {
				t.Fatal(e)
			}
			entered, release, loopReady, returnLoop, closed := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			sentinel := errors.New("independent loop failure")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var once sync.Once
			done := make(chan error, 1)
			go func() {
				done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { close(entered); <-release }), ShutdownGrace: 500 * time.Millisecond, SafetyBound: time.Second,
					Logf: func(format string, args ...any) {
						if strings.HasPrefix(format, "service: entry admission closed;") {
							once.Do(func() { close(closed) })
						}
					},
					Loop: func(c context.Context) error {
						h.rt.ctl.bindAdmission(c)
						close(loopReady)
						select {
						case <-returnLoop:
							return sentinel
						case <-c.Done():
							return c.Err()
						}
					}})
			}()
			<-loopReady
			clientDone := make(chan struct{})
			go func() {
				defer close(clientDone)
				c := http.Client{Timeout: time.Second}
				r, e := c.Post("http://"+ln.Addr().String()+"/interactions", "application/json", strings.NewReader("{}"))
				if e == nil {
					r.Body.Close()
				}
			}()
			<-entered
			if cause == "listener failure" {
				_ = ln.Close()
			} else {
				close(returnLoop)
			}
			select {
			case <-closed:
			case <-time.After(time.Second):
				t.Fatal("barrier did not close")
			}
			r := h.r5Command(context.Background(), "/start")
			if r.Accepted || !h.rt.ctl.entryBlocked() {
				t.Errorf("start admitted for %s: %+v", cause, r)
			}
			if _, e = h.rt.Step(context.Background()); e != nil {
				t.Logf("blocked cycle error: %v", e)
			}
			close(release)
			<-clientDone
			select {
			case e = <-done:
			case <-time.After(2 * time.Second):
				t.Fatal("service did not return")
			}
			if e == nil || (cause == "loop failure" && !errors.Is(e, sentinel)) {
				t.Errorf("exit cause lost: %v", e)
			}
			if m := h.svc.Venue.Mutations(); len(m) != 0 {
				t.Errorf("blocked cause sent orders: %v", m)
			}
			t.Logf("cause=%s /start refused, no new entry, result=%v", cause, e)
		})
	}
}
