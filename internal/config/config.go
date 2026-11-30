package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

const (
	DefaultConfigPath = "configs/research.yaml"
	StorageTimezone   = "UTC"
	ReportTimezone    = "Asia/Bangkok"
)

// Config is the versioned research configuration loaded from YAML and env.
type Config struct {
	ConfigVersion string             `yaml:"config_version"`
	Market        MarketConfig       `yaml:"market"`
	Prediction    PredictionConfig   `yaml:"prediction"`
	Paper         PaperConfig        `yaml:"paper"`
	Notification  NotificationConfig `yaml:"notification"`
	Time          TimeConfig         `yaml:"time"`
	LiveTrading   LiveTradingConfig  `yaml:"live_trading"`
	Experiment    ExperimentConfig   `yaml:"experiment"`

	AppEnv            string `yaml:"-"`
	LogLevel          string `yaml:"-"`
	DatabaseURL       string `yaml:"-"`
	TestDatabaseURL   string `yaml:"-"`
	DiscordWebhookURL string `yaml:"-"`
	ConfigPath        string `yaml:"-"`
}

type MarketConfig struct {
	Exchange   string   `yaml:"exchange"`
	Symbol     string   `yaml:"symbol"`
	Timeframes []string `yaml:"timeframes"`
}

type PredictionConfig struct {
	Interval             string  `yaml:"interval"`
	HorizonBars          int     `yaml:"horizon_bars"`
	ConfidenceThreshold  float64 `yaml:"confidence_threshold"`
	FeatureVersion       string  `yaml:"feature_version"`
	LabelVersion         string  `yaml:"label_version"`
}

type PaperConfig struct {
	InitialCapitalTHB float64 `yaml:"initial_capital_thb"`
	MaxPositions      int     `yaml:"max_positions"`
	RiskPerTrade      float64 `yaml:"risk_per_trade"`
	FeeRatePerSide    float64 `yaml:"fee_rate_per_side"`
	SlippagePerSide   float64 `yaml:"slippage_per_side"`
	Leverage          int     `yaml:"leverage"`
	AllowShort        bool    `yaml:"allow_short"`
}

type NotificationConfig struct {
	SummaryInterval string `yaml:"summary_interval"`
	DailyReport     string `yaml:"daily_report"`
	Timezone        string `yaml:"timezone"`
}

type TimeConfig struct {
	StorageTimezone string `yaml:"storage_timezone"`
	ReportTimezone  string `yaml:"report_timezone"`
}

type LiveTradingConfig struct {
	Enabled bool `yaml:"enabled"`
}

type ExperimentConfig struct {
	ProtocolDoc        string `yaml:"protocol_doc"`
	RequireVersionLock bool   `yaml:"require_version_lock"`
}

// Load reads YAML from path (or QTRS_CONFIG / default) and overlays environment variables.
func Load(path string) (*Config, error) {
	if path == "" {
		path = os.Getenv("QTRS_CONFIG")
	}
	if path == "" {
		path = DefaultConfigPath
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}
	cfg.ConfigPath = path
	cfg.applyEnv()

	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyEnv() {
	c.AppEnv = envOr("APP_ENV", "development")
	c.LogLevel = envOr("LOG_LEVEL", "info")
	c.DatabaseURL = os.Getenv("DATABASE_URL")
	c.TestDatabaseURL = os.Getenv("TEST_DATABASE_URL")
	c.DiscordWebhookURL = os.Getenv("DISCORD_WEBHOOK_URL")

	if v, ok := os.LookupEnv("LIVE_TRADING_ENABLED"); ok {
		c.LiveTrading.Enabled = parseBool(v)
	}
}

// Validate enforces Phase 0 safety and timezone conventions.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.ConfigVersion) == "" {
		return fmt.Errorf("config_version is required")
	}
	if c.LiveTrading.Enabled {
		return fmt.Errorf("live trading must remain disabled (live_trading.enabled=false / LIVE_TRADING_ENABLED=false)")
	}
	if c.Paper.AllowShort {
		return fmt.Errorf("short selling is out of scope (paper.allow_short must be false)")
	}
	if c.Paper.Leverage != 1 {
		return fmt.Errorf("leverage must be 1 for spot research")
	}

	storageTZ := c.Time.StorageTimezone
	if storageTZ == "" {
		storageTZ = StorageTimezone
	}
	if !strings.EqualFold(storageTZ, StorageTimezone) {
		return fmt.Errorf("time.storage_timezone must be UTC, got %q", storageTZ)
	}

	reportTZ := c.Time.ReportTimezone
	if reportTZ == "" {
		reportTZ = ReportTimezone
	}
	if reportTZ != ReportTimezone {
		return fmt.Errorf("time.report_timezone must be %s, got %q", ReportTimezone, reportTZ)
	}
	if c.Notification.Timezone != "" && c.Notification.Timezone != ReportTimezone {
		return fmt.Errorf("notification.timezone must be %s, got %q", ReportTimezone, c.Notification.Timezone)
	}

	if _, err := time.LoadLocation(ReportTimezone); err != nil {
		return fmt.Errorf("load report timezone: %w", err)
	}
	return nil
}

// DatabaseURLForEnv returns the development or test DSN.
func (c *Config) DatabaseURLForEnv(useTest bool) (string, error) {
	if useTest {
		if c.TestDatabaseURL == "" {
			return "", fmt.Errorf("TEST_DATABASE_URL is not set")
		}
		return c.TestDatabaseURL, nil
	}
	if c.DatabaseURL == "" {
		return "", fmt.Errorf("DATABASE_URL is not set")
	}
	return c.DatabaseURL, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func parseBool(v string) bool {
	b, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return false
	}
	return b
}
