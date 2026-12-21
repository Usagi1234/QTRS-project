package mvp

// Private controls for the attended EXT-001 rehearsal. No serve flag selects
// these controls. Each numbered reservation is exclusive and synced before
// use. Resume requires the same trusted private directory and approval ID.
import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

var errTrial = errors.New("EXT-001 refused or uncertain; stop admission and verify with operator")

const trialVersion = "qtrs-demo-ext-r2"

type trialEvent struct {
	OrderType           string `json:",omitempty"`
	Trigger             string `json:",omitempty"`
	SubmittedAt         int64  `json:",omitempty"`
	RetireThrough       int    `json:",omitempty"`
	Kind, ID, Side, Qty string
	Algo                bool
	Number              int64
}
type trialRecord struct {
	Package, Previous string
	Sequence          int
	Event             trialEvent
}
type trialBook struct {
	afterSync               func() error // fault injection after a real file sync, never a substitute for it
	clockAnchor, wallAnchor time.Time
	mono                    func() time.Time
	seenFunding             map[int]time.Time
	guard                   *RunGuard
	wsUntil                 time.Time
	wsMatched, wsInvalid    bool
	frames, frameBytes      int64

	mu                   sync.Mutex
	dir, id, previous    string
	seq                  int
	broken               bool
	history              []trialEvent
	counts               map[string]int
	owned                map[string]trialEvent
	submitted            map[string]trialEvent
	phase, pending, side string
	qty                  float64
	active, foreign      bool
	until, aiEnd         time.Time
	now                  func() time.Time
}

// trialLimits are the package-wide ceilings of every outbound family. They are
// reserved BEFORE an attempt, so a reject, a timeout and an unknown outcome all
// consume capacity.
// The "protocol" family is the package-wide ceiling for the plain bodies the
// interaction endpoint owes a caller it could NOT bill to the Discord family:
// an unauthenticated or stale request, and the notice that the Discord budget
// is spent. It lives here, in the book, because a ceiling kept in receiver
// memory would start again at zero on every restart and so would promise a
// package bound it could not keep (EXT-R4-05). Once it is spent the endpoint
// still answers — with a bare HTTP status and no body — because an HTTP server
// cannot promise to stop answering at all.
var trialLimits = map[string]int{"demo": 12000, "public": 3000, "ws": 8, "sql": 20000, "write": 10000, "audit": 3000, "discord": 120, "protocol": extProtocolAllowance}

// Grace eligibility is separate from the Owner reply reserve. Discord
// registration stops at expiry except for the exact pinned restoration.
var trialSafetyFamilies = map[string]bool{"demo": true, "sql": true, "write": true, "audit": true, "discord": true, "protocol": true}

// trialCloseOutGrace is the DECLARED, bounded extension beyond the approved
// window within which only the safety families above may still be reserved.
const trialCloseOutGrace = 15 * time.Minute

// trialCloseOutMargin is the share of each family's ceiling held back for the
// close-out. The stage is declared terminal once any family crosses it, so
// monitoring and the exit are never the attempts that run out of budget.
const trialCloseOutMargin = 0.9

// trialCloseOutReserve is how many attempts of a family's ceiling are held back
// for the close-out. It is never zero, so even the smallest ceiling (the stream
// dials) keeps an attempt for the exit instead of becoming terminal only once
// it is already spent.
func trialCloseOutReserve(limit int) int {
	n := int(math.Ceil(float64(limit) * (1 - trialCloseOutMargin)))
	if n < 1 {
		n = 1
	}
	return n
}

