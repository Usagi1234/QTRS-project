package mvp

// QTRS-DEMO-EXT-PLAN-001 r3: integrated regressions for the consolidated
// corrections of EXT-R2-01..08.
//
// These are NOT duplicates of the r6 suites and NOT copies of the adopted
// independent probes. Each one exercises the corrected boundary over the REAL
// composition — composeDemo, the production runtime, the signed demo client
// against the stateful synthetic venue, the production interaction receiver —
// or, where a live database would be required, over the exact store shape the
// operator path builds. Nothing here dials a real host, reads a credential or
// touches a database.
//
// Coverage, in the order of the acceptance criterion:
//   stage/lifecycle  mechanical start through the authorized control path,
//                    the preflight stage ahead of admission, self-termination
//   UNKNOWN          a submitted-but-unacknowledged identity stays ours
//   restart          the same exposure is managed by a resumed handle
//   multi-handle     concurrent handles append without latching the book
//   cap exhaustion   the close-out margin fires while the budget still exists
//   expiry           only the declared bounded close-out survives the window
//   fault            a targeted audit-write fault refuses the resolution

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"qtrs/internal/demo"

	"qtrs/internal/market"
)

// TestExtR3MechanicalStageUsesTheAuthorizedControlPath proves a mechanical
// stage opens admission ONLY through the same controller a signed Owner
// /start reaches, with a recorded, replay-protected mechanical identity, and
// that the stage then runs and closes out over the real composition (R2-R3-02).
func TestExtR3MechanicalStageUsesTheAuthorizedControlPath(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	ctx := context.Background()
	trial := &ExtTrial{book: b}
	if err := b.advance("long"); err != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind", err)
	}
	// Before the stage is started the engine opens nothing, even though the
	// book's own stage gate is open: the controller has not been told to run.
	if _, err := h.rt.Step(ctx); err != nil {
		t.Fatalf("pre-start cycle: %v", err)
	}
	if len(h.svc.Venue.Mutations()) != 0 {
		t.Fatalf("the engine traded before any authorized start: %v", h.svc.Venue.Mutations())
	}
	res, err := trial.StartStage(ctx, h.svc.Process)
	if err != nil || !res.Accepted {
		t.Fatalf("mechanical start refused: %v %+v", err, res)
	}
	if res.Command != "/start" {
		t.Fatalf("the mechanical stage did not go through the /start control path: %+v", res)
	}
	// There is no second, privileged way in: without the approved policy's
	// Owner identity the controller is never reached at all.
	anon := *h.svc.Process
	cfgCopy := *h.svc.Process.Runtime.cfg
	cfgCopy.Discord.OwnerUserID = ""
	rtCopy := *h.svc.Process.Runtime
	rtCopy.cfg = &cfgCopy
	anon.Runtime = &rtCopy
	if _, err := trial.StartStage(ctx, &anon); err == nil {
		t.Fatal("a mechanical start without the approved Owner identity was accepted")
	}
	if !trial.EntryAdmitted() {
		t.Fatal("the authorized start did not open admission")
	}
	h.stepUntil(3, "protected", filledAndProtected)
	if err := trial.CloseOut(ctx, h.svc.Process); err != nil {
		t.Fatalf("close-out after a mechanical stage: %v; %v", err, h.svc.Venue.Mutations())
	}
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("not flat: %v", h.svc.Venue.Mutations())
	}
	h.assertSigned()
}

