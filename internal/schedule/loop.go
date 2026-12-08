package schedule

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"qtrs/internal/delivery"
)

// ClaimOutcome is the authoritative pre-claim identity produced by the QTRS authority.
type ClaimOutcome struct {
	Occurrence   time.Time
	ReportID     string
	LeaseOwner   string
	FenceToken   int64
	SessionID    string
	SessionEpoch int64
}

// SlotDetail is a read-only ledger observation.
type SlotDetail struct {
	State      string
	ReportID   string
	LeaseOwner string
	FenceToken int64
	Terminal   bool
}

// Port is the QTRS authority seam.
//
// Claim MUST evaluate the lifecycle guard before it writes anything: the stale-token
// deny lives inside SessionStore.ClaimOccurrence, which is exactly why the claim is
// performed BEFORE any network call. No network call may ever precede a Claim.
type Port interface {
	Claim(occ time.Time) (*ClaimOutcome, error)
	Detail(occ time.Time) (*SlotDetail, error)
}

// Options is the frozen scheduler configuration for one session.
type Options struct {
	Anchor      time.Time
	Interval    time.Duration
	Lateness    time.Duration
	WorkflowID  string
	Asset       string
	RouteURL    string
	Secret      []byte
	RunID       string
	MaxAttempts int

	// ConsumerSingleUse must stay false until the production graph's verifier actually
	// calls `qtrs slot mark-collecting` as its first action (Stage 3). While it is
	// false, an indeterminate delivery is NEVER retried, because a retry could become a
	// second paid collection. It is not a statement that the graph consumes today.
	ConsumerSingleUse bool
}

// Loop is the deterministic timer. It performs no model call: timekeeping, waiting,
// status and ledger correlation cost zero model tokens. The graph-side verifier is an
// agent step and does cost tokens on every run, including every rejection.
type Loop struct {
	Clock  delivery.Clock
	Waiter Waiter
	Port   Port
	Sender Sender
	Out    io.Writer
	Opts   Options

	lastAttempt time.Time
	openClaim   *ClaimOutcome
}

// Event is one structured, redacted scheduler record.
type Event struct {
	TS           time.Time `json:"ts"`
	Class        string    `json:"class"`
	Occurrence   string    `json:"occurrence_utc,omitempty"`
	ReportID     string    `json:"report_id,omitempty"`
	LeaseOwner   string    `json:"lease_owner,omitempty"`
	FenceToken   int64     `json:"fence_token,omitempty"`
	DeliveryID   string    `json:"delivery_id,omitempty"`
	Attempt      int       `json:"attempt,omitempty"`
	Status       int       `json:"status,omitempty"`
	Outcome      string    `json:"outcome,omitempty"`
	SlotState    string    `json:"slot_state,omitempty"`
	Detail       string    `json:"detail,omitempty"`
	RecoveryHint string    `json:"recovery_command,omitempty"`
}

// Event classes.
const (
	ClassStarted           = "started"
	ClassClaimed           = "claimed"
	ClassGap               = "gap_recorded"
	ClassAccepted          = "delivery_accepted"
	ClassIgnored           = "delivery_ignored_not_collected"
	ClassPermanent         = "delivery_rejected"
	ClassRetry             = "delivery_retry"
	ClassExhausted         = "delivery_retries_exhausted"
	ClassAmbiguous         = "ambiguous_delivery"
	ClassLandedNoResponse  = "delivery_landed_without_response"
	ClassLifecycleDeny     = "lifecycle_deny_failclosed"
	ClassNotArmed          = "session_not_armed"
	ClassCrossBoundaryHalt = "cross_boundary_active_halt"
	ClassStopped           = "stopped"
	ClassFailClosed        = "fail_closed"
	ClassUnconsumedClaim   = "unconsumed_claim_outstanding"
	ClassCollectionDone    = "collection_terminal"
	ClassAmbiguousTimeout  = "ambiguous_timeout_halt"
)

// ErrHalt is a loud, non-recoverable halt: the caller must exit non-zero.
var ErrHalt = errors.New("scheduler_halt")

var crossBoundaryPattern = regexp.MustCompile(`cross_boundary_active workflow=(\S+) asset=(\S+) other_boundary=(\S+) owner=(\S*)`)

func (l *Loop) now() time.Time {
	if l.Clock == nil {
		return time.Now().UTC()
	}
	return l.Clock.Now().UTC()
}

