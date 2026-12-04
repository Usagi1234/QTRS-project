package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeTempConfig(t *testing.T, body string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "research.yaml")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatalf("write temp config: %v", err)
	}
	return path
}

func baseYAML() string {
	return `
config_version: "0.1.0"
market:
  exchange: binance_public
  symbol: BTCUSDT
  timeframes: [15m, 1h]
prediction:
  interval: 15m
  horizon_bars: 4
  confidence_threshold: 0.80
  feature_version: "v0"
  label_version: "v0"
paper:
  initial_capital_thb: 1000
  max_positions: 1
  risk_per_trade: 0.01
  fee_rate_per_side: 0.001
  slippage_per_side: 0.0005
  leverage: 1
  allow_short: false
notification:
  summary_interval: 1h
  daily_report: "00:05"
  timezone: Asia/Bangkok
time:
  storage_timezone: UTC
  report_timezone: Asia/Bangkok
live_trading:
  enabled: false
experiment:
  protocol_doc: docs/EXPERIMENT_PROTOCOL.md
  require_version_lock: true
`
}

func TestLoadAcceptsResearchDefaults(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@localhost:5432/qtrs_dev?sslmode=disable")
	t.Setenv("HTTP_ADDR", "127.0.0.1:8080")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.ConfigVersion != "0.1.0" {
		t.Fatalf("config_version = %q", cfg.ConfigVersion)
	}
	if cfg.LiveTrading.Enabled {
		t.Fatal("expected live trading disabled")
	}
	if cfg.HTTPAddr != DefaultHTTPAddr {
		t.Fatalf("HTTPAddr=%q", cfg.HTTPAddr)
	}
	if cfg.Time.StorageTimezone != "UTC" {
		t.Fatalf("storage tz = %q", cfg.Time.StorageTimezone)
	}
	if cfg.Notification.Timezone != ReportTimezone {
		t.Fatalf("notification tz = %q", cfg.Notification.Timezone)
	}
}

func TestValidateRejectsLiveTradingEnabledEnv(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "true")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error when live trading enabled")
	}
}

func TestValidateRejectsLiveTradingEnabledYAML(t *testing.T) {
	body := strings.Replace(baseYAML(), "enabled: false", "enabled: true", 1)
	path := writeTempConfig(t, body)
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected YAML live trading rejection")
	}
}

func TestValidateRejectsInvalidLiveTradingEnv(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "maybe")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected invalid boolean rejection")
	}
}

func TestValidateRejectsMissingConfig(t *testing.T) {
	path := writeTempConfig(t, "live_trading:\n  enabled: false\n")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected missing config_version error")
	}
}

func TestValidateRejectsBadHTTPAddr(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("HTTP_ADDR", "not-a-host-port")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected HTTP_ADDR validation error")
	}
}

func TestValidateRejectsBadHTTPTimeout(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("HTTP_SHUTDOWN_TIMEOUT", "0s")
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected timeout validation error")
	}
}

func TestValidateRejectsLeverage(t *testing.T) {
	body := `
config_version: "0.1.0"
paper:
  leverage: 2
  allow_short: false
time:
  storage_timezone: UTC
  report_timezone: Asia/Bangkok
notification:
  timezone: Asia/Bangkok
live_trading:
  enabled: false
`
	path := writeTempConfig(t, body)
	_, err := Load(path)
	if err == nil {
		t.Fatal("expected leverage validation error")
	}
}

func TestDatabaseURLForEnvRequiresDSN(t *testing.T) {
	cfg := &Config{}
	if _, err := cfg.DatabaseURLForEnv(false); err == nil {
		t.Fatal("expected missing DATABASE_URL error")
	}
	cfg.TestDatabaseURL = "postgres://qtrs:qtrs@localhost:5432/qtrs_test?sslmode=disable"
	if _, err := cfg.DatabaseURLForEnv(true); err == nil {
		t.Fatal("expected isolation rejection without DATABASE_URL and approval")
	}
	t.Setenv("QTRS_TEST_DB_APPROVED_IDENTITY", "127.0.0.1:5432/qtrs_test/qtrs")
	cfg.DatabaseURL = "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable"
	cfg.TestDatabaseURL = "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_test?sslmode=disable"
	url, err := cfg.DatabaseURLForEnv(true)
	if err != nil {
		t.Fatalf("DatabaseURLForEnv(test): %v", err)
	}
	if url != cfg.TestDatabaseURL {
		t.Fatalf("got %q", url)
	}
}

