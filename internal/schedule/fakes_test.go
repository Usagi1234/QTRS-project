package schedule

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"qtrs/internal/delivery"
)

// fakeClock is the deterministic time source for these tests. No test consumes real time.
type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(t time.Time) *fakeClock { return &fakeClock{now: t.UTC()} }

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// fakeWaiter proves that waiting is controlled by the test: it advances the fake clock
// instead of sleeping, records every requested duration, and ends the run either after a
// step budget or once the clock passes stopAt. jumpOnce simulates a machine sleep.
type fakeWaiter struct {
	clock    *fakeClock
	cancel   context.CancelFunc
	maxSteps int
	stopAt   time.Time
	jumpAt   int
	jumpBy   time.Duration

	steps     int
	durations []time.Duration
	overLimit int
	cancelled bool
}

func (w *fakeWaiter) Wait(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if d > MaxWaitStep {
		w.overLimit++
	}
	w.steps++
	w.durations = append(w.durations, d)
	if w.jumpBy > 0 && w.steps == w.jumpAt {
		w.clock.Advance(w.jumpBy)
	} else {
		w.clock.Advance(d)
	}
	if !w.stopAt.IsZero() && !w.clock.Now().Before(w.stopAt) {
		w.stopHere()
		return context.Canceled
	}
	if w.maxSteps > 0 && w.steps >= w.maxSteps {
		w.stopHere()
		return context.Canceled
	}
	return nil
}

func (w *fakeWaiter) stopHere() {
	w.cancelled = true
	if w.cancel != nil {
		w.cancel()
	}
}

// fakeSender is an in-process Sender. No socket is ever opened in these tests, so "no
// real network" holds by construction (Reviewer C-4).
type fakeSender struct {
	responses []Response
	errs      []error
	requests  []SignedRequest
}

func (s *fakeSender) Send(_ context.Context, req SignedRequest) (Response, error) {
	s.requests = append(s.requests, req)
	i := len(s.requests) - 1
	var resp Response
	if i < len(s.responses) {
		resp = s.responses[i]
	} else if len(s.responses) > 0 {
		resp = s.responses[len(s.responses)-1]
	}
	var err error
	if i < len(s.errs) {
		err = s.errs[i]
	} else if len(s.errs) > 0 {
		err = s.errs[len(s.errs)-1]
	}
	return resp, err
}

// fakePort is a scripted QTRS authority.
type fakePort struct {
	claims       []time.Time
	claimErr     map[string]error
	fence        int64
	details      map[string]*SlotDetail
	defaultState string
	// postClaimState is the ledger state observed after a claim. Production writes
	// `claimed`; a test may set `collecting` to model a verifier that already consumed.
	postClaimState string
	// terminalAfterReads flips the observed state to terminalState after that many
	// Detail reads, modelling a collection that stages while the watchdog polls.
	terminalAfterReads int
	terminalState      string
	// detailErrAfter makes Detail fail after that many reads, modelling unreadable or
	// corrupt authority state.
	detailErrAfter int
	detailReads    int
}

func key(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func (p *fakePort) Claim(occ time.Time) (*ClaimOutcome, error) {
	p.claims = append(p.claims, occ.UTC())
	if err, ok := p.claimErr[key(occ)]; ok {
		return nil, err
	}
	p.fence++
	if p.details == nil {
		p.details = map[string]*SlotDetail{}
	}
	state := p.postClaimState
	if state == "" {
		state = delivery.SlotClaimed
	}
	p.details[key(occ)] = &SlotDetail{State: state, ReportID: "rep-" + key(occ), LeaseOwner: "inv-owner", FenceToken: p.fence}
	return &ClaimOutcome{
		Occurrence: occ.UTC(), ReportID: "rep-" + key(occ), LeaseOwner: "inv-owner",
		FenceToken: p.fence, SessionID: "session-test", SessionEpoch: 4242,
	}, nil
}

func (p *fakePort) Detail(occ time.Time) (*SlotDetail, error) {
	p.detailReads++
	if p.detailErrAfter > 0 && p.detailReads > p.detailErrAfter {
		return nil, fmt.Errorf("slot record unreadable: unexpected end of JSON input")
	}
	if p.terminalAfterReads > 0 && p.detailReads > p.terminalAfterReads {
		state := p.terminalState
		if state == "" {
			state = delivery.SlotStaged
		}
		if d, ok := p.details[key(occ)]; ok {
			cp := *d
			cp.State = state
			cp.Terminal = true
			return &cp, nil
		}
	}
	if d, ok := p.details[key(occ)]; ok {
		return d, nil
	}
	if p.defaultState != "" {
		return &SlotDetail{State: p.defaultState, LeaseOwner: "inv-blocker", FenceToken: 7, ReportID: "rep-blocking"}, nil
	}
	return nil, fmt.Errorf("no slot record for %s", key(occ))
}

// countClaims reports how often an occurrence was attempted.
func (p *fakePort) countClaims(occ time.Time) int {
	n := 0
	for _, c := range p.claims {
		if c.Equal(occ.UTC()) {
			n++
		}
	}
	return n
}

const testSecret = "whsec_test_secret_material_32bytes_long"

func testLoop(clock *fakeClock, waiter *fakeWaiter, port Port, sender Sender, out *strings.Builder, opts Options) *Loop {
	if opts.Interval == 0 {
		opts.Interval = 4 * time.Hour
	}
	if opts.Lateness == 0 {
		opts.Lateness = 15 * time.Minute
	}
	if opts.WorkflowID == "" {
		opts.WorkflowID = "wf-test"
	}
	if opts.Asset == "" {
		opts.Asset = "BTCUSDT"
	}
	if opts.RouteURL == "" {
		opts.RouteURL = "https://relay.example/v1/webhooks/route-test"
	}
	if opts.Secret == nil {
		opts.Secret = []byte(testSecret)
	}
	if opts.RunID == "" {
		opts.RunID = "sched-test"
	}
	return &Loop{Clock: clock, Waiter: waiter, Port: port, Sender: sender, Out: out, Opts: opts}
}

// events splits the emitted JSONL sink.
func events(out *strings.Builder) []string {
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) == 1 && lines[0] == "" {
		return nil
	}
	return lines
}

func countClass(out *strings.Builder, class string) int {
	n := 0
	for _, line := range events(out) {
		if strings.Contains(line, `"class":"`+class+`"`) {
			n++
		}
	}
	return n
}

func findClass(out *strings.Builder, class string) string {
	for _, line := range events(out) {
		if strings.Contains(line, `"class":"`+class+`"`) {
			return line
		}
	}
	return ""
}
