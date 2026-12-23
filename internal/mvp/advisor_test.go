package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"qtrs/internal/market"
)

// advisorRig is an advisor over a fake model. No test starts Claude Code or
// reaches the network, except the opt-in TestAdvisorRealClaude.
type advisorRig struct {
	t      *testing.T
	a      *Advisor
	users  []string // questions asked
	schema string
	answer string
	reply  claudeAnswer // everything but the text
	err    error
	cards  []Card
	logs   []string
	now    time.Time
}

var advisorT0 = time.Date(2026, 12, 23, 3, 0, 0, 0, time.UTC)

func advisorConfig(t *testing.T) *Config {
	t.Helper()
	c, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules.yaml")
	if err != nil {
		t.Fatal(err)
	}
	on := true
	// The tests ask on every candle; TestAdvisorAsksOnTheInterval does not.
	c.Advisor.Enabled, c.Advisor.Interval = &on, 15*time.Minute
	return c
}

func newAdvisorRig(t *testing.T) *advisorRig {
	t.Helper()
	r := &advisorRig{t: t, now: advisorT0.Add(20 * time.Second)}
	r.open(advisorConfig(t), filepath.Join(t.TempDir(), "ai.jsonl"))
	return r
}

func (r *advisorRig) open(c *Config, path string) {
	r.t.Helper()
	a, err := newAdvisor(c, path, func(f string, v ...any) { r.logs = append(r.logs, fmt.Sprintf(f, v...)) },
		func(c Card) { r.cards = append(r.cards, c) }, func() time.Time { return r.now })
	if err != nil {
		r.t.Fatal(err)
	}
	a.ask = func(_ context.Context, _, user, schema string) (claudeAnswer, error) {
		r.users, r.schema = append(r.users, user), schema
		out := r.reply
		out.Text = r.answer
		return out, r.err
	}
	a.long = func(context.Context) ([]Bar, error) { return longBars(), nil }
	r.a = a
}

// longBars are 31 days of 4h candles, the last day incomplete.
func longBars() []Bar {
	var out []Bar
	for o := advisorT0.Truncate(24*time.Hour).AddDate(0, 0, -30); o.Before(advisorT0.Add(-3 * time.Hour).Add(time.Second)); o = o.Add(4 * time.Hour) {
		out = append(out, Bar{OpenTimeUTC: o, Open: 3600, High: 3610, Low: 3590, Close: 3600, Volume: 5})
	}
	return out
}

// restart replays the journal in a new advisor.
func (r *advisorRig) restart() { r.open(r.a.cfg, r.a.path) }

// flatBars are quiet 15m candles at 3600, the last one closing at end.
func flatBars(end time.Time, n int) []Bar {
	out := make([]Bar, n)
	for i := range out {
		o := end.Add(time.Duration(i-n) * 15 * time.Minute)
		out[i] = Bar{Symbol: "XAUUSDT", OpenTimeUTC: o, CloseTimeExclusive: o.Add(15 * time.Minute),
			Open: 3600, High: 3601, Low: 3599, Close: 3600, Volume: 10}
	}
	return out
}

// candle runs the advisor on the candle that closed k candles after T0.
func (r *advisorRig) candle(k int, exp Exposure, edit func([]Bar)) {
	end := advisorT0.Add(time.Duration(k) * 15 * time.Minute)
	r.now = end.Add(20 * time.Second)
	bars := flatBars(end, 48)
	if edit != nil {
		edit(bars)
	}
	r.a.handle(context.Background(), advisorInput{at: r.now, bars: bars, exp: exp, candle: end, ask: true,
		snap: Snapshot{LastClose: 3600, SMAFast: 3601, SMASlow: 3598, ATR: 5, RSI: 55, LastClosedCloseUTC: end}})
}

const (
	sayLong  = `{"trend":"UP","reasons":["ราคาอยู่เหนือเส้นเฉลี่ย","RSI 55"],"action":"LONG","confidence":72,"take_profit":3654,"stop_loss":3582}`
	sayShort = `{"trend":"DOWN","reasons":["แรงขายเพิ่ม"],"action":"SHORT","confidence":60,"take_profit":3560,"stop_loss":3620}`
	sayWait  = `{"trend":"SIDEWAYS","reasons":["ยังไม่ชัด"],"action":"WAIT","confidence":50,"take_profit":0,"stop_loss":0}`
	sayClose = `{"trend":"DOWN","reasons":["เทรนด์อ่อน"],"action":"CLOSE","confidence":65,"take_profit":0,"stop_loss":0}`
	sayHold  = `{"trend":"UP","reasons":["ยังไปต่อ"],"action":"HOLD","confidence":65,"take_profit":0,"stop_loss":0}`
)

