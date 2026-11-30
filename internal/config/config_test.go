package config

import (
	"os"
	"path/filepath"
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
	if cfg.Time.StorageTimezone != "UTC" {
		t.Fatalf("storage tz = %q", cfg.Time.StorageTimezone)
	}
	if cfg.Notification.Timezone != ReportTimezone {
		t.Fatalf("notification tz = %q", cfg.Notification.Timezone)
	}
}

func TestValidateRejectsLiveTradingEnabled(t *testing.T) {
	path := writeTempConfig(t, baseYAML())
	t.Setenv("LIVE_TRADING_ENABLED", "true")

	_, err := Load(path)
	if err == nil {
		t.Fatal("expected error when live trading enabled")
	}
}

func TestValidateRejectsLeverage(t *testing.T) {
	body := baseYAML()
	body = `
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
	url, err := cfg.DatabaseURLForEnv(true)
	if err != nil {
		t.Fatalf("DatabaseURLForEnv(test): %v", err)
	}
	if url != cfg.TestDatabaseURL {
		t.Fatalf("got %q", url)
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
