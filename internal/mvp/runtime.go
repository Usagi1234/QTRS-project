package mvp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// THE SINGLE-PROCESS RUNTIME (DMVP-01, DMVP-10).
//
// r1 had every part and no composition: nothing connected the feed to a
// snapshot, a snapshot to a decision, a decision to the engine, or the engine
// to recording, and nothing ever called the session-expiry, day-roll or
// reconciliation helpers. A set of parts that is never assembled cannot be said
// to work.
//
// The whole cycle runs in ONE goroutine, deliberately:
//
//   - the single position slot has exactly one writer, so there is no window in
//     which two decisions each see a free slot;
//   - a stop placement and an entry send cannot interleave;
//   - the gate that admits an entry is recomputed inside the same cycle that
//     submits it.
//
// The feed's own stream loop is the only other goroutine, and it only ever
// appends to its bar window.
//
// ACTIVATION IS OFF BY DEFAULT in every direction: the venue refuses mutations
// unless its two switches are on, the providers refuse unless enabled and
// keyed, and the interaction receiver is not served unless the policy enables
// it. A default-on switch is a decision someone else makes for the Owner.

// Runtime composes one Demo MVP session.
type Runtime struct {
	refresh func(context.Context) Prerequisites
	cfg     *Config
	feed    *Feed
	eng     *Engine
	ctl     *Controller
	run     *AIRunner
	quote   QuoteSource
	tf      time.Duration

	observe func(ctx context.Context) (mark, funding, oi MarketObservation)
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error

	// Cycles counts completed cycles, and Actions records what each cycle did,
	// so a run can be audited without re-reading the venue.
	Cycles  int
	Actions []string
}

// RuntimeOptions is everything the runtime is composed from. Every port is
// injected, so the same composition runs against the real venue and against
// loopback fixtures with no change in the code under test.
type RuntimeOptions struct {
	Config *Config
	// REST is the closed-bar source used for warmup and reconciliation.
	REST RESTBars
	// Observe supplies the real mark, funding and open-interest values.
	Observe func(ctx context.Context) (mark, funding, oi MarketObservation)
	// Registry resolves the configured adapter names.
	Registry Registry
	// Venue is the execution plane.
	Venue ExecutionVenue
	// Recorder is the durable recording port.
	Recorder Recorder
	// Quotes is the submission quote source.
	Quotes QuoteSource
	// Now and Sleep are injected so a test drives a deterministic clock.
	Now   func() time.Time
	Sleep func(context.Context, time.Duration) error
}

// NewRuntime composes the runtime. It performs no I/O.
func NewRuntime(o RuntimeOptions) (*Runtime, error) {
	if o.Config == nil {
		return nil, fmt.Errorf("%w: the runtime needs the policy", ErrConfigInvalid)
	}
	if o.REST == nil {
		return nil, ErrNoRESTSource
	}
	if o.Venue == nil || o.Recorder == nil {
		return nil, errors.New("mvp: the runtime needs a venue and a recorder")
	}
	if o.Quotes == nil {
		return nil, errors.New("mvp: the runtime needs a submission quote source")
	}
	now := o.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	sleep := o.Sleep
	if sleep == nil {
		sleep = sleepCtx
	}
	tf, err := TimeframeDuration(o.Config.Feed.Timeframe)
	if err != nil {
		return nil, err
	}
	feed, err := NewFeed(o.Config, tf, o.REST, now)
	if err != nil {
		return nil, err
	}
	eng, err := NewEngine(o.Config, o.Venue, o.Recorder, now)
	if err != nil {
		return nil, err
	}
	ctl, err := NewController(o.Config, eng, now)
	if err != nil {
		return nil, err
	}
	runner, err := NewAIRunner(o.Config, o.Registry, now)
	if err != nil {
		return nil, err
	}
	eng.stopPending = ctl.stopPending.Load
	runner.db, _ = o.Recorder.(*PGStore)
	if dv, ok := o.Venue.(*DemoVenue); ok && runner.db != nil {
		dv.event = func(ctx context.Context, id, kind, status string) {
			if err := runner.db.recordOrderEvent(ctx, eng.exposure.IntentID, id, kind, status, nil, nil, eng.now()); err != nil {
				eng.auditFailure(kind)
			}
		}
		dv.incomeRecorder = func(ctx context.Context, in IncomeRecord) error {
			return runner.db.RecordIncome(ctx, eng.accounting.SessionID, in)
		}
	}
	observe := o.Observe
	if observe == nil {
		observe = func(context.Context) (MarketObservation, MarketObservation, MarketObservation) {
			absent := MissingObservation("no auxiliary market-data source is wired")
			return absent, absent, absent
		}
	}
	return &Runtime{
		cfg: o.Config, feed: feed, eng: eng, ctl: ctl, run: runner, quote: o.Quotes, tf: tf,
		observe: observe, now: now, sleep: sleep,
	}, nil
}

