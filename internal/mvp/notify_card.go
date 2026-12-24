package mvp

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
)

// Discord cards. A card is the short, Thai view of an event for the Owner. The
// full technical text stays in Runtime.Actions and the audit records, so
// nothing here may be the only place a fact is kept.

// Card colours, as Discord expects them.
const (
	cardGreen  = 0x2ECC71
	cardRed    = 0xE74C3C
	cardYellow = 0xF1C40F
	cardGrey   = 0x95A5A6
)

const (
	cardDetailMax = 160
	cardTextMax   = 900
	// maxCardReasons is how many entry blockers a card lists by name.
	maxCardReasons = 3
)

type cardField struct{ Name, Value string }

// Card is one compact Discord embed.
type Card struct {
	Title  string
	Text   string
	Color  int
	Fields []cardField
	// Buttons are shown in one row under the card; see buttons.go.
	Buttons []cardButton
	// Chart, when set, is drawn and attached by the notifier's worker.
	Chart *tradeChart
}

func (c *Card) field(name, value string) {
	if value != "" {
		c.Fields = append(c.Fields, cardField{name, value})
	}
}

// clipRunes shortens text without splitting a Thai character's bytes.
func clipRunes(s string, max int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= max {
		return string(r)
	}
	return string(r[:max]) + "…"
}

// embed renders the card. Every string is redacted here, once, whatever built it.
func (c Card) embed(at time.Time) map[string]any {
	e := map[string]any{"title": clipRunes(redact(c.Title), 200), "color": c.Color,
		"footer": map[string]any{"text": "QTRS · Demo"}}
	if c.Text != "" {
		e["description"] = clipRunes(redact(c.Text), cardTextMax)
	}
	if !at.IsZero() {
		e["timestamp"] = at.UTC().Format(time.RFC3339)
	}
	if len(c.Fields) > 0 {
		fs := make([]map[string]any, 0, len(c.Fields))
		for _, f := range c.Fields {
			fs = append(fs, map[string]any{"name": f.Name, "value": clipRunes(redact(f.Value), 200), "inline": true})
		}
		e["fields"] = fs
	}
	return e
}

// buttonRow renders the buttons as Discord components.
func buttonRow(in []cardButton) []map[string]any {
	row := make([]map[string]any, 0, len(in))
	for _, b := range in {
		row = append(row, map[string]any{"type": 2, "style": b.Style, "label": b.Label, "custom_id": b.ID})
	}
	return []map[string]any{{"type": 1, "components": row}}
}

// message is the webhook body. Nothing in a card may ping anyone.
func (c Card) message(at time.Time, buttons bool) map[string]any {
	m := map[string]any{"embeds": []any{c.embed(at)}, "allowed_mentions": map[string]any{"parse": []string{}}}
	if buttons && len(c.Buttons) > 0 {
		m["components"] = buttonRow(c.Buttons)
	}
	return m
}

// money renders a signed result, never as "-0.00".
func money(v float64) string {
	if math.Abs(v) < 0.005 {
		return "0.00 USDT"
	}
	return fmt.Sprintf("%+.2f USDT", v)
}

func plainNumber(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }

func resultColor(v float64) int {
	switch {
	case v >= 0.005:
		return cardGreen
	case v <= -0.005:
		return cardRed
	}
	return cardGrey
}

func sideIcon(s Side) string {
	if s == SideShort {
		return "🔴"
	}
	return "🟢"
}

// shortDuration renders a session length, for example "3 ชม. 12 นาที".
func shortDuration(d time.Duration) string {
	m := int(d.Minutes())
	if m < 1 {
		return "ไม่ถึง 1 นาที"
	}
	if m < 60 {
		return fmt.Sprintf("%d นาที", m)
	}
	return fmt.Sprintf("%d ชม. %d นาที", m/60, m%60)
}

// accountUnread covers both "not read yet", normal for some seconds after a
// start, and "could not be read".
const accountUnread = "ยังเช็คบัญชี Binance ไม่เสร็จ"

