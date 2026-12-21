package market

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

// The executable migration set is EXACTLY 0001-0004.
//
// The migrator applies every .sql file in its directory, so a draft that is
// merely "not approved" in prose would still be applied the moment it landed
// in migrations/sql. The 0005 recording draft and the 0006 TradFi asset draft
// are therefore kept OUTSIDE that directory, and this test is what keeps them
// there: a drop-in is a failing test, not a silent schema change.
func TestExecutableMigrationSetIsExactlyTheFourAppliedFiles(t *testing.T) {
	entries, err := os.ReadDir(migrationsDir)
	if err != nil {
		t.Fatalf("read %s: %v", migrationsDir, err)
	}
	var got []string
	for _, e := range entries {
		if e.IsDir() {
			t.Fatalf("migrations/sql must hold migration files only, found the directory %q", e.Name())
		}
		got = append(got, e.Name())
	}
	sort.Strings(got)
	want := []string{
		"0001_phase0_init.sql", "0002_news_intelligence.sql",
		"0003_notification_outbox.sql", "0004_market_data.sql",
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("the executable migration set must be exactly %v, got %v: anything else in this directory "+
			"is applied by the migrator", want, got)
	}
}

// 0004 is IMMUTABLE. It is already applied, its checksum is pinned in code and
// compared read-only against schema_migrations, and the active-asset change
// does not touch it: the historical BTCUSDT rows keep their own identity and
// units, which is exactly what its CHECK constraints encode.
func TestTheAppliedMarketMigrationIsUnchangedByTheAssetChange(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(migrationsDir, "0004_market_data.sql"))
	if err != nil {
		t.Fatalf("read 0004: %v", err)
	}
	sum := sha256.Sum256(raw)
	if got := hex.EncodeToString(sum[:]); got != MarketMigrationSHA256 {
		t.Fatalf("0004 changed: got %s, want the pinned %s; the applied migration is immutable and the "+
			"active-asset change must not edit it", got, MarketMigrationSHA256)
	}
	body := string(raw)
	for _, invariant := range []string{"CHECK (symbol = 'BTCUSDT')", "CHECK (contract_type = 'PERPETUAL')"} {
		if !strings.Contains(body, invariant) {
			t.Fatalf("0004 must keep %q: the stored history is BTCUSDT PERPETUAL and is read in its own "+
				"units, never relabelled as the active asset", invariant)
		}
	}
}

// The drafts exist, stay where they are, and stay unapproved.
func TestTheAssetDraftStaysOutsideExecutableDiscovery(t *testing.T) {
	const draft = "../../migrations/drafts/0006_tradfi_asset_draft.sql"
	raw, err := os.ReadFile(draft)
	if err != nil {
		t.Fatalf("read the 0006 draft: %v", err)
	}
	if len(raw) == 0 {
		t.Fatal("the 0006 draft is empty")
	}
	if _, err := os.Stat(filepath.Join(migrationsDir, "0006_tradfi_asset_draft.sql")); err == nil {
		t.Fatal("the 0006 draft must not be in migrations/sql: the migrator applies every file there, and " +
			"no Owner approval exists to apply this schema")
	}
	body := string(raw)
	if !strings.Contains(body, "DRAFT") {
		t.Fatal("the 0006 draft must state on its face that it is a draft")
	}
	// A draft that silently rewrote applied history would be a migration, not a
	// draft. It may create its own objects and nothing else. Prose is stripped
	// first: the draft's own header says it "truncates nothing", and a comment
	// is not an executable statement.
	executable := strings.ToUpper(stripSQLProse(body))
	for _, forbidden := range []string{"DROP TABLE", "DROP INDEX", "DROP COLUMN", "TRUNCATE",
		"DELETE FROM", "UPDATE MARKET_", "INSERT INTO MARKET_"} {
		if strings.Contains(executable, forbidden) {
			t.Fatalf("the 0006 draft must not contain %q: it writes no row and drops nothing", forbidden)
		}
	}
	// The draft DOES widen symbol and contract-type CHECK constraints, because
	// 0004 is immutable and pins BTCUSDT/PERPETUAL. That is precisely why it is
	// a draft awaiting its own Owner decision rather than a migration — and why
	// every ALTER in it must be constraint work only, never column or data work.
	for _, stmt := range strings.Split(executable, ";") {
		stmt = strings.TrimSpace(stmt)
		if !strings.HasPrefix(stmt, "ALTER TABLE") {
			continue
		}
		if !strings.Contains(stmt, "CONSTRAINT") {
			t.Fatalf("an ALTER in the 0006 draft must be constraint work only, got: %s", stmt)
		}
	}
	if !strings.Contains(executable, "ADD CONSTRAINT") {
		t.Fatal("the 0006 draft is expected to widen the asset CHECK constraints; if it no longer does, " +
			"this test and the draft have diverged")
	}
}

// No code may point a migrator at a drafts directory. The guard above is only
// as good as the directory every migrator is actually given.
func TestNoMigratorIsPointedAtTheDraftsDirectory(t *testing.T) {
	roots := []string{"../../cmd", "../../internal"}
	for _, root := range roots {
		err := filepath.Walk(root, func(path string, info os.FileInfo, err error) error {
			if err != nil || info.IsDir() || !strings.HasSuffix(path, ".go") {
				return err
			}
			if strings.HasSuffix(path, "_test.go") {
				return nil
			}
			raw, rerr := os.ReadFile(path)
			if rerr != nil {
				return rerr
			}
			for _, line := range strings.Split(string(raw), "\n") {
				code, _, _ := strings.Cut(line, "//")
				if strings.Contains(code, `"migrations/drafts"`) ||
					strings.Contains(code, `migrations", "drafts"`) {
					return &discoveryError{path: path, line: strings.TrimSpace(line)}
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("a migrator directory must never be migrations/drafts: %v", err)
		}
	}
}

type discoveryError struct{ path, line string }

func (e *discoveryError) Error() string { return e.path + ": " + e.line }