var heldLong = Exposure{Side: SideLong, FilledBaseQty: 0.015, EntryPrice: 3590, PositionID: "p1", ClientID: "qtrs-long-1",
	PlannedStopPrice: 3554, PlannedTakeProfit: 3643, OpenedUTC: advisorT0.Add(-time.Hour)}

func TestAdvisorShowsAnEntryOnceAndScoresIt(t *testing.T) {
	r := newAdvisorRig(t)
	r.answer = sayLong
	r.candle(0, Exposure{}, nil)
	if len(r.cards) != 1 || !strings.Contains(r.cards[0].Title, "AI เสนอ LONG") || len(r.cards[0].Buttons) != 2 ||
		!strings.Contains(r.cards[0].Text, "ราคาอยู่เหนือเส้นเฉลี่ย") || !strings.Contains(r.cards[0].Text, "ของบอท") {
		t.Fatalf("%+v", r.cards)
	}
	r.candle(0, Exposure{}, nil) // the same candle is never paid for twice
	r.candle(1, Exposure{}, nil) // the same idea is neither shown nor scored again
	if len(r.users) != 2 || len(r.cards) != 1 {
		t.Fatalf("calls=%d cards=%d", len(r.users), len(r.cards))
	}
	r.restart()
	r.answer = sayWait
	r.candle(2, Exposure{}, func(b []Bar) { b[47].High = 3655 })
	if len(r.cards) != 2 || !strings.Contains(r.cards[1].Title, "✅ ถูก") || r.a.entry.total != 1 ||
		math.Abs(r.a.entry.netBps-140) > 1e-6 { // 54/3600 is 150 bps, less 10
		t.Fatalf("%+v %+v", r.cards, r.a.entry)
	}
	r.restart()
	if r.a.entry.total != 1 || len(r.a.open) != 0 {
		t.Fatalf("the score was not restored: %+v", r.a.entry)
	}
}

func TestAdvisorQuestionShape(t *testing.T) {
	r := newAdvisorRig(t)
	r.answer = sayWait
	r.candle(0, Exposure{}, nil)
	var brief map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.users[0]), &brief); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]int{"candles_15m": 48, "candles_1h": 12, "candles_4h": 42, "candles_1d": 30} {
		var rows [][]any
		if err := json.Unmarshal(brief[k], &rows); err != nil || len(rows) != want {
			t.Errorf("%s has %d rows, want %d (%v)", k, len(rows), want, err)
		}
	}
	if !strings.Contains(r.schema, `"LONG","SHORT","WAIT"`) || strings.Contains(r.schema, "CLOSE") {
		t.Error(r.schema)
	}
	if len(r.cards) != 0 {
		t.Fatal("WAIT must stay silent")
	}
	r.a.long = func(context.Context) ([]Bar, error) { return nil, errors.New("down") }
	r.candle(1, Exposure{}, nil)
	if len(r.users) != 2 || strings.Contains(r.users[1], "candles_4h") {
		t.Fatal("a missing long view must not stop the question")
	}
}

func TestAdvisorAsksOnTheInterval(t *testing.T) {
	r := newAdvisorRig(t)
	r.a.pol.Interval, r.answer = time.Hour, sayWait
	for k := range 9 {
		r.candle(k, Exposure{}, nil)
	}
	if len(r.users) != 3 { // 03:00, 04:00 and 05:00
		t.Fatalf("asked %d times", len(r.users))
	}
}

func TestAdvisorSuggestsAnExitOncePerPosition(t *testing.T) {
	r := newAdvisorRig(t)
	r.answer = sayHold
	r.candle(0, heldLong, nil)
	r.answer = sayClose
	r.candle(1, heldLong, nil)
	r.candle(2, heldLong, nil)
	if len(r.cards) != 1 || !strings.Contains(r.cards[0].Title, "เสนอปิด LONG") || len(r.cards[0].Buttons) != 1 {
		t.Fatalf("%+v", r.cards)
	}
	if !strings.Contains(r.users[1], `"position"`) || strings.Contains(r.users[1], `"p1"`) {
		t.Fatal(r.users[1])
	}
	r.answer = sayWait
	r.candle(5, Exposure{}, func(b []Bar) { b[47].Close = 3582 }) // one hour later, 50 bps lower
	if r.a.exit.right != 1 || math.Abs(r.a.exit.netBps-50) > 1e-6 || !strings.Contains(r.cards[1].Title, "✅") {
		t.Fatalf("%+v %+v", r.a.exit, r.cards)
	}
}