// thaiReasons maps the runtime's technical wording to a short Thai one. The
// first match wins, so the specific phrases come before the general ones.
var thaiReasons = []struct{ part, thai string }{
	{"trading_enabled is false", "ปิดการเทรดไว้ใน config"},
	{"only /start admits", "ยังไม่ได้สั่ง /start"},
	{"a /stop is pending", "กำลังหยุดตามคำสั่ง /stop"},
	{"service is shutting down", "บอทกำลังปิดตัว"},
	{"session has expired", "เซสชันหมดเวลา"},
	{"expiry: closing", "เซสชันหมดเวลา"},
	{"stop: closing", "สั่งหยุดเทรด"},
	{"planned closeout window", "ถือครบเวลาที่กำหนด"},
	{"funding schedule", "เลี่ยงค่า funding"},
	{"the total loss could not be read", "อ่านยอดขาดทุนสะสมไม่ได้"},
	{"the total loss", "ขาดทุนสะสมถึงเพดาน"},
	{"UTC-day net loss", "ขาดทุนวันนี้ถึงเพดาน"},
	{"session net loss", "ขาดทุนเซสชันถึงเพดาน"},
	{"daily order count", "ส่งคำสั่งครบโควตาวันนี้"},
	{"session order count", "ส่งคำสั่งครบโควตาเซสชัน"},
	{"AI call budget", "ใช้โควตา AI ครบแล้ว"},
	{"AI token budget", "ใช้โควตา AI ครบแล้ว"},
	{"AI cost budget", "ใช้โควตา AI ครบแล้ว"},
	{"AI decision path is unavailable", "ระบบตัดสินใจไม่พร้อม"},
	{"management unavailable", "ระบบดูแลโพซิชันไม่พร้อม แต่ยังมี SL อยู่"},
	{"session recording outcome unknown", "ไม่แน่ใจว่าบันทึกเซสชันสำเร็จไหม ให้ปิดแล้วเปิดบอทใหม่"},
	{"session recording unavailable", "บันทึกเซสชันไม่ได้ ยังไม่ได้เริ่ม ลอง /start อีกครั้ง"},
	{"recording database is unavailable", "ฐานข้อมูลไม่พร้อม"},
	{"recording incomplete", "บันทึกข้อมูลไม่ครบ"},
	{"decision audit unavailable", "บันทึกการตัดสินใจไม่ได้"},
	{"feed is not usable", "ข้อมูลราคาไม่พร้อม"},
	{"snapshot not ready", "กำลังรอข้อมูลกราฟ"},
	{"previous session is still being settled", "กำลังเคลียร์เซสชันก่อน รอ 1 นาทีแล้วลองใหม่"},
	{"mid-cycle", "บอทกำลังทำงานอยู่ ลองส่งใหม่อีกครั้ง"},
	{"have not been reconciled", accountUnread},
	{"verified leverage 0 outside", accountUnread},
	{"verified margin type UNKNOWN", accountUnread},
	{"did not state the position-mode flag", accountUnread},
	{"did not state the margin-mode flag", accountUnread},
	{"did not contain the trading-capability flag", accountUnread},
	{"report the symbol as tradable", "Binance ยังไม่เปิดให้เทรดเหรียญนี้"},
	{"verified leverage", "Leverage ในบัญชีไม่ตรงกับที่ตั้งไว้"},
	{"verified margin type", "Margin type ในบัญชีไม่ตรงกับที่ตั้งไว้"},
	{"verified hedge mode", "Position mode ในบัญชีไม่ตรงกับที่ตั้งไว้"},
	{"multi-assets margin mode", "บัญชีเปิด Multi-Assets Mode อยู่"},
	{"not trade-capable", "บัญชีนี้เทรดไม่ได้"},
	{"exceeds max_spread_bps", "ส่วนต่างราคาซื้อขายกว้างเกินไป"},
	{"above max_slippage_bps", "ราคาขยับไปไกลเกินไป"},
	{"exceeds max_public_demo_basis_bps", "ราคา Demo ต่างจากตลาดจริงมากไป"},
	{"decision expired", "หมดเวลาก่อนส่งคำสั่ง"},
	{"submission reconciliation blocked", "เช็คบัญชีก่อนส่งคำสั่งไม่ผ่าน"},
	{"reconciliation is incomplete", "อ่านคำสั่งจาก Binance ไม่ครบ"},
	{"reconciliation failed", "เช็คบัญชีกับ Binance ไม่สำเร็จ"},
	{"reconciliation is older", "ข้อมูลบัญชีเก่าเกินไป"},
	{"single position slot", "มีโพซิชันหรือคำสั่งค้างอยู่"},
	{"daily accounting belongs", "กำลังขึ้นวันใหม่"},
	{"previous protective action could not be resolved", "มีปัญหาโพซิชันที่ยังแก้ไม่จบ"},
	{"unverified recovery identity", "ยืนยันเจ้าของโพซิชันไม่ได้"},
	{"exchange could not be re", "อ่านข้อมูลจาก Binance ไม่ได้"},
	{"final exchange read failed", "อ่านข้อมูลจาก Binance ไม่ได้"},
	{"flat could not be proven", "ยังยืนยันไม่ได้ว่าปิดหมดแล้ว"},
	{"flat is not proven", "ยังมีคำสั่งค้างอยู่"},
	{"definitively refused", "Binance ปฏิเสธคำสั่งปิด"},
	{"exit outcome", "ไม่รู้ผลของคำสั่งปิด"},
	{"entry outcome is still unknown", "ยังไม่รู้ผลคำสั่งเข้า"},
	{"covered by a hard stop", "โพซิชันมี SL ไม่ครบ"},
	{"could not be cancelled", "ยกเลิกคำสั่งค้างไม่ได้"},
	{"run state", "บันทึกสถานะบอทลงดิสก์ไม่ได้"},
	{"unknown control command", "ไม่รู้จักคำสั่งนี้"},
	{"accepted from", "ไม่มีสิทธิ์ใช้คำสั่งนี้"},
}

