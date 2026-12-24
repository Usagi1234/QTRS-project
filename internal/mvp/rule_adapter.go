package mvp

import (
	"context"
	"fmt"
	"strings"

	"qtrs/internal/strategy"
)

// AdapterRule names the deterministic SMA + RSI rules as the entry proposer.
const AdapterRule = strategy.SMARSIName

// RuleBasedEnabled reports whether this configuration trades on rules alone.
// It needs no provider, no webhook and no callback listener.
func RuleBasedEnabled(cfg *Config) bool {
	return cfg != nil && cfg.AI != nil && cfg.AI.Entry != nil && cfg.AI.Entry.Proposer == AdapterRule
}

// RuleAdapter answers through the ordinary Adapter interface, so every
// existing gate, limit, audit row and protection step applies unchanged.
type RuleAdapter struct{}

var _ Adapter = RuleAdapter{}

func (RuleAdapter) Name() string { return AdapterRule }

func ruleInputs(b Brief) strategy.Inputs {
	return strategy.Inputs{Close: b.LastClose, SMAFast: b.SMAFast, SMASlow: b.SMASlow, Base: b.Base, ATR: b.ATR, RSI: b.RSI}
}

// ruleAnswer reports zero usage as a FACT: no model was called.
func ruleAnswer(s strategy.Signal, why string) RawResponse {
	return RawResponse{Action: string(s), Confidence: 1, Rationale: why, UsageReported: true}
}

func (RuleAdapter) ProposeEntry(_ context.Context, b Brief) (RawResponse, error) {
	if b.PullbackRules {
		if b.Setup == nil {
			return ruleAnswer(strategy.NoTrade, "the pullback cannot be judged: values are missing"), nil
		}
		return ruleAnswer(pullbackEntry(b.Setup)), nil
	}
	return ruleAnswer(strategy.SMARSIEntry(ruleInputs(b))), nil
}

func (RuleAdapter) ReviewPosition(_ context.Context, b Brief) (RawResponse, error) {
	if b.OpenPosition == nil {
		return RawResponse{}, fmt.Errorf("%w: a rule exit needs the open position", ErrProposalInvalid)
	}
	if b.PullbackRules {
		return ruleAnswer(strategy.Hold, "the stop, the target, the profit lock and the holding limit close it"), nil
	}
	switch Side(strings.ToUpper(b.OpenPosition.Side)) {
	case SideLong:
		return ruleAnswer(strategy.SMARSIExit(true, ruleInputs(b))), nil
	case SideShort:
		return ruleAnswer(strategy.SMARSIExit(false, ruleInputs(b))), nil
	}
	return RawResponse{}, fmt.Errorf("%w: unknown position side", ErrProposalInvalid)
}