func openTrial(dir, id string, create bool, until time.Time) (*trialBook, error) {
	if len(id) != 64 || until.IsZero() {
		return nil, errTrial
	}
	if create {
		if err := os.Mkdir(dir, 0700); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return nil, errTrial
	}
	b := &trialBook{dir: dir, id: id, counts: map[string]int{}, owned: map[string]trialEvent{},
		submitted: map[string]trialEvent{}, now: time.Now, until: until}
	if create {
		if err = b.add(trialEvent{Kind: "setup", Number: until.Unix()}); err != nil {
			return nil, err
		}
		return b, nil
	}
	files, err := os.ReadDir(dir)
	if err != nil || len(files) == 0 {
		return nil, errTrial
	}
	if err = b.syncLocked(); err != nil {
		return nil, err
	}
	// Every file in the directory must be part of the verified chain: a gap or
	// an extra record is a competing or tampered book, not a resumable one.
	if b.seq != len(files) || len(b.history) == 0 ||
		b.history[0].Kind != "setup" || b.history[0].Number != until.Unix() {
		return nil, errTrial
	}
	return b, nil
}
func (b *trialBook) next() string { return filepath.Join(b.dir, fmt.Sprintf("%08d.json", b.seq)) }
func (b *trialBook) apply(e trialEvent, raw []byte) {
	b.previous = fmt.Sprintf("%x", sha256.Sum256(raw))
	b.seq++
	b.history = append(b.history, e)
	if e.RetireThrough > 0 {
		for i := range b.seenFunding {
			if i <= e.RetireThrough {
				delete(b.seenFunding, i)
			}
		}
	}
	if fundingSlotEvent(e) {
		if b.seenFunding == nil {
			b.seenFunding = map[int]time.Time{}
		}
		b.seenFunding[b.seq-1] = b.steady()
	}
	b.counts[e.Kind]++
	if strings.HasPrefix(e.Kind, "registrar-") {
		b.counts["registrar"]++
	}
	if e.Kind == "ws-frame" {
		b.frames++
		b.frameBytes += e.Number
	}
	switch e.Kind {
	case "setup", "long", "short", "preflight", "ai", "recovery", "closed":
		b.phase = e.Kind
		if e.Kind == "ai" {
			b.aiEnd = time.Unix(e.Number, 0)
		}
	case "entry":
		b.active = true
		b.side = e.Side
		d, _ := ParseDec(e.Qty)
		b.qty = d.Float()
		b.counts[b.phase+"-entry"]++
	case "flat":
		b.owned = map[string]trialEvent{}
		b.submitted = map[string]trialEvent{}
		b.active = false
		b.side = ""
		b.qty = 0
	case "foreign":
		b.foreign = true
	case "ack":
		b.owned[e.ID] = e
	case "gpt", "claude":
		b.pending = e.Kind
	case "usage":
		b.pending = ""
	}
	switch e.Kind {
	case "entry", "safety", "cancel":
		b.counts["wire"]++
		b.counts[b.phase+"-wire"]++
	}
	// The exact identity submitted to the venue is recorded BEFORE the send and
	// survives a restart, so an acknowledgement lost in transit cannot turn our
	// own order into a foreign one (R2-R3-04).
	if e.Kind == "entry" || e.Kind == "safety" {
		b.submitted[e.ID] = e
	}
	// One reservation record may carry several units of the same family, so a
	// step that issues a known number of statements or reads is charged once and
	// exactly (R2-R3-05).
	if trialLimits[e.Kind] > 0 && e.Number > 1 {
		b.counts[e.Kind] += int(e.Number) - 1
	}
}

// syncLocked replays the records other handles of the SAME package appended
// since this handle last looked. The chain is verified link by link, so a
// foreign, truncated or re-ordered record stops continuation instead of being
// adopted. The caller holds mu.
func (b *trialBook) syncLocked() error {
	for {
		raw, err := os.ReadFile(b.next())
		if errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err != nil {
			return errTrial
		}
		rec, ok := b.decodeLocked(raw)
		// The slot's owner creates the file before it writes and fsyncs the
		// record, so a reader can legitimately catch it incomplete. An
		// incomplete record is NOT a broken chain: it is waited for, briefly
		// and finitely, and only a record that never becomes a valid link
		// latches the book (R2-R3-03).
		for tries := 0; !ok && tries < 100; tries++ {
			time.Sleep(2 * time.Millisecond)
			if raw, err = os.ReadFile(b.next()); err != nil {
				return errTrial
			}
			rec, ok = b.decodeLocked(raw)
		}
		if !ok {
			return errTrial
		}
		if n := rec.Event.RetireThrough; n != 0 {
			if rec.Event.Kind != "observed" || n < 1 || n >= len(b.history) || !fundingSlotEvent(b.history[n]) || rec.Event.Number-b.history[n].Number <= int64(300*time.Second) {
				return errTrial
			}
		}
		b.apply(rec.Event, raw)
	}
}

// decodeLocked reports whether raw is the next valid link of THIS chain.
func (b *trialBook) decodeLocked(raw []byte) (trialRecord, bool) {
	var rec trialRecord
	if len(raw) == 0 || json.Unmarshal(raw, &rec) != nil || rec.Package != b.id ||
		rec.Sequence != b.seq || rec.Previous != b.previous {
		return rec, false
	}
	return rec, true
}