// thaiReason shortens a technical reason. Text it does not know is shown as it
// is, clipped: an unfamiliar problem must never disappear.
func thaiReason(s string) string {
	for _, r := range thaiReasons {
		if strings.Contains(s, r.part) {
			return r.thai
		}
	}
	return clipRunes(strings.TrimPrefix(s, "mvp: "), cardDetailMax)
}

// thaiReasonList shortens, de-duplicates and bounds a list of reasons.
func thaiReasonList(in []string) string {
	var out []string
	seen := map[string]bool{}
	for _, s := range in {
		if t := thaiReason(s); t != "" && !seen[t] {
			seen[t] = true
			out = append(out, t)
		}
	}
	if n := len(out) - maxCardReasons; n > 0 {
		out = append(out[:maxCardReasons:maxCardReasons], fmt.Sprintf("และอีก %d ข้อ", n))
	}
	return strings.Join(out, " · ")
}

func errorCard(title, reason string) Card {
	return Card{Title: "⚠️ " + title, Text: thaiReason(reason), Color: cardYellow}
}

// openedCard describes a filled and protected entry with the figures used.
func openedCard(cfg *Config, plan SubmissionPlan, exp Exposure, snap Snapshot, leverage int) Card {
	entry := plan.ReferencePx
	if exp.EntryPrice > 0 {
		entry = exp.EntryPrice
	}
	c := Card{Title: fmt.Sprintf("%s เปิด %s · %s", sideIcon(plan.Side), plan.Side, cfg.Account.Symbol),
		Color: cardGreen, Buttons: closeButton(plan.Side, exp.ClientID)}
	if plan.Side == SideShort {
		c.Color = cardRed
	}
	if RuleBasedEnabled(cfg) {
		trend := "เทรนด์ขึ้น"
		if plan.Side == SideShort {
			trend = "เทรนด์ลง"
		}
		c.Text = fmt.Sprintf("%s · RSI %.0f", trend, snap.RSI)
		if cfg.pullback() {
			c.Text = "ย่อแล้วกลับตัวใน" + trend
			if cfg.Strategy.trend() {
				c.Text = "ตาม" + trend + " 4 ชม. · EMA20 ตัด EMA60"
			}
			if cfg.Strategy.intersect() {
				c.Text = fmt.Sprintf("Divergence + EMA ตัด + Re-test ครบ · RSI %.0f", snap.RSI)
			}
			if p := snap.Setup; p != nil && p.Frequent {
				c.Text = fmt.Sprintf("%s · RSI %.0f", orUnknown(viaThai[p.Via]), snap.RSI)
				if len(p.ConfirmedBy) > 0 {
					c.Text += " · ยืนยันโดย " + strings.Join(p.ConfirmedBy, ", ")
				}
			}
		}
	}
	c.field("เข้า", fmt.Sprintf("%.2f", entry))
	c.field("TP", plan.TakeProfitExact.String())
	c.field("SL", plan.StopExact.String())
	size := fmt.Sprintf("%.2f USDT", plan.NotionalQuote)
	if leverage > 0 {
		size += fmt.Sprintf(" · %dx", leverage)
	}
	c.field("ขนาด", size)
	return c
}

