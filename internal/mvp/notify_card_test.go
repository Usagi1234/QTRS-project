package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// cardRecorder observes the cards the runtime decided to send.
type cardRecorder struct {
	recordingNotifier
	cards []Card
}

func (n *cardRecorder) NotifyCard(kind string, c Card) {
	n.Notify(kind, "")
	n.cards = append(n.cards, c)
}

func cardText(c Card) string {
	b, _ := json.Marshal(c.message(time.Time{}, true))
	return string(b)
}

func TestATradeIsShownAsShortCardsWithDisabledButtons(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	ruleConfig(t, h.rt.cfg)
	a := &signalAdapter{in: Brief{LastClose: 3620, SMAFast: 3615, SMASlow: 3605, ATR: 10, RSI: 60}}
	h.rt.run.proposer = a
	rn := &cardRecorder{}
	h.rt.notify = rn
	h.command("/start")
	h.stepUntil(5, "rule entry", filledAndProtected)
	open := rn.cards[len(rn.cards)-1]
	for _, want := range []string{"เปิด LONG", "TP", "SL", "RSI", `"disabled":true`, "ซื้อ", "ขาย"} {
		if !strings.Contains(cardText(open), want) {
			t.Errorf("the opening card lacks %q: %s", want, cardText(open))
		}
	}
	a.in = Brief{LastClose: 3580, SMAFast: 3585, SMASlow: 3595, ATR: 10, RSI: 25}
	h.step()
	h.step()
	var closed *Card
	for i := range rn.cards {
		if strings.Contains(rn.cards[i].Title, "ปิด LONG") {
			closed = &rn.cards[i]
		}
	}
	if h.svc.Venue.Position() != 0 || closed == nil || closed.Text != "เทรนด์กลับทิศ" || !closed.TradeButtons {
		t.Fatalf("the close was not reported: %+v", rn.cards)
	}
	if dir := os.Getenv("QTRS_CARD_DUMP"); dir != "" {
		b, _ := json.Marshal([]any{open.message(h.now(), true), closed.message(h.now(), true)})
		_ = os.WriteFile(dir, b, 0o600)
	}
}

// A close that did not happen must never look like one that did.
func TestAFailedCloseIsNotShownAsClosed(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	h.rt.trade = tradeMark{side: SideShort, entry: 3600}
	h.rt.eng.exposure.FilledBaseQty = 0.014
	c := h.rt.closedCard("เทรนด์กลับทิศ", errors.New("mvp: the venue definitively refused the exit"))
	if !strings.Contains(c.Title, "ปิดไม่สำเร็จ") || !strings.Contains(c.Text, "ยังมีโพซิชันเปิดอยู่") || c.TradeButtons {
		t.Fatalf("%+v", c)
	}
}

func TestAClosedCardShowsOnlyAPublishedResult(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	e := h.rt.eng
	e.incomeUnknown = false
	e.accounting.RealizedQuote, e.accounting.FeesQuote = 1, 0.10
	h.rt.markOpening()
	h.rt.trade.side, h.rt.trade.entry = SideLong, 3600
	if c := cardText(h.rt.closedCard("x", nil)); !strings.Contains(c, "รอยอดจาก Binance") {
		t.Fatalf("an unpublished result was shown: %s", c)
	}
	e.exitRealized = 0.5
	if c := cardText(h.rt.closedCard("x", nil)); !strings.Contains(c, "ก่อนค่าธรรมเนียม") || !strings.Contains(c, "+0.50") {
		t.Fatalf("%s", c)
	}
	e.accounting.RealizedQuote, e.accounting.FeesQuote = 1.5, 0.16
	if c := h.rt.closedCard("x", nil); !strings.Contains(cardText(c), "+0.44 USDT") || c.Color != cardGreen {
		t.Fatalf("this trade alone made 0.44: %s", cardText(c))
	}
	e.incomeUnknown = true
	if c := cardText(h.rt.closedCard("x", nil)); strings.Contains(c, "+0.44") {
		t.Fatalf("a failed income read was shown as a result: %s", c)
	}
}

func TestRefusedButtonsNeverLoseTheNotice(t *testing.T) {
	var mu sync.Mutex
	var got []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		mu.Lock()
		defer mu.Unlock()
		got = append(got, r.URL.RawQuery+"|"+string(b))
		if strings.Contains(string(b), "components") {
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()
	n := newWebhookNotifier(srv.URL + "/hook?thread_id=7")
	n.NotifyCard("a", Card{Title: "one", TradeButtons: true})
	n.NotifyCard("b", Card{Title: "two", TradeButtons: true})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := n.Close(ctx); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !strings.Contains(got[0], "with_components=true") || !strings.Contains(got[0], "thread_id=7") ||
		strings.Contains(got[1], "components") || !strings.Contains(got[1], "one") ||
		strings.Contains(got[2], "components") || !strings.Contains(got[2], "two") {
		t.Fatalf("%q", got)
	}
}

func TestAPressedPlaceholderButtonDoesNothing(t *testing.T) {
	h := newDiscordHarness(t)
	d := h.cfg.Discord
	body := strings.Replace(interactionBody("btn", "start", d.OwnerUserID, d.ChannelID, d.GuildID, d.ApplicationID),
		`"type":2`, `"type":3`, 1)
	body = strings.Replace(body, `"data":{`, `"data":{"custom_id":"qtrs-buy-placeholder",`, 1)
	if w := h.post(body, nil); w.Code != http.StatusBadRequest || h.recv.Accepted != 0 {
		t.Fatalf("code=%d accepted=%d", w.Code, h.recv.Accepted)
	}
}

func TestCommandCardsAreShortAndKeepWarnings(t *testing.T) {
	cfg := newDiscordHarness(t).cfg
	st := &StatusReport{ControlState: ControlStarted, SlotState: string(SlotFree), NewEntryAllowed: false,
		EntryBlockers:         []string{"the market-data feed is not usable for decisions", "something entirely new"},
		EmergencyExitRequired: true, EmergencyReason: "the venue definitively refused to close 1", AuditIncomplete: []string{"x"}}
	got := cardText(replyCard(cfg, CommandResult{Command: "/status", Accepted: true, Status: st}))
	for _, want := range []string{"ฉุกเฉิน", "ข้อมูลราคาไม่พร้อม", "something entirely new", "บันทึกไม่ครบ 1"} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q: %s", want, got)
		}
	}
	// A stopped session that would still admit an entry is not shown as stopped.
	bad := replyCard(cfg, CommandResult{Command: "/status", Accepted: true,
		Status: &StatusReport{ControlState: ControlStopped, SlotState: string(SlotFree), NewEntryAllowed: true}})
	if !strings.Contains(bad.Title, "ไม่ชัดเจน") {
		t.Errorf("%+v", bad)
	}
	no := replyCard(cfg, CommandResult{Command: "/start", Refusal: "the total loss 10.01 USDT since x reached the limit 10.00"})
	if !strings.Contains(no.Title, "ไม่สำเร็จ") || no.Text != "ขาดทุนสะสมถึงเพดาน" {
		t.Errorf("%+v", no)
	}
	// An unprotected position is never described as protected.
	un := cardText(replyCard(cfg, CommandResult{Command: "/status", Accepted: true,
		Status: &StatusReport{ControlState: ControlStarted, Side: "LONG", FilledBaseQty: 0.014}}))
	if !strings.Contains(un, "ไม่มี SL") {
		t.Error(un)
	}
}
