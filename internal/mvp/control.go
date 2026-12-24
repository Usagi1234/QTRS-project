package mvp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

// Owner-scoped control surface: /start, /stop, /status.
//
// Three properties matter more than convenience:
//
//  1. Only the configured Owner identity in the configured channel may issue a
//     command. Anything else is refused and recorded, and the refusal never
//     reveals the configured identity back to the caller.
//  2. A duplicate command is idempotent. Pressing /start twice does not start
//     two sessions, and pressing /stop twice is not an error.
//  3. /stop, a session expiry and every outage block NEW ENTRIES only.
//     Exposure management is never disabled by a command.

// Control errors.
var (
	ErrNotOwner = errors.New("mvp: control commands are accepted from the Owner identity only")
	// ErrUnauthorizedControl is the refusal under the channel-scoped policy,
	// where the authorized set is the approved channel's signed users rather
	// than one Owner id. Like every other scope refusal it names nothing that
	// was configured.
	ErrUnauthorizedControl = errors.New("mvp: control commands are accepted from authorized identities in the " +
		"approved channel only")
	ErrWrongChannel   = errors.New("mvp: control commands are accepted from the configured channel only")
	ErrUnknownCommand = errors.New("mvp: unknown control command")
)

// classifyDuplicateStartErr labels why the /start duplicate-check query
// returned an error, so a false "duplicate or unverifiable start" refusal
// (the query failed) can be told apart from an actual replay (seen == true)
// in a log line, WITHOUT ever including the SQL text, the interaction id
// argument, the DSN or any credential. Every branch here names only a
// transport/connection SHAPE or a SQLSTATE code, never a value from the row
// or the query.
func classifyDuplicateStartErr(err error) string {
	if err == nil {
		return "none"
	}
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "context-deadline-exceeded (the command_timeout budget ran out before the query returned)"
	case errors.Is(err, context.Canceled):
		return "context-canceled"
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return "sqlstate:" + pgErr.Code
	}
	msg := err.Error()
	switch {
	case strings.Contains(msg, "conn busy"):
		return "conn-busy (the shared connection was in use by another operation; see pgbounded.go serialization)"
	case strings.Contains(msg, "conn closed"):
		return "conn-closed"
	case strings.Contains(msg, "conn uninitialized"):
		return "conn-uninitialized"
	default:
		return "other (type " + fmt.Sprintf("%T", err) + ")"
	}
}

// Command is one parsed control command.
type Command struct {
	Name      string
	UserID    string
	ChannelID string
	// GuildID is the server the command came from. It is checked when the
	// policy binds one, so a command from another server is refused even if the
	// channel id happened to match.
	GuildID string
	// InteractionID is the TRANSPORT'S OWN UNIQUE IDENTITY for this delivery.
	//
	// Without it a replay is indistinguishable from a new command: r1's
	// /start → /stop → delayed duplicate /start restarted entries after the
	// Owner had stopped them. A delivery that has already been handled returns
	// its ORIGINAL answer and is never executed twice.
	InteractionID string
	AtUTC         time.Time
	// Handover marks an explicit Owner handover for a session close that is
	// not flat.
	Handover bool
}

// dedupKey is the identity a replay is detected by. The transport's own
// interaction id is used when present; otherwise the full command value is,
// which still catches an identical redelivery.
func (c Command) dedupKey() string {
	if strings.TrimSpace(c.InteractionID) != "" {
		return "interaction:" + c.InteractionID
	}
	return fmt.Sprintf("value:%s|%s|%s|%s|%d|%t", strings.ToLower(strings.TrimSpace(c.Name)), c.UserID,
		c.ChannelID, c.GuildID, c.AtUTC.UTC().UnixNano(), c.Handover)
}

// CommandResult is what the Owner is told.
type CommandResult struct {
	Command   string          `json:"command"`
	Accepted  bool            `json:"accepted"`
	Refusal   string          `json:"refusal,omitempty"`
	Message   string          `json:"message,omitempty"`
	Status    *StatusReport   `json:"status,omitempty"`
	Reconcile *Reconciliation `json:"reconciliation,omitempty"`
	// recorded is set when the command row was already committed with the
	// session it started.
	recorded bool
}

