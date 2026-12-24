package mvp

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"qtrs/internal/market"
)

// THE LOOPBACK COMPOSITION.
//
// Every external port of the runtime has an in-process implementation here, so
// the SAME composition that would run against the Demo plane runs with no
// network at all. That is the point: a test that exercises a hand-written
// harness proves only that the harness works. These fixtures are injected into
// the real NewRuntime, so what is under test is the actual composed runtime.
//
// No fixture in this file opens a socket, reads a credential or touches a
// database.

// FixtureBars is a RESTBars source backed by a fixed slice.
type FixtureBars struct {
	mu   sync.Mutex
	bars []Bar
	// Calls counts the reconciliation reads, so a test can prove the runtime
	// actually reconciled.
	Calls int
	// Err, when set, fails every read.
	Err error
	// IgnoreWindow returns every bar regardless of the requested window, which
	// is how a STALE window is presented: enough bars, all of them too old.
	IgnoreWindow bool
}

// NewFixtureBars builds the source.
func NewFixtureBars(bars []Bar) *FixtureBars {
	return &FixtureBars{bars: append([]Bar(nil), bars...)}
}

// ClosedBars returns the fixture's bars within the window.
func (f *FixtureBars) ClosedBars(_ context.Context, from, to time.Time) ([]Bar, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.Calls++
	if f.Err != nil {
		return nil, f.Err
	}
	var out []Bar
	for _, b := range f.bars {
		if !f.IgnoreWindow && (b.OpenTimeUTC.Before(from) || b.CloseTimeExclusive.After(to)) {
			continue
		}
		out = append(out, b)
	}
	return out, nil
}

// Set replaces the window, which is how a test ages or advances the feed.
func (f *FixtureBars) Set(bars []Bar) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.bars = append([]Bar(nil), bars...)
}

// FixtureQuotes is a QuoteSource with the exact decimal filters observed on the
// Demo plane for XAUUSDT, written as the venue publishes them.
type FixtureQuotes struct {
	Symbol  string
	Spread  float64
	Now     func() time.Time
	Err     error
	Filters FilterSet
	// Calls counts quote reads.
	Calls int
}

// NewFixtureQuotes builds the quote source.
func NewFixtureQuotes(symbol string, now func() time.Time) *FixtureQuotes {
	// The half spread is ten ticks of the active asset, the same width the
	// synthetic venue publishes: a one-unit spread on a ~3.7k price is 5.4 bps
	// and exceeds max_spread_bps, so every submission would be refused on the
	// book rather than on the behaviour under test.
	return &FixtureQuotes{Symbol: symbol, Spread: synHalfSpread, Now: now, Filters: FilterSet{
		Symbol: symbol, ContractType: string(market.ActiveContractType()),
		TickSize: MustParseDec("0.01"), StepSize: MustParseDec("0.001"),
		MinQty: MustParseDec("0.001"), MaxQty: MustParseDec("600"),
		MinNotional: MustParseDec("5"), MarketMaxQty: MustParseDec("60"),
	}}
}

// Quote returns a loopback submission quote around the decision price.
func (f *FixtureQuotes) Quote(_ context.Context, decisionPrice float64) (Quote, error) {
	f.Calls++
	if f.Err != nil {
		return Quote{}, f.Err
	}
	at := f.Now().UTC()
	filters := f.Filters
	filters.AsOfUTC = at
	return Quote{
		Symbol: f.Symbol, Source: "loopback-fixture",
		DemoBid: decisionPrice - f.Spread, DemoAsk: decisionPrice + f.Spread,
		PublicMark: decisionPrice, DecisionPrice: decisionPrice, AsOfUTC: at,
		Filters: filters,
	}, nil
}

// FixtureStream is a BarStream over a fixed list of payloads. It is the
// in-process substitute for the WebSocket connection.
type FixtureStream struct {
	mu       sync.Mutex
	payloads [][]byte
	i        int
	closed   bool
}

// NewFixtureStream builds the stream.
func NewFixtureStream(payloads [][]byte) *FixtureStream {
	return &FixtureStream{payloads: payloads}
}

// Recv returns the next payload, then reports the stream closed.
func (s *FixtureStream) Recv(context.Context) (StreamMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed || s.i >= len(s.payloads) {
		return nil, ErrWSClosed

	}
	p := s.payloads[s.i]
	s.i++
	return StreamMessage(p), nil
}

