package mvp

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// ADVERSARIAL TESTS OF THE COMPOSED RUNTIME.
//
// Every test here drives the real NewRuntime through RunLoopback. Nothing is
// re-implemented: the fixtures sit behind the runtime's own ports, so what is
// asserted is the behaviour of the composition that would run live, not of a
// hand-written imitation of it.
//
// No test here opens a socket, reads a credential or touches a database.

func loopbackConfig(t *testing.T) *Config {
	t.Helper()
	cfg, err := LoadConfig("../../configs/demo_mvp.example.yaml")
	if err != nil {
		t.Fatalf("loading the example policy failed: %v", err)
	}
	// THE OFFLINE FX FIXTURE.
	//
	// The example policy deliberately ships NO rate, so admission refuses
	// every entry and says why. That refusal is itself covered by its own
	// tests; the composed lifecycle tests are about what happens AFTER a rate
	// exists, so they supply one here, in the test, labelled as a fixture and
	// observed on the simulated clock. No FX provider is added and nothing is
	// read from anywhere.
	rate := fixtureFXRate
	observed := loopbackAt
	source := "offline-test-fixture"
	cfg.Risk.Capital.FXRateTHBPerUSD = &rate
	cfg.Risk.Capital.FXRateObservedAtUTC = &observed
	cfg.Risk.Capital.FXRateSource = &source
	return cfg
}

var loopbackAt = time.Date(2026, 12, 12, 9, 0, 0, 0, time.UTC)

func mustRunLoopback(t *testing.T, s LoopbackScenario, side EntryAction, cycles int) LoopbackReport {
	t.Helper()
	rep, err := RunLoopback(context.Background(), loopbackConfig(t), s, side, cycles, loopbackAt)
	if err != nil {
		t.Fatalf("scenario %s ended in an error: %v", s, err)
	}
	return rep
}

func countLoopbackCalls(rep LoopbackReport, prefix string) int {
	n := 0
	for _, c := range rep.MutatingCalls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func firstLoopbackIndex(rep LoopbackReport, prefix string) int {
	for i, c := range rep.MutatingCalls {
		if strings.HasPrefix(c, prefix) {
			return i
		}
	}
	return -1
}

// TestEveryLoopbackScenarioIsExercised fails when a scenario is added to the
// enumeration without a test asserting what it must prove. A scenario nobody
// asserts on is a scenario that passes by not being run.
func TestEveryLoopbackScenarioIsExercised(t *testing.T) {
	asserted := map[LoopbackScenario]bool{
		ScenarioNominal:             true,
		ScenarioUnknownEntry:        true,
		ScenarioProtectionRefused:   true,
		ScenarioPartialFill:         true,
		ScenarioStaleFeed:           true,
		ScenarioAIUnavailable:       true,
		ScenarioReadFailure:         true,
		ScenarioRestartWithExposure: true,
	}
	for _, s := range LoopbackScenarios() {
		if !asserted[s] {
			t.Fatalf("scenario %s has no assertion in this file", s)
		}
	}
	if len(asserted) != len(LoopbackScenarios()) {
		t.Fatalf("the assertion map has %d entries for %d scenarios",
			len(asserted), len(LoopbackScenarios()))
	}
}

func TestTheComposedRuntimeProtectsAnEntryInTheSameCycleThatOpensIt(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioNominal, ActionLong, 4)

	entry := firstLoopbackIndex(rep, "SubmitEntry:")
	protect := firstLoopbackIndex(rep, "SubmitProtection:")
	if entry < 0 || protect < 0 {
		t.Fatalf("the runtime neither opened nor protected a position: %v", rep.MutatingCalls)
	}
	if protect != entry+1 {
		t.Fatalf("protection must be the very next venue call after the entry, got %v", rep.MutatingCalls)
	}
	// The cycle that opened the position must also report it protected: a
	// position that waits for the next cycle is an unprotected position.
	var opened bool
	for _, c := range rep.Cycles {
		if c.Action != "OPEN_ENTRY" {
			continue
		}
		opened = true
		if !strings.Contains(c.Detail, "filled and protected") {
			t.Fatalf("the entry cycle did not confirm protection: %s", c.Detail)
		}
	}
	if !opened {
		t.Fatal("no cycle opened an entry")
	}
	if !hasKind(rep.AuditKinds, "PROTECTION_CONFIRMED") {
		t.Fatalf("the recorder never received PROTECTION_CONFIRMED: %v", rep.AuditKinds)
	}
	// A decided CLOSE is recorded as a DECIDED_EXIT, never as an emergency.
	if !hasKind(rep.AuditKinds, "DECIDED_EXIT") {
		t.Fatalf("the decided exit was not recorded: %v", rep.AuditKinds)
	}
	if hasKind(rep.AuditKinds, "EMERGENCY_EXIT") {
		t.Fatalf("a nominal run must not record an emergency exit: %v", rep.AuditKinds)
	}
	if rep.Durable {
		t.Fatal("the loopback recorder is in-memory and must never report durable recording")
	}
}

