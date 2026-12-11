package mvp

import (
	"strings"
	"testing"
	"time"
)

var fixedNow = time.Date(2026, 12, 11, 12, 0, 0, 0, time.UTC)

func warmupBars(t *testing.T, cfg *Config, n int) ([]Bar, time.Duration) {
	t.Helper()
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatalf("timeframe: %v", err)
	}
	// The warmup ends on the timeframe boundary at fixedNow: bars must be grid
	// aligned to pass validation, so the fixture cannot end mid-bar.
	return SyntheticBars(n, tf, fixedNow, 100000, 25), tf
}

func TestSnapshotIsReadyWithABoundedWarmupAndNoNinetyDayRequirement(t *testing.T) {
	cfg := freshConfig(t)
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars)
	s, err := BuildSnapshot(cfg, "BTCUSDT", tf, bars, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if !s.Readiness.ReadyForNewEntry {
		t.Fatalf("a complete bounded warmup must be ready, blockers: %v", s.Readiness.Blockers)
	}
	if s.BarsUsed != *cfg.Feed.WarmupBars {
		t.Fatalf("bars used %d, want %d", s.BarsUsed, *cfg.Feed.WarmupBars)
	}
	if s.ATR <= 0 || s.RSI <= 0 || s.SMAFast <= 0 || s.SMASlow <= 0 {
		t.Fatalf("every indicator must be computed: %+v", s)
	}
	if s.TrendSign != 1 {
		t.Fatalf("an uptrend must report trend sign 1, got %d", s.TrendSign)
	}
	// Absent funding, open interest and mark price are WARNINGS under this
	// policy, and each absence is stated explicitly rather than hidden.
	if len(s.Readiness.Warnings) != 3 {
		t.Fatalf("three absent inputs must each be reported, got %d: %v",
			len(s.Readiness.Warnings), s.Readiness.Warnings)
	}
	joined := strings.Join(s.Readiness.Warnings, " | ")
	for _, want := range []string{"funding", "open-interest", "mark price"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("the absence of %q must be named in the warnings: %v", want, s.Readiness.Warnings)
		}
	}
	// The absence must also be machine readable, with a stated reason.
	if s.Funding.Present || s.Funding.Missing == "" {
		t.Fatalf("absent funding must be explicit with a reason: %+v", s.Funding)
	}
	if s.OpenInterest.Present || s.OpenInterest.Missing == "" {
		t.Fatalf("absent open interest must be explicit with a reason: %+v", s.OpenInterest)
	}
	// A snapshot must identify itself so a model answer can be bound to it.
	if s.SnapshotID == "" {
		t.Fatal("a snapshot must carry an identity")
	}
}

func TestDuplicateAndOutOfOrderBarsCannotChangeAnIndicator(t *testing.T) {
	cfg := freshConfig(t)
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars)
	clean, err := BuildSnapshot(cfg, "BTCUSDT", tf, bars, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}

	// Shuffle deterministically and duplicate every third bar with a corrupted
	// close, which would move every average if duplicates were accepted.
	messy := make([]Bar, 0, len(bars)*2)
	for i := len(bars) - 1; i >= 0; i-- {
		messy = append(messy, bars[i])
		if i%3 == 0 {
			dup := bars[i]
			dup.Close = 1
			dup.High = 1
			dup.Low = 1
			messy = append(messy, dup)
		}
	}
	got, err := BuildSnapshot(cfg, "BTCUSDT", tf, messy, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if got.BarsUsed != clean.BarsUsed {
		t.Fatalf("duplicates must be collapsed: used %d, want %d", got.BarsUsed, clean.BarsUsed)
	}
	if got.SMAFast != clean.SMAFast || got.SMASlow != clean.SMASlow || got.ATR != clean.ATR ||
		got.RSI != clean.RSI || got.LastClose != clean.LastClose {
		t.Fatalf("a duplicated or reordered delivery changed an indicator:\n got %+v\nwant %+v", got, clean)
	}
}

