package config

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"qtrs/internal/testdb"
)

const (
	DefaultConfigPath      = "configs/research.yaml"
	DefaultAssetsPath      = "configs/assets.yaml"
	StorageTimezone        = "UTC"
	ReportTimezone         = "Asia/Bangkok"
	DefaultHTTPAddr        = "127.0.0.1:8080"
	DefaultReadTimeout     = 10 * time.Second
	DefaultWriteTimeout    = 10 * time.Second
	DefaultIdleTimeout     = 60 * time.Second
	DefaultShutdownTimeout = 15 * time.Second
	DefaultReadyTimeout    = 2 * time.Second
	DefaultMaxBodyBytes    = int64(1048576)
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
	AssetsPath        string `yaml:"-"`

	HTTPAddr            string        `yaml:"-"`
	HTTPReadTimeout     time.Duration `yaml:"-"`
	HTTPWriteTimeout    time.Duration `yaml:"-"`
	HTTPIdleTimeout     time.Duration `yaml:"-"`
	HTTPShutdownTimeout time.Duration `yaml:"-"`
	ReadyCheckTimeout   time.Duration `yaml:"-"`
	HTTPMaxBodyBytes    int64         `yaml:"-"`

	AuthCredentials []AgentCredential `yaml:"-"`
	AssetRegistry   *AssetRegistry    `yaml:"-"`

	// Phase 3 notification / delivery overlays (default off).
	NotificationOutboxEnabled   bool   `yaml:"-"`
	NotificationDispatchEnabled bool   `yaml:"-"`
	NotificationDispatchAllowEventKey string `yaml:"-"`
	DiscordExpectedChannelID    string `yaml:"-"`
	DeliveryBaseURL             string `yaml:"-"`
	DeliveryToken               string `yaml:"-"`
	SpoolDir                    string `yaml:"-"`
	SlotLedgerDir               string `yaml:"-"`
	SessionDir                  string `yaml:"-"`
	SessionMaxItems             int    `yaml:"-"`
	SessionLateness             string `yaml:"-"` // duration string, e.g. 15m; ceiling-enforced in delivery
	ReviewerBaseURL             string `yaml:"-"`
	ReviewerToken               string `yaml:"-"`
}

// AgentCredential binds a bearer token to a server-side agent identity and role.
type AgentCredential struct {
	AgentID string
	Role    string
	Token   string
}

type MarketConfig struct {
	Exchange   string   `yaml:"exchange"`
	Symbol     string   `yaml:"symbol"`
	Timeframes []string `yaml:"timeframes"`
}