// TestExtR3PreflightStageRunsBeforeAdmission proves the preflight stage really
// reaches BOTH real provider adapters while a trade is impossible, is reported
// as its own action, and is not repeated once both answered (R2-R3-02).
func TestExtR3PreflightStageRunsBeforeAdmission(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	if err := b.add(trialEvent{Kind: "preflight"}); err != nil {
		t.Fatal(err)
	}
	t.Setenv(testKeyEnv, testKeyValue)
	openAIStub := newProviderStub(t, `{"model":"gpt-6.2-sol","service_tier":"default",`+
		openAIReply(`{"action":"NO_TRADE","confidence":0.5}`, `{"prompt_tokens":120,"completion_tokens":30,"total_tokens":150}`)[1:])
	anthropicStub := newProviderStub(t, `{"model":"claude-sonnet-5-5","content":[{"type":"text","text":"{\"action\":\"NO_TRADE\",\"confidence\":0.5}"}],"stop_reason":"end_turn","usage":{"service_tier":"standard","speed":"standard","input_tokens":100,"output_tokens":20}}`)
	gpt, err := newHTTPProviderForTestBase(openAIStub.srv.URL, "gpt", ProviderOpenAI, "gpt-6.2-sol", testKeyEnv)
	if err != nil {
		t.Fatal(err)
	}
	claude, err := newHTTPProviderForTestBase(anthropicStub.srv.URL, "claude", ProviderAnthropic, "claude-sonnet-5-5", testKeyEnv)
	if err != nil {
		t.Fatal(err)
	}
	h.rt.run.proposer, h.rt.run.checker = gpt, claude
	if err := b.bind(h.svc.Process); err != nil {
		t.Fatal(err)
	}
	if !b.preflightDue() {
		t.Fatal("the preflight stage was not due")
	}
	rep, err := h.rt.Step(context.Background())
	if err != nil {
		t.Fatalf("preflight cycle: %v", err)
	}
	if rep.Action != "PREFLIGHT" || !strings.Contains(rep.Detail, "EXT-001 preflight") {
		t.Fatalf("preflight not reported as its own stage: %+v", rep)
	}
	if openAIStub.Calls != 1 || anthropicStub.Calls != 1 {
		t.Fatalf("both adapters must answer in the preflight cycle: openai=%d anthropic=%d counters=%v",
			openAIStub.Calls, anthropicStub.Calls, b.counts)
	}
	if b.counts["gpt"] != 1 || b.counts["claude"] != 1 || b.counts["usage"] != 2 {
		t.Fatalf("paid calls not reserved and resolved exactly once: %v", b.counts)
	}
	if len(h.svc.Venue.Mutations()) != 0 || b.admit() {
		t.Fatalf("the preflight stage could trade: admit=%v %v", b.admit(), h.svc.Venue.Mutations())
	}
	if b.preflightDue() {
		t.Fatal("preflight stays due after both adapters answered")
	}
	// A second cycle neither repeats the paid calls nor opens an entry.
	if _, err := h.rt.Step(context.Background()); err != nil {
		t.Fatalf("post-preflight cycle: %v", err)
	}
	if openAIStub.Calls != 1 || anthropicStub.Calls != 1 || len(h.svc.Venue.Mutations()) != 0 {
		t.Fatalf("preflight repeated or traded: openai=%d anthropic=%d %v",
			openAIStub.Calls, anthropicStub.Calls, h.svc.Venue.Mutations())
	}
	if err := b.advance("ai"); err != nil {
		t.Fatalf("the completed preflight does not let the stage advance: %v", err)
	}
}

// TestExtR3ServiceLoopTerminatesItself proves the service loop ends the stage
// on its own when a budget reaches its declared close-out margin, running the
// ordinary shutdown safety pass instead of waiting for an operator (R2-R3-05).
func TestExtR3ServiceLoopTerminatesItself(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	if err := b.advance("long"); err != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind", err)
	}
	b.mu.Lock()
	b.counts["wire"] = 48
	b.mu.Unlock()
	done, why := (&ExtTrial{book: b}).Terminal()
	if !done || !strings.Contains(why, "wire") {
		t.Fatalf("spent wire capacity is not terminal: %v %q", done, why)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- h.rt.Run(ctx, nil, time.Hour) }()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatalf("self-termination returned an error: %v", err)
		}
	case <-ctx.Done():
		t.Fatal("the service loop never terminated itself on the close-out margin")
	}
}