// Engine exposes the engine, for a status report or a test.
func (r *Runtime) Engine() *Engine { return r.eng }

// Controller exposes the control surface.
func (r *Runtime) Controller() *Controller { return r.ctl }

// Feed exposes the feed.
func (r *Runtime) Feed() *Feed { return r.feed }

func (r *Runtime) act(f string, a ...any) {
	msg := fmt.Sprintf(f, a...)
	if len(r.Actions) < 512 {
		r.Actions = append(r.Actions, msg)
	}
}

// StepReport is what one cycle did.
type StepReport struct {
	AtUTC    time.Time    `json:"at_utc"`
	Snapshot Snapshot     `json:"snapshot"`
	Gate     Gate         `json:"gate"`
	Status   StatusReport `json:"status"`
	Action   string       `json:"action"`
	Detail   string       `json:"detail,omitempty"`
}

// Prepare performs the start-of-run work: a REST reconciliation of the bar
// window, and the account prerequisite reads.
func (r *Runtime) Prepare(ctx context.Context, prereq Prerequisites, health Health) error {
	restoreErr := r.restore(ctx)
	r.eng.SetPrerequisites(prereq)
	// A restart ALWAYS begins stopped. It never resumes trading on its own,
	// whatever the state was before the process died.
	health.ControlState = ControlStopped
	r.eng.SetHealth(health)
	// Exposure is reconciled even while stopped: a position that exists must be
	// managed whether or not new entries are admitted.
	if _, err := r.eng.Reconcile(ctx); err != nil {
		return err
	}
	if restoreErr != nil {
		r.eng.auditFailure("recovery")
		return restoreErr
	}
	if r.refresh != nil && r.eng.exposure.FilledBaseQty > 0 && !r.eng.exposure.Protection.Covers(r.eng.exposure.FilledBaseQty) {
		return nil
	}
	if err := r.feed.Reconcile(ctx); err != nil {
		return err
	}
	r.act("prepared: window reconciled, exchange read, control STOPPED")
	return nil
}

