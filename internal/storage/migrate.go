package storage

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Migrator applies ordered SQL files from a directory. Re-running is a no-op for
// already-applied checksums; changed files after apply are rejected.
type Migrator struct {
	Pool *pgxpool.Pool
	Dir  string
}

type migrationFile struct {
	Name string
	Path string
	SQL  string
	Hash string
}

// Up applies pending migrations in lexical order.
func (m *Migrator) Up(ctx context.Context) ([]string, error) {
	if err := m.ensureTable(ctx); err != nil {
		return nil, err
	}
	files, err := m.loadFiles()
	if err != nil {
		return nil, err
	}

	applied := make([]string, 0)
	for _, file := range files {
		var existingHash string
		err := m.Pool.QueryRow(ctx,
			`SELECT checksum FROM schema_migrations WHERE version = $1`,
			file.Name,
		).Scan(&existingHash)
		switch {
		case err == nil:
			if existingHash != file.Hash {
				return applied, fmt.Errorf("migration %s checksum mismatch: applied=%s current=%s", file.Name, existingHash, file.Hash)
			}
			continue
		case errors.Is(err, pgx.ErrNoRows):
			// pending
		default:
			return applied, fmt.Errorf("lookup migration %s: %w", file.Name, err)
		}

		tx, err := m.Pool.Begin(ctx)
		if err != nil {
			return applied, fmt.Errorf("begin migration %s: %w", file.Name, err)
		}
		if _, err := tx.Exec(ctx, file.SQL); err != nil {
			_ = tx.Rollback(ctx)
			return applied, fmt.Errorf("exec migration %s: %w", file.Name, err)
		}
		if _, err := tx.Exec(ctx,
			`INSERT INTO schema_migrations (version, checksum, applied_at) VALUES ($1, $2, NOW())`,
			file.Name, file.Hash,
		); err != nil {
			_ = tx.Rollback(ctx)
			return applied, fmt.Errorf("record migration %s: %w", file.Name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return applied, fmt.Errorf("commit migration %s: %w", file.Name, err)
		}
		applied = append(applied, file.Name)
	}
	return applied, nil
}

// Status returns applied migration versions in order.
func (m *Migrator) Status(ctx context.Context) ([]string, error) {
	if err := m.ensureTable(ctx); err != nil {
		return nil, err
	}
	rows, err := m.Pool.Query(ctx, `SELECT version FROM schema_migrations ORDER BY version`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]string, 0)
	for rows.Next() {
		var version string
		if err := rows.Scan(&version); err != nil {
			return nil, err
		}
		out = append(out, version)
	}
	return out, rows.Err()
}

// IsCurrent reports whether every migration file is applied with a matching checksum.
// It does not apply migrations.
func (m *Migrator) IsCurrent(ctx context.Context) (bool, error) {
	if err := m.ensureTable(ctx); err != nil {
		return false, err
	}
	files, err := m.loadFiles()
	if err != nil {
		return false, err
	}
	for _, file := range files {
		var existingHash string
		err := m.Pool.QueryRow(ctx,
			`SELECT checksum FROM schema_migrations WHERE version = $1`,
			file.Name,
		).Scan(&existingHash)
		if errors.Is(err, pgx.ErrNoRows) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("lookup migration %s: %w", file.Name, err)
		}
		if existingHash != file.Hash {
			return false, nil
		}
	}
	return true, nil
}

func (m *Migrator) ensureTable(ctx context.Context) error {
	_, err := m.Pool.Exec(ctx, `
CREATE TABLE IF NOT EXISTS schema_migrations (
    version TEXT PRIMARY KEY,
    checksum TEXT NOT NULL,
    applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
)`)
	if err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}
	return nil
}

func (m *Migrator) loadFiles() ([]migrationFile, error) {
	entries, err := os.ReadDir(m.Dir)
	if err != nil {
		return nil, fmt.Errorf("read migrations dir %q: %w", m.Dir, err)
	}

	files := make([]migrationFile, 0)
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		path := filepath.Join(m.Dir, entry.Name())
		sqlBytes, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(sqlBytes)
		files = append(files, migrationFile{
			Name: entry.Name(),
			Path: path,
			SQL:  string(sqlBytes),
			Hash: hex.EncodeToString(sum[:]),
		})
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Name < files[j].Name })
	return files, nil
}
