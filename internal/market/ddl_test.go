package market

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

const migrationsDir = "../../migrations/sql"

// appliedChecksums pins the migrations that were already applied before the
// market work. If any of these changes, the migrator would refuse to run and
// the applied history would be invalidated, so the test fails loudly.
var appliedChecksums = map[string]string{
	"0001_phase0_init.sql":         "c0fe44d601709ea6863c24caaa29f7f0166a515f17b1bf58edf2f195c73711c4",
	"0002_news_intelligence.sql":   "66b7634f9f800033c92f0b5ee291a1db8a06b2c3fbfd9b77f60f9c39ee953c00",
	"0003_notification_outbox.sql": "808c33fd70967443aa6db8771536100bc38c22d750d1ca25ac0d85c3d5b2422c",
}

func readMigration(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
	if err != nil {
		t.Fatalf("read %s: %v", name, err)
	}
	return string(raw)
}

func TestPreExistingMigrationChecksumsUnchanged(t *testing.T) {
	for name, want := range appliedChecksums {
		raw, err := os.ReadFile(filepath.Join(migrationsDir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		sum := sha256.Sum256(raw)
		if got := hex.EncodeToString(sum[:]); got != want {
			t.Fatalf("migration %s checksum changed: got %s, want %s (editing an applied migration breaks the migrator)", name, got, want)
		}
	}
}

func TestMarketMigrationIsAdditiveOnly(t *testing.T) {
	body := readMigration(t, "0004_market_data.sql")

	for _, forbidden := range []string{"ALTER TABLE", "DROP TABLE", "DROP INDEX", "DROP COLUMN", "TRUNCATE", "DELETE FROM", "UPDATE "} {
		if strings.Contains(strings.ToUpper(body), forbidden) {
			t.Fatalf("market migration must be additive only, found %q", forbidden)
		}
	}
	// It must not touch any pre-existing table.
	for _, existing := range []string{"schema_meta", "worker_heartbeats", "openbot_intel_raw_reports",
		"openbot_intel_reports", "openbot_intel_items", "openbot_intel_item_report_links", "notification_outbox"} {
		if strings.Contains(body, existing) {
			t.Fatalf("market migration references the pre-existing table %q; Phase 3 and news objects must not be touched", existing)
		}
	}
	// Every created table belongs to the market namespace.
	create := regexp.MustCompile(`CREATE TABLE IF NOT EXISTS ([a-z_]+)`)
	tables := create.FindAllStringSubmatch(body, -1)
	if len(tables) < 8 {
		t.Fatalf("expected the full market schema, found %d tables", len(tables))
	}
	for _, m := range tables {
		if !strings.HasPrefix(m[1], "market_") {
			t.Fatalf("table %q is outside the market_ namespace", m[1])
		}
	}
}

func TestMarketMigrationUsesExactNumericsAndUTCTimestamps(t *testing.T) {
	// Strip line comments and quoted strings first: prose such as "not real
	// volume" must not be mistaken for a REAL column type.
	body := strings.ToUpper(stripSQLProse(readMigration(t, "0004_market_data.sql")))
	for _, inexact := range []string{"DOUBLE PRECISION", " REAL", "FLOAT", "MONEY"} {
		if strings.Contains(body, inexact) {
			t.Fatalf("market DDL must not use the inexact type %q for prices or quantities", inexact)
		}
	}
	if strings.Contains(body, "TIMESTAMP WITHOUT TIME ZONE") || regexp.MustCompile(`TIMESTAMP[^T]`).MatchString(strings.ReplaceAll(body, "TIMESTAMPTZ", "")) {
		t.Fatal("market DDL must use TIMESTAMPTZ for every timestamp")
	}
	if !strings.Contains(body, "NUMERIC(38, 12)") {
		t.Fatal("prices and quantities must be NUMERIC with an explicit scale")
	}
	if !strings.Contains(body, "NUMERIC(38, 18)") {
		t.Fatal("funding rate must keep a wide exact scale")
	}
}

// stripSQLProse removes "--" line comments and single-quoted literals so that
// type checks look only at executable DDL.
func stripSQLProse(sql string) string {
	var b strings.Builder
	for _, line := range strings.Split(sql, "\n") {
		if i := strings.Index(line, "--"); i >= 0 {
			line = line[:i]
		}
		for {
			start := strings.IndexByte(line, '\'')
			if start < 0 {
				break
			}
			end := strings.IndexByte(line[start+1:], '\'')
			if end < 0 {
				line = line[:start]
				break
			}
			line = line[:start] + line[start+1+end+1:]
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	return b.String()
}

func TestMarketMigrationEncodesScopeAndSeparationInvariants(t *testing.T) {
	body := readMigration(t, "0004_market_data.sql")
	required := []string{
		"CHECK (symbol = 'BTCUSDT')",
		"CHECK (contract_type = 'PERPETUAL')",
		"CHECK (market_type = 'futures_usdm')",
		"CHECK (environment = 'production_public')",
		"series_kind IN ('trade', 'mark')",
		"settlement_kind IN ('settled', 'estimated')",
		"unit IN ('base_contracts', 'quote_usdt')",
		"provenance IN ('native', 'derived')",
		"close_time_exclusive_utc",
		"availability_at_utc",
		"superseded_at_utc",
	}
	for _, r := range required {
		if !strings.Contains(body, r) {
			t.Fatalf("market DDL is missing the invariant %q", r)
		}
	}
	// Trade and mark candles must be separate tables, and the mark table must
	// have no volume column at all.
	if !strings.Contains(body, "CREATE TABLE IF NOT EXISTS market_trade_candles") ||
		!strings.Contains(body, "CREATE TABLE IF NOT EXISTS market_mark_candles") {
		t.Fatal("trade and mark candles must live in separate tables")
	}
	markStart := strings.Index(body, "CREATE TABLE IF NOT EXISTS market_mark_candles")
	markEnd := strings.Index(body[markStart:], ");") + markStart
	markBody := body[markStart:markEnd]
	for _, vol := range []string{"base_volume", "quote_volume", "trade_count", "taker_buy"} {
		if strings.Contains(markBody, vol) {
			t.Fatalf("mark candle table must not carry %q: mark price klines have no traded volume", vol)
		}
	}
	// Open interest observations and aggregates must be distinct tables.
	if !strings.Contains(body, "market_open_interest_observations") ||
		!strings.Contains(body, "market_open_interest_aggregates") {
		t.Fatal("open-interest observations and aggregates must be separate tables")
	}
}
