// Package mvp is the Accelerated Demo MVP decision, risk and execution core
// for QTRS-DEMO-MVP-001 (BTCUSDT USDⓈ-M PERPETUAL, DEMO ONLY).
//
// Three rules shape every type in this package:
//
//  1. Every numeric risk, cadence, budget, session and account-policy value is
//     MANDATORY configuration. There is no default for anything the Owner has
//     not approved: a missing value fails closed, loudly, at load time.
//  2. Exposure management is never disabled. A stop, a session expiry, a daily
//     loss limit, a refused trading flag, an AI outage or a database outage all
//     block NEW entries and never block protecting or closing what is already
//     open.
//  3. Nothing here can place a real Demo order. Order submission is an
//     interface; the only implementation this task ships refuses.
package mvp

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// ErrConfigInvalid is the single sentinel for a configuration that cannot be
// used. Every message names the exact field, so an operator never has to guess
// which value was missing.
var ErrConfigInvalid = errors.New("mvp: runtime configuration is unusable")

// EntryPolicy names which model proposes an entry and which one checks it.
type EntryPolicy struct {
	// Proposer is the adapter that may PROPOSE an entry.
	Proposer string `yaml:"proposer"`
	// Checker is the adapter that must AGREE before an entry is sent.
	Checker string `yaml:"checker"`
	// RequireAgreement makes a disagreement block the entry. It is explicit
	// rather than implied, because it is a policy the Owner owns.
	RequireAgreement *bool `yaml:"require_agreement"`
}

// AccountPolicy states the account prerequisites to VERIFY before trading.
// Nothing here is ever applied to the account: leverage, margin type and
// position mode are checked, never changed.
type AccountPolicy struct {
	Symbol string `yaml:"symbol"`
	// ExpectedLeverage is the leverage the Owner has already set on the Demo
	// account. A mismatch blocks new entries and is never corrected here.
	ExpectedLeverage *int `yaml:"expected_leverage"`
	// ExpectedMarginType is CROSSED or ISOLATED, as already set by the Owner.
	ExpectedMarginType string `yaml:"expected_margin_type"`
	// ExpectedHedgeMode is the dualSidePosition mode already set by the Owner.
	ExpectedHedgeMode *bool `yaml:"expected_hedge_mode"`
	// RequireCanTradeFlag decides whether the venue capability flag is treated
	// as a hard prerequisite.
	//
	// QTRS-DEMO-MVP-001 diagnosis: the current account endpoint version does
	// NOT send canTrade at all, and an absent boolean decodes to false. The
	// client therefore reports whether the field was actually present. When
	// this is true and the flag is present and false, new entries are blocked;
	// when the field is ABSENT, the prerequisite is UNKNOWN and is reported as
	// such rather than silently passing or silently failing.
	RequireCanTradeFlag *bool `yaml:"require_can_trade_flag"`
}