type PredictionConfig struct {
	Interval            string  `yaml:"interval"`
	HorizonBars         int     `yaml:"horizon_bars"`
	ConfidenceThreshold float64 `yaml:"confidence_threshold"`
	FeatureVersion      string  `yaml:"feature_version"`
	LabelVersion        string  `yaml:"label_version"`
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
// The Go loader does not load .env files automatically; export variables or use a process manager.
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
		return nil, fmt.Errorf("parse config %q: invalid YAML", path)
	}
	cfg.ConfigPath = path
	if err := cfg.applyEnv(); err != nil {
		return nil, err
	}
	if err := cfg.loadAssets(); err != nil {
		return nil, err
	}
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyEnv() error {
	c.AppEnv = envOr("APP_ENV", "development")
	c.LogLevel = envOr("LOG_LEVEL", "info")
	c.DatabaseURL = os.Getenv("DATABASE_URL")
	c.TestDatabaseURL = os.Getenv("TEST_DATABASE_URL")
	c.DiscordWebhookURL = os.Getenv("DISCORD_WEBHOOK_URL")
	c.DeliveryBaseURL = envOr("QTRS_DELIVERY_BASE_URL", "http://127.0.0.1:8080")
	c.DeliveryToken = os.Getenv("QTRS_DELIVERY_TOKEN")
	c.SpoolDir = os.Getenv("QTRS_SPOOL_DIR")
	c.SlotLedgerDir = os.Getenv("QTRS_SLOT_LEDGER_DIR")
	c.SessionDir = os.Getenv("QTRS_SESSION_DIR")
	if v := strings.TrimSpace(os.Getenv("QTRS_SESSION_MAX_ITEMS")); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("QTRS_SESSION_MAX_ITEMS: %w", err)
		}
		c.SessionMaxItems = n
	}
	c.SessionLateness = strings.TrimSpace(os.Getenv("QTRS_SESSION_LATENESS"))
	if mode := strings.TrimSpace(os.Getenv("QTRS_PRECHECK_MODE")); strings.EqualFold(mode, "off") {
		return fmt.Errorf("QTRS_PRECHECK_MODE=off forbidden")
	}
	c.ReviewerBaseURL = envOr("QTRS_REVIEWER_BASE_URL", "http://127.0.0.1:8080")
	c.ReviewerToken = os.Getenv("QTRS_REVIEWER_TOKEN")
	if v, ok := os.LookupEnv("QTRS_NOTIFICATION_OUTBOX_ENABLED"); ok {
		enabled, err := parseStrictBool(v)
		if err != nil {
			return fmt.Errorf("QTRS_NOTIFICATION_OUTBOX_ENABLED: %w", err)
		}
		c.NotificationOutboxEnabled = enabled
	}
	if v, ok := os.LookupEnv("QTRS_NOTIFICATION_DISPATCH_ENABLED"); ok {
		enabled, err := parseStrictBool(v)
		if err != nil {
			return fmt.Errorf("QTRS_NOTIFICATION_DISPATCH_ENABLED: %w", err)
		}
		c.NotificationDispatchEnabled = enabled
	}
	c.NotificationDispatchAllowEventKey = strings.TrimSpace(os.Getenv("QTRS_NOTIFICATION_DISPATCH_ALLOW_EVENT_KEY"))
	c.DiscordExpectedChannelID = strings.TrimSpace(os.Getenv("QTRS_DISCORD_EXPECTED_CHANNEL_ID"))

	c.HTTPAddr = envOr("HTTP_ADDR", DefaultHTTPAddr)
	c.AssetsPath = envOr("QTRS_ASSETS_CONFIG", DefaultAssetsPath)
	var err error
	if c.HTTPReadTimeout, err = durationEnv("HTTP_READ_TIMEOUT", DefaultReadTimeout); err != nil {
		return err
	}
	if c.HTTPWriteTimeout, err = durationEnv("HTTP_WRITE_TIMEOUT", DefaultWriteTimeout); err != nil {
		return err
	}
	if c.HTTPIdleTimeout, err = durationEnv("HTTP_IDLE_TIMEOUT", DefaultIdleTimeout); err != nil {
		return err
	}
	if c.HTTPShutdownTimeout, err = durationEnv("HTTP_SHUTDOWN_TIMEOUT", DefaultShutdownTimeout); err != nil {
		return err
	}
	if c.ReadyCheckTimeout, err = durationEnv("READY_CHECK_TIMEOUT", DefaultReadyTimeout); err != nil {
		return err
	}
	if c.HTTPMaxBodyBytes, err = int64Env("HTTP_MAX_BODY_BYTES", DefaultMaxBodyBytes); err != nil {
		return err
	}
	creds, err := ParseAuthCredentials(os.Getenv("QTRS_AUTH_CREDENTIALS"))
	if err != nil {
		return err
	}
	c.AuthCredentials = creds

	if v, ok := os.LookupEnv("LIVE_TRADING_ENABLED"); ok {
		enabled, err := parseStrictBool(v)
		if err != nil {
			return fmt.Errorf("LIVE_TRADING_ENABLED: %w", err)
		}
		if enabled {
			return fmt.Errorf("live trading must remain disabled (LIVE_TRADING_ENABLED=false)")
		}
		if c.LiveTrading.Enabled && !enabled {
			return fmt.Errorf("conflicting live trading settings: YAML enabled=true but LIVE_TRADING_ENABLED=false")
		}
		c.LiveTrading.Enabled = false
	}
	return nil
}

