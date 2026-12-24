package mvp

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// CONTINUOUS RUNNING (risk.continuous).
//
// One /start keeps the bot trading until /stop. Sessions still exist and stay
// bounded: each one ends when the UTC day changes, once the account is flat.
// The process then exits and its launcher starts it again, so every day begins
// with a fresh exchange rate and a fresh database connection. The same restart
// repairs a recording gap, which otherwise blocks entries until someone
// restarts the service by hand.
//
// The Owner's intent lives in a small state file, never in the process:
//
//	RUN   the Owner started the bot; a restarted process resumes by itself
//	IDLE  the Owner stopped it, or a limit did; wait for /start
//	EXIT  the process was told to end; the launcher must not restart it
//
// An emergency halt and the total loss limit both set IDLE: only the Owner can
// start again after them.
const (
	RunStateRun  = "RUN"
	RunStateIdle = "IDLE"
	RunStateExit = "EXIT"

	// RunIntentFile sits beside the state file and holds the last RUN or IDLE.
	// EXIT replaces the state when Windows shuts down, so this is what tells
	// the launcher whether the bot was trading before.
	RunIntentFile = "run_intent"

	autoStartEvery = time.Minute
	// fxRestartLead restarts before the exchange rate expires. fxRestartMinUptime
	// keeps a failed refresh from causing a restart loop.
	fxRestartLead      = time.Hour
	fxRestartMinUptime = 30 * time.Minute
)

type continuousState struct {
	path         string
	want         bool
	startedUTC   time.Time
	lastAttempt  time.Time
	dayNoticed   string
	startRefusal string
}

func (c *Config) continuous() bool { return c.Risk != nil && c.Risk.Continuous }

// ContinuousEnabled reports whether the policy asks for continuous running.
func ContinuousEnabled(c *Config) bool { return c.continuous() }

func (c *Config) validateContinuous() error {
	r := c.Risk
	if (r.MaxTotalLossQuote == nil) != (r.TotalLossSinceUTC == nil) {
		return missing("risk.max_total_loss_quote and risk.total_loss_since_utc must be set together")
	}
	if r.MaxTotalLossQuote != nil {
		if err := requireFinite(*r.MaxTotalLossQuote, "risk.max_total_loss_quote"); err != nil {
			return bad("risk.max_total_loss_quote", "must be a finite number")
		}
		if *r.MaxTotalLossQuote <= 0 || r.TotalLossSinceUTC.IsZero() {
			return bad("risk.max_total_loss_quote", "must be greater than zero, with a start time")
		}
	}
	if !r.Continuous {
		return nil
	}
	if !RuleBasedEnabled(c) {
		return bad("risk.continuous", "is only supported with the rule-based proposer")
	}
	if r.MaxTotalLossQuote == nil {
		return missing("risk.max_total_loss_quote")
	}
	if *r.MaxSessionDuration > 24*time.Hour {
		return bad("risk.max_session_duration", "cannot exceed 24h in continuous mode")
	}
	return nil
}

// OnContinuous binds the state file. A process that finds RUN resumes trading.
func (p *DemoProcess) OnContinuous(path string) error {
	r := p.Runtime
	if !r.cfg.continuous() {
		return nil
	}
	if strings.TrimSpace(path) == "" {
		return fmt.Errorf("%w: continuous mode needs a run-state file", ErrConfigInvalid)
	}
	raw, err := os.ReadFile(path)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	r.bindContinuous(path, strings.TrimSpace(string(raw)) == RunStateRun)
	state := RunStateIdle
	if r.cont.want {
		state = RunStateRun
	}
	return writeRunState(path, state) // proves it is writable now
}

// MarkExit records that the process was told to end.
func (p *DemoProcess) MarkExit() error {
	if p.Runtime.cont.path == "" {
		return nil
	}
	return writeRunState(p.Runtime.cont.path, RunStateExit)
}

func writeRunState(path, state string) error {
	if state != RunStateExit {
		if err := writeStateFile(filepath.Join(filepath.Dir(path), RunIntentFile), state); err != nil {
			return err
		}
	}
	return writeStateFile(path, state)
}