// RiskPolicy holds every numeric risk bound. All of them are mandatory.
type RiskPolicy struct {
	// MaxConcurrentPositions is capped at 1 by this task's scope: one position
	// maximum including a pending or partially filled slot, no pyramiding.
	MaxConcurrentPositions *int `yaml:"max_concurrent_positions"`
	// MaxPositionNotionalQuote caps pending plus filled notional together.
	MaxPositionNotionalQuote *float64 `yaml:"max_position_notional_quote"`
	// RiskPerTradeQuote is the loss the stop is allowed to realize.
	RiskPerTradeQuote *float64 `yaml:"risk_per_trade_quote"`
	// MaxDailyLossQuote is the UTC-day realized-plus-unrealized loss limit,
	// inclusive of fees and funding.
	MaxDailyLossQuote *float64 `yaml:"max_daily_loss_quote"`
	// MaxSessionLossQuote is the same bound for one control session.
	MaxSessionLossQuote *float64 `yaml:"max_session_loss_quote"`
	// MaxOrdersPerSession and MaxOrdersPerDay bound submission attempts.
	MaxOrdersPerSession *int `yaml:"max_orders_per_session"`
	MaxOrdersPerDay     *int `yaml:"max_orders_per_day"`
	// MaxSessionDuration bounds one control session.
	MaxSessionDuration *time.Duration `yaml:"max_session_duration"`
	// StopDistanceBps is the protective stop distance in basis points.
	StopDistanceBps *float64 `yaml:"stop_distance_bps"`
	// TakeProfitBps is the protective take-profit distance in basis points.
	TakeProfitBps *float64 `yaml:"take_profit_bps"`
	// MaxSlippageBps rejects a submission whose price moved too far.
	MaxSlippageBps *float64 `yaml:"max_slippage_bps"`
	// MaxSpreadBps rejects a submission into a too-wide book.
	MaxSpreadBps *float64 `yaml:"max_spread_bps"`
	// MaxPublicDemoBasisBps bounds the public-production vs Demo price basis.
	// Public snapshot data and Demo quotes are different planes; a large basis
	// means the decision input does not describe the execution venue.
	MaxPublicDemoBasisBps *float64 `yaml:"max_public_demo_basis_bps"`
	// MaxDataAge is the oldest snapshot a decision may use.
	MaxDataAge *time.Duration `yaml:"max_data_age"`
	// MinNotionalBufferQuote keeps a submission clear of the exchange minimum.
	MinNotionalBufferQuote *float64 `yaml:"min_notional_buffer_quote"`
	// FlattenPolicy decides what happens when protection cannot be placed.
	FlattenPolicy *FlattenPolicy `yaml:"flatten_policy"`
}

// FlattenPolicy bounds the emergency exit. It is deliberately explicit and
// numeric: an unbounded "just close it" loop is not acceptable.
type FlattenPolicy struct {
	// OnUnprotected decides the action when a filled position has no
	// confirmed protection: FLATTEN_IMMEDIATELY or HOLD_AND_ALERT.
	OnUnprotected string `yaml:"on_unprotected"`
	// MaxUnprotectedDuration is how long an unprotected position may exist
	// before the emergency exit runs.
	MaxUnprotectedDuration *time.Duration `yaml:"max_unprotected_duration"`
	// MaxFlattenAttempts bounds the emergency exit retries.
	MaxFlattenAttempts *int `yaml:"max_flatten_attempts"`
	// FlattenRetryBackoff is the wait between those attempts.
	FlattenRetryBackoff *time.Duration `yaml:"flatten_retry_backoff"`
}

// Flatten policy values.
const (
	FlattenImmediately = "FLATTEN_IMMEDIATELY"
	FlattenHoldAndLert = "HOLD_AND_ALERT"
)

// AIPolicy holds the AI cadence and budget. All values are mandatory, and the
// budget is a hard cap: this task authorizes NO paid provider call at all, so
// the configured budget is only meaningful once the Owner enables providers.
type AIPolicy struct {
	Entry *EntryPolicy `yaml:"entry_policy"`
	// ProposalInterval is the cadence at which a proposal may be requested.
	ProposalInterval *time.Duration `yaml:"proposal_interval"`
	// ProposalTimeout bounds one provider call.
	ProposalTimeout *time.Duration `yaml:"proposal_timeout"`
	// MaxStaleness is how old a proposal may be when it is acted on.
	MaxStaleness *time.Duration `yaml:"max_proposal_staleness"`
	// MaxRetriesPerDecision bounds retries for one decision.
	MaxRetriesPerDecision *int `yaml:"max_retries_per_decision"`
	// MaxCallsPerSession and MaxCallsPerDay bound provider calls.
	MaxCallsPerSession *int `yaml:"max_calls_per_session"`
	MaxCallsPerDay     *int `yaml:"max_calls_per_day"`
	// MaxTokensPerCall and MaxTokensPerDay bound token spend.
	MaxTokensPerCall *int `yaml:"max_tokens_per_call"`
	MaxTokensPerDay  *int `yaml:"max_tokens_per_day"`
	// MaxCostPerDayUSD is the monetary cap.
	MaxCostPerDayUSD *float64 `yaml:"max_cost_per_day_usd"`
	// ProvidersEnabled must be explicitly true before any real provider call
	// is attempted. It is false in every configuration shipped by this task.
	ProvidersEnabled *bool `yaml:"providers_enabled"`
}

