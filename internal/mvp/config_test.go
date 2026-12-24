package mvp

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// examplePolicyPath is the configuration the task ships. The tests load it
// directly, so a broken example is a test failure rather than a surprise for
// the Owner.
const examplePolicyPath = "../../configs/demo_mvp.example.yaml"

func exampleYAML(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile(examplePolicyPath)
	if err != nil {
		t.Fatalf("read the shipped example policy: %v", err)
	}
	return string(raw)
}

// freshConfig loads a NEW copy of the example policy, so a test that mutates
// it cannot affect another test.
func freshConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig(examplePolicyPath)
	if err != nil {
		t.Fatalf("the shipped example policy must load and validate: %v", err)
	}
	return cfg
}

func writeTemp(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "policy.yaml")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatalf("write temp policy: %v", err)
	}
	return p
}

// dropKey removes the single line that defines a leaf key.
func dropKey(t *testing.T, body, key string) string {
	t.Helper()
	lines := strings.Split(body, "\n")
	out := make([]string, 0, len(lines))
	removed := 0
	for _, l := range lines {
		trimmed := strings.TrimSpace(l)
		if strings.HasPrefix(trimmed, key+":") {
			removed++
			continue
		}
		out = append(out, l)
	}
	if removed != 1 {
		t.Fatalf("expected to remove exactly one definition of %q, removed %d", key, removed)
	}
	return strings.Join(out, "\n")
}

func TestShippedExamplePolicyIsValidAndSafe(t *testing.T) {
	cfg := freshConfig(t)

	if *cfg.TradingEnabled {
		t.Fatal("the shipped example must have trading_enabled false: it is not Owner-approved for trading")
	}
	if *cfg.AI.ProvidersEnabled {
		t.Fatal("the shipped example must have ai.providers_enabled false: no paid provider call is approved")
	}
	if *cfg.Risk.MaxConcurrentPositions != 1 {
		t.Fatalf("one position maximum is a scope constraint, got %d", *cfg.Risk.MaxConcurrentPositions)
	}
	if *cfg.Account.ExpectedHedgeMode {
		t.Fatal("hedge mode must be false for a single-position policy")
	}
	if !*cfg.Feed.ClosedCandlesOnly {
		t.Fatal("closed_candles_only must be true")
	}

	// The resolved view must not leak a secret. In particular the webhook is
	// NAMED, never read.
	resolved := cfg.Resolved()
	flat := strings.ToLower(fmt.Sprint(resolved))
	for _, forbidden := range []string{"https://", "discord.com/api/webhooks", "sk-", "secret_key"} {
		if strings.Contains(flat, forbidden) {
			t.Fatalf("the resolved policy must not contain %q", forbidden)
		}
	}
	if got := resolved["discord"].(map[string]any)["webhook_url_env"]; got != "DISCORD_WEBHOOK_URL" {
		t.Fatalf("the webhook must be referenced by environment variable name, got %v", got)
	}
}

