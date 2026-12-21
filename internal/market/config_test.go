package market

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const repoConfigPath = "../../configs/market_futures.yaml"

func TestShippedFuturesConfigIsValidAndInScope(t *testing.T) {
	cfg, err := LoadFuturesConfig(repoConfigPath)
	if err != nil {
		t.Fatalf("shipped configuration must load: %v", err)
	}
	if cfg.Identity.Symbol != ActiveSymbol() || cfg.Identity.ContractType != string(ActiveContractType()) {
		t.Fatalf("unexpected identity: %+v", cfg.Identity)
	}
	if cfg.Storage.WritesEnabled {
		t.Fatal("the shipped configuration must keep the write pipeline off")
	}
	// 25 days, not 30: the venue refused a 30-day startTime with HTTP 400
	// code -1130 on 2026-12-08, and the configuration follows the measurement.
	if cfg.Backfill.CandleDays != 90 || cfg.Backfill.OpenInterestDays != 25 {
		t.Fatalf("unexpected backfill horizons: %+v", cfg.Backfill)
	}
	if cfg.Backfill.OpenInterestDays > 30 {
		t.Fatal("open-interest horizon must never exceed the venue's retention")
	}
	plan := cfg.Plan()
	rows := EstimateRows(plan)
	if rows.Base1mTotal != 259200 || rows.AggregateTotal != 74520 {
		t.Fatalf("configuration-derived estimate = %s", rows)
	}

	series, err := cfg.SeriesFor(SeriesKindTrade, TF1m.Code, SourceRESTPublic, ProvenanceNative)
	if err != nil {
		t.Fatalf("series from configuration rejected: %v", err)
	}
	if series.Environment != EnvironmentProductionPublic {
		t.Fatalf("series environment = %s", series.Environment)
	}
}

func TestShippedConfigKeepsTradingOffAndMatchesActiveResearch(t *testing.T) {
	raw, err := os.ReadFile(repoConfigPath)
	if err != nil {
		t.Fatal(err)
	}
	body := strings.ToLower(string(raw))
	for _, forbidden := range []string{"leverage", "margin_type", "order", "live_trading: true",
		"paper", "api_key", "secret", "token"} {
		if strings.Contains(body, forbidden+":") {
			t.Fatalf("market configuration must not carry a %q setting", forbidden)
		}
	}
	// The active research and collection symbols must agree.
	research, err := os.ReadFile(filepath.Join("../../configs", "research.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	rbody := string(research)
	if !strings.Contains(rbody, "symbol: XAUUSDT") {
		t.Fatal("research.yaml should still declare the XAUUSDT research symbol")
	}
	if strings.Contains(rbody, "futures_usdm") {
		t.Fatal("the Futures market type must not have leaked into research.yaml")
	}
	assets, err := os.ReadFile(filepath.Join("../../configs", "assets.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	abody := string(assets)
	if strings.Contains(abody, "SOLUSDT") {
		t.Fatal("SOLUSDT must not appear in the asset registry")
	}
	if !strings.Contains(abody, "symbol: XAUUSDT\n    enabled: true") || !strings.Contains(abody, "symbol: BTCUSDT\n    enabled: false") {
		t.Fatal("active registry mismatch")
	}
}

func TestConfigCannotWidenScope(t *testing.T) {
	load := func(t *testing.T, body string) error {
		t.Helper()
		p := filepath.Join(t.TempDir(), "market.yaml")
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
		_, err := LoadFuturesConfig(p)
		return err
	}
	base := `config_version: "t"
identity:
  exchange: binance
  market_type: futures_usdm
  symbol: XAUUSDT
  contract_type: TRADIFI_PERPETUAL
  environment: production_public
collection:
  native_timeframe: 1m
  aggregate_timeframes: [5m]
  persist_aggregates: true
  trade_candles: true
  mark_candles: true
backfill:
  candle_days: 90
  open_interest_days: 30
  open_interest_period: 5m
  funding_days: 90
  batch_limit: 1000
  request_spacing_ms: 250
cadence:
  poll_interval: 1m
  finality_margin: 5s
  max_requests_per_minute: 60
storage:
  writes_enabled: false
  allowed_target_class: approved_disposable_test
limits:
  http_timeout: 25s
  max_response_bytes: 1048576
  max_retries: 2
  max_backoff: 30s
`
	if err := load(t, base); err != nil {
		t.Fatalf("baseline configuration must be valid: %v", err)
	}

	cases := map[string]string{
		"second asset":         strings.Replace(base, "symbol: XAUUSDT", "symbol: SOLUSDT", 1),
		"spot market":          strings.Replace(base, "market_type: futures_usdm", "market_type: spot", 1),
		"dated contract":       strings.Replace(base, "contract_type: TRADIFI_PERPETUAL", "contract_type: CURRENT_QUARTER", 1),
		"demo as history":      strings.Replace(base, "environment: production_public", "environment: demo_execution", 1),
		"neon as write target": strings.Replace(base, "allowed_target_class: approved_disposable_test", "allowed_target_class: neon_cloud", 1),
		"dev as write target":  strings.Replace(base, "allowed_target_class: approved_disposable_test", "allowed_target_class: local_dev", 1),
		"oi beyond retention":  strings.Replace(base, "open_interest_days: 30", "open_interest_days: 90", 1),
		"1m as aggregate":      strings.Replace(base, "aggregate_timeframes: [5m]", "aggregate_timeframes: [1m]", 1),
		"unsupported tf":       strings.Replace(base, "aggregate_timeframes: [5m]", "aggregate_timeframes: [3m]", 1),
		"absurd horizon":       strings.Replace(base, "candle_days: 90", "candle_days: 4000", 1),
	}
	for name, body := range cases {
		if err := load(t, body); !errors.Is(err, ErrConfigInvalid) {
			t.Fatalf("configuration %q must be rejected, got %v", name, err)
		}
	}
}