func (l *Loop) emit(ev Event) {
	if l.Out == nil {
		return
	}
	ev.TS = l.now()
	ev.Detail = Redact(ev.Detail)
	ev.RecoveryHint = Redact(ev.RecoveryHint)
	raw, err := json.Marshal(ev)
	if err != nil {
		return
	}
	fmt.Fprintln(l.Out, string(raw))
}

// recoveryCommand renders the COMPLETE pre-filled Owner recovery line for a stuck slot.
// The scheduler prints it and NEVER executes it: terminalising a slot that might be
// collecting is exactly what the refusal discipline exists to prevent.
func (l *Loop) recoveryCommand(occ time.Time, owner string, fence int64, reason string) string {
	return fmt.Sprintf("qtrs slot mark-failed --workflow-id %s --asset %s --occurrence-utc %s --owner %s --fence %d --reason %q --evidence %q",
		l.Opts.WorkflowID, l.Opts.Asset, occ.UTC().Format(time.RFC3339), owner, fence, reason,
		fmt.Sprintf("scheduler run %s observed a non-terminal slot; verified manually by the Owner before recovery", l.Opts.RunID))
}

// Run executes the deterministic loop until the context ends or a halt occurs.
//
// Stop (context cancellation) blocks ALL new work. It does not cancel a delivery that
// has already been accepted by the relay: QTRS has no cancel. Work that has already
// passed verification runs to completion; work claimed - or even accepted at 202 - but
// not yet verified fails closed at the verifier, because the verifier requires
// armed==true and Stop disarms the session.
func (l *Loop) Run(ctx context.Context) error {
	if l.Opts.Interval < delivery.CompiledMinInterval {
		return fmt.Errorf("interval %s below compiled minimum %s", l.Opts.Interval, delivery.CompiledMinInterval)
	}
	if l.Opts.Lateness <= 0 || l.Opts.Lateness > delivery.CompiledLateness {
		return fmt.Errorf("lateness must be >0 and <= compiled ceiling %s", delivery.CompiledLateness)
	}
	if l.Port == nil || l.Waiter == nil {
		return errors.New("scheduler requires a port and a waiter")
	}
	anchor := l.Opts.Anchor.UTC()
	l.emit(Event{Class: ClassStarted, Occurrence: anchor.Format(time.RFC3339),
		Detail: fmt.Sprintf("interval=%s lateness=%s consumer_single_use=%t", l.Opts.Interval, l.Opts.Lateness, l.Opts.ConsumerSingleUse)})

	for {
		if err := ctx.Err(); err != nil {
			l.reportStop()
			return nil
		}
		now := l.now()
		if now.Before(anchor) {
			if err := l.Waiter.Wait(ctx, clampWait(anchor.Sub(now))); err != nil {
				l.reportStop()
				return nil
			}
			continue
		}
		occ := delivery.DeriveOccurrence(anchor, l.Opts.Interval, now)
		if l.lastAttempt.IsZero() || occ.After(l.lastAttempt) {
			l.lastAttempt = occ
			if err := l.attempt(ctx, occ); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				l.reportStop()
				return nil
			}
		}
		// The anchor is never recomputed: only the deadline is re-derived from it, and the
		// wait is bounded so a machine sleep cannot overshoot unnoticed.
		deadline := occ.Add(l.Opts.Interval)
		if err := l.Waiter.Wait(ctx, clampWait(deadline.Sub(l.now()))); err != nil {
			l.reportStop()
			return nil
		}
	}
}

// reportStop records Stop and, if a claim of ours was never consumed, prints the
// pre-filled recovery line: a Stop or restart between claim and consume leaves the slot
// at claimed, and by the cross-boundary rule the NEXT Start then halts until an
// Owner-approved mark-failed.
func (l *Loop) reportStop() {
	if l.openClaim != nil {
		// Only an UNCONSUMED claim (still `claimed`) needs recovery guidance: once the
		// verifier has consumed the handoff the work has passed verification and finishes,
		// and a terminal slot blocks nothing.
		if detail, err := l.Port.Detail(l.openClaim.Occurrence); err == nil && detail != nil &&
			!detail.Terminal && detail.State == delivery.SlotClaimed {
			l.emit(Event{
				Class:        ClassUnconsumedClaim,
				Occurrence:   l.openClaim.Occurrence.UTC().Format(time.RFC3339),
				ReportID:     l.openClaim.ReportID,
				LeaseOwner:   l.openClaim.LeaseOwner,
				FenceToken:   l.openClaim.FenceToken,
				SlotState:    detail.State,
				Detail:       "slot is not terminal; the next Start will halt on cross_boundary_active until the Owner recovers it. The scheduler never runs this command.",
				RecoveryHint: l.recoveryCommand(l.openClaim.Occurrence, l.openClaim.LeaseOwner, l.openClaim.FenceToken, "stopped before the handoff was consumed"),
			})
		}
	}
	l.emit(Event{Class: ClassStopped, Detail: "stop blocks all new work; already-verified work finishes because there is no cancel"})
}