func TestAdvisorScoresLikeTheBacktest(t *testing.T) {
	long := advisorRecord{Action: "LONG", Candle: advisorT0, TakeProfit: 3654, StopLoss: 3582}
	short := advisorRecord{Action: "SHORT", Candle: advisorT0, TakeProfit: 3546, StopLoss: 3618}
	cut := long
	cut.cut = advisorT0.Add(30 * time.Minute)
	for _, c := range []struct {
		name string
		o    advisorRecord
		n    int // candles after the proposal
		edit func([]Bar)
		want string
		net  float64
	}{
		{"both exits touched is a stop", long, 1, func(b []Bar) { b[0].High, b[0].Low = 3660, 3570 }, "stop", -60},
		{"short target", short, 2, func(b []Bar) { b[1].Low = 3540 }, "take_profit", 140},
		{"gap through the stop fills at the open", long, 2, func(b []Bar) { b[1].Open = 3564 }, "stop", -110},
		{"still running", long, 5, nil, "", 0},
		{"time", long, 16, nil, "max_hold", -10},
		{"reversed", cut, 3, nil, "reversed", -10},
		{"gap in the data", long, 3, func(b []Bar) { b[1].OpenTimeUTC = b[2].OpenTimeUTC }, "unknown", 0},
	} {
		bars := flatBars(advisorT0.Add(time.Duration(c.n)*15*time.Minute), c.n)
		if c.edit != nil {
			c.edit(bars)
		}
		got, net, _ := scoreEntry(c.o, bars, 15*time.Minute, 225*time.Minute, 10)
		if got != c.want || math.Abs(net-c.net) > 1e-6 {
			t.Errorf("%s: %q %.2f, want %q %.2f", c.name, got, net, c.want, c.net)
		}
	}
	// A window that no longer reaches back to the proposal cannot be scored.
	if got, _, _ := scoreEntry(long, flatBars(advisorT0.Add(24*time.Hour), 48), 15*time.Minute, 225*time.Minute, 10); got != "unknown" {
		t.Error(got)
	}
}

func TestAdvisorRefusesUnusableAnswers(t *testing.T) {
	for name, set := range map[string]func(*advisorRig){
		"stop on the wrong side": func(r *advisorRig) { r.answer = strings.Replace(sayLong, "3582", "3610", 1) },
		"exit while flat":        func(r *advisorRig) { r.answer = sayClose },
		"prose":                  func(r *advisorRig) { r.answer = "LONG now" },
		"confidence":             func(r *advisorRig) { r.answer = strings.Replace(sayLong, "72", "172", 1) },
		"failure":                func(r *advisorRig) { r.err = errAdvisor },
	} {
		t.Run(name, func(t *testing.T) {
			r := newAdvisorRig(t)
			set(r)
			r.candle(0, Exposure{}, nil)
			r.candle(1, Exposure{}, nil)
			if len(r.a.open) != 0 || len(r.cards) != 1 || !strings.Contains(r.cards[0].Title, "วิเคราะห์ไม่ได้") {
				t.Fatalf("want one notice and no proposal: %+v", r.cards)
			}
		})
	}
}

func TestAdvisorCapsSurviveARestart(t *testing.T) {
	r := newAdvisorRig(t)
	r.answer = sayWait
	r.candle(0, Exposure{}, nil)
	r.a.pol.MaxCallsPerDay = 1
	r.restart()
	r.candle(1, Exposure{}, nil)
	r.candle(2, Exposure{}, nil)
	if len(r.users) != 1 || len(r.cards) != 1 || !strings.Contains(r.cards[0].Title, "พักก่อน") {
		t.Fatalf("calls=%d %+v", len(r.users), r.cards)
	}
	r.candle(96, Exposure{}, nil) // the next UTC day
	if len(r.users) != 2 {
		t.Fatal("the cap did not reset")
	}
}

