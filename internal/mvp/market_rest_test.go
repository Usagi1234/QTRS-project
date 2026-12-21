package mvp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"qtrs/internal/market"
)

// TESTS FOR THE PUBLIC MARKET ADAPTER AND THE STREAM DIALER.
//
// The adapter is driven by a fixture implementing PublicMarketSource, and the
// stream by an in-process pipe. No test here opens a network socket to any
// venue, and no credential is involved: the public plane needs none.

// fakePublic is a scripted PublicMarketSource.
type fakePublic struct {
	trades  []market.TradeCandle
	marks   []market.MarkCandle
	funding []market.FundingEvent
	oi      []market.OpenInterestObservation

	tradeErr, markErr, fundErr, oiErr error

	// Calls records the bounds the adapter asked for, so a test can prove the
	// window and the limit are actually bounded.
	LastLimit    int
	LastStartMs  int64
	LastEndMs    int64
	LastOIPeriod string
	Calls        int
}

func (f *fakePublic) TradeKlines(_ context.Context, _ market.Timeframe, startMs, endMs int64, limit int) (
	[]market.TradeCandle, error) {
	f.Calls++
	f.LastLimit, f.LastStartMs, f.LastEndMs = limit, startMs, endMs
	if f.tradeErr != nil {
		return nil, f.tradeErr
	}
	return f.trades, nil
}

func (f *fakePublic) MarkPriceKlines(_ context.Context, _ market.Timeframe, _, _ int64, _ int) (
	[]market.MarkCandle, error) {
	if f.markErr != nil {
		return nil, f.markErr
	}
	return f.marks, nil
}

func (f *fakePublic) FundingRates(_ context.Context, _, _ int64, _ int) ([]market.FundingEvent, error) {
	if f.fundErr != nil {
		return nil, f.fundErr
	}
	return f.funding, nil
}

func (f *fakePublic) OpenInterestHist(_ context.Context, period string, _, _ int64, _ int) (
	[]market.OpenInterestObservation, error) {
	f.LastOIPeriod = period
	if f.oiErr != nil {
		return nil, f.oiErr
	}
	return f.oi, nil
}

func mdec(t *testing.T, s string) market.Dec {
	t.Helper()
	d, err := market.ParseDec(s)
	if err != nil {
		t.Fatalf("parsing the fixture decimal %q failed: %v", s, err)
	}
	return d
}

func fakeCandle(t *testing.T, open time.Time, tf time.Duration, o, h, l, c, v string, final bool) market.TradeCandle {
	t.Helper()
	return market.TradeCandle{
		Series:             market.SeriesIdentity{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType(), Timeframe: "15m"},
		OpenTime:           open.UTC(),
		CloseTimeExclusive: open.Add(tf).UTC(),
		Open:               mdec(t, o), High: mdec(t, h), Low: mdec(t, l), Close: mdec(t, c),
		BaseVolume: mdec(t, v),
		IsFinal:    final,
	}
}

func TestThePublicAdapterIsPinnedToTheOneApprovedMarket(t *testing.T) {
	src := &fakePublic{}
	if _, err := NewPublicBars(nil, "XAUUSDT", "15m", nil); !errors.Is(err, ErrNoRESTSource) {
		t.Fatalf("an adapter was built with no source: %v", err)
	}
	// BTCUSDT is in the list on purpose: it is the HISTORICAL asset, it is
	// readable only as stored rows, and it is never an active fallback.
	for _, sym := range []string{"ETHUSDT", "", "BTCUSD", "BTCUSDT"} {
		if _, err := NewPublicBars(src, sym, "15m", nil); err == nil {
			t.Fatalf("the adapter accepted the market %q", sym)
		}
	}
	if _, err := NewPublicBars(src, "XAUUSDT", "7m", nil); err == nil {
		t.Fatal("the adapter accepted an unsupported timeframe")
	}
	// Lower case is the same market, not a different one.
	if _, err := NewPublicBars(src, "xauusdt", "15m", nil); err != nil {
		t.Fatalf("the adapter refused the approved market in lower case: %v", err)
	}
}