// attempt performs one occurrence: claim first (lifecycle gate), then - only on a
// successful claim - build, sign and send.
func (l *Loop) attempt(ctx context.Context, occ time.Time) error {
	claim, err := l.Port.Claim(occ)
	if err != nil {
		return l.classifyClaimError(occ, err)
	}
	l.openClaim = claim
	l.emit(Event{Class: ClassClaimed, Occurrence: occ.UTC().Format(time.RFC3339),
		ReportID: claim.ReportID, LeaseOwner: claim.LeaseOwner, FenceToken: claim.FenceToken})

	handoff := Handoff{
		ReportID:       claim.ReportID,
		LeaseOwner:     claim.LeaseOwner,
		FenceToken:     claim.FenceToken,
		BoundaryUTC:    occ.UTC(),
		OccurrenceUTC:  occ.UTC(),
		WorkflowID:     l.Opts.WorkflowID,
		Asset:          l.Opts.Asset,
		KeyVersion:     "v2",
		RunMode:        RunModeLive,
		LiveCollection: true,
		SessionID:      claim.SessionID,
		SessionEpoch:   claim.SessionEpoch,
		SchedulerRunID: l.Opts.RunID,
		HandoffVersion: HandoffVersion,
	}
	key := delivery.SlotKeyV2(l.Opts.WorkflowID, l.Opts.Asset, occ)
	deadline := occ.Add(l.Opts.Lateness)
	attempts := l.Opts.MaxAttempts
	if attempts <= 0 {
		attempts = 3
	}

	for attempt := 1; attempt <= attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			l.emit(Event{Class: ClassStopped, Occurrence: occ.UTC().Format(time.RFC3339),
				Detail: "stop before the delivery attempt; no new work initiated"})
			return nil
		}
		req, err := BuildRequest(l.Opts.RouteURL, l.Opts.Secret, key, handoff, l.now())
		if err != nil {
			// Fail closed: nothing is sent. The claim is already recorded, so surface the
			// recovery line immediately rather than leaving a silent block.
			l.emit(Event{Class: ClassFailClosed, Occurrence: occ.UTC().Format(time.RFC3339),
				ReportID: claim.ReportID, LeaseOwner: claim.LeaseOwner, FenceToken: claim.FenceToken,
				Detail:       err.Error(),
				RecoveryHint: l.recoveryCommand(occ, claim.LeaseOwner, claim.FenceToken, "fail-closed before any delivery was sent")})
			return fmt.Errorf("%w: %v", ErrHalt, err)
		}
		if l.Sender == nil {
			l.emit(Event{Class: ClassFailClosed, Occurrence: occ.UTC().Format(time.RFC3339),
				Detail: "no sender configured; nothing was sent"})
			return fmt.Errorf("%w: no sender configured", ErrHalt)
		}
		resp, sendErr := l.Sender.Send(ctx, req)
		outcome := Classify(resp, sendErr)
		base := Event{
			Occurrence: occ.UTC().Format(time.RFC3339), ReportID: claim.ReportID,
			LeaseOwner: claim.LeaseOwner, FenceToken: claim.FenceToken,
			DeliveryID: req.DeliveryID, Attempt: attempt, Status: resp.Status, Outcome: string(outcome),
		}
		switch outcome {
		case OutcomeAccepted:
			ev := base
			ev.Class = ClassAccepted
			ev.Detail = "202/2xx is acceptance only: not completion and not collected news"
			l.emit(ev)
			return l.awaitTerminal(ctx, occ, claim, req.DeliveryID)
		case OutcomeIgnored:
			ev := base
			ev.Class = ClassIgnored
			ev.Detail = "platform ignored the delivery (busy/refused/inactive): NOT collected, no retry, no gap invented"
			l.emit(ev)
			return nil
		case OutcomePermanent:
			ev := base
			ev.Class = ClassPermanent
			if sendErr != nil {
				ev.Detail = sendErr.Error()
			} else {
				ev.Detail = resp.Body
			}
			l.emit(ev)
			return nil
		case OutcomeRetryable:
			remaining := deadline.Sub(l.now())
			backoff := time.Duration(attempt) * 2 * time.Second
			if attempt == attempts || remaining <= backoff {
				ev := base
				ev.Class = ClassExhausted
				ev.Detail = "retry budget or lateness window exhausted; no further attempt"
				l.emit(ev)
				return nil
			}
			ev := base
			ev.Class = ClassRetry
			ev.Detail = "determinate retryable failure; same stable delivery_id, re-signed with a fresh timestamp"
			l.emit(ev)
			if err := l.Waiter.Wait(ctx, clampWait(backoff)); err != nil {
				l.emit(Event{Class: ClassStopped, Occurrence: base.Occurrence, Detail: "stop during retry backoff"})
				return nil
			}
			continue
		case OutcomeIndeterminate:
			return l.handleIndeterminate(ctx, occ, claim, base, attempt, attempts, deadline, sendErr)
		}
	}
	return nil
}

