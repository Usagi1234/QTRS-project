package mvp

// SDM-03: column-level schema-compatibility detection over a FAKE
// information_schema reader. No real database, network host or credential
// is used anywhere in this file — PGConn is a narrow interface precisely so
// this can be tested without one.

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// fakeStringRows is a minimal pgx.Rows over a fixed, in-memory list of
// single-column string rows.
type fakeStringRows struct {
	values []string
	i      int
}

func (r *fakeStringRows) Close()                                       {}
func (r *fakeStringRows) Err() error                                   { return nil }
func (r *fakeStringRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *fakeStringRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *fakeStringRows) Values() ([]any, error)                       { return nil, nil }
func (r *fakeStringRows) RawValues() [][]byte                          { return nil }
func (r *fakeStringRows) Conn() *pgx.Conn                              { return nil }

func (r *fakeStringRows) Next() bool {
	if r.i >= len(r.values) {
		return false
	}
	r.i++
	return true
}

func (r *fakeStringRows) Scan(dest ...any) error {
	p, ok := dest[0].(*string)
	if !ok {
		return errors.New("fakeStringRows: unsupported scan target")
	}
	*p = r.values[r.i-1]
	return nil
}

// fakeSchemaConn answers VerifySchema's two metadata-only reads (the table
// check and the SDM-03 column check) from fixed lists, and nothing else: it
// is never asked to Exec or QueryRow by VerifySchema.
type fakeSchemaConn struct {
	tablesPresent  []string
	columnsPresent []string
}

func (f *fakeSchemaConn) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errors.New("fakeSchemaConn: Exec must not be called by VerifySchema")
}
func (f *fakeSchemaConn) QueryRow(context.Context, string, ...any) pgx.Row {
	panic("fakeSchemaConn: QueryRow must not be called by VerifySchema")
}
func (f *fakeSchemaConn) Query(_ context.Context, sql string, _ ...any) (pgx.Rows, error) {
	if strings.Contains(sql, "information_schema.columns") {
		return &fakeStringRows{values: f.columnsPresent}, nil
	}
	return &fakeStringRows{values: f.tablesPresent}, nil
}

// TestVerifySchemaPassesWhenEveryTableAndIndicatorColumnIsPresent proves the
// ordinary case: a target installed from the current draft passes both the
// table check and the SDM-03 column check.
func TestVerifySchemaPassesWhenEveryTableAndIndicatorColumnIsPresent(t *testing.T) {
	s, err := NewPGStore(&fakeSchemaConn{tablesPresent: demoTables, columnsPresent: demoSnapshotIndicatorColumns}, "v1")
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	if err := s.VerifySchema(context.Background()); err != nil {
		t.Fatalf("a complete schema must pass, got: %v", err)
	}
}

// TestVerifySchemaFailsClosedOnAMissingTable proves the table-level check
// still fires first, naming the missing table, and never reaches the
// column-level check at all.
func TestVerifySchemaFailsClosedOnAMissingTable(t *testing.T) {
	var withoutSnapshots []string
	for _, tbl := range demoTables {
		if tbl != "demo_snapshots" {
			withoutSnapshots = append(withoutSnapshots, tbl)
		}
	}
	s, err := NewPGStore(&fakeSchemaConn{tablesPresent: withoutSnapshots}, "v1")
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	err = s.VerifySchema(context.Background())
	if !errors.Is(err, ErrSchemaMissing) {
		t.Fatalf("want ErrSchemaMissing, got: %v", err)
	}
	if !strings.Contains(err.Error(), "demo_snapshots") {
		t.Fatalf("the missing TABLE must be named, got: %v", err)
	}
}

// TestVerifySchemaFailsClosedOnAStaleIndicatorColumn proves the SDM-03 gap:
// demo_snapshots existing is not enough when it was installed from an older
// copy of the draft migration, before the indicator columns were added. The
// table check alone would have passed this target; the column check must
// fail it closed, by name, instead of letting RecordSnapshot discover it
// mid-session as an opaque column-does-not-exist error.
func TestVerifySchemaFailsClosedOnAStaleIndicatorColumn(t *testing.T) {
	var withoutTrendSign []string
	for _, c := range demoSnapshotIndicatorColumns {
		if c != "trend_sign" {
			withoutTrendSign = append(withoutTrendSign, c)
		}
	}
	s, err := NewPGStore(&fakeSchemaConn{tablesPresent: demoTables, columnsPresent: withoutTrendSign}, "v1")
	if err != nil {
		t.Fatalf("NewPGStore: %v", err)
	}
	err = s.VerifySchema(context.Background())
	if !errors.Is(err, ErrSchemaMissing) {
		t.Fatalf("want ErrSchemaMissing, got: %v", err)
	}
	if !strings.Contains(err.Error(), "trend_sign") {
		t.Fatalf("the missing COLUMN must be named, got: %v", err)
	}
	if !strings.Contains(err.Error(), "demo_snapshots") {
		t.Fatalf("the error must say WHICH table is stale, got: %v", err)
	}
}
