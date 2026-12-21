package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The closed-candle feed.
//
// It is a prerequisite for Automated Demo Trading, and it has one job: hand the
// decision path a bounded window of CLOSED bars that is known to be complete,
// or say plainly that it is not.
//
// Four stream realities are handled explicitly, because each one has produced
// a wrong decision in a real system:
//
//   - an unfinished bar is DROPPED, never used;
//   - a DUPLICATE bar changes nothing;
//   - an OUT-OF-ORDER bar is placed by its open time, not appended;
//   - a MISSING bar is counted, and REST reconciliation fills it or the feed
//     declares itself unusable.

// Feed errors.
var (
	ErrFeedUnusable = errors.New("mvp: the feed is not usable for decisions")
	ErrNoRESTSource = errors.New("mvp: a REST reconciliation source is required")
)

// RESTBars fetches closed bars for a window. The public production REST
// collector implements this; a fixture implements it in tests.
type RESTBars interface {
	ClosedBars(ctx context.Context, from, to time.Time) ([]Bar, error)
}

// StreamMessage is one raw stream payload.
type StreamMessage []byte

// BarStream delivers raw stream payloads. A real connection and a fixture both
// implement it, so the feed logic is tested without a network.
type BarStream interface {
	// Recv returns the next payload. It returns ErrWSClosed when the stream
	// ended, which the feed treats as a reconnect trigger rather than a fault.
	Recv(ctx context.Context) (StreamMessage, error)
	Close() error
}

// StreamDialer opens a stream. The feed calls it again on every reconnect.
type StreamDialer func(ctx context.Context) (BarStream, error)

// Feed keeps the bounded closed-bar window.
type Feed struct {
	guard  *trialBook
	online bool
	mu     sync.Mutex
	cfg    *Config
	tf     time.Duration
	rest   RESTBars
	now    func() time.Time

	bars     []Bar
	capacity int

	// Counters make the feed's own honesty auditable.
	Accepted      int
	DroppedOpen   int
	DroppedDup    int
	Reordered     int
	Reconnects    int
	Reconciles    int
	FilledByREST  int
	RESTRejected  int
	LastEventUTC  time.Time
	LastReconcile time.Time
	Notes         []string
}

// NewFeed builds the feed. The window capacity is the configured warmup plus a
// small margin, so the window stays bounded: there is no 90-day requirement.
func NewFeed(cfg *Config, tf time.Duration, rest RESTBars, now func() time.Time) (*Feed, error) {
	if cfg == nil {
		return nil, fmt.Errorf("%w: the feed needs the runtime policy", ErrConfigInvalid)
	}
	if tf <= 0 {
		return nil, errors.New("mvp: the feed needs a positive timeframe duration")
	}
	if rest == nil {
		return nil, ErrNoRESTSource
	}
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}
	cap := *cfg.Feed.WarmupBars + 8
	if cap < MinWarmupBars+8 {
		cap = MinWarmupBars + 8
	}
	return &Feed{cfg: cfg, tf: tf, rest: rest, now: now, capacity: cap}, nil
}

// Bars returns the current closed-bar window, oldest first.
func (f *Feed) Bars() []Bar {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Bar, len(f.bars))
	copy(out, f.bars)
	return out
}

// klineEvent is the venue's kline payload, in both plain and combined form.
type klineEvent struct {
	Stream string `json:"stream"`
	Data   *struct {
		EventTime int64    `json:"E"`
		Symbol    string   `json:"s"`
		Kline     klineRow `json:"k"`
	} `json:"data"`
	EventTime int64     `json:"E"`
	Symbol    string    `json:"s"`
	Kline     *klineRow `json:"k"`
}

type klineRow struct {
	// Symbol is mandatory. A payload with no symbol cannot be proven to belong
	// to the configured market, and the feed refuses it rather than assume.
	Symbol    string `json:"s"`
	StartTime int64  `json:"t"`
	CloseTime int64  `json:"T"`
	Interval  string `json:"i"`
	Open      string `json:"o"`
	Close     string `json:"c"`
	High      string `json:"h"`
	Low       string `json:"l"`
	Volume    string `json:"v"`
	Final     bool   `json:"x"`
}