// DiscordPolicy is the owner-scoped control surface.
type DiscordPolicy struct {
	// OwnerUserID is the ONLY identity allowed to issue control commands.
	OwnerUserID string `yaml:"owner_user_id"`
	// ChannelID is the only channel control is accepted from.
	ChannelID string `yaml:"channel_id"`
	// GuildID is the only server control is accepted from. It is optional; when
	// set, a command from any other server is refused even if the channel id
	// matches, because channel ids are not globally unique to an installation
	// the Owner controls.
	GuildID string `yaml:"guild_id"`
	// ApplicationID is the application the interactions must be addressed to.
	// Optional, and checked by the incoming transport when set.
	ApplicationID string `yaml:"application_id"`
	// PublicKeyEnvVar names the environment variable holding the application's
	// Ed25519 PUBLIC key, used to verify incoming interaction signatures. The
	// key itself is never written in configuration.
	PublicKeyEnvVar string `yaml:"public_key_env"`
	// InteractionsEnabled gates the INCOMING interaction transport. It defaults
	// to false: a receiver that accepts commands is off until the Owner turns
	// it on.
	InteractionsEnabled *bool `yaml:"interactions_enabled"`
	// WebhookEnvVar names the environment variable holding the webhook URL.
	// The URL itself is never written in configuration.
	WebhookEnvVar string `yaml:"webhook_url_env"`
	// CommandTimeout bounds one command's handling.
	CommandTimeout *time.Duration `yaml:"command_timeout"`
}

// FeedPolicy bounds the market-data feed that decisions depend on.
type FeedPolicy struct {
	// ClosedCandlesOnly must be true: an unfinished bar is never a decision
	// input.
	ClosedCandlesOnly *bool `yaml:"closed_candles_only"`
	// Timeframe is the decision interval.
	Timeframe string `yaml:"timeframe"`
	// WarmupBars is the bounded recent history a snapshot needs. There is NO
	// 90-day requirement for the MVP.
	WarmupBars *int `yaml:"warmup_bars"`
	// ReconcileInterval is how often the WebSocket stream is reconciled
	// against REST.
	ReconcileInterval *time.Duration `yaml:"reconcile_interval"`
	// MaxReconnectBackoff bounds the reconnect wait.
	MaxReconnectBackoff *time.Duration `yaml:"max_reconnect_backoff"`
	// MaxMissingBars is how many consecutive absent bars make the feed
	// unusable for decisions.
	MaxMissingBars *int `yaml:"max_missing_bars"`
	// RequireFunding and RequireOpenInterest state whether those series are
	// strategy prerequisites. When required and absent, readiness is NOT ready
	// and the absence is reported explicitly.
	RequireFunding      *bool `yaml:"require_funding"`
	RequireOpenInterest *bool `yaml:"require_open_interest"`
}

// Config is the whole mandatory runtime policy.
type Config struct {
	ConfigVersion string `yaml:"config_version"`
	// TradingEnabled must be explicitly true before the engine will even
	// consider an entry. It is false in every configuration shipped here.
	TradingEnabled *bool          `yaml:"trading_enabled"`
	Account        *AccountPolicy `yaml:"account"`
	Risk           *RiskPolicy    `yaml:"risk"`
	AI             *AIPolicy      `yaml:"ai"`
	Discord        *DiscordPolicy `yaml:"discord"`
	Feed           *FeedPolicy    `yaml:"feed"`
}

// LoadConfig reads and validates a runtime policy file. The bytes that are
// parsed are the bytes that were read, and unknown fields are refused so a
// typo can never silently disable a bound.
func LoadConfig(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("%w: cannot read %s: %v", ErrConfigInvalid, path, err)
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(raw)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%w: cannot parse %s: %v", ErrConfigInvalid, path, err)
	}
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func missing(field string) error {
	return fmt.Errorf("%w: %s is mandatory and has no default; set it explicitly "+
		"(an unset risk, cadence, budget, session or account value fails closed)", ErrConfigInvalid, field)
}