// tradeMark is what a card needs to describe the close of a position: its side
// and price, and the session result just before it was opened.
type tradeMark struct {
	side      Side
	entry     float64
	session   string
	realized  float64
	net       float64
	baseKnown bool
	// qty, tp, sl and opened are only used to draw the closing chart.
	qty, tp, sl float64
	opened      time.Time
}

func settledNet(a Accounting) float64 { return a.RealizedQuote - a.FeesQuote - a.FundingQuote }

// markOpening remembers the session result before an entry is sent.
func (r *Runtime) markOpening() {
	acc := r.eng.Accounting()
	r.trade = tradeMark{session: acc.SessionID, realized: acc.RealizedQuote, net: settledNet(acc),
		baseKnown: !r.eng.incomeUnknown}
	r.eng.exitRealized = 0
}

func (r *Runtime) markHeld(exp Exposure) {
	r.trade.side = exp.Side
	if exp.EntryPrice > 0 {
		r.trade.entry = exp.EntryPrice
	}
	r.trade.qty = math.Max(r.trade.qty, exp.FilledBaseQty)
	if exp.PlannedStopPrice > 0 || exp.PlannedTakeProfit > 0 {
		r.trade.sl, r.trade.tp = exp.PlannedStopPrice, exp.PlannedTakeProfit
	}
	if !exp.OpenedUTC.IsZero() {
		r.trade.opened = exp.OpenedUTC
	}
}

// chart starts a picture of the current candles, or nil without a feed.
func (r *Runtime) chart() *tradeChart {
	if r.feed == nil {
		return nil
	}
	return &tradeChart{symbol: r.cfg.Account.Symbol, timeframe: r.cfg.Feed.Timeframe, ema: r.cfg.Feed.ema(), bars: r.feed.Bars()}
}

func (r *Runtime) openedChart(exp Exposure) *tradeChart {
	t := r.chart()
	if t != nil {
		t.side, t.entry, t.tp, t.sl, t.openedUTC = exp.Side, exp.EntryPrice, exp.PlannedTakeProfit, exp.PlannedStopPrice, exp.OpenedUTC
		if t.openedUTC.IsZero() {
			t.openedUTC = r.now().UTC()
		}
	}
	return t
}

// closedChart shows the whole trade. The exit price follows from the realized
// result the card itself reports; without one the exit is not drawn.
func (r *Runtime) closedChart(gross float64) *tradeChart {
	t, m := r.chart(), r.trade
	if t == nil || m.entry <= 0 {
		return nil
	}
	t.side, t.entry, t.tp, t.sl, t.openedUTC = m.side, m.entry, m.tp, m.sl, m.opened
	if gross != 0 && m.qty > 0 {
		move := gross / m.qty
		if m.side == SideShort {
			move = -move
		}
		t.exit, t.exitUTC = m.entry+move, r.now().UTC()
	}
	return t
}

