package mvp

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"time"
)

// RECORDING FAILURES MUST SURVIVE THE PROCESS.
//
// AuditIncomplete says that something could not be recorded, but it lives in
// memory, so a restart erased the only trace. Every gap is now written to a
// local append-only journal and the operator log at once, and to
// demo_audit_events as RECORDING_GAP as soon as the database accepts it.
//
// Recording a gap never clears it: new entries stay blocked until a restart.

// AuditKindRecordingGap marks a demo_audit_events row that reports a failure
// to record something else.
const AuditKindRecordingGap = "RECORDING_GAP"

// gapWriteTimeout bounds the database attempt at the end of one cycle.
const gapWriteTimeout = 2 * time.Second

type auditGap struct {
	NoticedUTC time.Time `json:"noticed_at_utc"`
	SessionID  string    `json:"session_id,omitempty"`
	IntentID   string    `json:"intent_id,omitempty"`
	What       string    `json:"what"`
	// LastWriteError is the sanitized class of the most recent failed write. It
	// is a lead, not proof that this exact write caused the gap.
	LastWriteError string `json:"last_write_error,omitempty"`
}

type gapLedger struct {
	noticed int        // AuditIncomplete entries already journaled
	pending []auditGap // not yet accepted by the database
	path    string
	logf    func(string, ...any)
}

// flushAuditGaps persists every gap not yet persisted. It must be called with
// the runtime's serial lock held.
func (e *Engine) flushAuditGaps(ctx context.Context) {
	db, _ := e.recorder.(*PGStore)
	for ; e.gaps.noticed < len(e.AuditIncomplete); e.gaps.noticed++ {
		g := auditGap{NoticedUTC: e.now().UTC(), SessionID: e.accounting.SessionID,
			IntentID: e.exposure.IntentID, What: e.AuditIncomplete[e.gaps.noticed]}
		if db != nil {
			g.LastWriteError = db.lastWriteFailure()
			e.gaps.pending = append(e.gaps.pending, g)
		}
		e.journalGap(g)
	}
	if db == nil || len(e.gaps.pending) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), gapWriteTimeout)
	defer cancel()
	for len(e.gaps.pending) > 0 {
		g := e.gaps.pending[0]
		detail := g.What
		if g.LastWriteError != "" {
			detail += "; last write error: " + g.LastWriteError
		}
		if db.RecordAudit(ctx, AuditRecord{SessionID: g.SessionID, IntentID: g.IntentID,
			Kind: AuditKindRecordingGap, Detail: detail, AtUTC: g.NoticedUTC}) != nil {
			return // kept, and retried at the end of the next cycle
		}
		e.gaps.pending = e.gaps.pending[1:]
	}
}

func (e *Engine) journalGap(g auditGap) {
	if e.gaps.logf != nil {
		e.gaps.logf("RECORDING GAP: %s (session %s, last write error: %s)", g.What,
			orUnknown(g.SessionID), orUnknown(g.LastWriteError))
	}
	if e.gaps.path == "" {
		return
	}
	if err := appendJSONLine(e.gaps.path, g); err != nil && e.gaps.logf != nil {
		e.gaps.logf("RECORDING GAP journal could not be written: %v", err)
	}
}

func appendJSONLine(path string, v any) error {
	line, err := json.Marshal(v)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// OnRecordingGap sets where recording gaps are kept outside the database: an
// append-only JSONL file (empty for none) and the operator log.
func (p *DemoProcess) OnRecordingGap(path string, logf func(string, ...any)) error {
	if path != "" {
		// Prove it is writable now, not during the failure it exists for.
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return fmt.Errorf("mvp: the recording-gap journal is not writable: %w", err)
		}
		_ = f.Close()
	}
	p.Runtime.eng.gaps.path, p.Runtime.eng.gaps.logf = path, logf
	return nil
}
