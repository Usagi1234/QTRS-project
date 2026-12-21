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
	// capital supplies the FRESH affordability inputs of one admission (§7.3):
	// the account balance, the verified leverage, the account-wide inventory,
	// the funding schedule and the reserved exposure. It is nil in a
	// composition with no account plane wired, and a nil hook REFUSES the
	// entry: nothing is ever sized from assumed capital.
	capital func(context.Context) (AdmissionCapital, error)
	// episode is the restored position-episode anchor and its settlement
	// evidence. The anchor is written ONCE per episode, at the first proven
	// fill, and is never re-anchored by a restart: a restart that cannot
	// restore it leaves Known false, which refuses new entries while the
	// protective path keeps managing the verified exposure.
	episode                 EpisodeAnchor
	episodeSettlements      int
	episodeSettlementsKnown bool
	episodeNote             string
	schedule                func(context.Context, time.Time, time.Duration) FundingSchedule
	episodeSchedule         []time.Time
	episodeClient           string
	fundingExit             bool
	identityBlocked         bool
	// episodeSession, episodeOpenedUTC and episodeVenueOrder identify the
	// episode's own fill rows for the anchoring read.
	episodeSession    string
	episodeOpenedUTC  time.Time
	episodeVenueOrder int64
	cfg               *Config
	feed              *Feed
	eng               *Engine
	ctl               *Controller
	run               *AIRunner
	quote             QuoteSource
	tf                time.Duration

	observe func(ctx context.Context) (mark, funding, oi MarketObservation)
	now     func() time.Time
	sleep   func(context.Context, time.Duration) error

	// safetyBound is how long protective work may continue after the
	// process context ended (R3-01).
	safetyBound time.Duration

	// Cycles counts completed cycles, and Actions records what each cycle did,
	// so a run can be audited without re-reading the venue.
	Cycles  int
	Actions []string
}

// DefaultShutdownSafetyBound bounds the protective work that continues after
// the process context ends: finishing a cycle's protection and the final
// shutdown safety pass each get at most this long.
const DefaultShutdownSafetyBound = 15 * time.Second

// ErrShutdownExposureUnresolved is the result of a shutdown that could not
// prove the exposure it leaves behind is covered: an uncovered or ambiguous
// position, or an exchange that could not be read. It is NEVER a clean exit.
var ErrShutdownExposureUnresolved = errors.New(
	"mvp: shutdown could not prove the remaining exposure is protected; restart and reconcile before anything else")

// safeContext derives the context for PROTECTIVE work from a cycle context.
// It is not cancelled when the cycle context is; once that ends it allows at
// most safetyBound more. In normal operation nothing changes: the protective
// path keeps its own retry bounds.
func (r *Runtime) safeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	bound := r.safetyBound
	if bound <= 0 {
		bound = DefaultShutdownSafetyBound
	}
	safe, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.AfterFunc(bound, cancel)
		context.AfterFunc(safe, func() { t.Stop() })
	})
	return safe, func() { stop(); cancel() }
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
	eng.stopPending = ctl.entryBlocked
	eng.entryBlockReason = ctl.entryBlockReason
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
		observe: observe, now: now, sleep: sleep, safetyBound: DefaultShutdownSafetyBound,
	}, nil
}

// admissionCapital reads the affordability inputs of THIS admission and
// overlays the run-owned episode state on them.
//
// The read is fresh: it is performed in the submission cycle, not cached from
// start-up. A missing hook, a failed read, or an episode whose anchor could not
// be restored refuses the entry, because an unaffordable or untimeable size can
// never be computed from an assumption.
func (r *Runtime) admissionCapital(ctx context.Context) (AdmissionCapital, error) {
	if r.identityBlocked {
		return AdmissionCapital{}, ErrConfigInvalid
	}
	if r.run.db != nil && r.episode.Active {
		return AdmissionCapital{}, errors.New("unresolved position episode")
	}
	if r.capital == nil {
		return AdmissionCapital{}, errors.New(
			"mvp: no account read is wired for the admission capital, so no entry is admitted; " +
				"sizing is never computed from assumed capital")
	}
	in, err := r.capital(ctx)
	if err != nil {
		return AdmissionCapital{}, err
	}
	in.Episode = r.episode
	// An entry is only ever admitted with the slot free, so the settlements of
	// the episode being opened are zero and that is evidenced by construction.
	// The restored counters are carried only while an episode is actually open.
	if r.episode.Active {
		in.Funding.SettledSoFar = r.episodeSettlements
		in.Funding.SettledEvidenceKnown = in.Funding.SettledEvidenceKnown && r.episodeSettlementsKnown
	} else {
		in.Funding.SettledSoFar = 0
	}
	return in, nil
}

