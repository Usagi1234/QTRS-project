package mvp

import (
	"context"
	"strings"
	"testing"
)

func TestSimulateSessionRunsBothDirectionsEndToEnd(t *testing.T) {
	for _, side := range []EntryAction{ActionLong, ActionShort} {
		t.Run(string(side), func(t *testing.T) {
			cfg := freshConfig(t)
			rep, err := SimulateSession(context.Background(), cfg, side, fixedNow)
			if err != nil {
				t.Fatalf("the scenario must complete: %v\nsteps: %v", err, rep.Steps)
			}
			if rep.Decision.Blocked || rep.Decision.Action != side {
				t.Fatalf("the decision must resolve to %s: %+v", side, rep.Decision)
			}
			if rep.Plan.Side != Side(side) {
				t.Fatalf("plan side %s, want %s", rep.Plan.Side, side)
			}
			if rep.Manage != string(ActionClose) {
				t.Fatalf("the management decision must end in CLOSE, got %q", rep.Manage)
			}
			// Exactly one entry, one protection and one close: no resend anywhere.
			for _, want := range []string{"SubmitEntry", "SubmitProtection", "ClosePosition"} {
				if n := countCalls(rep.Calls, want); n != 1 {
					t.Fatalf("%s must happen exactly once, happened %d: %v", want, n, rep.Calls)
				}
			}
			if !strings.Contains(rep.VenueEnd, "position=FLAT/0.00000000") {
				t.Fatalf("the venue must end flat: %s", rep.VenueEnd)
			}
			if !strings.Contains(rep.VenueEnd, "orders=[]") {
				t.Fatalf("no order may be left resting: %s", rep.VenueEnd)
			}
			if rep.Status.SlotState != string(SlotFree) {
				t.Fatalf("the slot must be released, got %s", rep.Status.SlotState)
			}
			if !rep.Status.ExposureManaged {
				t.Fatal("the invariant must be reported")
			}
			if len(rep.Status.AuditIncomplete) != 0 {
				t.Fatalf("no audit gap is expected in the happy path: %v", rep.Status.AuditIncomplete)
			}
			kinds := strings.Join(rep.AuditKind, ",")
			if !strings.Contains(kinds, "PROTECTION_CONFIRMED") || !strings.Contains(kinds, "DECIDED_EXIT") {
				t.Fatalf("both the protection and the exit must be recorded: %s", kinds)
			}
			if !rep.TradingEnabledOverridden {
				t.Fatal("the simulation must declare that it overrode the safe on-disk policy in memory")
			}
			if !strings.Contains(rep.Note, "no profit claim") {
				t.Fatalf("the report must disclaim any profit interpretation: %q", rep.Note)
			}
			// The protective order was sized for the filled quantity.
			if !strings.Contains(rep.Calls[1], "0.0") {
				t.Fatalf("the protection call must name the filled quantity: %v", rep.Calls)
			}
		})
	}
}

func TestTheSimulationDoesNotModifyTheLoadedPolicy(t *testing.T) {
	cfg := freshConfig(t)
	if _, err := SimulateSession(context.Background(), cfg, ActionLong, fixedNow); err != nil {
		t.Fatalf("SimulateSession: %v", err)
	}
	if *cfg.TradingEnabled {
		t.Fatal("the loaded policy must still be safe after a simulation")
	}
	if *cfg.AI.ProvidersEnabled {
		t.Fatal("the simulation must not enable providers in the loaded policy")
	}
}

func TestTheSimulationRefusesANonDirectionalScenario(t *testing.T) {
	cfg := freshConfig(t)
	for _, a := range []EntryAction{ActionNoTrade, EntryAction("")} {
		if _, err := SimulateSession(context.Background(), cfg, a, fixedNow); err == nil {
			t.Fatalf("%q is not a scenario", a)
		}
	}
}

func TestTimeframeDurationRefusesAnUnmappedTimeframe(t *testing.T) {
	for _, tf := range []string{"1m", "5m", "15m", "1h", "4h"} {
		if _, err := TimeframeDuration(tf); err != nil {
			t.Fatalf("%s must map: %v", tf, err)
		}
	}
	if _, err := TimeframeDuration("3d"); err == nil {
		t.Fatal("an unmapped timeframe must be refused")
	}
}