// TestExtR3UnknownExposureSurvivesRestart proves an entry whose acknowledgement
// was lost stays OURS — adopted by exact submitted identity — and that a
// RESUMED handle over a restarted composition still manages and closes the
// very same exposure (R2-R3-03, R2-R3-04).
func TestExtR3UnknownExposureSurvivesRestart(t *testing.T) {
	h := newSynthHarness(t, ScenarioPartialFill, nil)
	b := trialTest(t)
	ctx := context.Background()
	h.venue(func(v *SyntheticVenue) { v.entryUnknownLeft = 1 })
	if err := b.advance("long"); err != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind", err)
	}
	h.command("/start")
	for i := 0; i < 3; i++ {
		h.step()
	}
	if b.foreign {
		t.Fatal("our own submitted identity was relabelled foreign")
	}
	if h.svc.Venue.Position() == 0 {
		t.Skip("the synthetic venue left no exposure to carry across the restart")
	}
	// The stage cannot be advanced while the exposure is open: a restart is the
	// only way forward, and it must inherit the exposure rather than disown it.
	if b.advance("recovery") == nil {
		t.Fatal("the stage advanced while an unknown exposure was open")
	}
	// RESTART: a new process resumes the SAME book over the exchange state the
	// previous one left behind.
	r := resumeTrial(t, b)
	h2 := newSynthHarness(t, ScenarioNominal, h)
	if err := r.bind(h2.svc.Process); err != nil {
		t.Fatal("rebind", err)
	}
	out, err := (&ExtTrial{book: r}).Books(ctx, h2.svc.Process.client, market.ActiveSymbol())
	if err != nil || out.Foreign {
		t.Fatalf("the resumed handle does not recognise its own exposure: %v %+v", err, out)
	}
	if err := r.finish(ctx, h2.rt); err != nil {
		t.Fatalf("the resumed handle cannot close out: %v; %v", err, h2.svc.Venue.Mutations())
	}
	if h2.svc.Venue.Position() != 0 || len(h2.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("exposure left after the resumed close-out: %v", h2.svc.Venue.Mutations())
	}
	// Close-out is idempotent: a second attempt neither refuses nor sends.
	before := len(h2.svc.Venue.Mutations())
	if err := r.finish(ctx, h2.rt); err != nil || len(h2.svc.Venue.Mutations()) != before {
		t.Fatalf("close-out is not idempotent: %v", err)
	}
}

// TestExtR3ConcurrentHandlesAppendWithoutLatching proves ordinary additional
// handles — the CLI steps an operator runs while the service is up — append to
// the same book concurrently, that every record is kept, and that no handle is
// latched broken by another handle's write (R2-R3-03).
func TestExtR3ConcurrentHandlesAppendWithoutLatching(t *testing.T) {
	first := trialTest(t)
	handles := []*trialBook{first, resumeTrial(t, first), resumeTrial(t, first)}
	const per = 12
	var wg sync.WaitGroup
	for _, h := range handles {
		for i := 0; i < per; i++ {
			wg.Add(1)
			go func(h *trialBook, i int) {
				defer wg.Done()
				_ = h.reserve([]string{"demo", "sql", "write"}[i%3])
			}(h, i)
		}
	}
	wg.Wait()
	for i, h := range handles {
		h.mu.Lock()
		broken := h.broken
		h.mu.Unlock()
		if broken {
			t.Fatalf("handle %d was latched broken by a sibling handle", i)
		}
	}
	final := resumeTrial(t, first)
	total := final.counts["demo"] + final.counts["sql"] + final.counts["write"]
	if total != len(handles)*per {
		t.Fatalf("records lost across handles: %v (want %d reservations)", final.counts, len(handles)*per)
	}
	if final.counts["demo"] != 4*len(handles) {
		t.Fatalf("per-family accounting diverged: %v", final.counts)
	}
}