func TestTheComposedRuntimeNeverResendsAnEntryWithAnUnknownOutcome(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioUnknownEntry, ActionShort, 4)

	// The dangerous case: the venue APPLIED the order and answered UNKNOWN.
	// Every send must carry a distinct client order id, and no id may be sent
	// twice.
	seen := map[string]int{}
	for _, c := range rep.MutatingCalls {
		if strings.HasPrefix(c, "SubmitEntry:") {
			seen[strings.TrimPrefix(c, "SubmitEntry:")]++
		}
	}
	for id, n := range seen {
		if n > 1 {
			t.Fatalf("entry %s was sent %d times after an UNKNOWN outcome", id, n)
		}
	}
	// The position the venue really holds must be adopted and protected, not
	// abandoned because the acknowledgement was lost.
	if firstLoopbackIndex(rep, "SubmitProtection:") < 0 {
		t.Fatalf("the adopted position was never protected: %v", rep.MutatingCalls)
	}
	var reconciled bool
	for _, c := range rep.Cycles {
		if c.Action == "ENSURE_PROTECTION" && strings.Contains(c.Detail, "confirmed") {
			reconciled = true
		}
	}
	if !reconciled {
		t.Fatalf("no cycle confirmed protection for the adopted position: %v", rep.Actions)
	}
}

func TestATerminalProtectionRefusalFlattensAtOnceAndHaltsNewEntries(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioProtectionRefused, ActionLong, 6)

	if n := countLoopbackCalls(rep, "SubmitEntry:"); n != 1 {
		t.Fatalf("after an unprotectable position the runtime opened %d entries; it must open exactly "+
			"one and then stop: %v", n, rep.MutatingCalls)
	}
	if n := countLoopbackCalls(rep, "SubmitProtection:"); n != 1 {
		t.Fatalf("a TERMINAL protection rejection must not be retried, got %d attempts: %v",
			n, rep.MutatingCalls)
	}
	if firstLoopbackIndex(rep, "ClosePosition:") < 0 {
		t.Fatalf("the unprotectable position was never closed: %v", rep.MutatingCalls)
	}
	if !strings.Contains(rep.VenueEnd, "position=FLAT") {
		t.Fatalf("the venue did not end flat: %s", rep.VenueEnd)
	}
	if !hasKind(rep.AuditKinds, "EMERGENCY_EXIT") {
		t.Fatalf("the forced exit was not recorded as an emergency: %v", rep.AuditKinds)
	}
	// The latch: after an emergency exit the session is STOPPED and only the
	// Owner can start it again. Without this the runtime re-entered the exact
	// condition that forced the exit on the next cycle.
	last := rep.Cycles[len(rep.Cycles)-1]
	if last.Status.EmergencyHalt == "" {
		t.Fatal("the emergency halt was not latched and reported")
	}
	if last.Status.ControlState != ControlStopped {
		t.Fatalf("the control state after an emergency exit is %s, not STOPPED", last.Status.ControlState)
	}
	if last.Status.NewEntryAllowed {
		t.Fatal("new entries are still allowed after an emergency exit")
	}
}

