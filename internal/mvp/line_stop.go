package mvp

import "math"

// LineStop places the protective stop just beyond the slow average instead of
// at a fixed distance. risk.stop_distance_bps stays the widest stop allowed.
type LineStop struct {
	// ATRBeyond is how far past the slow average the stop sits, in ATRs.
	ATRBeyond float64 `yaml:"atr_beyond"`
	// MinStopBps keeps the stop clear of ordinary spread and slippage.
	MinStopBps float64 `yaml:"min_stop_bps"`
	// RewardRatio is the take-profit distance as a multiple of the stop's.
	RewardRatio float64 `yaml:"reward_ratio"`
}

func (c *Config) validateLineStop() error {
	l := c.Risk.LineStop
	if l == nil {
		return nil
	}
	if !(l.ATRBeyond >= 0 && l.ATRBeyond <= 5) {
		return bad("risk.line_stop.atr_beyond", "must be between 0 and 5")
	}
	if !(l.MinStopBps >= 5 && l.MinStopBps <= *c.Risk.StopDistanceBps) {
		return bad("risk.line_stop.min_stop_bps", "must be between 5 and risk.stop_distance_bps")
	}
	if !(l.RewardRatio >= 0.5 && l.RewardRatio <= 10) {
		return bad("risk.line_stop.reward_ratio", "must be between 0.5 and 10")
	}
	return nil
}

// entryPolicy returns the policy this entry is sized and protected with. The
// distance is measured on the snapshot and applied as a fraction, because the
// public and the Demo price are different planes. When the average is not on
// the protective side (an entry pressed against the trend) or is too far away,
// the widest stop applies. The loaded policy is never modified.
func entryPolicy(cfg *Config, s Snapshot, action EntryAction) *Config {
	l := cfg.Risk.LineStop
	if l == nil {
		return cfg
	}
	sign := 1.0
	if action == ActionShort {
		sign = -1
	}
	widest := *cfg.Risk.StopDistanceBps
	stop := widest
	if s.LastClose > 0 && s.SMASlow > 0 && s.ATR > 0 {
		if toLine := sign * (s.LastClose - s.SMASlow); toLine > 0 {
			d := (toLine + l.ATRBeyond*s.ATR) / s.LastClose * 1e4
			if !math.IsNaN(d) && d < widest {
				stop = math.Max(d, l.MinStopBps)
			}
		}
	}
	target := stop * l.RewardRatio
	c, risk := *cfg, *cfg.Risk
	risk.StopDistanceBps, risk.TakeProfitBps = &stop, &target
	c.Risk = &risk
	return &c
}