// Caller holds mu except at initialization.
//
// addCheck appends ONE record whose content the caller re-decides against the
// book as it actually is on disk. An ordinary second handle — a CLI step run
// while the service is up — takes the next numbered slot; this handle then
// catches up and re-evaluates its own predicate, so no quota is ever counted
// twice and a concurrent CLI step can no longer make the live handle stale
// (R2-R3-03). Only a failure AFTER the slot is owned leaves the outcome
// unknown, and that alone latches the book: a lost slot is not free capacity.
func (b *trialBook) addCheck(propose func() (trialEvent, bool)) error {
	if b.broken {
		return errTrial
	}
	for attempt := 0; attempt < 8; attempt++ {
		if err := b.syncLocked(); err != nil {
			b.broken = true
			return errTrial
		}
		e, ok := propose()
		if !ok {
			return errTrial
		}
		raw, err := json.Marshal(trialRecord{b.id, b.previous, b.seq, e})
		if err != nil {
			return err
		}
		f, err := os.OpenFile(b.next(), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if errors.Is(err, fs.ErrExist) {
			// Another handle owns this slot. Nothing of ours was written.
			continue
		}
		if err != nil {
			return errTrial
		}
		b.broken = true
		_, err = f.Write(raw)
		if err == nil {
			err = f.Sync()
			if err == nil && b.afterSync != nil {
				err = b.afterSync()
			}
		}
		ce := f.Close()
		if err != nil || ce != nil {
			return errTrial
		}
		d, err := os.Open(b.dir)
		if err != nil {
			return errTrial
		}
		err = d.Sync()
		ce = d.Close()
		if err != nil || ce != nil {
			return errTrial
		}
		b.apply(e, raw)
		b.broken = false
		return nil
	}
	return errTrial
}

func (b *trialBook) add(e trialEvent) error {
	return b.addCheck(func() (trialEvent, bool) { return e, true })
}
func (b *trialBook) advance(next string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.now().Before(b.until) {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		// EXT-R5-02: re-decided after the on-disk catch-up, not on the
		// snapshot this call started from.
		if !b.now().Before(b.until) {
			return trialEvent{}, false
		}
		if b.guard == nil && b.counts["bound-run"] != 0 {
			return trialEvent{}, false
		}
		if b.guard != nil && (next == "long" && b.counts["N2c-ok"] != 1 || next == "preflight" && b.counts["endpoint-verified"] != 1 || next == "ai" && b.now().After(b.guard.Start.Add(165*time.Minute))) {
			return trialEvent{}, false
		}
		// A restricted book walks setup→long→short→recovery and stops there: the
		// deferred stages are not reachable, and "closed" is never synthesized to
		// make the package look finished.
		if b.guard.restricted() && next != "long" && next != "short" && next != "recovery" {
			return trialEvent{}, false
		}
		if next == "recovery" && b.phase == "short" && b.active {
			return trialEvent{Kind: next}, true
		}
		if b.active || b.foreign || b.pending != "" {
			return trialEvent{}, false
		}
		// EXT-R4-06: the SHORT stage reaches the recovery stage whether its
		// position is still open — the protected crash the runbook asks for —
		// or already closed deterministically. A flat, completed SHORT is the
		// ordinary outcome, and the forward-only operator plan must be
		// navigable from it; the stage's own entry must still have happened
		// exactly once, so the step cannot be skipped.
		expected := map[string]string{"setup": "long", "long": "short", "short": "recovery",
			"recovery": "preflight", "preflight": "ai", "ai": "closed"}
		// EXT-R4-03: the AI stage is admitted by the PERSISTED, VALIDATED
		// preflight proof of each provider — not by the fact that two paid
		// calls were charged. A call whose answer failed the schema, the
		// context binding, the declared framing, the reported usage or the
		// recording is still charged (counts gpt/claude/usage keep it), but it
		// records no pass, so it cannot admit the stage.
		if next == "" || expected[b.phase] != next || b.phase == "long" && b.counts["long-entry"] != 1 ||
			b.phase == "short" && b.counts["short-entry"] != 1 ||
			b.phase == "preflight" && (b.counts["pass-gpt"] != 1 || b.counts["pass-claude"] != 1 ||
				b.counts["usage"] != 2 || b.counts["gpt"] != 1 || b.counts["claude"] != 1) {
			return trialEvent{}, false
		}
		e := trialEvent{Kind: next}
		if next == "ai" {
			end := b.now().Add(2 * time.Hour)
			if end.After(b.until) {
				return trialEvent{}, false
			}
			e.Number = end.Unix()
		}
		return e, true
	})
}
func (b *trialBook) admitLocked() bool { return (b.guard == nil || b.wsMatched) && b.canStartLocked() }
func (b *trialBook) canStart() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.syncLocked() == nil && b.canStartLocked()
}
func (b *trialBook) canStartLocked() bool {
	c := b.counts
	return (b.guard == nil || b.guardAdmission()) && !b.broken && !b.active && !b.foreign && b.pending == "" && b.now().Before(b.until) &&
		c["wire"]+14 <= 48 && c["demo"] < 9000 && c["public"] < 2400 && c["audit"] < 2400 && c["sql"] < 16000 && c["write"] < 8000 &&
		// Close entry at the ordinary Discord threshold before the next cycle.
		c["discord"] < trialLimits["discord"]-trialCloseOutReserve(trialLimits["discord"]) &&
		(b.phase == "long" && c["long-entry"] == 0 || b.phase == "short" && c["short-entry"] == 0 || b.phase == "ai" && b.now().Before(b.aiEnd) && c["ai-entry"] < 2 && c["ai-wire"]+14 <= 28)
}
func (b *trialBook) admit() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.syncLocked() == nil && b.admitLocked()
}

