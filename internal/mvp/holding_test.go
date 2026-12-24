package mvp

import (
	"testing"
	"time"
)

func TestNothingButTheExitsClosesAPositionWithoutAHoldingLimit(t *testing.T) {
	for _, unlimited := range []bool{true, false} {
		c := frequentConfig(t)
		c.Risk.Capital.UnlimitedHolding = unlimited
		r := &Runtime{cfg: c, episode: EpisodeAnchor{Active: true, Known: true, EpisodeID: "e", FirstProvenFillUTC: fixedNow}}
		for _, held := range []time.Duration{4 * time.Hour, 30 * time.Hour, 30 * 24 * time.Hour} {
			if due, why := r.closeoutDue(fixedNow.Add(held)); due == unlimited {
				t.Errorf("unlimited %v, held %s: due %v (%s)", unlimited, held, due, why)
			}
		}
		r.fundingExit = true
		if due, _ := r.closeoutDue(fixedNow.Add(time.Minute)); due == unlimited {
			t.Errorf("unlimited %v: funding exit %v", unlimited, due)
		}
	}
	if !frequentConfig(t).Risk.Capital.UnlimitedHolding || pullbackConfig(t).Risk.Capital.UnlimitedHolding {
		t.Fatal("only the frequent policy holds without a limit")
	}
	c := frequentConfig(t)
	c.Risk.Continuous = false
	if c.Validate() == nil {
		t.Fatal("a session end would close the position")
	}
}

// The candles before the entry leave the window after about 36 hours.
func TestALongPositionKeepsItsProfitLock(t *testing.T) {
	for _, sign := range []float64{1, -1} {
		pol := pullbackConfig(t)
		bars, exp, opened := lockedTrade(sign, 14)
		r := &Runtime{cfg: pol, feed: &Feed{}, episode: EpisodeAnchor{Active: true, FirstProvenFillUTC: opened}}
		r.feed.bars = bars
		level, passed := r.lockLevel(exp)
		if level != 3600+sign*12 || !passed {
			t.Fatalf("level %v passed %v", level, passed)
		}
		r.feed.bars = bars[len(bars)-1:]
		r.feed.bars[0].Close = 3600 + sign*5
		if again, still := r.lockLevel(exp); again != level || !still {
			t.Fatalf("the lock was forgotten: level %v passed %v", again, still)
		}
		exp.UnrealizedQuote = (11 - 3) * exp.FilledBaseQty
		if due, _ := r.lockDue(exp); !due {
			t.Fatal("back at the moved stop, but still open")
		}
		r.episode.FirstProvenFillUTC = opened.Add(time.Hour) // another position
		if other, was := r.lockLevel(exp); other != 0 || was {
			t.Fatalf("a new position inherited the lock: %v %v", other, was)
		}
	}
}
