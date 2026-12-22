package mvp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// mutableHarness is a harness whose clock the test can advance.
type mutableHarness struct {
	*harness
	clock time.Time
}

func newMutableHarness(t *testing.T) *mutableHarness {
	t.Helper()
	cfg, _, _, acc, pre, h := readyState(t)
	venue := NewSimVenue()
	store := NewMemoryStore()
	mh := &mutableHarness{clock: fixedNow}
	eng, err := NewEngine(cfg, venue, store, func() time.Time { return mh.clock })
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	eng.SetPrerequisites(pre)
	eng.SetAccounting(acc)
	// A process always begins STOPPED, as a restart does: a test that wants a
	// live session issues /start explicitly.
	h.ControlState = ControlStopped
	eng.SetHealth(h)
	ctl, err := NewController(cfg, eng, func() time.Time { return mh.clock })
	if err != nil {
		t.Fatalf("NewController: %v", err)
	}
	plan, err := PlanSubmission(cfg, ActionLong, baseQuote(goldPx), FixtureCapital(cfg, fixedNow), fixedNow)
	if err != nil {
		t.Fatalf("PlanSubmission: %v", err)
	}
	mh.harness = &harness{cfg: cfg, venue: venue, store: store, eng: eng, ctl: ctl, plan: plan,
		gate: Gate{NewEntryAllowed: true, ExposureManagementAllowed: true}, now: fixedNow}
	return mh
}

// owner builds an Owner command as a transport would deliver it: every
// delivery carries its OWN unique interaction id. Re-sending the SAME value is
// what a replay looks like, and that is tested separately.
func (h *harness) owner(name string) Command {
	h.deliveries++
	return Command{
		Name: name, UserID: h.cfg.Discord.OwnerUserID, ChannelID: h.cfg.Discord.ChannelID,
		InteractionID: fmt.Sprintf("interaction-%d", h.deliveries), AtUTC: h.now,
	}
}

func TestOnlyTheOwnerIdentityInTheConfiguredChannelMayControlTheSession(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	wrongUser := h.owner("/start")
	wrongUser.UserID = "someone-else"
	r := h.ctl.Handle(ctx, wrongUser)
	if r.Accepted || !strings.Contains(r.Refusal, "Owner identity") {
		t.Fatalf("a non-Owner must be refused: %+v", r)
	}

	wrongChannel := h.owner("/start")
	wrongChannel.ChannelID = "another-channel"
	r = h.ctl.Handle(ctx, wrongChannel)
	if r.Accepted || !strings.Contains(r.Refusal, "configured channel") {
		t.Fatalf("the right Owner in the wrong channel must be refused: %+v", r)
	}

	// A refusal must not echo the configured identity or channel back to an
	// unauthorized caller.
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	for _, secret := range []string{h.cfg.Discord.OwnerUserID, h.cfg.Discord.ChannelID} {
		if strings.Contains(string(body), secret) {
			t.Fatalf("a refusal must not echo %q: %s", secret, body)
		}
	}
	if len(h.ctl.Refusals) != 2 {
		t.Fatalf("both refusals must be recorded, got %v", h.ctl.Refusals)
	}
	if h.eng.Accounting().SessionID != "" {
		t.Fatal("an unauthorized command may not open a session")
	}
}

func TestAnUnknownCommandIsRefused(t *testing.T) {
	h := newHarness(t)
	r := h.ctl.Handle(context.Background(), h.owner("/liquidate-everything"))
	if r.Accepted || !strings.Contains(r.Refusal, "unknown control command") {
		t.Fatalf("an unknown command must be refused: %+v", r)
	}
}