// trialWindow is the stage's position against the ONE declared deadline.
type trialWindow int

const (
	// trialOpen: before the approved end. Everything declared may be attempted.
	trialOpen trialWindow = iota
	// trialClosingOut: within the declared finite grace after the approved end.
	// ONLY close-out work may be attempted.
	trialClosingOut
	// trialEnded: past the end of the grace. NOTHING may be attempted, up to
	// and including a reducing order.
	trialEnded
)

// windowLocked is the single source of the deadline. Every outbound family —
// SQL statements, audit writes, exchange reads, wire orders and the restoration
// of an external object this package changed — is gated by it and by nothing
// else, so no path can extend the approved authority implicitly (EXT-R3-02).
func (b *trialBook) windowLocked() trialWindow {
	now := b.now()
	switch {
	case now.Before(b.until):
		return trialOpen
	case now.Before(b.until.Add(trialCloseOutGrace)):
		return trialClosingOut
	default:
		return trialEnded
	}
}

// allowedLocked applies that one policy to one attempt. closeOut marks an
// attempt that supervises or closes existing exposure, records the close-out,
// answers the Owner's own control command, or restores an external object this
// package changed. Nothing else survives the approved end, and nothing at all
// survives the grace.
func (b *trialBook) allowedLocked(k string, closeOut bool) bool {
	switch b.windowLocked() {
	case trialOpen:
		return true
	case trialClosingOut:
		return closeOut && trialSafetyFamilies[k]
	default:
		return false
	}
}

// reserve charges ONE attempt of an outbound family. After the approved window
// ends nothing may be reserved except declared close-out work, and after the
// grace nothing may be reserved at all (R2-R3-05, EXT-R3-02).
func (b *trialBook) reserve(k string) error { return b.reserveN(k, 1, false) }

// reserveN charges n attempts of one family in a single record. safety permits
// the declared close-out grace, and only for the families a close-out needs.
func (b *trialBook) reserveN(k string, n int, safety bool) error {
	return b.reserveClass(k, n, safety, false)
}

// Registrar traffic, including restoration, never draws on the Owner reserve.
func (b *trialBook) reserveOrdinary(k string, grace bool) error {
	return b.reserveClass(k, 1, grace, true)
}

// Reserve and claim the interaction identity in the same durable event.
// Concurrent receivers and restarts must classify a replay as ordinary.
func (b *trialBook) interaction(id string, control, grace bool) (bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := ""
	if id != "" {
		key = fmt.Sprintf("%x", sha256.Sum256([]byte(id)))
	}
	replay := false
	err := b.addCheck(func() (trialEvent, bool) {
		if !b.allowedLocked("discord", grace) {
			return trialEvent{}, false
		}
		if key != "" {
			for _, e := range b.history {
				if e.Kind == "discord" && e.ID == key {
					replay = true
					break
				}
			}
		}
		limit := trialLimits["discord"]
		if b.guard != nil && (!control || replay) && b.counts["discord"] >= 96 {
			return trialEvent{}, false
		}
		if !control || replay {
			limit -= trialCloseOutReserve(limit)
		}
		return trialEvent{Kind: "discord", ID: key, Number: 1}, b.counts["discord"] < limit
	})
	return replay, err
}

func (b *trialBook) reserveClass(k string, n int, safety, sparing bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	limit := trialLimits[k]
	if limit == 0 || n <= 0 {
		return errTrial
	}
	if b.guard != nil && b.phase == "setup" {
		if k == "demo" {
			limit = 60
		}
		if k == "public" {
			limit = 20
		}
	}
	if sparing {
		limit -= trialCloseOutReserve(limit)
	}
	if !b.allowedLocked(k, safety) {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		if k == "ws" && (b.inFlight() || b.counts["rate-halt"] > 0) || !b.allowedLocked(k, safety) || b.counts[k]+n > limit {
			return trialEvent{}, false
		}
		return trialEvent{Kind: k, Number: int64(n)}, true
	})
}

// reserveSafety charges an attempt that supervises or closes out existing
// exposure. It is the only reservation that may outlive the approved window.
func (b *trialBook) reserveSafety(k string) error { return b.reserveN(k, 1, true) }