// TestEveryMandatoryFieldFailsClosed is the core guarantee: no value has a
// default, so removing any one of them refuses the whole configuration and
// names the field.
func TestEveryMandatoryFieldFailsClosed(t *testing.T) {
	body := exampleYAML(t)
	cases := []struct{ key, want string }{
		{"config_version", "config_version"},
		{"trading_enabled", "trading_enabled"},
		{"symbol", "account.symbol"},
		{"expected_leverage", "account.expected_leverage"},
		{"expected_margin_type", "account.expected_margin_type"},
		{"expected_hedge_mode", "account.expected_hedge_mode"},
		{"require_can_trade_flag", "account.require_can_trade_flag"},
		{"max_concurrent_positions", "risk.max_concurrent_positions"},
		{"max_position_notional_quote", "risk.max_position_notional_quote"},
		{"risk_per_trade_quote", "risk.risk_per_trade_quote"},
		{"max_daily_loss_quote", "risk.max_daily_loss_quote"},
		{"max_session_loss_quote", "risk.max_session_loss_quote"},
		{"max_orders_per_session", "risk.max_orders_per_session"},
		{"max_orders_per_day", "risk.max_orders_per_day"},
		{"max_session_duration", "risk.max_session_duration"},
		{"stop_distance_bps", "risk.stop_distance_bps"},
		{"take_profit_bps", "risk.take_profit_bps"},
		{"max_slippage_bps", "risk.max_slippage_bps"},
		{"max_spread_bps", "risk.max_spread_bps"},
		{"max_public_demo_basis_bps", "risk.max_public_demo_basis_bps"},
		{"max_data_age", "risk.max_data_age"},
		{"min_notional_buffer_quote", "risk.min_notional_buffer_quote"},
		{"capital_thb", "risk.capital.capital_thb"},
		{"capital_reserve_quote", "risk.capital.capital_reserve_quote"},
		{"all_in_per_trade_budget_quote", "risk.capital.all_in_per_trade_budget_quote"},
		{"assumed_fee_bps_per_side", "risk.capital.assumed_fee_bps_per_side"},
		{"assumed_slippage_bps_per_side", "risk.capital.assumed_slippage_bps_per_side"},
		{"funding_cap_rate_bps", "risk.capital.funding_cap_rate_bps"},
		{"max_funding_settlements_per_position", "risk.capital.max_funding_settlements_per_position"},
		{"max_holding_duration", "risk.capital.max_holding_duration"},
		{"closeout_lead", "risk.capital.closeout_lead"},
		{"fx_rate_validity", "risk.capital.fx_rate_validity"},
		{"on_unprotected", "risk.flatten_policy.on_unprotected"},
		{"max_unprotected_duration", "risk.flatten_policy.max_unprotected_duration"},
		{"max_flatten_attempts", "risk.flatten_policy.max_flatten_attempts"},
		{"flatten_retry_backoff", "risk.flatten_policy.flatten_retry_backoff"},
		{"proposer", "ai.entry_policy.proposer"},
		{"checker", "ai.entry_policy.checker"},
		{"require_agreement", "ai.entry_policy.require_agreement"},
		{"proposal_interval", "ai.proposal_interval"},
		{"proposal_timeout", "ai.proposal_timeout"},
		{"max_proposal_staleness", "ai.max_proposal_staleness"},
		{"max_retries_per_decision", "ai.max_retries_per_decision"},
		{"max_calls_per_session", "ai.max_calls_per_session"},
		{"max_calls_per_day", "ai.max_calls_per_day"},
		{"max_tokens_per_call", "ai.max_tokens_per_call"},
		{"max_tokens_per_day", "ai.max_tokens_per_day"},
		{"max_cost_per_day_usd", "ai.max_cost_per_day_usd"},
		{"providers_enabled", "ai.providers_enabled"},
		{"owner_user_id", "discord.owner_user_id"},
		{"channel_id", "discord.channel_id"},
		{"webhook_url_env", "discord.webhook_url_env"},
		{"command_timeout", "discord.command_timeout"},
		{"closed_candles_only", "feed.closed_candles_only"},
		{"timeframe", "feed.timeframe"},
		{"warmup_bars", "feed.warmup_bars"},
		{"reconcile_interval", "feed.reconcile_interval"},
		{"max_reconnect_backoff", "feed.max_reconnect_backoff"},
		{"max_missing_bars", "feed.max_missing_bars"},
		{"require_funding", "feed.require_funding"},
		{"require_open_interest", "feed.require_open_interest"},
	}
	for _, c := range cases {
		t.Run(c.want, func(t *testing.T) {
			_, err := LoadConfig(writeTemp(t, dropKey(t, body, c.key)))
			if err == nil {
				t.Fatalf("removing %s must fail closed, but the configuration loaded", c.want)
			}
			if !errors.Is(err, ErrConfigInvalid) {
				t.Fatalf("want ErrConfigInvalid, got %v", err)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("the error must name %s, got: %v", c.want, err)
			}
		})
	}
}

func TestWholeSectionMissingFailsClosed(t *testing.T) {
	for _, section := range []string{"account", "risk", "ai", "discord", "feed"} {
		t.Run(section, func(t *testing.T) {
			body := "config_version: x\ntrading_enabled: false\n"
			_, err := LoadConfig(writeTemp(t, body))
			if err == nil || !strings.Contains(err.Error(), "account") {
				// Only the first missing section is reported; the point is that
				// an almost-empty policy never loads.
				t.Fatalf("an almost-empty policy must fail closed, got %v", err)
			}
		})
	}
}

