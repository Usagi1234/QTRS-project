package mvp

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"sort"
	"strings"
	"time"
)

// Price charts attached to Discord cards. A chart is an illustration only: it is
// drawn by the notifier's worker, never by the trading loop, and a chart that
// cannot be drawn or uploaded leaves the ordinary card.

// tradeChart is what one picture shows. A price of 0 is absent.
type tradeChart struct {
	symbol, timeframe  string
	ema                bool  // EMA20/100/200 instead of SMA9/21
	bars               []Bar // closed candles, oldest first
	side               Side
	entry, tp, sl      float64
	exit               float64
	now                float64
	openedUTC, exitUTC time.Time
}

const (
	chartW, chartH = 800, 770
	chartBars      = 48
	chartMinBars   = 10
	// chartSlots leaves room right of the last closed candle for the marks of
	// something that happened after it.
	chartSlots                               = chartBars + 2
	plotLeft, plotRight, plotTop, plotBottom = 16.0, 604.0, 64.0, 552.0
	chartLabelGap                            = 26.0
	chartTextSize                            = 17.0
	chartProfileW                            = 170.0 // the busiest row
	volumeTop, volumeBottom                  = 562.0, 612.0
	rsiTop, rsiBottom                        = 630.0, 722.0
)

var (
	chartBack   = color.RGBA{0x13, 0x17, 0x22, 0xff}
	chartInk    = color.RGBA{0xef, 0xef, 0xef, 0xff}
	chartMuted  = color.RGBA{0x9c, 0x9c, 0x9c, 0xff}
	chartGrid   = color.RGBA{0x26, 0x2b, 0x38, 0xff}
	chartUp     = color.RGBA{0x26, 0xa6, 0x9a, 0xff}
	chartDown   = color.RGBA{0xef, 0x53, 0x50, 0xff}
	chartProfit = color.RGBA{0x4f, 0xd1, 0x8b, 0xff}
	chartLoss   = color.RGBA{0xff, 0x8a, 0x8a, 0xff}
	chartFast   = color.RGBA{0xf2, 0xa6, 0x00, 0xff}
	chartSlow   = color.RGBA{0x6f, 0xb1, 0xf5, 0xff}
	chartBase   = color.RGBA{0xc9, 0x8b, 0xf0, 0xff}
	chartVolume = color.RGBA{0x8f, 0xa3, 0xc4, 0xff}
)

var errChart = errors.New("mvp: the chart cannot be drawn from this data")

func usablePrice(v float64) bool { return v > 0 && !math.IsInf(v, 0) && !math.IsNaN(v) }