// Close ends the stream.
func (s *FixtureStream) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

// LoopbackScenario names one adversarial composition.
type LoopbackScenario string

// The scenarios the compiled binary can run. Each one is a failure the live
// runtime must survive, not a happy path.
const (
	// ScenarioNominal is entry, confirmed protection, HOLD, CLOSE.
	ScenarioNominal LoopbackScenario = "nominal"
	// ScenarioUnknownEntry has the venue answer UNKNOWN for an entry that WAS
	// applied. The runtime must reconcile, adopt the real position and never
	// resend.
	ScenarioUnknownEntry LoopbackScenario = "unknown-entry"
	// ScenarioProtectionRefused has the venue refuse protection definitively.
	// The runtime must reach the bounded emergency exit, not hold forever.
	ScenarioProtectionRefused LoopbackScenario = "protection-refused"
	// ScenarioPartialFill fills part of the entry. Protection must cover the
	// quantity actually filled.
	ScenarioPartialFill LoopbackScenario = "partial-fill"
	// ScenarioStaleFeed starves the feed. No entry may be admitted.
	ScenarioStaleFeed LoopbackScenario = "stale-feed"
	// ScenarioAIUnavailable fails every model call. No entry may be admitted,
	// and exposure must still be managed.
	ScenarioAIUnavailable LoopbackScenario = "ai-unavailable"
	// ScenarioReadFailure fails the reconciliation reads. No entry may be
	// admitted on an unproven exchange state.
	ScenarioReadFailure LoopbackScenario = "read-failure"
	// ScenarioRestartWithExposure starts with a position already open and NO
	// protection. The runtime must protect it while still STOPPED.
	ScenarioRestartWithExposure LoopbackScenario = "restart-with-exposure"
)

// LoopbackScenarios is every supported scenario name, for the CLI help and for
// a test that refuses to let one be added without being run.
func LoopbackScenarios() []LoopbackScenario {
	return []LoopbackScenario{ScenarioNominal, ScenarioUnknownEntry, ScenarioProtectionRefused,
		ScenarioPartialFill, ScenarioStaleFeed, ScenarioAIUnavailable, ScenarioReadFailure,
		ScenarioRestartWithExposure}
}

// LoopbackReport is the full trace of a loopback run.
type LoopbackReport struct {
	Scenario LoopbackScenario `json:"scenario"`
	Note     string           `json:"note"`
	Cycles   []StepReport     `json:"cycles"`
	Actions  []string         `json:"actions"`
	// VenueEnd is the exchange state the venue actually ended in.
	VenueEnd string `json:"venue_end"`
	// MutatingCalls is every mutating venue call in order. A resend that must
	// not happen is proven absent here.
	MutatingCalls []string `json:"mutating_calls"`
	// AuditKinds is every audit record kind the recorder received, so exchange
	// state can be compared against audit completeness.
	AuditKinds []string `json:"audit_kinds"`
	// Durable states plainly whether the recorder in this run was durable. The
	// loopback recorder is NOT.
	Durable bool   `json:"durable_recording"`
	Failed  string `json:"failed,omitempty"`
}

// Loopback is a composed loopback runtime plus the fixtures behind it, so a
// test can assert on both sides of every port.
type Loopback struct {
	Runtime *Runtime
	Venue   *SimVenue
	Store   *MemoryStore
	Bars    *FixtureBars
	Quotes  *FixtureQuotes
	Clock   *time.Time
}

