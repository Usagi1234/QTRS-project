package mvp

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"strings"
	"testing"
)

func ownedXAU(t *testing.T) *Loopback {
	t.Helper()
	ctx := context.Background()
	l, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
	if err != nil {
		t.Fatal(err)
	}
	if err = l.Prepare(ctx, true); err != nil {
		t.Fatal(err)
	}
	if _, err = l.Runtime.Step(ctx); err != nil {
		t.Fatal(err)
	}
	r := l.Runtime
	r.identityBlocked = true
	r.eng.identityBlocked = true
	if !r.eng.verifiedRecoveryOwner(ctx) || r.eng.CurrentGate().NewEntryAllowed {
		t.Fatal("setup")
	}
	return l
}

func TestReductionRefusesUnprovenChanges(t *testing.T) {
	for _, mode := range []string{"increase", "side", "unexplained", "entry-id", "unknown", "exit-id", "exit-side", "exit-reduce", "foreign-order", "after-partial-increase"} {
		t.Run(mode, func(t *testing.T) {
			l := ownedXAU(t)
			r := l.Runtime
			v := l.Venue
			ctx := context.Background()
			in := r.eng.PersistedIntent()
			switch mode {
			case "increase":
				v.SeedPosition(SideLong, .015, in.ReferencePx)
			case "side":
				v.SeedPosition(SideShort, .014, in.ReferencePx)
			case "unexplained":
				v.SeedPosition(SideLong, .007, in.ReferencePx)
			case "entry-id":
				o := v.history[in.ClientOrderID]
				o.OrderID++
				v.history[in.ClientOrderID] = o
			case "foreign-order":
				v.SeedPosition(SideLong, .007, in.ReferencePx)
				v.SeedOrder(VenueOrder{ClientOrderID: "other", Side: SideShort, Status: "NEW", Type: "MARKET", OrigBaseQty: .014, FilledBaseQty: .007, ReduceOnly: true})
			case "unknown":
				v.CloseBehaviour = []SimBehaviour{{Outcome: SimUnknownAckLost}}
				if err := r.eng.ExitPosition(ctx, "test", noSleep); err == nil {
					t.Fatal("lost exit accepted")
				}
			default:
				v.CloseBehaviour = []SimBehaviour{{Outcome: SimUnknownAckApplied, FillFraction: .5}}
				if err := r.eng.ExitPosition(ctx, "test", noSleep); err == nil {
					t.Fatal("unknown exit accepted")
				}
				for id, o := range v.history {
					if !o.ReduceOnly {
						continue
					}
					switch mode {
					case "exit-id":
						o.ClientOrderID = "unrelated"
					case "exit-side":
						o.Side = SideLong
					case "exit-reduce":
						o.ReduceOnly = false
					case "after-partial-increase":
						v.SeedPosition(SideLong, .008, in.ReferencePx)
					}
					v.history[id] = o
				}
			}
			n := len(v.MutatingCalls())
			rep, err := r.Step(ctx)
			if err != nil || rep.Action != "HANDOVER" || len(v.MutatingCalls()) != n || r.eng.CurrentGate().NewEntryAllowed {
				t.Fatal(rep.Action, err, v.MutatingCalls())
			}
		})
	}
}

func TestReductionResidualRepair(t *testing.T) {
	for _, mode := range []string{"stop", "unknown", "partial"} {
		t.Run(mode, func(t *testing.T) {
			ctx := context.Background()
			l := ownedXAU(t)
			e := l.Runtime.eng
			v := l.Venue
			in := e.PersistedIntent()
			stop, _ := protectionClientIDs(in)
			if mode == "stop" {
				if err := v.FillMore(stop, .007, in.StopPrice); err != nil {
					t.Fatal(err)
				}
			} else {
				*e.cfg.Risk.FlattenPolicy.MaxFlattenAttempts = 1
				outcome := SimPartialFill
				if mode == "unknown" {
					outcome = SimUnknownAckApplied
				}
				v.CloseBehaviour = []SimBehaviour{{Outcome: outcome, FillFraction: .5}, {Outcome: SimFillFull}}
				if err := e.ExitPosition(ctx, "test", noSleep); err == nil {
					t.Fatal("attempt bound ignored")
				}
			}
			v.RemoveOrder(stop)
			if _, err := e.Reconcile(ctx); err != nil {
				t.Fatal(err)
			}
			if e.Exposure().FilledBaseQty != .007 || !e.verifiedRecoveryOwner(ctx) || !e.verifiedRecoveryOwner(ctx) {
				t.Fatal("residual lost", e.Exposure())
			}
			if err := e.EnsureProtection(ctx, in); err != nil {
				t.Fatal(err)
			}
			if e.Exposure().Protection.CoveredBaseQty != .007 || e.CurrentGate().NewEntryAllowed {
				t.Fatal(e.Exposure())
			}
			calls := v.MutatingCalls()
			if !strings.HasSuffix(calls[len(calls)-1], ":0.00700000") {
				t.Fatal(calls)
			}
			if err := e.ExitPosition(ctx, "finish", noSleep); err != nil {
				t.Fatal(err)
			}
			if e.Exposure().FilledBaseQty != 0 || e.CurrentGate().NewEntryAllowed {
				t.Fatal("unsafe final state")
			}
		})
	}
}