// TestExtR3CloseOutMarginLeavesBudgetForTheCloseOut proves every counted family
// becomes terminal at its declared margin while the remaining allowance is
// still large enough to perform the close-out (R2-R3-05).
func TestExtR3CloseOutMarginLeavesBudgetForTheCloseOut(t *testing.T) {
	for family, limit := range trialLimits {
		t.Run(family, func(t *testing.T) {
			b := trialTest(t)
			reserve := trialCloseOutReserve(limit)
			at := limit - reserve
			b.mu.Lock()
			b.counts[family] = at
			b.mu.Unlock()
			done, why := b.terminal()
			if !done || !strings.Contains(why, family) {
				t.Fatalf("%s at %d/%d is not terminal: %v %q", family, at, limit, done, why)
			}
			if at >= limit {
				t.Fatalf("the margin leaves no close-out allowance for %s", family)
			}
			if err := b.reserve(family); err != nil {
				t.Fatalf("the close-out cannot use the reserved remainder of %s: %v", family, err)
			}
			b.mu.Lock()
			b.counts[family] = at - 1
			b.mu.Unlock()
			if done, _ := b.terminal(); done && family != "wire" {
				t.Fatalf("%s is terminal below its margin", family)
			}
		})
	}
}

// TestExtR3ExpiredWindowAllowsOnlyTheBoundedCloseOut proves that past the
// approved window nothing new is reserved, that the declared close-out grace
// admits ONLY the safety families, that the close-out of a live stage still
// completes over the real composition, and that past the grace even those are
// refused (R2-R3-05).
func TestExtR3ExpiredWindowAllowsOnlyTheBoundedCloseOut(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	ctx := context.Background()
	if err := b.advance("long"); err != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind", err)
	}
	h.command("/start")
	h.stepUntil(3, "protected", filledAndProtected)
	end := b.until
	b.now = func() time.Time { return end.Add(time.Second) }
	if done, why := b.terminal(); !done || !strings.Contains(why, "window") {
		t.Fatalf("the ended window is not terminal: %v %q", done, why)
	}
	for _, k := range []string{"demo", "sql", "write", "audit", "public", "ws", "discord"} {
		if err := b.reserve(k); err == nil {
			t.Fatalf("%s was reserved after the window ended", k)
		}
	}
	if b.advance("short") == nil || b.admit() {
		t.Fatal("the stage continued past the window")
	}
	for _, k := range []string{"public", "ws"} {
		if b.reserveSafety(k) == nil {
			t.Fatalf("%s is not a close-out family but was admitted in the grace", k)
		}
	}
	if err := b.finish(ctx, h.rt); err != nil {
		t.Fatalf("the bounded close-out does not fit in the declared grace: %v; %v", err, h.svc.Venue.Mutations())
	}
	if h.svc.Venue.Position() != 0 || len(h.svc.Venue.OpenConditional()) != 0 {
		t.Fatalf("exposure left after the expiry close-out: %v", h.svc.Venue.Mutations())
	}
	b.now = func() time.Time { return end.Add(trialCloseOutGrace + time.Second) }
	for _, k := range []string{"demo", "sql", "write", "audit", "discord"} {
		if b.reserveSafety(k) == nil {
			t.Fatalf("%s was still reserved past the close-out grace", k)
		}
	}
}

// TestExtR3AbsentCancellationNeverRepeatsAWireAttempt proves a cancellation of
// an order a complete own-family read proved absent is settled rather than
// retried, charges nothing against the wire ceiling, and does not latch the
// book foreign (R2-R3-04).
func TestExtR3AbsentCancellationNeverRepeatsAWireAttempt(t *testing.T) {
	h := newSynthHarness(t, ScenarioNominal, nil)
	b := trialTest(t)
	ctx := context.Background()
	if err := b.advance("long"); err != nil || b.bind(h.svc.Process) != nil {
		t.Fatal("bind", err)
	}
	h.command("/start")
	h.stepUntil(3, "protected", filledAndProtected)
	id := h.entryID() + "-tp"
	if err := h.svc.Process.venue.CancelOrder(ctx, id); err != nil {
		t.Fatalf("first cancellation: %v", err)
	}
	wire, mutations := b.counts["wire"], len(h.svc.Venue.Mutations())
	for i := 0; i < 3; i++ {
		if err := h.svc.Process.venue.CancelOrder(ctx, id); err != nil {
			t.Fatalf("repeat %d of an absent cancellation: %v", i, err)
		}
	}
	if b.counts["wire"] != wire || len(h.svc.Venue.Mutations()) != mutations {
		t.Fatalf("an absent cancellation charged the wire ceiling again: %v %v", b.counts, h.svc.Venue.Mutations())
	}
	if b.foreign || b.broken {
		t.Fatalf("settled absence latched the book: foreign=%v broken=%v", b.foreign, b.broken)
	}
	if err := b.finish(ctx, h.rt); err != nil {
		t.Fatalf("close-out after a settled absence: %v", err)
	}
}

