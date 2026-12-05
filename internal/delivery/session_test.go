package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func armTestSession(t *testing.T, dir string, clock *FakeClock, anchor time.Time) *SessionStore {
	t.Helper()
	store := &SessionStore{Dir: dir, Clock: clock}
	if _, err := store.Arm(ArmOptions{
		SessionID:      "session-test",
		AnchorAt:       anchor,
		Interval:       time.Hour,
		Lateness:       15 * time.Minute,
		MaxItems:       5,
		LifecycleToken: "life-a",
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

func TestSessionArmCheckMarkAndDisarm(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	clock := NewFakeClock(anchor.Add(3 * time.Minute))
	store := armTestSession(t, t.TempDir(), clock, anchor)

	check, err := store.CheckArmed("life-a", true)
	if err != nil {
		t.Fatal(err)
	}
	if !check.Accepted || !check.Occurrence.Equal(anchor) {
		t.Fatalf("check=%+v", check)
	}
	if err := store.MarkOccurrenceAccepted(check.Occurrence); err != nil {
		t.Fatal(err)
	}
	clock.Set(anchor.Add(time.Hour + 4*time.Minute))
	check, err = store.CheckArmed("life-a", true)
	if err != nil {
		t.Fatal(err)
	}
	if !check.Accepted || !check.Occurrence.Equal(anchor.Add(time.Hour)) {
		t.Fatalf("next check=%+v", check)
	}
	if _, err := store.Disarm(); err != nil {
		t.Fatal(err)
	}
	if _, err := store.CheckArmed("life-a", true); !errors.Is(err, ErrSessionNotArmed) {
		t.Fatalf("CheckArmed after disarm=%v", err)
	}
}

func TestSessionDuplicateLifecycleAndClockRefusals(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	clock := NewFakeClock(anchor)
	store := armTestSession(t, t.TempDir(), clock, anchor)

	if _, err := store.Arm(ArmOptions{
		SessionID: "duplicate", AnchorAt: anchor, Interval: time.Hour,
		Lateness: time.Minute, MaxItems: 1, LifecycleToken: "life-a",
	}); !errors.Is(err, ErrSessionDuplicate) {
		t.Fatalf("duplicate Arm=%v", err)
	}
	clock.Advance(time.Minute)
	if _, err := store.CheckArmed("life-b", true); !errors.Is(err, ErrSessionLifecycle) {
		t.Fatalf("lifecycle mismatch=%v", err)
	}
	rec, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if rec.Armed {
		t.Fatal("lifecycle denial must disarm")
	}

	otherClock := NewFakeClock(anchor)
	other := armTestSession(t, t.TempDir(), otherClock, anchor)
	otherClock.Set(anchor.Add(-time.Nanosecond))
	if _, err := other.CheckArmed("life-a", true); !errors.Is(err, ErrClockRewind) {
		t.Fatalf("rewind=%v", err)
	}
}

func TestSessionCapsAndGrid(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 7, 0, 0, time.UTC)
	if got := DeriveOccurrence(anchor, 20*time.Minute, anchor.Add(61*time.Minute)); !got.Equal(anchor.Add(60 * time.Minute)) {
		t.Fatalf("occurrence=%s", got)
	}
	max, late, err := EffectiveCaps(0, 0)
	if err != nil || max != CompiledMaxItems || late != CompiledLateness {
		t.Fatalf("defaults max=%d late=%s err=%v", max, late, err)
	}
	if _, _, err := EffectiveCaps(CompiledMaxItems+1, time.Minute); !errors.Is(err, ErrSessionCeiling) {
		t.Fatalf("max ceiling=%v", err)
	}
	if _, _, err := EffectiveCaps(1, CompiledLateness+time.Nanosecond); !errors.Is(err, ErrSessionCeiling) {
		t.Fatalf("lateness ceiling=%v", err)
	}
}

func TestSessionEmptyLifecyclePreAnchorAndBoundedSkip(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)

	emptyClock := NewFakeClock(anchor)
	empty := armTestSession(t, t.TempDir(), emptyClock, anchor)
	if _, err := empty.CheckArmed("", true); !errors.Is(err, ErrSessionLifecycle) {
		t.Fatalf("empty token=%v", err)
	}
	if rec, err := empty.Load(); err != nil || rec.Armed {
		t.Fatalf("empty token must disarm: rec=%+v err=%v", rec, err)
	}

	preClock := NewFakeClock(anchor.Add(-time.Second))
	pre := armTestSession(t, t.TempDir(), preClock, anchor)
	check, err := pre.CheckArmed("life-a", true)
	if err != nil || check.Accepted || check.Reason != "not_due" || len(check.SkipMissed) != 0 {
		t.Fatalf("pre-anchor check=%+v err=%v", check, err)
	}

	if _, err := (&SessionStore{Dir: t.TempDir(), Clock: NewFakeClock(anchor)}).Arm(ArmOptions{
		AnchorAt: anchor, Interval: CompiledMinInterval - time.Nanosecond,
		Lateness: time.Minute, MaxItems: 1, LifecycleToken: "life",
	}); err == nil {
		t.Fatal("sub-minute interval must fail")
	}

	skipClock := NewFakeClock(anchor)
	skip := armTestSession(t, t.TempDir(), skipClock, anchor)
	if err := skip.MarkOccurrenceAccepted(anchor); err != nil {
		t.Fatal(err)
	}
	skipClock.Set(anchor.Add(66 * time.Hour))
	if _, err := skip.CheckArmed("life-a", true); !errors.Is(err, ErrSkipLimit) {
		t.Fatalf("bounded skip=%v", err)
	}
}

// --- merged from session_matrix_test.go (allowlist: no extra files) ---

type stageCRoot struct {
	root    string
	spool   string
	slots   string
	session string
}

func newStageCRoot(t *testing.T) stageCRoot {
	t.Helper()
	root := t.TempDir()
	r := stageCRoot{
		root: root, spool: filepath.Join(root, "spool"),
		slots: filepath.Join(root, "slots"), session: filepath.Join(root, "session"),
	}
	for _, dir := range []string{r.spool, r.slots, r.session} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	return r
}

func matrixArm(t *testing.T, dir string, clock *FakeClock, anchor time.Time, token string) *SessionStore {
	t.Helper()
	store := &SessionStore{Dir: dir, Clock: clock}
	if _, err := store.Arm(ArmOptions{
		SessionID: "matrix-session", AnchorAt: anchor, Interval: time.Hour,
		Lateness: CompiledLateness, MaxItems: CompiledMaxItems, LifecycleToken: token,
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

type matrixStaticProbe struct {
	id  *ProcessIdentity
	err error
}

func (p matrixStaticProbe) ReadIdentity(context.Context) (*ProcessIdentity, error) {
	return p.id, p.err
}

func TestStageCSessionMatrix(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)

	t.Run("T1_StartDeltaFirstOccurrenceWithinLClaims", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor.Add(5 * time.Minute))
		session := matrixArm(t, r.session, clock, anchor, "life")
		check, err := session.CheckArmed("life", true)
		if err != nil || !check.Accepted || !check.Occurrence.Equal(anchor) {
			t.Fatalf("check=%+v err=%v", check, err)
		}
		ledger := &SlotLedger{Dir: r.slots, Now: clock.Now}
		rec, err := ledger.Claim(SlotKeyV2("wf", "BTCUSDT", check.Occurrence), "run-1", time.Minute)
		if err != nil || rec.State != SlotClaimed {
			t.Fatalf("claim=%+v err=%v", rec, err)
		}
	})

	t.Run("T2_TimeGridOccurrence", func(t *testing.T) {
		got := DeriveOccurrence(anchor, time.Hour, anchor.Add(2*time.Hour+37*time.Minute))
		if !got.Equal(anchor.Add(2 * time.Hour)) {
			t.Fatalf("occurrence=%s", got)
		}
	})

	t.Run("T3_StopRefusesNewClaimPriorPermitFinishes", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		session := matrixArm(t, r.session, clock, anchor, "life")
		permits := &PermitStore{SpoolDir: r.spool, Now: clock.Now}
		want := testPermitRecord("prior-report", anchor)
		if _, err := permits.Issue(want); err != nil {
			t.Fatal(err)
		}
		if _, err := permits.BindPayloadSHA(want.ReportID, "payload-sha"); err != nil {
			t.Fatal(err)
		}
		want.PayloadSHA256 = "payload-sha"
		if _, err := session.Disarm(); err != nil {
			t.Fatal(err)
		}
		if _, err := session.CheckArmed("life", true); !errors.Is(err, ErrSessionNotArmed) {
			t.Fatalf("new claim precheck=%v", err)
		}
		if _, err := permits.RequirePermit(want, true); err != nil {
			t.Fatalf("prior permit after Stop=%v", err)
		}
	})

	t.Run("T4a_BootChange", func(t *testing.T) {
		base := syntheticLifecycle(100, "Sat Dec 5 07:00:00 2026", "boot-a", []int{100})
		stored, _, err := EvaluateLifecycle(base, "")
		if err != nil {
			t.Fatal(err)
		}
		if _, ok, err := EvaluateLifecycle(syntheticLifecycle(100, "Sat Dec 5 07:00:00 2026", "boot-b", []int{100}), stored); err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("T4b_Restart", func(t *testing.T) {
		base := syntheticLifecycle(100, "Sat Dec 5 07:00:00 2026", "boot", []int{100})
		stored, _, _ := EvaluateLifecycle(base, "")
		if _, ok, err := EvaluateLifecycle(syntheticLifecycle(101, "Sat Dec 5 07:01:00 2026", "boot", []int{101}), stored); err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("T4c_PIDReuse", func(t *testing.T) {
		base := syntheticLifecycle(100, "Sat Dec 5 07:00:00 2026", "boot", []int{100})
		stored, _, _ := EvaluateLifecycle(base, "")
		if _, ok, err := EvaluateLifecycle(syntheticLifecycle(100, "Sat Dec 5 08:00:00 2026", "boot", []int{100}), stored); err != nil || ok {
			t.Fatalf("ok=%v err=%v", ok, err)
		}
	})

	t.Run("T4d_ZeroOrMultipleHolders", func(t *testing.T) {
		fixtures := []*OSLifecycleProbe{
			{PsOutput: NormalizePsLine(100, 1, "Sat Dec 5 07:00:00 2026", "OpenBot"), LsofOutput: "cOpenBot\n", BootID: "boot"},
			syntheticLifecycle(100, "Sat Dec 5 07:00:00 2026", "boot", []int{100, 101}),
		}
		for i, probe := range fixtures {
			if _, _, err := EvaluateLifecycle(probe, "stored"); !errors.Is(err, ErrLifecycleDeny) {
				t.Fatalf("fixture %d error=%v", i, err)
			}
		}
	})

	t.Run("T5a_SleepSameTokenKeep", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		probe := syntheticLifecycle(100, "Sat Dec 5 07:00:00 2026", "boot", []int{100})
		token, ok, err := EvaluateLifecycle(probe, "")
		if err != nil || !ok {
			t.Fatal(err)
		}
		session := matrixArm(t, r.session, clock, anchor, token)
		first, err := session.CheckArmed(token, true)
		if err != nil || !first.Accepted {
			t.Fatal(err)
		}
		if err := session.MarkOccurrenceAccepted(first.Occurrence); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Hour + 2*time.Minute)
		live, keep, err := EvaluateLifecycle(probe, token)
		if err != nil || !keep || live != token {
			t.Fatalf("live=%s keep=%v err=%v", live, keep, err)
		}
		next, err := session.CheckArmed(live, keep)
		if err != nil || !next.Accepted || !next.Occurrence.Equal(anchor.Add(time.Hour)) {
			t.Fatalf("next=%+v err=%v", next, err)
		}
	})

	t.Run("T5b_SkipMissedGaps", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		session := matrixArm(t, r.session, clock, anchor, "life")
		first, _ := session.CheckArmed("life", true)
		if err := session.MarkOccurrenceAccepted(first.Occurrence); err != nil {
			t.Fatal(err)
		}
		clock.Advance(3*time.Hour + time.Minute)
		next, err := session.CheckArmed("life", true)
		if err != nil || len(next.SkipMissed) != 2 {
			t.Fatalf("skip=%v err=%v", next.SkipMissed, err)
		}
		ledger := &SlotLedger{Dir: r.slots, Now: clock.Now}
		for _, missed := range next.SkipMissed {
			if err := ledger.MarkGap(SlotKeyV2("wf", "BTCUSDT", missed)); err != nil {
				t.Fatal(err)
			}
		}
	})

	t.Run("T6_DuplicateStartRefuse", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		session := matrixArm(t, r.session, clock, anchor, "life")
		_, err := session.Arm(ArmOptions{
			SessionID: "other", AnchorAt: anchor, Interval: time.Hour,
			Lateness: time.Minute, MaxItems: 1, LifecycleToken: "life",
		})
		if !errors.Is(err, ErrSessionDuplicate) {
			t.Fatalf("duplicate=%v", err)
		}
	})

	t.Run("T7_StartStopRaceFailClosed", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		session := matrixArm(t, r.session, clock, anchor, "life")
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = session.CheckArmed("life", true)
		}()
		go func() {
			defer wg.Done()
			_, _ = session.Disarm()
		}()
		wg.Wait()
		rec, err := session.Load()
		if err != nil || rec.Armed {
			t.Fatalf("record=%+v err=%v", rec, err)
		}
		if _, err := session.CheckArmed("life", true); !errors.Is(err, ErrSessionNotArmed) {
			t.Fatalf("post-race check=%v", err)
		}
	})

	t.Run("T8_LatenessEdge", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor.Add(CompiledLateness))
		session := matrixArm(t, r.session, clock, anchor, "life")
		atEdge, err := session.CheckArmed("life", true)
		if err != nil || !atEdge.Accepted {
			t.Fatalf("edge=%+v err=%v", atEdge, err)
		}
		clock.Advance(time.Nanosecond)
		over, err := session.CheckArmed("life", true)
		if err != nil || over.Accepted || over.Reason != "lateness_exceeded" {
			t.Fatalf("over=%+v err=%v", over, err)
		}
	})

	t.Run("T9_RewindDenyForwardSkipMissed", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		session := matrixArm(t, r.session, clock, anchor, "life")
		first, _ := session.CheckArmed("life", true)
		if err := session.MarkOccurrenceAccepted(first.Occurrence); err != nil {
			t.Fatal(err)
		}
		clock.Set(anchor.Add(-time.Second))
		if _, err := session.CheckArmed("life", true); !errors.Is(err, ErrClockRewind) {
			t.Fatalf("rewind=%v", err)
		}
		clock.Set(anchor.Add(3*time.Hour + time.Minute))
		forward, err := session.CheckArmed("life", true)
		if err != nil || len(forward.SkipMissed) != 2 {
			t.Fatalf("forward=%+v err=%v", forward, err)
		}
	})

	t.Run("T10_MaxItemsFiveRefuse", func(t *testing.T) {
		if _, _, err := EffectiveCaps(6, time.Minute); !errors.Is(err, ErrSessionCeiling) {
			t.Fatalf("caps=%v", err)
		}
	})

	t.Run("T11_VerdictSwapTOCTOU", func(t *testing.T) {
		r := newStageCRoot(t)
		payload := []byte(`{"report_id":"swap","status":"OK","items":[{"event_id":"e1"}]}`)
		path := filepath.Join(r.root, "verdict.json")
		original := []byte(`{"report_id":"swap","items":[{"event_id":"e1","verification_status":"VERIFIED"}]}`)
		swapped := []byte(`{"report_id":"swap","items":[{"event_id":"other","verification_status":"VERIFIED"}]}`)
		if err := os.WriteFile(path, original, 0o600); err != nil {
			t.Fatal(err)
		}
		sha := bytesSHA256(original)
		if err := os.WriteFile(path, swapped, 0o600); err != nil {
			t.Fatal(err)
		}
		err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{VerdictPath: path, VerdictSHA256: sha})
		if !errors.Is(err, ErrPreingestRefuse) {
			t.Fatalf("swap=%v", err)
		}
	})

	t.Run("T12_DryAndFullGateSites", func(t *testing.T) {
		payload := []byte(`{"report_id":"sites","status":"OK","items":[{"event_id":"e1"}]}`)
		if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{DryStage: true}); err != nil {
			t.Fatal(err)
		}
		if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{}); !errors.Is(err, ErrPreingestRefuse) {
			t.Fatalf("full=%v", err)
		}
	})

	t.Run("T13_AmbiguousHTTP", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`malformed`))
		}))
		defer srv.Close()
		client := &Client{Cfg: DeliveryConfig{BaseURL: srv.URL, HTTPClient: srv.Client()}}
		out := client.DeliverOnce(context.Background(), []byte(`{}`))
		if out.Kind != "ambiguous" {
			t.Fatalf("out=%+v", out)
		}
	})

	t.Run("T14_StopDuringDrainPermitFinishes", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		_ = matrixArm(t, r.session, clock, anchor, "life")
		payload := []byte(`{"report_id":"drain","status":"NO_NEW_DATA","items":[]}`)
		permits, want, permitSessions, probe := boundGatePermit(t, r.spool, "drain", payload)
		if _, err := permitSessions.Disarm(); err != nil {
			t.Fatal(err)
		}
		if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{
			AllowNNDA: true, Permits: permits, RequirePermit: true,
			RequirePayloadSHA: true, PermitWant: want,
			Sessions: permitSessions, LifecycleProbe: probe,
		}); err != nil {
			t.Fatalf("drain permit=%v", err)
		}
	})

	t.Run("T15_NNDA", func(t *testing.T) {
		r := newStageCRoot(t)
		payload := []byte(`{"report_id":"nnd","status":"NO_NEW_DATA","items":[]}`)
		permits, want, sessions, probe := boundGatePermit(t, r.spool, "nnd", payload)
		if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{
			AllowNNDA: true, Permits: permits, RequirePermit: true,
			RequirePayloadSHA: true, PermitWant: want,
			Sessions: sessions, LifecycleProbe: probe,
		}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("T16_OversizedItems", func(t *testing.T) {
		payload := []byte(`{"report_id":"large","items":[{"event_id":"1"},{"event_id":"2"},{"event_id":"3"},{"event_id":"4"},{"event_id":"5"},{"event_id":"6"}]}`)
		if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{DryStage: true}); !errors.Is(err, ErrPreingestRefuse) {
			t.Fatalf("oversized=%v", err)
		}
	})

	t.Run("T17_RunTimeCrosscheckDerivedOccurrence", func(t *testing.T) {
		now := anchor.Add(2*time.Hour + 4*time.Minute)
		occ := DeriveOccurrence(anchor, time.Hour, now)
		payload := []byte(`{"report_id":"runtime","run_time":"2026-12-05T09:00:00Z","status":"NO_NEW_DATA","items":[]}`)
		var view struct {
			RunTime time.Time `json:"run_time"`
		}
		if err := json.Unmarshal(payload, &view); err != nil {
			t.Fatal(err)
		}
		if !view.RunTime.Equal(occ) {
			t.Fatalf("run_time=%s occurrence=%s", view.RunTime, occ)
		}
		if err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{DryStage: true}); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("T18_DBHolderMismatch", func(t *testing.T) {
		probe := matrixStaticProbe{id: &ProcessIdentity{
			PID: 100, PPID: 1, LStartUTC: "Sat Dec 5 07:00:00 2026",
			Exe: "OpenBot", BootID: "boot", DBHolders: []int{101},
		}}
		if _, _, err := EvaluateLifecycle(probe, ""); !errors.Is(err, ErrLifecycleDeny) {
			t.Fatalf("holder mismatch=%v", err)
		}
	})

	t.Run("T19_RejectedVerdict", func(t *testing.T) {
		r := newStageCRoot(t)
		payload := []byte(`{"report_id":"reject","status":"OK","items":[{"event_id":"e1"}]}`)
		verdict := []byte(`{"report_id":"reject","items":[{"event_id":"e1","verification_status":"REJECTED"}]}`)
		path := filepath.Join(r.root, "verdict.json")
		if err := os.WriteFile(path, verdict, 0o600); err != nil {
			t.Fatal(err)
		}
		err := ValidateFullGate(payload, bytesSHA256(payload), GateOpts{VerdictPath: path, VerdictSHA256: bytesSHA256(verdict)})
		if !errors.Is(err, ErrVerdictRejected) {
			t.Fatalf("rejected=%v", err)
		}
	})

	t.Run("T20_SessionRestartDedupConflict", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		_ = matrixArm(t, r.session, clock, anchor, "life")
		restarted := &SessionStore{Dir: r.session, Clock: clock}
		_, err := restarted.Arm(ArmOptions{
			SessionID: "restart", AnchorAt: anchor, Interval: time.Hour,
			Lateness: time.Minute, MaxItems: 1, LifecycleToken: "life",
		})
		if !errors.Is(err, ErrSessionDuplicate) {
			t.Fatalf("restart duplicate=%v", err)
		}
	})

	t.Run("T21_ConfigRaisesAndPrecheckOffRefuse", func(t *testing.T) {
		cases := []error{
			RefuseRaiseConfig(CompiledMaxItems+1, time.Minute, "on"),
			RefuseRaiseConfig(1, CompiledLateness+time.Second, "on"),
			RefuseRaiseConfig(1, time.Minute, "off"),
		}
		for i, err := range cases {
			if !errors.Is(err, ErrSessionCeiling) {
				t.Fatalf("case %d error=%v", i, err)
			}
		}
		if max, late, err := EffectiveCaps(CompiledMaxItems, CompiledLateness); err != nil || max != 5 || late != 15*time.Minute {
			t.Fatalf("caps max=%d late=%s err=%v", max, late, err)
		}
	})

	t.Run("T22_V1BangkokClaimWithoutSession", func(t *testing.T) {
		r := newStageCRoot(t)
		at := time.Date(2026, 12, 5, 14, 30, 0, 0, time.FixedZone("ICT", 7*60*60))
		boundary, err := BangkokSlotBoundary(at)
		if err != nil {
			t.Fatal(err)
		}
		ledger := &SlotLedger{Dir: r.slots}
		rec, err := ledger.Claim(SlotKey{WorkflowID: "v1", Asset: "BTCUSDT", BoundaryUTC: boundary}, "legacy-run", time.Minute)
		if err != nil || rec.State != SlotClaimed {
			t.Fatalf("rec=%+v err=%v", rec, err)
		}
		if _, err := os.Stat(filepath.Join(r.session, SessionFileName)); !os.IsNotExist(err) {
			t.Fatalf("v1 unexpectedly required session: %v", err)
		}
	})

	t.Run("T23_PermitMissingOrForeign", func(t *testing.T) {
		r := newStageCRoot(t)
		store := &PermitStore{SpoolDir: r.spool}
		want := testPermitRecord("permit", anchor)
		if _, err := store.RequirePermit(want, false); !errors.Is(err, ErrPermitMissing) {
			t.Fatalf("missing=%v", err)
		}
		if _, err := store.Issue(want); err != nil {
			t.Fatal(err)
		}
		want.SessionID = "foreign"
		if _, err := store.RequirePermit(want, false); !errors.Is(err, ErrPermitMismatch) {
			t.Fatalf("foreign=%v", err)
		}
	})

	t.Run("T24_VerdictSHAReportItemSetUnreadable", func(t *testing.T) {
		r := newStageCRoot(t)
		payload := []byte(`{"report_id":"v24","status":"OK","items":[{"event_id":"e1"}]}`)
		path := filepath.Join(r.root, "verdict.json")
		good := []byte(`{"report_id":"v24","items":[{"event_id":"e1","verification_status":"VERIFIED"}]}`)
		if err := os.WriteFile(path, good, 0o600); err != nil {
			t.Fatal(err)
		}
		cases := []GateOpts{
			{VerdictPath: path, VerdictSHA256: strings.Repeat("0", 64)},
			{VerdictPath: path, VerdictSHA256: bytesSHA256([]byte(`different`))},
			{VerdictPath: filepath.Join(r.root, "missing"), VerdictSHA256: bytesSHA256(good)},
		}
		badReport := []byte(`{"report_id":"other","items":[{"event_id":"e1"}]}`)
		badSet := []byte(`{"report_id":"v24","items":[{"event_id":"e2"}]}`)
		for _, verdict := range [][]byte{badReport, badSet} {
			p := filepath.Join(r.root, "case-"+bytesSHA256(verdict)[:8]+".json")
			if err := os.WriteFile(p, verdict, 0o600); err != nil {
				t.Fatal(err)
			}
			cases = append(cases, GateOpts{VerdictPath: p, VerdictSHA256: bytesSHA256(verdict)})
		}
		for i, opts := range cases {
			if err := ValidateFullGate(payload, bytesSHA256(payload), opts); !errors.Is(err, ErrPreingestRefuse) {
				t.Fatalf("case %d error=%v", i, err)
			}
		}
	})

	t.Run("T25_LifecycleFailureTimeoutMalformedDeny", func(t *testing.T) {
		probes := []LifecycleProbe{
			&OSLifecycleProbe{FailError: errors.New("exec")},
			matrixStaticProbe{err: context.DeadlineExceeded},
			&OSLifecycleProbe{PsOutput: "malformed", LsofOutput: "p100\ncOpenBot\n", BootID: "boot"},
		}
		for i, probe := range probes {
			if _, _, err := EvaluateLifecycle(probe, "stored"); err == nil {
				t.Fatalf("probe %d unexpectedly allowed", i)
			}
		}
	})

	t.Run("T26_WritesOnlyUnderTempRoot", func(t *testing.T) {
		r := newStageCRoot(t)
		clock := NewFakeClock(anchor)
		session := matrixArm(t, r.session, clock, anchor, "life")
		spool := &Spool{Dir: r.spool, Now: clock.Now}
		payload := []byte(`{"report_id":"paths","status":"NO_NEW_DATA","items":[]}`)
		if _, err := spool.Stage("paths", payload); err != nil {
			t.Fatal(err)
		}
		permits, _, _, _ := boundGatePermit(t, r.spool, "paths", payload)
		ledger := &SlotLedger{Dir: r.slots, Now: clock.Now}
		if _, err := ledger.Claim(SlotKeyV2("wf", "BTCUSDT", anchor), "run", time.Minute); err != nil {
			t.Fatal(err)
		}
		paths := []string{
			session.path(), spool.pathFor("paths"), permits.pathFor("paths"),
			r.spool, r.slots, r.session,
		}
		prefix := r.root + string(os.PathSeparator)
		for _, path := range paths {
			abs, err := filepath.Abs(path)
			if err != nil {
				t.Fatal(err)
			}
			if abs != r.root && !strings.HasPrefix(abs, prefix) {
				t.Fatalf("path escaped temp root: %s", abs)
			}
		}
	})
}