func TestRejectTestDatabasePointingAtDev(t *testing.T) {
	t.Setenv("QTRS_TEST_DB_APPROVED_IDENTITY", "127.0.0.1:5433/qtrs_dev/qtrs")
	cfg := &Config{
		DatabaseURL:     "postgres://qtrs:qtrs@localhost:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL: "postgres://qtrs:qtrs@localhost:5433/qtrs_dev?sslmode=disable",
	}
	if err := cfg.RequireIsolatedTestDatabase(); err == nil {
		t.Fatal("expected isolation error")
	}
}

func TestRejectSharedTestDatabaseWithoutSeparation(t *testing.T) {
	t.Setenv("QTRS_TEST_DB_APPROVED_IDENTITY", "127.0.0.1:5432/qtrs_test/qtrs")
	cfg := &Config{
		DatabaseURL:     "postgres://qtrs:qtrs@localhost:5432/qtrs_test?sslmode=disable",
		TestDatabaseURL: "postgres://qtrs:qtrs@localhost:5432/qtrs_test?sslmode=disable",
	}
	if err := cfg.RequireIsolatedTestDatabase(); err == nil {
		t.Fatal("expected shared test DB rejection")
	}
}

func TestRequireIsolatedApprovedDisposable(t *testing.T) {
	t.Setenv("QTRS_TEST_DB_APPROVED_IDENTITY", "127.0.0.1:5433/qtrs_test/qtrs")
	cfg := &Config{
		DatabaseURL:     "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_dev?sslmode=disable",
		TestDatabaseURL: "postgres://qtrs:qtrs@127.0.0.1:5433/qtrs_test?sslmode=disable",
	}
	if err := cfg.RequireIsolatedTestDatabase(); err != nil {
		t.Fatalf("unexpected isolation error: %v", err)
	}
}

func TestLoadRepoResearchConfig(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, "configs", "research.yaml")
	t.Setenv("LIVE_TRADING_ENABLED", "false")

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load repo config: %v", err)
	}
	if cfg.Market.Symbol != "BTCUSDT" {
		t.Fatalf("symbol = %q", cfg.Market.Symbol)
	}
	if cfg.LiveTrading.Enabled {
		t.Fatal("repo config must keep live trading disabled")
	}
}

func TestParseBoolStrict(t *testing.T) {
	if _, err := ParseBoolStrict("yes"); err != nil {
		t.Fatal(err)
	}
	if _, err := ParseBoolStrict("nope"); err == nil {
		t.Fatal("expected error")
	}
}

func TestSlotAndReviewerEnvOverlay(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@localhost:5432/qtrs_dev?sslmode=disable")
	t.Setenv("HTTP_ADDR", "127.0.0.1:8080")
	t.Setenv("QTRS_SLOT_LEDGER_DIR", "/tmp/qtrs-slot-ledger")
	t.Setenv("QTRS_REVIEWER_BASE_URL", "http://127.0.0.1:8080")
	t.Setenv("QTRS_REVIEWER_TOKEN", "tok")
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.SlotLedgerDir != "/tmp/qtrs-slot-ledger" {
		t.Fatalf("SlotLedgerDir=%q", cfg.SlotLedgerDir)
	}
	if cfg.ReviewerBaseURL != "http://127.0.0.1:8080" {
		t.Fatalf("ReviewerBaseURL=%q", cfg.ReviewerBaseURL)
	}
	if cfg.ReviewerToken != "tok" {
		t.Fatalf("ReviewerToken empty/mismatched")
	}
}
