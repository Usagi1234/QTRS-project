package delivery

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// INTEGRATION-CLOSEOUT item B. PermitValidation.RequireArmed is ADDITIVE: it must refuse a
// disarmed session for a FIRST consume while leaving the Stop-finish exception intact for
// the existing delivery verbs. The two assertions below are deliberately a pre/post
// DISTINCT pair over the very same state, so "additive" is proven rather than asserted.
//
// No network, no socket, no DB, no real credential: synthetic t.TempDir() state with an
// injected clock and an injected lifecycle probe. No OS restart is performed anywhere;
// a lifecycle change is modelled by changing what the probe reports.
func TestRequireArmedRefusesFirstConsumeButKeepsStopFinishForDelivery(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)

	// Stop AFTER the permit was issued: exactly the queued-handoff-before-Stop shape.
	// Permits are issued at claim time, so IssuedUTC <= DisarmedAt always holds here.
	fx.clock.set(occ.Add(2 * time.Minute))
	if _, err := fx.store.Disarm(); err != nil {
		t.Fatal(err)
	}

	// Existing delivery semantics: the Stop-finish exception still applies.
	if _, err := fx.permits.RequirePermit(fx.want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe,
	}); err != nil {
		t.Fatalf("Stop-finish exception must remain for existing delivery verbs: %v", err)
	}

	// First consume: no exception, same state, same call, only RequireArmed differs.
	_, err := fx.permits.RequirePermit(fx.want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe, RequireArmed: true,
	})
	if err == nil {
		t.Fatal("a first consume must be refused on a disarmed session")
	}
	if !errors.Is(err, ErrPermitMismatch) {
		t.Fatalf("want ErrPermitMismatch, got %v", err)
	}
	if !containsAll(err.Error(), "not armed", "first consume") {
		t.Fatalf("refusal must name the reason, got %v", err)
	}
}

// Still-armed sessions are unaffected by the new flag: RequireArmed must not become an
// accidental extra refusal on the normal path.
func TestRequireArmedAcceptsArmedSession(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)
	fx.clock.set(occ.Add(time.Minute))
	if _, err := fx.permits.RequirePermit(fx.want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe, RequireArmed: true,
	}); err != nil {
		t.Fatalf("armed session must pass with RequireArmed: %v", err)
	}
}

// The point-in-time limit, proven rather than described: a validation that passed can be
// invalidated by a Stop that lands afterwards. This is the shape the CLI's post-consume
// re-validation detects, and the reason the consume is NOT claimed to be atomic with the
// session.
func TestValidationIsPointInTimeNotAtomic(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)
	fx.clock.set(occ.Add(time.Minute))
	validation := PermitValidation{Sessions: fx.store, Probe: fx.probe, RequireArmed: true}

	if _, err := fx.permits.RequirePermit(fx.want, false, validation); err != nil {
		t.Fatalf("pre-consume validation must pass: %v", err)
	}
	// ... the consume would happen here ...
	if _, err := fx.store.Disarm(); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.permits.RequirePermit(fx.want, false, validation); err == nil {
		t.Fatal("re-validation after a Stop must fail: the check is point-in-time")
	}
}

// A stale lifecycle token while the session is still ARMED must be refused: epoch and
// armed state alone cannot catch an OpenBot restart, which is the whole reason the live
// probe is consulted. Modelled by changing the probe, never by restarting anything.
func TestStaleLifecycleTokenRefusedWhileStillArmed(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)
	fx.clock.set(occ.Add(time.Minute))

	rec, err := fx.store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Armed {
		t.Fatal("fixture must still be armed for this case to mean anything")
	}

	fx.probe.pid = 5151 // a different live identity => a different lifecycle token
	_, err = fx.permits.RequirePermit(fx.want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe, RequireArmed: true,
	})
	if err == nil {
		t.Fatal("a stale lifecycle token must be refused even while armed")
	}
	if !containsAll(err.Error(), "lifecycle") {
		t.Fatalf("refusal must name the lifecycle, got %v", err)
	}
}

