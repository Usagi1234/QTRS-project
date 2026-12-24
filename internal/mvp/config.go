// Package mvp is the Accelerated Demo MVP decision, risk and execution core
// for QTRS-DEMO-MVP-001 (XAUUSDT USDⓈ-M TRADIFI_PERPETUAL, DEMO ONLY).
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
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"qtrs/internal/market"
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
	// ExpectedLeverage sets the offline example. Runtime sizing requires a fresh verified value in range.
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
	// Continuous keeps trading across sessions until /stop (continuous.go).
	Continuous bool `yaml:"continuous"`
	// MaxTotalLossQuote stops trading once the net result since
	// TotalLossSinceUTC is this far down. Optional; both or neither.
	MaxTotalLossQuote *float64   `yaml:"max_total_loss_quote"`
	TotalLossSinceUTC *time.Time `yaml:"total_loss_since_utc"`
	// StopDistanceBps is the protective stop distance in basis points.
	StopDistanceBps *float64 `yaml:"stop_distance_bps"`
	// TakeProfitBps is the protective take-profit distance in basis points.
	TakeProfitBps *float64 `yaml:"take_profit_bps"`
	// LineStop, when set, puts the stop beyond the slow average (line_stop.go).
	LineStop *LineStop `yaml:"line_stop"`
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
	// Capital is the affordability policy: the fixed reserve, the all-in
	// admission estimate budget, the cost assumptions, the funding settlement
	// cap and the planned holding window. Before it existed, nothing in the
	// sizing path read a balance at all.
	Capital *CapitalPolicy `yaml:"capital"`
}

// CapitalPolicy holds the affordability amounts.
//
// Every value is a CONFIGURABLE EXPERIMENTAL DEFAULT, not a proven strategy.
// The amounts are absolute quote (USDT) figures, because capital-relative
// rules have no representation anywhere else in this configuration: a "2 % of
// capital" rule could not be enforced by any existing gate. Capital itself is
// read fresh at admission and a predicate refuses when the fixed set no longer
// fits.
type CapitalPolicy struct {
	// CapitalTHB is the Owner's capital in THB. It is converted to quote
	// units at the Owner-supplied FX rate, and is used ONLY to test whether
	// the fixed quote amounts still fit.
	CapitalTHB *float64 `yaml:"capital_thb"`
	// CapitalUSD is the Owner's capital in USD, counted 1:1 in quote (USDT).
	// Exactly one of CapitalTHB and CapitalUSD is set. With CapitalUSD no
	// exchange rate is used, so every fx_rate_* field must be absent.
	CapitalUSD *float64 `yaml:"capital_usd"`
	// CapitalReserveQuote is fixed and untouchable: usable capital is
	// min(capital, available margin) MINUS this reserve.
	CapitalReserveQuote *float64 `yaml:"capital_reserve_quote"`
	// AllInPerTradeBudgetQuote bounds the per-trade admission ESTIMATE of
	// stop loss plus fees plus slippage plus permitted funding. It is an
	// admission estimate budget, NOT a cost ceiling: gap, actual exit
	// slippage and actual funding can exceed it after admission.
	AllInPerTradeBudgetQuote *float64 `yaml:"all_in_per_trade_budget_quote"`
	// AssumedFeeBpsPerSide is the Owner-approved conservative fee assumption,
	// used while no signed fee read is authorized. It is carried as ASSUMED
	// and never presented as observed, and an observed fee ABOVE it refuses
	// admission: it is a floor on cost, not a cap on reality.
	AssumedFeeBpsPerSide *float64 `yaml:"assumed_fee_bps_per_side"`
	// AssumedSlippageBpsPerSide is the per-side slippage allowance of the
	// estimate. It matches the max_slippage_bps gate by default.
	AssumedSlippageBpsPerSide *float64 `yaml:"assumed_slippage_bps_per_side"`
	// FundingCapRateBps is the venue's funding-rate cap per settlement. A
	// larger value read fresh at admission overrides it upward, never down.
	FundingCapRateBps *float64 `yaml:"funding_cap_rate_bps"`
	// MaxFundingSettlementsPerPosition is an INDEPENDENT predicate, not a
	// figure derived from the all-in budget: at a small size two settlements
	// fit inside the budget easily, so raising the budget must not admit a
	// second settlement. It is a PLANNED cap, not a hard guarantee.
	MaxFundingSettlementsPerPosition *int `yaml:"max_funding_settlements_per_position"`
	// MaxHoldingDuration is measured from the first proven fill of the
	// position EPISODE: holding_deadline = first proven fill + this. It is a
	// planned deadline, not a guarantee of being flat.
	MaxHoldingDuration *time.Duration `yaml:"max_holding_duration"`
	// CloseoutLead is how early closeout begins:
	// closeout_start = holding_deadline - this.
	CloseoutLead *time.Duration `yaml:"closeout_lead"`
	// UnlimitedHolding means that no clock and no funding settlement closes a
	// position; its stop, target, the strategy's exits and the Owner do. The two
	// durations above then only bound the funding part of the admission estimate.
	UnlimitedHolding bool `yaml:"unlimited_holding"`
	// FXRateValidity bounds how old an Owner-supplied THB/USD rate may be at
	// admission. Outside the window admission refuses and asks for a fresh
	// rate; a stale rate is never silently reused.
	FXRateValidity *time.Duration `yaml:"fx_rate_validity"`
	// FXRateTHBPerUSD, FXRateObservedAtUTC and FXRateSource are the
	// OWNER-SUPPLIED rate, its observation time and its provenance. They are
	// OPTIONAL on purpose: this package adds no FX provider, so a
	// configuration that carries no rate simply admits no entry, and says so,
	// rather than inventing one. When they are present they are validated at
	// every admission against FXRateValidity, and a rate outside that window
	// refuses rather than being silently reused.
	FXRateTHBPerUSD     *float64   `yaml:"fx_rate_thb_per_usd"`
	FXRateObservedAtUTC *time.Time `yaml:"fx_rate_observed_at_utc"`
	FXRateSource        *string    `yaml:"fx_rate_source"`
}

