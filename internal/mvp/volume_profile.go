package mvp

import "math"

// A volume profile shows at which PRICES trading took place, not when. It is
// estimated from closed candles: each one spreads its volume evenly between its
// low and its high, so it is close to, but not the same as, one built from
// single trades. Volume says nothing about who bought or sold. It is drawn and
// shown to the advisor; no entry, stop or size reads it.
type volumeProfile struct {
	lo, step  float64
	rows      []float64
	poc       int // the busiest row
	from, end int // rows [from, end) hold the value area
}

const (
	profileRows    = 60
	profileMinBars = 20
	// profileValueArea is the share of the volume the value area holds.
	profileValueArea = 0.70
)

// newVolumeProfile returns nil when the candles cannot support a profile.
func newVolumeProfile(bars []Bar) *volumeProfile {
	if len(bars) < profileMinBars {
		return nil
	}
	lo, hi := math.Inf(1), 0.0
	for _, b := range bars {
		if !usablePrice(b.Low) || !usablePrice(b.High) || b.High < b.Low || !(b.Volume >= 0) || math.IsInf(b.Volume, 0) {
			return nil
		}
		lo, hi = math.Min(lo, b.Low), math.Max(hi, b.High)
	}
	if hi <= lo {
		return nil
	}
	p := &volumeProfile{lo: lo, step: (hi - lo) / profileRows, rows: make([]float64, profileRows)}
	row := func(price float64) int { return max(0, min(profileRows-1, int((price-lo)/p.step))) }
	total := 0.0
	for _, b := range bars {
		total += b.Volume
		first, last := row(b.Low), row(b.High)
		if first == last {
			p.rows[first] += b.Volume
			continue
		}
		for i := first; i <= last; i++ {
			from, to := math.Max(b.Low, lo+float64(i)*p.step), math.Min(b.High, lo+float64(i+1)*p.step)
			p.rows[i] += b.Volume * math.Max(0, to-from) / (b.High - b.Low)
		}
	}
	if total <= 0 {
		return nil
	}
	for i, v := range p.rows {
		if v > p.rows[p.poc] {
			p.poc = i
		}
	}
	// The value area grows from the busiest row towards the busier neighbour.
	p.from, p.end = p.poc, p.poc+1
	for held := p.rows[p.poc]; held < total*profileValueArea && (p.from > 0 || p.end < profileRows); {
		below, above := -1.0, -1.0
		if p.from > 0 {
			below = p.rows[p.from-1]
		}
		if p.end < profileRows {
			above = p.rows[p.end]
		}
		if above >= below {
			held += above
			p.end++
		} else {
			held += below
			p.from--
		}
	}
	return p
}

// POC is the middle of the busiest row; VAL and VAH bound the value area.
func (p *volumeProfile) POC() float64 { return p.lo + (float64(p.poc)+0.5)*p.step }
func (p *volumeProfile) VAL() float64 { return p.lo + float64(p.from)*p.step }
func (p *volumeProfile) VAH() float64 { return p.lo + float64(p.end)*p.step }