// A question the plan did not cover stops the advisor for the day, so it can
// never keep spending money.
func TestAdvisorStopsWhenThePlanDoesNotPay(t *testing.T) {
	r := newAdvisorRig(t)
	r.answer, r.reply = sayWait, claudeAnswer{Billed: true}
	r.candle(0, Exposure{}, nil)
	r.restart()
	r.candle(1, Exposure{}, nil)
	if len(r.users) != 1 || len(r.cards) != 1 || !strings.Contains(r.cards[0].Text, "คิดเงิน") {
		t.Fatalf("calls=%d %+v", len(r.users), r.cards)
	}
}

func TestAdvisorReportsAUsedUpPlan(t *testing.T) {
	r := newAdvisorRig(t)
	r.err = errClaudeQuota
	r.candle(0, Exposure{}, nil)
	r.candle(1, Exposure{}, nil)
	if len(r.users) != 2 || len(r.cards) != 1 || !strings.Contains(r.cards[0].Text, "โควตา") {
		t.Fatalf("calls=%d %+v", len(r.users), r.cards)
	}
}

func TestAdvisorMakesNoCallWithoutAJournal(t *testing.T) {
	r := newAdvisorRig(t)
	r.a.path = t.TempDir() // a directory cannot be appended to
	r.candle(0, Exposure{}, nil)
	if len(r.users) != 0 {
		t.Fatal("a call was made")
	}
}

func TestAdvisorJournalSurvivesAPartialLine(t *testing.T) {
	r := newAdvisorRig(t)
	r.answer = sayLong
	r.candle(0, Exposure{}, nil)
	f, _ := os.OpenFile(r.a.path, os.O_APPEND|os.O_WRONLY, 0)
	_, _ = f.WriteString(`{"kind":"ans`)
	_ = f.Close()
	r.restart()
	r.answer = sayShort
	r.candle(1, Exposure{}, nil)
	r.restart()
	if len(r.a.open) != 2 || r.a.open[0].cut.IsZero() || r.a.calls != 2 {
		t.Fatalf("%+v calls=%d", r.a.open, r.a.calls)
	}
}

// A model that never answers must not slow the trading loop, and a stopped bot
// must not spend money on it.
func TestAdvisorNeverBlocksTheLoop(t *testing.T) {
	h := newSynthHarness(t, LoopbackScenarios()[0], nil)
	called := make(chan struct{}, 10)
	h.rt.cfg.Advisor = advisorConfig(t).Advisor
	a, err := newAdvisor(h.rt.cfg, filepath.Join(t.TempDir(), "ai.jsonl"), t.Logf, func(Card) {}, h.rt.now)
	if err != nil {
		t.Fatal(err)
	}
	a.long = func(context.Context) ([]Bar, error) { return nil, nil }
	a.ask = func(ctx context.Context, _, _, _ string) (claudeAnswer, error) {
		called <- struct{}{}
		<-ctx.Done()
		return claudeAnswer{}, ctx.Err()
	}
	h.rt.advisor = a
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	defer func() { cancel(); <-done }() // the journal is written before its folder goes
	go func() { defer close(done); a.run(ctx) }()
	h.step() // stopped: no call
	select {
	case <-called:
		t.Fatal("a call was made while the bot is stopped")
	case <-time.After(50 * time.Millisecond):
	}
	h.command("/start")
	began := time.Now()
	for range 5 {
		h.step()
	}
	if d := time.Since(began); d > 4*time.Second {
		t.Fatalf("the loop waited %s for the model", d)
	}
	select {
	case <-called:
	case <-time.After(2 * time.Second):
		t.Fatal("the advisor was never asked")
	}
}