// OwnerFX returns the Owner-supplied FX rate of the policy, if the Owner
// supplied one. The second result is false when no rate is configured, which
// is NOT an error in the configuration: it means no entry can be admitted
// until a fresh rate is supplied.
func (c *CapitalPolicy) OwnerFX() (FXRate, bool) {
	if c == nil || c.FXRateTHBPerUSD == nil || c.FXRateObservedAtUTC == nil || c.FXRateSource == nil {
		return FXRate{}, false
	}
	return FXRate{
		RateTHBPerUSD: *c.FXRateTHBPerUSD,
		ObservedAtUTC: c.FXRateObservedAtUTC.UTC(),
		Source:        *c.FXRateSource,
		Label:         EvidenceOwnerSupplied,
	}, true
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

// Approved experimental leverage range for the active asset.
//
// These are CONFIGURABLE EXPERIMENTAL DEFAULTS, not a proven strategy and not
// a venue limit. Below the minimum, the usable capital cannot carry the
// venue's minimum notional at all, so every admission would refuse for a
// reason that is really a configuration mistake; above the maximum, the
// configured stop distance sits inside the liquidation band, where the stop is
// no longer the thing that limits the loss. Leverage itself is VERIFIED
// against the venue and is never set by this process.
//
// The Owner approved up to 50x on 2026-12-24, for CROSSED margin only. There the
// whole wallet backs the position; with ISOLATED margin above 20x the position
// can be liquidated before its stop.
const (
	MinApprovedLeverage         = 3
	MaxApprovedLeverage         = 50
	MaxApprovedIsolatedLeverage = 20
)

// approvedLeverage reports whether the leverage is approved for the margin type.
func approvedLeverage(leverage int, marginType string) bool {
	limit := MaxApprovedIsolatedLeverage
	if marginType == "CROSSED" {
		limit = MaxApprovedLeverage
	}
	return leverage >= MinApprovedLeverage && leverage <= limit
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
	// Async is OPT-IN async-subscription-mode wiring (ASYNC-AI-INTEGRATION-002,
	// final round). Nil, or Enabled false/nil, leaves the existing paid-provider
	// HTTPProvider path for every adapter name completely unchanged.
	Async *AsyncSubscriptionConfig `yaml:"async_subscription"`
}

// AsyncSubscriptionConfig replaces the proposer (and, only when
// EntryPolicy.RequireAgreement is also true, the checker) with an
// AsyncCallbackAdapter instead of an HTTPProvider -- no API key and no paid
// provider initialization is required for a name composed this way. It is
// read only when Enabled is explicitly true; composeDemo never falls back to
// it on its own.
type AsyncSubscriptionConfig struct {
	Enabled *bool `yaml:"enabled"`
	// SecretPath is a file OUTSIDE the repo holding the shared signing
	// secret (schedule.SecretMinLen bytes minimum) for both the inbound
	// callback listener and any outbound dispatch below. It is read with
	// schedule.LoadSecret and never logged, copied, or embedded in any
	// config checked into the repo. Required whenever Enabled is true.
	SecretPath string `yaml:"secret_path"`
	// DispatchURL is the already-configured OpenBot webhook route that
	// receives a newly opened question, signed. Empty means the loopback
	// callback listener still runs -- so a manually triggered analysis run
	// can still answer a question -- but no outbound call is ever attempted.
	DispatchURL string `yaml:"dispatch_url"`
	// DispatchTimeout bounds one background outbound send so a stalled or
	// unreachable endpoint can never block the runtime loop or its stop
	// path. Zero uses AsyncCallbackAdapter's own 10s default.
	DispatchTimeout time.Duration `yaml:"dispatch_timeout"`
	// CallbackListen is an OPTIONAL fixed loopback address (e.g.
	// "127.0.0.1:38080") for the primary (GPT) callback listener. Left
	// empty, the listener binds an OS-assigned ephemeral port, which is
	// fine for a loopback-deps/test run but undisclosed to anyone outside
	// the process -- there is nothing to configure an OpenBot routine's
	// reply target to in advance. Setting this to a specific, known
	// loopback address lets Chief configure that EXACT address into the
	// routine before the process (or the proof harness) ever runs, so the
	// first real signed question already has a preconfigured reply target.
	// Validated loopback-only, same rule as ServiceBindings.Listen.
	CallbackListen string `yaml:"callback_listen"`
}

// AsyncSubscriptionEnabled reports whether cfg's opt-in async-subscription
// path is turned on. It is the one place this boolean is computed, reused by
// composeBound (to relax the providers_enabled gate and skip legacy
// HTTPProvider construction) and by ServiceSwitchesOn/LoadServiceBindings (to
// skip the legacy paid-provider metadata requirement for a subscription-only
// serve) -- one rule, not three copies of it.
func AsyncSubscriptionEnabled(cfg *Config) bool {
	return cfg != nil && cfg.AI != nil && cfg.AI.Async != nil &&
		cfg.AI.Async.Enabled != nil && *cfg.AI.Async.Enabled
}

// Control authorization modes (EXT-R7-01).
//
// ControlAuthorizationOwnerUser is the historic policy and stays the DEFAULT:
// one configured Owner user id is the only identity a control command is
// accepted from. ControlAuthorizationChannelMembers is the Owner-requested
// alternative: any signed human interaction identity delivered inside the
// EXACT approved application, guild and channel may issue the SAME existing
// commands. It widens the identity check only; the signature, freshness,
// application, guild, channel, replay, stage, risk, loss, deadline and budget
// gates are untouched, and approval authority outside the runtime remains the
// Owner's alone.
const (
	ControlAuthorizationOwnerUser      = "owner_user"
	ControlAuthorizationChannelMembers = "channel_members"
	// ControlAuthorizationGuildMembers (Owner, 2026-12-23) is channel_members
	// in EVERY channel of the pinned guild. Application and guild stay exact.
	ControlAuthorizationGuildMembers = "guild_members"
)

// DiscordPolicy is the owner-scoped control surface.
type DiscordPolicy struct {
	// ControlAuthorization selects WHICH signed identities may issue control
	// commands: "owner_user" (default, and what every shipped configuration
	// keeps), "channel_members" or "guild_members". An empty value means "owner_user", so an
	// existing configuration keeps the stricter policy without being edited.
	//
	// This is NOT a membership lookup: nothing here calls Discord to ask who
	// is in the channel. The trust comes from the signed interaction itself —
	// Discord only delivers an interaction whose channel the caller could use,
	// and the receiver pins the application, guild and channel exactly — so the
	// authorized set is "whoever the Owner lets into that one channel".
	ControlAuthorization string `yaml:"control_authorization"`
	// OwnerUserID is the identity allowed to issue control commands under the
	// "owner_user" policy, and is required by it. Under "channel_members" it is
	// optional and, when present, is still an authorized identity.
	OwnerUserID string `yaml:"owner_user_id"`
	// ChannelID is the only channel control is accepted from, except under
	// "guild_members". There it only labels the commands the process sends
	// itself; notifications go wherever the webhook points.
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
	// BotTokenEnvVar optionally names the environment variable holding the
	// application's bot token. When both are set, notices are posted by the bot
	// to ChannelID and the webhook is the fallback. Never the token itself.
	BotTokenEnvVar string `yaml:"bot_token_env"`
	// NotificationsEnabled gates the OUTGOING webhook notifier. It defaults to
	// false: no notification is ever posted, even when WebhookEnvVar names a
	// real secret, until the Owner explicitly turns this on.
	NotificationsEnabled *bool `yaml:"notifications_enabled"`
	// CommandTimeout bounds one command's handling.
	CommandTimeout *time.Duration `yaml:"command_timeout"`
}

// controlMode returns the effective control-authorization policy. An unset
// value is the historic owner-only policy.
func (d *DiscordPolicy) controlMode() string {
	switch strings.ToLower(strings.TrimSpace(d.ControlAuthorization)) {
	case ControlAuthorizationChannelMembers:
		return ControlAuthorizationChannelMembers
	case ControlAuthorizationGuildMembers:
		return ControlAuthorizationGuildMembers
	default:
		return ControlAuthorizationOwnerUser
	}
}

// channelScopedControl reports whether control is authorized by channel or
// guild scope rather than by the single Owner user id.
func (d *DiscordPolicy) channelScopedControl() bool {
	return d.controlMode() != ControlAuthorizationOwnerUser
}

// controlChannel is the ONE channel predicate of the control surface. The
// caller still checks the guild and the application.
func (d *DiscordPolicy) controlChannel(id string) bool {
	if d.controlMode() == ControlAuthorizationGuildMembers {
		return strings.TrimSpace(id) != ""
	}
	return id == d.ChannelID
}

// authorizedControlUser is the ONE identity predicate of the control surface.
// Every path that decides whether a command may be applied — the transport
// scope check, the safety reservation class and the controller's own
// authorization — reads it, so they can never disagree.
//
// It authorizes an IDENTITY only. The caller remains responsible for the
// application, guild and channel bindings, the signature, the freshness and the
// replay check: an authorized identity outside the approved channel is still
// refused.
func (d *DiscordPolicy) authorizedControlUser(userID string) bool {
	id := strings.TrimSpace(userID)
	if id == "" {
		return false
	}
	if d.channelScopedControl() {
		return true
	}
	return id == strings.TrimSpace(d.OwnerUserID)
}

// controlCaller is the identity an IN-PROCESS caller attaches to a control
// command it synthesizes (the loopback, the rehearsal runner, the simulator).
// It is the Owner id when one is configured, so nothing about the existing
// behaviour changes, and a fixed local identity when the channel-scoped policy
// leaves the Owner id unset. It is never an identity that arrives over the
// network.
func (d *DiscordPolicy) controlCaller() string {
	if id := strings.TrimSpace(d.OwnerUserID); id != "" {
		return id
	}
	if d.channelScopedControl() {
		return localControlUserID
	}
	return ""
}

// localControlUserID is the in-process control identity. It contains characters
// a Discord snowflake cannot, so it can never collide with a real user id that
// arrives over the transport.
const localControlUserID = "local:in-process-control"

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
	// Averages selects the trend lines: empty is SMA9/21 (averages.go).
	Averages string `yaml:"averages"`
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
	// Advisor is the optional advice-only model (advisor.go).
	Advisor *AdvisorPolicy `yaml:"advisor"`
	// Strategy optionally replaces the trend-following entry (pullback.go).
	Strategy *StrategyPolicy `yaml:"strategy"`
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
	// The policy file names the asset this process works on. Selecting it here,
	// before anything else is built, keeps every later check on one asset.
	if c.Account != nil && c.Account.Symbol != "" {
		if err := market.SelectActiveAsset(c.Account.Symbol); err != nil {
			return nil, bad("account.symbol", err.Error())
		}
		SyntheticSymbol = market.ActiveSymbol()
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
// maxCommandTimeout keeps every interaction answer inside Discord's 3s window.
const maxCommandTimeout = 2500 * time.Millisecond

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
	if err := c.validateContinuous(); err != nil {
		return err
	}
	if err := c.validateDiscord(); err != nil {
		return err
	}
	if err := c.validateAdvisor(); err != nil {
		return err
	}
	if err := c.validateFeed(); err != nil {
		return err
	}
	return c.validateStrategy()
}

func (c *Config) validateAccount() error {
	a := c.Account
	if a == nil {
		return missing("account")
	}
	if a.Symbol != market.ActiveSymbol() {
		return bad("account.symbol", "must be "+market.ActiveSymbol()+": the active asset is the only symbol in scope")
	}
	if a.ExpectedLeverage == nil {
		return missing("account.expected_leverage")
	}
	if !approvedLeverage(*a.ExpectedLeverage, a.ExpectedMarginType) {
		return bad("account.expected_leverage", fmt.Sprintf(
			"must be within the approved experimental range %d..%d for the active asset, and at most %d "+
				"unless the margin type is CROSSED: below the range the usable capital cannot carry the "+
				"venue's minimum notional, and above it the stop distance is inside the liquidation band. These bounds are a CONFIGURABLE EXPERIMENTAL DEFAULT, not a proven "+
				"setting, and leverage is verified, never set by this process",
			MinApprovedLeverage, MaxApprovedLeverage, MaxApprovedIsolatedLeverage))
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
	if err := c.validateLineStop(); err != nil {
		return err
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
	return c.validateCapital()
}

// validateCapital checks the affordability policy. Every value is mandatory:
// an absent reserve or an absent budget would turn a predicate into a no-op,
// which is exactly the defect this block was added to remove.
func (c *Config) validateCapital() error {
	cp := c.Risk.Capital
	if cp == nil {
		return missing("risk.capital")
	}
	capitalName, capital := "risk.capital.capital_thb", cp.CapitalTHB
	if cp.CapitalUSD != nil {
		if cp.CapitalTHB != nil {
			return bad("risk.capital.capital_usd", "cannot be combined with capital_thb: the capital has one currency")
		}
		if cp.FXRateValidity != nil || cp.FXRateTHBPerUSD != nil || cp.FXRateObservedAtUTC != nil || cp.FXRateSource != nil {
			return bad("risk.capital.capital_usd", "uses no exchange rate, so remove every fx_rate_* field")
		}
		capitalName, capital = "risk.capital.capital_usd", cp.CapitalUSD
	}
	type pf struct {
		name string
		v    *float64
	}
	for _, f := range []pf{
		{capitalName, capital},
		{"risk.capital.capital_reserve_quote", cp.CapitalReserveQuote},
		{"risk.capital.all_in_per_trade_budget_quote", cp.AllInPerTradeBudgetQuote},
		{"risk.capital.assumed_fee_bps_per_side", cp.AssumedFeeBpsPerSide},
		{"risk.capital.assumed_slippage_bps_per_side", cp.AssumedSlippageBpsPerSide},
		{"risk.capital.funding_cap_rate_bps", cp.FundingCapRateBps},
	} {
		if f.v == nil {
			return missing(f.name)
		}
		if err := requireFinite(*f.v, f.name); err != nil {
			return bad(f.name, "must be a finite number: a non-finite bound silently disables every "+
				"comparison made against it")
		}
		if *f.v <= 0 {
			return bad(f.name, "must be greater than zero: zero is not 'unlimited'")
		}
	}
	if cp.MaxFundingSettlementsPerPosition == nil {
		return missing("risk.capital.max_funding_settlements_per_position")
	}
	if *cp.MaxFundingSettlementsPerPosition < 0 {
		return bad("risk.capital.max_funding_settlements_per_position", "cannot be negative")
	}
	for _, f := range []struct {
		name string
		v    *time.Duration
	}{
		{"risk.capital.max_holding_duration", cp.MaxHoldingDuration},
		{"risk.capital.closeout_lead", cp.CloseoutLead},
		{"risk.capital.fx_rate_validity", cp.FXRateValidity},
	} {
		if f.v == nil {
			if cp.CapitalUSD != nil && f.name == "risk.capital.fx_rate_validity" {
				continue
			}
			return missing(f.name)
		}
		if *f.v <= 0 {
			return bad(f.name, "must be greater than zero")
		}
	}
	// The Owner-supplied FX rate is optional, but a PARTIAL one is a
	// configuration error: a rate without its observation time or its source
	// cannot be aged or attributed, and admission would have to guess.
	fxParts := 0
	for _, present := range []bool{cp.FXRateTHBPerUSD != nil, cp.FXRateObservedAtUTC != nil,
		cp.FXRateSource != nil} {
		if present {
			fxParts++
		}
	}
	if fxParts != 0 && fxParts != 3 {
		return bad("risk.capital.fx_rate_thb_per_usd",
			"an Owner-supplied FX rate needs all three of fx_rate_thb_per_usd, "+
				"fx_rate_observed_at_utc and fx_rate_source, or none of them: a rate that cannot be aged "+
				"or attributed is not evidence")
	}
	if fxParts == 3 {
		if err := requireFinite(*cp.FXRateTHBPerUSD, "risk.capital.fx_rate_thb_per_usd"); err != nil {
			return err
		}
		if *cp.FXRateTHBPerUSD <= 0 {
			return bad("risk.capital.fx_rate_thb_per_usd", "must be greater than zero")
		}
		if cp.FXRateObservedAtUTC.IsZero() {
			return bad("risk.capital.fx_rate_observed_at_utc", "must be a real observation time")
		}
		if strings.TrimSpace(*cp.FXRateSource) == "" {
			return bad("risk.capital.fx_rate_source", "must name where the rate came from")
		}
	}
	if cp.UnlimitedHolding && !c.continuous() {
		return bad("risk.capital.unlimited_holding", "needs risk.continuous: otherwise the end of the session closes the position")
	}
	if *cp.CloseoutLead >= *cp.MaxHoldingDuration {
		return bad("risk.capital.closeout_lead",
			"must be shorter than risk.capital.max_holding_duration: closeout starts inside the holding "+
				"window, at holding_deadline minus this lead")
	}
	// The stop-only risk budget is the sizer's target; the all-in estimate
	// adds fees, slippage and funding on top of it, so a budget below the risk
	// per trade could never be satisfied by any size the sizer produces.
	if *cp.AllInPerTradeBudgetQuote <= *c.Risk.RiskPerTradeQuote {
		return bad("risk.capital.all_in_per_trade_budget_quote",
			"must exceed risk.risk_per_trade_quote: the all-in estimate is the stop-only risk PLUS fees, "+
				"slippage and funding, so a smaller budget admits nothing")
	}
	if cp.CapitalUSD != nil && *cp.CapitalReserveQuote >= *cp.CapitalUSD {
		return bad("risk.capital.capital_reserve_quote", "must be below risk.capital.capital_usd")
	}
	// No static reserve-versus-capital check is made for THB on purpose: the
	// reserve is quote (USDT) and capital_thb is THB, so the two are only
	// comparable after an FX rate that is supplied at admission, not in this
	// file. Admission refuses when usable capital is not positive.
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
	if e.Checker == AdapterRule {
		return bad("ai.entry_policy.checker", "the rule adapter can only be the proposer")
	}
	if RuleBasedEnabled(c) {
		// Rule mode must never wait for a model, so no model path may be on.
		if *e.RequireAgreement {
			return bad("ai.entry_policy.require_agreement", "must be false when the proposer is "+AdapterRule)
		}
		if AsyncSubscriptionEnabled(c) || (a.ProvidersEnabled != nil && *a.ProvidersEnabled) {
			return bad("ai", "providers_enabled and async_subscription must be off when the proposer is "+AdapterRule)
		}
	}
	if a.Async != nil && a.Async.Enabled != nil && *a.Async.Enabled {
		if strings.TrimSpace(a.Async.SecretPath) == "" {
			return missing("ai.async_subscription.secret_path")
		}
		if a.Async.DispatchTimeout < 0 {
			return bad("ai.async_subscription.dispatch_timeout", "must not be negative")
		}
		if strings.TrimSpace(a.Async.CallbackListen) != "" {
			if err := ValidateLoopbackListen(a.Async.CallbackListen); err != nil {
				return bad("ai.async_subscription.callback_listen", err.Error())
			}
		}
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
	// The control-authorization policy is validated first: it decides whether
	// the Owner user id is required, and an unrecognised value must never fall
	// back to the wider policy by accident.
	switch strings.ToLower(strings.TrimSpace(d.ControlAuthorization)) {
	case "", ControlAuthorizationOwnerUser:
		if strings.TrimSpace(d.OwnerUserID) == "" {
			return missing("discord.owner_user_id")
		}
	case ControlAuthorizationChannelMembers, ControlAuthorizationGuildMembers:
		// Channel-scoped control is only as narrow as its bindings, so the
		// application and the guild must BOTH be pinned exactly. Without them
		// a channel id alone is not a scope: channel ids are not unique to an
		// installation the Owner controls.
		if strings.TrimSpace(d.ApplicationID) == "" {
			return bad("discord.control_authorization",
				d.controlMode()+" requires discord.application_id: channel-scoped control must be bound to "+
					"exactly one application")
		}
		if strings.TrimSpace(d.GuildID) == "" {
			return bad("discord.control_authorization",
				d.controlMode()+" requires discord.guild_id: channel-scoped control must be bound to exactly "+
					"one server")
		}
	default:
		return bad("discord.control_authorization",
			"must be \"owner_user\", \"channel_members\" or \"guild_members\"")
	}
	if strings.TrimSpace(d.ChannelID) == "" {
		return missing("discord.channel_id")
	}
	if strings.TrimSpace(d.WebhookEnvVar) == "" {
		return missing("discord.webhook_url_env")
	}
	if d.BotTokenEnvVar != "" && !envVarName.MatchString(d.BotTokenEnvVar) {
		return bad("discord.bot_token_env",
			"must be the NAME of an environment variable, never the token itself")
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
	// Discord requires the initial interaction response within 3 seconds. A
	// longer bound would let a busy cycle turn a signed /stop into a timeout
	// the Owner reads as "not received".
	if *d.CommandTimeout > maxCommandTimeout {
		return bad("discord.command_timeout", "must be at most 2.5s: Discord expects the interaction "+
			"response within 3s")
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
	// NotificationsEnabled is new on an existing policy surface: unlike
	// InteractionsEnabled (part of the original contract, required explicit),
	// an older policy that predates this field has never considered it, and
	// "not considered" and "off" are the same safe state for an OUTGOING,
	// non-safety-critical notice. Omitted therefore defaults to false here,
	// the one place it is read as a pointer, rather than failing closed like
	// an unreported safety-relevant flag.
	if d.NotificationsEnabled == nil {
		off := false
		d.NotificationsEnabled = &off
	}
	return nil
}

// envVarName is the shape of an environment variable name. A bot token has dots
// and lower-case letters, so it can never pass for one.
var envVarName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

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
	if err := f.validateAverages(); err != nil {
		return err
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
			"line_stop":                   c.Risk.LineStop,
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
			"control_authorization": c.Discord.controlMode(),
			"owner_user_id":         c.Discord.OwnerUserID,
			"channel_id":            c.Discord.ChannelID,
			"webhook_url_env":       c.Discord.WebhookEnvVar,
			"bot_token_env":         c.Discord.BotTokenEnvVar,
			"command_timeout":       c.Discord.CommandTimeout.String(),
			"notifications_enabled": *c.Discord.NotificationsEnabled,
			"secret_handling":       "the webhook URL is read from the environment at send time and never stored",
		},
		"feed": map[string]any{
			"closed_candles_only":   *c.Feed.ClosedCandlesOnly,
			"timeframe":             c.Feed.Timeframe,
			"warmup_bars":           *c.Feed.WarmupBars,
			"averages":              c.Feed.Averages,
			"strategy":              c.Strategy,
			"reconcile_interval":    c.Feed.ReconcileInterval.String(),
			"max_reconnect_backoff": c.Feed.MaxReconnectBackoff.String(),
			"max_missing_bars":      *c.Feed.MaxMissingBars,
			"require_funding":       *c.Feed.RequireFunding,
			"require_open_interest": *c.Feed.RequireOpenInterest,
		},
	}
}