// PNG draws the chart.
func (t *tradeChart) PNG() (out []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			out, err = nil, errChart
		}
	}()
	if t == nil || len(t.bars) < chartMinBars {
		return nil, errChart
	}
	for _, b := range t.bars {
		if !usablePrice(b.Open) || !usablePrice(b.High) || !usablePrice(b.Low) || !usablePrice(b.Close) || b.High < b.Low {
			return nil, errChart
		}
	}
	first := max(0, len(t.bars)-chartBars)
	view := t.bars[first:]
	lo, hi := math.Inf(1), 0.0
	for _, b := range view {
		lo, hi = math.Min(lo, b.Low), math.Max(hi, b.High)
	}
	for _, p := range []float64{t.entry, t.tp, t.sl, t.exit, t.now} {
		if usablePrice(p) {
			lo, hi = math.Min(lo, p), math.Max(hi, p)
		}
	}
	pad := math.Max((hi-lo)*0.05, hi*1e-5)
	lo, hi = lo-pad, hi+pad
	y := func(p float64) float64 { return plotTop + (hi-p)/(hi-lo)*(plotBottom-plotTop) }
	w := (plotRight - plotLeft) / chartSlots
	x := func(i int) float64 { return plotLeft + w*(float64(i)+0.5) }

	c := &canvas{image.NewRGBA(image.Rect(0, 0, chartW, chartH))}
	c.rect(0, 0, chartW, chartH, chartBack, 1)
	for i := 1; i < 5; i++ {
		gy := plotTop + (plotBottom-plotTop)*float64(i)/5
		c.line(plotLeft, gy, plotRight, gy, 1, chartGrid)
	}

	ref := t.entry
	if !usablePrice(ref) {
		ref = t.now
	}
	if usablePrice(ref) {
		if usablePrice(t.tp) {
			c.rect(plotLeft, math.Min(y(ref), y(t.tp)), plotRight, math.Max(y(ref), y(t.tp)), chartUp, 0.10)
		}
		if usablePrice(t.sl) {
			c.rect(plotLeft, math.Min(y(ref), y(t.sl)), plotRight, math.Max(y(ref), y(t.sl)), chartDown, 0.10)
		}
	}

	// The volume profile sits behind the candles, growing left from the edge.
	profile, poc := newVolumeProfile(t.bars), 0.0
	if profile != nil {
		for i, v := range profile.rows {
			top := math.Max(plotTop, y(profile.lo+float64(i+1)*profile.step)+1)
			bottom := math.Min(plotBottom, y(profile.lo+float64(i)*profile.step))
			if v <= 0 || bottom <= top {
				continue
			}
			alpha := 0.18
			if i >= profile.from && i < profile.end {
				alpha = 0.36
			}
			c.rect(plotRight-chartProfileW*v/profile.rows[profile.poc], top, plotRight, bottom, chartVolume, alpha)
		}
		if at := y(profile.POC()); at >= plotTop && at <= plotBottom {
			poc = profile.POC()
		}
	}

	for i, b := range view {
		col := chartUp
		if b.Close < b.Open {
			col = chartDown
		}
		c.line(x(i), y(b.High), x(i), y(b.Low), 2, col)
		top, bottom := y(math.Max(b.Open, b.Close)), y(math.Min(b.Open, b.Close))
		c.rect(x(i)-w*0.34, top, x(i)+w*0.34, math.Max(bottom, top+2), col, 1)
	}
	lines := chartLines(t.ema)
	for _, l := range lines {
		c.average(averageSeries(t.bars, l.n, t.ema), first, l.col, x, y)
	}

	c.volumePanel(view, x, w)
	c.rsiPanel(t.bars, first, x, y)

	type level struct {
		name  string
		price float64
		col   color.RGBA
		at    float64
	}
	var levels []level
	for _, l := range []level{{"TP", t.tp, chartProfit, 0}, {"SL", t.sl, chartLoss, 0},
		{"IN", t.entry, chartInk, 0}, {"OUT", t.exit, chartFast, 0}, {"NOW", t.now, chartInk, 0},
		{"POC", poc, chartVolume, 0}} {
		if usablePrice(l.price) {
			l.at = y(l.price)
			c.dashed(plotLeft, plotRight, l.at, l.col)
			levels = append(levels, l)
		}
	}
	// Labels of close prices are moved apart rather than drawn over each other.
	sort.SliceStable(levels, func(i, j int) bool { return levels[i].at < levels[j].at })
	for i := 1; i < len(levels); i++ {
		levels[i].at = math.Max(levels[i].at, levels[i-1].at+chartLabelGap)
	}
	limit := plotBottom
	for i := len(levels) - 1; i >= 0; i-- {
		levels[i].at = math.Min(levels[i].at, limit)
		limit = levels[i].at - chartLabelGap
	}
	for _, l := range levels {
		c.text(plotRight+10, l.at-chartTextSize/2, l.name, chartTextSize, l.col)
		c.text(chartW-10-textWidth(chartPrice(l.price), chartTextSize), l.at-chartTextSize/2, chartPrice(l.price), chartTextSize, l.col)
	}

	// slot finds the candle an instant belongs to; later ones go after the last.
	slot := func(at time.Time) (int, bool) {
		if at.IsZero() || at.Before(view[0].OpenTimeUTC) {
			return 0, false
		}
		for i, b := range view {
			if at.Before(b.CloseTimeExclusive) {
				return i, true
			}
		}
		return len(view), true
	}
	if i, ok := slot(t.openedUTC); ok && usablePrice(t.entry) {
		c.dot(x(i), y(t.entry), chartInk)
	}
	if i, ok := slot(t.exitUTC); ok && usablePrice(t.exit) {
		c.dot(x(i), y(t.exit), chartFast)
	}

	c.text(plotLeft, 24, t.symbol+"  "+t.timeframe, 20, chartInk)
	at := plotRight
	for _, l := range lines {
		at -= textWidth(l.name, chartTextSize)
		c.text(at, 25, l.name, chartTextSize, l.col)
		at -= 24
	}
	for i := 3; i < len(view); i += 14 {
		s := view[i].OpenTimeUTC.In(thaiZone).Format("15:04")
		c.text(math.Max(plotLeft, x(i)-textWidth(s, 15)/2), 740, s, 15, chartMuted)
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, c.img); err != nil {
		return nil, errChart
	}
	return buf.Bytes(), nil
}