// Apply consumes one stream payload.
//
// It returns true when a NEW closed bar was accepted. An unfinished bar, a
// duplicate or a foreign interval returns false, and the reason is counted.
func (f *Feed) Apply(msg StreamMessage) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var ev klineEvent
	if err := json.Unmarshal(msg, &ev); err != nil {
		return false, fmt.Errorf("mvp: stream payload is not a kline event")
	}
	row := ev.Kline
	eventTime := ev.EventTime
	outerSymbol := ev.Symbol
	if ev.Data != nil {
		row = &ev.Data.Kline
		eventTime = ev.Data.EventTime
		outerSymbol = ev.Data.Symbol
	}
	if row == nil {
		return false, fmt.Errorf("mvp: stream payload carries no kline")
	}
	if (ev.Stream != "" && ev.Stream != strings.ToLower(f.cfg.Account.Symbol)+"@kline_"+f.cfg.Feed.Timeframe) || (outerSymbol != "" && outerSymbol != f.cfg.Account.Symbol) || (ev.Symbol != "" && ev.Symbol != f.cfg.Account.Symbol) {
		return false, ErrInvalidMarketData
	}
	if row.Symbol == "" {
		row.Symbol = outerSymbol
	}
	if eventTime > 0 {
		f.LastEventUTC = time.UnixMilli(eventTime).UTC()
	}
	// The market binding is checked FIRST. A payload for another symbol is not a
	// dropped bar, it is a wrong source: if it were merged, this market's
	// indicators would be computed from another market's prices.
	if row.Symbol == "" {
		return false, fmt.Errorf("%w: stream payload carries no symbol, so it cannot be bound to %s",
			ErrInvalidMarketData, f.cfg.Account.Symbol)
	}
	if !strings.EqualFold(row.Symbol, f.cfg.Account.Symbol) {
		return false, fmt.Errorf("%w: stream payload is for %s, not the configured %s",
			ErrInvalidMarketData, row.Symbol, f.cfg.Account.Symbol)
	}
	if row.Interval != "" && row.Interval != f.cfg.Feed.Timeframe {
		return false, fmt.Errorf("mvp: stream interval %q is not the configured %q",
			row.Interval, f.cfg.Feed.Timeframe)
	}
	// An unfinished bar is never a decision input.
	if !row.Final {
		f.DroppedOpen++
		return false, nil
	}
	bar, err := barFromRow(*row)
	if err != nil {
		return false, err
	}
	// The venue claiming x=true is not proof that the payload describes one whole
	// finalized bar of this timeframe. Validate the bar itself before it can
	// reach an indicator.
	if err := ValidateBar(bar, f.cfg.Account.Symbol, f.tf, f.now().UTC()); err != nil {
		return false, err
	}
	return f.insert(bar), nil
}

func barFromRow(r klineRow) (Bar, error) {
	num := func(s string) (float64, error) { return strconv.ParseFloat(s, 64) }
	o, err1 := num(r.Open)
	h, err2 := num(r.High)
	l, err3 := num(r.Low)
	c, err4 := num(r.Close)
	v, err5 := num(r.Volume)
	if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil {
		return Bar{}, fmt.Errorf("mvp: kline carries an unparseable number")
	}
	if r.StartTime <= 0 || r.CloseTime <= r.StartTime {
		return Bar{}, fmt.Errorf("mvp: kline carries an unusable time range")
	}
	return Bar{
		Symbol:      r.Symbol,
		Source:      "public-stream",
		OpenTimeUTC: time.UnixMilli(r.StartTime).UTC(),
		// The venue's close time is the last millisecond of the bar; the
		// project models the close as EXCLUSIVE everywhere.
		CloseTimeExclusive: time.UnixMilli(r.CloseTime + 1).UTC(),
		Open:               o, High: h, Low: l, Close: c, Volume: v,
	}, nil
}

