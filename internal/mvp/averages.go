package mvp

import "fmt"

// AveragesEMA trades on EMA 20, 100 and 200 instead of SMA 9 and 21: the trend
// is the order of the three, and the slow line is EMA100. Snapshots and stored
// rows keep the field names sma_fast (EMA20) and sma_slow (EMA100); the policy
// version tells which one was in force.
const AveragesEMA = "ema_20_100_200"

const (
	emaFast, emaSlow, emaBase = 20, 100, 200
	// An EMA has no fixed window. With 400 candles the starting value weighs
	// under 2% in EMA200; one REST read returns at most 500.
	emaMinWarmup, emaMaxWarmup = 400, 490
)

func (f *FeedPolicy) ema() bool { return f != nil && f.Averages == AveragesEMA }

// averageNames are the fast and the slow line as shown to a person.
func (f *FeedPolicy) averageNames() [2]string {
	if f.ema() {
		return [2]string{fmt.Sprintf("EMA%d", emaFast), fmt.Sprintf("EMA%d", emaSlow)}
	}
	return [2]string{fmt.Sprintf("SMA%d", smaFastWindow), fmt.Sprintf("SMA%d", smaSlowWindow)}
}

func (f *FeedPolicy) validateAverages() error {
	switch f.Averages {
	case "":
		return nil
	case AveragesEMA:
		if *f.WarmupBars < emaMinWarmup || *f.WarmupBars > emaMaxWarmup {
			return bad("feed.warmup_bars", fmt.Sprintf("must be %d to %d with feed.averages %s",
				emaMinWarmup, emaMaxWarmup, AveragesEMA))
		}
		return nil
	}
	return bad("feed.averages", "must be empty or "+AveragesEMA)
}

// emaSeries starts from the first value; early entries are not settled.
func emaSeries(values []float64, n int) []float64 {
	out := make([]float64, len(values))
	k := 2 / (float64(n) + 1)
	for i, v := range values {
		if i == 0 {
			out[i] = v
			continue
		}
		out[i] = out[i-1] + k*(v-out[i-1])
	}
	return out
}

// ema is the latest value, or 0 with fewer than n values.
func ema(values []float64, n int) float64 {
	if len(values) < n || n < 1 {
		return 0
	}
	return emaSeries(values, n)[len(values)-1]
}

// averageSeries is one line of the chart, 0 where it has no value yet.
func averageSeries(bars []Bar, n int, exponential bool) []float64 {
	closes := make([]float64, len(bars))
	for i, b := range bars {
		closes[i] = b.Close
	}
	out := make([]float64, len(bars))
	if exponential {
		copy(out, emaSeries(closes, n))
	}
	for i := range out {
		if i < n-1 {
			out[i] = 0
		} else if !exponential {
			out[i] = sma(closes[:i+1], n)
		}
	}
	return out
}
