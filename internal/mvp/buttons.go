package mvp

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Discord buttons that act on the account.
//
// A press never trades by itself. It leaves one short-lived request that the
// runtime's own cycle picks up, so a button can never race the bot: a close
// goes through the ordinary exit, and an entry through every gate, limit, size
// and stop an automatic entry has. A close request names the exact position it
// was shown for, and an entry request the exact AI proposal.

// cardButton is one enabled Discord button.
type cardButton struct {
	Style     int
	Label, ID string
}

const (
	buttonGrey  = 2
	buttonGreen = 3
	buttonRed   = 4
)

const (
	closePressTTL = 2 * time.Minute
	// ownerAdapter names the Owner as the source of a decision in the records.
	ownerAdapter = "owner-button"
)

var pressRef = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

// press is one accepted button press waiting for the runtime.
type press struct {
	side SideOrClose
	ref  string // close: the entry order id of the position
	// Entry: the proposal's exits bound how far the price may have moved.
	until     time.Time
	low, high float64
	cmd       Command
}

// SideOrClose is what a button asks for: LONG, SHORT or CLOSE.
type SideOrClose string

const pressCloses SideOrClose = "CLOSE"

func closeButton(side Side, ref string) []cardButton {
	if !pressRef.MatchString(ref) {
		return nil
	}
	label := "ขายปิดไม้"
	if side == SideShort {
		label = "ซื้อคืนปิดไม้"
	}
	return []cardButton{{buttonRed, label, "qtrs-close:" + ref}}
}

func entryButtons(until time.Time, a, b float64) []cardButton {
	tail := fmt.Sprintf("%d:%.2f:%.2f", until.Unix(), math.Min(a, b), math.Max(a, b))
	return []cardButton{{buttonGreen, "ซื้อ (LONG)", "qtrs-long:" + tail}, {buttonRed, "ขาย (SHORT)", "qtrs-short:" + tail}}
}

// parsePress reads a button id. Discord signs the delivery and only returns ids
// this application posted, but the content is still checked strictly.
func parsePress(id string) (press, bool) {
	kind, rest, _ := strings.Cut(id, ":")
	switch kind {
	case "qtrs-close":
		return press{side: pressCloses, ref: rest}, pressRef.MatchString(rest)
	case "qtrs-long", "qtrs-short":
		p := press{side: SideOrClose(SideLong)}
		if kind == "qtrs-short" {
			p.side = SideOrClose(SideShort)
		}
		f := strings.Split(rest, ":")
		if len(f) != 3 {
			return press{}, false
		}
		at, e1 := strconv.ParseInt(f[0], 10, 64)
		low, e2 := strconv.ParseFloat(f[1], 64)
		high, e3 := strconv.ParseFloat(f[2], 64)
		p.until, p.low, p.high = time.Unix(at, 0).UTC(), low, high
		return p, e1 == nil && e2 == nil && e3 == nil && low > 0 && high > low && high < 1e9
	}
	return press{}, false
}

// entryWindow is how long after a candle close an entry may still be started.
// The gate refuses once the candle is older than max_data_age.
func entryWindow(cfg *Config) time.Duration { return *cfg.Risk.MaxDataAge * 5 / 6 }

// entryButtonsUntil is the last moment a proposal can still be entered before
// the next one is due.
func entryButtonsUntil(cfg *Config, candle time.Time, every, tf time.Duration) time.Time {
	return candle.Add(max(every-tf, 0) + entryWindow(cfg)).UTC()
}

// pressBox holds at most one waiting close and one waiting entry.
type pressBox struct {
	mu           sync.Mutex
	close, entry *press
	wake         chan struct{}
}

func (b *pressBox) signal() chan struct{} {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.wake == nil {
		b.wake = make(chan struct{}, 1)
	}
	return b.wake
}

func (b *pressBox) take(slot **press) *press {
	b.mu.Lock()
	defer b.mu.Unlock()
	p := *slot
	*slot = nil
	return p
}

func (b *pressBox) waitingEntry() *press {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.entry
}