// StatusReport is the /status answer. It contains no credential, no account
// identifier and no webhook URL.
type StatusReport struct {
	ControlState   string `json:"control_state"`
	SessionID      string `json:"session_id,omitempty"`
	SessionAgeSecs int64  `json:"session_age_seconds"`
	SessionExpired bool   `json:"session_expired"`
	// SessionFinalized and SessionClosedFlat distinguish, in STRUCTURED
	// state rather than only a log line, whether this session's outcome is
	// still undecided, a genuine flat close (no exposure, no residual entry
	// order), or an EXPLICIT HANDOVER that still carries live exposure
	// under management elsewhere. A caller must never read SessionFinalized
	// alone as "closed out" — check SessionClosedFlat too.
	SessionFinalized  bool    `json:"session_finalized"`
	SessionClosedFlat bool    `json:"session_closed_flat"`
	TradingEnabled    bool    `json:"trading_enabled_in_policy"`
	SlotState         string  `json:"position_slot_state"`
	Side              string  `json:"side"`
	FilledBaseQty     float64 `json:"filled_base_qty"`
	// PositionRef is the entry order id of the held position.
	PositionRef string `json:"position_ref,omitempty"`
	PendingBaseQty    float64 `json:"pending_base_qty"`
	Protected         bool    `json:"protection_covers_filled_qty"`
	Unprotected       bool    `json:"emergency_unprotected"`
	UnprotectedFor    string  `json:"unprotected_for,omitempty"`
	// StopUnread means a stop was verified, but the exchange cannot be read now.
	StopUnread bool `json:"stop_unread,omitempty"`
	NetQuote          float64 `json:"net_quote_after_fees_and_funding"`
	LossQuote         float64 `json:"loss_quote_session"`
	DailyLossQuote    float64 `json:"loss_quote_utc_day"`
	// RealizedQuote, UnrealizedQuote, FeesQuote and FundingQuote are reported
	// separately, because "the loss" is not one number and an Owner deciding
	// whether to continue needs to see which part moved.
	RealizedQuote   float64 `json:"realized_quote_session"`
	UnrealizedQuote float64 `json:"unrealized_quote_current"`
	FeesQuote       float64 `json:"fees_quote_session"`
	FundingQuote    float64 `json:"funding_quote_session"`

	// OrdersSession ("orders_session_all_attempts") is EVERY mutation attempt
	// this session, including cancel operations (accounting.RecordOrderAttempt
	// counts a cancel submission too) -- it is a count of ATTEMPTS, not of
	// order identities. OrdersSessionOutcomesKnown below is a DIFFERENT,
	// smaller denominator: the number of distinct ORDER IDENTITIES (entry,
	// protection, exit -- never a cancel operation itself) this session whose
	// own latest outcome is durably known. The two numbers are expected to
	// differ whenever a cancel was attempted; CancelOpsSession reports that
	// difference explicitly instead of leaving it unexplained.
	OrdersToday          int `json:"orders_today_all_attempts"`
	OrdersSession        int `json:"orders_session_all_attempts"`
	EntryOrdersSession   int `json:"entry_orders_session"`
	ProtectiveOrdersSess int `json:"protective_orders_session"`
	// AcceptedSession, RejectedSession, NotSentSession, UnknownSession and
	// FilledSession are a session-scoped breakdown of OrdersSessionOutcomesKnown
	// by each order identity's OWN LATEST durably recorded outcome (OEF-02):
	// mutually exclusive buckets that sum to OrdersSessionOutcomesKnown, never
	// to OrdersSession itself (see above). A MemoryStore-backed run, or a
	// query failure, reports all-zero here; that is NOT the same as zero
	// orders. A historical RESOLVED_* outcome (R7UE-01/02) is always counted
	// Unknown, never Accepted or Filled; a local pre-send refusal is NotSent,
	// never Rejected, because it never reached the venue.
	OrdersSessionOutcomesKnown int `json:"orders_session_outcomes_known"`
	AcceptedSession            int `json:"accepted_session"`
	RejectedSession            int `json:"rejected_session"`
	NotSentSession             int `json:"not_sent_session"`
	UnknownSession             int `json:"unknown_session"`
	FilledSession              int `json:"filled_session"`
	// CancelOpsSession/CancelSucceededSession/CancelRejectedSession/
	// CancelUnknownSession are a SEPARATE breakdown of cancel OPERATIONS, not
	// of order identities: cancelling an order never changes that order's own
	// Accepted/Rejected/Unknown/Filled bucket above, so whether the cancel
	// itself succeeded, was rejected, or never resolved is reported here
	// instead. CancelOpsSession is the denominator the other three sum to.
	CancelOpsSession       int `json:"cancel_operations_session"`
	CancelSucceededSession int `json:"cancel_succeeded_session"`
	CancelRejectedSession  int `json:"cancel_rejected_session"`
	CancelUnknownSession   int `json:"cancel_unknown_session"`
	// CancelNoSendSession counts cancel ACKs that resolved no outstanding
	// wire attempt (the venue's no-send "trial absent" NOT_FOUND path, or a
	// replayed/duplicate ACK). It is NOT part of CancelOpsSession's
	// denominator: CancelOpsSession only counts rows proving a wire attempt
	// actually happened, so this stays a separate, additive count.
	CancelNoSendSession   int      `json:"cancel_no_send_session"`
	AICallsToday          int      `json:"ai_calls_today"`
	AITokensToday         int      `json:"ai_tokens_today"`
	AICostUSDToday        float64  `json:"ai_cost_usd_today"`
	AIUsageUnknownCalls   int      `json:"ai_calls_with_unknown_usage"`
	NewEntryAllowed       bool     `json:"new_entry_allowed"`
	EntryBlockers         []string `json:"entry_blockers,omitempty"`
	EmergencyExitRequired bool     `json:"emergency_exit_required"`
	EmergencyReason       string   `json:"emergency_reason,omitempty"`
	ExposureManaged       bool     `json:"exposure_management_always_allowed"`
	AuditIncomplete       []string `json:"incomplete_audit_records,omitempty"`
	LastReconcileUTC      string   `json:"last_reconciliation_utc,omitempty"`

	// The operational facts an Owner asks /status for and r1 never reported.
	FeedUsable        bool   `json:"feed_usable"`
	DataAge           string `json:"market_data_age,omitempty"`
	SnapshotID        string `json:"snapshot_id,omitempty"`
	// Signal is what the entry rules say about the last closed candle.
	Signal *EntrySignal `json:"entry_signal,omitempty"`
	RejectedBars      int    `json:"rejected_bars_in_snapshot"`
	AIAvailable       bool   `json:"ai_available"`
	DatabaseAvailable bool   `json:"database_available"`
	DurableRecording  bool   `json:"durable_recording"`
	LastError         string `json:"last_error,omitempty"`
	// EmergencyHalt is why new entries are latched off after an emergency
	// exit. Only an Owner /start clears it.
	EmergencyHalt           string  `json:"emergency_halt_reason,omitempty"`
	ExposureManagementState string  `json:"exposure_management_state"`
	StopPrice               float64 `json:"confirmed_stop_price"`
	ProtectedBaseQty        float64 `json:"protected_base_qty"`
	ReplayedCommands        int     `json:"replayed_commands"`
	// Latches are terminal outcomes that are not resent until the exchange
	// state changes.
	Latches []string `json:"terminal_latches,omitempty"`
	// ReadIncomplete says the last reconciliation could not read every source,
	// so no coverage is claimed.
	ReadIncomplete bool `json:"read_incomplete"`
	// RecoveredUnresolved are operations from before a restart whose outcome
	// is still unknown (R2-D); entries stay blocked while any remains.
	RecoveredUnresolved []string `json:"recovered_unresolved,omitempty"`
	// AsOfUTC is when this status was computed.
	AsOfUTC string `json:"as_of_utc,omitempty"`
}