// handleIndeterminate applies the ambiguity discipline.
//
// A ledger observation of "still claimed, no progress" is NECESSARY BUT NOT SUFFICIENT:
// because SlotCollecting is only ever written by the consume, "still claimed" is equally
// consistent with "nothing arrived" and "a run is in progress and has not staged yet".
// So the default is to stop for this occurrence and record ambiguity - never a blind
// retry and never a fabricated success. A retry is permitted only when consumer
// single-use is actually deployed, because then the consumer, not the scheduler,
// guarantees that a second delivery can never become a second paid collection.
func (l *Loop) handleIndeterminate(ctx context.Context, occ time.Time, claim *ClaimOutcome, base Event, attempt, attempts int, deadline time.Time, sendErr error) error {
	detail, derr := l.Port.Detail(occ)
	state := ""
	if detail != nil {
		state = detail.State
	}
	progressed := detail != nil && detail.State != delivery.SlotClaimed
	if progressed {
		ev := base
		ev.Class = ClassLandedNoResponse
		ev.SlotState = state
		ev.Detail = "ledger advanced beyond claimed, so a delivery landed; no retry"
		l.emit(ev)
		return nil
	}
	if l.Opts.ConsumerSingleUse && attempt < attempts && deadline.After(l.now()) {
		ev := base
		ev.Class = ClassRetry
		ev.SlotState = state
		ev.Detail = "indeterminate outcome; retry is safe only because consumer single-use is deployed"
		l.emit(ev)
		if err := l.Waiter.Wait(ctx, clampWait(time.Duration(attempt)*2*time.Second)); err != nil {
			l.emit(Event{Class: ClassStopped, Occurrence: base.Occurrence, Detail: "stop during indeterminate backoff"})
			return nil
		}
		return l.attemptResend(ctx, occ, claim, attempt+1, attempts, deadline)
	}
	ev := base
	ev.Class = ClassAmbiguous
	ev.SlotState = state
	ev.Detail = "request sent, no response: outcome unknown. 'still claimed' cannot distinguish 'nothing arrived' from 'running, not yet staged'. No retry, no success claimed."
	if derr != nil {
		ev.Detail += " ledger read failed: " + derr.Error()
	}
	if sendErr != nil {
		ev.Detail += " transport: " + sendErr.Error()
	}
	ev.RecoveryHint = l.recoveryCommand(occ, claim.LeaseOwner, claim.FenceToken, "ambiguous delivery; Owner must verify whether a collection ran before recovering")
	l.emit(ev)
	return nil
}