// Step runs ONE serialized decision cycle.
//
// The order is the safety property, and the protective branches come FIRST:
// maintenance, then the snapshot, then the emergency exit, then protection,
// then management, and only then a possible new entry.
func (r *Runtime) Step(ctx context.Context) (StepReport, error) {
	r.ctl.serial.Lock()
	defer r.ctl.serial.Unlock()
	r.Cycles++
	if r.refresh != nil && r.eng.health.ControlState == ControlStarted && r.eng.exposure.State == SlotFree && r.run.Due() {
		r.eng.SetPrerequisites(r.refresh(ctx))
	}
	at := r.now().UTC()
	rep := StepReport{AtUTC: at}

	// 1. Periodic maintenance that r1 shipped and never invoked.
	if _, err := r.ctl.RunMaintenance(ctx); err != nil {
		r.eng.Stop()
		r.act("maintenance reconciliation failed: %v", err)
		// A failed reconciliation blocks new entries through the gate; it does
		// not stop the cycle, because exposure still needs managing.
	}

	// 2. The bar window. The stream is the fast path, but a runtime that trusts
	//    the stream alone trades on whatever the stream last happened to
	//    deliver. Whenever the newest closed bar is older than one timeframe,
	//    the window is reconciled over REST before anything reads it.
	gate := r.eng.CurrentGate()
	rep.Gate = gate
	if gate.EmergencyExitRequired {
		rep.Action = "EMERGENCY_EXIT"
		rep.Detail = gate.EmergencyReason
		if ferr := r.eng.Flatten(ctx, gate.EmergencyReason, r.sleep); ferr != nil {
			rep.Detail += "; " + ferr.Error()
		}
		r.act("emergency exit: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	exp := r.eng.Exposure()

	// 6. Protection for exposure that has none. This is never gated on the AI,
	//    the database or the control state.
	if exp.FilledBaseQty > 0 && !exp.Protection.Covers(exp.FilledBaseQty) {
		rep.Action = "ENSURE_PROTECTION"
		perr := r.eng.EnsureProtection(ctx, r.eng.PersistedIntent())
		switch {
		case perr == nil:
			rep.Detail = "protection is confirmed by an exchange read"
		case r.terminalProtectionFailure(perr):
			// A refusal that can never succeed on a retry is not something to
			// wait out: waiting only lengthens the unprotected window. The
			// configured bound is an upper limit, not a required delay.
			rep.Detail = fmt.Sprintf("protection was refused and cannot be retried (%v); flattening now", perr)
			if ferr := r.eng.Flatten(ctx, rep.Detail, r.sleep); ferr != nil {
				rep.Detail += "; " + ferr.Error()
			}
		default:
			rep.Detail = perr.Error()
		}
		r.act("protection pass: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	// 7. Management of existing exposure, through the same budgeted runner as
	//    the entry path.
	db := r.run.db
	if db != nil {
		if v, ok := r.eng.venue.(*DemoVenue); ok && r.eng.accounting.SessionID != "" {
			if err := v.recordTrades(ctx, db, r.eng.accounting.SessionID, r.eng.accounting.SessionStartUTC); err != nil {
				r.eng.auditFailure("fills")
			}
		}
	}
	if r.windowStale(at) {
		if err := r.feed.Reconcile(ctx); err != nil {
			r.act("window reconciliation failed: %v", err)
		}
	}

	// 3. The snapshot, from the feed's window and the REAL auxiliary values.
	mark, funding, oi := r.observe(ctx)
	snap, err := BuildSnapshotWithObservations(r.cfg, r.cfg.Account.Symbol, r.tf, r.feed.Bars(), at,
		funding, oi, mark)
	if err != nil {
		return rep, err
	}
	rep.Snapshot = snap
	r.eng.SetSnapshot(snap)

	// 4. Health from the actual state of each dependency.
	h := r.eng.Health()
	usable, why := r.feed.Usable()
	h.FeedUsable = usable && snap.Readiness.ReadyForNewEntry
	if r.refresh != nil {
		r.feed.mu.Lock()
		h.FeedUsable = h.FeedUsable && r.feed.online
		r.feed.mu.Unlock()
	}
	if db != nil && db.RecordSnapshot(ctx, snap) != nil {
		r.eng.auditFailure("snapshot")
		h.DatabaseAvailable = false
	}
	r.eng.SetHealth(h)
	if !usable {
		r.act("feed not usable: %s", strings.Join(why, "; "))
	}

	gate = r.eng.CurrentGate()
	rep.Gate = gate

	// 5. THE DETERMINISTIC EMERGENCY EXIT, before anything else can run. It
	//    consults no model and no database.
	if exp.FilledBaseQty > 0 {
		rep.Action = "MANAGE"
		mb, berr := BriefForPosition(r.cfg, snap, exp, at)
		if berr != nil {
			rep.Detail = berr.Error()
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
		mb.Context = NewAIRequest(PurposeManagement, snap, r.eng.Accounting().SessionID, exp.PositionID,
			at, *r.cfg.AI.MaxStaleness)
		acc := r.eng.Accounting()
		p, merr := r.run.ManageDecisionNow(ctx, &acc, mb.Context, mb)
		r.eng.SetAccounting(acc)
		if db != nil && (r.run.auditFailed || (merr == nil && db.RecordManageDecision(ctx, acc.SessionID, p) != nil)) {
			r.eng.auditFailure("management")
		}
		if merr == nil && p.Action == ActionClose {
			prev := r.eng.exposure
			if _, err := r.eng.Reconcile(ctx); err != nil || prev.PositionID != r.eng.exposure.PositionID || prev.Side != r.eng.exposure.Side || prev.FilledBaseQty != r.eng.exposure.FilledBaseQty {
				merr = ErrReconcileRequired
			}
		}
		if merr == nil {
			merr = p.BindsTo(mb.Context, r.now())
		}
		switch {
		case merr != nil:
			// An unusable management answer means HOLD, with the position still
			// protected. It can never prevent the protective path above.
			rep.Detail = fmt.Sprintf("management unavailable, holding a protected position: %v", merr)
		case p.Action == ActionClose:
			rep.Detail = "the management decision was CLOSE"
			if xerr := r.eng.ExitPosition(ctx, rep.Detail, r.sleep); xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
		default:
			rep.Detail = "the management decision was HOLD"
		}
		r.act("manage: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	// 8. A NEW ENTRY, last, and only when everything above had nothing to do.
	if !gate.NewEntryAllowed {
		rep.Action = "NO_ENTRY"
		rep.Detail = strings.Join(gate.EntryBlockers, "; ")
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	if !r.run.Due() {
		rep.Action = "NO_ENTRY"
		rep.Detail = "the proposal cadence has not elapsed"
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	brief := BriefFor(r.cfg, snap)
	brief.Context = NewAIRequest(PurposeEntryProposal, snap, r.eng.Accounting().SessionID, "", at,
		*r.cfg.AI.MaxStaleness)
	acc := r.eng.Accounting()
	dec := r.run.EntryDecisionNow(ctx, &acc, brief)
	r.eng.SetAccounting(acc)
	if db != nil && (r.run.auditFailed || db.RecordEntryDecision(ctx, acc.SessionID, snap, dec) != nil) {
		r.eng.auditFailure("entry decision")
		dec.Blocked = true
		dec.BlockedReason = "decision audit unavailable"
	}
	if dec.Blocked || dec.Action == ActionNoTrade {
		rep.Action = "NO_ENTRY"
		rep.Detail = orUnknown(dec.BlockedReason)
		if !dec.Blocked {
			rep.Detail = "the decision was NO_TRADE"
		}
		r.act("no entry: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	// The quote and the filters are read NOW, for this submission.
	if r.refresh != nil {
		r.eng.SetPrerequisites(r.refresh(ctx))
		if _, err := r.eng.Reconcile(ctx); err != nil || !r.eng.CurrentGate().NewEntryAllowed {
			rep.Action = "NO_ENTRY"
			rep.Detail = "submission reconciliation blocked"
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
	}
	q, qerr := r.quote.Quote(ctx, snap.LastClose)
	if qerr != nil {
		rep.Action = "NO_ENTRY"
		rep.Detail = qerr.Error()
		r.act("no entry: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	now := r.now().UTC()
	if r.ctl.stopPending.Load() || dec.Proposer == nil || dec.Proposer.Expired(now) || (dec.Checker != nil && dec.Checker.Expired(now)) {
		rep.Action = "NO_ENTRY"
		rep.Detail = "decision expired"
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	plan, perr := PlanSubmission(r.cfg, dec.Action, q, now)
	if perr != nil {
		rep.Action = "NO_ENTRY"
		rep.Detail = perr.Error()
		r.act("no entry: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	sessionID := r.eng.Accounting().SessionID
	deadline := snap.LastClosedCloseUTC.Add(*r.cfg.Risk.MaxDataAge)
	for _, t := range []time.Time{at.Add(*r.cfg.AI.MaxStaleness), q.AsOfUTC.Add(*r.cfg.Risk.MaxDataAge), acc.SessionStartUTC.Add(*r.cfg.Risk.MaxSessionDuration), at.Truncate(24 * time.Hour).Add(24 * time.Hour)} {
		if t.Before(deadline) {
			deadline = t
		}
	}
	in := Intent{ValidUntil: deadline,
		IntentID:      fmt.Sprintf("intent-%s-%d", orUnknown(sessionID), at.UnixNano()),
		ClientOrderID: fmt.Sprintf("qtrs-%s-%d", strings.ToLower(string(plan.Side)), at.UnixNano()),
		SessionID:     sessionID, Symbol: r.cfg.Account.Symbol,
		DecisionNote: fmt.Sprintf("%s by %s, checked by %s, snapshot %s", dec.Action,
			orUnknown(adapterOf(dec.Proposer)), orUnknown(adapterOf(dec.Checker)), snap.SnapshotID),
	}
	rep.Action = "OPEN_ENTRY"
	if oerr := r.eng.OpenEntry(ctx, plan, gate, in); oerr != nil {
		rep.Detail = oerr.Error()
		r.act("entry refused or uncertain: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	// Protection follows the entry IMMEDIATELY, in the same cycle: a filled
	// position that waits for the next cycle is an unprotected position.
	if perr := r.eng.EnsureProtection(ctx, in); perr != nil {
		rep.Detail = fmt.Sprintf("entry filled but protection is not confirmed: %v", perr)
		if r.terminalProtectionFailure(perr) {
			rep.Detail += "; the refusal is terminal, so the position is flattened now"
			if ferr := r.eng.Flatten(ctx, rep.Detail, r.sleep); ferr != nil {
				rep.Detail += "; " + ferr.Error()
			}
		}
		r.act("%s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	rep.Detail = fmt.Sprintf("%s %s filled and protected", plan.Side, plan.QtyExact)
	r.act("entry: %s", rep.Detail)
	rep.Status = r.ctl.Status(ctx)
	return rep, nil
}

// terminalProtectionFailure reports whether a protection failure is definitively
// final. Only a TYPED terminal venue rejection, or a plan that cannot produce a
// stop at all, qualifies: an opaque error, a timeout or an unknown outcome is
// NOT terminal and must be retried within the configured bound.
// windowStale reports whether the newest closed bar is older than one
// timeframe, which is the condition for a REST re-read.
func (r *Runtime) windowStale(at time.Time) bool {
	bars := r.feed.Bars()
	if len(bars) == 0 {
		return true
	}
	return at.Sub(bars[len(bars)-1].CloseTimeExclusive) > r.tf
}

func (r *Runtime) terminalProtectionFailure(err error) bool {
	var rej *VenueRejection
	if errors.As(err, &rej) {
		return rej.Terminal
	}
	return errors.Is(err, ErrNoStopPlanned)
}

func adapterOf(p *EntryProposal) string {
	if p == nil {
		return ""
	}
	return p.Adapter
}

// Run drives the stream and the decision cycle until the context ends.
//
// The stream runs in its own goroutine and only appends bars; every decision,
// every send and every state change happens in THIS goroutine, one cycle at a
// time.
func (r *Runtime) Run(ctx context.Context, dial StreamDialer, interval time.Duration) error {
	if interval <= 0 {
		interval = 15 * time.Second
	}
	if dial != nil {
		streamCtx, cancel := context.WithCancel(ctx)
		done := make(chan struct{})
		defer func() { cancel(); <-done }()
		go func() {
			defer close(done)
			// The feed's own loop reconnects with bounded backoff and reconciles
			// against REST on every reconnect.
			_ = r.feed.Run(streamCtx, dial, r.sleep)
		}()
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if _, err := r.Step(ctx); err != nil {
			r.act("cycle failed: %v", err)
		}
		if err := r.sleep(ctx, interval); err != nil {
			return err
		}
	}
}
