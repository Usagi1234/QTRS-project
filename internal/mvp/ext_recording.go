package mvp

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgproto3"

	"qtrs/internal/market"
)

// trialDDLHash pins the EXACT bytes of migrations/drafts/0005_demo_mvp_draft.sql.
//
// It moved with the asset: the BTCUSDT PERPETUAL bytes of that draft hashed to
// 47e2b21837104647f61a39eebf14a4ee69bd7088a4f2afc8d6f422659ea85fdd and are
// archived unchanged at migrations/archive/0005_demo_mvp_draft_btc_47e2b218.sql,
// because the installer refuses any byte change and a comment therefore cannot
// preserve an old pin. The hash and the statement count below are code
// constants and move in the same change as the file.
const trialDDLHash = "6f09506d695f865788b1779996b6170fd9837d3eebd7980dc72491d4c254a25a"

func trialDDL(raw []byte) ([]string, error) {
	if fmt.Sprintf("%x", sha256.Sum256(raw)) != trialDDLHash {
		return nil, errTrial
	}
	var sql []string
	for _, line := range strings.Split(string(raw), "\n") {
		line, _, _ = strings.Cut(line, "--")
		sql = append(sql, line)
	}
	var ops []string
	for _, s := range strings.Split(strings.Join(sql, "\n"), ";") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.HasPrefix(s, "CREATE TABLE IF NOT EXISTS demo_") && !strings.HasPrefix(s, "CREATE INDEX IF NOT EXISTS demo_") {
			return nil, errTrial
		}
		ops = append(ops, s)
	}
	// 13 CREATE TABLE and 11 CREATE INDEX statements: the twelve original
	// tables plus demo_position_episodes, with its session index.
	if len(ops) != 24 {
		return nil, errTrial
	}
	return ops, nil
}

// Never use a directory migrator. Reserve one DDL attempt, including an
// ambiguous commit. Refuse pre-existing relations instead of adopting them.
func (b *trialBook) install(ctx context.Context, t RecordingTarget, dsn string, raw []byte) error {
	ops, err := trialDDL(raw)
	if err != nil {
		return err
	}
	b.mu.Lock()
	if b.addCheck(func() (trialEvent, bool) {
		return trialEvent{Kind: "ddl"}, b.phase == "setup" && b.counts["ddl"] == 0 && b.windowLocked() == trialOpen
	}) != nil {
		b.mu.Unlock()
		return errTrial
	}
	b.mu.Unlock()
	// EXT-R3-03: the installer runs on a RAW connection, so its round trips are
	// reserved here explicitly instead of being represented by the single `ddl`
	// attempt: BEGIN, the pre-existence read, the pinned statements and the
	// terminal COMMIT. The `ddl` count stays one install attempt; the `sql`
	// count stays the number of statements actually sent.
	if err = b.reserveN("sql", len(ops)+3, false); err != nil {
		return err
	}
	if err = b.reserveN("write", len(ops), false); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	c, err := t.connectCounted(ctx, dsn, b, nil)
	if err != nil {
		return err
	}
	defer c.Close(ctx)
	tx, err := c.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)
	var clear bool
	if err = tx.QueryRow(ctx, `SELECT NOT EXISTS(SELECT 1 FROM pg_class WHERE relnamespace='public'::regnamespace AND left(relname,5)='demo_')`).Scan(&clear); err != nil || !clear {
		return errTrial
	}
	for _, s := range ops {
		// The pinned file is idempotent for rollback fixtures. For apply, a
		// concurrent collision must abort rather than silently reuse an object.
		if _, err = tx.Exec(ctx, strings.Replace(s, " IF NOT EXISTS", "", 1)); err != nil {
			return errTrial
		}
	}
	if err = tx.Commit(ctx); err != nil {
		return ErrIntentUnknown
	}
	return nil
}