func bad(field, why string) error {
	return fmt.Errorf("%w: %s %s", ErrConfigInvalid, field, why)
}

// Validate refuses any configuration that is incomplete or out of this task's
// approved scope. It never fills a value in.
func (c *Config) Validate() error {
	if strings.TrimSpace(c.ConfigVersion) == "" {
		return missing("config_version")
	}
	if c.TradingEnabled == nil {
		return missing("trading_enabled")
	}
	if err := c.validateAccount(); err != nil {
		return err
	}
	if err := c.validateRisk(); err != nil {
		return err
	}
	if err := c.validateAI(); err != nil {
		return err
	}
	if err := c.validateDiscord(); err != nil {
		return err
	}
	return c.validateFeed()
}

func (c *Config) validateAccount() error {
	a := c.Account
	if a == nil {
		return missing("account")
	}
	if a.Symbol != "BTCUSDT" {
		return bad("account.symbol", "must be BTCUSDT: no other symbol is in scope")
	}
	if a.ExpectedLeverage == nil {
		return missing("account.expected_leverage")
	}
	if *a.ExpectedLeverage < 1 {
		return bad("account.expected_leverage", "must be at least 1")
	}
	switch a.ExpectedMarginType {
	case "CROSSED", "ISOLATED":
	case "":
		return missing("account.expected_margin_type")
	default:
		return bad("account.expected_margin_type", "must be CROSSED or ISOLATED")
	}
	if a.ExpectedHedgeMode == nil {
		return missing("account.expected_hedge_mode")
	}
	if *a.ExpectedHedgeMode {
		return bad("account.expected_hedge_mode",
			"must be false: one-way mode only, because this task allows one position maximum")
	}
	if a.RequireCanTradeFlag == nil {
		return missing("account.require_can_trade_flag")
	}
	return nil
}

func (c *Config) validateRisk() error {
	r := c.Risk
	if r == nil {
		return missing("risk")
	}
	if r.MaxConcurrentPositions == nil {
		return missing("risk.max_concurrent_positions")
	}
	if *r.MaxConcurrentPositions != 1 {
		return bad("risk.max_concurrent_positions",
			"must be exactly 1: one position maximum including a pending or partially filled slot, "+
				"and no pyramiding")
	}
	type pf struct {
		name string
		v    *float64
	}
	for _, f := range []pf{
		{"risk.max_position_notional_quote", r.MaxPositionNotionalQuote},
		{"risk.risk_per_trade_quote", r.RiskPerTradeQuote},
		{"risk.max_daily_loss_quote", r.MaxDailyLossQuote},
		{"risk.max_session_loss_quote", r.MaxSessionLossQuote},
		{"risk.stop_distance_bps", r.StopDistanceBps},
		{"risk.take_profit_bps", r.TakeProfitBps},
		{"risk.max_slippage_bps", r.MaxSlippageBps},
		{"risk.max_spread_bps", r.MaxSpreadBps},
		{"risk.max_public_demo_basis_bps", r.MaxPublicDemoBasisBps},
		{"risk.min_notional_buffer_quote", r.MinNotionalBufferQuote},
	} {
		if f.v == nil {
			return missing(f.name)
		}
		// NaN and ±Inf must be refused EXPLICITLY. Every comparison against NaN
		// is false, so a NaN limit is not a loose limit, it is no limit at all:
		// `*f.v <= 0` would have let it through, and so would every later risk
		// bound that compares against it.
		if err := requireFinite(*f.v, f.name); err != nil {
			return bad(f.name, "must be a finite number: a non-finite limit silently disables every "+
				"comparison made against it")
		}
		if *f.v <= 0 {
			return bad(f.name, "must be greater than zero: zero is not 'unlimited'")
		}
	}
	type pi struct {
		name string
		v    *int
	}
	for _, f := range []pi{
		{"risk.max_orders_per_session", r.MaxOrdersPerSession},
		{"risk.max_orders_per_day", r.MaxOrdersPerDay},
	} {
		if f.v == nil {
			return missing(f.name)
		}
		if *f.v <= 0 {
			return bad(f.name, "must be greater than zero")
		}
	}
	type pd struct {
		name string
		v    *time.Duration
	}
	for _, f := range []pd{
		{"risk.max_session_duration", r.MaxSessionDuration},
		{"risk.max_data_age", r.MaxDataAge},
	} {
		if f.v == nil {
			return missing(f.name)
		}
		if *f.v <= 0 {
			return bad(f.name, "must be greater than zero")
		}
	}
	if *r.RiskPerTradeQuote > *r.MaxDailyLossQuote {
		return bad("risk.risk_per_trade_quote", "cannot exceed risk.max_daily_loss_quote")
	}
	fp := r.FlattenPolicy
	if fp == nil {
		return missing("risk.flatten_policy")
	}
	switch fp.OnUnprotected {
	case FlattenImmediately, FlattenHoldAndLert:
	case "":
		return missing("risk.flatten_policy.on_unprotected")
	default:
		return bad("risk.flatten_policy.on_unprotected",
			"must be FLATTEN_IMMEDIATELY or HOLD_AND_ALERT")
	}
	if fp.MaxUnprotectedDuration == nil {
		return missing("risk.flatten_policy.max_unprotected_duration")
	}
	if *fp.MaxUnprotectedDuration <= 0 {
		return bad("risk.flatten_policy.max_unprotected_duration", "must be greater than zero")
	}
	if fp.MaxFlattenAttempts == nil {
		return missing("risk.flatten_policy.max_flatten_attempts")
	}
	if *fp.MaxFlattenAttempts <= 0 {
		return bad("risk.flatten_policy.max_flatten_attempts",
			"must be greater than zero: the emergency exit is bounded, never unbounded")
	}
	if fp.FlattenRetryBackoff == nil {
		return missing("risk.flatten_policy.flatten_retry_backoff")
	}
	if *fp.FlattenRetryBackoff <= 0 {
		return bad("risk.flatten_policy.flatten_retry_backoff", "must be greater than zero")
	}
	return nil
}