// closedCard describes the end of a position. A result is shown only when the
// exchange has published it; otherwise the card says it is still pending.
func (r *Runtime) closedCard(reason string, xerr error) Card {
	t, name := r.trade, r.cfg.Account.Symbol
	if t.side == SideLong || t.side == SideShort {
		name = fmt.Sprintf("%s · %s", t.side, name)
	}
	if r.eng.exposure.FilledBaseQty > 0 {
		c := Card{Title: "⚠️ ปิดไม่สำเร็จ " + name, Text: reason, Color: cardYellow,
			Buttons: closeButton(t.side, r.eng.exposure.ClientID)}
		if xerr != nil {
			c.Text += "\n" + thaiReason(xerr.Error())
		}
		c.Text += "\n**ยังมีโพซิชันเปิดอยู่ เช็คบัญชี Demo**"
		return c
	}
	c := Card{Title: "✅ ปิด " + name, Text: reason, Color: cardGrey}
	if xerr != nil {
		c.Title, c.Color = "⚠️ ปิด "+name, cardYellow
		c.Text += "\n" + thaiReason(xerr.Error())
	}
	if t.entry > 0 {
		c.field("เข้า", fmt.Sprintf("%.2f", t.entry))
	}
	acc := r.eng.Accounting()
	fresh := t.baseKnown && !r.eng.incomeUnknown && t.session == acc.SessionID
	gross := r.eng.exitRealized
	if gross == 0 && fresh {
		gross = acc.RealizedQuote - t.realized
	}
	c.Chart = r.closedChart(gross)
	switch {
	case fresh && acc.RealizedQuote != t.realized:
		net := settledNet(acc) - t.net
		if xerr == nil {
			c.Color = resultColor(net)
		}
		c.field("กำไร/ขาดทุน", "**"+money(net)+"**")
		c.field("วันนี้", money(acc.DailyNetQuote()))
	case r.eng.exitRealized != 0:
		if xerr == nil {
			c.Color = resultColor(r.eng.exitRealized)
		}
		c.field("ก่อนค่าธรรมเนียม", "**"+money(r.eng.exitRealized)+"**")
	default:
		c.field("กำไร/ขาดทุน", "รอยอดจาก Binance")
	}
	return c
}

// replyCard is the answer to a slash command.
func replyCard(cfg *Config, res CommandResult) Card {
	s := res.Status
	if !res.Accepted {
		c := Card{Title: "❌ " + res.Command + " ไม่สำเร็จ", Text: thaiReason(res.Refusal), Color: cardRed}
		if s != nil {
			statusFields(&c, cfg, s)
		}
		return c
	}
	var c Card
	switch {
	case res.Command == "/start":
		c = Card{Title: "🟢 เริ่มเทรดแล้ว", Color: cardGreen}
		if strings.Contains(res.Message, "already STARTED") {
			c.Title = "🟢 เทรดอยู่แล้ว"
		}
		if strings.Contains(res.Message, "emergency halt was cleared") {
			c.Text = "ล้างสถานะหยุดฉุกเฉินแล้ว"
		}
	case res.Command == "/stop":
		c = Card{Title: "⏹️ หยุดเทรดแล้ว", Color: cardYellow}
		if strings.Contains(res.Message, "mid-cycle") {
			c.Title = "⏹️ รับคำสั่งหยุดแล้ว"
		}
		if s != nil && s.FilledBaseQty > 0 {
			c.Text = "กำลังปิดโพซิชันที่เหลือ"
		}
	case res.Command == "/close-session":
		c = Card{Title: "⏹️ ปิดเซสชันแล้ว", Color: cardYellow}
	case s == nil:
		return Card{Title: "⏳ ยังไม่มีข้อมูล", Text: "ลองส่งใหม่อีกครั้ง", Color: cardGrey}
	case s.ControlState == ControlStarted:
		c = Card{Title: "🟢 กำลังเทรด", Color: cardGreen}
	case s.ControlState == ControlStopped && !s.NewEntryAllowed:
		c = Card{Title: "⏹️ หยุดอยู่", Color: cardGrey}
	default:
		c = Card{Title: "⚠️ สถานะไม่ชัดเจน", Color: cardYellow}
	}
	if res.Command == "/status" && strings.Contains(res.Message, "mid-cycle") {
		c.Text = "ข้อมูลจากรอบล่าสุด"
	}
	if s != nil {
		statusFields(&c, cfg, s)
		if s.FilledBaseQty > 0 && (res.Command == "/status" || res.Command == "/start") {
			c.Buttons = closeButton(Side(s.Side), s.PositionRef)
		}
	}
	return c
}

