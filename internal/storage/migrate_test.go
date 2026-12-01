package storage

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/testdb"
)

func openTestPool(t *testing.T) (context.Context, context.CancelFunc, *pgxpool.Pool) {
	t.Helper()
	return testdb.MustOpenIsolatedPoolForTest(t, 30*time.Second)
}

func TestMigratorUpIsIdempotent(t *testing.T) {
	ctx, cancel, pool := openTestPool(t)
	defer cancel()
	defer pool.Close()

	dir := t.TempDir()
	version := "0099_phase0_smoke.sql"
	sqlPath := filepath.Join(dir, version)
	body := `
CREATE TABLE IF NOT EXISTS phase0_smoke (
    id BIGSERIAL PRIMARY KEY,
    note TEXT NOT NULL
);
`
	if err := os.WriteFile(sqlPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS phase0_smoke`)
	_, _ = pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = $1`, version)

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
	found := false
	for _, v := range status {
		if v == version {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("status=%v", status)
	}

	current, err := m.IsCurrent(ctx)
	if err != nil || !current {
		t.Fatalf("IsCurrent=%v err=%v", current, err)
	}

	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS phase0_smoke`)
	_, _ = pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = $1`, version)
}

func TestMigratorChecksumMismatch(t *testing.T) {
	ctx, cancel, pool := openTestPool(t)
	defer cancel()
	defer pool.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "0002_checksum.sql")
	if err := os.WriteFile(path, []byte(`CREATE TABLE IF NOT EXISTS checksum_smoke(id INT);`), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Migrator{Pool: pool, Dir: dir}
	if _, err := m.Up(ctx); err != nil {
		t.Fatalf("initial up: %v", err)
	}
	if err := os.WriteFile(path, []byte(`CREATE TABLE IF NOT EXISTS checksum_smoke(id INT, note TEXT);`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Up(ctx); err == nil {
		t.Fatal("expected checksum mismatch")
	}
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS checksum_smoke`)
	_, _ = pool.Exec(ctx, `DELETE FROM schema_migrations WHERE version = '0002_checksum.sql'`)
}

func TestMigratorTransactionalRollback(t *testing.T) {
	ctx, cancel, pool := openTestPool(t)
	defer cancel()
	defer pool.Close()

	dir := t.TempDir()
	path := filepath.Join(dir, "0003_fail.sql")
	body := `
CREATE TABLE IF NOT EXISTS rollback_smoke(id INT PRIMARY KEY);
INSERT INTO rollback_smoke(id) VALUES (1);
INSERT INTO rollback_smoke(id) VALUES (1);
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	m := &Migrator{Pool: pool, Dir: dir}
	if _, err := m.Up(ctx); err == nil {
		t.Fatal("expected migration failure")
	}
	var n int
	err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM schema_migrations WHERE version = '0003_fail.sql'`).Scan(&n)
	if err != nil {
		t.Fatalf("count migrations: %v", err)
	}
	if n != 0 {
		t.Fatalf("expected rollback of bookkeeping, got count=%d", n)
	}
	_, _ = pool.Exec(ctx, `DROP TABLE IF EXISTS rollback_smoke`)
}

func TestUTCAcrossPooledConnections(t *testing.T) {
	ctx, cancel, pool := openTestPool(t)
	defer cancel()
	defer pool.Close()

	for i := 0; i < 3; i++ {
		conn, err := pool.Acquire(ctx)
		if err != nil {
			t.Fatalf("acquire: %v", err)
		}
		var tz string
		if err := conn.QueryRow(ctx, "SHOW timezone").Scan(&tz); err != nil {
			conn.Release()
			t.Fatalf("show timezone: %v", err)
		}
		conn.Release()
		if tz != "UTC" && tz != "Etc/UTC" && tz != "GMT" {
			t.Fatalf("connection timezone=%q", tz)
		}
	}
	if err := CheckUTCSession(ctx, pool); err != nil {
		t.Fatal(err)
	}
}

func TestFoundationMigrationUnchangedPath(t *testing.T) {
	ctx, cancel, pool := openTestPool(t)
	defer cancel()
	defer pool.Close()

	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(root, "migrations", "sql")
	m := &Migrator{Pool: pool, Dir: dir}
	first, err := m.Up(ctx)
	if err != nil {
		t.Fatalf("foundation up: %v", err)
	}
	second, err := m.Up(ctx)
	if err != nil {
		t.Fatalf("foundation repeat: %v", err)
	}
	if len(second) != 0 {
		t.Fatalf("expected no-op repeat, applied=%v first=%v", second, first)
	}
	current, err := m.IsCurrent(ctx)
	if err != nil || !current {
		t.Fatalf("foundation not current: %v %v", current, err)
	}
}