func (b *trialBook) paid(k string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if k != "gpt" && k != "claude" || !b.now().Before(b.until) {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		// EXT-R5-02: the window is re-decided in the final predicate.
		if !b.now().Before(b.until) {
			return trialEvent{}, false
		}
		// A restricted book reserves no paid call at all: the deferred stages are
		// unreachable, and the reservation itself is refused explicitly so no
		// other path can charge one.
		if b.guard.restricted() {
			return trialEvent{}, false
		}
		if b.guard != nil && (!b.guardAdmission() || !b.guard.Providers[k].fresh(b.now()) || !b.now().Before(b.guard.TunnelExpiry)) || b.pending != "" || b.foreign || b.counts[k] >= 12 ||
			!(b.phase == "preflight" && b.counts[k] == 0 || b.phase == "ai" && b.now().Before(b.aiEnd)) {
			return trialEvent{}, false
		}
		return trialEvent{Kind: k}, true
	})
}
func (b *trialBook) usage(k string, n int) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n <= 0 || n > 6000 {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		if b.pending != k {
			return trialEvent{}, false
		}
		return trialEvent{Kind: "usage", ID: k, Number: int64(n)}, true
	})
}
func (b *trialBook) place(r demo.OrderRequest) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if r.ClientOrderID == "" {
		return errTrial
	}
	qty, err := ParseDec(r.Quantity)
	if err != nil || qty.Sign() <= 0 {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		if b.foreign || b.counts["rate-halt"] != 0 || b.inFlight() || b.counts["wire"] >= 60 {
			return trialEvent{}, false
		}
		// EXT-R3-02: the wire obeys the SAME deadline as every other family. A
		// reducing order is close-out work, so it may be sent during the
		// declared grace; once the grace has ended NOTHING is sent, because the
		// approved authority to touch the account is over. The protection
		// itself is not removed by this: the stage is declared terminal long
		// before the deadline so the close-out happens while it is still
		// permitted, and an exposure that outlives the grace is reported as
		// requiring the Owner's handover rather than acted on unauthorized.
		if w := b.windowLocked(); w == trialEnded || (w == trialClosingOut && !r.ReduceOnly) {
			return trialEvent{}, false
		}
		kind := "safety"
		if !r.ReduceOnly {
			if !b.admitLocked() || r.Type != "MARKET" || r.Side != "BUY" && r.Side != "SELL" || b.phase == "long" && r.Side != "BUY" || b.phase == "short" && r.Side != "SELL" {
				return trialEvent{}, false
			}
			kind = "entry"
		} else if !b.active || (r.Type != "MARKET" && r.Type != "STOP_MARKET" && r.Type != "TAKE_PROFIT_MARKET") || (r.Side != "BUY" && r.Side != "SELL") || r.Side == b.side || qty.Float() > b.qty || r.Type == "TAKE_PROFIT_MARKET" && b.counts["wire"] >= 48 {
			return trialEvent{}, false
		}
		return trialEvent{Kind: kind, OrderType: r.Type, Trigger: r.StopPrice, SubmittedAt: b.now().UnixNano(), ID: r.ClientOrderID, Side: r.Side, Qty: r.Quantity, Algo: r.StopPrice != ""}, true
	})
}
func (b *trialBook) ack(r demo.OrderRequest, a demo.OrderReport) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if a.OrderID <= 0 || a.ClientOrderID != r.ClientOrderID || a.Symbol != market.ActiveSymbol() {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		e, ok := b.submitted[r.ClientOrderID]
		if _, already := b.owned[r.ClientOrderID]; already {
			return trialEvent{}, false
		}
		if !ok || e.Algo != (r.StopPrice != "") || e.Side != r.Side || e.Qty != r.Quantity {
			return trialEvent{}, false
		}
		e.Kind = "ack"
		e.Number = a.OrderID
		return e, true
	})
}

