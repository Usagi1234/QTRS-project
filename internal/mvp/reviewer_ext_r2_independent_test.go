package mvp

import (
	"context"
	"github.com/jackc/pgx/v5"
	"os"
	"qtrs/internal/demo"
	"strings"
	"testing"
	"time"

	"qtrs/internal/market"
)

func TestIndependentExtR2CLIStoreCanCompose(t *testing.T) {
	cfg := newDiscordHarness(t).cfg
	cfg.ConfigVersion = ExtVersion
	*cfg.TradingEnabled = true
	*cfg.AI.ProvidersEnabled = true
	*cfg.Discord.InteractionsEnabled = true
	*cfg.Account.RequireCanTradeFlag = true
	*cfg.Account.ExpectedHedgeMode = false
	*cfg.Account.ExpectedLeverage = 3
	*cfg.Risk.MaxPositionNotionalQuote = 75
	*cfg.AI.MaxTokensPerCall = 6000
	*cfg.AI.MaxRetriesPerDecision = 0
	cfg.Risk.FlattenPolicy.OnUnprotected = FlattenImmediately
	if err := cfg.Validate(); err != nil {
		t.Fatal("invalid fixture", err)
	}
	t.Setenv("QTRS_DEMO_EXECUTION_ENABLED", "I-AUTHORIZE-DEMO-ORDERS")
	b := trialTest(t)
	// Exact store shape extServe constructs, no connection or I/O. This needs
	// to reach a composition, not a runtime or a real service.
	s, _ := NewPGStore(&pgx.Conn{}, cfg.ConfigVersion)
	s.WithOperationTimeout(DefaultSQLOperationTimeout)
	_, err := (&ExtTrial{book: b}).Compose(cfg, demo.NewClient(nil), s, ModelBinding{Model: "gpt-6.2-sol", KeyEnv: "FAKE", MaxUSDPerToken: .00001}, ModelBinding{Model: "claude-sonnet-5-5", KeyEnv: "FAKE", MaxUSDPerToken: .00001})
	if err != nil {
		t.Fatalf("extServe store shape cannot compose, before any dial: %v", err)
	}
}

