package mvp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
	"qtrs/internal/schedule"
)

// TestComposedAsyncSubscriptionRealListenerAnswersConfiguredFlow proves the
// "Final AI Integration Simplification" composed-runtime wiring, not just the
// direct adapter: composeDemo with an AsyncCallbackAdapter in the registry,
// DemoProcess.startAsyncServers actually binding and serving a real loopback
// HTTP listener, a real Runtime.Step opening the question, a real signed
// HTTP POST answering it (no test-only shortcut into the adapter), and the
// listener closing when ctx is done -- its lifetime is exactly the process
// context's, as required.
func TestComposedAsyncSubscriptionRealListenerAnswersConfiguredFlow(t *testing.T) {
	cfg := newDiscordHarness(t).cfg
	sim := simulationPolicy(cfg)
	single := false
	sim.AI.Entry.RequireAgreement = &single // GPT-primary single-provider: the checker below must never be asked

	nowFn := func() time.Time { return fixedNow }
	venue, err := NewSyntheticVenue(sim, ScenarioNominal, nowFn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = venue.Close() })
	client, err := demo.NewSyntheticLoopbackClient(venue.BaseURL())
	if err != nil {
		t.Fatal(err)
	}

	gpt := NewAsyncCallbackAdapter(AdapterGPT, "")
	gpt.Now = nowFn
	secret := []byte(testAsyncSecret)
	checker := &FakeAdapter{AdapterName: AdapterClaude,
		EntryScript: []FakeReply{{Err: errors.New("the checker must never be asked when require_agreement is false")}}}

	var addrs sync.Map
	ready := make(chan struct{}, 1)
	proc, err := composeDemo(sim, demoDeps{
		client: client, activation: demo.LoopbackActivation(client), recorder: NewMemoryStore(),
		registry: Registry{AdapterGPT: gpt, AdapterClaude: checker},
		dial:     syntheticStreamDialer(),
		publicSource: func() (PublicMarketSource, error) {
			return market.NewLoopbackVenueClientAt(venue.BaseURL(), nowFn)
		},
		now:          nowFn,
		asyncServers: []asyncServerBinding{{Name: AdapterGPT, Adapter: gpt, Secret: secret}},
		asyncReady: func(name, addr string) {
			addrs.Store(name, addr)
			select {
			case ready <- struct{}{}:
			default:
			}
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := proc.Startup(ctx); err != nil {
		t.Fatal(err)
	}
	fctx, fcancel := context.WithCancel(ctx)
	t.Cleanup(fcancel)
	go func() { _ = proc.Runtime.feed.Run(fctx, proc.Stream, sleepCtx) }()
	if err := proc.startAsyncServers(ctx); err != nil {
		t.Fatal(err)
	}
	startCmd := Command{Name: "/start", UserID: sim.Discord.OwnerUserID, ChannelID: sim.Discord.ChannelID,
		GuildID: sim.Discord.GuildID, InteractionID: "composed-start", AtUTC: nowFn()}
	if r := proc.Runtime.ctl.Handle(ctx, startCmd); !r.Accepted {
		t.Fatalf("/start refused: %s", r.Refusal)
	}

	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the loopback callback listener never reported ready")
	}
	addrAny, ok := addrs.Load(AdapterGPT)
	if !ok {
		t.Fatal("no listener address recorded for the gpt adapter")
	}
	addr := addrAny.(string)

	if _, err := proc.Runtime.Step(ctx); err != nil {
		t.Fatal(err)
	}
	var slot *asyncPendingSlot
	for _, x := range gpt.pending {
		slot = x
	}
	if slot == nil {
		t.Fatal("expected the real composed runtime to actually open a real async question through the registered adapter")
	}

	body, err := json.Marshal(struct {
		RequestID   string  `json:"request_id"`
		Symbol      string  `json:"symbol"`
		Action      string  `json:"action"`
		Confidence  float64 `json:"confidence"`
		Rationale   string  `json:"rationale"`
		AnsweredUTC string  `json:"answered_utc"`
	}{RequestID: slot.RequestID, Symbol: slot.Symbol, Action: "LONG", Confidence: 0.8,
		Rationale: "composed E2E test", AnsweredUTC: nowFn().Format(time.RFC3339)})
	if err != nil {
		t.Fatal(err)
	}
	ts := nowFn().Unix()
	const deliveryID = "composed-test-callback-1"
	sig := schedule.Sign(secret, ts, deliveryID, body)
	httpReq, err := http.NewRequest(http.MethodPost, "http://"+addr+"/async-ai/callback", bytes.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	httpReq.Header.Set(schedule.HeaderTimestamp, strconv.FormatInt(ts, 10))
	httpReq.Header.Set(schedule.HeaderDeliveryID, deliveryID)
	httpReq.Header.Set(schedule.HeaderSignature, sig)
	resp, err := http.DefaultClient.Do(httpReq)
	if err != nil {
		t.Fatalf("POST to the real loopback listener: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("the signed callback was refused: %d", resp.StatusCode)
	}

	rep, err := proc.Runtime.Step(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !slot.Consumed {
		t.Fatalf("expected the signed callback's answer to actually be consumed by the composed runtime: %+v", rep)
	}
	if checker.entryCalls != 0 {
		t.Fatalf("GPT-primary single-provider default must never ask the checker: %d calls", checker.entryCalls)
	}

	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := net.DialTimeout("tcp", addr, 100*time.Millisecond); err != nil {
			return // the listener closed once ctx was done, exactly as required
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected the loopback listener to close once the process context was done")
}

// TestAsyncDispatchNeverBlocksOnAStalledOutboundEndpoint proves the opt-in
// background dispatch (AAI final round: "bounded background dispatch not
// blocking runtime protection/stop") actually returns immediately to its
// caller even when the configured outbound endpoint never answers, and that
// a question never dispatched successfully still expires on its own TTL
// exactly like any other pending slot -- holding it is not a TTL extension.
func TestAsyncDispatchNeverBlocksOnAStalledOutboundEndpoint(t *testing.T) {
	stall := make(chan struct{})
	t.Cleanup(func() { close(stall) })
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	go func() {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		<-stall // accept the TCP connection, then never read or write a byte
		_ = conn.Close()
	}()

	// A plain mutable time.Time would race against the background dispatch
	// goroutine's own Now() read (dispatchOpened), which can still be in
	// flight when this test advances the clock below -- guard it like any
	// other value shared between goroutines, rather than relying on timing.
	var clockMu sync.Mutex
	clock := fixedNow
	getClock := func() time.Time { clockMu.Lock(); defer clockMu.Unlock(); return clock }
	advanceClock := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		clock = clock.Add(d)
	}
	a := NewAsyncCallbackAdapter(AdapterGPT, "")
	a.Now = getClock
	a.Dispatcher = &AsyncDispatcher{
		URL: "http://" + ln.Addr().String() + "/async-ai/callback", Secret: []byte(testAsyncSecret),
		Sender: &schedule.HTTPSender{Client: &http.Client{}}, Now: getClock,
	}
	a.DispatchTimeout = 50 * time.Millisecond

	q := testEntryRequest()
	b := Brief{Context: q, Symbol: q.Symbol, Timeframe: "15m"}
	start := time.Now()
	if _, err := a.ask(b); err == nil {
		t.Fatal("expected the first ask to report the question as newly opened")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("ask() must return immediately regardless of the stalled outbound endpoint, took %s", elapsed)
	}

	// The question was never answered (the dispatch stalled and the fake
	// OpenBot side never replied). Advancing past its own TTL must make it
	// expire and be replaced on the next ask -- never rejuvenated by the
	// stalled dispatch attempt.
	advanceClock(q.TTL + time.Minute)
	if _, err := a.ask(b); err == nil {
		t.Fatal("expected the expired, never-answered question to be replaced by a fresh one, not silently kept alive")
	}
	if len(a.pending) != 1 {
		t.Fatalf("expected exactly one fresh pending slot after the stale one expired: %+v", a.pending)
	}
}