func TestOnlyAnOwnerStartClearsTheEmergencyHalt(t *testing.T) {
	cfg := loopbackConfig(t)
	l, err := NewLoopback(cfg, ScenarioProtectionRefused, ActionLong, loopbackAt)
	if err != nil {
		t.Fatalf("composing the loopback failed: %v", err)
	}
	ctx := context.Background()
	if err := l.Prepare(ctx, true); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := l.Runtime.Step(ctx); err != nil {
		t.Fatalf("step: %v", err)
	}
	eng := l.Runtime.Engine()
	if eng.EmergencyHaltReason() == "" {
		t.Fatal("the first cycle did not latch the emergency halt")
	}
	// The decision loop must not be able to clear it for itself: more cycles
	// change nothing.
	for i := 0; i < 3; i++ {
		*l.Clock = l.Clock.Add(l.Runtime.tf)
		if _, err := l.Runtime.Step(ctx); err != nil {
			t.Fatalf("step: %v", err)
		}
	}
	if eng.EmergencyHaltReason() == "" {
		t.Fatal("the halt was cleared without an Owner command")
	}
	cmd := Command{Name: "/start", UserID: cfg.Discord.OwnerUserID, ChannelID: cfg.Discord.ChannelID,
		GuildID: cfg.Discord.GuildID, InteractionID: "clear-1", AtUTC: l.Runtime.now().UTC()}
	res := l.Runtime.Controller().Handle(ctx, cmd)
	if !res.Accepted {
		t.Fatalf("the Owner /start was refused: %s", res.Refusal)
	}
	if eng.EmergencyHaltReason() != "" {
		t.Fatal("an Owner /start must clear the halt")
	}
	if !strings.Contains(res.Message, "emergency halt was cleared") {
		t.Fatalf("the Owner was not told the halt had been cleared: %s", res.Message)
	}
}

func TestProtectionCoversOnlyTheQuantityActuallyFilled(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioPartialFill, ActionShort, 4)

	var protect string
	for _, c := range rep.MutatingCalls {
		if strings.HasPrefix(c, "SubmitProtection:") {
			protect = c
			break
		}
	}
	if protect == "" {
		t.Fatalf("the partially filled position was never protected: %v", rep.MutatingCalls)
	}
	// Half of 0.014 is 0.007. Protecting the ORDERED quantity would leave a
	// reduce-only order larger than the position.
	if !strings.HasSuffix(protect, ":0.00700000") {
		t.Fatalf("protection was sized for the ordered quantity, not the filled one: %s", protect)
	}
	// The resting remainder of the entry must be cancelled before the close,
	// or the position refills from the same order after being flattened.
	cancelEntry := -1
	for i, c := range rep.MutatingCalls {
		if strings.HasPrefix(c, "CancelOrder:") && !strings.HasSuffix(c, "-stop") {
			cancelEntry = i
			break
		}
	}
	closeAt := firstLoopbackIndex(rep, "ClosePosition:")
	if cancelEntry < 0 {
		t.Fatalf("the resting entry remainder was never cancelled: %v", rep.MutatingCalls)
	}
	if closeAt >= 0 && cancelEntry > closeAt {
		t.Fatalf("the entry remainder was cancelled AFTER the close: %v", rep.MutatingCalls)
	}
}

func TestAStaleFeedAdmitsNoEntryAtAll(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioStaleFeed, ActionLong, 4)

	if len(rep.MutatingCalls) != 0 {
		t.Fatalf("a stale feed produced venue mutations: %v", rep.MutatingCalls)
	}
	if len(rep.Cycles) == 0 {
		t.Fatal("no cycle ran")
	}
	for _, c := range rep.Cycles {
		if c.Action != "NO_ENTRY" {
			t.Fatalf("a stale feed allowed the action %s", c.Action)
		}
		if !strings.Contains(c.Detail, "stale") {
			t.Fatalf("the refusal does not name staleness: %s", c.Detail)
		}
		// The window is FULL: the refusal must come from the age check, not
		// from a bar shortage.
		if c.Snapshot.BarsUsed < MinWarmupBars {
			t.Fatalf("the stale window held only %d bars, so this proves the wrong check",
				c.Snapshot.BarsUsed)
		}
		if !c.Status.ExposureManaged {
			t.Fatal("exposure management was reported as disabled")
		}
	}
}