// checkOrder decides whether one order READ BACK from the venue is ours.
//
// An order whose acknowledgement was never recorded is still ours when a
// COMPLETE read matches, exactly, the identity we recorded before sending it:
// the client id, the endpoint family, the side, the quantity and the symbol,
// with a real exchange order id. Such an order is ADOPTED, which is what makes
// an UNKNOWN entry manageable instead of foreign (R2-R3-04). Anything else —
// including an id we own whose number, family or side differs — is foreign and
// latches the book.
func (b *trialBook) checkOrder(o demo.OpenOrder, algo, cancel bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncLocked(); err != nil {
		b.broken = true
		return errTrial
	}
	a, ok := b.owned[o.ClientOrderID]
	if !ok {
		if s, sub := b.submitted[o.ClientOrderID]; sub && b.active && o.OrderID > 0 &&
			s.Algo == algo && o.IsConditional() == algo && o.Symbol == market.ActiveSymbol() && s.Side == o.Side &&
			sameQty(s.Qty, o.OrigQty) {
			s.Kind = "ack"
			s.Number = o.OrderID
			if err := b.add(s); err != nil {
				return err
			}
			a, ok = b.owned[o.ClientOrderID]
		}
	}
	if !ok || !b.active || a.Number != o.OrderID || a.Algo != algo || o.IsConditional() != algo ||
		o.Symbol != market.ActiveSymbol() || a.Side != o.Side {
		if !b.foreign {
			_ = b.add(trialEvent{Kind: "foreign"})
		}
		return errTrial
	}
	if cancel {
		return b.addCheck(func() (trialEvent, bool) {
			// EXT-R4-01: the cancellation is a NEW mutation of its own, so the
			// one declared deadline is re-checked HERE, at the final admission
			// before the wire, for the standard and the conditional family
			// alike. The signed read that identified this order may legitimately
			// have been in flight across the boundary; that read being lawful
			// does not carry the cancellation with it. A cancellation is
			// close-out work, so it stays permitted inside the declared grace
			// and is refused once the grace has ended — with no emergency
			// exemption and no implicit extension of the approved authority.
			// The exact ownership and endpoint-family checks above are
			// unchanged, so this narrows what may be sent and never widens it.
			if b.windowLocked() == trialEnded {
				return trialEvent{}, false
			}
			if b.counts["wire"] >= 60 || b.foreign || b.inFlight() || b.counts["rate-halt"] != 0 {
				return trialEvent{}, false
			}
			return trialEvent{Kind: "cancel", ID: a.ID, Number: a.Number, Algo: algo}, true
		})
	}
	return nil
}

// absent records that a COMPLETE read of the order's own endpoint family proved
// an order of ours is gone. No wire attempt follows, so nothing is charged
// against the wire ceiling: a cancellation of an order already absent is
// settled, not retried (R2-R3-04).
func (b *trialBook) absent(id string, algo bool) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.addCheck(func() (trialEvent, bool) {
		if b.foreign {
			return trialEvent{}, false
		}
		e, ok := b.owned[id]
		if !ok {
			if e, ok = b.submitted[id]; !ok {
				return trialEvent{}, false
			}
		}
		if e.Algo != algo {
			return trialEvent{}, false
		}
		return trialEvent{Kind: "absent", ID: id, Algo: algo}, true
	})
}

// sameQty compares two exact decimal strings by value, so "0.0019" and
// "0.00190" are the same quantity.
func sameQty(a, b string) bool {
	x, err := ParseDec(a)
	if err != nil {
		return false
	}
	y, err := ParseDec(b)
	return err == nil && x.Float() == y.Float()
}

func (b *trialBook) position(p VenuePosition) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncLocked(); err != nil {
		b.broken = true
		return errTrial
	}
	if p.BaseQty > 0 && (!b.active || p.BaseQty > b.qty || sideWord(p.Side) != b.side) {
		if !b.foreign {
			_ = b.add(trialEvent{Kind: "foreign"})
		}
		return errTrial
	}
	return nil
}