// NewLoopback composes one adversarial scenario.
//
// It enables trading in an IN-MEMORY copy of the policy only: the file on disk
// is never written, and no real venue is reachable from here.
func NewLoopback(cfg *Config, scenario LoopbackScenario, side EntryAction, now time.Time) (*Loopback, error) {
	if side != ActionLong && side != ActionShort {
		return nil, fmt.Errorf("mvp: the loopback needs LONG or SHORT, not %s", side)
	}
	sim := simulationPolicy(cfg)
	tf, err := TimeframeDuration(sim.Feed.Timeframe)
	if err != nil {
		return nil, err
	}
	clock := now.UTC().Truncate(tf)
	clockPtr := &clock
	nowFn := func() time.Time { return *clockPtr }

	// The active asset's own price scale: see synBasePx. A BTC-scale series
	// floors to zero on the 0.001 step and nothing would ever be submitted.
	const base = synBasePx
	drift := synDriftPerBar
	if side == ActionShort {
		drift = -synDriftPerBar
	}
	warmup := *sim.Feed.WarmupBars
	if warmup < MinWarmupBars {
		warmup = MinWarmupBars
	}
	barCount := warmup + 4
	lastClose := clock
	if scenario == ScenarioStaleFeed {
		// The newest bar is far older than max_data_age. Nothing repairs this;
		// the gate must refuse.
		lastClose = clock.Add(-40 * tf)
	}
	bars := NewFixtureBars(SyntheticBars(barCount, tf, lastClose, base, drift))
	if scenario == ScenarioStaleFeed {
		// The window is FULL and entirely stale, so the refusal proves the age
		// check rather than a bar shortage.
		bars.IgnoreWindow = true
	}

	venue := NewSimVenue()
	store := NewMemoryStore()
	quotes := NewFixtureQuotes(sim.Account.Symbol, nowFn)

	switch scenario {
	case ScenarioUnknownEntry:
		venue.EntryBehaviour = []SimBehaviour{{Outcome: SimUnknownAckApplied}}
	case ScenarioProtectionRefused:
		venue.ProtectionBehaviour = []SimBehaviour{{Outcome: SimReject,
			Err: &VenueRejection{Code: -2021, Message: "order would immediately trigger", Terminal: true}}}
	case ScenarioPartialFill:
		venue.EntryBehaviour = []SimBehaviour{{Outcome: SimPartialFill, FillFraction: 0.5}}
	case ScenarioReadFailure:
		venue.ReadFailures = []error{errors.New("simulated read failure"), errors.New("simulated read failure"),
			errors.New("simulated read failure")}
	case ScenarioRestartWithExposure:
		venue.SeedPosition(sideFor(side), 0.002, base)
	}

	reg := loopbackRegistry(sim, side, scenario == ScenarioAIUnavailable)

	rt, err := NewRuntime(RuntimeOptions{
		Config: sim, REST: bars, Registry: reg, Venue: venue, Recorder: store, Quotes: quotes,
		Now: nowFn, Sleep: func(context.Context, time.Duration) error { return nil },
		Observe: func(context.Context) (MarketObservation, MarketObservation, MarketObservation) {
			// The loopback has no auxiliary market-data plane. The values are
			// reported ABSENT with a reason rather than invented as zero.
			absent := MissingObservation("the loopback composition has no auxiliary market-data source")
			return absent, absent, absent
		},
	})
	if err != nil {
		return nil, err
	}
	// THE LOOPBACK HAS NO ACCOUNT PLANE.
	//
	// Admission refuses to size anything without a fresh read of the capital
	// inputs, which is the behaviour a real run must have. The rehearsal
	// supplies the LABELLED OFFLINE FIXTURE instead: an ASSUMED FX rate with
	// an example source, the illustrated capital as the balance and a fixture
	// settlement grid. It is never presented as a venue read, and the
	// composed Demo process still reads the real account through
	// capitalInputs.
	rt.capital = func(context.Context) (AdmissionCapital, error) {
		return FixtureCapital(sim, nowFn()), nil
	}
	return &Loopback{Runtime: rt, Venue: venue, Store: store, Bars: bars, Quotes: quotes, Clock: clockPtr}, nil
}

func sideFor(a EntryAction) Side {
	if a == ActionShort {
		return SideShort
	}
	return SideLong
}

func loopbackRegistry(cfg *Config, side EntryAction, unavailable bool) Registry {
	fail := errors.New("the loopback model adapter is unavailable")
	mk := func(name string, entry, manage []FakeReply) *FakeAdapter {
		a := &FakeAdapter{AdapterName: name, EntryScript: entry, ManageScript: manage}
		if unavailable {
			a.EntryScript = []FakeReply{{Err: fail}}
			a.ManageScript = []FakeReply{{Err: fail}}
		}
		return a
	}
	agree := []FakeReply{{Response: RawResponse{Action: string(side), Confidence: 0.7,
		Rationale: "loopback deterministic fixture", TokensUsed: 100, UsageReported: true}}}
	manage := []FakeReply{
		{Response: RawResponse{Action: string(ActionHold), Confidence: 0.6, TokensUsed: 80,
			UsageReported: true}},
		{Response: RawResponse{Action: string(ActionClose), Confidence: 0.9, TokensUsed: 80,
			UsageReported: true}},
	}
	reg := Registry{cfg.AI.Entry.Proposer: mk(cfg.AI.Entry.Proposer, agree, manage)}
	if cfg.AI.Entry.Checker != cfg.AI.Entry.Proposer {
		reg[cfg.AI.Entry.Checker] = mk(cfg.AI.Entry.Checker, agree, nil)
	}
	return reg
}