func (c *Config) validateAI() error {
	a := c.AI
	if a == nil {
		return missing("ai")
	}
	e := a.Entry
	if e == nil {
		return missing("ai.entry_policy")
	}
	if strings.TrimSpace(e.Proposer) == "" {
		return missing("ai.entry_policy.proposer")
	}
	if strings.TrimSpace(e.Checker) == "" {
		return missing("ai.entry_policy.checker")
	}
	if e.Proposer == e.Checker {
		return bad("ai.entry_policy", "the proposer and the checker must be different adapters")
	}
	if e.RequireAgreement == nil {
		return missing("ai.entry_policy.require_agreement")
	}
	type pd struct {
		name string
		v    *time.Duration
	}
	for _, f := range []pd{
		{"ai.proposal_interval", a.ProposalInterval},
		{"ai.proposal_timeout", a.ProposalTimeout},
		{"ai.max_proposal_staleness", a.MaxStaleness},
	} {
		if f.v == nil {
			return missing(f.name)
		}
		if *f.v <= 0 {
			return bad(f.name, "must be greater than zero")
		}
	}
	type pi struct {
		name string
		v    *int
	}
	for _, f := range []pi{
		{"ai.max_retries_per_decision", a.MaxRetriesPerDecision},
		{"ai.max_calls_per_session", a.MaxCallsPerSession},
		{"ai.max_calls_per_day", a.MaxCallsPerDay},
		{"ai.max_tokens_per_call", a.MaxTokensPerCall},
		{"ai.max_tokens_per_day", a.MaxTokensPerDay},
	} {
		if f.v == nil {
			return missing(f.name)
		}
		if *f.v < 0 {
			return bad(f.name, "cannot be negative")
		}
	}
	if a.MaxCostPerDayUSD == nil {
		return missing("ai.max_cost_per_day_usd")
	}
	if err := requireFinite(*a.MaxCostPerDayUSD, "ai.max_cost_per_day_usd"); err != nil {
		return bad("ai.max_cost_per_day_usd", "must be a finite number: a non-finite budget is no budget")
	}
	if *a.MaxCostPerDayUSD < 0 {
		return bad("ai.max_cost_per_day_usd", "cannot be negative")
	}
	if a.ProvidersEnabled == nil {
		return missing("ai.providers_enabled")
	}
	return nil
}

