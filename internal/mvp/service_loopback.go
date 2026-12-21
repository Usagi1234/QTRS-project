package mvp

import (
	"context"
	"net/http"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// LoopbackService is the RunService payload of `serve -loopback-deps`.
//
// R3-06: r3 built this from the in-process simulator (NewLoopback: SimVenue,
// fixture bars and fixture quotes), so the compiled E2E never exercised the
// production assembly. It is now the SAME composeDemo the production path
// uses — demo.Client, demo.OrderClient, DemoVenue, DemoQuotes, PublicBars,
// NewRuntime, the signed interaction receiver and DemoProcess.Run — with only
// the boundary transports injected: a stateful SYNTHETIC venue on 127.0.0.1
// for both HTTP planes, a silent loopback stream, the fixture model registry,
// the memory recorder and a fixed clock. No Demo host, public market host,
// provider, Discord or database is reachable from it.
type LoopbackService struct {
	Runtime  *Runtime
	Handler  http.Handler
	Process  *DemoProcess
	Venue    *SyntheticVenue
	receiver *InteractionReceiver
}

// NewLoopbackService composes the production assembly over the synthetic
// transports. Trading is enabled only in an in-memory copy of the policy, and
// only the loopback-bound client can carry the loopback activation; the
// interaction transport must be enabled in the policy, exactly as in
// production.
func NewLoopbackService(_ context.Context, cfg *Config, scenario LoopbackScenario, now time.Time) (*LoopbackService, error) {
	tf, err := TimeframeDuration(cfg.Feed.Timeframe)
	if err != nil {
		return nil, err
	}
	clock := now.UTC().Truncate(tf)
	return newLoopbackService(cfg, scenario, func() time.Time { return clock })
}

// newLoopbackService composes over an injected clock, so an in-package
// lifecycle test can advance time the way a live run does.
func newLoopbackService(cfg *Config, scenario LoopbackScenario, nowFn func() time.Time) (*LoopbackService, error) {
	sim := simulationPolicy(cfg)
	venue, err := NewSyntheticVenue(sim, scenario, nowFn)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*LoopbackService, error) {
		_ = venue.Close()
		return nil, err
	}
	client, err := demo.NewSyntheticLoopbackClient(venue.BaseURL())
	if err != nil {
		return fail(err)
	}
	proc, err := composeDemo(sim, demoDeps{
		client: client, activation: demo.LoopbackActivation(client), recorder: NewMemoryStore(),
		registry: loopbackRegistry(sim, ActionLong, scenario == ScenarioAIUnavailable),
		dial:     syntheticStreamDialer(),
		publicSource: func() (PublicMarketSource, error) {
			return market.NewLoopbackVenueClientAt(venue.BaseURL(), nowFn)
		},
		now: nowFn,
	})
	if err != nil {
		return fail(err)
	}
	return &LoopbackService{Runtime: proc.Runtime, Handler: proc.Interactions, Process: proc, Venue: venue,
		receiver: proc.receiver}, nil
}

// Run is DemoProcess.Run: clock sync, startup preparation, the runtime loop
// and its shutdown safety pass.
func (s *LoopbackService) Run(ctx context.Context, interval time.Duration) error {
	return s.Process.Run(ctx, interval)
}

// Close stops the synthetic venue.
func (s *LoopbackService) Close() error { return s.Venue.Close() }

// LoopbackServiceFinal is the end-of-run evidence.
type LoopbackServiceFinal struct {
	Note            string       `json:"note"`
	Composition     string       `json:"composition"`
	Cycles          int          `json:"cycles"`
	Status          StatusReport `json:"status"`
	VenueMutations  []string     `json:"venue_mutations"`
	VenuePosition   float64      `json:"venue_position_base_qty"`
	VenueStops      []string     `json:"venue_open_conditional"`
	VenueRequests   int          `json:"venue_requests"`
	BadSignatures   int          `json:"venue_bad_signatures"`
	Accepted        int          `json:"interactions_accepted"`
	Unverified      int          `json:"interactions_unverified"`
	Stale           int          `json:"interactions_stale"`
	OutOfScope      int          `json:"interactions_out_of_scope"`
	HandledCommands []string     `json:"handled_commands"`
}

// Final reports the state after the service stopped.
func (s *LoopbackService) Final() LoopbackServiceFinal {
	s.receiver.mu.Lock()
	acc, unv, stale, oos := s.receiver.Accepted, s.receiver.Unverified, s.receiver.Stale, s.receiver.OutOfScope
	names := append([]string(nil), s.receiver.HandledNames...)
	s.receiver.mu.Unlock()
	s.Venue.mu.Lock()
	reqs, bad := s.Venue.Requests, s.Venue.BadSignatures
	s.Venue.mu.Unlock()
	return LoopbackServiceFinal{
		Note: "LOOPBACK DEPENDENCIES: the production Demo assembly (composeDemo -> DemoProcess.Run) over a " +
			"synthetic 127.0.0.1 venue for the Demo and public market planes, a silent loopback stream, fixture " +
			"models and a memory recorder. No Demo, public market, provider, Discord or database call.",
		Composition: "composeDemo/DemoProcess.Run", Cycles: s.Runtime.Cycles,
		Status:         s.Runtime.ctl.Status(context.Background()),
		VenueMutations: s.Venue.Mutations(), VenuePosition: s.Venue.Position(), VenueStops: s.Venue.OpenConditional(),
		VenueRequests: reqs, BadSignatures: bad, Accepted: acc, Unverified: unv, Stale: stale,
		OutOfScope: oos, HandledCommands: names,
	}
}

// recomposeOver composes a NEW process against an existing synthetic venue: a
// restart against the exchange state a previous process left behind.
func recomposeOver(cfg *Config, venue *SyntheticVenue, nowFn func() time.Time) (*LoopbackService, error) {
	return composeLoopbackRecorder(cfg, venue, nowFn, NewMemoryStore())
}
func composeLoopbackRecorder(cfg *Config, venue *SyntheticVenue, nowFn func() time.Time, store Recorder) (*LoopbackService, error) {
	sim := simulationPolicy(cfg)
	client, err := demo.NewSyntheticLoopbackClient(venue.BaseURL())
	if err != nil {
		return nil, err
	}
	proc, err := composeDemo(sim, demoDeps{
		client: client, activation: demo.LoopbackActivation(client), recorder: store,
		registry: loopbackRegistry(sim, ActionLong, false), dial: syntheticStreamDialer(),
		publicSource: func() (PublicMarketSource, error) {
			return market.NewLoopbackVenueClientAt(venue.BaseURL(), nowFn)
		},
		now: nowFn,
	})
	if err != nil {
		return nil, err
	}
	return &LoopbackService{Runtime: proc.Runtime, Handler: proc.Interactions, Process: proc, Venue: venue,
		receiver: proc.receiver}, nil
}