// Prepare runs the start-of-run work with loopback prerequisites, then accepts
// /start when the scenario calls for a started session.
func (l *Loopback) Prepare(ctx context.Context, start bool) error {
	cfg := l.Runtime.cfg
	prereq := Prerequisites{
		CanTrade: true, CanTradeReported: true,
		LeverageVerified: *cfg.Account.ExpectedLeverage, MarginTypeVerified: cfg.Account.ExpectedMarginType,
		HedgeModeVerified: *cfg.Account.ExpectedHedgeMode, SymbolTradable: true,
		HedgeModeReported: true, MarginModeReported: true,
	}
	health := Health{AIAvailable: true, DatabaseAvailable: true, FeedUsable: true}
	if err := l.Runtime.Prepare(ctx, prereq, health); err != nil {
		return err
	}
	if !start {
		return nil
	}
	cmd := Command{Name: "/start", UserID: cfg.Discord.controlCaller(), ChannelID: cfg.Discord.ChannelID,
		GuildID: cfg.Discord.GuildID, InteractionID: "loopback-start", AtUTC: l.Runtime.now().UTC()}
	if r := l.Runtime.ctl.Handle(ctx, cmd); !r.Accepted {
		return fmt.Errorf("mvp: the loopback /start was refused: %s", r.Refusal)
	}
	return nil
}

// RunLoopback composes a scenario, drives the given number of cycles through the
// REAL runtime, and returns the full trace.
//
// The clock advances by one timeframe per cycle, so session, expiry and
// unprotected-duration bounds are reached the way they would be in a live run
// rather than being short-circuited.
func RunLoopback(ctx context.Context, cfg *Config, scenario LoopbackScenario, side EntryAction,
	cycles int, now time.Time) (LoopbackReport, error) {

	rep := LoopbackReport{Scenario: scenario,
		Note: "OFFLINE LOOPBACK of the composed runtime. No network call, no real order, no database " +
			"write and no profit claim. The recorder is in-memory and is NOT durable."}
	if cycles <= 0 {
		cycles = 4
	}
	l, err := NewLoopback(cfg, scenario, side, now)
	if err != nil {
		rep.Failed = err.Error()
		return rep, err
	}
	// A restart-with-exposure run stays STOPPED: the position must be protected
	// without anyone pressing /start.
	start := scenario != ScenarioRestartWithExposure
	if err := l.Prepare(ctx, start); err != nil {
		rep.Failed = err.Error()
		rep.Actions = l.Runtime.Actions
		rep.VenueEnd = l.Venue.State()
		rep.MutatingCalls = l.Venue.MutatingCalls()
		rep.AuditKinds = l.Store.AuditKinds()
		return rep, err
	}
	tf := l.Runtime.tf
	for i := 0; i < cycles; i++ {
		sr, err := l.Runtime.Step(ctx)
		rep.Cycles = append(rep.Cycles, sr)
		if err != nil {
			rep.Failed = err.Error()
			break
		}
		*l.Clock = l.Clock.Add(tf)
		// The feed window advances with the clock, except in the stale-feed
		// scenario, whose whole point is that it does not.
		if scenario != ScenarioStaleFeed {
			warmup := *l.Runtime.cfg.Feed.WarmupBars
			if warmup < MinWarmupBars {
				warmup = MinWarmupBars
			}
			drift := synDriftPerBar
			if side == ActionShort {
				drift = -synDriftPerBar
			}
			// Only the fixture's CONTENT advances. The runtime decides for
			// itself when to re-read it, which is part of what is under test.
			l.Bars.Set(SyntheticBars(warmup+4, tf, l.Clock.Truncate(tf), synBasePx, drift))
		}
	}
	rep.Actions = l.Runtime.Actions
	rep.VenueEnd = l.Venue.State()
	rep.MutatingCalls = l.Venue.MutatingCalls()
	rep.AuditKinds = l.Store.AuditKinds()
	rep.Durable = l.Runtime.eng.DurableRecording()
	return rep, nil
}