func TestDuplicateStartAndStopAreIdempotent(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()

	first := h.ctl.Handle(ctx, h.owner("/start"))
	if !first.Accepted {
		t.Fatalf("/start: %+v", first)
	}
	session := first.Status.SessionID
	second := h.ctl.Handle(ctx, h.owner("/start"))
	if !second.Accepted {
		t.Fatalf("a duplicate /start must be accepted: %+v", second)
	}
	if !strings.Contains(second.Message, "already STARTED") {
		t.Fatalf("the duplicate must say it changed nothing: %q", second.Message)
	}
	if second.Status.SessionID != session {
		t.Fatalf("a duplicate /start must not open a second session: %q then %q",
			session, second.Status.SessionID)
	}

	if r := h.ctl.Handle(ctx, h.owner("/stop")); !r.Accepted {
		t.Fatalf("/stop: %+v", r)
	}
	if r := h.ctl.Handle(ctx, h.owner("/stop")); !r.Accepted {
		t.Fatalf("a duplicate /stop must be accepted: %+v", r)
	}
	if h.eng.Health().ControlState != ControlStopped {
		t.Fatal("the session is stopped")
	}
}

func TestStopBlocksNewEntriesAndNeverDisablesExposureManagement(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if r := h.ctl.Handle(ctx, h.owner("/start")); !r.Accepted {
		t.Fatalf("/start: %+v", r)
	}
	in := h.intent("1")
	if err := h.eng.OpenEntry(ctx, h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if err := h.eng.EnsureProtection(ctx, in); err != nil {
		t.Fatalf("EnsureProtection: %v", err)
	}

	r := h.ctl.Handle(ctx, h.owner("/stop"))
	if !r.Accepted {
		t.Fatalf("/stop: %+v", r)
	}
	// Owner's §4: /stop is not an indefinite pause message — it says the
	// exposure will be driven to a safe, deterministic close.
	if !strings.Contains(r.Message, "safe, deterministic close") {
		t.Fatalf("/stop must state that the exposure will be closed safely: %q", r.Message)
	}
	if !r.Status.ExposureManaged {
		t.Fatal("the status must assert the invariant")
	}
	// And the exit really does still work.
	if err := h.eng.ExitPosition(ctx, "after /stop", noSleep); err != nil {
		t.Fatalf("the exit must work after /stop: %v", err)
	}
	if h.eng.Exposure().State != SlotFree {
		t.Fatalf("the position was closed: %+v", h.eng.Exposure())
	}
}

func TestStatusCarriesNoSecretAndStatesWhyAnEntryIsRefused(t *testing.T) {
	h := newHarness(t)
	st := h.ctl.Status(context.Background())
	if !st.ExposureManaged {
		t.Fatal("the invariant must be stated explicitly, not implied")
	}
	if st.TradingEnabled != *h.cfg.TradingEnabled {
		t.Fatal("the policy flag must be reported as it is")
	}
	body, err := json.Marshal(st)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	text := strings.ToLower(string(body))
	for _, forbidden := range []string{"api", "secret", "webhook", "https://", "owner_user", "channel_id"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("the status must not contain %q: %s", forbidden, body)
		}
	}
}

func TestSessionExpiryBlocksNewEntriesAndKeepsManaging(t *testing.T) {
	h := newMutableHarness(t)
	ctx := context.Background()
	if r := h.ctl.Handle(ctx, h.owner("/start")); !r.Accepted {
		t.Fatalf("/start: %+v", r)
	}
	if h.ctl.ExpireSessionIfDue() {
		t.Fatal("a fresh session has not expired")
	}
	h.clock = h.clock.Add(*h.cfg.Risk.MaxSessionDuration + time.Minute)
	if !h.ctl.ExpireSessionIfDue() {
		t.Fatal("the session must expire at its configured bound")
	}
	if !h.eng.Health().SessionExpired {
		t.Fatal("the expiry must be recorded")
	}
	// Idempotent.
	if !h.ctl.ExpireSessionIfDue() {
		t.Fatal("expiry stays expired")
	}
	// Exposure management is untouched by expiry.
	h.venue.SeedPosition(SideLong, 0.01, 100000)
	if _, err := h.eng.Reconcile(ctx); err != nil {
		t.Fatalf("Reconcile: %v", err)
	}
	if err := h.eng.Flatten(ctx, "expired session cleanup", noSleep); err != nil {
		t.Fatalf("the emergency exit must work on an expired session: %v", err)
	}
}

