package mvp

import (
	"context"
	"errors"
	"fmt"
	"regexp"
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
	// higher and higherTrends serve strategy.confirm (see confirm.go).
	higher       higherFrames
	higherTrends []FrameTrend
	lock         lockMemo
	// unreadNoticed is set once the Owner was told that the exchange cannot be read.
	unreadNoticed bool
	// diag, when set, receives every new action line (see OnDiagnostic).
	diag     func(format string, args ...any)
	lastDiag string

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

	// notify delivers material-event notices. It is never nil: NewRuntime
	// defaults it to the no-op notifier.
	notify Notifier
	// trade describes the open position for its closing card.
	trade tradeMark
	// managementUnavailableNotified latches once management/AI becomes
	// unavailable while managing an open position, so a stall that persists
	// across many cycles sends exactly ONE notice, not one per cycle. It
	// clears the instant management succeeds again, so a LATER failure is
	// reported too.
	managementUnavailableNotified bool
	// entryUnavailableNotified is the same latch, for a blocked entry
	// decision (budget, audit, or the provider producing nothing usable)
	// instead of a management failure. It never causes an order to be
	// opened; it only governs whether the Owner is notified about it.
	entryUnavailableNotified bool
	// held is true while a position exists whose close was not yet reported.
	held bool
	cont continuousState
	// advisor is nil unless the policy enables it. It only observes.
	advisor *Advisor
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
	// Notifier delivers material-event notices. Nil composes NewNotifier(cfg),
	// which is the no-op notifier unless the policy explicitly enables it.
	Notifier Notifier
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
	notifier := o.Notifier
	if notifier == nil {
		notifier = NewNotifier(o.Config)
	}
	return &Runtime{
		cfg: o.Config, feed: feed, eng: eng, ctl: ctl, run: runner, quote: o.Quotes, tf: tf,
		observe: observe, now: now, sleep: sleep, safetyBound: DefaultShutdownSafetyBound,
		notify: notifier,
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
	if r.cfg == nil || r.cfg.Risk == nil || r.cfg.Risk.Capital == nil || !r.episode.Active || r.cfg.Risk.Capital.UnlimitedHolding {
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
	if line := signedQuery.ReplaceAllString(msg, "?..."); r.diag != nil && line != r.lastDiag {
		r.lastDiag = line
		r.diag("%s", line)
	}
}

// signedQuery matches the query of a URL, which carries the request signature.
var signedQuery = regexp.MustCompile(`\?[^\s"]*=[^\s"]*`)

// noticeUnread tells the Owner once when the exchange has been unreadable for
// longer than the unprotected limit, and once when it can be read again.
func (r *Runtime) noticeUnread(exp Exposure, at time.Time) {
	since := exp.Protection.UnreadSince
	switch {
	case !since.IsZero() && !r.unreadNoticed && at.Sub(since) >= *r.cfg.Risk.FlattenPolicy.MaxUnprotectedDuration:
		r.unreadNoticed = true
		r.actCard("ข้อผิดพลาด", Card{Title: "⚠️ เช็คไม้กับ Binance ไม่ได้", Color: cardYellow,
			Text: fmt.Sprintf("SL เดิมที่ %s ตั้งไว้ที่ Binance แล้ว ทำงานได้เองแม้บอทอ่านไม่ได้\nยังไม่เปิดไม้ใหม่ กำลังลองเช็คซ้ำเรื่อยๆ",
				plainNumber(exp.Protection.StopPrice))},
			"the exchange has been unreadable since %s; the stop verified before that is relied on", since.Format(time.RFC3339))
	case since.IsZero() && r.unreadNoticed:
		r.unreadNoticed = false
		text := "ไม้ยังเปิดอยู่ และมี SL"
		switch {
		case exp.FilledBaseQty <= 0:
			text = "ไม้ปิดไปแล้วระหว่างที่อ่านไม่ได้"
		case !exp.Protection.Covers(exp.FilledBaseQty):
			text = "ไม้ยังเปิดอยู่ แต่ไม่พบ SL กำลังตั้งใหม่"
		}
		r.actCard("เชื่อมต่อได้แล้ว", Card{Title: "✅ เช็คไม้กับ Binance ได้แล้ว", Color: cardGreen, Text: text},
			"the exchange can be read again: filled %.8f, protected %v", exp.FilledBaseQty, exp.Protection.Covers(exp.FilledBaseQty))
	}
}

// actNotify records the action exactly like act, and in addition offers it to
// the notifier under kind. Only the specific, material call sites that use
// this (entry, closeout, emergency exit, cycle failure, session summary) ever
// reach the notifier; the many routine act() calls elsewhere are unaffected,
// so a quiet cycle never produces a notice.
func (r *Runtime) actNotify(kind, f string, a ...any) {
	r.act(f, a...)
	if r.notify != nil {
		r.notify.Notify(kind, fmt.Sprintf(f, a...))
	}
}

// actCard is actNotify with a card for a notifier that can show one. The log
// keeps the full technical text either way.
func (r *Runtime) actCard(kind string, c Card, f string, a ...any) {
	cn, ok := r.notify.(cardNotifier)
	if !ok {
		r.actNotify(kind, f, a...)
		return
	}
	r.act(f, a...)
	cn.NotifyCard(kind, c)
}

// closeNotifier drains and stops the notifier at the one lifecycle boundary
// (shutdownSafety). A bound separate from the shutdown safety bound is used
// deliberately: it is sized for a few queued, already-paced sends, not for
// protective exchange I/O, and a notifier that cannot drain in time is a
// reported fact, never something that delays the process from exiting.
const notifierCloseBound = 10 * time.Second

func (r *Runtime) closeNotifier() {
	if r.notify == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), notifierCloseBound)
	defer cancel()
	err := r.notify.Close(ctx)
	if err == nil {
		return
	}
	// SDM-02: Close's error, if any, is recorded here as a durable FACT —
	// never silently dropped, and never read as "everything was sent" just
	// because the drain itself finished. The two causes are distinct and
	// reported distinctly: a bound that expired before the worker finished,
	// and/or a notice (most importantly a final session summary) that the
	// worker actually tried and could not deliver. Neither is retried from
	// here — Close already is the one, bounded, non-retrying lifecycle
	// boundary.
	switch {
	case errors.Is(err, context.DeadlineExceeded) && errors.Is(err, ErrNotifierDeliveryIncomplete):
		r.act("notifier did not drain before shutdown, and had undelivered notices: %v", err)
	case errors.Is(err, context.DeadlineExceeded):
		r.act("notifier did not drain before shutdown: %v", err)
	default:
		r.act("notifier drained, but one or more notices (possibly the final session summary) were not "+
			"delivered: %v", err)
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
	defer r.eng.flushAuditGaps(ctx)
	// R3-01: protective work in this cycle is NOT abandoned when the process
	// context ends mid-cycle. Only the AI calls and the entry send use ctx.
	safe, cancelSafe := r.safeContext(ctx)
	defer cancelSafe()

	r.Cycles++
	if r.refresh != nil && r.eng.health.ControlState == ControlStarted && r.eng.exposure.State == SlotFree &&
		(r.run.Due() || r.entryPressDue()) {
		r.eng.SetPrerequisites(r.refresh(ctx))
	}
	at := r.now().UTC()
	rep := StepReport{AtUTC: at}
	r.dropExpiredPresses(safe, at)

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
		rep.Detail = "unresolved identity: no verified own exposure to manage"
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
		// The Owner's close goes first: it may retry an exit the loop itself
		// must not send again.
		if r.closeByPress(safe, r.eng.Exposure(), &rep) {
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
		rep.Action = "EMERGENCY_EXIT"
		rep.Detail = gate.EmergencyReason
		if ferr := r.eng.Flatten(safe, gate.EmergencyReason, r.sleep); ferr != nil {
			rep.Detail += "; " + ferr.Error()
		}
		state := "ปิดโพซิชันแล้ว"
		if r.eng.exposure.FilledBaseQty > 0 {
			state = "**ยังมีโพซิชันเปิดอยู่ เช็คบัญชี Demo**"
		}
		r.actCard("ฉุกเฉิน", Card{Title: "🚨 ปิดฉุกเฉิน", Color: cardRed,
			Text: thaiReason(orUnknown(gate.EmergencyReason)) + "\n" + state}, "emergency exit: %s", rep.Detail)
		r.closeReported()
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}

	r.eng.clearLeftoverProtection(safe)
	exp := r.eng.Exposure()
	r.noticeUnread(exp, at)
	switch {
	case exp.FilledBaseQty > 0:
		r.held = true
		r.markHeld(exp)
	case r.held && exp.State == SlotFree:
		r.held = false
		r.actCard("ปิดโพซิชัน", r.closedCard("ชน TP/SL หรือปิดเอง", nil), "the position is flat at the exchange: its stop or take-profit triggered, or it was closed by hand")
	}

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

	// 6b. A pressed button. It comes before the market data and the rules, so
	//     neither can keep the Owner in a position.
	if r.closeByPress(safe, exp, &rep) {
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	if exp.State != SlotFree {
		r.refuseEntryPress(safe, "มีไม้หรือคำสั่งค้างอยู่แล้ว เปิดได้ทีละไม้")
	}

	// 7. Management of existing exposure, through the same budgeted runner as
	//    the entry path.
	db := r.run.db
	if db != nil {
		if v, ok := r.eng.venue.(*DemoVenue); ok && r.eng.accounting.SessionID != "" {
			if err := v.recordTrades(safe, db, r.eng.accounting.SessionID, r.eng.accounting.SessionStartUTC); err != nil {
				r.eng.auditFailure("fills")
			}
		}
	}
	// The episode anchor is taken from the fill rows the step above has just
	// recorded, and an episode whose exposure is verifiably flat is closed, so
	// the next entry can never inherit this holding clock.
	r.syncEpisode(safe, exp, at)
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
	r.confirmSetup(ctx, &snap, at)
	rep.Snapshot = snap
	r.eng.SetSnapshot(snap)

	// 4. Health from the actual state of each dependency.
	h := r.eng.Health()
	usable, why := r.feed.Usable()
	h.FeedUsable = usable && snap.Readiness.ReadyForNewEntry
	h.FeedLive = usable
	if r.refresh != nil {
		r.feed.mu.Lock()
		h.FeedUsable = h.FeedUsable && r.feed.online
		h.FeedLive = h.FeedLive && r.feed.online
		r.feed.mu.Unlock()
	}
	if db != nil && db.RecordSnapshot(safe, snap) != nil {
		r.eng.auditFailure("snapshot")
		h.DatabaseAvailable = false
	}
	r.eng.SetHealth(h)
	r.advise(snap, exp, h, at)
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
			xerr := r.eng.ExitPosition(safe, reason, r.sleep)
			if xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
			r.actCard("ปิดโพซิชัน", r.closedCard(thaiReason(reason), xerr), "closeout: %s", rep.Detail)
			r.closeReported()
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
		// SDM-01 (round 2, and round 3's explicit Owner §4 correction): a
		// session that has reached its OWN expiry, OR that the Owner has
		// explicitly /stopped, with STILL-ACTIVE exposure, must reduce it
		// deterministically — through the SAME bounded, idempotent exit the
		// closeout above already uses — BEFORE the AI is ever consulted
		// again, not as a fallback after a failed/slow management answer.
		// Per the Owner's §4 wording, /stop means "continue managing
		// existing positions until safely closed" and "complete shutdown
		// WITHOUT requiring AI or agent intervention" — an AI-first,
		// failure-only fallback still makes the close conditional on the AI,
		// which is exactly what this must not do. Protection is untouched
		// here (ExitPosition never drops it while uncertain), no new entry
		// is ever admitted, and this is the only thing that happens this
		// cycle: ManageDecisionNow below is never reached once this fires.
		//
		// sessionFinalized already true means an operator decision already
		// settled this session's outcome — including an EXPLICIT HANDOVER,
		// which deliberately leaves exposure open under management
		// elsewhere. This closure must never override that choice; it only
		// acts while the session's fate is still undecided.
		if !r.eng.sessionFinalized && (r.eng.health.SessionExpired || r.eng.stoppedByCommand) {
			reason := "expiry: closing the still-open exposure deterministically, without AI"
			if r.eng.stoppedByCommand && !r.eng.health.SessionExpired {
				reason = "stop: closing the still-open exposure deterministically, without AI"
			}
			rep.Detail = reason
			xerr := r.eng.ExitPosition(safe, reason, r.sleep)
			if xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
			r.actCard("ปิดโพซิชัน", r.closedCard(thaiReason(reason), xerr), "expiry/stop close: %s", rep.Detail)
			r.closeReported()
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
		// THE PROFIT LOCK, for every position while the session runs.
		if due, reason := r.lockDue(exp); due {
			rep.Detail = reason
			xerr := r.eng.ExitPosition(safe, reason, r.sleep)
			if xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
			r.actCard("ปิดโพซิชัน", r.closedCard("ล็อกกำไร", xerr), "manage: %s", rep.Detail)
			r.closeReported()
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
		if RuleBasedEnabled(r.cfg) && openedByOwner(exp) {
			rep.Detail = "holding a position the Owner opened: its stop, target, holding limit and the buttons close it"
			rep.Status = r.ctl.Status(ctx)
			return rep, nil
		}
		due, reason := r.confirmationLost(exp)
		card := "กราฟใหญ่ไม่หนุนแล้ว"
		if !due {
			due, reason = r.oppositeSignal(exp, snap.Setup)
			card = "เกิดสัญญาณฝั่งตรงข้าม"
			if r.cfg.Strategy.trend() {
				card = "เทรนด์เปลี่ยนทิศ"
			}
		}
		if due {
			rep.Detail = reason
			xerr := r.eng.ExitPosition(safe, reason, r.sleep)
			if xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
			r.actCard("ปิดโพซิชัน", r.closedCard(card, xerr), "manage: %s", rep.Detail)
			r.closeReported()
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
		if db != nil && (r.run.auditFailed || (merr == nil && db.RecordManageDecision(safe, acc.SessionID, p) != nil)) {
			r.eng.auditFailure("management")
		}
		if merr == nil && p.Action == ActionClose {
			prev := r.eng.exposure
			if _, err := r.eng.Reconcile(safe); err != nil || prev.PositionID != r.eng.exposure.PositionID || prev.Side != r.eng.exposure.Side || prev.FilledBaseQty != r.eng.exposure.FilledBaseQty {
				merr = ErrReconcileRequired
			}
		}
		if merr == nil {
			// AAI-02 (round 3): re-checked against the CURRENT live context, not
			// with BindsTo's RequestID equality -- a consumed async answer is
			// correctly validated against its own ORIGINAL request inside
			// ManageDecisionNow, which legitimately differs from mb.Context's
			// freshly minted RequestID. See MatchesLiveContext's comment.
			merr = p.MatchesLiveContext(mb.Context, r.now())
		}
		switch {
		case errors.Is(merr, errManagementNotDue):
			// Waiting for the cadence is not a failure and is not reported as one.
			rep.Detail = "holding a protected position until the next decision is due"
		case merr != nil:
			// An unusable management answer means HOLD, with the position still
			// protected. It can never prevent the protective path above.
			rep.Detail = fmt.Sprintf("management unavailable, holding a protected position: %v", merr)
			// NOTE: a /stop is handled ABOVE, before the AI is ever consulted
			// (see the stoppedByCommand branch before BriefForPosition) — it
			// can never reach here, since that branch returns first. This
			// path is therefore only a genuine, non-/stop management
			// failure.
			// SDM-02: this IS a material AI/management failure the Owner wants
			// to know about, but it must latch to ONE notice per failure
			// episode — a stalled AI provider would otherwise refire this
			// every cycle for as long as it stays down.
			if !r.managementUnavailableNotified {
				r.managementUnavailableNotified = true
				r.actCard("ข้อผิดพลาด", errorCard("ดูแลโพซิชันมีปัญหา", rep.Detail), "manage: %s", rep.Detail)
			} else {
				r.act("manage: %s", rep.Detail)
			}
		case p.Action == ActionClose:
			r.managementUnavailableNotified = false
			rep.Detail = "the management decision was CLOSE"
			xerr := r.eng.ExitPosition(safe, rep.Detail, r.sleep)
			if xerr != nil {
				rep.Detail += "; " + xerr.Error()
			}
			why := "AI สั่งปิด"
			if RuleBasedEnabled(r.cfg) {
				why = "เทรนด์กลับทิศ"
			}
			r.actCard("ปิดโพซิชัน", r.closedCard(why, xerr), "manage: %s", rep.Detail)
			r.closeReported()
		default:
			r.managementUnavailableNotified = false
			rep.Detail = "the management decision was HOLD"
			r.act("manage: %s", rep.Detail)
		}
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

	// 7c. AUTOMATIC SESSION FINALIZATION (DMVP-10/15, SDM-01).
	//
	// Reaching here means the position is flat: every exposure-bearing branch
	// above (emergency exit, protection, management) returns before this
	// point whenever FilledBaseQty is still positive or the slot is
	// ambiguous. So the ONLY thing left to decide is whether a /stop or an
	// expired session, now that it is actually flat, should close itself out
	// durably instead of sitting open forever waiting for an operator's
	// /close-session. This never opens, sizes or extends anything; it only
	// writes a terminal record for a session that is already done.
	r.finalizeIfDue(ctx)

	// 8. A NEW ENTRY, last, and only when everything above had nothing to do.
	if r.ctl.trial != nil && !r.ctl.trial.admit() {
		rep.Action = "NO_ENTRY"
		rep.Detail = "EXT-001 admission closed"
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	if !gate.NewEntryAllowed {
		if !onlyWaitingForCandle(gate.EntryBlockers) {
			r.refuseEntryPress(safe, thaiReasonList(gate.EntryBlockers))
		}
		rep.Action = "NO_ENTRY"
		rep.Detail = strings.Join(gate.EntryBlockers, "; ")
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	// AAI-03 (round 3): the cadence gate used to live HERE, before a Brief or
	// an AIRequest even existed, which made it impossible for
	// EntryDecisionNow's own asyncReady bypass (adapters.go) to ever see an
	// already-arrived, still-fresh async answer -- the outer gate returned
	// NO_ENTRY first, every cycle, regardless of what was waiting to be
	// consumed. EntryDecisionNow enforces the SAME cadence itself (Due()),
	// with the asyncReady exception; removing the duplicate here does not
	// relax the cadence, it only lets the one real gate see the context it
	// needs to apply the exception correctly.

	brief := BriefFor(r.cfg, snap)
	brief.Context = NewAIRequest(PurposeEntryProposal, snap, r.eng.Accounting().SessionID, "", at,
		*r.cfg.AI.MaxStaleness)
	acc := r.eng.Accounting()
	var dec EntryDecision
	pressed := r.decideByPress(safe, snap, brief.Context)
	if pressed != nil {
		dec = *pressed
		defer func() { r.reportPressedEntry(&rep) }()
	} else {
		dec = r.run.EntryDecisionNow(ctx, &acc, brief)
		r.eng.SetAccounting(acc)
	}
	if db != nil && (r.run.auditFailed || db.RecordEntryDecision(ctx, acc.SessionID, snap, dec) != nil) {
		r.eng.auditFailure("entry decision")
		dec.Blocked, dec.NotDue = true, false
		dec.BlockedReason = "decision audit unavailable"
	}
	if dec.Blocked || dec.Action == ActionNoTrade {
		rep.Action = "NO_ENTRY"
		rep.Detail = orUnknown(dec.BlockedReason)
		if !dec.Blocked {
			rep.Detail = "the decision was NO_TRADE"
		}
		if dec.NotDue {
			// Waiting for the cadence is not a failure and is not reported as one.
			rep.Detail = "waiting until the next entry decision is due"
		} else if dec.Blocked {
			// SDM-02: a blocked entry decision (budget, audit, or the
			// provider itself producing nothing usable) is the material
			// AI/provider failure case the Owner wants reported, and it must
			// never cause an order to be opened on no answer. It latches to
			// ONE notice per failure episode, exactly like the management
			// path, so a stalled provider does not refire this every cycle.
			if !r.entryUnavailableNotified {
				r.entryUnavailableNotified = true
				r.actCard("ข้อผิดพลาด", errorCard("ยังเปิดไม้ใหม่ไม่ได้", rep.Detail), "entry: %s", rep.Detail)
			} else {
				r.act("no entry: %s", rep.Detail)
			}
		} else {
			r.entryUnavailableNotified = false
			r.act("no entry: %s", rep.Detail)
		}
		rep.Status = r.ctl.Status(ctx)
		return rep, nil
	}
	r.entryUnavailableNotified = false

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
	plan, perr := PlanSubmission(entryPolicy(r.cfg, snap, dec.Action), dec.Action, q, capital, now)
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
		ClientOrderID: entryClientID(plan.Side, pressed != nil, at),
		SessionID:     sessionID, Symbol: r.cfg.Account.Symbol,
		DecisionNote: fmt.Sprintf("%s by %s, checked by %s, snapshot %s", dec.Action,
			orUnknown(adapterOf(dec.Proposer)), orUnknown(adapterOf(dec.Checker)), snap.SnapshotID),
	}
	rep.Action = "OPEN_ENTRY"
	r.markOpening()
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
	r.markHeld(Exposure{Side: plan.Side, EntryPrice: plan.ReferencePx})
	r.markHeld(r.eng.Exposure())
	card := openedCard(r.cfg, plan, r.eng.Exposure(), snap, r.eng.Prerequisites().LeverageVerified)
	card.Chart = r.openedChart(r.eng.Exposure())
	if pressed != nil {
		card.Text = "เปิดจากปุ่ม"
	}
	if held := r.eng.Exposure(); r.cfg.Strategy != nil {
		if level, _ := r.lockLevel(held); level > 0 {
			card.field("ผ่านแล้วล็อกกำไร", fmt.Sprintf("%.2f", level))
		}
	}
	r.actCard("เปิดโพซิชัน", card, "entry: %s", rep.Detail)
	r.held = true
	rep.Status = r.ctl.Status(ctx)
	return rep, nil
}

// openedAt is the first proven fill, which survives a restart, else the time the
// engine first saw the position.
func (r *Runtime) openedAt(exp Exposure) time.Time {
	if t := r.episode.FirstProvenFillUTC; r.episode.Active && !t.IsZero() {
		return t
	}
	return exp.OpenedUTC
}

// finalizeIfDue closes a /stop'd or expired session the instant it is
// actually flat, instead of leaving it open until an operator sends
// /close-session. It never touches a session that is still admitting
// entries, still holding exposure, or already finalized, and a failed
// attempt (the exchange proves it is not flat yet, or the write failed) is
// simply retried on a later cycle: it is advisory bookkeeping, not a gate.
func (r *Runtime) finalizeIfDue(ctx context.Context) {
	if r.eng.accounting.SessionID == "" || r.eng.sessionFinalized {
		return
	}
	// entryBlocked() alone is NOT enough here: it is the TRANSIENT signal for
	// a /stop command actually in flight or a process shutdown beginning, and
	// resets to false again once the /stop command itself returns. The
	// DURABLE "we are stopped" fact afterwards is health.ControlState, which
	// Engine.Stop and every terminal refusal set and leave set. Without this,
	// a session that was cleanly /stop'd and went flat only after the /stop
	// command had already finished would never be auto-closed at all.
	if !(r.ctl.entryBlocked() || r.eng.health.ControlState != ControlStarted || r.eng.health.SessionExpired) {
		return
	}
	if r.eng.exposure.FilledBaseQty > 0 {
		return
	}
	if r.eng.exposure.State == SlotAmbiguous {
		// R7UE lifecycle wiring: a /stop'd or expired session that is
		// otherwise ready to finalize but still holds an AMBIGUOUS entry
		// (the acknowledgement for a real send came back UNKNOWN, exactly
		// the stuck-session case) is given exactly one deterministic,
		// read-only resolution attempt here, every cycle, instead of
		// waiting forever for an operator to run /close-session. This
		// NEVER resends: ResolveUnknownEntry only reconciles fresh reads
		// against the stable client order id and records what it proves,
		// durably, before releasing anything (R7UE-01/02). A lookup
		// failure or exposure that is still proven nonzero leaves the slot
		// AMBIGUOUS and finalization is simply retried on a later cycle,
		// exactly like any other not-yet-flat session.
		sessionID := r.eng.accounting.SessionID
		if _, err := r.eng.ResolveUnknownEntry(ctx, r.eng.exposure.ClientID); err != nil {
			r.act("session %s not yet closed automatically: the ambiguous entry %s is not yet "+
				"resolved: %v", sessionID, r.eng.exposure.ClientID, err)
			return
		}
		if r.eng.exposure.FilledBaseQty > 0 || r.eng.exposure.State == SlotAmbiguous {
			return
		}
	}
	acc := r.eng.Accounting()
	sessionID := acc.SessionID
	if err := r.eng.CloseSession(ctx, false); err != nil {
		r.act("session %s not yet closed automatically: %v", sessionID, err)
		return
	}
	// OEF-02: the auto-close summary shares the SAME durable
	// accepted/rejected/unknown/filled breakdown as /status, instead of
	// reporting only the attempted-count. A read failure says so plainly
	// (never zeros claimed as complete), and the raw error stays in
	// AuditIncomplete rather than in a message this notifier can forward
	// externally.
	breakdown := "order outcome breakdown unavailable"
	card := Card{Title: "⏹️ จบเซสชัน", Color: resultColor(acc.NetQuote())}
	card.field("กำไร/ขาดทุน", "**"+money(acc.NetQuote())+"**")
	card.field("ค่าธรรมเนียม", fmt.Sprintf("%.2f USDT", acc.FeesQuote))
	if !acc.SessionStartUTC.IsZero() {
		card.field("เวลา", shortDuration(r.now().UTC().Sub(acc.SessionStartUTC)))
	}
	if r.eng.incomeUnknown {
		card.line("⚠️ อ่านยอดจาก Binance ไม่ครบ ตัวเลขอาจไม่ตรง")
	}
	if pg, ok := r.eng.recorder.(*PGStore); ok && sessionID != "" {
		if sum, err := pg.OrderOutcomeSummaryForSession(ctx, sessionID); err == nil {
			// orders here are DISTINCT order identities (entry/protection/
			// exit), separate from cancel-op counts below -- the orders_N
			// in this same message is every mutation attempt INCLUDING
			// cancels, so the two totals are expected to differ.
			breakdown = fmt.Sprintf("accepted %d, rejected %d, not-sent %d, unknown %d, filled %d "+
				"(orders known %d); cancel ops %d: succeeded %d, rejected %d, unknown %d (no-send %d)",
				sum.Accepted, sum.Rejected, sum.NotSent, sum.Unknown, sum.Filled, sum.Attempted,
				sum.CancelAttempted, sum.CancelSucceeded, sum.CancelRejected, sum.CancelUnknown,
				sum.CancelNoSend)
			if n := sum.Unknown + sum.CancelUnknown; n > 0 {
				card.line(fmt.Sprintf("⚠️ มี %d คำสั่งที่ยังไม่รู้ผล", n))
			}
			if sum.FillCoverageIncomplete || sum.CancelCoverageIncomplete {
				card.line("⚠️ บันทึกคำสั่งไม่ครบ")
			}
			if sum.FillCoverageIncomplete {
				breakdown += "; a durable fill could not be bound to any order and is excluded"
				r.eng.AuditIncomplete = append(r.eng.AuditIncomplete,
					fmt.Sprintf("session %s close summary: a durable venue fill could not be bound to any "+
						"order identity, so it is excluded from filled above rather than guessed onto one",
						sessionID))
			}
			if sum.CancelCoverageIncomplete {
				breakdown += "; cancel ops is incomplete: an unexplained cancel ack is unbound to any " +
					"wire attempt"
				r.eng.AuditIncomplete = append(r.eng.AuditIncomplete,
					fmt.Sprintf("session %s close summary: a cancel acknowledgement could not be explained "+
						"by a prior wire attempt, so cancel ops above is a lower bound, not a complete count",
						sessionID))
			}
		} else {
			r.eng.AuditIncomplete = append(r.eng.AuditIncomplete,
				fmt.Sprintf("session %s close summary breakdown could not be read: %v", sessionID, err))
			breakdown = "order outcome breakdown incomplete (accepted/rejected/unknown/filled unread)"
			card.line("⚠️ อ่านบันทึกคำสั่งไม่ได้")
		}
	}
	r.actCard("สรุปเซสชัน", card, "session %s closed automatically (flat after stop/expiry): net %.8f, "+
		"realized %.8f, fees %.8f, funding %.8f, orders %d, %s", sessionID, acc.NetQuote(), acc.RealizedQuote,
		acc.FeesQuote, acc.FundingQuote, acc.OrdersSession, breakdown)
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
			r.actCard("ข้อผิดพลาด", errorCard("รอบทำงานมีปัญหา", err.Error()), "cycle failed: %v", err)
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
		// DMVP-10/15 (SDM-01): a session that reached its OWN configured
		// duration bound, and was then finalized flat by finalizeIfDue above,
		// is DONE — there is no further action a continuing process adds, and
		// nothing admits a new entry into an expired session. The service
		// ends itself here, exactly like the EXT-001 terminal branch above,
		// instead of sleeping until an operator or the process context ends
		// it from outside.
		//
		// A plain /stop is deliberately NOT treated the same way: /stop is an
		// Owner pause, not a declaration that the deployment is over, and an
		// Owner who stops, waits for flat, and then wants to /start again
		// must not have to restart the binary to do it. /stop still gets its
		// durable close record from finalizeIfDue, but the service keeps
		// running.
		if r.eng.sessionFinalized && r.eng.health.SessionExpired {
			// sessionFinalized alone does not mean flat: an explicit handover
			// also sets it, while still leaving exposure open under
			// management. Reporting that case as "closed out" would claim a
			// flat/trading success that never happened.
			if r.eng.sessionClosedFlat {
				r.act("session expired and closed out: ending the service run")
			} else {
				r.act("session expired with an EXPLICIT HANDOVER still in effect, exposure " +
					"NOT flat: ending the service run without claiming a flat close")
			}
			return r.shutdownSafety(ctx)
		}
		if why := r.keepRunning(ctx); why != "" {
			r.act("continuous: %s", why)
			return r.shutdownSafety(ctx)
		}
		if ctx.Err() != nil || r.pause(ctx, interval) != nil {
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
	// SDM-02: this is the ONE lifecycle boundary where the notifier is
	// closed. Deferring it here, last in this function (defers run in
	// reverse order, so it executes before the Unlock above and after every
	// notice this pass itself enqueues, including the final summary below),
	// drains whatever is queued instead of dropping it the instant the
	// process exits.
	defer r.closeNotifier()
	bound := r.safetyBound
	if bound <= 0 {
		bound = DefaultShutdownSafetyBound
	}
	safe, cancel := context.WithTimeout(context.WithoutCancel(ctx), bound)
	defer cancel()
	// The last chance to keep a recording failure that this pass itself causes.
	defer r.eng.flushAuditGaps(ctx)
	r.eng.Stop()
	unresolved := func(why string, a ...any) error {
		msg := fmt.Sprintf(why, a...)
		c := errorCard("ปิดบอทแล้ว แต่ต้องเช็คบัญชี", msg)
		c.Color = cardRed
		r.actCard("ข้อผิดพลาด", c, "shutdown safety: %s", msg)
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
	off := Card{Title: "⏻ ปิดบอทแล้ว", Text: "ไม่มีโพซิชันค้าง", Color: cardGrey}
	if exp.FilledBaseQty > 0 {
		off.Text = fmt.Sprintf("ยังถือ %s %s · มี SL ครบ", exp.Side, plainNumber(exp.FilledBaseQty))
		off.Color = cardYellow
	}
	r.actCard("สรุปเซสชัน", off, "shutdown safety: exposure %.8f, covered %.8f; clean stop",
		exp.FilledBaseQty, exp.Protection.CoveredBaseQty)
	r.closeFlatSession(safe, final)
	return ctx.Err()
}

// closeFlatSession ends the session record when a signal stops the service on a
// proven flat account. An open position, or a protective order still resting,
// keeps its session STARTED on purpose: a restart resumes and finishes it.
func (r *Runtime) closeFlatSession(ctx context.Context, final Reconciliation) {
	id := r.eng.accounting.SessionID
	if r.ctl.trial != nil || id == "" || r.eng.sessionFinalized || !final.FlatProven || r.eng.exposure.State != SlotFree {
		return
	}
	if v, ok := r.eng.venue.(*DemoVenue); ok && r.run.db != nil {
		if err := v.recordTrades(ctx, r.run.db, id, r.eng.accounting.SessionStartUTC); err != nil {
			r.eng.auditFailure("fills")
		}
	}
	r.syncEpisode(ctx, r.eng.Exposure(), r.now().UTC())
	if err := r.eng.CloseSession(ctx, false); err != nil {
		r.act("shutdown: the flat session %s could not be closed: %v", id, err)
	}
}

// closeReported marks the close as already announced, once it really is flat.
func (r *Runtime) closeReported() {
	if r.eng.exposure.FilledBaseQty <= 0 {
		r.held = false
	}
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
	if p.UnlimitedHolding {
		end = at.Add(*p.MaxHoldingDuration) // only recorded; it closes nothing
	} else if !at.Before(end.Add(-*p.CloseoutLead)) {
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