// attemptResend performs one further delivery attempt after an approved indeterminate
// retry. It reuses the same stable delivery id by construction.
func (l *Loop) attemptResend(ctx context.Context, occ time.Time, claim *ClaimOutcome, attempt, attempts int, deadline time.Time) error {
	handoff := Handoff{
		ReportID: claim.ReportID, LeaseOwner: claim.LeaseOwner, FenceToken: claim.FenceToken,
		BoundaryUTC: occ.UTC(), OccurrenceUTC: occ.UTC(), WorkflowID: l.Opts.WorkflowID, Asset: l.Opts.Asset,
		KeyVersion: "v2", RunMode: RunModeLive, LiveCollection: true, SessionID: claim.SessionID,
		SessionEpoch: claim.SessionEpoch, SchedulerRunID: l.Opts.RunID, HandoffVersion: HandoffVersion,
	}
	key := delivery.SlotKeyV2(l.Opts.WorkflowID, l.Opts.Asset, occ)
	req, err := BuildRequest(l.Opts.RouteURL, l.Opts.Secret, key, handoff, l.now())
	if err != nil {
		l.emit(Event{Class: ClassFailClosed, Occurrence: occ.UTC().Format(time.RFC3339), Detail: err.Error()})
		return fmt.Errorf("%w: %v", ErrHalt, err)
	}
	resp, sendErr := l.Sender.Send(ctx, req)
	outcome := Classify(resp, sendErr)
	base := Event{
		Occurrence: occ.UTC().Format(time.RFC3339), ReportID: claim.ReportID, LeaseOwner: claim.LeaseOwner,
		FenceToken: claim.FenceToken, DeliveryID: req.DeliveryID, Attempt: attempt, Status: resp.Status,
		Outcome: string(outcome),
	}
	switch outcome {
	case OutcomeAccepted:
		ev := base
		ev.Class = ClassAccepted
		ev.Detail = "acceptance only, not completion"
		l.emit(ev)
		return l.awaitTerminal(ctx, occ, claim, req.DeliveryID)
	case OutcomeIgnored:
		ev := base
		ev.Class = ClassIgnored
		ev.Detail = "ignored: NOT collected"
		l.emit(ev)
		return nil
	case OutcomeIndeterminate:
		return l.handleIndeterminate(ctx, occ, claim, base, attempt, attempts, deadline, sendErr)
	default:
		ev := base
		ev.Class = ClassPermanent
		ev.Detail = resp.Body
		l.emit(ev)
		return nil
	}
}

// terminalSlotStates are the ledger states that settle an occurrence. `claimed` and
// `collecting` are deliberately NOT terminal: progress is invisible until `staged`.
func terminalSlotState(d *SlotDetail) bool {
	if d == nil {
		return false
	}
	if d.Terminal {
		return true
	}
	switch d.State {
	case delivery.SlotStaged, delivery.SlotDraining, delivery.SlotDone, delivery.SlotFailed, delivery.SlotGap:
		return true
	default:
		return false
	}
}