// Epoch re-arm: the session was re-armed after the claim, so the permit carries a stale
// epoch and must be refused.
func TestStaleEpochRefusedAfterReArm(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)
	fx.clock.set(occ.Add(time.Minute))

	if _, err := fx.store.Disarm(); err != nil {
		t.Fatal(err)
	}
	token, ok, err := EvaluateLifecycle(fx.probe, "")
	if err != nil || !ok {
		t.Fatalf("lifecycle token: ok=%v err=%v", ok, err)
	}
	if _, err := fx.store.Arm(ArmOptions{
		SessionID: "re-armed-session", AnchorAt: occ, Interval: 4 * time.Hour,
		Lateness: CompiledLateness, MaxItems: CompiledMaxItems, LifecycleToken: token,
	}); err != nil {
		t.Fatal(err)
	}
	if err := fx.store.MarkOccurrenceAccepted(occ); err != nil {
		t.Fatal(err)
	}
	if _, err := fx.permits.RequirePermit(fx.want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe, RequireArmed: true,
	}); err == nil {
		t.Fatal("a permit from the previous epoch must be refused after a re-arm")
	}
}

// The 45-minute compiled finish window still bounds a first consume.
func TestFirstConsumeRefusedAfterFinishWindow(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)
	fx.clock.set(occ.Add(CompiledPermitFinishWindow).Add(time.Second))
	_, err := fx.permits.RequirePermit(fx.want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe, RequireArmed: true,
	})
	if err == nil {
		t.Fatal("a first consume past the finish window must be refused")
	}
	if !errors.Is(err, ErrPermitExpired) {
		t.Fatalf("want ErrPermitExpired, got %v", err)
	}
}

// An occurrence that is not the one the permit was issued for must be refused.
func TestFirstConsumeRefusesWrongOccurrence(t *testing.T) {
	occ := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	fx := newPermitArmedFixture(t, occ)
	fx.clock.set(occ.Add(time.Minute))
	want := fx.want
	want.OccurrenceUTC = occ.Add(4 * time.Hour)
	if _, err := fx.permits.RequirePermit(want, false, PermitValidation{
		Sessions: fx.store, Probe: fx.probe, RequireArmed: true,
	}); err == nil {
		t.Fatal("a wrong occurrence must be refused")
	}
}

// --- fixture -----------------------------------------------------------------------

type permitArmedFixture struct {
	clock   *stepClock
	store   *SessionStore
	permits *PermitStore
	probe   *fixedLifecycleProbe
	want    PermitRecord
}

// newPermitArmedFixture builds an armed session with one accepted occurrence and the
// permit that a claim would have issued for it, all under t.TempDir().
func newPermitArmedFixture(t *testing.T, occ time.Time) *permitArmedFixture {
	t.Helper()
	dir := t.TempDir()
	clock := &stepClock{now: occ.Add(30 * time.Second)}
	probe := &fixedLifecycleProbe{pid: 4242, boot: "boot-require-armed"}

	store := &SessionStore{Dir: dir, Clock: clock}
	token, ok, err := EvaluateLifecycle(probe, "")
	if err != nil || !ok || token == "" {
		t.Fatalf("lifecycle token=%q ok=%v err=%v", token, ok, err)
	}
	rec, err := store.Arm(ArmOptions{
		SessionID: "require-armed-session", AnchorAt: occ, Interval: 4 * time.Hour,
		Lateness: CompiledLateness, MaxItems: CompiledMaxItems, LifecycleToken: token,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOccurrenceAccepted(occ); err != nil {
		t.Fatal(err)
	}

	permits := &PermitStore{SpoolDir: dir, Now: clock.Now}
	want := PermitRecord{
		ReportID:       "require-armed-report",
		SessionID:      rec.SessionID,
		OccurrenceUTC:  occ,
		FenceToken:     7,
		LifecycleToken: token,
		Epoch:          rec.Epoch,
	}
	if _, err := permits.Issue(want); err != nil {
		t.Fatal(err)
	}
	return &permitArmedFixture{clock: clock, store: store, permits: permits, probe: probe, want: want}
}

type stepClock struct{ now time.Time }

func (c *stepClock) Now() time.Time   { return c.now.UTC() }
func (c *stepClock) set(at time.Time) { c.now = at.UTC() }

// fixedLifecycleProbe reports one synthetic OpenBot identity. Changing pid models an
// OpenBot restart WITHOUT restarting anything, because the token hashes pid|lstart|exe|boot.
type fixedLifecycleProbe struct {
	pid  int
	boot string
}

func (p *fixedLifecycleProbe) ReadIdentity(context.Context) (*ProcessIdentity, error) {
	return &ProcessIdentity{
		PID:       p.pid,
		PPID:      1,
		LStartUTC: "2026-12-06T07:00:00Z",
		Exe:       OpenBotMainExecutable,
		BootID:    p.boot,
		DBHolders: []int{p.pid},
	}, nil
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}