func TestAnUnavailableModelAdmitsNoEntryAndStillManagesExposure(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioAIUnavailable, ActionLong, 4)

	if len(rep.MutatingCalls) != 0 {
		t.Fatalf("an unavailable model produced venue mutations: %v", rep.MutatingCalls)
	}
	for _, c := range rep.Cycles {
		if c.Action != "NO_ENTRY" {
			t.Fatalf("an unavailable model allowed the action %s: %s", c.Action, c.Detail)
		}
		if !c.Status.ExposureManaged {
			t.Fatal("exposure management must remain allowed when the model is down")
		}
		if !c.Gate.ExposureManagementAllowed {
			t.Fatal("the gate withdrew exposure management because the model was down")
		}
	}
}

func TestAFailedExchangeReadStopsTheRuntimeBeforeAnyOrder(t *testing.T) {
	rep, err := RunLoopback(context.Background(), loopbackConfig(t), ScenarioReadFailure, ActionLong, 4,
		loopbackAt)
	if err == nil {
		t.Fatal("a failed exchange read must stop the run, not be ignored")
	}
	if len(rep.MutatingCalls) != 0 {
		t.Fatalf("an order was sent on an unproven exchange state: %v", rep.MutatingCalls)
	}
	if !strings.Contains(rep.Failed, "read failure") {
		t.Fatalf("the trace does not report the read failure: %q", rep.Failed)
	}
}

func TestARestartProtectsOrInvoluntarilyExitsAnOrphanPositionWhileStopped(t *testing.T) {
	rep := mustRunLoopback(t, ScenarioRestartWithExposure, ActionLong, 4)

	if n := countLoopbackCalls(rep, "SubmitEntry:"); n != 0 {
		t.Fatalf("a restart opened %d new entries before any /start", n)
	}
	// The position was adopted with no recorded stop plan, so no protective
	// order can be built for it. The only safe remaining action is to close
	// it — and it must happen while the control session is STOPPED.
	if firstLoopbackIndex(rep, "ClosePosition:") < 0 {
		t.Fatalf("an unprotectable orphan position was left open: %v", rep.MutatingCalls)
	}
	if !strings.Contains(rep.VenueEnd, "position=FLAT") {
		t.Fatalf("the venue did not end flat: %s", rep.VenueEnd)
	}
	if !hasKind(rep.AuditKinds, "EMERGENCY_EXIT") {
		t.Fatalf("the involuntary exit was not recorded: %v", rep.AuditKinds)
	}
	for _, c := range rep.Cycles {
		if c.Status.ControlState != ControlStopped {
			t.Fatalf("the control state became %s without an Owner command", c.Status.ControlState)
		}
	}
}