func (c *Config) validateDiscord() error {
	d := c.Discord
	if d == nil {
		return missing("discord")
	}
	if strings.TrimSpace(d.OwnerUserID) == "" {
		return missing("discord.owner_user_id")
	}
	if strings.TrimSpace(d.ChannelID) == "" {
		return missing("discord.channel_id")
	}
	if strings.TrimSpace(d.WebhookEnvVar) == "" {
		return missing("discord.webhook_url_env")
	}
	if strings.Contains(d.WebhookEnvVar, "://") {
		return bad("discord.webhook_url_env",
			"must name an environment variable, not contain a URL: a webhook URL is a secret")
	}
	if d.CommandTimeout == nil {
		return missing("discord.command_timeout")
	}
	if *d.CommandTimeout <= 0 {
		return bad("discord.command_timeout", "must be greater than zero")
	}
	if strings.Contains(d.PublicKeyEnvVar, "://") || len(d.PublicKeyEnvVar) > 128 {
		return bad("discord.public_key_env", "must name an environment variable")
	}
	if d.InteractionsEnabled == nil {
		return missing("discord.interactions_enabled")
	}
	if *d.InteractionsEnabled {
		// A receiver that accepts commands must be able to AUTHENTICATE them.
		// Enabling it without a verification key would accept anything that
		// reaches the endpoint.
		if strings.TrimSpace(d.PublicKeyEnvVar) == "" {
			return bad("discord.interactions_enabled",
				"cannot be true without discord.public_key_env: an incoming command transport that cannot "+
					"verify signatures accepts forged commands")
		}
		if strings.TrimSpace(d.GuildID) == "" {
			return bad("discord.interactions_enabled",
				"cannot be true without discord.guild_id: the command scope must be bound to one server")
		}
	}
	return nil
}

func (c *Config) validateFeed() error {
	f := c.Feed
	if f == nil {
		return missing("feed")
	}
	if f.ClosedCandlesOnly == nil {
		return missing("feed.closed_candles_only")
	}
	if !*f.ClosedCandlesOnly {
		return bad("feed.closed_candles_only",
			"must be true: an unfinished bar is never a decision input")
	}
	switch f.Timeframe {
	case "1m", "5m", "15m", "1h", "4h":
	case "":
		return missing("feed.timeframe")
	default:
		return bad("feed.timeframe", "must be one of 1m, 5m, 15m, 1h, 4h")
	}
	if f.WarmupBars == nil {
		return missing("feed.warmup_bars")
	}
	if *f.WarmupBars < 2 {
		return bad("feed.warmup_bars", "must be at least 2 bars")
	}
	if f.MaxMissingBars == nil {
		return missing("feed.max_missing_bars")
	}
	if *f.MaxMissingBars < 0 {
		return bad("feed.max_missing_bars", "cannot be negative")
	}
	if f.ReconcileInterval == nil {
		return missing("feed.reconcile_interval")
	}
	if *f.ReconcileInterval <= 0 {
		return bad("feed.reconcile_interval", "must be greater than zero")
	}
	if f.MaxReconnectBackoff == nil {
		return missing("feed.max_reconnect_backoff")
	}
	if *f.MaxReconnectBackoff <= 0 {
		return bad("feed.max_reconnect_backoff", "must be greater than zero")
	}
	if f.RequireFunding == nil {
		return missing("feed.require_funding")
	}
	if f.RequireOpenInterest == nil {
		return missing("feed.require_open_interest")
	}
	return nil
}