// volumePanel draws the volume of each candle in the candle's color.
func (c *canvas) volumePanel(view []Bar, x func(int) float64, w float64) {
	most := 0.0
	for _, b := range view {
		if !(b.Volume >= 0) || math.IsInf(b.Volume, 0) {
			return
		}
		most = math.Max(most, b.Volume)
	}
	if most == 0 {
		return
	}
	for i, b := range view {
		col := chartUp
		if b.Close < b.Open {
			col = chartDown
		}
		c.rect(x(i)-w*0.34, volumeBottom-(volumeBottom-volumeTop)*b.Volume/most, x(i)+w*0.34, volumeBottom, col, 0.7)
	}
	c.text(plotRight+10, (volumeTop+volumeBottom-chartTextSize)/2, "VOL", chartTextSize, chartMuted)
}

// rsiPanel draws RSI14 with its 30 and 70 lines, and the latest divergences as
// a line between their two turning points on the price and on RSI.
func (c *canvas) rsiPanel(bars []Bar, first int, x func(int) float64, y func(float64) float64) {
	at := func(v float64) float64 { return rsiBottom - (rsiBottom-rsiTop)*v/100 }
	c.line(plotLeft, rsiTop, plotRight, rsiTop, 1, chartGrid)
	c.line(plotLeft, rsiBottom, plotRight, rsiBottom, 1, chartGrid)
	for _, v := range []float64{30, 70} {
		c.line(plotLeft, at(v), plotRight, at(v), 1, chartMuted)
		c.text(plotRight+10, at(v)-6, fmt.Sprintf("%.0f", v), 12, chartMuted)
	}
	last := len(bars) - 1
	for i := max(first, rsiWindow) + 1; i <= last; i++ {
		c.line(x(i-1-first), at(rsiAt(bars, i-1)), x(i-first), at(rsiAt(bars, i)), 2, chartBase)
	}
	if last >= rsiWindow {
		s := fmt.Sprintf("RSI %.0f", rsiAt(bars, last))
		c.text(chartW-10-textWidth(s, chartTextSize), (rsiTop+rsiBottom-chartTextSize)/2, s, chartTextSize, chartBase)
	}
	drawn := 0
	for j := last; j > first && drawn < 2; j-- {
		for _, sign := range []float64{1, -1} {
			q, ok := rsiDivergence(bars, j, sign)
			if !ok || q < first {
				continue
			}
			col := chartProfit
			if sign < 0 {
				col = chartLoss
			}
			c.line(x(q-first), y(sign*signedLow(bars[q], sign)), x(j-first), y(sign*signedLow(bars[j], sign)), 3, col)
			c.line(x(q-first), at(rsiAt(bars, q)), x(j-first), at(rsiAt(bars, j)), 3, col)
			drawn++
		}
	}
}

func chartPrice(v float64) string {
	if v < 10 {
		return fmt.Sprintf("%.4f", v)
	}
	return fmt.Sprintf("%.2f", v)
}

// canvas is a small anti-aliased painter over the standard image package.
type canvas struct{ img *image.RGBA }

func (c *canvas) blend(px, py int, col color.RGBA, a float64) {
	if a <= 0 || !(image.Point{X: px, Y: py}).In(c.img.Rect) {
		return
	}
	a = math.Min(a, 1)
	i := c.img.PixOffset(px, py)
	for k, v := range [3]uint8{col.R, col.G, col.B} {
		c.img.Pix[i+k] = uint8(math.Round(float64(c.img.Pix[i+k])*(1-a) + float64(v)*a))
	}
	c.img.Pix[i+3] = 0xff
}

// rect fills whole pixels, so candle edges stay sharp.
func (c *canvas) rect(x0, y0, x1, y1 float64, col color.RGBA, a float64) {
	for py := int(math.Round(y0)); py < int(math.Round(y1)); py++ {
		for px := int(math.Round(x0)); px < int(math.Round(x1)); px++ {
			c.blend(px, py, col, a)
		}
	}
}

// line strokes a segment with round ends.
func (c *canvas) line(x0, y0, x1, y1, width float64, col color.RGBA) {
	r := width / 2
	dx, dy := x1-x0, y1-y0
	n := dx*dx + dy*dy
	for py := int(math.Min(y0, y1) - r - 1); py <= int(math.Max(y0, y1)+r+1); py++ {
		for px := int(math.Min(x0, x1) - r - 1); px <= int(math.Max(x0, x1)+r+1); px++ {
			fx, fy := float64(px)+0.5, float64(py)+0.5
			u := 0.0
			if n > 0 {
				u = math.Max(0, math.Min(1, ((fx-x0)*dx+(fy-y0)*dy)/n))
			}
			c.blend(px, py, col, r+0.5-math.Hypot(fx-x0-u*dx, fy-y0-u*dy))
		}
	}
}

