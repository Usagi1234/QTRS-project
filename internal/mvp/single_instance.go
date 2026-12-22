package mvp

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrAnotherBotRuns means a bot on another computer holds the account.
var ErrAnotherBotRuns = errors.New("mvp: the bot is already running on another computer; stop it there first")

// singleInstanceKey is an arbitrary, fixed advisory lock id.
const singleInstanceKey = 0x51545253

// HoldSingleInstance makes this connection the only running bot, across
// computers: two bots on one account would trade against each other. The lock
// lives as long as the connection and needs no table.
//
// A crash or a network drop can leave the old connection behind in the
// database. When that one came from this same machine it is ended; the caller
// must already hold the local listen port, which proves no other local bot runs.
func HoldSingleInstance(ctx context.Context, conn *pgx.Conn, machine string) error {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	name := "qtrs-demo " + machine
	if _, err := conn.Exec(ctx, "SELECT set_config('application_name', $1, false)", name); err != nil {
		return fmt.Errorf("mvp: single-instance check: %w", err)
	}
	for try := 0; ; try++ {
		var got bool
		if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1)", int64(singleInstanceKey)).Scan(&got); err != nil {
			return fmt.Errorf("mvp: single-instance check: %w", err)
		}
		if got {
			return nil
		}
		if try == 5 {
			return ErrAnotherBotRuns
		}
		if _, err := conn.Exec(ctx, `
			SELECT pg_terminate_backend(a.pid) FROM pg_locks l JOIN pg_stat_activity a USING (pid)
			 WHERE l.locktype = 'advisory' AND l.granted AND l.classid = 0 AND l.objid::bigint = $1
			   AND a.datname = current_database() AND a.application_name = $2 AND a.pid <> pg_backend_pid()`,
			int64(singleInstanceKey), name); err != nil {
			return fmt.Errorf("mvp: single-instance check: %w", err)
		}
		select {
		case <-ctx.Done():
			return ErrAnotherBotRuns
		case <-time.After(300 * time.Millisecond):
		}
	}
}