func TestAdvisorIsOffByDefaultAndValidated(t *testing.T) {
	c, err := LoadConfig("../../configs/demo_mvp.session_xauusdt_rules.yaml")
	if err != nil || AdvisorEnabled(c) {
		t.Fatalf("shipped configuration: %v enabled=%v", err, AdvisorEnabled(c))
	}
	for name, edit := range map[string]func(*AdvisorPolicy){
		"no switch": func(a *AdvisorPolicy) { a.Enabled = nil },
		"no cap":    func(a *AdvisorPolicy) { a.MaxCallsPerDay = 0 },
		"NaN cost":  func(a *AdvisorPolicy) { a.RoundTripCostBps = math.NaN() },
		"interval":  func(a *AdvisorPolicy) { a.Interval = 7 * time.Hour },
		"model":     func(a *AdvisorPolicy) { a.Model = "gpt" },
		"calls":     func(a *AdvisorPolicy) { a.MaxCallsPerDay = 1000 },
	} {
		c := advisorConfig(t)
		edit(c.Advisor)
		if c.Validate() == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func TestClaudeInheritsNoSecret(t *testing.T) {
	got := filteredClaudeEnv([]string{"Path=x", "USERPROFILE=y", "BINANCE_DEMO_API_KEY=s", "NEON_DATABASE_URL=s",
		"DISCORD_BOT_TOKEN=s", "ANTHROPIC_API_KEY=s", "ANTHROPIC_AUTH_TOKEN=s", "QTRS_DEMO_EXECUTION_ENABLED=s"})
	if !slices.Equal(got, []string{"DISABLE_AUTOUPDATER=1", "Path=x", "USERPROFILE=y"}) {
		t.Fatal(got)
	}
	args := claudeArgs("m", "s", "{}")
	i := slices.Index(args, "--tools")
	if i < 0 || args[i+1] != "" || !slices.Contains(args, "--strict-mcp-config") || !slices.Contains(args, "--safe-mode") {
		t.Fatal(args)
	}
}

func TestParseClaude(t *testing.T) {
	const (
		plan  = `{"type":"system","subtype":"init","apiKeySource":"none"}` + "\n"
		good  = `{"type":"result","subtype":"success","is_error":false,"structured_output":{"action":"WAIT"},"total_cost_usd":0.01}`
		fail  = `{"type":"result","subtype":"success","is_error":true,"result":"limit"}`
		limit = `{"type":"rate_limit_event","rate_limit_info":{"status":"%s","rateLimitType":"five_hour","isUsingOverage":%v}}` + "\n"
	)
	for name, c := range map[string]struct {
		raw    string
		err    error
		billed bool
	}{
		"plan":      {plan + fmt.Sprintf(limit, "allowed", false) + good, nil, false},
		"api key":   {strings.Replace(plan, "none", "ANTHROPIC_API_KEY", 1) + good, nil, true},
		"overage":   {plan + fmt.Sprintf(limit, "rejected", true) + good, nil, true},
		"used up":   {plan + fmt.Sprintf(limit, "rejected", false) + fail, errClaudeQuota, false},
		"failure":   {plan + fail, errAdvisor, false},
		"no result": {plan + "not json", errAdvisor, false},
		"no answer": {plan + strings.Replace(good, `{"action":"WAIT"}`, "null", 1), errAdvisor, false},
	} {
		got, err := parseClaude([]byte(c.raw))
		if !errors.Is(err, c.err) || got.Billed != c.billed {
			t.Errorf("%s: %+v %v", name, got, err)
		}
	}
}

// TestAdvisorRealClaude asks the signed-in Claude Code once about live public
// candles. It uses the plan's allowance, so it runs only when asked for. It has
// no account, no order and no Discord.
func TestAdvisorRealClaude(t *testing.T) {
	if os.Getenv("QTRS_TEST_REAL_CLAUDE") != "1" {
		t.Skip("set QTRS_TEST_REAL_CLAUDE=1 to use the Claude plan once")
	}
	cfg := advisorConfig(t)
	now := func() time.Time { return time.Now().UTC() }
	var cards []Card
	a, err := newAdvisor(cfg, filepath.Join(t.TempDir(), "ai.jsonl"), t.Logf, func(c Card) { cards = append(cards, c) }, now)
	if err != nil {
		t.Fatal(err)
	}
	src, err := NewPublicBars(market.NewPublicClient(), cfg.Account.Symbol, "15m", now)
	if err != nil {
		t.Fatal(err)
	}
	bars, err := src.ClosedBars(context.Background(), now().Add(-12*time.Hour), now())
	if err != nil || len(bars) < 40 {
		t.Fatal(len(bars), err)
	}
	snap, err := BuildSnapshot(cfg, cfg.Account.Symbol, 15*time.Minute, bars, now(), false, false)
	if err != nil {
		t.Fatal(err)
	}
	began := time.Now()
	rec, err := a.consult(context.Background(), advisorInput{at: now(), snap: snap, bars: bars, candle: snap.LastClosedCloseUTC})
	b, _ := json.MarshalIndent(rec, "", " ")
	t.Logf("%v in %s\n%s", err, time.Since(began).Round(time.Second), b)
	if err != nil || rec.Billed {
		t.Fatal(err, rec.Billed)
	}
}