func TestThePublicAdapterDropsTheFormingBarAndRefusesInvalidOnes(t *testing.T) {
	tf := 15 * time.Minute
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	src := &fakePublic{trades: []market.TradeCandle{
		// Three good closed bars.
		fakeCandle(t, now.Add(-4*tf), tf, "100", "110", "90", "105", "5", true),
		fakeCandle(t, now.Add(-3*tf), tf, "105", "115", "95", "110", "6", true),
		fakeCandle(t, now.Add(-2*tf), tf, "110", "120", "100", "115", "7", true),
		// The forming bar: never a decision input.
		fakeCandle(t, now.Add(-1*tf), tf, "115", "125", "105", "120", "8", false),
	}}
	bars := func() *PublicBars {
		p, err := NewPublicBars(src, "XAUUSDT", "15m", func() time.Time { return now })
		if err != nil {
			t.Fatalf("building the adapter failed: %v", err)
		}
		return p
	}

	p := bars()
	got, err := p.ClosedBars(context.Background(), now.Add(-5*tf), now)
	if err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	if len(got) != 3 {
		t.Fatalf("the forming bar was not dropped: %d bars", len(got))
	}
	for _, b := range got {
		if b.Symbol != "XAUUSDT" {
			t.Fatalf("a bar carries the symbol %q", b.Symbol)
		}
		if b.Source != "public-production-rest" {
			t.Fatalf("a bar does not name its plane: %q", b.Source)
		}
	}
	if p.Rejected != 0 {
		t.Fatalf("a valid window reported %d rejections: %v", p.Rejected, p.Notes)
	}
	// The limit is bounded, and the window is the one that was asked for.
	if src.LastLimit <= 0 || src.LastLimit > p.MaxBarsPerCall {
		t.Fatalf("the request limit %d is not bounded by %d", src.LastLimit, p.MaxBarsPerCall)
	}
	if src.LastStartMs != now.Add(-5*tf).UnixMilli() || src.LastEndMs != now.UnixMilli() {
		t.Fatalf("the adapter asked for a different window: %d..%d", src.LastStartMs, src.LastEndMs)
	}

	// A wide window must still be capped.
	p = bars()
	if _, err := p.ClosedBars(context.Background(), now.Add(-10000*tf), now); err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	if src.LastLimit != p.MaxBarsPerCall {
		t.Fatalf("a wide window asked for %d bars", src.LastLimit)
	}

	// An inverted window is refused rather than silently swapped.
	p = bars()
	if _, err := p.ClosedBars(context.Background(), now, now.Add(-tf)); !errors.Is(err,
		ErrInvalidMarketData) {
		t.Fatalf("an inverted window produced %v", err)
	}

	// Bars the venue returns that cannot be trusted are COUNTED and dropped,
	// never repaired.
	bad := []market.TradeCandle{
		// High below the open.
		fakeCandle(t, now.Add(-3*tf), tf, "105", "100", "95", "99", "1", true),
		// Not aligned to the timeframe grid.
		fakeCandle(t, now.Add(-2*tf).Add(time.Minute), tf, "100", "110", "90", "105", "1", true),
		// Dated in the future.
		fakeCandle(t, now.Add(4*tf), tf, "100", "110", "90", "105", "1", true),
		// Zero price.
		fakeCandle(t, now.Add(-4*tf), tf, "0", "110", "0", "105", "1", true),
	}
	src2 := &fakePublic{trades: bad}
	p2, err := NewPublicBars(src2, "XAUUSDT", "15m", func() time.Time { return now })
	if err != nil {
		t.Fatalf("building the adapter failed: %v", err)
	}
	got, err = p2.ClosedBars(context.Background(), now.Add(-5*tf), now.Add(5*tf))
	if err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("%d unusable bars were accepted", len(got))
	}
	if p2.Rejected != len(bad) {
		t.Fatalf("rejected=%d of %d, notes=%v", p2.Rejected, len(bad), p2.Notes)
	}
	if len(p2.Notes) == 0 {
		t.Fatal("the rejections were not explained")
	}

	// A foreign symbol from the venue is refused: a bar for another market must
	// never enter this window.
	foreign := fakeCandle(t, now.Add(-2*tf), tf, "100", "110", "90", "105", "1", true)
	foreign.Series.Symbol = "ETHUSDT"
	src3 := &fakePublic{trades: []market.TradeCandle{foreign}}
	p3, err := NewPublicBars(src3, "XAUUSDT", "15m", func() time.Time { return now })
	if err != nil {
		t.Fatalf("building the adapter failed: %v", err)
	}
	got, err = p3.ClosedBars(context.Background(), now.Add(-5*tf), now)
	if err != nil {
		t.Fatalf("the read failed: %v", err)
	}
	if len(got) != 0 || p3.Rejected != 1 {
		t.Fatalf("a foreign-market bar was accepted: %d bars, %d rejected", len(got), p3.Rejected)
	}
}

