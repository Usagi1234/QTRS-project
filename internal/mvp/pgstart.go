package mvp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// errStartOutcomeUnknown means the /start transaction may or may not have
// committed and the database could not be asked which.
var errStartOutcomeUnknown = errors.New("mvp: the session start commit outcome is unknown")

// StartSession records an accepted /start as ONE transaction: the session, the
// policy it runs under and the command that authorized it. They used to be
// three separate writes, so a failure of the last one left a STARTED session
// with no command behind it.
//
// It has its own deadline. The command's deadline is mostly spent on the
// exchange reconciliation by now, and this write must not fail because of that.
func (s *PGStore) StartSession(ctx context.Context, sessionID string, at time.Time, policy string,
	cmd Command, res CommandResult) error {
	ctx = context.WithoutCancel(ctx)
	tctx, cancel := context.WithTimeout(ctx, DefaultSQLOperationTimeout)
	defer cancel()

	write := func(t *PGStore) error {
		before := t.Writes
		if err := t.OpenSession(tctx, sessionID, at, ""); err != nil {
			return err
		}
		if err := t.RecordAudit(tctx, AuditRecord{SessionID: sessionID, Kind: "POLICY_SNAPSHOT",
			Detail: policy, AtUTC: at}); err != nil {
			return err
		}
		if err := t.RecordCommand(tctx, cmd, res, false); err != nil {
			return err
		}
		if t.Writes-before != 3 {
			// ON CONFLICT DO NOTHING hides a duplicate id. A start must be new.
			return fmt.Errorf("%w: the session or the command is already recorded", ErrRecorderUnavailable)
		}
		return nil
	}

	b, ok := s.db.(txBeginner)
	if !ok {
		// A rollback fixture: the caller owns the enclosing transaction.
		return write(s)
	}
	if c, isConn := unwrapConn(s.db).(*pgx.Conn); isConn && c.PgConn().TxStatus() != 'I' {
		return &pgconn.PgError{Code: "25001", Message: "the recording connection is already inside a transaction"}
	}
	tx, err := b.Begin(tctx)
	if err != nil {
		s.noteWriteFailure(err)
		return fmt.Errorf("%w: %v", ErrRecorderUnavailable, err)
	}
	t := &PGStore{db: tx, PolicyVersion: s.PolicyVersion}
	if err := write(t); err != nil {
		s.noteWriteFailure(err)
		// Bounded: a dead connection must not hold the command here.
		rctx, rcancel := context.WithTimeout(ctx, gapWriteTimeout)
		defer rcancel()
		_ = tx.Rollback(rctx)
		return err
	}
	if err := tx.Commit(tctx); err != nil {
		s.noteWriteFailure(err)
		var exists bool
		rctx, rcancel := context.WithTimeout(ctx, gapWriteTimeout)
		defer rcancel()
		if rerr := s.db.QueryRow(rctx, "SELECT EXISTS(SELECT 1 FROM demo_sessions WHERE session_id=$1)",
			sessionID).Scan(&exists); rerr != nil {
			return fmt.Errorf("%w: %v", errStartOutcomeUnknown, err)
		}
		if !exists {
			return fmt.Errorf("%w: the start did not commit: %v", ErrRecorderUnavailable, err)
		}
	}
	s.Writes += t.Writes
	return nil
}

func (s *PGStore) noteWriteFailure(err error) { s.lastWriteErr.Store(classifyDuplicateStartErr(err)) }

func (s *PGStore) lastWriteFailure() string {
	v, _ := s.lastWriteErr.Load().(string)
	return v
}
