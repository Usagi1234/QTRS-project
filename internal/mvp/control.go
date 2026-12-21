package mvp

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"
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
}

// StatusReport is the /status answer. It contains no credential, no account
// identifier and no webhook URL.
type StatusReport struct {
	ControlState   string  `json:"control_state"`
	SessionID      string  `json:"session_id,omitempty"`
	SessionAgeSecs int64   `json:"session_age_seconds"`
	SessionExpired bool    `json:"session_expired"`
	TradingEnabled bool    `json:"trading_enabled_in_policy"`
	SlotState      string  `json:"position_slot_state"`
	Side           string  `json:"side"`
	FilledBaseQty  float64 `json:"filled_base_qty"`
	PendingBaseQty float64 `json:"pending_base_qty"`
	Protected      bool    `json:"protection_covers_filled_qty"`
	Unprotected    bool    `json:"emergency_unprotected"`
	UnprotectedFor string  `json:"unprotected_for,omitempty"`
	NetQuote       float64 `json:"net_quote_after_fees_and_funding"`
	LossQuote      float64 `json:"loss_quote_session"`
	DailyLossQuote float64 `json:"loss_quote_utc_day"`
	// RealizedQuote, UnrealizedQuote, FeesQuote and FundingQuote are reported
	// separately, because "the loss" is not one number and an Owner deciding
	// whether to continue needs to see which part moved.
	RealizedQuote   float64 `json:"realized_quote_session"`
	UnrealizedQuote float64 `json:"unrealized_quote_current"`
	FeesQuote       float64 `json:"fees_quote_session"`
	FundingQuote    float64 `json:"funding_quote_session"`

	OrdersToday           int      `json:"orders_today_all_attempts"`
	OrdersSession         int      `json:"orders_session_all_attempts"`
	EntryOrdersSession    int      `json:"entry_orders_session"`
	ProtectiveOrdersSess  int      `json:"protective_orders_session"`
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
	trial          *trialBook
	serial         serialLock
	stopPending    atomic.Bool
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
	stop := strings.EqualFold(strings.TrimPrefix(cmd.Name, "/"), "stop") && c.cfg.Discord.authorizedControlUser(cmd.UserID) && cmd.ChannelID == c.cfg.Discord.ChannelID && (c.cfg.Discord.GuildID == "" || cmd.GuildID == c.cfg.Discord.GuildID)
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
	db, _ := c.engine.recorder.(*PGStore)
	if db != nil && cmd.InteractionID == "" {
		return CommandResult{Refusal: "interaction id required"}
	}
	if db != nil && cmd.InteractionID != "" && strings.TrimPrefix(strings.ToLower(cmd.Name), "/") == "start" {
		var seen bool
		if err := db.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM demo_control_commands WHERE interaction_id=$1)", cmd.InteractionID).Scan(&seen); err != nil || seen {
			return CommandResult{Refusal: "duplicate or unverifiable start"}
		}
	}
	res := c.handle(ctx, cmd)
	if db != nil && cmd.InteractionID != "" {
		if err := db.RecordCommand(ctx, cmd, res, false); err != nil {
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
	if cmd.ChannelID != c.cfg.Discord.ChannelID {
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
		// Idempotent: a second /start does not open a second session.
		if c.engine.Health().ControlState == ControlStarted && c.engine.Accounting().SessionID != "" {
			res.Accepted = true
			res.Message = "the session is already STARTED; this duplicate command changed nothing"
			st := c.Status(ctx)
			res.Status = &st
			return c.remember(key, res)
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
		if db, ok := c.engine.recorder.(*PGStore); ok {
			sessionID = fmt.Sprintf("demo-%d", c.now().UnixNano())
			if err := db.OpenSession(ctx, sessionID, c.now(), ""); err != nil {
				res.Refusal = "session recording unavailable"
				return res
			}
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
		return c.remember(key, res)

	case "stop":
		// Idempotent, and it never disables exposure management.
		c.engine.Stop()
		res.Accepted = true
		res.Message = "new entries are blocked; protection, exits and the emergency flatten remain active"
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
	if snap, ok := e.Snapshot(); ok {
		st.SnapshotID = snap.SnapshotID
		st.RejectedBars = snap.RejectedBars
		st.DataAge = c.now().Sub(snap.LastClosedCloseUTC).Round(time.Second).String()
	}
	if exp.EmergencyUnresolved {
		st.EmergencyExitRequired = true
		if st.EmergencyReason == "" {
			st.EmergencyReason = exp.EmergencyReason
		}
	}
	if unprotected {
		st.UnprotectedFor = since.Round(time.Second).String()
	}
	if !acc.SessionStartUTC.IsZero() {
		st.SessionAgeSecs = int64(c.now().UTC().Sub(acc.SessionStartUTC).Seconds())
	}
	if p := e.Prerequisites(); !p.ReconciledUTC.IsZero() {
		st.LastReconcileUTC = p.ReconciledUTC.UTC().Format(time.RFC3339)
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
	if c.now().UTC().Sub(acc.SessionStartUTC) < *c.cfg.Risk.MaxSessionDuration {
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