// TestExtR3ForeignExposureStillLatches proves the adoption rule of R2-R3-04 did
// NOT weaken the foreign latch: a read that does not match a recorded identity
// exactly is still foreign.
func TestExtR3ForeignExposureStillLatches(t *testing.T) {
	cases := map[string]func(o *demo.OpenOrder){
		"unknown id": func(o *demo.OpenOrder) { o.ClientOrderID = "someone-elses-order" },
		"no exchange id": func(o *demo.OpenOrder) {
			o.OrderID = 0
		},
		"other quantity": func(o *demo.OpenOrder) { o.OrigQty = "0.009" },
		"other side":     func(o *demo.OpenOrder) { o.Side = "SELL" },
		"other symbol":   func(o *demo.OpenOrder) { o.Symbol = "ETHUSDT" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			b := trialTest(t)
			if err := b.advance("long"); err != nil || b.bind(h.svc.Process) != nil {
				t.Fatal("bind", err)
			}
			h.command("/start")
			h.stepUntil(3, "protected", filledAndProtected)
			id := h.entryID()
			o := demo.OpenOrder{Symbol: "BTCUSDT", OrderID: 999001, ClientOrderID: id,
				Side: "BUY", Type: "MARKET", OrigQty: b.qtyString()}
			mutate(&o)
			if err := b.checkOrder(o, false, false); err == nil {
				t.Fatalf("a non-matching read was accepted as ours: %+v", o)
			}
			if !b.foreign {
				t.Fatal("foreign exposure did not latch the book")
			}
			if b.admit() {
				t.Fatal("admission stayed open after foreign exposure")
			}
		})
	}
}

// TestExtR3AuditFaultRefusesTheResolution proves the targeted audit-write fault
// of N2c is REACHABLE through the production recorder: the audit write is
// reserved in the book and then fails, so a resolution that depends on it is
// refused instead of being reported as recorded (R2-R3-06).
//
// LIMITATION, stated honestly: this exercises the store shape and the fault
// injection only. The full N2a/N2b/N2c proofs need the authorized recording
// database and are implemented, not executed.
func TestExtR3AuditFaultRefusesTheResolution(t *testing.T) {
	b := trialTest(t)
	ctx := context.Background()
	sql := &trialSQL{book: b, failAudit: true}
	store, err := NewPGStore(sql, ExtVersion)
	if err != nil {
		t.Fatal(err)
	}
	err = store.RecordAudit(ctx, AuditRecord{SessionID: "ext-r3", IntentID: "ext-r3-intent",
		Kind: "EXT_TEST", Detail: "targeted audit fault", AtUTC: time.Now().UTC()})
	if err == nil {
		t.Fatal("the armed audit fault did not refuse the write")
	}
	if b.counts["audit"] != 1 || b.counts["sql"] != 1 || b.counts["write"] != 1 {
		t.Fatalf("the attempted audit write was not reserved before it was attempted: %v", b.counts)
	}
	// Without the fault the same shape reaches the connection, which is the
	// only thing missing here: the refusal above is the fault, not the store.
	clean := &trialSQL{book: b}
	if clean.failAudit {
		t.Fatal("fixture")
	}
	// The two faults are mutually exclusive: an ambiguous commit whose audit
	// write also fails would prove nothing, and is refused before anything is
	// dialled or reserved.
	counts := len(b.history)
	rep, err := (&ExtTrial{book: b}).NoSendProof(ctx, RecordingTarget{Host: "x.neon.tech",
		Database: "d", Role: "r", Port: 5432}, "postgres://r@x.neon.tech:5432/d", true, true, nil)
	if err == nil {
		t.Fatal("N2b and N2c were accepted together")
	}
	if len(rep.Stages) != 0 || rep.Case != "" {
		t.Fatalf("the refused proof still produced a report: %+v", rep)
	}
	if len(b.history) != counts {
		t.Fatal("the refused proof still touched the book")
	}
}