// syncEpisode keeps the run-owned episode in step with the VERIFIED exposure.
//
// It only ever does three things, and none of them touches the venue:
//
//   - an open, unanchored episode is anchored on its earliest PROVEN fill row,
//     once, from the recorded identity of that row;
//   - an open episode whose exposure is verifiably flat is closed, so the next
//     entry starts its own clock and can never inherit this one;
//   - a write that fails is reported as an audit failure and retried on the
//     next cycle, with the episode left open, which is the safe state.
func (r *Runtime) syncEpisode(ctx context.Context, exp Exposure, at time.Time) {
	db := r.run.db
	if db == nil || !r.episode.Active || r.episode.EpisodeID == "" {
		return
	}
	if exp.FilledBaseQty > 0 || exp.State == SlotAmbiguous {
		if !r.episode.FirstProvenFillUTC.IsZero() {
			return
		}
		if r.episodeVenueOrder == 0 && r.episodeClient != "" {
			if lk, ok := r.eng.venue.(VenueOrderLookup); ok {
				if row, found, e := lk.OrderByClientID(ctx, r.episodeClient); e == nil && found && row.ClientOrderID == r.episodeClient && row.OrderID > 0 {
					r.episodeVenueOrder = row.OrderID
				}
			}
		}
		fill, anchored, err := db.AnchorEpisodeFromFills(ctx, r.episode.EpisodeID, r.episodeSession,
			r.episodeVenueOrder, r.episodeOpenedUTC)
		switch {
		case err != nil:
			r.eng.auditFailure("episode-anchor")
			r.act("the episode anchor could not be written: %v", err)
		case anchored:
			r.episode.FirstProvenFillUTC = fill
			r.episode.Known = r.episodeSettlementsKnown
			r.act("episode %s anchored on the proven fill at %s", r.episode.EpisodeID,
				fill.Format(time.RFC3339))
		}
		return
	}
	if exp.State != SlotFree || r.eng.readIncomplete {
		return
	}
	if err := db.CloseEpisode(ctx, r.episode.EpisodeID, at, "exposure verified flat"); err != nil {
		r.eng.auditFailure("episode-close")
		r.act("the episode %s could not be closed: %v", r.episode.EpisodeID, err)
		return
	}
	r.act("episode %s closed: the exposure is verified flat", r.episode.EpisodeID)
	r.episode = EpisodeAnchor{Active: false, Known: true}
	r.episodeSettlements, r.episodeSettlementsKnown = 0, true
	r.episodeSession, r.episodeOpenedUTC, r.episodeVenueOrder = "", time.Time{}, 0
}

// openEpisode records the NEW episode of an accepted entry. The clock of the
// episode is not started here: it starts at the first proven fill.
func (r *Runtime) openEpisode(ctx context.Context, in Intent, at time.Time, funding FundingSchedule) {
	db := r.run.db
	id := "episode-" + in.IntentID
	// The PG intent statement has already created the episode before send.
	if saved := r.eng.PersistedIntent(); saved.IntentID == in.IntentID && !saved.CreatedUTC.IsZero() {
		at = saved.CreatedUTC
	}
	r.episode = EpisodeAnchor{Active: true, Known: false, EpisodeID: id, Symbol: in.Symbol}
	r.episodeSettlements, r.episodeSettlementsKnown = 0, true
	r.episodeSession, r.episodeOpenedUTC, r.episodeVenueOrder = in.SessionID, at, 0
	r.episodeClient = in.ClientOrderID
	r.episodeSchedule = append([]time.Time(nil), funding.NextSettlementsUTC...)
	r.fundingExit = false
	if db != nil {
		receipt := funding.ReceiptUTC
		if receipt.IsZero() {
			receipt = at
		} // in-memory simulation clock
		if err := db.RecordEpisodeSettlements(ctx, id, 0, true, r.episodeSchedule, receipt); err != nil {
			r.eng.auditFailure("funding-record")
			r.episodeSettlementsKnown = false
		}
	}
}