// N2b only. The dedicated pgx frontend sends the simple COMMIT frame to
// the verified TLS connection, then loses its response before pgx sees it.
// No backend response is synthesized. Reconnect to resolve visibility.
type trialLoss struct {
	armed, sent atomic.Bool
	r           io.Reader
	w           io.Writer
}

func (l *trialLoss) install(c *pgx.ConnConfig) {
	c.Config.BuildFrontend = func(r io.Reader, w io.Writer) *pgproto3.Frontend {
		l.r, l.w = r, w
		return pgproto3.NewFrontend(l, l)
	}
}
func (l *trialLoss) Write(p []byte) (int, error) {
	commit := l.armed.Load() && len(p) == 12 && p[0] == 'Q' && bytes.EqualFold(p[5:], []byte("commit\x00"))
	n, err := l.w.Write(p)
	if commit && n == len(p) && err == nil {
		l.sent.Store(true)
	}
	return n, err
}
func (l *trialLoss) Read(p []byte) (int, error) {
	if l.sent.Load() {
		return 0, io.ErrUnexpectedEOF
	}
	return l.r.Read(p)
}

// Bound statements in the existing store. One intent transaction precharges
// BEGIN, INSERT and one terminal statement (COMMIT or ROLLBACK).
type trialSQL struct {
	*pgx.Conn
	book      *trialBook
	failAudit bool
}

// EXT-R3-02: the recording store is the one the close-out MUST use to read
// back the final state and to record the exit, and no statement it issues can
// open exposure or touch a shared external object. Its families are therefore
// reserved as close-out work, which is permitted within the single declared
// grace and refused the moment that grace ends. The package ceilings are
// unchanged, and so is the refusal after the grace.
func (s *trialSQL) Begin(ctx context.Context) (pgx.Tx, error) {
	for _, k := range []string{"sql", "sql", "sql", "write"} {
		if err := s.book.reserveSafety(k); err != nil {
			return nil, err
		}
	}
	if s.Conn.PgConn().TxStatus() != 'I' {
		return nil, errTrial
	}
	return s.Conn.Begin(ctx)
}
func (s *trialSQL) Exec(ctx context.Context, q string, a ...any) (pgconn.CommandTag, error) {
	var zero pgconn.CommandTag
	if s.book.reserveSafety("sql") != nil || s.book.reserveSafety("write") != nil {
		return zero, errTrial
	}
	if strings.Contains(q, "demo_audit_events") {
		if s.book.reserveSafety("audit") != nil || s.failAudit {
			return zero, errTrial
		}
	}
	return s.Conn.Exec(ctx, q, a...)
}
func (s *trialSQL) Query(ctx context.Context, q string, a ...any) (pgx.Rows, error) {
	if err := s.book.reserveSafety("sql"); err != nil {
		return nil, err
	}
	return s.Conn.Query(ctx, q, a...)
}

type trialRefusal struct{}

func (trialRefusal) Scan(...any) error { return errTrial }
func (s *trialSQL) QueryRow(ctx context.Context, q string, a ...any) pgx.Row {
	if s.book.reserveSafety("sql") != nil {
		return trialRefusal{}
	}
	return s.Conn.QueryRow(ctx, q, a...)
}

// ExtObservation is what an INDEPENDENT process reports about a committed
// intent it read on its own connection. It is the evidence of N2a: a second
// goroutine in the writer's own process proves nothing about durability or
// visibility, because it can share state the database never saw.
type ExtObservation struct {
	Raw     EpisodeProof
	Session string `json:"session_id"`
	// PID is the observer's own process id, which must differ from the writer's.
	PID int `json:"observer_pid"`
	// Visible is true when the exact committed intent row was read back.
	Visible bool `json:"intent_visible"`
	// Unresolved is true when the PRODUCTION recovery guard — the same query a
	// restart runs, with no exception for rehearsal rows — reports this intent
	// as one a restart must resolve before it admits anything.
	Unresolved bool `json:"recovery_reports_unresolved"`
	// OrderEvents is the number of order events recorded for the intent's
	// client order id. A no-send proof requires exactly zero.
	OrderEvents int `json:"order_events"`
}