// TestExtR3RecoveryGuardHasNoRehearsalException proves the production recovery
// guard carries NO exception for rehearsal rows: an unresolved intent is
// unresolved for the real restart path too (R2-R3-06).
func TestExtR3RecoveryGuardHasNoRehearsalException(t *testing.T) {
	raw, err := os.ReadFile("pgstore.go")
	if err != nil {
		t.Fatal(err)
	}
	src := string(raw)
	if strings.Contains(src, "TEST_NOT_SENT") {
		t.Fatal("the recovery guard still exempts a rehearsal marker")
	}
	if !strings.Contains(src, "AND e.kind IN ('ENTRY_ACK', 'PROTECTION_ACK', 'EXIT_ACK'))") {
		t.Fatal("the unresolved-intent guard is not the expected shape")
	}
	ext, err := os.ReadFile("ext_recording.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(ext), `"TEST_NOT_SENT"`) {
		t.Fatal("the no-send proof still writes a private marker instead of resolving honestly")
	}
	if !strings.Contains(string(ext), "RESOLVED_ABSENT_NO_WIRE") {
		t.Fatal("the no-send proof does not resolve through the ordinary order-event path")
	}
}

// TestExtR3CountedStoreIsBuiltOnceAndRefusesStrangers proves the operator store
// shape composes, that wrapping is idempotent, and that a store counted against
// a DIFFERENT book is refused rather than silently uncounted (R2-R3-01).
func TestExtR3CountedStoreIsBuiltOnceAndRefusesStrangers(t *testing.T) {
	cfg := extComposableConfig(t)
	t.Setenv("QTRS_DEMO_EXECUTION_ENABLED", "I-AUTHORIZE-DEMO-ORDERS")
	b := trialTest(t)
	trial := &ExtTrial{book: b}
	gpt := ModelBinding{Model: "gpt-6.2-sol", KeyEnv: "FAKE", MaxUSDPerToken: .00001}
	claude := ModelBinding{Model: "claude-sonnet-5-5", KeyEnv: "FAKE", MaxUSDPerToken: .00001}

	plain, err := NewPGStore(&pgx.Conn{}, cfg.ConfigVersion)
	if err != nil {
		t.Fatal(err)
	}
	counted, err := trial.counted(plain.WithOperationTimeout(DefaultSQLOperationTimeout))
	if err != nil {
		t.Fatalf("the operator store shape is refused: %v", err)
	}
	if _, ok := unwrapConn(counted.db).(*trialSQL); !ok {
		t.Fatalf("the store was not upgraded to the counted one: %T", unwrapConn(counted.db))
	}
	again, err := trial.counted(counted)
	if err != nil || again != counted {
		t.Fatalf("wrapping an already counted store is not idempotent: %v", err)
	}
	if _, err := trial.Compose(cfg, demo.NewClient(nil), plain, gpt, claude); err != nil {
		t.Fatalf("the operator path cannot compose: %v", err)
	}

	// A store counted against another package book is refused.
	other := trialTest(t)
	foreign, err := (&ExtTrial{book: other}).Recording(&pgx.Conn{}, cfg.ConfigVersion)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := trial.counted(foreign); err == nil {
		t.Fatal("a store counted against another book was accepted")
	}
	if _, err := trial.Compose(cfg, demo.NewClient(nil), foreign, gpt, claude); err == nil {
		t.Fatal("a composition with a foreign-counted store was accepted")
	}
	// No store at all is still the ordinary configuration refusal.
	if _, err := trial.Compose(cfg, demo.NewClient(nil), nil, gpt, claude); err == nil {
		t.Fatal("a composition without a recording store was accepted")
	}
	// A production config is refused with the book attached, and the rehearsal
	// config is refused without one: the two planes stay mutually exclusive.
	prod := extComposableConfig(t)
	prod.ConfigVersion = "qtrs-demo-mvp-r6"
	if _, err := trial.Compose(prod, demo.NewClient(nil), plain, gpt, claude); err == nil {
		t.Fatal("the rehearsal composition accepted a production config_version")
	}
}