// Press accepts a button press and answers at once. It takes no engine lock.
func (c *Controller) Press(p press) Card {
	now := c.now().UTC()
	no := func(why string) Card { return Card{Title: "❌ ทำไม่ได้", Text: why, Color: cardRed} }
	if c.shutdownBegun() {
		return no("บอทกำลังปิดตัว")
	}
	ok := Card{Title: "⏳ กำลังปิดไม้", Color: cardGrey}
	wake := c.presses.signal()
	c.presses.mu.Lock()
	defer c.presses.mu.Unlock()
	if p.side == pressCloses {
		if c.presses.close != nil {
			return no("กำลังปิดให้อยู่แล้ว")
		}
		p.until = now.Add(closePressTTL)
		c.presses.close = &p
	} else {
		tf, err := TimeframeDuration(c.cfg.Feed.Timeframe)
		if err != nil {
			return no("อ่าน timeframe ไม่ได้")
		}
		if c.presses.entry != nil {
			return no("มีคำสั่งเปิดไม้รออยู่แล้ว")
		}
		bar := now.Truncate(tf)
		ok.Title = "⏳ กำลังเปิด " + string(p.side)
		if now.Sub(bar) >= entryWindow(c.cfg) {
			bar = bar.Add(tf)
			ok.Title = "⏳ รอเปิด " + string(p.side)
			ok.Text = "จะเปิดตอนแท่งปิด " + bar.In(thaiZone).Format("15:04") + "\nยกเลิกได้ด้วย /stop"
		}
		if !now.Before(p.until) || !bar.Before(p.until) {
			return no("ปุ่มนี้หมดเวลาแล้ว รอ AI เสนอรอบหน้า")
		}
		c.presses.entry = &p
	}
	select {
	case wake <- struct{}{}:
	default:
	}
	return ok
}

// pause waits for the next cycle; a button press ends the wait early.
func (r *Runtime) pause(ctx context.Context, d time.Duration) error {
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	wake := r.ctl.presses.signal()
	done := make(chan struct{})
	defer close(done)
	go func() {
		select {
		case <-wake:
			cancel()
		case <-done:
		}
	}()
	if err := r.sleep(wctx, d); err != nil && wctx.Err() == nil {
		return err
	}
	return ctx.Err()
}

func (r *Runtime) pressCard(title, why string) {
	r.actCard("ปุ่ม", Card{Title: title, Text: why, Color: cardYellow}, "button: %s: %s", title, why)
}

// recordPress stores the press like any other command. fresh is false when the
// same delivery was already recorded, or that could not be ruled out.
func (r *Runtime) recordPress(ctx context.Context, p *press, refusal string) (fresh bool) {
	db := r.run.db
	if db == nil {
		return true
	}
	var seen bool
	err := db.db.QueryRow(ctx, "SELECT EXISTS(SELECT 1 FROM demo_control_commands WHERE interaction_id=$1)",
		p.cmd.InteractionID).Scan(&seen)
	st := r.ctl.Status(ctx)
	if werr := db.RecordCommand(ctx, p.cmd, CommandResult{Accepted: refusal == "", Refusal: refusal, Status: &st},
		false); werr != nil {
		r.eng.auditFailure("control")
		return false
	}
	return err == nil && !seen
}

// refusePress drops the waiting entry and says why.
func (r *Runtime) refuseEntryPress(ctx context.Context, why string) {
	if p := r.ctl.presses.take(&r.ctl.presses.entry); p != nil {
		r.recordPress(ctx, p, why)
		r.pressCard("❌ ไม่ได้เปิด "+string(p.side), why)
	}
}

// dropExpiredPresses reports a request no cycle could serve in time.
func (r *Runtime) dropExpiredPresses(ctx context.Context, now time.Time) {
	b := &r.ctl.presses
	b.mu.Lock()
	lateClose := b.close != nil && !now.Before(b.close.until)
	lateEntry := b.entry != nil && !now.Before(b.entry.until)
	b.mu.Unlock()
	if lateClose {
		p := b.take(&b.close)
		r.recordPress(ctx, p, "expired")
		r.pressCard("⚠️ ยังไม่ได้ปิดไม้", "ปุ่มหมดเวลาก่อนที่บอทจะทำได้ เช็ค /status แล้วกดใหม่")
	}
	if lateEntry {
		r.refuseEntryPress(ctx, "หมดเวลาก่อนถึงจังหวะเข้า")
	}
}

// entryPressDue asks for fresh account checks when a waiting entry can start.
func (r *Runtime) entryPressDue() bool {
	now := r.now().UTC()
	return r.ctl.presses.waitingEntry() != nil && now.Sub(now.Truncate(r.tf)) < *r.cfg.Risk.MaxDataAge
}

