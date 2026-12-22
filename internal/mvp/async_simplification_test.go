package mvp

// Targeted tests for the AAI05/AAI06 corrections requested on review of the
// "Final AI Integration Simplification" work: a subscription-only serve must
// not be forced to supply legacy paid-provider metadata it never uses, must
// never construct an unused Claude HTTPProvider in single-provider async
// mode, and the callback listener's address must be available for an
// operator to configure BEFORE any outbound send, with a working shutdown.
//
// These are deliberately narrow, reusing the existing accepted AAI01-03
// composed test (async_composed_test.go) and the demo-composition harness
// (lifecycle_test.go) rather than redoing broad suites.

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qtrs/internal/demo"
	"qtrs/internal/market"
)

func writeTestAsyncSecret(t *testing.T) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "async-secret")
	if err := os.WriteFile(p, []byte(testAsyncSecret), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestServiceSwitchesOnAcceptsSubscriptionOnlyWithoutProvidersEnabled proves
// AAI05: ai.providers_enabled=false no longer blocks startup when
// ai.async_subscription is enabled, since an AsyncCallbackAdapter never
// calls a paid provider.
func TestServiceSwitchesOnAcceptsSubscriptionOnlyWithoutProvidersEnabled(t *testing.T) {
	cfg := loopbackConfig(t)
	*cfg.TradingEnabled = true
	*cfg.AI.ProvidersEnabled = false
	enabled := true
	cfg.AI.Async = &AsyncSubscriptionConfig{Enabled: &enabled, SecretPath: writeTestAsyncSecret(t)}
	ia := true
	cfg.Discord.InteractionsEnabled = &ia
	t.Setenv(demo.ExecutionApprovalEnvVar, demo.ExecutionApprovalValue)

	if err := ServiceSwitchesOn(cfg, true); err != nil {
		t.Fatalf("subscription-only serve refused: %v", err)
	}

	// Without async_subscription, the same providers_enabled=false must
	// still refuse exactly as before -- this round only relaxes the gate
	// for the new opt-in path, nothing else.
	cfg.AI.Async.Enabled = nil
	if err := ServiceSwitchesOn(cfg, true); err == nil {
		t.Fatal("providers_enabled=false accepted with async_subscription off")
	}
}

// TestLoadServiceBindingsSubscriptionOnlySkipsModelMetadata proves AAI05's
// LoadServiceBindings half: requireModelMetadata=false accepts bindings with
// no model/key-env/max-usd-per-token at all, while requireModelMetadata=true
// (every other, out-of-scope call site) keeps refusing them exactly as
// before.
func TestLoadServiceBindingsSubscriptionOnlySkipsModelMetadata(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "bindings.json")
	body := `{"listen":"127.0.0.1:8080","cycle_interval":"30s","recording":{"host":"h.neon.tech","database":"d","role":"r","port":5432,"dsn_env":"QTRS_DSN"},"gpt":{},"claude":{}}`
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadServiceBindings(p, false); err != nil {
		t.Fatalf("subscription-only bindings refused: %v", err)
	}
	if _, _, err := LoadServiceBindings(p, true); err == nil {
		t.Fatal("incomplete model metadata accepted with requireModelMetadata=true")
	}
}