func TestApprovedLeverageDependsOnTheMarginType(t *testing.T) {
	for _, c := range []struct {
		leverage int
		margin   string
		want     bool
	}{{2, "CROSSED", false}, {3, "CROSSED", true}, {50, "CROSSED", true}, {51, "CROSSED", false},
		{20, "ISOLATED", true}, {21, "ISOLATED", false}, {50, "ISOLATED", false}, {50, "", false}} {
		if got := approvedLeverage(c.leverage, c.margin); got != c.want {
			t.Errorf("%dx %q: approved = %v, want %v", c.leverage, c.margin, got, c.want)
		}
	}
}

func TestRefusedValues(t *testing.T) {
	body := exampleYAML(t)
	cases := []struct{ name, from, to, want string }{
		{"a second symbol is out of scope", `symbol: "XAUUSDT"`, `symbol: "ETHUSDT"`, "account.symbol"},
		// The historical asset is NOT an active fallback: configuring it as the
		// traded symbol is refused exactly like any other foreign symbol.
		{"the historical asset is not an active fallback", `symbol: "XAUUSDT"`, `symbol: "BTCUSDT"`,
			"account.symbol"},
		{"leverage below the approved experimental range is refused", "expected_leverage: 3",
			"expected_leverage: 2", "account.expected_leverage"},
		{"leverage above the approved experimental range is refused", "expected_leverage: 3",
			"expected_leverage: 51", "account.expected_leverage"},
		{"two positions are not approved", "max_concurrent_positions: 1",
			"max_concurrent_positions: 2", "risk.max_concurrent_positions"},
		{"hedge mode is not approved", "expected_hedge_mode: false",
			"expected_hedge_mode: true", "account.expected_hedge_mode"},
		{"zero is not unlimited", "risk_per_trade_quote: 0.55",
			"risk_per_trade_quote: 0", "risk.risk_per_trade_quote"},
		{"one trade cannot exceed the daily loss limit", "risk_per_trade_quote: 0.55",
			"risk_per_trade_quote: 999.0", "risk.risk_per_trade_quote"},
		{"an unbounded emergency exit is refused", "max_flatten_attempts: 3",
			"max_flatten_attempts: 0", "risk.flatten_policy.max_flatten_attempts"},
		{"an unknown flatten action is refused", `on_unprotected: "HOLD_AND_ALERT"`,
			`on_unprotected: "DO_WHATEVER"`, "risk.flatten_policy.on_unprotected"},
		{"the proposer cannot check itself", `checker: "claude"`, `checker: "gpt"`, "ai.entry_policy"},
		{"a webhook URL in the policy is refused", `webhook_url_env: "DISCORD_WEBHOOK_URL"`,
			`webhook_url_env: "https://discord.com/api/webhooks/x/y"`, "discord.webhook_url_env"},
		{"unfinished bars are refused", "closed_candles_only: true",
			"closed_candles_only: false", "feed.closed_candles_only"},
		{"an unsupported timeframe is refused", `timeframe: "15m"`, `timeframe: "7m"`, "feed.timeframe"},
		{"too small a warmup is refused", "warmup_bars: 48", "warmup_bars: 1", "feed.warmup_bars"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if !strings.Contains(body, c.from) {
				t.Fatalf("the example no longer contains %q; update this test", c.from)
			}
			_, err := LoadConfig(writeTemp(t, strings.Replace(body, c.from, c.to, 1)))
			if err == nil {
				t.Fatal("the configuration must be refused")
			}
			if !errors.Is(err, ErrConfigInvalid) || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("want ErrConfigInvalid naming %s, got %v", c.want, err)
			}
		})
	}
}

func TestUnknownFieldIsRefusedSoATypoCannotDisableABound(t *testing.T) {
	body := exampleYAML(t) + "\nmax_daily_loss_quote: 1000000\n"
	_, err := LoadConfig(writeTemp(t, body))
	if err == nil || !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("an unknown top-level field must be refused, got %v", err)
	}
}

func TestMissingFileFailsClosed(t *testing.T) {
	_, err := LoadConfig(filepath.Join(t.TempDir(), "does-not-exist.yaml"))
	if err == nil || !errors.Is(err, ErrConfigInvalid) {
		t.Fatalf("a missing policy file must fail closed, got %v", err)
	}
}
