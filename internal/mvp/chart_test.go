package mvp

import (
	"bytes"
	"image/png"
	"math"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// waveBars are n 15m candles around 3600 that end at end.
func waveBars(end time.Time, n int) []Bar {
	out := flatBars(end, n)
	prev := 3592.0
	for i := range out {
		c := 3602 + 12*math.Sin(float64(i)/7) + 4*math.Sin(float64(i)*1.7)
		out[i].Open, out[i].Close = prev, c
		out[i].High, out[i].Low = math.Max(prev, c)+2, math.Min(prev, c)-2
		prev = c
	}
	return out
}

func sampleChart() *tradeChart {
	return &tradeChart{symbol: "XAUUSDT", timeframe: "15m", bars: waveBars(advisorT0, 56), side: SideLong,
		entry: 3606, tp: 3660.09, sl: 3569.94, openedUTC: advisorT0.Add(-2 * time.Hour)}
}

func TestAChartIsDrawnForEveryKindOfCard(t *testing.T) {
	closed := sampleChart()
	closed.exit, closed.exitUTC = 3609.5, advisorT0.Add(time.Minute)
	advice := sampleChart()
	advice.entry, advice.openedUTC, advice.now = 0, time.Time{}, 3604
	bare := &tradeChart{symbol: "?", bars: waveBars(advisorT0, chartMinBars)}
	seen := map[string]bool{}
	for name, c := range map[string]*tradeChart{"opened": sampleChart(), "closed": closed, "advice": advice, "bare": bare} {
		b, err := c.PNG()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil || img.Bounds().Dx() != chartW || img.Bounds().Dy() != chartH || len(b) > 200<<10 || seen[string(b)] {
			t.Fatalf("%s: %v %d bytes", name, err, len(b))
		}
		seen[string(b)] = true
		if dir := os.Getenv("QTRS_CHART_DUMP"); dir != "" {
			_ = os.WriteFile(filepath.Join(dir, name+".png"), b, 0o600)
		}
	}
}

func TestAnUnusableChartIsRefusedNotDrawnWrong(t *testing.T) {
	short, nan, zero := sampleChart(), sampleChart(), sampleChart()
	short.bars = short.bars[:chartMinBars-1]
	nan.bars[40].High = math.NaN()
	zero.bars[40].Low = 0
	for name, c := range map[string]*tradeChart{"nil": nil, "short": short, "NaN": nan, "zero": zero} {
		if b, err := c.PNG(); err == nil || b != nil {
			t.Errorf("%s was drawn", name)
		}
	}
	odd := sampleChart()
	odd.tp, odd.sl, odd.exit = math.Inf(1), math.NaN(), -1
	if _, err := odd.PNG(); err != nil {
		t.Error("an absent level must only be left out")
	}
}

func TestEveryLabelCharacterHasAGlyph(t *testing.T) {
	for _, r := range "0123456789.:ABCDEFGHIJKLMNOPQRSTUVWXYZmhd" {
		if glyphs[r] == "" {
			t.Errorf("%q has no glyph", r)
		}
		for _, stroke := range strings.Fields(glyphs[r]) {
			if len(stroke)%2 != 0 || strings.Trim(stroke, "0123456") != "" {
				t.Errorf("%q has a malformed stroke %q", r, stroke)
			}
		}
	}
}

func TestTheBotUploadsTheChartInsideTheCard(t *testing.T) {
	n, done := botHarness(t, http.StatusOK)
	n.NotifyCard("a", Card{Title: "one", Chart: sampleChart(), Buttons: closeButton(SideLong, "x")})
	got := done()
	if len(got) != 1 {
		t.Fatalf("%d calls", len(got))
	}
	for _, want := range []string{`name="payload_json"`, `name="files[0]"; filename="chart.png"`, "attachment://chart.png",
		"\x89PNG", "qtrs-close:x", `"enforce_nonce":true`} {
		if !strings.Contains(got[0].body, want) {
			t.Errorf("the upload lacks %q", want)
		}
	}
}

// Losing the picture must never lose the notice.
func TestARefusedChartFallsBackToThePlainCard(t *testing.T) {
	for _, status := range []int{http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusBadGateway} {
		n, done := botHarness(t, status, http.StatusOK)
		n.NotifyCard("a", Card{Title: "one", Chart: sampleChart()})
		got := done()
		if len(got) != 2 || !strings.HasPrefix(got[1].path, "/channels/") || strings.Contains(got[1].body, "attachment://") ||
			strings.Contains(got[1].body, "PNG") || !strings.Contains(got[1].body, "one") {
			t.Fatalf("%d: %d calls", status, len(got))
		}
		if sent, failed, _ := n.Stats(); sent != 1 || failed != 0 {
			t.Fatalf("sent=%d failed=%d", sent, failed)
		}
	}
}

func TestAnUndrawableChartStillSendsTheCard(t *testing.T) {
	n, done := botHarness(t, http.StatusOK)
	n.NotifyCard("a", Card{Title: "one", Chart: &tradeChart{}})
	if got := done(); len(got) != 1 || strings.Contains(got[0].body, "attachment://") {
		t.Fatalf("%+v", got)
	}
}

func TestTheWebhookFallbackCarriesTheChart(t *testing.T) {
	n, done := botHarness(t, http.StatusForbidden)
	n.NotifyCard("a", Card{Title: "one", Chart: sampleChart()})
	got := done()
	if last := got[len(got)-1]; last.path != "/hook" || !strings.Contains(last.body, "\x89PNG") || last.auth != "" {
		t.Fatalf("%d calls, last %s", len(got), last.path)
	}
}

func TestTradeCardsCarryTheirOwnChart(t *testing.T) {
	h, a, rn := buttonRig(t, upBrief)
	h.stepUntil(5, "rule entry", filledAndProtected)
	open := rn.cards[len(rn.cards)-1].Chart
	exp := h.rt.eng.Exposure()
	if open == nil || open.entry != exp.EntryPrice || open.sl != exp.PlannedStopPrice || open.tp != exp.PlannedTakeProfit ||
		open.sl <= 0 || open.tp <= open.sl || len(open.bars) < chartMinBars || open.openedUTC.IsZero() {
		t.Fatalf("%+v", open)
	}
	a.in = downBrief
	h.step()
	h.step()
	var closed *tradeChart
	for _, c := range rn.cards {
		if strings.Contains(c.Title, "ปิด LONG") {
			closed = c.Chart
		}
	}
	if closed == nil || closed.entry != open.entry || closed.tp != open.tp || closed.sl != open.sl {
		t.Fatalf("%+v", closed)
	}
	if _, err := closed.PNG(); err != nil {
		t.Fatal(err)
	}
}

func TestTheExitPriceFollowsFromTheResult(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	for side, want := range map[Side]float64{SideLong: 3610, SideShort: 3590} {
		h.rt.trade = tradeMark{side: side, entry: 3600, qty: 0.015}
		if c := h.rt.closedChart(0.15); c == nil || math.Abs(c.exit-want) > 1e-6 {
			t.Errorf("%s: %+v", side, c)
		}
	}
	if c := h.rt.closedChart(0); c.exit != 0 || !c.exitUTC.IsZero() {
		t.Error("an unknown exit was drawn")
	}
}