// TestComposedSingleProviderAsyncNeverBuildsUnusedClaudeProvider proves the
// composeBound half of AAI05 end-to-end through the real, exported
// ComposeDemo entry point: with providers_enabled=false, async_subscription
// enabled, require_agreement=false, and a deliberately EMPTY Claude
// ModelBinding (no model, no key-env, no max-usd-per-token), composition
// still succeeds -- Claude is never built as an HTTPProvider needing that
// metadata, only as an inactive AsyncCallbackAdapter placeholder satisfying
// Registry.Resolve.
func TestComposedSingleProviderAsyncNeverBuildsUnusedClaudeProvider(t *testing.T) {
	h := newDiscordHarness(t)
	cfg := h.cfg
	*cfg.TradingEnabled = true
	*cfg.AI.ProvidersEnabled = false
	single := false
	cfg.AI.Entry.RequireAgreement = &single
	enabled := true
	cfg.AI.Async = &AsyncSubscriptionConfig{Enabled: &enabled, SecretPath: writeTestAsyncSecret(t)}
	t.Setenv(demo.ExecutionApprovalEnvVar, demo.ExecutionApprovalValue)

	c := demo.NewClient(nil)
	db := &PGStore{db: noIODatabase{}}
	gpt := ModelBinding{Model: "fixture", KeyEnv: "QTRS_TEST_GPT", MaxUSDPerToken: 0.00001}
	claude := ModelBinding{} // deliberately incomplete: must never be required

	proc, err := ComposeDemo(cfg, c, db, gpt, claude)
	if err != nil {
		t.Fatalf("subscription-only single-provider composition refused: %v", err)
	}
	if _, ok := proc.Runtime.run.proposer.(*AsyncCallbackAdapter); !ok {
		t.Fatalf("expected the proposer to be the opt-in async adapter, got %T", proc.Runtime.run.proposer)
	}
	if _, ok := proc.Runtime.run.checker.(*AsyncCallbackAdapter); !ok {
		t.Fatalf("expected the checker placeholder to be an async adapter too (never an HTTPProvider), got %T", proc.Runtime.run.checker)
	}
	// Only the active name (GPT) gets a real listener; the inactive Claude
	// placeholder must not.
	if len(proc.asyncServers) != 1 || proc.asyncServers[0].Name != AdapterGPT {
		t.Fatalf("expected exactly one async server binding for gpt only, got %+v", proc.asyncServers)
	}
}

// TestComposedAsyncListenerAddressAvailableBeforeOutboundSendAndShutsDown
// proves the AAI06 "prepare-before-send" shape at the composed-process
// level: the loopback callback listener is bound and its address reported
// via OnAsyncReady BEFORE any outbound dispatch could occur (dispatch_url
// left empty here, so there genuinely is nothing to send -- the point is
// the address is known the instant startAsyncServers returns, not
// discovered only after an outbound attempt), and that the listener closes
// when the process context is cancelled.
func TestComposedAsyncListenerAddressAvailableBeforeOutboundSendAndShutsDown(t *testing.T) {
	cfg := newDiscordHarness(t).cfg
	sim := simulationPolicy(cfg)
	single := false
	sim.AI.Entry.RequireAgreement = &single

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
	checker := NewAsyncCallbackAdapter(AdapterClaude, "")

	var reportedAddr string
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
			reportedAddr = addr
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
	if err := proc.startAsyncServers(ctx); err != nil {
		t.Fatal(err)
	}

	// The address must be known BEFORE anything is sent -- here, proven
	// simply by it being available the instant startAsyncServers returns,
	// with no outbound dispatch configured at all.
	select {
	case <-ready:
	case <-time.After(5 * time.Second):
		t.Fatal("the loopback callback listener never reported ready")
	}
	if reportedAddr == "" {
		t.Fatal("expected a non-empty callback address reported before any send could occur")
	}

	cancel()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := net.DialTimeout("tcp", reportedAddr, 100*time.Millisecond); err != nil {
			return // closed once ctx was done
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("expected the loopback listener to close once the process context was done")
}

// TestComposedAsyncFixedCallbackListenBindsTheConfiguredAddress proves the
// other AAI06 mechanism: ai.async_subscription.callback_listen, when set,
// is the actual address startAsyncServers binds -- not an ephemeral one --
// so Chief can pre-configure the routine's reply target to it in advance.
func TestComposedAsyncFixedCallbackListenBindsTheConfiguredAddress(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	fixed := ln.Addr().String()
	_ = ln.Close() // free the port for startAsyncServers to rebind deterministically

	cfg := newDiscordHarness(t).cfg
	sim := simulationPolicy(cfg)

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
	proc, err := composeDemo(sim, demoDeps{
		client: client, activation: demo.LoopbackActivation(client), recorder: NewMemoryStore(),
		registry: Registry{AdapterGPT: gpt, AdapterClaude: NewAsyncCallbackAdapter(AdapterClaude, "")},
		dial:     syntheticStreamDialer(),
		publicSource: func() (PublicMarketSource, error) {
			return market.NewLoopbackVenueClientAt(venue.BaseURL(), nowFn)
		},
		now:          nowFn,
		asyncServers: []asyncServerBinding{{Name: AdapterGPT, Adapter: gpt, Secret: []byte(testAsyncSecret), Listen: fixed}},
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	if err := proc.startAsyncServers(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := net.DialTimeout("tcp", fixed, time.Second); err != nil {
		t.Fatalf("expected the fixed configured address to be the one actually bound: %v", err)
	}
}