// closeoutDue reports whether the planned closeout window of the OPEN episode
// has opened.
//
// This is the deterministic deadline of §7.6, and it is the LATEST planned
// closeout, never a required hold: the management path may propose CLOSE at any
// earlier cycle. An episode whose anchor cannot be timed is NOT closed on a
// guess here — it stays protected, and the same unknown anchor refuses every
// new entry through the admission.
func (r *Runtime) closeoutDue(now time.Time) (bool, string) {
	if r.cfg == nil || r.cfg.Risk == nil || r.cfg.Risk.Capital == nil || !r.episode.Active {
		return false, ""
	}
	if r.fundingExit {
		return true, "funding schedule exceeds the approved count or is unknown"
	}
	anchor := r.episode
	anchor.Known = !anchor.FirstProvenFillUTC.IsZero()
	w, err := HoldingWindowFor(r.cfg, anchor, now)
	if err != nil || !w.CloseoutDue(now) {
		return false, ""
	}
	return true, fmt.Sprintf(
		"the planned closeout window of episode %s opened at %s, ahead of the holding deadline %s",
		orUnknown(r.episode.EpisodeID), w.CloseoutStartUTC.Format(time.RFC3339),
		w.HoldingDeadlineUTC.Format(time.RFC3339))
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
	r.identityBlocked = errors.Is(restoreErr, ErrConfigInvalid) || (restoreErr != nil && r.run.db != nil && r.eng.persistedIntent.ClientOrderID == "")
	r.eng.identityBlocked = r.identityBlocked
	if r.identityBlocked {
		r.act("recovery identity unresolved: no entries, handover required: %v", restoreErr)
	}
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
	// R3-01: protective work in this cycle is NOT abandoned when the process
	// context ends mid-cycle. Only the AI calls and the entry send use ctx.
	safe, cancelSafe := r.safeContext(ctx)
	defer cancelSafe()

	r.Cycles++
	if r.refresh != nil && r.eng.health.ControlState == ControlStarted && r.eng.exposure.State == SlotFree && r.run.Due() {
		r.eng.SetPrerequisites(r.refresh(ctx))
	}
	at := r.now().UTC()
	rep := StepReport{AtUTC: at}

	// 1. Periodic maintenance that r1 shipped and never invoked.
	if _, err := r.ctl.RunMaintenance(safe); err != nil {
		r.eng.Stop()
		r.act("maintenance reconciliation failed: %v", err)
		// A failed reconciliation blocks new entries through the gate; it does
		// not stop the cycle, because exposure still needs managing.
	}

	if r.identityBlocked && !r.eng.verifiedRecoveryOwner(safe) {
		r.eng.Stop()
		rep.Action = "HANDOVER"
		rep.Detail = "unresolved identity: no verified own XAU exposure to manage"
		rep.Gate = r.eng.CurrentGate()
		r.act("%s", rep.Detail)
		return rep, nil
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
		if ferr := r.eng.Flatten(safe, gate.EmergencyReason, r.sleep); ferr != nil {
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
		perr := r.eng.EnsureProtection(safe, r.eng.PersistedIntent())
		switch {
		case perr == nil:
			rep.Detail = "protection is confirmed by an exchange read"
		case r.terminalProtectionFailure(perr):
			// A refusal that can never succeed on a retry is not something to
			// wait out: waiting only lengthens the unprotected window. The
			// configured bound is an upper limit, not a required delay.
			rep.Detail = fmt.Sprintf("protection was refused and cannot be retried (%v); flattening now", perr)
			if ferr := r.eng.Flatten(safe, rep.Detail, r.sleep); ferr != nil {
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
	// The episode anchor is taken from the fill rows the step above has just
	// recorded, and an episode whose exposure is verifiably flat is closed, so
	// the next entry can never inherit this holding clock.
	r.syncEpisode(ctx, exp, at)
	if exp.FilledBaseQty > 0 {
		r.refreshFunding(ctx, at)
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
		// THE DETERMINISTIC CLOSEOUT. It runs BEFORE the model is consulted,
		// consults nothing but the episode anchor and the clock, and bounds the
		// holding and funding exposure the admission sized the position for.
		// The AI can still close earlier, in the branch below.
		if due, reason := r.closeoutDue(at); due {
			rep.Detail = reason
			if xerr := r.eng.ExitPosition(safe, reason, r.sleep); xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
			r.act("closeout: %s", rep.Detail)
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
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
			if _, err := r.eng.Reconcile(safe); err != nil || prev.PositionID != r.eng.exposure.PositionID || prev.Side != r.eng.exposure.Side || prev.FilledBaseQty != r.eng.exposure.FilledBaseQty {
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
			if xerr := r.eng.ExitPosition(safe, rep.Detail, r.sleep); xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
		default:
			rep.Detail = "the management decision was HOLD"
		}
		r.act("manage: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	// 7b. THE EXT-001 PREFLIGHT STAGE. Its whole purpose is to prove that the
	//     REAL paid providers answer under the declared framing while a trade
	//     is impossible, so it must run BEFORE admission is consulted: in this
	//     stage admission is deliberately closed, which is exactly why the
	//     entry path could never reach a provider (R2-R3-02). Trading stays
	//     impossible here by construction — this branch returns without
	//     planning anything, and the book refuses a placement in the preflight
	//     stage even if something else tried.
	if t := r.ctl.trial; t != nil && t.preflightDue() {
		rep.Action = "PREFLIGHT"
		var detail []string
		// EXT-R3-04: every paid preflight call goes through the ORDINARY
		// accounted, audited and validated per-call path, exactly as a real
		// decision would, while admission stays closed. A failed or
		// usage-unknown call is accounted and recorded too.
		//
		// That ordinary path binds every answer to a REAL session and snapshot,
		// so the preflight opens its own declared session for exactly these
		// calls and closes it again. The session admits nothing: the book
		// refuses a placement in this stage and this branch returns without
		// planning anything.
		acc := r.eng.Accounting()
		opened := ""
		if strings.TrimSpace(acc.SessionID) == "" {
			opened = fmt.Sprintf("demo-preflight-%d", r.now().UnixNano())
			if db != nil {
				if err := db.OpenSession(ctx, opened, r.now(), trialVersion); err != nil {
					r.eng.auditFailure("preflight session")
					rep.Detail = "EXT-001 preflight: the call recording is unavailable, so no paid call " +
						"was made"
					r.act("%s", rep.Detail)
					rep.Status = r.ctl.Status(ctx)
					return rep, nil
				}
			}
			acc.SessionID = opened
			acc.SessionStartUTC = r.now().UTC()
		}
		brief := BriefFor(r.cfg, snap)
		brief.Context = NewAIRequest(PurposeEntryProposal, snap, acc.SessionID, "", at,
			*r.cfg.AI.MaxStaleness)
		for i, a := range []Adapter{r.run.proposer, r.run.checker} {
			if a == nil {
				continue
			}
			req := brief.Context
			if i > 0 {
				req.Purpose = PurposeEntryCheck
				req.RequestID += "-check"
			}
			auditBefore := r.run.auditFailed
			_, raw, err := r.run.PreflightCall(ctx, &acc, a, req, brief)
			switch {
			case err != nil:
				detail = append(detail, fmt.Sprintf("%s unavailable: %v", a.Name(), err))
			default:
				detail = append(detail, fmt.Sprintf("%s answered %s with %d tokens", a.Name(),
					orUnknown(raw.Action), raw.TokensUsed))
				// EXT-R4-03: the AI stage is admitted only by a PERSISTED,
				// per-provider preflight PASS, and a pass is recorded only when
				// every declared property of this one call held: the strict
				// schema and the context binding (err == nil covers
				// ValidateEntry and BindsTo), the declared framing and the
				// reported usage (the provider path refuses the call
				// otherwise), and the accounting record of the call itself.
				// The spend is already charged above either way; a call that
				// misses any of them leaves its cost in the book and no pass.
				switch {
				case auditBefore || r.run.auditFailed:
					detail = append(detail, fmt.Sprintf(
						"%s answer is not an admission proof: its call was not recorded", a.Name()))
				case !raw.UsageReported || raw.TokensUsed <= 0:
					detail = append(detail, fmt.Sprintf(
						"%s answer is not an admission proof: its usage is UNKNOWN", a.Name()))
				default:
					if perr := t.preflightPass(a.Name()); perr != nil {
						detail = append(detail, fmt.Sprintf(
							"%s preflight pass could not be recorded: %v", a.Name(), perr))
					}
				}
			}
		}
		if opened != "" {
			// The preflight session ends here, flat and with no handover: it
			// held no exposure and could hold none.
			if db != nil && db.CloseSession(ctx, opened, r.now(), true, false) != nil {
				r.eng.auditFailure("preflight session close")
			}
			acc.SessionID, acc.SessionStartUTC = "", time.Time{}
		}
		r.eng.SetAccounting(acc)
		if r.run.auditFailed {
			r.eng.auditFailure("preflight")
		}
		rep.Detail = "EXT-001 preflight: " + strings.Join(detail, "; ")
		r.act("%s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	// 8. A NEW ENTRY, last, and only when everything above had nothing to do.
	if r.ctl.trial != nil && !r.ctl.trial.admit() {
		rep.Action = "NO_ENTRY"
		rep.Detail = "EXT-001 admission closed"
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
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
	if r.ctl.entryBlocked() || ctx.Err() != nil || dec.Proposer == nil || dec.Proposer.Expired(now) || (dec.Checker != nil && dec.Checker.Expired(now)) {
		rep.Action = "NO_ENTRY"
		rep.Detail = "decision expired"
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	capital, cerr := r.admissionCapital(ctx)
	if cerr != nil {
		rep.Action = "NO_ENTRY"
		rep.Detail = cerr.Error()
		r.act("no entry: %s", rep.Detail)
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	now = r.now().UTC()
	plan, perr := PlanSubmission(r.cfg, dec.Action, q, capital, now)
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
		if r.eng.Exposure().State == SlotFree && r.run.db != nil {
			// A post-commit refusal can leave an intent even without a wire
			// attempt. Stop admission until recovery resolves the exact identity.
			if exists, e := r.run.db.IntentExists(safe, in.IntentID); e != nil || exists {
				r.eng.Stop()
				r.eng.auditFailure("entry outcome requires recovery")
				r.episode = EpisodeAnchor{Active: true, Known: false, Symbol: in.Symbol}
			}
		}
		if r.eng.Exposure().State != SlotFree {
			// An UNKNOWN acknowledgement leaves exposure that may exist. It
			// gets its own episode, so its holding window is bounded and the
			// next entry is refused until it is resolved.
			r.openEpisode(ctx, in, at, capital.Funding)
		}
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	r.openEpisode(ctx, in, at, capital.Funding)
	// Protection follows the entry IMMEDIATELY, in the same cycle: a filled
	// position that waits for the next cycle is an unprotected position.
	if perr := r.eng.EnsureProtection(safe, in); perr != nil {
		rep.Detail = fmt.Sprintf("entry filled but protection is not confirmed: %v", perr)
		if r.terminalProtectionFailure(perr) || r.ctl.trial != nil && r.cfg.Risk.FlattenPolicy.OnUnprotected == FlattenImmediately {
			rep.Detail += "; attempting immediate flatten"
			if ferr := r.eng.Flatten(safe, rep.Detail, r.sleep); ferr != nil {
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
	// r5 (R4-01): the service's admission signal closes entries the instant
	// shutdown BEGINS, even while the loop's own context stays alive so the
	// in-flight cycle can finish protecting during the listener drain.
	r.ctl.bindAdmission(ctx)
	// The instant the context ends, entries are refused at every gate and
	// before every send, whatever a /stop handler later resets (R3-01).
	stopFlag := context.AfterFunc(ctx, func() { r.ctl.shuttingDown.Store(true) })
	defer stopFlag()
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
		if ctx.Err() != nil {
			return r.shutdownSafety(ctx)
		}
		if _, err := r.Step(ctx); err != nil {
			r.act("cycle failed: %v", err)
		}
		// EXT-001: the stage ends ITSELF — on the approved window, on the
		// closed package or on a budget that reached its declared close-out
		// margin — instead of waiting for an operator to notice. Returning here
		// runs the ordinary shutdown safety pass and then lets the service end
		// cleanly, with the close-out budget still unspent.
		if t := r.ctl.trial; t != nil {
			if done, why := t.terminal(); done {
				r.act("EXT-001 stage terminal: %s; closing out", why)
				return r.shutdownSafety(ctx)
			}
		}
		if ctx.Err() != nil || r.sleep(ctx, interval) != nil {
			return r.shutdownSafety(ctx)
		}
	}
}

// workingEntries counts resting non-reducing orders: ones that can still OPEN
// exposure.
func workingEntries(r Reconciliation) int {
	n := 0
	for _, o := range append(append([]VenueOrder{}, r.EntryOrders...), r.Orphans...) {
		if !o.ReduceOnly && !o.ClosePosition && activeOrderStatus(o.Status) {
			n++
		}
	}
	return n
}

// shutdownSafety is the final, bounded pass after the process context ended
// (R3-01). r3 returned "cancelled" — a clean exit — while a fill acknowledged
// during shutdown had no stop. This pass, under the serial lock:
//
//  1. blocks entries and reads the exchange;
//  2. resolves an ambiguous entry from the exchange where it can;
//  3. cancels any still-working entry order, so nothing can fill unmanaged;
//  4. protects a filled, uncovered position, and flattens it when the
//     protection refusal is terminal.
//
// It returns ctx.Err() (a clean stop) only when the exchange read proves the
// exposure left behind is flat or covered by a hard stop; otherwise it returns
// ErrShutdownExposureUnresolved. It never opens anything.
func (r *Runtime) shutdownSafety(ctx context.Context) error {
	r.ctl.shuttingDown.Store(true)
	r.ctl.serial.Lock()
	defer r.ctl.serial.Unlock()
	bound := r.safetyBound
	if bound <= 0 {
		bound = DefaultShutdownSafetyBound
	}
	safe, cancel := context.WithTimeout(context.WithoutCancel(ctx), bound)
	defer cancel()
	r.eng.Stop()
	unresolved := func(why string, a ...any) error {
		msg := fmt.Sprintf(why, a...)
		r.act("shutdown safety: %s", msg)
		return fmt.Errorf("%w: %s", ErrShutdownExposureUnresolved, msg)
	}
	rec, err := r.eng.Reconcile(safe)
	if err != nil {
		return unresolved("the exchange could not be read: %v", err)
	}
	if r.identityBlocked && !r.eng.verifiedRecoveryOwner(safe) {
		return unresolved("unverified recovery identity")
	}
	if r.eng.exposure.State == SlotAmbiguous {
		_, _ = r.eng.ResolveUnknownEntry(safe, r.eng.exposure.ClientID)
		if rec, err = r.eng.Reconcile(safe); err != nil {
			return unresolved("the exchange could not be re-read: %v", err)
		}
	}
	if workingEntries(rec) > 0 {
		if cerr := r.eng.cancelWorkingEntries(safe); cerr != nil {
			r.act("shutdown safety: working entry orders: %v", cerr)
		}
	}
	exp := r.eng.Exposure()
	if exp.FilledBaseQty > 0 && !exp.Protection.Covers(exp.FilledBaseQty) {
		perr := r.eng.EnsureProtection(safe, r.eng.PersistedIntent())
		if perr != nil && r.terminalProtectionFailure(perr) {
			if ferr := r.eng.Flatten(safe, "shutdown: protection refused terminally", r.sleep); ferr != nil {
				r.act("shutdown safety: flatten: %v", ferr)
			}
		}
	}
	final, err := r.eng.Reconcile(safe)
	if err != nil {
		return unresolved("the final exchange read failed: %v", err)
	}
	exp = r.eng.Exposure()
	switch {
	case exp.State == SlotAmbiguous:
		return unresolved("the entry outcome is still unknown")
	case exp.FilledBaseQty > 0 && !exp.Protection.Covers(exp.FilledBaseQty):
		return unresolved("%.8f filled, %.8f covered by a hard stop", exp.FilledBaseQty, exp.Protection.CoveredBaseQty)
	case workingEntries(final) > 0:
		return unresolved("%d working entry order(s) could not be cancelled", workingEntries(final))
	}
	r.act("shutdown safety: exposure %.8f, covered %.8f; clean stop", exp.FilledBaseQty, exp.Protection.CoveredBaseQty)
	return ctx.Err()
}

// Count observed settlement instants separately from future projections.
// Never infer a zero count from an empty income response.
func (r *Runtime) refreshFunding(ctx context.Context, at time.Time) {
	ep := r.episode
	if !ep.Active || ep.FirstProvenFillUTC.IsZero() || r.schedule == nil || r.run.db == nil {
		return
	}
	p := r.cfg.Risk.Capital
	end := ep.FirstProvenFillUTC.Add(*p.MaxHoldingDuration)
	if !at.Before(end.Add(-*p.CloseoutLead)) {
		return
	}
	s := r.schedule(ctx, at, end.Sub(at))
	if s.Plane == "DEMO" {
		now := r.now().UTC()
		if s.Symbol != ep.Symbol || !validReceipt(s.ReceiptUTC, s.HistoryReceiptUTC, now, *r.cfg.Risk.MaxDataAge) {
			s = FundingSchedule{}
		} else {
			at = s.HistoryReceiptUTC
		}
	}
	known := s.ReadOK && len(s.SettlementHistory) > 0 && !s.SettlementHistory[0].After(ep.FirstProvenFillUTC)
	n := 0
	for _, ts := range s.SettlementHistory {
		if !ts.Before(ep.FirstProvenFillUTC) && !ts.After(at) {
			n++
		}
	}
	// A previously due settlement missing from the venue history is
	// uncertainty, never evidence that a settlement was free.
	for _, due := range r.episodeSchedule {
		if due.Before(ep.FirstProvenFillUTC) || due.After(at) {
			continue
		}
		matched := false
		for _, ts := range s.SettlementHistory {
			if ts.Equal(due) {
				matched = true
				break
			}
		}
		if !matched {
			known = false
		}
	}
	if n < r.episodeSettlements {
		known = false
		n = r.episodeSettlements
	}
	s.SettledEvidenceKnown = known
	s.SettledSoFar = n
	projected, err := s.PlannedSettlements(at, end)
	if err != nil || projected > *p.MaxFundingSettlementsPerPosition || !known {
		r.fundingExit = true
	}
	if !known {
		s.NextSettlementsUTC = r.episodeSchedule
	}
	if err := r.run.db.RecordEpisodeSettlements(ctx, ep.EpisodeID, n, known, s.NextSettlementsUTC, at); err != nil {
		r.eng.auditFailure("funding-refresh")
		r.fundingExit = true
		known = false
	}
	r.episodeSchedule = s.NextSettlementsUTC
	r.episodeSettlements, r.episodeSettlementsKnown = n, known
	r.episode.Known = known
}
