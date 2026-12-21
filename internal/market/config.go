package market

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

// DefaultFuturesConfigPath is the isolated Phase 4 market configuration.
// It is deliberately separate from configs/research.yaml and
// configs/assets.yaml so that the Futures market-data layer does not disturb
// the paused news consumers or the existing Spot research validation.
const DefaultFuturesConfigPath = "configs/market_futures.yaml"

// FuturesConfig is the isolated market-data configuration.
type FuturesConfig struct {
	ConfigVersion string `yaml:"config_version"`

	Identity struct {
		Exchange     string `yaml:"exchange"`
		MarketType   string `yaml:"market_type"`
		Symbol       string `yaml:"symbol"`
		ContractType string `yaml:"contract_type"`
		Environment  string `yaml:"environment"`
	} `yaml:"identity"`

	Collection struct {
		NativeTimeframe     string   `yaml:"native_timeframe"`
		AggregateTimeframes []string `yaml:"aggregate_timeframes"`
		PersistAggregates   bool     `yaml:"persist_aggregates"`
		TradeCandles        bool     `yaml:"trade_candles"`
		MarkCandles         bool     `yaml:"mark_candles"`
		FundingEvents       bool     `yaml:"funding_events"`
		OpenInterest        bool     `yaml:"open_interest"`
	} `yaml:"collection"`

	Backfill struct {
		CandleDays         int    `yaml:"candle_days"`
		OpenInterestDays   int    `yaml:"open_interest_days"`
		OpenInterestPeriod string `yaml:"open_interest_period"`
		FundingDays        int    `yaml:"funding_days"`
		BatchLimit         int    `yaml:"batch_limit"`
		RequestSpacingMS   int    `yaml:"request_spacing_ms"`
	} `yaml:"backfill"`

	Cadence struct {
		PollInterval         time.Duration `yaml:"poll_interval"`
		FinalityMargin       time.Duration `yaml:"finality_margin"`
		MaxRequestsPerMinute int           `yaml:"max_requests_per_minute"`
	} `yaml:"cadence"`

	Storage struct {
		WritesEnabled      bool   `yaml:"writes_enabled"`
		AllowedTargetClass string `yaml:"allowed_target_class"`
	} `yaml:"storage"`

	Limits struct {
		HTTPTimeout      time.Duration `yaml:"http_timeout"`
		MaxResponseBytes int64         `yaml:"max_response_bytes"`
		MaxRetries       int           `yaml:"max_retries"`
		MaxBackoff       time.Duration `yaml:"max_backoff"`
	} `yaml:"limits"`

	Path string `yaml:"-"`
	// SourceSHA256 is the hash of the exact bytes this configuration was
	// parsed from, set by LoadFuturesConfigBytes.
	SourceSHA256 string `yaml:"-"`
}

// ErrConfigInvalid is returned for any configuration that would widen scope.
var ErrConfigInvalid = errors.New("market: configuration is invalid")