// Controller applies Owner commands to one engine.
type Controller struct {
	startInventory func(context.Context) error
	// onRunIntent records what the Owner last asked for, in continuous mode.
	onRunIntent func(run bool)
	trial       *trialBook
	serial      serialLock
	stopPending atomic.Bool
	// shuttingDown is set once, the instant the runtime's context ends. It
	// blocks new entries exactly like a pending /stop, but unlike stopPending
	// no command handler ever resets it (R3-01).
	shuttingDown atomic.Bool
	// admission is the service's shutdown signal (r5, R4-01). RunService
	// closes it the instant shutdown begins, BEFORE the interaction listener
	// drains and before the runtime loop's context is cancelled. It is read
	// synchronously by every entry gate, so no goroutine scheduling delay can
	// let an entry through after the signal.
	admission atomic.Pointer[admissionSignal]
	// stopQueued is set while a /stop that could not take the serial lock
	// within its deadline waits to be applied. At most ONE such stop waits.
	stopQueued atomic.Bool
	// waiting bounds how many commands may wait for the serial lock at once.
	waiting atomic.Int32
	// lastStatus is the most recent /status computed UNDER the serial lock. A
	// command that cannot take the lock in time answers from it, labelled as a
	// snapshot, instead of reading engine state without the lock.
	lastStatus atomic.Pointer[StatusReport]
	// presses are button presses waiting for the runtime's next cycle.
	presses pressBox
	cfg        *Config
	engine     *Engine
	now        func() time.Time

	// Refusals records rejected commands, so an unauthorized attempt is
	// visible without being answered in detail.
	Refusals []string

	// handled remembers the answer given to each delivery identity, so a
	// replayed delivery is answered identically and executed exactly once.
	handled map[string]CommandResult
	// handledOrder bounds the dedup memory: the oldest identity is dropped
	// first, so a long-running session cannot grow this without limit.
	handledOrder []string
	// Replays counts deliveries that were recognised as repeats.
	Replays int
}

// maxHandledCommands bounds the replay memory.
const maxHandledCommands = 512

