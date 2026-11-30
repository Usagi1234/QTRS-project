package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestMigratorUpIsIdempotent(t *testing.T) {
	dsn := os.Getenv("TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	pool, err := OpenPool(ctx, dsn)
	if err != nil {
		t.Fatalf("OpenPool: %v", err)
	}
	defer pool.Close()

	dir := t.TempDir()
	sqlPath := filepath.Join(dir, "0001_phase0.sql")
	body := `
CREATE TABLE IF NOT EXISTS phase0_smoke (
    id BIGSERIAL PRIMARY KEY,
    note TEXT NOT NULL
);
`
	if err := os.WriteFile(sqlPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}

	m := &Migrator{Pool: pool, Dir: dir}
	first, err := m.Up(ctx)
	if err != nil {
		t.Fatalf("first Up: %v", err)
	}
	if len(first) != 1 {
		t.Fatalf("first applied=%v", first)
	}

	second, err := m.Up(ctx)
	if err != nil {
		t.Fatalf("second Up: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected no re-apply, got %v", second)
	}

	status, err := m.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(status) == 0 || status[len(status)-1] != "0001_phase0.sql" {
		t.Fatalf("status=%v", status)
	}

	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS phase0_smoke`)
	_, _ = pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = '0001_phase0.sql'`)
}