// ObserveCommittedIntent is the READ-ONLY observation an independent observer
// process performs. It writes nothing.
func (t *ExtTrial) ObserveCommittedIntent(ctx context.Context, store *PGStore, session string) (ExtObservation, error) {
	out := ExtObservation{Session: session, PID: os.Getpid()}
	if t == nil || t.book == nil || store == nil || session == "" {
		return out, errTrial
	}
	proof, pe := rawEpisodeProof(ctx, store.db, session)
	out.Raw = proof
	if pe != nil || t.book.wireAttemptsFor(session+"-client") != 0 {
		return out, errTrial
	}
	var intentID, clientID string
	if err := store.db.QueryRow(ctx, `SELECT intent_id, client_order_id FROM demo_entry_intents
	     WHERE session_id=$1 AND decision_note='EXT-001 NO WIRE'`, session).Scan(&intentID, &clientID); err != nil {
		return out, err
	}
	out.Visible = intentID != "" && clientID != ""
	if err := store.db.QueryRow(ctx,
		`SELECT count(*) FROM demo_order_events WHERE client_order_id=$1`, clientID).Scan(&out.OrderEvents); err != nil {
		return out, err
	}
	state, err := store.Recover(ctx)
	if err != nil {
		return out, err
	}
	for _, u := range state.UnresolvedIntents {
		if u.IntentID == intentID && u.ClientOrderID == clientID && u.Operation == OpEntry {
			out.Unresolved = true
		}
	}
	return out, nil
}

// ExtNoSendStage is ONE reviewable step of a no-send proof, in the order it
// actually happened.
type ExtNoSendStage struct {
	Name    string    `json:"name"`
	AtUTC   time.Time `json:"at_utc"`
	Outcome string    `json:"outcome"`
	Detail  string    `json:"detail,omitempty"`
}

// ExtNoSendReport is the reviewable output of one N2 proof. It is emitted
// whether the proof succeeded or failed, because the sequence is the evidence:
// what was committed, what the independent process saw, how an unknown
// commit was classified and reconnected, what the PRODUCTION recovery guard
// reported before and after the resolution, and what this proof does NOT
// establish.
type ExtNoSendReport struct {
	Case          string           `json:"case"`
	SessionID     string           `json:"session_id"`
	IntentID      string           `json:"intent_id"`
	ClientOrderID string           `json:"client_order_id"`
	WriterPID     int              `json:"writer_pid"`
	ObserverPID   int              `json:"observer_pid,omitempty"`
	Stages        []ExtNoSendStage `json:"stages"`
	WireAttempts  int              `json:"wire_attempts"`
	Resolved      bool             `json:"resolved"`
	NotProven     []string         `json:"not_proven,omitempty"`
}

// extNoSendNarrowing is what the N2 store proofs deliberately do NOT establish.
// It is part of the output so a reviewer never has to infer the scope.
var extNoSendNarrowing = []string{
	"N2 is store-only: no exchange order, position or cancel read is in scope, so the known-absent " +
		"resolution rests on the package book holding ZERO wire attempts for this identity, not on an " +
		"exchange lookup",
	"the writer PROCESS does not crash here: the writer CONNECTION is closed before the proof reads " +
		"anything back, and the crash, restart and exchange-side recovery objective is carried by N3",
	"the entry-block and emergency consequences of a refused audit write are proven over the shared " +
		"assembly by the offline regression TestExtR4AuditFailureBlocksEntriesAtTheActualStartup, " +
		"which drives the real startup over a store whose audit write fails; N2c adds the " +
		"database-side refusal, the unresolved intent it leaves behind, and - once the fault is " +
		"removed - the ordinary settlement that unblocks a restart",
}