// Validate enforces Phase 0/1 safety, timezone conventions, and HTTP settings.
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

	if err := c.validateHTTP(); err != nil {
		return err
	}
	return nil
}

func (c *Config) validateHTTP() error {
	addr := strings.TrimSpace(c.HTTPAddr)
	if addr == "" {
		return fmt.Errorf("HTTP_ADDR is required")
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return fmt.Errorf("HTTP_ADDR must be host:port, got %q", addr)
	}
	if host == "" || port == "" {
		return fmt.Errorf("HTTP_ADDR must be host:port, got %q", addr)
	}
	if c.HTTPReadTimeout <= 0 || c.HTTPWriteTimeout <= 0 || c.HTTPIdleTimeout <= 0 {
		return fmt.Errorf("HTTP timeouts must be positive")
	}
	if c.HTTPShutdownTimeout <= 0 {
		return fmt.Errorf("HTTP_SHUTDOWN_TIMEOUT must be positive")
	}
	if c.ReadyCheckTimeout <= 0 {
		return fmt.Errorf("READY_CHECK_TIMEOUT must be positive")
	}
	return nil
}

// RequireDatabaseURL ensures a development DSN is configured.
func (c *Config) RequireDatabaseURL() error {
	if strings.TrimSpace(c.DatabaseURL) == "" {
		return fmt.Errorf("DATABASE_URL is not set")
	}
	return nil
}

// RequireIsolatedTestDatabase ensures tests cannot target the development
// database. It requires DATABASE_URL, TEST_DATABASE_URL, and an explicit
// disposable-target approval (QTRS_TEST_DB_APPROVED_IDENTITY). A database-name
// suffix is never authorization; shared *_test exceptions are removed.
func (c *Config) RequireIsolatedTestDatabase() error {
	return testdb.ProveNonMutating(testdb.Config{
		DatabaseURL:      c.DatabaseURL,
		TestDatabaseURL:  c.TestDatabaseURL,
		ApprovedIdentity: os.Getenv(testdb.ApprovedIdentityEnv),
	})
}

// ProveTestDatabaseIsolation performs non-mutating rejection checks used before
// any database-writing integration test path. approvedIdentity may be empty to
// read QTRS_TEST_DB_APPROVED_IDENTITY from the environment.
func ProveTestDatabaseIsolation(databaseURL, testDatabaseURL, approvedIdentity string) error {
	if strings.TrimSpace(approvedIdentity) == "" {
		approvedIdentity = os.Getenv(testdb.ApprovedIdentityEnv)
	}
	return testdb.ProveNonMutating(testdb.Config{
		DatabaseURL:      databaseURL,
		TestDatabaseURL:  testDatabaseURL,
		ApprovedIdentity: approvedIdentity,
	})
}

// DatabaseURLForEnv returns the development or test DSN.
func (c *Config) DatabaseURLForEnv(useTest bool) (string, error) {
	if useTest {
		if err := c.RequireIsolatedTestDatabase(); err != nil {
			if strings.TrimSpace(c.TestDatabaseURL) == "" {
				return "", fmt.Errorf("TEST_DATABASE_URL is not set")
			}
			return "", err
		}
		return c.TestDatabaseURL, nil
	}
	if err := c.RequireDatabaseURL(); err != nil {
		return "", err
	}
	return c.DatabaseURL, nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func durationEnv(key string, fallback time.Duration) (time.Duration, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(strings.TrimSpace(v))
	if err != nil {
		return 0, fmt.Errorf("%s: invalid duration %q", key, v)
	}
	if d <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return d, nil
}

func int64Env(key string, fallback int64) (int64, error) {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback, nil
	}
	n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: invalid integer %q", key, v)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s must be positive", key)
	}
	return n, nil
}

