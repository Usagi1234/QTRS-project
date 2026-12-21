package mvp

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// --- the frame codec, over a loopback pipe --------------------------------

// serverFrame writes one UNMASKED server frame, as a server must.
func serverFrame(c net.Conn, fin bool, opcode byte, payload []byte) error {
	var head []byte
	b0 := opcode
	if fin {
		b0 |= 0x80
	}
	head = append(head, b0)
	n := len(payload)
	switch {
	case n < 126:
		head = append(head, byte(n))
	case n <= 0xffff:
		head = append(head, 126, byte(n>>8), byte(n))
	default:
		head = append(head, 127)
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(n))
		head = append(head, ext[:]...)
	}
	_, err := c.Write(append(head, payload...))
	return err
}

func TestWSCodecHandlesTextFragmentationPingAndClose(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ws := NewWSConnFromNetConn(client, PublicStreamHost)

	errCh := make(chan error, 1)
	go func() {
		// A whole text message.
		if err := serverFrame(server, true, 0x1, []byte(`{"a":1}`)); err != nil {
			errCh <- err
			return
		}
		// A ping the client must answer with the same payload.
		if err := serverFrame(server, true, 0x9, []byte("heartbeat")); err != nil {
			errCh <- err
			return
		}
		// A fragmented message.
		if err := serverFrame(server, false, 0x1, []byte(`{"b":`)); err != nil {
			errCh <- err
			return
		}
		if err := serverFrame(server, true, 0x0, []byte(`2}`)); err != nil {
			errCh <- err
			return
		}
		// And a close.
		if err := serverFrame(server, true, 0x8, []byte{0x03, 0xe8}); err != nil {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	// The ping answer arrives on the pipe while the client reads, so the pong
	// is drained concurrently by the reader below.
	pongs := make(chan []byte, 4)
	go func() {
		for {
			var h [2]byte
			if _, err := server.Read(h[:]); err != nil {
				close(pongs)
				return
			}
			n := int(h[1] & 0x7f)
			var mask [4]byte
			if h[1]&0x80 != 0 {
				if _, err := server.Read(mask[:]); err != nil {
					close(pongs)
					return
				}
			}
			body := make([]byte, n)
			if n > 0 {
				if _, err := server.Read(body); err != nil {
					close(pongs)
					return
				}
				for i := range body {
					body[i] ^= mask[i%4]
				}
			}
			if h[0]&0x0f == 0xA {
				pongs <- body
			}
		}
	}()

	first, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("first message: %v", err)
	}
	if string(first) != `{"a":1}` {
		t.Fatalf("first message %q", first)
	}
	// The pong is written from inside ReadMessage, so the next read is what
	// answers the ping and then returns the fragmented message.
	second, err := ws.ReadMessage()
	if err != nil {
		t.Fatalf("fragmented message: %v", err)
	}
	if string(second) != `{"b":2}` {
		t.Fatalf("the fragments must be reassembled, got %q", second)
	}
	select {
	case got := <-pongs:
		if string(got) != "heartbeat" {
			t.Fatalf("the pong must carry the ping's payload, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("the client must answer a ping with a pong")
	}
	if _, err := ws.ReadMessage(); !errors.Is(err, ErrWSClosed) {
		t.Fatalf("a close frame must report ErrWSClosed, got %v", err)
	}
	if err := <-errCh; err != nil {
		t.Fatalf("server side: %v", err)
	}
}

func TestWSRefusesAnUnapprovedStreamHostWithoutDialing(t *testing.T) {
	for _, host := range []string{"evil.example.com", "fapi.binance.com", "", "localhost"} {
		_, err := DialWS(context.Background(), host, "/ws/btcusdt@kline_15m")
		if !errors.Is(err, ErrWSHostNot) {
			t.Fatalf("host %q must be refused before any dial, got %v", host, err)
		}
	}
}

func TestWSRejectsAnUnknownOpcode(t *testing.T) {
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	ws := NewWSConnFromNetConn(client, PublicStreamHost)
	go func() { _ = serverFrame(server, true, 0x7, []byte("nope")) }()
	if _, err := ws.ReadMessage(); !errors.Is(err, ErrWSProtocol) {
		t.Fatalf("an unknown opcode must be a protocol violation, got %v", err)
	}
}

func TestKlineStreamPathIsLowerCased(t *testing.T) {
	if got := KlineStreamPath("XAUUSDT", "15m"); got != "/ws/xauusdt@kline_15m" {
		t.Fatalf("path %q", got)
	}
}

// --- the feed -------------------------------------------------------------

type fixtureREST struct {
	bars []Bar
	err  error
	n    int
}

func (f *fixtureREST) ClosedBars(context.Context, time.Time, time.Time) ([]Bar, error) {
	f.n++
	if f.err != nil {
		return nil, f.err
	}
	return f.bars, nil
}

func klinePayload(b Bar, interval string, final bool, combined bool) StreamMessage {
	row := fmt.Sprintf(
		`{"s":%q,"t":%d,"T":%d,"i":%q,"o":"%.2f","c":"%.2f","h":"%.2f","l":"%.2f","v":"%.2f","x":%t}`,
		b.Symbol, b.OpenTimeUTC.UnixMilli(), b.CloseTimeExclusive.UnixMilli()-1, interval,
		b.Open, b.Close, b.High, b.Low, b.Volume, final)
	if combined {
		return StreamMessage(fmt.Sprintf(`{"stream":"xauusdt@kline_15m","data":{"E":%d,"k":%s}}`,
			b.CloseTimeExclusive.UnixMilli(), row))
	}
	return StreamMessage(fmt.Sprintf(`{"E":%d,"k":%s}`, b.CloseTimeExclusive.UnixMilli(), row))
}

func newTestFeed(t *testing.T, rest RESTBars) (*Feed, *Config, time.Duration) {
	t.Helper()
	cfg := freshConfig(t)
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		t.Fatalf("timeframe: %v", err)
	}
	f, err := NewFeed(cfg, tf, rest, func() time.Time { return fixedNow })
	if err != nil {
		t.Fatalf("NewFeed: %v", err)
	}
	return f, cfg, tf
}

func TestTheFeedNeedsItsDependencies(t *testing.T) {
	cfg := freshConfig(t)
	if _, err := NewFeed(nil, time.Minute, &fixtureREST{}, nil); err == nil {
		t.Fatal("a feed without a policy must be refused")
	}
	if _, err := NewFeed(cfg, 0, &fixtureREST{}, nil); err == nil {
		t.Fatal("a feed without a timeframe must be refused")
	}
	if _, err := NewFeed(cfg, time.Minute, nil, nil); !errors.Is(err, ErrNoRESTSource) {
		t.Fatalf("a feed with no REST reconciliation source must be refused, got %v", err)
	}
}

func TestAnUnfinishedBarIsNeverADecisionInput(t *testing.T) {
	f, _, tf := newTestFeed(t, &fixtureREST{})
	bars := SyntheticBars(1, tf, fixedNow.Add(-tf), 100000, 10)
	accepted, err := f.Apply(klinePayload(bars[0], "15m", false, false))
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	if accepted {
		t.Fatal("an unfinished bar must be dropped")
	}
	if f.DroppedOpen != 1 || len(f.Bars()) != 0 {
		t.Fatalf("the drop must be counted: dropped=%d bars=%d", f.DroppedOpen, len(f.Bars()))
	}
}

func TestDuplicateAndOutOfOrderDeliveriesAreHandled(t *testing.T) {
	f, _, tf := newTestFeed(t, &fixtureREST{})
	bars := SyntheticBars(4, tf, fixedNow.Add(-tf), 100000, 10)

	// Deliver in reverse, then duplicate everything.
	for i := len(bars) - 1; i >= 0; i-- {
		if _, err := f.Apply(klinePayload(bars[i], "15m", true, i%2 == 0)); err != nil {
			t.Fatalf("Apply: %v", err)
		}
	}
	for _, b := range bars {
		accepted, err := f.Apply(klinePayload(b, "15m", true, false))
		if err != nil {
			t.Fatalf("Apply duplicate: %v", err)
		}
		if accepted {
			t.Fatal("a duplicate bar must never be accepted twice")
		}
	}
	got := f.Bars()
	if len(got) != len(bars) {
		t.Fatalf("the window must hold %d unique bars, holds %d", len(bars), len(got))
	}
	for i := 1; i < len(got); i++ {
		if !got[i-1].OpenTimeUTC.Before(got[i].OpenTimeUTC) {
			t.Fatalf("the window must be ordered by open time: %v", got)
		}
	}
	if f.DroppedDup != len(bars) {
		t.Fatalf("duplicates counted %d, want %d", f.DroppedDup, len(bars))
	}
	if f.Reordered == 0 {
		t.Fatal("the out-of-order arrivals must be counted")
	}
	// The venue sends an INCLUSIVE close time; the project models it exclusive.
	if !got[0].CloseTimeExclusive.Equal(bars[0].CloseTimeExclusive) {
		t.Fatalf("close exclusive %s, want %s", got[0].CloseTimeExclusive, bars[0].CloseTimeExclusive)
	}
}

func TestAForeignIntervalIsRefused(t *testing.T) {
	f, _, tf := newTestFeed(t, &fixtureREST{})
	bars := SyntheticBars(1, tf, fixedNow.Add(-tf), 100000, 10)
	if _, err := f.Apply(klinePayload(bars[0], "1m", true, false)); err == nil {
		t.Fatal("a bar from another interval must be refused")
	}
	if len(f.Bars()) != 0 {
		t.Fatal("nothing may enter the window")
	}
}

func TestAMalformedPayloadIsRefusedWithoutPanicking(t *testing.T) {
	f, _, _ := newTestFeed(t, &fixtureREST{})
	for _, msg := range []string{
		``, `not json`, `{}`,
		`{"k":{"t":0,"T":0,"i":"15m","o":"1","c":"1","h":"1","l":"1","v":"1","x":true}}`,
		`{"k":{"t":1,"T":2,"i":"15m","o":"abc","c":"1","h":"1","l":"1","v":"1","x":true}}`,
	} {
		if _, err := f.Apply(StreamMessage(msg)); err == nil {
			t.Fatalf("payload %q must be refused", msg)
		}
	}
	// A kline that carries no symbol cannot be bound to the configured market,
	// so it is refused rather than guessed at.
	if _, err := f.Apply(StreamMessage(`{"k":{}}`)); err == nil {
		t.Fatal("a kline with no symbol must be refused, not bound to the configured market")
	}
	// The HISTORICAL asset is not the configured one and is never a fallback:
	// a kline for it is refused on identity, before finality is even looked at.
	if _, err := f.Apply(StreamMessage(`{"k":{"s":"BTCUSDT","x":true}}`)); err == nil {
		t.Fatal("a kline for the historical asset must be refused, not accepted as this market")
	}
	// A kline for THIS market with no x flag is simply an unfinished bar:
	// dropped, not an error.
	accepted, err := f.Apply(StreamMessage(`{"k":{"s":"XAUUSDT"}}`))
	if err != nil || accepted {
		t.Fatalf("a bar with no finality flag is dropped as unfinished, got accepted=%t err=%v",
			accepted, err)
	}
	if len(f.Bars()) != 0 {
		t.Fatal("nothing may enter the window")
	}
}

func TestMissingBarsAreCountedAndFilledByReconciliation(t *testing.T) {
	cfg := freshConfig(t)
	tf, _ := TimeframeDuration(cfg.Feed.Timeframe)
	full := SyntheticBars(*cfg.Feed.WarmupBars, tf, fixedNow.Truncate(tf), 100000, 10)
	rest := &fixtureREST{bars: full}
	f, _, _ := newTestFeed(t, rest)

	// The stream delivers everything except four bars in the middle.
	for i, b := range full {
		if i >= 10 && i < 14 {
			continue
		}
		if _, err := f.Apply(klinePayload(b, "15m", true, false)); err != nil {
			t.Fatalf("Apply: %v", err)
		}
	}
	if f.MissingBars() != 4 {
		t.Fatalf("missing %d, want 4", f.MissingBars())
	}
	usable, why := f.Usable()
	if usable {
		t.Fatal("a window with more gaps than the policy allows is not usable for a decision")
	}
	if !strings.Contains(strings.Join(why, " "), "missing bars") {
		t.Fatalf("the reason must name the gaps: %v", why)
	}

	if err := f.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if f.MissingBars() != 0 {
		t.Fatalf("REST reconciliation must fill the gaps, %d remain", f.MissingBars())
	}
	if f.FilledByREST != 4 {
		t.Fatalf("filled by REST %d, want 4", f.FilledByREST)
	}
	if usable, why := f.Usable(); !usable {
		t.Fatalf("the reconciled window must be usable: %v", why)
	}
}

func TestReconciliationNeverAcceptsABarThatCannotBeClosedYet(t *testing.T) {
	cfg := freshConfig(t)
	tf, _ := TimeframeDuration(cfg.Feed.Timeframe)
	// One bar from the future, which no honest source should send.
	future := SyntheticBars(1, tf, fixedNow.Add(2*tf), 100000, 10)
	rest := &fixtureREST{bars: future}
	f, _, _ := newTestFeed(t, rest)
	if err := f.Reconcile(context.Background()); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if len(f.Bars()) != 0 {
		t.Fatalf("a bar that cannot be closed yet must be refused: %+v", f.Bars())
	}
}

func TestAFailedReconciliationIsReportedAndLeavesTheFeedUnusable(t *testing.T) {
	rest := &fixtureREST{err: errors.New("the venue is unreachable")}
	f, _, _ := newTestFeed(t, rest)
	if err := f.Reconcile(context.Background()); err == nil {
		t.Fatal("a failed reconciliation must be reported")
	}
	if len(f.Notes) == 0 {
		t.Fatal("the failure must be noted")
	}
	usable, why := f.Usable()
	if usable {
		t.Fatal("a never-reconciled window is not usable for a decision")
	}
	if !strings.Contains(strings.Join(why, " "), "never been reconciled") {
		t.Fatalf("the reason must say so: %v", why)
	}
}

// --- the reconnect loop ---------------------------------------------------

type fixtureStream struct {
	msgs []StreamMessage
	i    int
}

func (s *fixtureStream) Recv(context.Context) (StreamMessage, error) {
	if s.i >= len(s.msgs) {
		return nil, ErrWSClosed
	}
	m := s.msgs[s.i]
	s.i++
	return m, nil
}

func (s *fixtureStream) Close() error { return nil }

func TestTheRunLoopReconcilesFirstReconnectsAndBoundsItsBackoff(t *testing.T) {
	cfg := freshConfig(t)
	tf, _ := TimeframeDuration(cfg.Feed.Timeframe)
	full := SyntheticBars(*cfg.Feed.WarmupBars, tf, fixedNow.Truncate(tf), 100000, 10)
	rest := &fixtureREST{bars: full}
	f, _, _ := newTestFeed(t, rest)

	dials := 0
	dial := func(context.Context) (BarStream, error) {
		dials++
		switch dials {
		case 1:
			// A dial failure, which must be retried rather than fatal.
			return nil, errors.New("dial refused")
		case 2:
			return &fixtureStream{msgs: []StreamMessage{
				klinePayload(full[0], "15m", true, false),
				StreamMessage(`garbage`),
				klinePayload(full[1], "15m", true, true),
			}}, nil
		default:
			return &fixtureStream{}, nil
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	var waits []time.Duration
	sleep := func(context.Context, time.Duration) error { return nil }
	sleepRecording := func(c context.Context, d time.Duration) error {
		waits = append(waits, d)
		if len(waits) >= 6 {
			cancel()
			return context.Canceled
		}
		return sleep(c, d)
	}
	err := f.Run(ctx, dial, sleepRecording)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("the loop ends with the context, got %v", err)
	}
	if f.Reconciles == 0 {
		t.Fatal("the loop must reconcile BEFORE consuming the stream")
	}
	if f.Reconnects < 2 {
		t.Fatalf("both the failed dial and the closed stream are reconnects, got %d", f.Reconnects)
	}
	if f.Accepted == 0 {
		t.Fatal("the delivered closed bars must be accepted")
	}
	if len(f.Notes) == 0 {
		t.Fatal("the malformed payload must be noted and not fatal")
	}
	max := *cfg.Feed.MaxReconnectBackoff
	for _, w := range waits {
		if w > max {
			t.Fatalf("the backoff %s exceeds max_reconnect_backoff %s", w, max)
		}
	}
}

func TestARepeatedlyFailingDialBacksOffAndIsCapped(t *testing.T) {
	cfg := freshConfig(t)
	f, _, _ := newTestFeed(t, &fixtureREST{})
	dial := func(context.Context) (BarStream, error) { return nil, errors.New("still refused") }

	ctx, cancel := context.WithCancel(context.Background())
	var waits []time.Duration
	sleep := func(context.Context, time.Duration) error {
		if len(waits) >= 12 {
			cancel()
			return context.Canceled
		}
		return nil
	}
	record := func(c context.Context, d time.Duration) error {
		waits = append(waits, d)
		return sleep(c, d)
	}
	if err := f.Run(ctx, dial, record); !errors.Is(err, context.Canceled) {
		t.Fatalf("the loop ends with the context, got %v", err)
	}
	if len(waits) < 3 {
		t.Fatalf("too few attempts to judge the backoff: %v", waits)
	}
	if waits[1] <= waits[0] {
		t.Fatalf("a repeated dial failure must back off further: %v", waits)
	}
	max := *cfg.Feed.MaxReconnectBackoff
	for _, w := range waits {
		if w > max {
			t.Fatalf("the backoff %s exceeds max_reconnect_backoff %s", w, max)
		}
	}
	if last := waits[len(waits)-1]; last != max {
		t.Fatalf("the backoff must settle at the configured cap %s, got %s", max, last)
	}
}

func TestTheRunLoopNeedsADialer(t *testing.T) {
	f, _, _ := newTestFeed(t, &fixtureREST{})
	if err := f.Run(context.Background(), nil, nil); err == nil {
		t.Fatal("a run without a dialer must be refused")
	}
}

func TestAStaleFeedBlocksNewEntriesThroughTheGate(t *testing.T) {
	cfg, snap, exp, acc, pre, h := readyState(t)
	h.FeedUsable = false
	g := EvaluateGate(cfg, snap, exp, acc, pre, h, fixedNow)
	if g.NewEntryAllowed {
		t.Fatal("an unusable feed must block a new entry")
	}
	if !g.ExposureManagementAllowed {
		t.Fatal("an unusable feed must never block exposure management")
	}
}

func TestTheWindowStaysBounded(t *testing.T) {
	cfg := freshConfig(t)
	tf, _ := TimeframeDuration(cfg.Feed.Timeframe)
	f, _, _ := newTestFeed(t, &fixtureREST{})
	many := SyntheticBars(*cfg.Feed.WarmupBars*3, tf, fixedNow.Truncate(tf), 100000, 10)
	for _, b := range many {
		if _, err := f.Apply(klinePayload(b, "15m", true, false)); err != nil {
			t.Fatalf("Apply: %v", err)
		}
	}
	if n := len(f.Bars()); n > *cfg.Feed.WarmupBars+8 {
		t.Fatalf("the window must stay bounded at the warmup plus a margin, holds %d", n)
	}
	// And the newest bar is still there, which is the one a decision needs.
	got := f.Bars()
	if !got[len(got)-1].OpenTimeUTC.Equal(many[len(many)-1].OpenTimeUTC) {
		t.Fatal("the newest bar must be retained")
	}
}