// awaitTerminal is the post-acceptance watchdog (QTRS-P3-SCHEDULER-HARDEN-001 item 2).
//
// It runs IMMEDIATELY after an accepted delivery, never after the next grid wait, and
// polls the authority's own ledger state through bounded Waiter steps (<=60 s) until the
// occurrence is terminal or the existing compiled finish window
// (delivery.CompiledPermitFinishWindow, measured from the occurrence instant) elapses.
// No duplicate timeout default is introduced.
//
// Polling state and time costs ZERO model tokens. The watchdog is strictly READ-ONLY:
// it never mutates the slot, never issues mark-failed, never re-sends and never
// re-claims. A timeout is classified as AMBIGUOUS - neither success nor failure.
//
// It is reached only from an accepted (2xx, non-ignored) delivery, so `202 ignored/busy`
// and transport ambiguity keep their own classes and are never relabelled as a timeout.
func (l *Loop) awaitTerminal(ctx context.Context, occ time.Time, claim *ClaimOutcome, deliveryID string) error {
	deadline := occ.UTC().Add(delivery.CompiledPermitFinishWindow)
	base := Event{
		Occurrence: occ.UTC().Format(time.RFC3339), ReportID: claim.ReportID,
		LeaseOwner: claim.LeaseOwner, FenceToken: claim.FenceToken, DeliveryID: deliveryID,
	}
	for {
		detail, err := l.Port.Detail(occ)
		if err != nil {
			// Fail closed: an unreadable or corrupt record cannot be interpreted, and the
			// scheduler must not guess either outcome.
			ev := base
			ev.Class = ClassFailClosed
			ev.Detail = "authority state unreadable while awaiting a terminal outcome, so neither success nor failure can be established: " + err.Error()
			ev.RecoveryHint = l.recoveryCommand(occ, claim.LeaseOwner, claim.FenceToken,
				"state unreadable after an accepted delivery; Owner must verify whether a collection ran")
			l.emit(ev)
			return fmt.Errorf("%w: authority state unreadable after acceptance: %v", ErrHalt, err)
		}
		if terminalSlotState(detail) {
			ev := base
			ev.Class = ClassCollectionDone
			ev.SlotState = detail.State
			ev.Detail = "occurrence reached a terminal ledger state (staged/draining/done/failed/gap) before the finish window: the CADENCE for this occurrence is settled and it is NOT ambiguous. This says nothing about whether the delivery itself completed successfully or about report content."
			l.emit(ev)
			return nil
		}
		now := l.now()
		if !now.Before(deadline) {
			ev := base
			ev.Class = ClassAmbiguousTimeout
			ev.SlotState = detail.State
			ev.Outcome = string(OutcomeIndeterminate)
			ev.Detail = fmt.Sprintf("still %s %s after the occurrence (finish window %s): AMBIGUOUS TIMEOUT - neither success nor failure. "+
				"The slot was NOT modified, no mark-failed was issued and nothing was re-sent. "+
				"This halt does NOT cancel an already accepted remote job: the graph run may still be executing or may already have finished without staging, and QTRS has no cancel. "+
				"The Owner must verify what actually happened before using the recovery command.",
				detail.State, delivery.CompiledPermitFinishWindow, delivery.CompiledPermitFinishWindow)
			ev.RecoveryHint = l.recoveryCommand(occ, claim.LeaseOwner, claim.FenceToken,
				"ambiguous timeout after an accepted delivery; Owner-verified recovery only")
			l.emit(ev)
			return fmt.Errorf("%w: ambiguous timeout: occurrence %s still %s after %s",
				ErrHalt, base.Occurrence, detail.State, delivery.CompiledPermitFinishWindow)
		}
		// Bounded steps keep Stop responsive and keep a machine sleep from overshooting.
		if err := l.Waiter.Wait(ctx, clampWait(deadline.Sub(now))); err != nil {
			ev := base
			ev.Class = ClassStopped
			ev.SlotState = detail.State
			ev.Detail = "stop while awaiting a terminal outcome: no new work is initiated, and already-verified work finishes because there is no cancel"
			l.emit(ev)
			return nil
		}
	}
}

// classifyClaimError maps an authority refusal onto the correct class. Every branch
// here happens BEFORE any network call, so a refusal never leaks a request.
func (l *Loop) classifyClaimError(occ time.Time, err error) error {
	occStr := occ.UTC().Format(time.RFC3339)
	switch {
	case errors.Is(err, delivery.ErrSessionLifecycle):
		l.emit(Event{Class: ClassLifecycleDeny, Occurrence: occStr, Detail: err.Error()})
		return fmt.Errorf("%w: lifecycle deny, session disarmed, nothing sent: %v", ErrHalt, err)
	case errors.Is(err, delivery.ErrSessionNotArmed):
		l.emit(Event{Class: ClassNotArmed, Occurrence: occStr, Detail: err.Error()})
		return fmt.Errorf("%w: session not armed: %v", ErrHalt, err)
	case errors.Is(err, delivery.ErrClockRewind), errors.Is(err, delivery.ErrSkipLimit), errors.Is(err, delivery.ErrSessionCeiling):
		l.emit(Event{Class: ClassFailClosed, Occurrence: occStr, Detail: err.Error()})
		return fmt.Errorf("%w: %v", ErrHalt, err)
	case strings.Contains(err.Error(), "cross_boundary_active"):
		return l.haltCrossBoundary(occ, err)
	case strings.Contains(err.Error(), "occurrence refused: lateness_exceeded"),
		strings.Contains(err.Error(), "occurrence refused: not_due"):
		l.emit(Event{Class: ClassGap, Occurrence: occStr, Detail: err.Error() +
			" (the authority recorded the gap; no catch-up of older occurrences is possible and none is attempted)"})
		return nil
	default:
		l.emit(Event{Class: ClassFailClosed, Occurrence: occStr, Detail: err.Error()})
		return fmt.Errorf("%w: %v", ErrHalt, err)
	}
}