// insert places a bar by its open time and reports whether it was new.
func (f *Feed) insert(b Bar) bool {
	for _, have := range f.bars {
		if have.OpenTimeUTC.Equal(b.OpenTimeUTC) {
			f.DroppedDup++
			return false
		}
	}
	if n := len(f.bars); n > 0 && b.OpenTimeUTC.Before(f.bars[n-1].OpenTimeUTC) {
		f.Reordered++
	}
	f.bars = append(f.bars, b)
	sort.SliceStable(f.bars, func(i, j int) bool {
		return f.bars[i].OpenTimeUTC.Before(f.bars[j].OpenTimeUTC)
	})
	if len(f.bars) > f.capacity {
		f.bars = f.bars[len(f.bars)-f.capacity:]
	}
	f.Accepted++
	return true
}

// MissingBars counts the gaps inside the current window.
func (f *Feed) MissingBars() int { return countMissingBars(f.bars, f.tf) }

// Reconcile fills the window from REST, which is what makes a stream gap or a
// reconnect recoverable instead of silent.
func (f *Feed) Reconcile(ctx context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Reconciles++
	want := *f.cfg.Feed.WarmupBars
	if want < MinWarmupBars {
		want = MinWarmupBars
	}
	to := f.now().UTC().Truncate(f.tf)
	from := to.Add(-time.Duration(want+2) * f.tf)
	bars, err := f.rest.ClosedBars(ctx, from, to)
	if err != nil {
		f.Notes = append(f.Notes, "REST reconciliation failed; the window may be incomplete")
		return fmt.Errorf("mvp: REST reconciliation failed: %w", err)
	}
	added := 0
	rejected := 0
	for _, b := range bars {
		// REST is a second source, not a trusted one. It passes exactly the same
		// validation as the stream, which also covers the "cannot be closed yet"
		// case: a bar whose close is in the future is refused.
		if verr := ValidateBar(b, f.cfg.Account.Symbol, f.tf, f.now().UTC()); verr != nil {
			rejected++
			continue
		}
		if f.insert(b) {
			added++
		}
	}
	if rejected > 0 {
		f.RESTRejected += rejected
		f.Notes = append(f.Notes, fmt.Sprintf(
			"REST reconciliation returned %d bar(s) that failed validation and were refused", rejected))
	}
	f.FilledByREST += added
	f.LastReconcile = f.now().UTC()
	return nil
}