func (c *Card) line(s string) {
	if c.Text != "" {
		c.Text += "\n"
	}
	c.Text += s
}

func statusFields(c *Card, cfg *Config, s *StatusReport) {
	pos := "ไม่มี"
	switch {
	case s.FilledBaseQty > 0:
		pos = s.Side + " " + plainNumber(s.FilledBaseQty)
		if s.Protected {
			pos += " · มี SL"
		} else if s.StopUnread {
			pos += " · มี SL เดิม (เช็คซ้ำไม่ได้ตอนนี้)"
		} else {
			pos += " · ⚠️ ไม่มี SL"
		}
	case s.SlotState != string(SlotFree):
		pos = "กำลังตรวจสอบ"
	}
	c.field("โพซิชัน", pos)
	c.field("เซสชันนี้", money(s.NetQuote))
	loss := fmt.Sprintf("%.2f", s.DailyLossQuote)
	if cfg != nil && cfg.Risk != nil && cfg.Risk.MaxDailyLossQuote != nil {
		loss += fmt.Sprintf(" / %.2f", *cfg.Risk.MaxDailyLossQuote)
	}
	c.field("ขาดทุนวันนี้", loss+" USDT")

	if s.EmergencyExitRequired {
		c.Color = cardRed
		c.line("🚨 **ฉุกเฉิน:** " + thaiReason(orUnknown(s.EmergencyReason)))
	}
	if s.EmergencyHalt != "" {
		c.line("🚨 หยุดฉุกเฉินไว้ เช็คบัญชีแล้วส่ง /start")
	}
	// The entry rules matter only while a new entry could follow.
	if s.Signal != nil && s.FilledBaseQty <= 0 && s.SlotState == string(SlotFree) {
		c.line(s.Signal.line())
		if s.ControlState == ControlStarted {
			c.field("เช็คครั้งต่อไป", s.Signal.NextCheckUTC.In(thaiZone).Format("15:04"))
		}
	}
	// Being stopped, already holding the one position, and waiting for the next
	// candle are visible above.
	unread := strings.Contains(strings.Join(s.EntryBlockers, "|"), "verified leverage 0 outside")
	var why []string
	for _, b := range s.EntryBlockers {
		if unread && strings.Contains(b, "report the symbol as tradable") ||
			s.ControlState == ControlStopped && strings.Contains(b, "only /start admits") ||
			s.FilledBaseQty > 0 && strings.Contains(b, "single position slot") ||
			s.Signal != nil && s.Signal.WaitingForCandle &&
				(strings.Contains(b, "feed is not usable") || strings.Contains(b, "stale snapshot")) {
			continue
		}
		why = append(why, b)
	}
	if t := thaiReasonList(why); t != "" {
		c.line("ยังไม่เปิดไม้ใหม่: " + t)
	}
	if n := len(s.AuditIncomplete); n > 0 {
		c.line(fmt.Sprintf("⚠️ บันทึกไม่ครบ %d รายการ", n))
	}
	if s.LastError != "" {
		c.line("⚠️ มีข้อผิดพลาดล่าสุด ดูใน log")
	}
}

// cardReply answers an interaction with an ordinary message in the channel.
func cardReply(c Card) map[string]any {
	return map[string]any{"type": responseChannelMessageWithSource, "data": c.message(time.Time{}, true)}
}

// cardUpdate replaces the message whose button was pressed and removes its buttons.
func cardUpdate(c Card) map[string]any {
	m := c.message(time.Time{}, false)
	m["components"] = []any{}
	return map[string]any{"type": responseUpdateMessage, "data": m}
}
