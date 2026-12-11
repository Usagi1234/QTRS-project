package mvp

import (
	"context"
	"errors"
	"qtrs/internal/demo"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestTargetPinningNoDial(t *testing.T) {
	target := RecordingTarget{"example.neon.tech", "research_test", "recorder", 5432}
	dsn := "postgres://recorder@example.neon.tech:5432/research_test?sslmode=verify-full"
	if _, err := target.connection(dsn); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{strings.Replace(dsn, "verify-full", "require", 1), strings.Replace(dsn, "recorder", "other", 1), strings.Replace(dsn, "5432", "5433", 1), strings.Replace(dsn, "example.neon.tech", "example.neon.tech,foreign.invalid", 1), strings.Replace(dsn, "research_test", "foreign", 1)} {
		if _, err := target.connection(bad); err == nil {
			t.Fatal("unverified target accepted")
		}
	}
}

type pausedQuotes struct {
	QuoteSource
	started, resume chan struct{}
}

func (p pausedQuotes) Quote(ctx context.Context, px float64) (Quote, error) {
	close(p.started)
	select {
	case <-ctx.Done():
		return Quote{}, ctx.Err()
	case <-p.resume:
		return p.QuoteSource.Quote(ctx, px)
	}
}

func TestOwnerStopDuringQuoteBlocksSubmission(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	r := l.Runtime
	q := pausedQuotes{r.quote, make(chan struct{}), make(chan struct{})}
	r.quote = q
	done := make(chan error, 1)
	go func() { _, err := r.Step(ctx); done <- err }()
	select {
	case <-q.started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	d := r.cfg.Discord
	stop := make(chan CommandResult, 1)
	go func() {
		stop <- r.ctl.Handle(ctx, Command{Name: "/stop", UserID: d.OwnerUserID, ChannelID: d.ChannelID, GuildID: d.GuildID, InteractionID: "stop-1", AtUTC: loopbackAt})
	}()
	for !r.ctl.stopPending.Load() && ctx.Err() == nil {
		runtime.Gosched()
	}
	close(q.resume)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if res := <-stop; !res.Accepted || len(l.Venue.MutatingCalls()) != 0 || r.eng.health.ControlState != ControlStopped {
		t.Fatal("stop lost to send")
	}
}

func TestHTTPPaidUnknownUsagePreventsRetry(t *testing.T) {
	stub := newProviderStub(t, "{}")
	t.Setenv("QTRS_FIXTURE_PROVIDER", "fixture")
	hp, err := newHTTPProviderForTestBase(stub.srv.URL, AdapterGPT, ProviderOpenAI, "fixture", "QTRS_FIXTURE_PROVIDER")
	if err != nil {
		t.Fatal(err)
	}
	hp.MaxUSDPerToken = 0.000001
	cfg := loopbackConfig(t)
	*cfg.AI.MaxTokensPerCall = 10000
	b := testBrief(t)
	r := AIRunner{cfg: cfg, now: func() time.Time { return b.Context.RequestedUTC }}
	a := Accounting{SessionID: b.Context.SessionID}
	_, err = r.askEntry(context.Background(), &a, hp, b.Context, b)
	if err == nil || stub.Calls != 1 || a.AIUsageUnknownCalls == 0 {
		t.Fatalf("calls=%d unknown=%d err=%v", stub.Calls, a.AIUsageUnknownCalls, err)
	}
	if _, err = r.invoke(context.Background(), &a, hp, b, 0, false); !errors.Is(err, ErrProviderUnavailable) || stub.Calls != 1 {
		t.Fatal("continued after unknown spend")
	}
}

type noIODatabase struct{ PGConn }

func TestDemoCompositionDisabledThenConstructedWithoutIO(t *testing.T) {
	cfg := loopbackConfig(t)
	c := demo.NewClient(nil)
	db := &PGStore{db: noIODatabase{}}
	binding := ModelBinding{"fixture", "QTRS_TEST_MODEL", 0.00001}
	if _, err := ComposeDemo(cfg, c, db, binding, binding); err == nil {
		t.Fatal("disabled composition accepted")
	}
	h := newDiscordHarness(t)
	cfg = h.cfg
	*cfg.TradingEnabled = true
	*cfg.AI.ProvidersEnabled = true
	t.Setenv(demo.ExecutionApprovalEnvVar, demo.ExecutionApprovalValue)
	proc, err := ComposeDemo(cfg, c, db, binding, binding)
	if err != nil {
		t.Fatal(err)
	}
	if proc.Interactions == nil || proc.Stream == nil || proc.Runtime.run.db != db || proc.Runtime.eng.health.ControlState != ControlStopped {
		t.Fatal("missing port or unsafe start")
	}
	if _, ok := proc.Runtime.run.proposer.(*HTTPProvider); !ok {
		t.Fatal("no HTTP proposer")
	}
	if _, ok := proc.Runtime.eng.venue.(*DemoVenue); !ok {
		t.Fatal("no demo venue")
	}
}

func TestOrphanOnPreviouslyFreeSlotBlocksAdmission(t *testing.T) {
	l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	l.Venue.SeedOrder(VenueOrder{ClientOrderID: "unknown-stop", Type: "STOP_MARKET", Side: SideShort, ReduceOnly: true, Conditional: true, Status: "NEW", OrigBaseQty: 1, StopPrice: 90000})
	ctx := context.Background()
	if err = l.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	rep, err := l.Runtime.Step(ctx)
	if err != nil || rep.Gate.NewEntryAllowed || len(l.Venue.MutatingCalls()) != 0 {
		t.Fatal("orphan admitted new exposure", err)
	}
}