// closeByPress serves a waiting close. handled ends the cycle.
func (r *Runtime) closeByPress(ctx context.Context, exp Exposure, rep *StepReport) (handled bool) {
	p := r.ctl.presses.take(&r.ctl.presses.close)
	if p == nil {
		return false
	}
	if exp.FilledBaseQty <= 0 || exp.ClientID != p.ref {
		r.recordPress(ctx, p, "the position of this button is no longer open")
		r.pressCard("ไม้นี้ปิดไปแล้ว", "ปุ่มนี้เป็นของไม้เก่า ไม่ได้ทำอะไร")
		return false
	}
	// A failed record never keeps the Owner in a position.
	r.recordPress(ctx, p, "")
	rep.Action, rep.Detail = "MANAGE", "the Owner pressed the close button"
	r.eng.releaseExitLatch(ctx)
	xerr := r.eng.ExitPosition(ctx, rep.Detail, r.sleep)
	if xerr != nil {
		rep.Detail += "; " + xerr.Error()
	}
	r.actCard("ปิดโพซิชัน", r.closedCard("กดปิดจากปุ่ม", xerr), "button close: %s", rep.Detail)
	r.closeReported()
	return true
}

// onlyWaitingForCandle reports that nothing but the age of the market or
// account data stands in the way, which the next candle resolves.
func onlyWaitingForCandle(blockers []string) bool {
	for _, b := range blockers {
		if !strings.Contains(b, "feed is not usable") && !strings.Contains(b, "stale") &&
			!strings.Contains(b, "reconciliation is older") {
			return false
		}
	}
	return true
}

// decideByPress turns a waiting entry into this cycle's decision, or nil.
func (r *Runtime) decideByPress(ctx context.Context, snap Snapshot, req AIRequest) *EntryDecision {
	p := r.ctl.presses.waitingEntry()
	if p == nil {
		return nil
	}
	if snap.LastClose <= p.low || snap.LastClose >= p.high {
		r.refuseEntryPress(ctx, fmt.Sprintf("ราคา %.2f ไปเลย TP หรือ SL ที่ AI เสนอแล้ว", snap.LastClose))
		return nil
	}
	r.ctl.presses.take(&r.ctl.presses.entry)
	if !r.recordPress(ctx, p, "") {
		r.pressCard("❌ ไม่ได้เปิด "+string(p.side), "บันทึกคำสั่งไม่ได้ หรือคำสั่งนี้ทำไปแล้ว")
		return nil
	}
	now := r.now().UTC()
	return &EntryDecision{Action: EntryAction(p.side), Proposer: &EntryProposal{
		ProposalIdentity: identityFrom(req, now, true, false), Adapter: ownerAdapter,
		Action: EntryAction(p.side), Rationale: "the Owner pressed the button of an AI proposal", IssuedUTC: now}}
}

// reportPressedEntry tells the Owner when a pressed entry did not end in a
// protected position. A success has its own opening card.
func (r *Runtime) reportPressedEntry(rep *StepReport) {
	if r.held {
		return
	}
	if r.eng.Exposure().State != SlotFree {
		r.pressCard("⚠️ ยังยืนยันไม้ไม่ได้", "ส่งคำสั่งแล้ว บอทกำลังเช็คกับ Binance ดู /status")
		return
	}
	r.pressCard("❌ เปิดไม้ไม่สำเร็จ", thaiReason(rep.Detail))
}

// entryClientID names an entry order. An Owner's entry has its own prefix, which
// survives a restart, so its management can be told apart.
func entryClientID(side Side, byOwner bool, at time.Time) string {
	if byOwner {
		return fmt.Sprintf("%s%s-%d", ownerEntryPrefix, strings.ToLower(string(side[:1])), at.UnixNano())
	}
	return fmt.Sprintf("qtrs-%s-%d", strings.ToLower(string(side)), at.UnixNano())
}

const ownerEntryPrefix = "qtrs-m"

// openedByOwner reports a position the rules did not choose. The trend exit is
// not applied to it: an entry against the averages would be closed at once.
func openedByOwner(exp Exposure) bool { return strings.HasPrefix(exp.ClientID, ownerEntryPrefix) }