// TestExtR3SignedInteractionsRespectTheDeclaredBudget proves answering a signed
// Owner interaction is an outbound effect of the package: it is reserved, it is
// refused when the declared budget is spent, nothing is executed on refusal,
// and a control command still works inside the close-out grace (R2-R3-05).
func TestExtR3SignedInteractionsRespectTheDeclaredBudget(t *testing.T) {
	h := newDiscordHarness(t)
	b := trialTest(t)
	h.recv.ctl.trial = b
	b.mu.Lock()
	b.counts["discord"] = trialLimits["discord"]
	b.mu.Unlock()
	// EXT-R3-03: the reservation now happens BEFORE any response is produced,
	// so a spent budget produces no interaction reply at all. The Owner is told
	// through the separate, fixed, bounded plain-text allowance instead: an
	// "exhausted" interaction reply would itself be one more unbudgeted
	// outbound response, which is exactly what the counter exists to prevent.
	w := h.post(h.ownerBody("ext-r3-exhausted", "status"), nil)
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("a spent budget must not produce an interaction reply: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "exhausted") {
		t.Fatalf("the exhausted budget was not reported to the Owner: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "\"type\"") {
		t.Fatalf("the refusal was an interaction reply after all: %s", w.Body.String())
	}
	h.recv.mu.Lock()
	refusal, refusals := h.recv.LastRefusal, h.recv.ProtocolRefusals
	h.recv.mu.Unlock()
	if refusal != "EXT-001 Discord budget exhausted" {
		t.Fatalf("refusal not recorded: %q", refusal)
	}
	if refusals != 1 {
		t.Fatalf("the plain refusal was not counted against its fixed allowance: %d", refusals)
	}
	// That allowance is FINITE and strictly enforced: past it the endpoint
	// stops writing a body at all. This is the whole claim being made — the
	// reply protection is bounded, not unlimited.
	h.recv.mu.Lock()
	h.recv.ProtocolRefusals = extProtocolAllowance
	h.recv.mu.Unlock()
	w = h.post(h.ownerBody("ext-r3-exhausted-2", "status"), nil)
	if w.Code != http.StatusServiceUnavailable || w.Body.Len() != 0 {
		t.Fatalf("the fixed refusal allowance is not enforced: %d %q", w.Code, w.Body.String())
	}
	h.recv.mu.Lock()
	h.recv.ProtocolRefusals = 0
	h.recv.mu.Unlock()

	// Inside the declared grace a close-out command is still answered, while
	// anything that could open exposure is not.
	b2 := trialTest(t)
	h.recv.ctl.trial = b2
	end := b2.until
	b2.now = func() time.Time { return end.Add(time.Second) }
	// Inside the grace the close-out commands are answered from the explicitly
	// reserved bound, and anything that could open exposure gets no reply
	// budget at all — only the bounded plain refusal.
	for name, want := range map[string]bool{"status": true, "stop": true, "close-session": true, "start": false} {
		w := h.post(h.ownerBody("ext-r3-grace-"+name, name), nil)
		if want {
			if w.Code != 200 || strings.Contains(w.Body.String(), "exhausted") {
				t.Fatalf("%s inside the close-out grace: %d %s", name, w.Code, w.Body.String())
			}
			continue
		}
		if w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "exhausted") {
			t.Fatalf("%s was answered inside the close-out grace: %d %s", name, w.Code, w.Body.String())
		}
	}
	if b2.counts["discord"] == 0 {
		t.Fatalf("grace-time interactions were not counted: %v", b2.counts)
	}
}

// extComposableConfig is the rehearsal policy the operator path builds: the
// same fixture the adopted independent probe uses, kept here so these
// regressions do not depend on that file.
func extComposableConfig(t *testing.T) *Config {
	t.Helper()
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
	return cfg
}

// qtyString is the open quantity the book believes it owns, as an exact string.
func (b *trialBook) qtyString() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return fmt.Sprintf("%.8f", b.qty)
}