func TestMissingBarsBlockWhenAboveThePolicyLimit(t *testing.T) {
	cfg := freshConfig(t)
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars+6)
	// Remove four consecutive bars from the middle: four missing is above the
	// configured maximum of two.
	holed := append(append([]Bar{}, bars[:10]...), bars[14:]...)
	s, err := BuildSnapshot(cfg, "BTCUSDT", tf, holed, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if s.MissingBars != 4 {
		t.Fatalf("missing bars %d, want 4", s.MissingBars)
	}
	if s.Readiness.ReadyForNewEntry {
		t.Fatal("a warmup with more missing bars than the policy allows must not be ready")
	}
	if !strings.Contains(strings.Join(s.Readiness.Blockers, " "), "missing bars") {
		t.Fatalf("the blocker must name the gap: %v", s.Readiness.Blockers)
	}
}

func TestStaleAndFutureDatedSnapshotsAreRefused(t *testing.T) {
	cfg := freshConfig(t)
	tf, _ := TimeframeDuration(cfg.Feed.Timeframe)

	stale := SyntheticBars(*cfg.Feed.WarmupBars, tf, fixedNow.Add(-2*time.Hour), 100000, 25)
	s, err := BuildSnapshot(cfg, "BTCUSDT", tf, stale, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if s.Readiness.ReadyForNewEntry || !strings.Contains(strings.Join(s.Readiness.Blockers, " "), "stale") {
		t.Fatalf("a stale snapshot must be refused: %v", s.Readiness)
	}

	future := SyntheticBars(*cfg.Feed.WarmupBars, tf, fixedNow.Add(time.Hour), 100000, 25)
	s, err = BuildSnapshot(cfg, "BTCUSDT", tf, future, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if s.Readiness.ReadyForNewEntry {
		t.Fatal("a future-dated snapshot is never a usable input")
	}
}

func TestIncompleteWarmupIsRefused(t *testing.T) {
	cfg := freshConfig(t)
	bars, tf := warmupBars(t, cfg, 5)
	s, err := BuildSnapshot(cfg, "BTCUSDT", tf, bars, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if s.Readiness.ReadyForNewEntry {
		t.Fatal("an incomplete warmup must not be ready")
	}
	if !strings.Contains(strings.Join(s.Readiness.Blockers, " "), "warmup is incomplete") {
		t.Fatalf("blockers: %v", s.Readiness.Blockers)
	}
}

func TestNoBarsAtAllIsRefusedWithoutPanicking(t *testing.T) {
	cfg := freshConfig(t)
	s, err := BuildSnapshot(cfg, "BTCUSDT", 15*time.Minute, nil, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if s.Readiness.ReadyForNewEntry || len(s.Readiness.Blockers) == 0 {
		t.Fatalf("an empty bar set must be refused: %+v", s.Readiness)
	}
}

func TestRequiredFundingOrOpenInterestBlocksReadinessExplicitly(t *testing.T) {
	cfg := freshConfig(t)
	yes := true
	cfg.Feed.RequireFunding = &yes
	cfg.Feed.RequireOpenInterest = &yes
	bars, tf := warmupBars(t, cfg, *cfg.Feed.WarmupBars)

	s, err := BuildSnapshot(cfg, "BTCUSDT", tf, bars, fixedNow, false, false)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if s.Readiness.ReadyForNewEntry {
		t.Fatal("required-but-absent funding and open interest must block readiness")
	}
	joined := strings.Join(s.Readiness.Blockers, " ")
	if !strings.Contains(joined, "funding") || !strings.Contains(joined, "open-interest") {
		t.Fatalf("both absences must be named: %v", s.Readiness.Blockers)
	}

	// With both present, readiness returns, and the strategy effect is explicit
	// rather than inferred.
	s, err = BuildSnapshot(cfg, "BTCUSDT", tf, bars, fixedNow, true, true)
	if err != nil {
		t.Fatalf("BuildSnapshot: %v", err)
	}
	if !s.Readiness.ReadyForNewEntry {
		t.Fatalf("with both series present the snapshot must be ready: %v", s.Readiness.Blockers)
	}
}