func TestAFailedPublicReadIsAnErrorNotAnEmptyWindow(t *testing.T) {
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	src := &fakePublic{tradeErr: errors.New("upstream 503")}
	p, err := NewPublicBars(src, "XAUUSDT", "15m", func() time.Time { return now })
	if err != nil {
		t.Fatalf("building the adapter failed: %v", err)
	}
	got, err := p.ClosedBars(context.Background(), now.Add(-time.Hour), now)
	if err == nil {
		t.Fatal("a failed read must not be reported as an empty window")
	}
	if len(got) != 0 {
		t.Fatalf("a failed read returned %d bars", len(got))
	}
	if !strings.Contains(err.Error(), "503") {
		t.Fatalf("the cause was discarded: %v", err)
	}
}

func TestTheObservationsCarryRealValuesTimesAndSourcesOrSayTheyAreAbsent(t *testing.T) {
	tf := 15 * time.Minute
	now := time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)
	oiBase := mdec(t, "81234.5")
	src := &fakePublic{
		marks: []market.MarkCandle{
			{Series: market.SeriesIdentity{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType()}, OpenTime: now.Add(-2 * tf), CloseTimeExclusive: now.Add(-tf), Close: mdec(t, "100500.4"),
				IsFinal: true},
			// The forming mark candle must not be used.
			{Series: market.SeriesIdentity{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType()}, OpenTime: now.Add(-tf), CloseTimeExclusive: now, Close: mdec(t, "999999"), IsFinal: false},
		},
		funding: []market.FundingEvent{
			{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType(), FundingTime: now.Add(-6 * time.Hour), FundingRate: mdec(t, "0.0001")},
			{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType(), FundingTime: now.Add(-2 * time.Hour), FundingRate: mdec(t, "0.00012")},
		},
		oi: []market.OpenInterestObservation{
			{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType(), Period: "5m", ObservedEventAt: now.Add(-10 * time.Minute), OpenInterestBase: &oiBase},
		},
	}
	p, err := NewPublicBars(src, "XAUUSDT", "15m", func() time.Time { return now })
	if err != nil {
		t.Fatalf("building the adapter failed: %v", err)
	}
	mark, funding, oi := p.Observations(context.Background())

	if !mark.Present || mark.Value != 100500.4 {
		t.Fatalf("mark: %+v", mark)
	}
	if !mark.AsOfUTC.Equal(now.Add(-tf)) {
		t.Fatalf("the mark observation carries the wrong time: %s", mark.AsOfUTC)
	}
	age, known := mark.Age(now)
	if mark.Source == "" || !known || age != tf {
		t.Fatalf("mark source=%q age=%s known=%t", mark.Source, age, known)
	}
	// The LATEST funding event is the one that matters.
	if !funding.Present || funding.Value != 0.00012 {
		t.Fatalf("funding: %+v", funding)
	}
	if !oi.Present || oi.Value != 81234.5 {
		t.Fatalf("open interest: %+v", oi)
	}
	if !strings.Contains(oi.Source, "5m") {
		t.Fatalf("the open-interest source must name its period: %q", oi.Source)
	}
	if src.LastOIPeriod != p.OpenInterestPeriod {
		t.Fatalf("the adapter asked for the period %q", src.LastOIPeriod)
	}

	// Absence is reported as absence, with a reason — never as zero.
	empty := &fakePublic{
		markErr: errors.New("mark read failed"),
		fundErr: errors.New("funding read failed"),
		oiErr:   errors.New("open-interest read failed"),
	}
	q, err := NewPublicBars(empty, "XAUUSDT", "15m", func() time.Time { return now })
	if err != nil {
		t.Fatalf("building the adapter failed: %v", err)
	}
	mark, funding, oi = q.Observations(context.Background())
	for name, o := range map[string]MarketObservation{"mark": mark, "funding": funding, "open interest": oi} {
		if o.Present {
			t.Fatalf("%s was reported present after a failed read", name)
		}
		if o.Value != 0 {
			t.Fatalf("%s invented the value %v", name, o.Value)
		}
		if o.Missing == "" {
			t.Fatalf("%s does not say why it is absent", name)
		}
		// An absent observation is not an INVALID one: Validate only refuses a
		// present-but-unusable value. What must never happen is for an absent
		// value to be reported with a knowable age.
		if err := o.Validate(name, now); err != nil {
			t.Fatalf("an absent %s was reported as invalid rather than absent: %v", name, err)
		}
		if _, known := o.Age(now); known {
			t.Fatalf("an absent %s reported a knowable age", name)
		}
	}

	// A venue that returns only non-final or unusable rows is also absence.
	partial := &fakePublic{
		marks: []market.MarkCandle{{CloseTimeExclusive: now, Close: mdec(t, "1"), IsFinal: false}},
		oi:    []market.OpenInterestObservation{{Symbol: market.ActiveSymbol(), ContractType: market.ActiveContractType(), Period: "5m", ObservedEventAt: now}},
	}
	r, err := NewPublicBars(partial, "XAUUSDT", "15m", func() time.Time { return now })
	if err != nil {
		t.Fatalf("building the adapter failed: %v", err)
	}
	mark, funding, oi = r.Observations(context.Background())
	if mark.Present || funding.Present || oi.Present {
		t.Fatalf("unusable rows were reported as observations: %+v %+v %+v", mark, funding, oi)
	}
}