// TestTheRuntimeInvokesTheMaintenanceThatR1NeverCalled proves the day roll,
// the session expiry and the periodic reconciliation are actually driven by the
// decision loop. r1 shipped all three as functions nothing ever called.
func TestTheRuntimeInvokesTheMaintenanceThatR1NeverCalled(t *testing.T) {
	cfg := loopbackConfig(t)
	// Start before UTC midnight so the cycles cross it.
	at := time.Date(2026, 12, 12, 23, 50, 0, 0, time.UTC)
	l, err := NewLoopback(cfg, ScenarioNominal, ActionLong, at)
	if err != nil {
		t.Fatalf("composing the loopback failed: %v", err)
	}
	ctx := context.Background()
	if err := l.Prepare(ctx, true); err != nil {
		t.Fatalf("prepare: %v", err)
	}
	eng := l.Runtime.Engine()
	// Money the SESSION has lost, booked before midnight. The UTC day resets;
	// the session does not.
	acc := eng.Accounting()
	acc.ApplyRealized(-4, 1, 0.5)
	eng.SetAccounting(acc)
	if got := eng.Accounting().DayRealizedQuote; got != -4 {
		t.Fatalf("the day base did not take the realized loss: %v", got)
	}

	before := l.Bars.Calls
	reconciledBefore := eng.Prerequisites().ReconciledUTC

	// Drive past midnight.
	for i := 0; i < 4; i++ {
		if _, err := l.Runtime.Step(ctx); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		*l.Clock = l.Clock.Add(15 * time.Minute)
	}
	if l.Clock.Day() != 13 {
		t.Fatalf("the test clock did not cross midnight: %s", l.Clock)
	}

	after := eng.Accounting()
	// The day base must no longer hold the money lost BEFORE midnight. It may
	// hold what the cycles after midnight booked, and nothing more.
	if after.DayRealizedQuote <= -4 {
		t.Fatalf("the UTC day roll kept the pre-midnight realized loss: %v", after.DayRealizedQuote)
	}
	if after.DayFeesQuote >= 1 {
		t.Fatalf("the UTC day roll kept the pre-midnight fees: %v", after.DayFeesQuote)
	}
	if after.DayFundingQuote >= 0.5 {
		t.Fatalf("the UTC day roll kept the pre-midnight funding: %v", after.DayFundingQuote)
	}
	// The SESSION base must keep every one of them: a session does not end at
	// midnight, and the two bases are not interchangeable.
	if after.RealizedQuote > -4 {
		t.Fatalf("the day roll discarded the session realized loss: %v", after.RealizedQuote)
	}
	if after.FeesQuote < 1 {
		t.Fatalf("the day roll discarded session fees: %v", after.FeesQuote)
	}
	if after.FundingQuote < 0.5 {
		t.Fatalf("the day roll discarded session funding: %v", after.FundingQuote)
	}
	// Periodic reconciliation ran: the prerequisite read time advanced.
	if !eng.Prerequisites().ReconciledUTC.After(reconciledBefore) {
		t.Fatal("the runtime never reconciled again after start-up")
	}
	if l.Bars.Calls <= before {
		t.Fatal("the runtime never re-read the bar window")
	}
}

func TestTheRuntimeRefusesToComposeWithoutItsPorts(t *testing.T) {
	cfg := loopbackConfig(t)
	bars := NewFixtureBars(nil)
	cases := map[string]RuntimeOptions{
		"no config":   {REST: bars, Venue: NewSimVenue(), Recorder: NewMemoryStore(), Quotes: &FixtureQuotes{}},
		"no REST":     {Config: cfg, Venue: NewSimVenue(), Recorder: NewMemoryStore(), Quotes: &FixtureQuotes{}},
		"no venue":    {Config: cfg, REST: bars, Recorder: NewMemoryStore(), Quotes: &FixtureQuotes{}},
		"no recorder": {Config: cfg, REST: bars, Venue: NewSimVenue(), Quotes: &FixtureQuotes{}},
		"no quotes":   {Config: cfg, REST: bars, Venue: NewSimVenue(), Recorder: NewMemoryStore()},
	}
	for name, o := range cases {
		if _, err := NewRuntime(o); err == nil {
			t.Fatalf("the runtime composed with %s", name)
		}
	}
}

// TestTerminalProtectionFailureClassification pins the rule that decides
// whether the runtime flattens at once or waits out the configured bound.
func TestTerminalProtectionFailureClassification(t *testing.T) {
	l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatalf("composing the loopback failed: %v", err)
	}
	r := l.Runtime
	if !r.terminalProtectionFailure(&VenueRejection{Code: -2021, Terminal: true}) {
		t.Fatal("a typed terminal rejection must be treated as terminal")
	}
	if !r.terminalProtectionFailure(ErrNoStopPlanned) {
		t.Fatal("an exposure with no buildable stop must be treated as terminal")
	}
	if r.terminalProtectionFailure(&VenueRejection{Code: -1003, Terminal: false}) {
		t.Fatal("a typed retryable rejection must NOT be treated as terminal")
	}
	if r.terminalProtectionFailure(ErrUnknownAck) {
		t.Fatal("an UNKNOWN outcome must NOT be treated as terminal")
	}
	if r.terminalProtectionFailure(errors.New("connection reset by peer")) {
		t.Fatal("an opaque transport error must NOT be treated as terminal")
	}
}

func hasKind(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
