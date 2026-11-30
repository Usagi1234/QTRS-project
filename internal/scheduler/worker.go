package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Worker is the Phase 0 research worker scaffold.
// It heartbeats to PostgreSQL and refuses live trading modes.
type Worker struct {
	Pool   *pgxpool.Pool
	Logger *slog.Logger
	Name   string
	Mode   string
}

// Run blocks until context cancellation. Mode must be "research".
func (w *Worker) Run(ctx context.Context) error {
	if w.Mode != "research" {
		return fmt.Errorf("unsupported worker mode %q (live trading disabled)", w.Mode)
	}
	if w.Name == "" {
		w.Name = "qtrs-worker"
	}
	if w.Logger == nil {
		w.Logger = slog.Default()
	}

	started := time.Now().UTC()
	if err := w.heartbeat(ctx, started); err != nil {
		return err
	}
	w.Logger.Info("worker started",
		"worker", w.Name,
		"mode", w.Mode,
		"started_at", started.Format(time.RFC3339),
		"live_trading", false,
	)

	ticker := time.NewTicker(5 * time.Second)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			w.Logger.Info("worker stopping", "worker", w.Name, "reason", ctx.Err().Error())
			return nil
		case <-ticker.C:
			if err := w.heartbeat(ctx, started); err != nil {
				return err
			}
		}
	}
}

func (w *Worker) heartbeat(ctx context.Context, started time.Time) error {
	_, err := w.Pool.Exec(ctx, `
INSERT INTO worker_heartbeats (worker_name, mode, started_at, last_seen_at, metadata)
VALUES ($1, $2, $3, NOW(), jsonb_build_object('live_trading_enabled', false))
ON CONFLICT (worker_name) DO UPDATE
SET mode = EXCLUDED.mode,
    last_seen_at = NOW(),
    metadata = EXCLUDED.metadata
`, w.Name, w.Mode, started)
	if err != nil {
		return fmt.Errorf("worker heartbeat: %w", err)
	}
	return nil
}