func TestTheProductionStreamDialerIsPinnedAndValidated(t *testing.T) {
	if _, err := NewKlineStreamDialer("", "15m", time.Second); err == nil {
		t.Fatal("a dialer was built with no symbol")
	}
	if _, err := NewKlineStreamDialer("XAUUSDT", "", time.Second); err == nil {
		t.Fatal("a dialer was built with no interval")
	}
	// The path is derived, not configurable.
	if got := KlineStreamPath("XAUUSDT", "15m"); !strings.Contains(got, "xauusdt@kline_15m") {
		t.Fatalf("the stream path is wrong: %s", got)
	}
	if _, err := NewKlineStreamDialer("XAUUSDT", "15m", 0); err != nil {
		t.Fatalf("a dialer with a defaulted timeout was refused: %v", err)
	}
	// DialWS refuses any host that is not one of the two approved stream hosts,
	// which is what keeps the dialer from being aimed elsewhere.
	if _, err := DialWS(context.Background(), "example.com", "/ws"); err == nil {
		t.Fatal("DialWS accepted an unapproved host")
	}
}

func TestTheLoopbackStreamDialerDeliversFramesToTheFeedContract(t *testing.T) {
	var stream BarStream
	client, server := net.Pipe()
	// Cleanups run last-registered first. The stream's own Close writes a close
	// FRAME, and a net.Pipe write blocks until someone reads it, so the pipe
	// must be torn down before the stream is closed.
	t.Cleanup(func() { _ = stream.Close() })
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })

	dial := NewPipeStreamDialer(func(context.Context) (net.Conn, error) { return client, nil },
		2*time.Second)
	var err error
	stream, err = dial(context.Background())
	if err != nil {
		t.Fatalf("the loopback dial failed: %v", err)
	}

	go func() {
		_ = serverFrame(server, true, 0x1, []byte(`{"k":{"s":"XAUUSDT","x":true}}`))
		_ = serverFrame(server, true, 0x8, []byte{0x03, 0xe8})
	}()

	msg, err := stream.Recv(context.Background())
	if err != nil {
		t.Fatalf("the first receive failed: %v", err)
	}
	if !strings.Contains(string(msg), `"XAUUSDT"`) {
		t.Fatalf("the payload was not delivered intact: %s", msg)
	}
	// A closed stream is reported as ErrWSClosed, which the feed treats as a
	// reconnect trigger rather than a fault.
	if _, err := stream.Recv(context.Background()); !errors.Is(err, ErrWSClosed) {
		t.Fatalf("a closed stream produced %v", err)
	}
}

func TestAStreamReadRespectsItsDeadlineAndTheContext(t *testing.T) {
	var stream BarStream
	client, server := net.Pipe()
	t.Cleanup(func() { _ = stream.Close() })
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })

	dial := NewPipeStreamDialer(func(context.Context) (net.Conn, error) { return client, nil },
		50*time.Millisecond)
	var err error
	stream, err = dial(context.Background())
	if err != nil {
		t.Fatalf("the loopback dial failed: %v", err)
	}

	// Nothing is ever written: a silent stream must time out rather than block
	// the decision loop forever.
	start := time.Now()
	if _, err := stream.Recv(context.Background()); err == nil {
		t.Fatal("a silent stream returned a message")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the read waited %s despite its deadline", elapsed)
	}

	// An already-cancelled context is refused before any read.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := stream.Recv(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled context produced %v", err)
	}
}

func TestADialFailureIsReportedNotSwallowed(t *testing.T) {
	want := fmt.Errorf("the pipe is not available")
	dial := NewPipeStreamDialer(func(context.Context) (net.Conn, error) { return nil, want },
		time.Second)
	if _, err := dial(context.Background()); !errors.Is(err, want) {
		t.Fatalf("a failed dial produced %v", err)
	}
}