func TestReductionSQLRestart(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	for _, mode := range []string{"confirmed", "unknown", "stop"} {
		t.Run(mode, func(t *testing.T) {
			withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
				must := func(err error) {
					t.Helper()
					if err != nil {
						t.Fatal(err)
					}
				}
				db, err := NewRollbackFixtureStore(tx, "reduction")
				must(err)
				l := ownedXAU(t)
				e := l.Runtime.eng
				v := l.Venue
				in := e.PersistedIntent()
				at := in.CreatedUTC
				must(db.OpenSession(ctx, in.SessionID, at, "reduction"))
				must(db.CommitIntent(ctx, in))
				must(db.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, at))
				must(db.RecordAcknowledgement(ctx, in.ClientOrderID, OrderAck{ClientOrderID: in.ClientOrderID, OrderID: e.entryOrderID, FilledBaseQty: in.BaseQty, Status: "FILLED", AvgPrice: in.ReferencePx}, at))
				must(db.recordOrderEvent(ctx, "", "unidentified", "EXIT_ACK_UNKNOWN", "UNKNOWN", nil, nil, at))
				stop, _ := protectionClientIDs(in)
				must(db.recordOrderEvent(ctx, in.IntentID, stop, "PROTECTION_SUBMITTED", "REDUCE:0.014", nil, nil, at))
				if mode == "stop" {
					must(v.FillMore(stop, .007, in.StopPrice))
				} else {
					e.recorder = db
					*e.cfg.Risk.FlattenPolicy.MaxFlattenAttempts = 1
					outcome := SimPartialFill
					if mode == "unknown" {
						outcome = SimUnknownAckApplied
					}
					v.CloseBehaviour = []SimBehaviour{{Outcome: outcome, FillFraction: .5}, {Outcome: SimFillFull}}
					if e.ExitPosition(ctx, "partial", noSleep) == nil {
						t.Fatal("expected residual")
					}
				}
				v.RemoveOrder(stop)
				next, err := NewLoopback(loopbackConfig(t), ScenarioNominal, ActionLong, loopbackAt)
				must(err)
				r := next.Runtime
				r.eng.venue = v
				r.run.db = db
				r.eng.recorder = db
				if err = r.Prepare(ctx, Prerequisites{}, Health{DatabaseAvailable: true, AIAvailable: true}); !errors.Is(err, ErrConfigInvalid) {
					t.Fatal("missing quarantine", err)
				}
				rep, err := r.Step(ctx)
				must(err)
				if rep.Action != "ENSURE_PROTECTION" || r.eng.Exposure().Protection.CoveredBaseQty != .007 || r.eng.CurrentGate().NewEntryAllowed {
					t.Fatal(rep.Action, rep.Detail, v.MutatingCalls())
				}
				must(r.eng.ExitPosition(ctx, "finish", noSleep))
				if r.eng.Exposure().FilledBaseQty != 0 || r.eng.CurrentGate().NewEntryAllowed {
					t.Fatal("not safely flat")
				}
			})
		})
	}
}

func TestReductionComposedExit(t *testing.T) {
	for _, mode := range []string{"partial", "unknown", "wrong-order"} {
		t.Run(mode, func(t *testing.T) {
			h := newSynthHarness(t, ScenarioNominal, nil)
			defer h.stop()
			h.command("/start")
			h.stepUntil(5, "protected", filledAndProtected)
			ctx := context.Background()
			e := h.rt.eng
			e.identityBlocked = true
			h.rt.identityBlocked = true
			h.venue(func(v *SyntheticVenue) { v.partialExitOnce = true; v.unknownExitOnce = mode != "partial" })
			err := e.ExitPosition(ctx, "controlled partial", noSleep)
			if mode != "partial" {
				if !errors.Is(err, ErrUnknownAck) || e.Exposure().FilledBaseQty != .007 || countPrefix(h.svc.Venue.Mutations(), "ClosePosition ") != 1 {
					t.Fatal(err, e.Exposure(), h.svc.Venue.Mutations())
				}
				h.venue(func(v *SyntheticVenue) {
					v.lookupCorrupt = func(row map[string]any) {
						if row["reduceOnly"] == true {
							row["clientOrderId"] = "unrelated"
						}
					}
				})
				before := len(h.svc.Venue.Mutations())
				if e.verifiedRecoveryOwner(ctx) || e.ExitPosition(ctx, "refuse", noSleep) == nil || len(h.svc.Venue.Mutations()) != before {
					t.Fatal("mutated without exact exit evidence")
				}
				if mode == "wrong-order" {
					return
				}
				h.venue(func(v *SyntheticVenue) { v.lookupCorrupt = nil })
				if !e.verifiedRecoveryOwner(ctx) {
					t.Fatal("verified reduction still quarantined")
				}
				err = e.ExitPosition(ctx, "finish confirmed remainder", noSleep)
			}
			if err != nil || e.Exposure().FilledBaseQty != 0 || countPrefix(h.svc.Venue.Mutations(), "ClosePosition ") != 2 || e.CurrentGate().NewEntryAllowed {
				t.Fatal(err, e.Exposure(), h.svc.Venue.Mutations())
			}
			h.assertSigned()
		})
	}
}