// LoadFuturesConfig reads and validates the isolated market configuration.
// Configuration can narrow behaviour but can never widen the asset scope:
// symbol, market type, contract type and environment are checked against the
// package constants, so a configuration edit cannot introduce a second asset
// or turn Demo data into market history.
func LoadFuturesConfig(path string) (*FuturesConfig, error) {
	if path == "" {
		path = DefaultFuturesConfigPath
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s", ErrConfigInvalid, path)
	}
	var cfg FuturesConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("%w: %s is not valid YAML", ErrConfigInvalid, path)
	}
	cfg.Path = path
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate enforces scope and bounds.
func (c *FuturesConfig) Validate() error {
	if c.ConfigVersion == "" {
		return fmt.Errorf("%w: config_version is required", ErrConfigInvalid)
	}
	if c.Identity.Exchange != string(ExchangeBinance) {
		return fmt.Errorf("%w: exchange must be %q", ErrConfigInvalid, ExchangeBinance)
	}
	if c.Identity.MarketType != string(MarketTypeUSDMFutures) {
		return fmt.Errorf("%w: market_type must be %q", ErrConfigInvalid, MarketTypeUSDMFutures)
	}
	if err := RequireSymbolInScope(c.Identity.Symbol); err != nil {
		return fmt.Errorf("%w: %v", ErrConfigInvalid, err)
	}
	if c.Identity.ContractType != string(ActiveContractType()) {
		return fmt.Errorf("%w: contract_type must be %q", ErrConfigInvalid, string(ActiveContractType()))
	}
	if c.Identity.Environment != string(EnvironmentProductionPublic) {
		return fmt.Errorf("%w: environment must be %q; Demo execution data is never market history",
			ErrConfigInvalid, EnvironmentProductionPublic)
	}
	if c.Collection.NativeTimeframe != TF1m.Code {
		return fmt.Errorf("%w: native_timeframe must be %s", ErrConfigInvalid, TF1m.Code)
	}
	for _, code := range c.Collection.AggregateTimeframes {
		tf, err := ParseTimeframe(code)
		if err != nil {
			return fmt.Errorf("%w: %v", ErrConfigInvalid, err)
		}
		if tf.Code == TF1m.Code {
			return fmt.Errorf("%w: 1m is the native series, not an aggregate", ErrConfigInvalid)
		}
	}
	if c.Backfill.CandleDays <= 0 || c.Backfill.CandleDays > 365 {
		return fmt.Errorf("%w: backfill.candle_days must be between 1 and 365", ErrConfigInvalid)
	}
	if c.Backfill.OpenInterestDays < 0 || c.Backfill.OpenInterestDays > 30 {
		return fmt.Errorf("%w: backfill.open_interest_days must be between 0 and 30 (venue retention)", ErrConfigInvalid)
	}
	if c.Backfill.BatchLimit <= 0 || c.Backfill.BatchLimit > 1500 {
		return fmt.Errorf("%w: backfill.batch_limit must be between 1 and 1500", ErrConfigInvalid)
	}
	if c.Backfill.FundingDays < 0 || c.Backfill.FundingDays > 365 {
		return fmt.Errorf("%w: backfill.funding_days must be between 0 and 365", ErrConfigInvalid)
	}
	if c.Backfill.RequestSpacingMS < 0 || c.Backfill.RequestSpacingMS > 60000 {
		return fmt.Errorf("%w: backfill.request_spacing_ms must be between 0 and 60000", ErrConfigInvalid)
	}
	if c.Collection.OpenInterest {
		if _, err := ParseTimeframe(c.Backfill.OpenInterestPeriod); err != nil {
			return fmt.Errorf("%w: backfill.open_interest_period: %v", ErrConfigInvalid, err)
		}
		if c.Backfill.OpenInterestDays == 0 {
			return fmt.Errorf("%w: open_interest is enabled but open_interest_days is 0", ErrConfigInvalid)
		}
	}
	if c.Collection.FundingEvents && c.Backfill.FundingDays == 0 {
		return fmt.Errorf("%w: funding_events is enabled but funding_days is 0", ErrConfigInvalid)
	}
	if !c.Collection.TradeCandles && !c.Collection.MarkCandles &&
		!c.Collection.FundingEvents && !c.Collection.OpenInterest {
		return fmt.Errorf("%w: every collection stream is disabled; nothing would be collected", ErrConfigInvalid)
	}
	if c.Cadence.PollInterval <= 0 {
		return fmt.Errorf("%w: cadence.poll_interval must be positive", ErrConfigInvalid)
	}
	if c.Cadence.FinalityMargin < 0 {
		return fmt.Errorf("%w: cadence.finality_margin must not be negative", ErrConfigInvalid)
	}
	if c.Cadence.MaxRequestsPerMinute <= 0 {
		return fmt.Errorf("%w: cadence.max_requests_per_minute must be positive", ErrConfigInvalid)
	}
	if c.Limits.HTTPTimeout <= 0 || c.Limits.MaxResponseBytes <= 0 ||
		c.Limits.MaxRetries < 0 || c.Limits.MaxBackoff <= 0 {
		return fmt.Errorf("%w: limits must all be positive (max_retries may be zero)", ErrConfigInvalid)
	}
	switch c.Storage.AllowedTargetClass {
	case string(TargetApprovedDisposableTest):
	case string(TargetNeonCloud), string(TargetLocalDev):
		return fmt.Errorf("%w: storage.allowed_target_class %q is not writable in this phase",
			ErrConfigInvalid, c.Storage.AllowedTargetClass)
	default:
		return fmt.Errorf("%w: storage.allowed_target_class must be %q",
			ErrConfigInvalid, TargetApprovedDisposableTest)
	}
	return nil
}

// SeriesFor builds a validated series identity from the configuration.
func (c *FuturesConfig) SeriesFor(kind SeriesKind, timeframe string, source SourceKind, prov Provenance) (SeriesIdentity, error) {
	id := SeriesIdentity{
		Exchange: Exchange(c.Identity.Exchange), MarketType: MarketType(c.Identity.MarketType),
		Symbol: c.Identity.Symbol, ContractType: ContractType(c.Identity.ContractType),
		SeriesKind: kind, Timeframe: timeframe,
		Environment: Environment(c.Identity.Environment), SourceKind: source, Provenance: prov,
	}
	if err := id.Validate(); err != nil {
		return SeriesIdentity{}, err
	}
	return id, nil
}

// Plan converts the configuration into a backfill plan for estimation.
func (c *FuturesConfig) Plan() BackfillPlan {
	periodMinutes := 5
	if tf, err := ParseTimeframe(c.Backfill.OpenInterestPeriod); err == nil {
		periodMinutes = int(tf.Duration / time.Minute)
	}
	return BackfillPlan{
		Days:              c.Backfill.CandleDays,
		PersistAggregates: c.Collection.PersistAggregates,
		BothSeries:        c.Collection.TradeCandles && c.Collection.MarkCandles,
		OIDays:            c.Backfill.OpenInterestDays,
		OIPeriodMinutes:   periodMinutes,
	}
}

// LoadFuturesConfigBytes reads the configuration ONCE and returns the parsed
// configuration, those exact bytes and their SHA-256.
//
// Review finding BR-03: loading and hashing were two separate reads, so the
// bytes parsed into the configuration could differ from the bytes that were
// hashed and approved. One read removes that window entirely.
func LoadFuturesConfigBytes(path string) (*FuturesConfig, []byte, string, error) {
	if path == "" {
		path = DefaultFuturesConfigPath
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, "", fmt.Errorf("%w: cannot read %s", ErrConfigInvalid, path)
	}
	sum := sha256.Sum256(raw)
	digest := hex.EncodeToString(sum[:])

	var cfg FuturesConfig
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, nil, digest, fmt.Errorf("%w: %s is not valid YAML", ErrConfigInvalid, path)
	}
	cfg.Path = path
	cfg.SourceSHA256 = digest
	if err := cfg.Validate(); err != nil {
		return nil, nil, digest, err
	}
	return &cfg, raw, digest, nil
}
