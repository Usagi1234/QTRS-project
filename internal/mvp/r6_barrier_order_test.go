package mvp

// QTRS-DEMO-MVP-001 r6 (R5-01): the service admission barrier closes BEFORE any
// potentially blocking callback, for every shutdown cause. Every Logf call made
// after the shutdown trigger records whether admission was already closed when
// it was entered, and the shutdown-phase callbacks block (a synchronous stderr
// under backpressure). While they block, a NEW /start is refused and no entry
// is sent. Driven through RunService with a real loopback listener over the
// production composition.

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type orderRecorder struct {
	mu  sync.Mutex
	seq []string
}

func (r *orderRecorder) add(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq = append(r.seq, s)
}

func (r *orderRecorder) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string{}, r.seq...)
}

func TestR6BarrierPrecedesEveryBlockingShutdownCallback(t *testing.T) {
	for _, cause := range []string{"context", "listener failure", "loop failure"} {
		t.Run(cause, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			rec := &orderRecorder{}
			var triggered, blockedOnce sync.Once
			var after bool
			var mu sync.Mutex
			firstBlocked, releaseLogs := make(chan struct{}), make(chan struct{})
			loopReady, loopFail := make(chan struct{}), make(chan struct{})
			sentinel := errors.New("r6 loop failure")
			logf := func(format string, args ...any) {
				mu.Lock()
				on := after
				mu.Unlock()
				if !on {
					return
				}
				rec.add(fmt.Sprintf("log %q barrier_closed=%v", format, h.rt.ctl.shutdownBegun()))
				blockedOnce.Do(func() { close(firstBlocked) })
				<-releaseLogs
			}
			done := make(chan error, 1)
			go func() {
				done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: http.NotFoundHandler(),
					ShutdownGrace: 100 * time.Millisecond, SafetyBound: time.Second, Logf: logf,
					Loop: func(c context.Context) error {
						h.rt.ctl.bindAdmission(c)
						close(loopReady)
						select {
						case <-loopFail:
							return sentinel
						case <-c.Done():
							return h.rt.Run(c, nil, time.Second)
						}
					}})
			}()
			<-loopReady
			time.Sleep(20 * time.Millisecond) // past the startup logs
			triggered.Do(func() {
				mu.Lock()
				after = true
				mu.Unlock()
				rec.add("trigger " + cause)
			})
			switch cause {
			case "context":
				cancel()
			case "listener failure":
				_ = ln.Close()
			case "loop failure":
				close(loopFail)
			}
			select {
			case <-firstBlocked:
			case <-time.After(time.Second):
				t.Fatal("no shutdown callback was made")
			}
			// The first shutdown callback is BLOCKED now.
			start := h.r5Command(context.Background(), "/start")
			rec.add(fmt.Sprintf("/start while callback blocked accepted=%v entry_blocked=%v", start.Accepted, h.rt.ctl.entryBlocked()))
			if _, err := h.rt.Step(context.Background()); err != nil {
				rec.add("cycle while callback blocked: " + err.Error())
			}
			close(releaseLogs)
			var res error
			select {
			case res = <-done:
			case <-time.After(3 * time.Second):
				t.Fatal("RunService did not return")
			}
			seq := rec.list()
			t.Logf("sequence: %s; result=%v", strings.Join(seq, " | "), res)
			for _, s := range seq {
				if strings.HasPrefix(s, "log ") && !strings.HasSuffix(s, "barrier_closed=true") {
					t.Fatalf("a shutdown callback ran before the admission barrier closed: %s", s)
				}
			}
			if start.Accepted || !h.rt.ctl.entryBlocked() {
				t.Fatalf("/start was admitted while a shutdown callback blocked: %+v", start)
			}
			if m := h.svc.Venue.Mutations(); countPrefix(m, "SubmitEntry ") != 0 {
				t.Fatalf("an entry was sent after the shutdown trigger: %v", m)
			}
			switch cause {
			case "context":
				if res != nil {
					t.Fatalf("a flat context shutdown was not clean: %v", res)
				}
			case "listener failure":
				if res == nil || !strings.Contains(res.Error(), "interaction listener") {
					t.Fatalf("the listener cause was lost: %v", res)
				}
			case "loop failure":
				if !errors.Is(res, sentinel) {
					t.Fatalf("the loop cause was lost: %v", res)
				}
			}
		})
	}
}

// A shutdown that arrives while RunService is still inside a blocking OnReady
// callback (before it ever reaches its select) closes admission anyway.
func TestR6BarrierClosesWhileStartupCallbackBlocks(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inReady, releaseReady, loopReady := make(chan struct{}), make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- RunService(ctx, ServiceOptions{Listener: ln, Handler: http.NotFoundHandler(),
			ShutdownGrace: 100 * time.Millisecond, SafetyBound: time.Second,
			OnReady: func(string) { close(inReady); <-releaseReady },
			Loop: func(c context.Context) error {
				h.rt.ctl.bindAdmission(c)
				close(loopReady)
				<-c.Done()
				return h.rt.Run(c, nil, time.Second)
			}})
	}()
	<-loopReady
	<-inReady
	cancel()
	waitFor(t, "admission closed while OnReady blocks", h.rt.ctl.shutdownBegun)
	start := h.r5Command(context.Background(), "/start")
	close(releaseReady)
	var res error
	select {
	case res = <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("RunService did not return")
	}
	if start.Accepted {
		t.Fatalf("/start admitted while the startup callback blocked after shutdown: %+v", start)
	}
	if m := h.svc.Venue.Mutations(); countPrefix(m, "SubmitEntry ") != 0 || res != nil {
		t.Fatalf("entry sent or unclean flat stop: res=%v venue=%v", res, m)
	}
}