func TestTheUTCDayRollResetsOnlyDailyCountersAndEndsNoSession(t *testing.T) {
	h := newMutableHarness(t)
	ctx := context.Background()
	if r := h.ctl.Handle(ctx, h.owner("/start")); !r.Accepted {
		t.Fatalf("/start: %+v", r)
	}
	acc := h.eng.Accounting()
	acc.OrdersToday, acc.OrdersSession = 7, 7
	acc.AICallsToday, acc.AICallsSession = 5, 5
	acc.AITokensToday, acc.AICostUSDToday = 1000, 0.5
	acc.RealizedQuote, acc.FeesQuote, acc.FundingQuote = -3, 1, 0.5
	h.eng.SetAccounting(acc)

	if h.ctl.RollUTCDayIfDue() {
		t.Fatal("the same day does not roll")
	}
	h.clock = h.clock.Add(24 * time.Hour)
	if !h.ctl.RollUTCDayIfDue() {
		t.Fatal("a new UTC day must roll the daily counters")
	}
	got := h.eng.Accounting()
	if got.OrdersToday != 0 || got.AICallsToday != 0 || got.AITokensToday != 0 || got.AICostUSDToday != 0 {
		t.Fatalf("the daily counters must reset: %+v", got)
	}
	if got.DayRealizedQuote != 0 || got.DayFeesQuote != 0 || got.DayFundingQuote != 0 {
		t.Fatalf("the daily money base must reset: %+v", got)
	}
	// The SESSION money base must survive the boundary. A session that is down
	// at 23:59 is still down at 00:01, and r1 resetting this removed the session
	// loss limit exactly when it mattered.
	if got.RealizedQuote != -3 || got.FeesQuote != 1 || got.FundingQuote != 0.5 {
		t.Fatalf("a UTC day boundary must NOT reset the session money base: %+v", got)
	}
	if got.OrdersSession != 7 || got.AICallsSession != 5 {
		t.Fatalf("a day boundary must NOT reset the session counters: %+v", got)
	}
	if h.eng.Health().ControlState != ControlStarted {
		t.Fatal("a day boundary must not end the session")
	}
	if got.SessionID == "" {
		t.Fatal("the session survives the day roll")
	}
}

func TestStartResetsSessionCountersButNotTheDay(t *testing.T) {
	h := newMutableHarness(t)
	ctx := context.Background()
	acc := h.eng.Accounting()
	acc.OrdersToday, acc.OrdersSession = 9, 9
	acc.AICallsToday, acc.AICallsSession = 4, 4
	h.eng.SetAccounting(acc)

	if _, err := h.eng.Start(ctx, "s-new"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	got := h.eng.Accounting()
	if got.OrdersSession != 0 || got.AICallsSession != 0 {
		t.Fatalf("a new session resets its own counters: %+v", got)
	}
	if got.OrdersToday != 9 || got.AICallsToday != 4 {
		t.Fatalf("a new session must NOT reset the UTC-day counters: %+v", got)
	}
}

func TestCloseSessionThroughTheControlSurfaceRequiresFlatOrHandover(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.venue.SeedPosition(SideLong, 0.01, 100000)

	r := h.ctl.Handle(ctx, h.owner("/close-session"))
	if r.Accepted || !strings.Contains(r.Refusal, "close flat or hand over explicitly") {
		t.Fatalf("a non-flat session close must be refused: %+v", r)
	}
	cmd := h.owner("/close-session")
	cmd.Handover = true
	if r := h.ctl.Handle(ctx, cmd); !r.Accepted {
		t.Fatalf("an explicit handover must be accepted: %+v", r)
	}
}

func TestTheStatusReportsAnIncompleteAudit(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	h.store.FailAudit = errRecorderDown
	in := h.intent("1")
	if err := h.eng.OpenEntry(ctx, h.plan, h.gate, in); err != nil {
		t.Fatalf("OpenEntry: %v", err)
	}
	if err := h.eng.EnsureProtection(ctx, in); err != nil {
		t.Fatalf("EnsureProtection: %v", err)
	}
	st := h.ctl.Status(ctx)
	if len(st.AuditIncomplete) == 0 {
		t.Fatal("an incomplete audit must appear in /status rather than being hidden")
	}
}

var errRecorderDown = errors.New("the audit table is unreachable")