// N2 is intentionally store-only. No venue or submit function is in scope.
//
// N2a requires BOTH a second connection and a second PROCESS: observe is
// re-executed as an independent observer, which connects on its own, reads the
// committed row and runs the PRODUCTION recovery guard against it (R2-R3-06).
// N2b really sends the COMMIT frame and loses its response. N2c arms a targeted
// audit-write fault and requires the resolution write to be REFUSED, leaving
// the intent unresolved rather than silently resolved.
func (b *trialBook) noSendProof(ctx context.Context, t RecordingTarget, dsn string, ambiguous, fault bool,
	observe func(context.Context, string) (ExtObservation, error)) (ExtNoSendReport, error) {
	label := "N2a"
	var loss *trialLoss
	switch {
	case ambiguous && fault:
		return ExtNoSendReport{}, errTrial
	case ambiguous:
		label = "N2b"
		loss = &trialLoss{}
	case fault:
		label = "N2c"
	}
	rep := ExtNoSendReport{Case: label, WriterPID: os.Getpid(), NotProven: extNoSendNarrowing}
	stage := func(name, outcome, detail string) {
		rep.Stages = append(rep.Stages, ExtNoSendStage{Name: name, AtUTC: b.now().UTC(),
			Outcome: outcome, Detail: detail})
	}
	wire := func() int {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.counts["wire"]
	}
	done := func(err error) (ExtNoSendReport, error) {
		rep.WireAttempts = wire()
		return rep, err
	}
	if label == "N2a" && observe == nil {
		return done(errTrial)
	}
	b.mu.Lock()
	if b.phase != "setup" || b.active || b.counts["ddl"] != 1 || b.counts[label] != 0 || b.add(trialEvent{Kind: label}) != nil {
		b.mu.Unlock()
		return done(errTrial)
	}
	b.mu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	// EXT-R4-02: these three stages are MANDATORY in the plan's own sequence,
	// so they are emitted on the successful path as well. Until r4 they
	// appeared only when they failed, which made a successful report silently
	// shorter than the sequence the plan requires.
	c, err := t.connectCounted(ctx, dsn, b, loss)
	if err != nil {
		stage("writer-connect", "REFUSED", err.Error())
		return done(err)
	}
	stage("writer-connect", "DONE", "the writer connection was opened and counted on the approved "+
		"disposable target")
	first, err := NewPGStore(&trialSQL{Conn: c, book: b}, trialVersion)
	if err != nil {
		_ = c.Close(ctx)
		stage("writer-store", "REFUSED", err.Error())
		return done(err)
	}
	stage("writer-store", "DONE", "the production repository was built on the writer connection, with "+
		"its schema verified")
	id := "EXT-N2-" + label + "-" + b.id[:16]
	in := Intent{SessionID: id, IntentID: id + "-intent", ClientOrderID: id + "-client", Symbol: market.ActiveSymbol(), Side: SideLong, BaseQty: 0.001, ReferencePx: 3734.86, StopPrice: 3697.51, TakeProfit: 3790.88, DecisionNote: "EXT-001 NO WIRE", CreatedUTC: b.now().UTC()}
	rep.SessionID, rep.IntentID, rep.ClientOrderID = id, in.IntentID, in.ClientOrderID
	if err = first.OpenSession(ctx, id, in.CreatedUTC, trialVersion); err != nil {
		_ = c.Close(ctx)
		stage("open-session", "REFUSED", err.Error())
		return done(err)
	}
	stage("open-session", "DONE", "the ordinary declared session was opened on the writer connection")
	if loss != nil {
		loss.armed.Store(true)
	}
	err = first.CommitIntent(ctx, in)
	_ = c.Close(ctx)
	if ambiguous {
		if !loss.sent.Load() || ClassifyCommit(err) != CommitUnknown {
			stage("commit-intent", "REFUSED", fmt.Sprintf(
				"the COMMIT frame was %ssent and the outcome classified as %s, which is not the "+
					"required UNKNOWN", map[bool]string{true: "", false: "NOT "}[loss.sent.Load()],
				ClassifyCommit(err)))
			return done(errTrial)
		}
		stage("commit-intent", "UNKNOWN", "the COMMIT frame was really put on the verified connection "+
			"and its response was lost, so the outcome is UNKNOWN: neither success nor failure")
	} else if err != nil {
		stage("commit-intent", "REFUSED", err.Error())
		return done(errTrial)
	} else {
		stage("commit-intent", "DONE", "the entry intent was committed before anything could be sent")
	}
	stage("writer-connection-closed", "DONE", "the writer connection is gone before anything is read back")

	verify, err := t.connectCounted(ctx, dsn, b, nil)
	if err != nil {
		stage("reconnect", "REFUSED", err.Error())
		return done(err)
	}
	defer verify.Close(ctx)
	stage("reconnect", "DONE", "a SECOND connection was opened, which is the only way the committed "+
		"effect is read back")
	db := &trialSQL{Conn: verify, book: b, failAudit: fault}
	if ambiguous {
		proof, pe := rawEpisodeProof(ctx, db, id)
		if pe != nil || b.wireAttemptsFor(in.ClientOrderID) != 0 {
			stage("raw-episode", "REFUSED", fmt.Sprintf("%+v", proof))
			return done(errTrial)
		}
		stage("raw-episode", "DONE", fmt.Sprintf("%+v", proof))
	}
	var visible bool
	if err = db.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM demo_entry_intents WHERE session_id=$1 AND intent_id=$2 AND client_order_id=$3 AND decision_note='EXT-001 NO WIRE' AND NOT EXISTS (SELECT 1 FROM demo_order_events WHERE client_order_id=$3))`, id, in.IntentID, in.ClientOrderID).Scan(&visible); err != nil || !visible {
		stage("visible-from-second-connection", "REFUSED", "the committed intent was not visible, or "+
			"an order event already existed for this identity")
		return done(errTrial)
	}
	stage("visible-from-second-connection", "DONE", "the intent is committed and carries NO order event")
	second, err := NewPGStore(db, trialVersion)
	if err != nil {
		stage("reader-store", "REFUSED", err.Error())
		return done(err)
	}
	stage("reader-store", "DONE", "the production repository was built on the SECOND connection, which "+
		"is the one that reads the committed effect back")
	// N2a: an INDEPENDENT process must see the same committed row, count zero
	// order events for it, and get it back from the production recovery guard
	// as an intent a restart must resolve. The guard carries no exception for
	// rehearsal rows, so this is the real blocker a real restart would face.
	if observe != nil {
		obs, oerr := observe(ctx, id)
		rep.ObserverPID = obs.PID
		if oerr != nil {
			stage("independent-observer", "REFUSED", oerr.Error())
			return done(oerr)
		}
		if !obs.Raw.Valid() || obs.Session != id || obs.PID == os.Getpid() || obs.PID <= 0 || !obs.Visible ||
			!obs.Unresolved || obs.OrderEvents != 0 {
			stage("independent-observer", "REFUSED", fmt.Sprintf("%+v", obs))
			return done(errTrial)
		}
		stage("raw-observer-episode", "DONE", fmt.Sprintf("%+v", obs.Raw))
		stage("independent-observer", "DONE", fmt.Sprintf(
			"process %d, which is not this one, read the committed intent on its own connection, "+
				"counted 0 order events and got it back from the production recovery guard", obs.PID))
	}
	// The PRODUCTION recovery guard is read BEFORE the resolution, so the
	// report shows the state a restart would actually face, and again after it.
	before, rerr := second.Recover(ctx)
	if rerr != nil {
		stage("guard-before-resolution", "REFUSED", rerr.Error())
		return done(rerr)
	}
	if !extUnresolved(before, in.IntentID) {
		stage("guard-before-resolution", "REFUSED", "the production recovery guard did not report the "+
			"committed intent as unresolved")
		return done(errTrial)
	}
	stage("guard-before-resolution", "UNKNOWN", "the production recovery guard reports the intent as "+
		"UNRESOLVED, which is what blocks entries until it is settled")
	// The intent was never sent: the package book holds no wire attempt for it
	// at all, which is stronger evidence of absence than any exchange lookup.
	// It is therefore resolved through the ORDINARY recorded path, with the
	// production vocabulary, rather than by excusing it inside the guard.
	if fault {
		// N2c: with the audit write armed to fail, the audit record must be
		// REFUSED and the intent must still come back from the production guard
		// as unresolved. Nothing is resolved and the session is left open for
		// the operator, which is the safe state.
		if aerr := second.RecordAudit(ctx, AuditRecord{SessionID: id, IntentID: in.IntentID,
			Kind: "EXT_N2C_AUDIT_FAULT", Detail: "targeted rehearsal audit-write fault", AtUTC: b.now()}); aerr == nil {
			stage("audit-write-under-fault", "REFUSED", "the armed audit write SUCCEEDED, so the fault "+
				"was not actually injected")
			return done(errTrial)
		}
		stage("audit-write-under-fault", "REFUSED", "the audit write was refused, as the fault requires")
		state, serr := second.Recover(ctx)
		if serr != nil {
			stage("guard-after-fault", "REFUSED", serr.Error())
			return done(serr)
		}
		if !extUnresolved(state, in.IntentID) {
			stage("guard-after-fault", "REFUSED", "the intent was resolved despite the refused audit "+
				"write, which would be a silent resolution")
			return done(errTrial)
		}
		stage("guard-after-fault", "UNKNOWN", "the intent is STILL unresolved and the session is left "+
			"open on purpose: the safe state an operator must settle")
		// N2c continuation (EXT-R4-02): the safe state above is not the end of
		// the case. Once the fault is REMOVED the operator must be able to
		// settle this identity through the ordinary recorded path, and a
		// restart must then be able to proceed. Nothing is resent, nothing is
		// deleted and no guard exception is added: the refused-audit history
		// above stays in this report and the UNKNOWN acknowledgement stays in
		// the database.
		db.failAudit = false
		stage("fault-removed", "DONE", "the injected audit-write fault was removed; the refused write "+
			"above stays in the history of this case and is not retried into a different outcome")
		if aerr := second.RecordAudit(ctx, AuditRecord{SessionID: id, IntentID: in.IntentID,
			Kind: "EXT_N2C_AUDIT_FAULT_CLEARED", Detail: "the earlier audit write for this identity " +
				"was REFUSED under the injected fault and the intent stayed unresolved; the fault is " +
				"now gone and the settlement below is recorded with the fault history retained",
			AtUTC: b.now()}); aerr != nil {
			stage("audit-write-after-fault", "REFUSED", aerr.Error())
			return done(aerr)
		}
		stage("audit-write-after-fault", "DONE", "the audit write now succeeds, which is what proves "+
			"the fault is really gone rather than merely ignored")
		pre, perr := second.EntryTrail(ctx, in.ClientOrderID)
		if perr != nil {
			stage("guard-before-settlement", "REFUSED", perr.Error())
			return done(perr)
		}
		if !pre.IntentCommitted || !pre.Unresolved {
			stage("guard-before-settlement", "REFUSED", fmt.Sprintf("%+v", pre))
			return done(errTrial)
		}
		stage("guard-before-settlement", "UNKNOWN", fmt.Sprintf("immediately before the settlement the "+
			"identity is committed and still unresolved, with the order-event history %v / %v",
			pre.Kinds, pre.Statuses))
		attempts := b.wireAttemptsFor(in.ClientOrderID)
		rep.WireAttempts = attempts
		ev := AbsentEntryEvidence{IntentID: in.IntentID, ClientOrderID: in.ClientOrderID,
			WireAttempts: attempts, BookProvenNoSend: attempts == 0,
			Source: "ext-n2c-store-only-book-zero-wire", AtUTC: b.now().UTC()}
		if serr := second.SettleAbsentEntry(ctx, ev); serr != nil {
			stage("settlement", "REFUSED", serr.Error())
			return done(serr)
		}
		stage("settlement", "DONE", "settled through the ORDINARY production path as known-absent for "+
			"EXACTLY this client order id, on the persistent book holding zero wire attempts for it, "+
			"with the evidence fingerprint "+ev.fingerprint()+" recorded on the row")
		post, qerr := second.EntryTrail(ctx, in.ClientOrderID)
		if qerr != nil {
			stage("guard-after-settlement", "REFUSED", qerr.Error())
			return done(qerr)
		}
		if post.Unresolved || len(post.Kinds) != len(pre.Kinds)+1 {
			stage("guard-after-settlement", "REFUSED", fmt.Sprintf("%+v", post))
			return done(errTrial)
		}
		for i := range pre.Kinds {
			if post.Kinds[i] != pre.Kinds[i] || post.Statuses[i] != pre.Statuses[i] {
				stage("guard-after-settlement", "REFUSED", "the earlier history of this identity "+
					"changed, which a settlement must never do")
				return done(errTrial)
			}
		}
		stage("guard-after-settlement", "DONE", fmt.Sprintf("the settlement APPENDED one row and left "+
			"every earlier row of this identity untouched: %v / %v", post.Kinds, post.Statuses))
		ready, rderr := second.Recover(ctx)
		if rderr != nil {
			stage("startup-readiness", "REFUSED", rderr.Error())
			return done(rderr)
		}
		if extUnresolved(ready, in.IntentID) {
			stage("startup-readiness", "REFUSED", "the production recovery guard still reports the "+
				"intent, so a restart would still be blocked")
			return done(errTrial)
		}
		stage("startup-readiness", "DONE", "the production recovery guard no longer reports this "+
			"intent, so the startup path a real restart runs is no longer blocked by it; the actual "+
			"startup and the next stage are exercised against this same database by the guarded probe "+
			"TestIndependentExtR4SQLN2cThenS3HasSettlementPath")
		rep.Resolved = true
		if cerr := b.closeNoSend(ctx, second, in); cerr != nil {
			stage("close-session", "REFUSED", cerr.Error())
			return done(cerr)
		}
		stage("close-session", "DONE", "the declared session was closed flat, with no handover")
		return done(nil)
	}
	if err = second.recordOrderEvent(ctx, in.IntentID, in.ClientOrderID, "ENTRY_ACK", "RESOLVED_ABSENT_NO_WIRE", nil, nil, b.now()); err != nil {
		stage("resolution", "REFUSED", err.Error())
		return done(err)
	}
	stage("resolution", "DONE", "resolved through the ORDINARY production path as known-absent, with "+
		"zero wire attempts recorded in the package book for this identity")
	after, rerr := second.Recover(ctx)
	if rerr != nil {
		stage("guard-after-resolution", "REFUSED", rerr.Error())
		return done(rerr)
	}
	if extUnresolved(after, in.IntentID) {
		stage("guard-after-resolution", "REFUSED", "the production recovery guard still reports the "+
			"intent as unresolved")
		return done(errTrial)
	}
	stage("guard-after-resolution", "DONE", "the production recovery guard no longer reports the "+
		"intent, so a restart is no longer blocked by it")
	rep.Resolved = true
	if err = b.closeNoSend(ctx, second, in); err != nil {
		stage("close-session", "REFUSED", err.Error())
		return done(err)
	}
	stage("close-session", "DONE", "the declared session was closed flat, with no handover")
	return done(nil)
}

// extUnresolved reports whether the production recovery state still carries
// this intent as an entry a restart must settle.
func extUnresolved(state RecoveryState, intentID string) bool {
	for _, u := range state.UnresolvedIntents {
		if u.IntentID == intentID {
			return true
		}
	}
	return false
}

// EpisodeProof is taken from one read snapshot before Recover can repair anything.
type EpisodeProof struct {
	Sessions, Intents, Episodes, Fills, Events, Backend int
	Exact                                               bool
	Observed                                            time.Time
}

func (p EpisodeProof) Valid() bool {
	return p.Sessions == 1 && p.Intents == 1 && p.Episodes == 1 && p.Fills == 0 && p.Events == 0 && p.Exact && p.Backend > 0 && !p.Observed.IsZero()
}
func rawEpisodeProof(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, id string) (EpisodeProof, error) {
	var p EpisodeProof
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	err := db.QueryRow(ctx, `WITH s AS (SELECT * FROM demo_sessions WHERE session_id=$1),
 i AS (SELECT * FROM demo_entry_intents WHERE session_id=$1 OR intent_id=$2 OR client_order_id=$3),
 e AS (SELECT * FROM demo_position_episodes WHERE session_id=$1 OR intent_id=$2 OR client_order_id=$3 OR episode_id='episode-'||$2)
 SELECT (SELECT count(*) FROM s),(SELECT count(*) FROM i),(SELECT count(*) FROM e),
 (SELECT count(*) FROM demo_fills WHERE session_id=$1 OR client_order_id=$3),
 (SELECT count(*) FROM demo_order_events WHERE intent_id=$2 OR client_order_id=$3),pg_backend_pid(),clock_timestamp(),
 EXISTS(SELECT FROM s JOIN i USING(session_id) JOIN e USING(session_id,intent_id,client_order_id)
 WHERE s.symbol='XAUUSDT' AND i.symbol=s.symbol AND e.symbol=s.symbol AND s.contract_type='TRADIFI_PERPETUAL'
 AND e.contract_type=s.contract_type AND i.decision_note='EXT-001 NO WIRE' AND i.intent_id=$2 AND i.client_order_id=$3
 AND e.episode_id='episode-'||$2 AND e.first_proven_fill_utc IS NULL AND e.venue_order_id IS NULL
 AND e.venue_trade_id IS NULL AND e.closed_at_utc IS NULL)`, id, id+"-intent", id+"-client").Scan(&p.Sessions, &p.Intents, &p.Episodes, &p.Fills, &p.Events, &p.Backend, &p.Observed, &p.Exact)
	if err != nil || !p.Valid() {
		return p, errTrial
	}
	return p, nil
}

func (b *trialBook) closeNoSend(ctx context.Context, s *PGStore, in Intent) error {
	if b.wireAttemptsFor(in.ClientOrderID) != 0 {
		return errTrial
	}
	if in.DecisionNote != "EXT-001 NO WIRE" || in.IntentID != in.SessionID+"-intent" || in.ClientOrderID != in.SessionID+"-client" {
		return errTrial
	}
	at := b.now()
	// Re-check exact absence at the write. Never close a live or mismatched episode.
	tag, err := s.db.Exec(ctx, `UPDATE demo_position_episodes e SET closed_at_utc=$4,close_reason='EXT-001 proven absent, zero wire'
 WHERE e.session_id=$1 AND e.intent_id=$2 AND e.client_order_id=$3 AND e.episode_id='episode-'||$2
 AND e.symbol='XAUUSDT' AND e.contract_type='TRADIFI_PERPETUAL' AND e.closed_at_utc IS NULL
 AND e.first_proven_fill_utc IS NULL AND e.venue_order_id IS NULL AND e.venue_trade_id IS NULL
 AND NOT EXISTS (SELECT FROM demo_fills WHERE session_id=$1 OR client_order_id=$3)
 AND EXISTS (SELECT FROM demo_order_events WHERE intent_id=$2 AND client_order_id=$3 AND kind='ENTRY_ACK'
 AND split_part(status,'|',1)='RESOLVED_ABSENT_NO_WIRE')`, in.SessionID, in.IntentID, in.ClientOrderID, at)
	if err != nil || tag.RowsAffected() != 1 {
		return errTrial
	}
	s.Writes++
	return s.CloseSession(ctx, in.SessionID, at, true, false)
}