// Called under the same cycle serialization as Step. /stop alone never exits.
func (b *trialBook) finish(ctx context.Context, r *Runtime) error {
	r.ctl.serial.Lock()
	defer r.ctl.serial.Unlock()
	e := r.eng
	e.Stop()
	if err := e.ExitPosition(ctx, "EXT-001 deterministic exit", r.sleep); err != nil {
		return err
	}
	e.cancelOrphanProtection(ctx)
	rec, err := e.Reconcile(ctx)
	if err != nil || !rec.FlatProven || rec.Position.BaseQty != 0 || len(rec.EntryOrders)+len(rec.Orphans)+len(rec.Protective) != 0 || e.exposure.State != SlotFree {
		return errTrial
	}
	// Do not hold the book mutex across counted SQL, which re-enters it.
	b.mu.Lock()
	unsafe := b.syncLocked() != nil || b.broken || b.foreign || b.inFlight() || b.counts["rate-halt"] != 0
	b.mu.Unlock()
	if unsafe {
		return errTrial
	}
	if db := r.run.db; db != nil && b.guard != nil && (b.phase == "long" || b.phase == "short" || b.phase == "recovery") {
		r.syncEpisode(ctx, e.Exposure(), r.now())
		if r.episode.Active {
			return errTrial
		}
		if id := e.Accounting().SessionID; id != "" {
			if err := db.CloseSession(ctx, id, r.now(), true, false); err != nil {
				return err
			}
		}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncLocked(); err != nil {
		b.broken = true
		return errTrial
	}
	if b.foreign || b.inFlight() || b.counts["rate-halt"] != 0 {
		return errTrial
	}
	if !b.active {
		// A proven-flat stage with nothing open is already closed out. After an
		// automatic termination the close-out runs again, and running it twice
		// must succeed rather than latch the book.
		return nil
	}
	return b.addCheck(func() (trialEvent, bool) {
		if b.foreign || !b.active || b.inFlight() || b.counts["rate-halt"] != 0 {
			return trialEvent{}, false
		}
		return trialEvent{Kind: "flat"}, true
	})
}

// preflightDue reports whether the preflight stage still owes a REAL paid call
// to a provider. Entry is deliberately impossible in this stage, so the call
// cannot be made from the entry path and is made before admission is consulted
// (R2-R3-02).
// preflightPass records the ONE distinct, persistent proof that a named
// provider completed a VALIDATED preflight call: the answer parsed under the
// strict schema, bound to the real request context, was produced under the
// declared framing, reported its usage, and was recorded by the accounting.
// The caller establishes those five properties; this method independently
// re-checks, against the book as it is on disk, that the paid call of exactly
// this provider happened in the preflight stage, that its usage is settled, and
// that no pass of this provider exists yet.
//
// The pass is a separate record, so it can never be inferred from spend: a
// charged call that failed validation leaves its cost in the book and no pass
// (EXT-R4-03). It is never removed and never reset, so neither a restart nor a
// second attempt can manufacture one.
func (b *trialBook) preflightPass(name string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if name != "gpt" && name != "claude" {
		return errTrial
	}
	// A pass is an admission prerequisite, not close-out work: it is never
	// recorded once the approved window has ended.
	if b.windowLocked() != trialOpen {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		// EXT-R5-02: the window is re-decided in the final predicate.
		if b.windowLocked() != trialOpen {
			return trialEvent{}, false
		}
		if b.phase != "preflight" || b.foreign || b.pending != "" ||
			b.counts[name] != 1 || b.counts["pass-"+name] != 0 {
			return trialEvent{}, false
		}
		settled := false
		for _, e := range b.history {
			if e.Kind == "usage" && e.ID == name {
				settled = true
			}
		}
		if !settled {
			return trialEvent{}, false
		}
		return trialEvent{Kind: "pass-" + name, ID: name}, true
	})
}

// pinEndpoint records, BEFORE the package changes a shared external object,
// the exact value that object had. The record is appended to the same fsynced
// chain as everything else, so the value the close-out must put back survives a
// restart and cannot be guessed, widened or chosen later (EXT-R4-04). The
// previous value may legitimately be empty — an application that had no
// interactions endpoint — which is why the pin is a record of its own rather
// than a nonempty string somewhere.
func (b *trialBook) pinEndpoint(previous string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(previous) > 2048 {
		return errTrial
	}
	return b.addCheck(func() (trialEvent, bool) {
		if b.windowLocked() != trialOpen {
			return trialEvent{}, false
		}
		for _, e := range b.history {
			if e.Kind == "endpoint-pin" {
				return trialEvent{}, false
			}
		}
		return trialEvent{Kind: "endpoint-pin", ID: previous}, true
	})
}

// endpointPin reports the pinned previous value of the shared object, if this
// package has recorded one.
func (b *trialBook) endpointPin() (string, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncLocked(); err != nil {
		return "", false
	}
	for _, e := range b.history {
		if e.Kind == "endpoint-pin" {
			return e.ID, true
		}
	}
	return "", false
}

// wireAttemptsFor reports how many outbound order attempts the book recorded
// for ONE exact identity. The record is written BEFORE the send, so zero here
// means the package never put this identity on the wire — the strongest
// evidence of absence this process can hold, and stronger than any exchange
// read (EXT-R4-02).
func (b *trialBook) wireAttemptsFor(clientOrderID string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if err := b.syncLocked(); err != nil {
		// An unreadable book is not evidence of absence.
		return 1
	}
	n := 0
	for _, e := range b.history {
		if e.ID == clientOrderID && (e.Kind == "entry" || e.Kind == "safety" || e.Kind == "cancel") {
			n++
		}
	}
	return n
}

// window reports the stage's position against the one declared deadline.
func (b *trialBook) window() trialWindow {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.windowLocked()
}

func (b *trialBook) preflightDue() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return !b.broken && b.phase == "preflight" && b.pending == "" && !b.active && !b.foreign &&
		b.now().Before(b.until) && (b.counts["gpt"] == 0 || b.counts["claude"] == 0)
}