func writeStateFile(path, state string) error {
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(state+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (r *Runtime) bindContinuous(path string, want bool) {
	r.cont.path, r.cont.want = path, want
	r.ctl.onRunIntent = r.setRunIntent
}

func (r *Runtime) setRunIntent(want bool) {
	r.cont.want = want
	state := RunStateIdle
	if want {
		state = RunStateRun
	}
	if err := writeRunState(r.cont.path, state); err != nil {
		r.actCard("ข้อผิดพลาด", errorCard("บอทมีปัญหา", "run state"), "the run state %s could not be saved: %v", state, err)
	}
}

// giveUp ends continuous trading until the Owner sends /start. An open position
// keeps its stop and stays managed.
func (r *Runtime) giveUp(why string) {
	r.eng.Stop()
	r.setRunIntent(false)
	r.actCard("หยุดเทรด", Card{Title: "🛑 หยุดเทรด", Color: cardRed,
		Text: thaiReason(why) + "\nเช็คผลก่อน แล้วค่อยส่ง /start"}, "%s", why)
}

// keepRunning runs after each cycle in continuous mode. It returns a reason
// when the process should end so that its launcher starts it again.
func (r *Runtime) keepRunning(ctx context.Context) string {
	if !r.cfg.continuous() || r.cont.path == "" {
		return ""
	}
	r.ctl.serial.Lock()
	defer r.ctl.serial.Unlock()
	now, e := r.now().UTC(), r.eng
	if r.cont.startedUTC.IsZero() {
		r.cont.startedUTC = now
	}
	if r.cont.want {
		if halt := e.EmergencyHaltReason(); halt != "" {
			r.giveUp("emergency halt: " + halt + ". Check the account, then send /start")
		} else if why := e.totalLossBlocker(); e.totalKnown && why != "" {
			r.giveUp(why)
		}
	}
	acc := e.Accounting()
	if r.cont.want && acc.DailyLossQuote() >= *r.cfg.Risk.MaxDailyLossQuote && r.cont.dayNoticed != acc.UTCDay {
		r.cont.dayNoticed = acc.UTCDay
		r.actCard("พักเทรดวันนี้", Card{Title: "⏸️ พักเทรดวันนี้", Color: cardYellow, Text: fmt.Sprintf(
			"ขาดทุนวันนี้ %.2f / %.2f USDT\nเริ่มใหม่เองหลัง 07:00", acc.DailyLossQuote(), *r.cfg.Risk.MaxDailyLossQuote)},
			"the daily loss %.2f USDT reached the limit %.2f. New entries resume "+
			"by themselves after 07:00 Thai time", acc.DailyLossQuote(), *r.cfg.Risk.MaxDailyLossQuote)
	}
	// Nothing below may interrupt a position: it keeps being managed here.
	if e.exposure.State != SlotFree || e.exposure.FilledBaseQty > 0 {
		return ""
	}
	if len(e.AuditIncomplete) > 0 {
		return "a record is incomplete; restarting to read everything back"
	}
	if fx, ok := r.cfg.Risk.Capital.OwnerFX(); ok && now.Sub(r.cont.startedUTC) >= fxRestartMinUptime &&
		now.Sub(fx.ObservedAtUTC) >= *r.cfg.Risk.Capital.FXRateValidity-fxRestartLead {
		return "the exchange rate is about to expire; restarting to refresh it"
	}
	if !r.cont.want || e.health.ControlState == ControlStarted || acc.SessionID != "" && !e.sessionFinalized ||
		now.Sub(r.cont.lastAttempt) < autoStartEvery {
		return ""
	}
	r.cont.lastAttempt = now
	d := r.cfg.Discord
	user := d.OwnerUserID
	if user == "" {
		user = "auto-resume"
	}
	sctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	res := r.ctl.handleLocked(sctx, Command{Name: "/start", UserID: user, ChannelID: d.ChannelID,
		GuildID: d.GuildID, InteractionID: fmt.Sprintf("auto-resume-%d", now.UnixNano()), AtUTC: now})
	switch {
	case res.Accepted:
		r.cont.startRefusal = ""
		r.actCard("เทรดต่ออัตโนมัติ", Card{Title: "🔄 เทรดต่ออัตโนมัติ", Color: cardGreen}, "resumed after a restart: %s", res.Message)
	case res.Refusal != r.cont.startRefusal:
		r.cont.startRefusal = res.Refusal
		r.actCard("ข้อผิดพลาด", errorCard("เทรดต่อไม่ได้ กำลังลองใหม่", res.Refusal), "automatic resume refused, retrying every minute: %s", res.Refusal)
	}
	return ""
}

// readTotalLoss refreshes the result since risk.total_loss_since_utc. It uses
// recorded exchange income, so it survives restarts and new sessions.
func (e *Engine) readTotalLoss(ctx context.Context) {
	if e.cfg.Risk.MaxTotalLossQuote == nil {
		return
	}
	db, ok := e.recorder.(*PGStore)
	if !ok {
		// No durable history (offline runs): the session is all there is.
		e.totalNet, e.totalKnown = e.accounting.RealizedQuote-e.accounting.FeesQuote-e.accounting.FundingQuote, true
		return
	}
	net, err := db.NetIncomeSince(ctx, *e.cfg.Risk.TotalLossSinceUTC)
	e.totalNet, e.totalKnown = net, err == nil
}

// totalLossBlocker is the gate blocker for the total loss limit. An unreadable
// total blocks entries too.
func (e *Engine) totalLossBlocker() string {
	lim := e.cfg.Risk.MaxTotalLossQuote
	if lim == nil {
		return ""
	}
	if !e.totalKnown {
		return "the total loss could not be read, so no new entry is admitted"
	}
	if loss := -(e.totalNet + e.accounting.UnrealizedQuote); loss >= *lim {
		return fmt.Sprintf("the total loss %.2f USDT since %s reached the limit %.2f; review the results, "+
			"then set a new risk.total_loss_since_utc to continue", loss,
			e.cfg.Risk.TotalLossSinceUTC.UTC().Format(time.RFC3339), *lim)
	}
	return ""
}

// netSinceSQL is the net result since $1, in the venue's sign. The realized
// result and the commission come from demo_fills, not demo_income_events: for a
// closing fill the venue reports both under ONE transaction id, and that table
// is keyed by it, so only the first of the two is kept. Income rows newer than
// the last recorded fill are added, so a close counts before its fill is stored.
const netSinceSQL = `
	SELECT ((SELECT coalesce(sum(realized_quote - commission), 0) FROM demo_fills WHERE filled_at_utc >= $1)
	      + (SELECT coalesce(sum(amount), 0) FROM demo_income_events
	          WHERE at_utc >= $1 AND (income_kind = 'FUNDING_FEE' OR income_kind IN ('REALIZED_PNL', 'COMMISSION')
	            AND at_utc > (SELECT coalesce(max(filled_at_utc), '-infinity') FROM demo_fills))))::float8`

// NetIncomeSince sums realized result, fees and funding, in the venue's sign.
func (s *PGStore) NetIncomeSince(ctx context.Context, since time.Time) (float64, error) {
	var net float64
	err := s.db.QueryRow(ctx, netSinceSQL, since.UTC()).Scan(&net)
	if err != nil {
		return 0, translateReadError(err)
	}
	return net, nil
}