// Run consumes the stream until the context ends, reconnecting with bounded
// backoff and reconciling against REST on every reconnect and on the
// configured interval.
//
// A reconnect is NORMAL, not an error: the venue closes a connection by design,
// so the loop treats a closed stream as a scheduled event.
func (f *Feed) Run(ctx context.Context, dial StreamDialer,
	sleep func(context.Context, time.Duration) error) error {
	if dial == nil {
		return errors.New("mvp: the feed needs a stream dialer")
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	backoff := 500 * time.Millisecond
	maxBackoff := *f.cfg.Feed.MaxReconnectBackoff
	defer func() { f.mu.Lock(); f.online = false; f.mu.Unlock() }()
	nextReconcile := f.now().UTC()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Reconcile BEFORE consuming, so the first decision never runs on a
		// window the stream alone assembled.
		if !f.now().UTC().Before(nextReconcile) {
			_ = f.Reconcile(ctx)
			nextReconcile = f.now().UTC().Add(*f.cfg.Feed.ReconcileInterval)
		}
		stream, err := dial(ctx)
		if err != nil {
			f.Reconnects++
			// A dial that failed BECAUSE the context ended is not a reconnect
			// to schedule: shutdown has begun, so no further backoff and no
			// further reconciliation read is started (EXT-R3-01/EXT-R3-03).
			if cerr := ctx.Err(); cerr != nil {
				return cerr
			}
			if serr := sleep(ctx, backoff); serr != nil {
				return serr
			}
			backoff = nextBackoff(backoff, maxBackoff)
			continue
		}
		f.mu.Lock()
		f.online = true
		f.mu.Unlock()
		backoff = 500 * time.Millisecond
		for {
			if err := ctx.Err(); err != nil {
				_ = stream.Close()
				return err
			}
			msg, rerr := stream.Recv(ctx)
			if rerr != nil {
				f.mu.Lock()
				f.online = false
				f.mu.Unlock()
				_ = stream.Close()
				f.Reconnects++
				// A stream that ended BECAUSE the context ended is a shutdown,
				// not a gap to repair: nothing is read or slept for afterwards
				// (EXT-R3-01/EXT-R3-03).
				if cerr := ctx.Err(); cerr != nil {
					return cerr
				}
				// A closed stream is expected; reconcile what the gap cost.
				_ = f.Reconcile(ctx)
				nextReconcile = f.now().UTC().Add(*f.cfg.Feed.ReconcileInterval)
				if serr := sleep(ctx, backoff); serr != nil {
					return serr
				}
				backoff = nextBackoff(backoff, maxBackoff)
				break
			}
			_, aerr := f.Apply(msg)
			if f.guard != nil {
				if aerr != nil {
					f.guard.rejectWS()
				} else {
					f.verifyStream(ctx, msg)
				}
			}
			if aerr != nil {
				// A malformed payload is dropped and noted, never fatal.
				f.mu.Lock()
				f.Notes = append(f.Notes, "dropped one unusable stream payload")
				f.mu.Unlock()
			}
			if !f.now().UTC().Before(nextReconcile) {
				_ = f.Reconcile(ctx)
				nextReconcile = f.now().UTC().Add(*f.cfg.Feed.ReconcileInterval)
			}
		}
	}
}

func nextBackoff(cur, max time.Duration) time.Duration {
	next := cur * 2
	if next > max {
		return max
	}
	return next
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Usable reports whether the window may drive a NEW entry decision, and why
// not when it may not. It never comments on exposure management, which is
// never gated on the feed.
func (f *Feed) Usable() (bool, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var why []string
	want := *f.cfg.Feed.WarmupBars
	if want < MinWarmupBars {
		want = MinWarmupBars
	}
	if len(f.bars) < want {
		why = append(why, fmt.Sprintf("the window holds %d closed bars, %d required", len(f.bars), want))
	}
	if m := countMissingBars(f.bars, f.tf); m > *f.cfg.Feed.MaxMissingBars {
		why = append(why, fmt.Sprintf("%d missing bars exceed the configured maximum of %d", m,
			*f.cfg.Feed.MaxMissingBars))
	}
	if f.LastReconcile.IsZero() {
		why = append(why, "the window has never been reconciled against REST")
	}
	return len(why) == 0, why
}

func (b *trialBook) rejectWS() { b.mu.Lock(); b.wsInvalid = true; b.mu.Unlock() }
func (f *Feed) verifyStream(ctx context.Context, msg StreamMessage) {
	b := f.guard
	var ev klineEvent
	if json.Unmarshal(msg, &ev) != nil {
		b.rejectWS()
		return
	}
	row := ev.Kline
	if ev.Data != nil {
		row = &ev.Data.Kline
	}
	if row == nil || row.Interval != "15m" || row.Symbol != "XAUUSDT" {
		b.rejectWS()
		return
	}
	if !row.Final {
		return
	}
	bar, err := barFromRow(*row)
	if err != nil || ValidateBar(bar, "XAUUSDT", f.tf, f.now().UTC()) != nil {
		b.rejectWS()
		return
	}
	bars, err := f.rest.ClosedBars(ctx, bar.OpenTimeUTC, bar.CloseTimeExclusive)
	b.mu.Lock()
	defer b.mu.Unlock()
	if err != nil || len(bars) != 1 || (!b.wsMatched && !b.now().Before(b.wsUntil)) {
		b.wsInvalid = true
		return
	}
	rest := bars[0]
	rest.Source = bar.Source
	if rest != bar {
		b.wsInvalid = true
		return
	}
	b.wsMatched = true
}
