package storage

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// OpenPool creates a PostgreSQL connection pool and verifies connectivity.
// Every pooled connection is forced to UTC via AfterConnect.
func OpenPool(ctx context.Context, databaseURL string) (*pgxpool.Pool, error) {
	if databaseURL == "" {
		return nil, fmt.Errorf("database URL is empty")
	}

	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, fmt.Errorf("parse database URL: invalid format")
	}
	cfg.MaxConns = 5
	cfg.MinConns = 1
	cfg.MaxConnLifetime = time.Hour
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, "SET TIME ZONE 'UTC'")
		if err != nil {
			return fmt.Errorf("set time zone UTC: %w", err)
		}
		return nil
	}

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("connect database: unavailable")
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: unavailable")
	}
	return pool, nil
}

// CheckUTCSession verifies the database session reports UTC.
func CheckUTCSession(ctx context.Context, pool *pgxpool.Pool) error {
	var tz string
	if err := pool.QueryRow(ctx, "SHOW timezone").Scan(&tz); err != nil {
		return fmt.Errorf("show timezone: unavailable")
	}
	if tz != "UTC" && tz != "Etc/UTC" && tz != "GMT" {
		return fmt.Errorf("database session timezone must be UTC, got %q", tz)
	}
	return nil
}

// PingBounded verifies connectivity within the provided context deadline.
func PingBounded(ctx context.Context, pool *pgxpool.Pool) error {
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: unavailable")
	}
	return nil
}