func TestIndependentExtR2EntryDisabledPreflightActuallyCalls(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	if err := b.add(trialEvent{Kind: "preflight"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(testKeyEnv, testKeyValue)
	stub := newProviderStub(t, `{"model":"gpt-6.2-sol","service_tier":"default",`+openAIReply(`{"action":"NO_TRADE","confidence":0.5}`, `{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:])
	g, _ := newHTTPProviderForTestBase(stub.srv.URL, "gpt", ProviderOpenAI, "gpt-6.2-sol", testKeyEnv)
	c, _ := newHTTPProviderForTestBase(stub.srv.URL, "claude", ProviderAnthropic, "claude-sonnet-5-5", testKeyEnv)
	h.rt.run.proposer = g
	h.rt.run.checker = c
	if err := b.bind(h.svc.Process); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		h.step()
	}
	if stub.Calls != 2 {
		t.Fatalf("entry-disabled preflight never reaches either provider: calls=%d counters=%v", stub.Calls, b.counts)
	}
	if len(h.svc.Venue.Mutations()) != 0 {
		t.Fatal("preflight traded")
	}
}

func TestIndependentExtR2UnknownPartialEntryMustRemainManageable(t *testing.T) {
	h := newSynthHarness(t, ScenarioPartialFill, nil)
	b := trialTest(t)
	h.venue(func(v *SyntheticVenue) { v.entryUnknownLeft = 1 })
	if b.advance("long") != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind")
	}
	h.command("/start")
	for i := 0; i < 3; i++ {
		h.step()
	}
	if h.svc.Venue.Position() != 0 && !filledAndProtected(h.status()) {
		t.Fatalf("owned unknown partial fill left uncovered: foreign=%v active=%v qty=%v calls=%v", b.foreign, b.active, h.svc.Venue.Position(), h.svc.Venue.Mutations())
	}
	if b.foreign {
		t.Fatal("our submitted exact client identity was relabelled foreign")
	}
}

func TestIndependentExtR2StandaloneBooksCountAttempts(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	out, err := (&ExtTrial{book: b}).Books(context.Background(), h.svc.Process.client, market.ActiveSymbol())
	if err != nil || !out.Flat {
		t.Fatal(out, err)
	}
	if b.counts["demo"] != 3 {
		t.Fatalf("Books issued 3 actual client reads but reserved demo=%d", b.counts["demo"])
	}
}

func TestIndependentExtR2OperatorHandleMustNotDisableSafety(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	if b.advance("long") != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind")
	}
	h.command("/start")
	h.stepUntil(3, "protected", filledAndProtected)
	// CLI discord-plan/books opens another handle while ext serve stays up.
	operator := resumeTrial(t, b)
	if err := operator.reserve("discord"); err != nil {
		t.Fatal(err)
	}
	err := b.finish(context.Background(), h.rt)
	if err != nil || h.svc.Venue.Position() != 0 {
		t.Fatalf("ordinary second handle makes live handle stale; close-out fails: err=%v broken=%v pos=%v calls=%v", err, b.broken, h.svc.Venue.Position(), h.svc.Venue.Mutations())
	}
}

func TestIndependentExtR2ExpiredWindowRefusesRegistrar(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	reg, b := extRegistrar(t, stub, ExtAuthBot)
	b.now = func() time.Time { return b.until.Add(time.Second) }
	_, err := reg.ListCommands(context.Background())
	if err == nil || len(stub.methods) != 0 {
		t.Fatalf("network remains reachable after approved window: err=%v methods=%v", err, stub.methods)
	}
}

func TestIndependentExtR2RestoreEmptyEndpoint(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	stub := newDiscordStub(t, nil)
	stub.endpoint = ""
	reg, _ := extRegistrar(t, stub, ExtAuthBot)
	_, err := reg.SetInteractionsEndpoint(context.Background(), "", true)
	if err != nil {
		t.Fatalf("cannot restore legitimate unset interactions endpoint: %v", err)
	}
}

func TestIndependentExtR2MandatoryHandoverOptionVerified(t *testing.T) {
	t.Setenv(extTokenEnv, extTokenValue)
	// Server returns matching description and no options, as an older QTRS
	// command could. Updating this command is necessary to expose handover.
	wanted := ExtDiscordCommands()[3]
	stub := newDiscordStub(t, []ExtDiscordCommand{{ID: "44", ApplicationID: "100", GuildID: "200", Name: wanted.Name, Description: wanted.Description}})
	reg, _ := extRegistrar(t, stub, ExtAuthBot)
	plan, err := reg.EnsureCommands(context.Background(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range plan.Unchanged {
		if n == "close-session" {
			t.Fatalf("mandatory handover option not read/checked, command claimed unchanged: %+v", plan)
		}
	}
}

func TestIndependentExtR2PreservesR6BarrierSource(t *testing.T) {
	raw, err := os.ReadFile("service.go")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "stopWatch := context.AfterFunc(ctx, closeAdmission)") {
		t.Fatal("r6 barrier absent")
	}
}

func TestIndependentExtR2SignedResponsesUseDeclaredBudget(t *testing.T) {
	h := newDiscordHarness(t)
	b := trialTest(t)
	h.recv.ctl.trial = b
	w := h.post(h.ownerBody("ext-r2-budget", "status"), nil)
	if w.Code != 200 {
		t.Fatal(w.Code)
	}
	if b.counts["discord"] != 1 {
		t.Fatalf("signed owner interaction was answered but not reserved: count=%d response=%s", b.counts["discord"], w.Body.String())
	}
}

func TestIndependentExtR2ConfirmedAbsentCancelIsIdempotent(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	if b.advance("long") != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind")
	}
	h.command("/start")
	h.stepUntil(3, "protected", filledAndProtected)
	id := h.entryID() + "-tp"
	if err := h.svc.Process.venue.CancelOrder(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	before := len(h.svc.Venue.Mutations())
	if err := h.svc.Process.venue.CancelOrder(context.Background(), id); err != nil {
		t.Fatalf("complete own-family read proves absent but cancellation never resolves: %v", err)
	}
	if len(h.svc.Venue.Mutations()) != before {
		t.Fatal("absent order should need no second mutation")
	}
}
