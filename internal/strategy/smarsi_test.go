package strategy

import (
	"math"
	"testing"
)

func TestSMARSIEntry(t *testing.T) {
	up := Inputs{Close: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}
	down := Inputs{Close: 3580, SMAFast: 3585, SMASlow: 3595, ATR: 10, RSI: 40}
	with := func(in Inputs, f func(*Inputs)) Inputs { f(&in); return in }
	for name, c := range map[string]struct {
		in   Inputs
		want Signal
	}{
		"uptrend":             {up, Long},
		"downtrend":           {down, Short},
		"overbought":          {with(up, func(i *Inputs) { i.RSI = 70 }), NoTrade},
		"oversold":            {with(down, func(i *Inputs) { i.RSI = 30 }), NoTrade},
		"weak momentum":       {with(up, func(i *Inputs) { i.RSI = 50 }), NoTrade},
		"sideways":            {with(up, func(i *Inputs) { i.SMASlow = 3613 }), NoTrade},
		"price below fast":    {with(up, func(i *Inputs) { i.Close = 3614 }), NoTrade},
		"no ATR":              {with(up, func(i *Inputs) { i.ATR = 0 }), NoTrade},
		"NaN RSI":             {with(up, func(i *Inputs) { i.RSI = math.NaN() }), NoTrade},
		"nothing at all":      {Inputs{}, NoTrade},
		"infinite fast value": {with(up, func(i *Inputs) { i.SMAFast = math.Inf(1) }), NoTrade},
	} {
		if got, why := SMARSIEntry(c.in); got != c.want {
			t.Errorf("%s: got %s (%s), want %s", name, got, why, c.want)
		}
	}
}

func TestSMARSIExit(t *testing.T) {
	up := Inputs{Close: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}
	down := Inputs{Close: 3580, SMAFast: 3585, SMASlow: 3595, ATR: 10, RSI: 40}
	for _, c := range []struct {
		long bool
		in   Inputs
		want Signal
	}{{true, up, Hold}, {true, down, Close}, {false, down, Hold}, {false, up, Close}, {true, Inputs{}, Hold}} {
		if got, _ := SMARSIExit(c.long, c.in); got != c.want {
			t.Errorf("long=%v %+v: got %s want %s", c.long, c.in, got, c.want)
		}
	}
}