// NewController builds the control surface.
func NewController(cfg *Config, e *Engine, now func() time.Time) (*Controller, error) {
	if cfg == nil || e == nil {
		return nil, errors.New("mvp: the controller needs a policy and an engine")
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	c := &Controller{cfg: cfg, engine: e, now: now, handled: map[string]CommandResult{}}
	// r3: the pending /stop is wired HERE, by the controller that sets it, so
	// every engine with a controller refuses entries the instant a /stop is
	// accepted. r2 wired it only in NewRuntime.
	e.stopPending = c.entryBlocked
	e.entryBlockReason = c.entryBlockReason
	return c, nil
}

// admissionSignal wraps the service shutdown signal channel.
type admissionSignal struct{ done <-chan struct{} }

// bindAdmission attaches the service's admission signal, if ctx carries one.
// Binding is idempotent; the first signal bound wins.
func (c *Controller) bindAdmission(ctx context.Context) {
	done := admissionDone(ctx)
	if done == nil {
		return
	}
	c.admission.CompareAndSwap(nil, &admissionSignal{done: done})
}

// shutdownBegun reports that the process is shutting down: the runtime's
// context ended, or the service closed entry admission. Once true it stays
// true; no command handler resets it.
func (c *Controller) shutdownBegun() bool {
	if c.shuttingDown.Load() {
		return true
	}
	if s := c.admission.Load(); s != nil {
		select {
		case <-s.done:
			c.shuttingDown.Store(true)
			return true
		default:
		}
	}
	return false
}

// entryBlocked reports a pending /stop or a process shutdown in progress.
func (c *Controller) entryBlocked() bool {
	return c.stopPending.Load() || c.shutdownBegun()
}

// entryBlockReason names why entryBlocked is true.
func (c *Controller) entryBlockReason() string {
	if c.shutdownBegun() {
		return shutdownBlocker
	}
	return "a /stop is pending"
}

// shutdownBlocker is the entry blocker reported while the service shuts down.
const shutdownBlocker = "the service is shutting down; new entries are closed (protection, exits and the " +
	"emergency flatten remain active)"

// remember stores the answer for a delivery identity.
func (c *Controller) remember(key string, res CommandResult) CommandResult {
	if c.handled == nil {
		c.handled = map[string]CommandResult{}
	}
	if _, exists := c.handled[key]; !exists {
		c.handledOrder = append(c.handledOrder, key)
		for len(c.handledOrder) > maxHandledCommands {
			delete(c.handled, c.handledOrder[0])
			c.handledOrder = c.handledOrder[1:]
		}
	}
	c.handled[key] = res
	return res
}

// serialLock is the runtime's one serialization point. Unlike sync.Mutex it
// can be acquired under a DEADLINE, so a control command never waits longer
// than its own timeout behind a cycle that is doing exchange I/O (R2-E).
type serialLock struct {
	once sync.Once
	ch   chan struct{}
}

func (l *serialLock) c() chan struct{} {
	l.once.Do(func() { l.ch = make(chan struct{}, 1) })
	return l.ch
}

// Lock waits without bound. Only the runtime cycle uses it.
func (l *serialLock) Lock() { l.c() <- struct{}{} }

// LockCtx waits until the lock is free or the context ends.
func (l *serialLock) LockCtx(ctx context.Context) error {
	select {
	case l.c() <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Unlock releases the lock.
func (l *serialLock) Unlock() {
	select {
	case <-l.c():
	default:
		panic("mvp: unlock of an unlocked serial lock")
	}
}

// maxWaitingCommands bounds the commands queued behind one cycle.
const maxWaitingCommands = 4

// Handle authorizes and applies one command.
//
// It never waits longer than ctx allows. /stop takes effect for new entries
// the instant it arrives (stopPending is consulted before every send), and when
// the serial lock is busy the stop is QUEUED and applied as soon as the current
// cycle ends; the Owner is told so rather than kept waiting. Any other command
// that cannot take the lock in time is answered promptly: /status from the last
// locked snapshot, everything else with "busy, not applied".
func (c *Controller) Handle(ctx context.Context, cmd Command) CommandResult {
	stop := strings.EqualFold(strings.TrimPrefix(cmd.Name, "/"), "stop") && c.cfg.Discord.authorizedControlUser(cmd.UserID) && c.cfg.Discord.controlChannel(cmd.ChannelID) && (c.cfg.Discord.GuildID == "" || cmd.GuildID == c.cfg.Discord.GuildID)
	if stop {
		c.stopPending.Store(true)
	}
	if c.waiting.Add(1) > maxWaitingCommands {
		c.waiting.Add(-1)
		return c.busy(cmd, stop)
	}
	err := c.serial.LockCtx(ctx)
	c.waiting.Add(-1)
	if err != nil {
		return c.busy(cmd, stop)
	}
	defer c.serial.Unlock()
	if stop && !c.stopQueued.Load() {
		defer c.stopPending.Store(false)
	}
	if ctx.Err() != nil && !stop {
		return CommandResult{Refusal: "command expired"}
	}
	return c.handleLocked(ctx, cmd)
}

// busy answers a command that could not take the serial lock in time.
func (c *Controller) busy(cmd Command, stop bool) CommandResult {
	name := "/" + strings.TrimPrefix(strings.ToLower(strings.TrimSpace(cmd.Name)), "/")
	res := CommandResult{Command: name}
	var st *StatusReport
	if p := c.lastStatus.Load(); p != nil {
		cp := *p
		st = &cp
	}
	switch {
	case stop:
		// New entries are ALREADY blocked: stopPending is set and every send
		// path refuses while it is. The STOPPED state itself is applied as soon
		// as the current cycle releases the lock, by exactly one waiter.
		if c.stopQueued.CompareAndSwap(false, true) {
			go c.applyQueuedStop(cmd)
		}
		res.Accepted = true
		res.Message = "new entries are blocked now; the runtime is mid-cycle, so STOPPED is applied the moment " +
			"the cycle ends. Protection, exits and the emergency flatten remain active"
	case name == "/status":
		res.Accepted = true
		res.Message = "the runtime is mid-cycle; this is the last snapshot taken under the cycle lock"
		if st == nil {
			res.Message = "the runtime is mid-cycle and no status snapshot exists yet; ask again shortly"
		}
	default:
		res.Refusal = "the runtime is mid-cycle and the command could not be applied within its deadline; " +
			"nothing was changed, send it again"
	}
	if st != nil {
		if c.entryBlocked() {
			st.NewEntryAllowed = false
			st.EntryBlockers = append(append([]string{}, st.EntryBlockers...), c.entryBlockReason())
		}
		res.Status = st
	}
	return res
}

// applyQueuedStop applies a /stop that arrived while a cycle held the lock.
func (c *Controller) applyQueuedStop(cmd Command) {
	c.serial.Lock()
	defer c.serial.Unlock()
	defer c.stopQueued.Store(false)
	defer c.stopPending.Store(false)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c.handleLocked(ctx, cmd)
}

// handleLocked runs one command with the serial lock held.
func (c *Controller) handleLocked(ctx context.Context, cmd Command) CommandResult {
	defer c.engine.flushAuditGaps(ctx)
	db, _ := c.engine.recorder.(*PGStore)
	if db != nil && cmd.InteractionID == "" {
		return CommandResult{Refusal: "interaction id required"}
	}
	if db != nil && cmd.InteractionID != "" && strings.TrimPrefix(strings.ToLower(cmd.Name), "/") == "start" {
		var seen bool
		if err := db.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM demo_control_commands WHERE interaction_id=$1)", cmd.InteractionID).Scan(&seen); err != nil || seen {
			if err != nil {
				// Sanitized classification only: no SQL text, no argument
				// value (the interaction id itself is not a secret but is
				// still withheld here), no DSN, no credential. This exists so
				// a real refusal can be told apart from an actual replay
				// (seen == true, a committed row really exists) without
				// ever needing to log anything sensitive -- see
				// classifyDuplicateStartErr.
				c.engine.logf("control /start duplicate-check query failed (not a replay finding): %s", classifyDuplicateStartErr(err))
			}
			return CommandResult{Refusal: "duplicate or unverifiable start"}
		}
	}
	res := c.handle(ctx, cmd)
	if c.onRunIntent != nil && res.Accepted {
		// A replayed /start is answered "accepted" but starts nothing, so the
		// control state decides, not the answer.
		switch {
		case res.Command == "/stop":
			c.onRunIntent(false)
		case res.Command == "/start" && c.engine.health.ControlState == ControlStarted:
			c.onRunIntent(true)
		}
	}
	if db != nil && cmd.InteractionID != "" && !res.recorded {
		// The command already took effect, so its record is not dropped because
		// the reply deadline ran out while it was being applied.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), DefaultSQLOperationTimeout)
		defer cancel()
		if err := db.RecordCommand(rctx, cmd, res, false); err != nil {
			c.engine.auditFailure("control")
			if res.Command == "/start" {
				c.engine.Stop()
				res.Accepted = false
				res.Refusal = "control audit failed"
				res.Message = ""
			}
			st := c.Status(ctx)
			res.Status = &st
		}
	}
	return res
}
func (c *Controller) handle(ctx context.Context, cmd Command) CommandResult {
	name := strings.ToLower(strings.TrimSpace(cmd.Name))
	name = strings.TrimPrefix(name, "/")
	res := CommandResult{Command: "/" + name}

	// Authorization first, and the refusal never echoes the configured values.
	if !c.cfg.Discord.authorizedControlUser(cmd.UserID) {
		c.Refusals = append(c.Refusals, fmt.Sprintf("/%s refused: not an authorized control identity", name))
		res.Refusal = ErrNotOwner.Error()
		if c.cfg.Discord.channelScopedControl() {
			res.Refusal = ErrUnauthorizedControl.Error()
		}
		return res
	}
	if !c.cfg.Discord.controlChannel(cmd.ChannelID) {
		c.Refusals = append(c.Refusals, fmt.Sprintf("/%s refused: wrong channel", name))
		res.Refusal = ErrWrongChannel.Error()
		return res
	}
	// The guild binding is checked when the policy sets one.
	if want := strings.TrimSpace(c.cfg.Discord.GuildID); want != "" && cmd.GuildID != want {
		c.Refusals = append(c.Refusals, fmt.Sprintf("/%s refused: wrong guild", name))
		res.Refusal = ErrWrongGuild.Error()
		return res
	}

	// REPLAY PROTECTION, BEFORE ANY STATE CHANGE.
	//
	// A delivery that has already been handled is answered with its ORIGINAL
	// result and executed no second time. This is what stops a delayed
	// duplicate /start from restarting entries after a /stop: the replay is
	// still answered "accepted", because it WAS accepted when it arrived, but
	// it changes nothing now.
	key := cmd.dedupKey()
	if prev, seen := c.handled[key]; seen {
		c.Replays++
		c.engine.logf("control delivery %s is a REPLAY of an already-handled command; the original answer "+
			"is returned and nothing is executed", orUnknown(cmd.InteractionID))
		prev.Message = "this delivery was already handled; the original answer is repeated and no action " +
			"was taken again"
		st := c.Status(ctx)
		prev.Status = &st
		return prev
	}

	switch name {
	case "start":
		if c.trial != nil && !c.trial.canStart() {
			res.Refusal = "EXT-001 entry closed"
			return res
		}
		// r5 (R4-01): a /start delivered, or delayed in the lock queue, after
		// the service shutdown signal is refused. It cannot reopen admission:
		// nothing is reconciled, no session is opened and the gate stays shut.
		if c.shutdownBegun() {
			res.Refusal = "the service is shutting down; /start was not applied and no new entry is admitted"
			st := c.Status(ctx)
			res.Status = &st
			return res
		}
		// Refuse before opening a session or clearing an emergency halt.
		if len(c.engine.AuditIncomplete) != 0 {
			res.Refusal = "recording incomplete; new entry blocked"
			return res
		}
		if why := c.engine.totalLossBlocker(); c.engine.totalKnown && why != "" {
			res.Refusal = why
			return res
		}
		// Idempotent: a second /start does not open a second session.
		if c.engine.Health().ControlState == ControlStarted && c.engine.Accounting().SessionID != "" {
			res.Accepted = true
			res.Message = "the session is already STARTED; this duplicate command changed nothing"
			st := c.Status(ctx)
			res.Status = &st
			return c.remember(key, res)
		}
		// A new session id would orphan the previous session's record while its
		// entry is still being settled after a restart.
		if st := c.engine.exposure.State; c.engine.accounting.SessionID != "" && !c.engine.sessionFinalized &&
			(st == SlotAmbiguous || st == SlotClosing) {
			res.Refusal = "the previous session is still being settled with the exchange; try /start again in a minute"
			return res
		}
		if c.startInventory != nil {
			if err := c.startInventory(ctx); err != nil {
				res.Refusal = err.Error()
				return c.remember(key, res)
			}
		}
		sessionID := fmt.Sprintf("demo-%s", c.now().UTC().Format("20060102T150405Z"))
		// An emergency halt is cleared ONLY here, by a deliberate Owner
		// command. The decision loop can never clear it for itself.
		if _, ok := c.engine.recorder.(*PGStore); ok {
			sessionID = fmt.Sprintf("demo-%d", c.now().UnixNano())
		}
		halted := c.engine.EmergencyHaltReason()
		c.engine.ClearEmergencyHalt()
		r, err := c.engine.Start(ctx, sessionID)
		res.Reconcile = &r
		if halted != "" {
			res.Message = fmt.Sprintf("the emergency halt was cleared by this command (%s); ", halted)
		}
		if err != nil {
			res.Refusal = fmt.Sprintf("reconciliation failed, so no new entry is admitted: %v", err)
			st := c.Status(ctx)
			res.Status = &st
			return c.remember(key, res)
		}
		res.Accepted = true
		res.Message += fmt.Sprintf("session %s started; positions and orders (standard, conditional and "+
			"orphan) were reconciled first", sessionID)
		st := c.Status(ctx)
		res.Status = &st
		if db, ok := c.engine.recorder.(*PGStore); ok {
			// The session, its policy and this command are committed together,
			// and only after the reconciliation succeeded. The serial lock is
			// held, so no cycle can trade before this returns. Leverage and
			// margin type are one fixed value per deployment, so they are
			// anchored here once instead of on every row.
			policy := fmt.Sprintf(
				"symbol=%s leverage=%v margin_type=%s hedge_mode=%v config_version=%s",
				c.cfg.Account.Symbol, *c.cfg.Account.ExpectedLeverage, c.cfg.Account.ExpectedMarginType,
				*c.cfg.Account.ExpectedHedgeMode, c.cfg.ConfigVersion)
			if err := db.StartSession(ctx, sessionID, c.now(), policy, cmd, res); err != nil {
				return c.startNotRecorded(ctx, err, halted)
			}
			res.recorded = true
		}
		return c.remember(key, res)

	case "stop":
		// Idempotent. Per the Owner's §4 requirement, /stop does not merely
		// pause: it drives any existing exposure to a safe, deterministic
		// close WITHOUT requiring the AI. stoppedByCommand is set ONLY here —
		// at the Owner's own command — never by Engine.Stop's many other,
		// unrelated callers (an audit failure, EXT-001, shutdown safety),
		// none of which mean "the deployment is over".
		c.engine.Stop()
		c.engine.stoppedByCommand = true
		res.Accepted = true
		res.Message = "new entries are blocked; the exposure will be managed to a safe, deterministic close"
		st := c.Status(ctx)
		res.Status = &st
		return c.remember(key, res)

	case "status":
		// A read is not remembered: asking twice must report the CURRENT state,
		// not a repeat of an earlier answer.
		res.Accepted = true
		st := c.Status(ctx)
		res.Status = &st
		return res

	case "close-session":
		if err := c.engine.CloseSession(ctx, cmd.Handover); err != nil {
			res.Refusal = err.Error()
			return c.remember(key, res)
		}
		res.Accepted = true
		res.Message = "session closed"
		st := c.Status(ctx)
		res.Status = &st
		return c.remember(key, res)

	default:
		res.Refusal = ErrUnknownCommand.Error()
		return res
	}
}

// startNotRecorded undoes a /start whose record did not commit.
func (c *Controller) startNotRecorded(ctx context.Context, err error, halted string) CommandResult {
	e := c.engine
	e.Stop()
	e.haltReason = halted
	res := CommandResult{Command: "/start", recorded: true}
	if errors.Is(err, errStartOutcomeUnknown) {
		// A STARTED session may exist. Entries stay blocked until a restart
		// reads the database back.
		e.auditFailure("control")
		res.Refusal = "session recording outcome unknown; not started, restart the service before trying again"
	} else {
		// Proven: nothing was written, so nothing is missing and /start can be
		// sent again.
		e.accounting.SessionID, e.accounting.SessionStartUTC = "", time.Time{}
		e.lastError = "session start not recorded: " + classifyDuplicateStartErr(err)
		if e.gaps.logf != nil {
			e.gaps.logf("/start refused: the session could not be recorded (%s); nothing was written",
				classifyDuplicateStartErr(err))
		}
		res.Refusal = "session recording unavailable; nothing was started or recorded. Send /start again; " +
			"if this repeats, restart the service"
	}
	st := c.Status(ctx)
	res.Status = &st
	return res
}

// Status builds the /status answer, including why a new entry is currently
// refused and the standing invariant that exposure management is never off.
func (c *Controller) Status(ctx context.Context) StatusReport {
	e := c.engine
	exp := e.Exposure()
	acc := e.Accounting()
	h := e.Health()
	unprotected, since := e.Unprotected()

	// THE GATE IS COMPUTED, NOT DEFAULTED.
	//
	// r1 left NewEntryAllowed at its zero value and EntryBlockers empty, so
	// /status always said "no new entry" and never said why. A status that
	// cannot be acted on is not a status.
	gate := e.CurrentGate()

	st := StatusReport{
		ControlState:            h.ControlState,
		SessionID:               acc.SessionID,
		SessionExpired:          h.SessionExpired,
		SessionFinalized:        e.sessionFinalized,
		SessionClosedFlat:       e.sessionClosedFlat,
		TradingEnabled:          *c.cfg.TradingEnabled,
		SlotState:               string(exp.State),
		Side:                    string(exp.Side),
		FilledBaseQty:           exp.FilledBaseQty,
		PendingBaseQty:          exp.PendingBaseQty,
		Protected:               exp.Protection.Covers(exp.FilledBaseQty),
		Unprotected:             unprotected,
		NetQuote:                acc.NetQuote(),
		LossQuote:               acc.LossQuote(),
		DailyLossQuote:          acc.DailyLossQuote(),
		RealizedQuote:           acc.RealizedQuote,
		UnrealizedQuote:         acc.UnrealizedQuote,
		FeesQuote:               acc.FeesQuote,
		FundingQuote:            acc.FundingQuote,
		OrdersToday:             acc.OrdersToday,
		OrdersSession:           acc.OrdersSession,
		EntryOrdersSession:      acc.EntryOrdersSession,
		ProtectiveOrdersSess:    acc.ProtectiveOrdersSess,
		AICallsToday:            acc.AICallsToday,
		AITokensToday:           acc.AITokensToday,
		AICostUSDToday:          acc.AICostUSDToday,
		AIUsageUnknownCalls:     acc.AIUsageUnknownCalls,
		NewEntryAllowed:         gate.NewEntryAllowed,
		EntryBlockers:           gate.EntryBlockers,
		EmergencyExitRequired:   gate.EmergencyExitRequired,
		EmergencyReason:         gate.EmergencyReason,
		ExposureManaged:         true,
		AuditIncomplete:         e.AuditIncomplete,
		FeedUsable:              h.FeedUsable,
		AIAvailable:             h.AIAvailable,
		DatabaseAvailable:       h.DatabaseAvailable,
		DurableRecording:        e.DurableRecording(),
		LastError:               e.LastError(),
		EmergencyHalt:           e.EmergencyHaltReason(),
		ExposureManagementState: e.ExposureManagementState(),
		StopPrice:               exp.Protection.StopPrice,
		ProtectedBaseQty:        exp.Protection.CoveredBaseQty,
		ReplayedCommands:        c.Replays,
		Latches:                 e.Latches(),
		ReadIncomplete:          e.readIncomplete,
		RecoveredUnresolved:     e.RecoveredOperations(),
	}
	if exp.FilledBaseQty > 0 {
		st.PositionRef = exp.ClientID
	}
	if snap, ok := e.Snapshot(); ok {
		st.SnapshotID = snap.SnapshotID
		st.Signal = e.entrySignal(c.now().UTC())
		st.RejectedBars = snap.RejectedBars
		st.DataAge = c.now().Sub(snap.LastClosedCloseUTC).Round(time.Second).String()
	}
	if exp.EmergencyUnresolved {
		st.EmergencyExitRequired = true
		if st.EmergencyReason == "" {
			st.EmergencyReason = exp.EmergencyReason
		}
	}
	st.StopUnread = !exp.Protection.UnreadSince.IsZero()
	if unprotected {
		st.UnprotectedFor = since.Round(time.Second).String()
	}
	if !acc.SessionStartUTC.IsZero() {
		st.SessionAgeSecs = int64(c.now().UTC().Sub(acc.SessionStartUTC).Seconds())
	}
	if p := e.Prerequisites(); !p.ReconciledUTC.IsZero() {
		st.LastReconcileUTC = p.ReconciledUTC.UTC().Format(time.RFC3339)
	}
	if pg, ok := e.recorder.(*PGStore); ok && acc.SessionID != "" {
		if sum, serr := pg.OrderOutcomeSummaryForSession(ctx, acc.SessionID); serr == nil {
			st.OrdersSessionOutcomesKnown = sum.Attempted
			st.AcceptedSession = sum.Accepted
			st.RejectedSession = sum.Rejected
			st.NotSentSession = sum.NotSent
			st.UnknownSession = sum.Unknown
			st.FilledSession = sum.Filled
			st.CancelOpsSession = sum.CancelAttempted
			st.CancelSucceededSession = sum.CancelSucceeded
			st.CancelRejectedSession = sum.CancelRejected
			st.CancelUnknownSession = sum.CancelUnknown
			st.CancelNoSendSession = sum.CancelNoSend
			if sum.FillCoverageIncomplete {
				st.AuditIncomplete = append(st.AuditIncomplete,
					"a durable venue fill in this session could not be bound to any order "+
						"identity (no, or more than one, order claims its venue_order_id); "+
						"it is excluded from filled_session rather than guessed onto an order")
			}
			if sum.CancelCoverageIncomplete {
				st.AuditIncomplete = append(st.AuditIncomplete,
					"a cancel acknowledgement in this session could not be explained by a prior "+
						"wire attempt and is not the venue's own no-send evidence either; it is "+
						"folded into cancel_unknown_session, so cancel_operations_session is a "+
						"lower bound, not a complete count")
			}
		} else {
			st.AuditIncomplete = append(st.AuditIncomplete,
				fmt.Sprintf("the session order-outcome summary could not be read: %v", serr))
		}
	}
	st.AsOfUTC = c.now().UTC().Format(time.RFC3339)
	cp := st
	c.lastStatus.Store(&cp)
	return st
}

// ExpireSessionIfDue marks the session expired once it exceeds the configured
// bound. An expired session blocks new entries and keeps managing exposure.
func (c *Controller) ExpireSessionIfDue() bool {
	acc := c.engine.Accounting()
	if acc.SessionStartUTC.IsZero() {
		return false
	}
	due := c.now().UTC().Sub(acc.SessionStartUTC) >= *c.cfg.Risk.MaxSessionDuration
	if c.cfg.continuous() {
		// A session ends with its UTC day, but never by closing a position.
		due = due || acc.SessionStartUTC.UTC().Format("2006-01-02") != c.now().UTC().Format("2006-01-02")
		if exp := c.engine.exposure; exp.State.HoldsCapacity() || exp.FilledBaseQty > 0 {
			due = false
		}
	}
	if !due {
		return false
	}
	h := c.engine.Health()
	if h.SessionExpired {
		return true
	}
	h.SessionExpired = true
	c.engine.SetHealth(h)
	c.engine.logf("session expired after %s: new entries blocked, exposure management continues",
		c.cfg.Risk.MaxSessionDuration.String())
	return true
}

// RollUTCDayIfDue resets the daily counters when the UTC day changes. A session
// boundary does not reset them, and a day boundary does not end a session.
func (c *Controller) RollUTCDayIfDue() bool {
	acc := c.engine.Accounting()
	today := c.now().UTC().Format("2006-01-02")
	if acc.UTCDay == today {
		return false
	}
	acc.UTCDay = today
	acc.OrdersToday = 0
	acc.EntryOrdersToday = 0
	acc.ProtectiveOrdersToday = 0
	acc.AICallsToday = 0
	acc.AITokensToday = 0
	acc.AICostUSDToday = 0
	// ONLY THE DAY BASE IS RESET.
	//
	// r1 reset RealizedQuote, FeesQuote and FundingQuote here — the SESSION
	// figures — so a session that was 9 quote units down became 0 down the
	// instant UTC midnight passed, and its session loss limit was silently
	// lifted while a position was still open. A calendar boundary is not a
	// financial outcome.
	acc.DayRealizedQuote = 0
	acc.DayFeesQuote = 0
	acc.DayFundingQuote = 0
	c.engine.SetAccounting(acc)
	c.engine.logf("UTC day rolled to %s: the daily counters and the daily money base were reset; the "+
		"session's own realized, fee and funding figures and its exposure are untouched", today)
	return true
}

// RunMaintenance is the periodic work a RUNTIME must perform, in one call.
//
// r1 shipped ExpireSessionIfDue and RollUTCDayIfDue and nothing ever called
// them: a session could not expire and the daily counters could not roll,
// because no loop existed to invoke them. A control helper that no runtime
// calls is not a control.
//
// It returns the reconciliation when one was performed.
func (c *Controller) RunMaintenance(ctx context.Context) (*Reconciliation, error) {
	c.RollUTCDayIfDue()
	c.ExpireSessionIfDue()
	// Again after the exchange read below: a position it finds closed may have
	// been the only thing keeping yesterday's session open.
	defer c.ExpireSessionIfDue()
	// Reconciliation is due on the configured interval, and always while the
	// slot is ambiguous or an emergency is unresolved.
	p := c.engine.Prerequisites()
	exp := c.engine.Exposure()
	due := p.ReconciledUTC.IsZero() ||
		c.now().UTC().Sub(p.ReconciledUTC) >= *c.cfg.Feed.ReconcileInterval ||
		exp.State == SlotAmbiguous || exp.EmergencyUnresolved ||
		// THE MANAGEMENT CADENCE (R2-C): while the slot holds capacity, every
		// cycle re-reads the exchange. Coverage proven at the last candle
		// reconcile says nothing about a fill that landed since.
		exp.State.HoldsCapacity() || exp.FilledBaseQty > 0
	if !due {
		return nil, nil
	}
	if exp.State == SlotAmbiguous && exp.ClientID != "" {
		r, err := c.engine.ResolveUnknownEntry(ctx, exp.ClientID)
		return &r, err
	}
	r, err := c.engine.Reconcile(ctx)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// ErrWrongGuild refuses a command from another server.
var ErrWrongGuild = errors.New("mvp: control commands are accepted from the configured server only")