// ParseAuthCredentials parses "agent_id:role:token" entries separated by ";".
// Empty input yields an empty slice (serve fails closed when credentials required).
func ParseAuthCredentials(raw string) ([]AgentCredential, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, nil
	}
	parts := strings.Split(trimmed, ";")
	out := make([]AgentCredential, 0, len(parts))
	seenTokens := map[string]struct{}{}
	for _, part := range parts {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		fields := strings.SplitN(part, ":", 3)
		if len(fields) != 3 {
			return nil, fmt.Errorf("QTRS_AUTH_CREDENTIALS entry must be agent_id:role:token")
		}
		agentID := strings.TrimSpace(fields[0])
		role := strings.TrimSpace(fields[1])
		token := fields[2]
		if agentID == "" || role == "" || token == "" {
			return nil, fmt.Errorf("QTRS_AUTH_CREDENTIALS entries require non-empty agent_id, role, and token")
		}
		switch role {
		case "chief_analyst", "reviewer", "researcher", "developer", "other":
		default:
			return nil, fmt.Errorf("QTRS_AUTH_CREDENTIALS unknown role %q", role)
		}
		if _, exists := seenTokens[token]; exists {
			return nil, fmt.Errorf("QTRS_AUTH_CREDENTIALS duplicate token")
		}
		seenTokens[token] = struct{}{}
		out = append(out, AgentCredential{AgentID: agentID, Role: role, Token: token})
	}
	return out, nil
}

func (c *Config) loadAssets() error {
	candidates := make([]string, 0, 3)
	if c.AssetsPath != "" && c.AssetsPath != DefaultAssetsPath {
		candidates = append(candidates, c.AssetsPath)
	}
	if c.ConfigPath != "" {
		candidates = append(candidates, filepath.Join(filepath.Dir(c.ConfigPath), "assets.yaml"))
	}
	candidates = append(candidates, DefaultAssetsPath)

	var lastErr error
	for _, path := range candidates {
		reg, err := LoadAssetRegistry(path)
		if err != nil {
			lastErr = err
			if os.IsNotExist(err) {
				continue
			}
			return err
		}
		if err := reg.ValidateAgainstMarket(c.Market.Symbol); err != nil {
			return err
		}
		c.AssetRegistry = reg
		c.AssetsPath = path
		return nil
	}
	if lastErr != nil && os.IsNotExist(lastErr) {
		c.AssetRegistry = nil
		return nil
	}
	return lastErr
}

// RequireAuthCredentials fails closed when no server-side credentials are configured.
func (c *Config) RequireAuthCredentials() error {
	if len(c.AuthCredentials) == 0 {
		return fmt.Errorf("QTRS_AUTH_CREDENTIALS is not configured")
	}
	return nil
}

func parseStrictBool(v string) (bool, error) {
	switch strings.ToLower(strings.TrimSpace(v)) {
	case "1", "t", "true", "yes", "y", "on":
		return true, nil
	case "0", "f", "false", "no", "n", "off":
		return false, nil
	default:
		return false, fmt.Errorf("invalid boolean %q (accepted: true/false)", v)
	}
}

func normalizeDSN(dsn string) string {
	return strings.TrimRight(strings.TrimSpace(dsn), "/")
}

func databaseName(dsn string) string {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return ""
	}
	withoutQuery := trimmed
	if i := strings.Index(withoutQuery, "?"); i >= 0 {
		withoutQuery = withoutQuery[:i]
	}
	withoutQuery = strings.TrimSuffix(withoutQuery, "/")
	if i := strings.LastIndex(withoutQuery, "/"); i >= 0 && i+1 < len(withoutQuery) {
		return withoutQuery[i+1:]
	}
	return ""
}

// ParseBoolStrict is exported for tests of environment parsing rules.
func ParseBoolStrict(v string) (bool, error) {
	return parseStrictBool(v)
}

// MustAtoi is a small helper kept for future numeric env parsing tests.
func MustAtoi(v string) (int, error) {
	return strconv.Atoi(strings.TrimSpace(v))
}