// Resolved renders the policy actually in force, for a report or a /status
// answer. It contains no secret: the Discord webhook is named, never read.
func (c *Config) Resolved() map[string]any {
	return map[string]any{
		"config_version":  c.ConfigVersion,
		"trading_enabled": *c.TradingEnabled,
		"account": map[string]any{
			"symbol":                  c.Account.Symbol,
			"expected_leverage":       *c.Account.ExpectedLeverage,
			"expected_margin_type":    c.Account.ExpectedMarginType,
			"expected_hedge_mode":     *c.Account.ExpectedHedgeMode,
			"require_can_trade_flag":  *c.Account.RequireCanTradeFlag,
			"prerequisites_are_reads": "leverage, margin type and position mode are VERIFIED, never changed",
		},
		"risk": map[string]any{
			"max_concurrent_positions":    *c.Risk.MaxConcurrentPositions,
			"max_position_notional_quote": *c.Risk.MaxPositionNotionalQuote,
			"risk_per_trade_quote":        *c.Risk.RiskPerTradeQuote,
			"max_daily_loss_quote":        *c.Risk.MaxDailyLossQuote,
			"max_session_loss_quote":      *c.Risk.MaxSessionLossQuote,
			"max_orders_per_session":      *c.Risk.MaxOrdersPerSession,
			"max_orders_per_day":          *c.Risk.MaxOrdersPerDay,
			"max_session_duration":        c.Risk.MaxSessionDuration.String(),
			"stop_distance_bps":           *c.Risk.StopDistanceBps,
			"take_profit_bps":             *c.Risk.TakeProfitBps,
			"max_slippage_bps":            *c.Risk.MaxSlippageBps,
			"max_spread_bps":              *c.Risk.MaxSpreadBps,
			"max_public_demo_basis_bps":   *c.Risk.MaxPublicDemoBasisBps,
			"max_data_age":                c.Risk.MaxDataAge.String(),
			"min_notional_buffer_quote":   *c.Risk.MinNotionalBufferQuote,
			"flatten_policy": map[string]any{
				"on_unprotected":           c.Risk.FlattenPolicy.OnUnprotected,
				"max_unprotected_duration": c.Risk.FlattenPolicy.MaxUnprotectedDuration.String(),
				"max_flatten_attempts":     *c.Risk.FlattenPolicy.MaxFlattenAttempts,
				"flatten_retry_backoff":    c.Risk.FlattenPolicy.FlattenRetryBackoff.String(),
			},
		},
		"ai": map[string]any{
			"proposer":                 c.AI.Entry.Proposer,
			"checker":                  c.AI.Entry.Checker,
			"require_agreement":        *c.AI.Entry.RequireAgreement,
			"proposal_interval":        c.AI.ProposalInterval.String(),
			"proposal_timeout":         c.AI.ProposalTimeout.String(),
			"max_proposal_staleness":   c.AI.MaxStaleness.String(),
			"max_retries_per_decision": *c.AI.MaxRetriesPerDecision,
			"max_calls_per_session":    *c.AI.MaxCallsPerSession,
			"max_calls_per_day":        *c.AI.MaxCallsPerDay,
			"max_tokens_per_call":      *c.AI.MaxTokensPerCall,
			"max_tokens_per_day":       *c.AI.MaxTokensPerDay,
			"max_cost_per_day_usd":     *c.AI.MaxCostPerDayUSD,
			"providers_enabled":        *c.AI.ProvidersEnabled,
		},
		"discord": map[string]any{
			"owner_user_id":   c.Discord.OwnerUserID,
			"channel_id":      c.Discord.ChannelID,
			"webhook_url_env": c.Discord.WebhookEnvVar,
			"command_timeout": c.Discord.CommandTimeout.String(),
			"secret_handling": "the webhook URL is read from the environment at send time and never stored",
		},
		"feed": map[string]any{
			"closed_candles_only":   *c.Feed.ClosedCandlesOnly,
			"timeframe":             c.Feed.Timeframe,
			"warmup_bars":           *c.Feed.WarmupBars,
			"reconcile_interval":    c.Feed.ReconcileInterval.String(),
			"max_reconnect_backoff": c.Feed.MaxReconnectBackoff.String(),
			"max_missing_bars":      *c.Feed.MaxMissingBars,
			"require_funding":       *c.Feed.RequireFunding,
			"require_open_interest": *c.Feed.RequireOpenInterest,
		},
	}
}