func (c *canvas) dashed(x0, x1, y float64, col color.RGBA) {
	for x := x0; x < x1; x += 20 {
		c.line(x, y, math.Min(x+11, x1), y, 2, col)
	}
}

func (c *canvas) dot(x, y float64, col color.RGBA) {
	c.line(x, y, x, y, 18, chartBack)
	c.line(x, y, x, y, 12, col)
}

type chartLine struct {
	name string
	n    int
	col  color.RGBA
}

// chartLines lists the averages from the slowest to the fastest.
func chartLines(ema bool) []chartLine {
	if ema {
		return []chartLine{{"EMA200", emaBase, chartBase}, {"EMA100", emaSlow, chartSlow}, {"EMA20", emaFast, chartFast}}
	}
	return []chartLine{{"SMA21", smaSlowWindow, chartSlow}, {"SMA9", smaFastWindow, chartFast}}
}

// average draws one line; the parts outside the plot are left out.
func (c *canvas) average(values []float64, first int, col color.RGBA, x func(int) float64, y func(float64) float64) {
	have, px, py := false, 0.0, 0.0
	for j := first; j < len(values); j++ {
		nx, ny := x(j-first), y(values[j])
		if values[j] <= 0 || ny < plotTop || ny > plotBottom {
			have = false
			continue
		}
		if have {
			c.line(px, py, nx, ny, 2.5, col)
		}
		have, px, py = true, nx, ny
	}
}

// glyphs is a stroke font on a grid 4 wide and 6 high: strokes are separated by
// spaces, and each is a chain of points written as two digits. The standard
// library has no font, and one would be a new dependency for a few labels.
var glyphs = map[rune]string{
	'0': "103041453616050110", '1': "112026 1636", '2': "01103041420646", '3': "0110304142334445361605 1333",
	'4': "36300444", '5': "400002324345361605", '6': "413010010516364544331304", '7': "004016",
	'8': "103041423313020110 133344453616050413", '9': "423313020110304145361605",
	'.': "2626", ':': "2222 2525", '-': "1333", '+': "0343 2125",
	'A': "062046 1434", 'B': "0006364544330300 0030414233", 'C': "4130100105163645", 'D': "00063645413000",
	'E': "40000646 0333", 'F': "400006 0333", 'G': "41301001051636454323", 'H': "0006 4046 0343",
	'I': "1030 2026 1636", 'J': "4045361605", 'K': "0006 400346", 'L': "000646", 'M': "0600234046", 'N': "06004640",
	'O': "103041453616050110", 'P': "06003041423303", 'Q': "103041453616050110 2446", 'R': "06003041423303 2346",
	'S': "413010010213334445361605", 'T': "0040 2026", 'U': "000516364540", 'V': "002640", 'W': "0016233640",
	'X': "0046 4006", 'Y': "002340 2326", 'Z': "00400646",
	'm': "0206 03122326 23324346", 'h': "0006 0312324346", 'd': "4046 4332120305163645",
}

func textWidth(s string, size float64) float64 {
	u, w := size/6, 0.0
	for _, r := range s {
		w += glyphAdvance(r) * u
	}
	return math.Max(0, w-2*u)
}

func glyphAdvance(r rune) float64 {
	switch r {
	case '.', ':':
		return 3.2
	case ' ':
		return 3
	}
	return 6
}

// text draws s with its top left corner at x, y. An unknown character is blank.
func (c *canvas) text(x, y float64, s string, size float64, col color.RGBA) {
	u := size / 6
	for _, r := range s {
		off := 0.0
		if r == '.' || r == ':' {
			off = -1.4 * u
		}
		for _, stroke := range strings.Fields(glyphs[r]) {
			var px, py float64
			for i := 0; i+1 < len(stroke); i += 2 {
				nx, ny := x+off+float64(stroke[i]-'0')*u, y+float64(stroke[i+1]-'0')*u
				if i > 0 {
					c.line(px, py, nx, ny, math.Max(1.6, size/9), col)
				}
				px, py = nx, ny
			}
		}
		x += glyphAdvance(r) * u
	}
}