// terminal reports whether the stage must now be closed out and the service
// ended: the package is closed, the approved window is over, or a family is
// within its declared close-out margin. It is checked by the loop, so the
// close-out happens while the budget to perform it still exists (R2-R3-05).
func (b *trialBook) terminal() (bool, string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	// The stop predicate decides on the CURRENT book, not on what this handle
	// happened to have seen: a sibling handle may have spent the budget since.
	// Replaying the shared record first is what makes the counters current, and
	// a book that cannot be read is uncertainty, which stops the stage.
	if err := b.syncLocked(); err != nil || b.broken {
		if b.guard != nil {
			return true, b.handover()
		}
		return true, "the package book could not be read, so the stage stops"
	}
	switch {
	case b.guard != nil && (b.counts["rate-halt"] > 0 || b.inFlight()):
		return true, b.handover()
	case b.guard != nil && b.slots(b.now()) >= 10:
		return true, "funding budget spent: bounded owned close-out only"
	case b.guard != nil && (b.late() || b.counts["rate-halt"] > 0 || b.wsInvalid || !b.wsMatched && !b.wsUntil.IsZero() && !b.now().Before(b.wsUntil) || b.phase == "ai" && !b.now().Before(b.aiEnd.Add(-15*time.Minute)) || b.counts["discord"] >= 96):
		return true, "attended close-out boundary"
	case b.phase == "closed":
		return true, "the package stage is closed"
	case !b.now().Before(b.until):
		return true, "the approved window ended"
	case b.counts["wire"] >= 48:
		return true, "the reserved wire capacity is spent"
	}
	for k, limit := range trialLimits {
		if b.counts[k] >= limit-trialCloseOutReserve(limit) {
			return true, "the " + k + " budget reached its close-out margin"
		}
	}
	return false, ""
}

// Attach before Prepare, before starting the stream or accepting interactions.
// Mechanical fixtures carry explicit fixture identity and zero billable usage.
// The stock serve path never constructs this harness.
func (b *trialBook) bind(p *DemoProcess) error {
	if p == nil || p.Runtime == nil || p.venue == nil || p.client == nil {
		return errTrial
	}
	r := p.Runtime
	if p.aux != nil {
		p.aux.mechanicalBudget(b, r.cfg)
	}
	if !p.client.IsLoopback() && r.cfg.ConfigVersion != trialVersion {
		return errTrial
	}
	if b.guard != nil {
		r.feed.guard = b
		b.bindDemo(p.client)
	}
	p.venue.trial = b
	r.ctl.trial = b
	// A venue READ supervises existing exposure and can open nothing, so it is
	// the one family allowed inside the declared close-out grace.
	p.client.BeforeRead = func(string) error { return b.reserveSafety("demo") }
	dial := p.Stream
	p.Stream = func(ctx context.Context) (BarStream, error) {
		if err := b.reserve("ws"); err != nil {
			return nil, err
		}
		stream, err := dial(ctx)
		if err == nil && b.guard != nil {
			ws, ok := stream.(*wsBarStream)
			if !ok {
				_ = stream.Close()
				return nil, errTrial
			}
			ws.conn.charge = b.frame
			b.mu.Lock()
			if b.wsUntil.IsZero() {
				b.wsUntil = b.now().Add(17 * time.Minute)
			}
			b.mu.Unlock()
		}
		return stream, err
	}
	switch b.phase {
	case "long", "short", "setup", "recovery":
		action := ActionNoTrade
		if b.phase == "long" {
			action = ActionLong
		} else if b.phase == "short" {
			action = ActionShort
		}
		fixture := func(label string) Adapter {
			return &FakeAdapter{AdapterName: "EXT-MECHANICAL-" + label,
				EntryScript:  []FakeReply{{Response: RawResponse{Action: string(action), UsageReported: true, Rationale: "mechanical rehearsal"}}},
				ManageScript: []FakeReply{{Response: RawResponse{Action: "HOLD", UsageReported: true, Rationale: "mechanical rehearsal"}}}}
		}
		r.run.proposer = fixture("A")
		r.run.checker = fixture("B")
	case "preflight", "ai":
		// Deferred for the whole of a restricted book; never bound to providers.
		if b.guard.restricted() {
			return errTrial
		}
		for _, a := range []Adapter{r.run.proposer, r.run.checker} {
			hp, ok := a.(*HTTPProvider)
			if !ok {
				return errTrial
			}
			hp.trial = b
			if b.guard != nil {
				hp.hc.Transport = safeTransport()
			}
			hp.MaxOutputTokens = 1200
			// The declared per-token ceiling is part of the framing the provider
			// path verifies, so a bound adapter can actually dispatch.
			hp.MaxUSDPerToken = 0.00001
		}
	default:
		return errTrial
	}
	return nil
}