// haltCrossBoundary is the distinct, loud halt class: one stuck slot blocks EVERY later
// boundary for this workflow+asset, so the cadence is down until the Owner recovers it.
func (l *Loop) haltCrossBoundary(occ time.Time, cause error) error {
	ev := Event{Class: ClassCrossBoundaryHalt, Occurrence: occ.UTC().Format(time.RFC3339), Detail: cause.Error()}
	if m := crossBoundaryPattern.FindStringSubmatch(cause.Error()); m != nil {
		blocking, perr := time.Parse(time.RFC3339, m[3])
		owner := m[4]
		var fence int64
		state := ""
		reportID := ""
		if perr == nil {
			if detail, err := l.Port.Detail(blocking); err == nil && detail != nil {
				fence = detail.FenceToken
				state = detail.State
				reportID = detail.ReportID
				if owner == "" {
					owner = detail.LeaseOwner
				}
			}
			ev.RecoveryHint = l.recoveryCommand(blocking, owner, fence,
				"blocking slot from an earlier boundary; Owner must verify no collection is running")
		}
		ev.SlotState = state
		ev.ReportID = reportID
		ev.LeaseOwner = owner
		ev.FenceToken = fence
		ev.Detail = fmt.Sprintf("blocking_boundary=%s blocking_owner=%s: every later occurrence for workflow=%s asset=%s is refused until this slot is terminal. The scheduler never runs the recovery command.",
			m[3], owner, m[1], m[2])
	}
	l.emit(ev)
	return fmt.Errorf("%w: cross_boundary_active: %v", ErrHalt, cause)
}

// DeliveryPort is the production Port: it binds the real session store, slot ledger,
// permit store and lifecycle probe. Claim delegates to SessionStore.ClaimOccurrence, so
// the lifecycle guard, the lateness gate, the skip-missed gap records, the occurrence
// equality check, the ledger claim and the permit issue all keep their existing order
// and are not reimplemented here.
type DeliveryPort struct {
	Sessions   *delivery.SessionStore
	Ledger     *delivery.SlotLedger
	Permits    *delivery.PermitStore
	Probe      delivery.LifecycleProbe
	WorkflowID string
	Asset      string
	Lease      time.Duration
	NewOwner   func() (string, error)
}

// Claim performs the single authoritative claim for one occurrence.
func (p *DeliveryPort) Claim(occ time.Time) (*ClaimOutcome, error) {
	if p.Sessions == nil || p.Ledger == nil || p.Permits == nil || p.Probe == nil {
		return nil, errors.New("delivery port requires sessions, ledger, permits and probe")
	}
	newOwner := p.NewOwner
	if newOwner == nil {
		newOwner = func() (string, error) {
			id, err := delivery.NewULID()
			if err != nil {
				return "", err
			}
			return "inv-" + id, nil
		}
	}
	owner, err := newOwner()
	if err != nil {
		return nil, err
	}
	lease := p.Lease
	if lease <= 0 {
		lease = time.Minute
	}
	rec, check, err := p.Sessions.ClaimOccurrence(delivery.OccurrenceClaimOptions{
		Probe:      p.Probe,
		CallerUTC:  occ.UTC(),
		WorkflowID: p.WorkflowID,
		Asset:      p.Asset,
		Owner:      owner,
		Lease:      lease,
		Ledger:     p.Ledger,
		Permits:    p.Permits,
	})
	if err != nil {
		return nil, err
	}
	session, err := p.Sessions.Load()
	if err != nil {
		return nil, err
	}
	out := &ClaimOutcome{
		Occurrence:   rec.Key.BoundaryUTC.UTC(),
		ReportID:     rec.ReportID,
		LeaseOwner:   rec.LeaseOwner,
		FenceToken:   rec.FenceToken,
		SessionID:    session.SessionID,
		SessionEpoch: session.Epoch,
	}
	if check != nil && !check.Occurrence.IsZero() {
		out.Occurrence = check.Occurrence.UTC()
	}
	return out, nil
}

// Detail is a read-only ledger observation of one occurrence.
func (p *DeliveryPort) Detail(occ time.Time) (*SlotDetail, error) {
	rec, err := p.Ledger.Load(delivery.SlotKeyV2(p.WorkflowID, p.Asset, occ))
	if err != nil {
		return nil, err
	}
	return &SlotDetail{
		State:      rec.State,
		ReportID:   rec.ReportID,
		LeaseOwner: rec.LeaseOwner,
		FenceToken: rec.FenceToken,
		Terminal:   rec.CollectionTerminal,
	}, nil
}
