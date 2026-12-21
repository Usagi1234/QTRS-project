package mvp

import (
	"context"
	"fmt"

	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"

	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"qtrs/internal/demo"
	"qtrs/internal/market"
)

// Rollback-only lifecycle with synthetic exchange responses. A synthetic
// credential is accepted only by the in-memory handler.
func TestFundingLifecycleSQL(t *testing.T) {
	t.Run("bounded", func(t *testing.T) { fundingCycle(t, false) })
	t.Run("cap", func(t *testing.T) { fundingCycle(t, true) })
}
func fundingCycle(t *testing.T, stress bool) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		must := func(e error) {
			t.Helper()
			if e != nil {
				t.Fatal(e)
			}
		}
		raw, e := os.ReadFile("../../migrations/drafts/0006_tradfi_asset_draft.sql")
		must(e)
		ops, e := marketDDL(raw)
		must(e)
		state, e := marketState(ctx, tx, false)
		must(e)
		must(applyMarket(ctx, tx, ops, state))
		b, n := fundingBook(t)
		base := b.guard.Start
		*n = base.Add(time.Minute)

		wall := *n
		simulated := func() time.Time { return wall.Add(n.Sub(base.Add(time.Minute))) }
		cfg := newDiscordHarness(t).cfg
		fx := base
		cfg.Risk.Capital.FXRateObservedAtUTC = &fx
		*cfg.Account.ExpectedLeverage = 3
		cfg.Account.ExpectedMarginType = "CROSSED"
		venue, e := NewSyntheticVenue(cfg, ScenarioNominal, simulated)
		if e != nil {
			t.Fatal(e)
		}
		defer venue.Close()
		client, e := demo.NewSyntheticLoopbackClient(venue.BaseURL())
		if e != nil {
			t.Fatal(e)
		}
		pub := market.NewPublicClient()
		count := 0
		var fills []demo.UserTrade
		fixture := fundingWire(func(req *http.Request) (*http.Response, error) {
			w := httptest.NewRecorder()
			w.Header().Set("X-MBX-USED-WEIGHT-1M", "1")
			if req.Method == "POST" {
				w.Header().Set("X-MBX-ORDER-COUNT-10S", "1")
				w.Header().Set("X-MBX-ORDER-COUNT-1M", "1")
			}
			p := req.URL.Path
			if p == demo.PathFundingInfo || p == demo.PathFundingRate {
				count++
				t.Logf("slot=%02d T+%ds %s %s %s limit=%s", count, int(n.Sub(base).Seconds()), b.phase, req.Host, p, req.URL.Query().Get("limit"))
			}
			switch p {
			case demo.PathUserTrades:
				var rows []demo.UserTrade
				for _, f := range fills {
					if f.Time >= mustMillis(req.URL.Query().Get("startTime")) {
						rows = append(rows, f)
					}
				}
				writeJSON(w, 200, rows)
			case demo.PathCommissionRate:
				fmt.Fprint(w, `{"symbol":"XAUUSDT","makerCommissionRate":"0.0001","takerCommissionRate":"0.0004"}`)
			case demo.PathLeverageBracket:
				fmt.Fprint(w, `[{"symbol":"XAUUSDT","brackets":[{"initialLeverage":10,"notionalCap":10000}]}]`)
			case market.PathOpenInterestHist:
				fmt.Fprintf(w, `[{"symbol":"XAUUSDT","sumOpenInterest":"10","sumOpenInterestValue":"37000","timestamp":%d}]`, simulated().UnixMilli())
			case market.PathExchangeInfo:
				if req.Host == market.PublicHost {
					fmt.Fprint(w, `{"symbols":[{"symbol":"XAUUSDT","contractType":"TRADIFI_PERPETUAL","baseAsset":"XAU","quoteAsset":"USDT","status":"TRADING"}]}`)
				} else {
					venue.serve(w, req)
				}
			case demo.PathFundingRate:
				fmt.Fprintf(w, `[{"symbol":"XAUUSDT","fundingTime":%d,"fundingRate":"0.0001"}]`, simulated().Truncate(8*time.Hour).UnixMilli())
			default:
				venue.serve(w, req)
			}
			return w.Result(), nil
		})
		attach := func(host string) fundingWire {
			return func(req *http.Request) (*http.Response, error) {
				req.URL.Scheme = "https"
				req.URL.Host = host
				req.Host = host
				q := req.URL.Query()
				if req.GetBody != nil {
					r, _ := req.GetBody()
					raw, _ := io.ReadAll(r)
					r.Close()
					q, _ = url.ParseQuery(string(raw))
				}
				sym := q.Get("symbol")
				if sym == "" {
					sym = "all"
				}
				k := strings.TrimSpace(host + " " + req.Method + " " + req.URL.Path + " " + sym + " " + q.Get("limit"))
				if req.URL.Path != demo.PathFundingRate {
					v := int64(5)
					if req.URL.Path == demo.PathOpenOrders || req.URL.Path == demo.PathOpenAlgoOrders {
						v = 1
						if sym == "all" {
							v = 40
						}
					}
					b.guard.Weights[k] = WeightProof{Evidence{strings.Repeat("a", 64), base, b.until}, v, 900, 9999}
				}
				res, err := (rateTransport{fixture, b, host}).RoundTrip(req)
				if err != nil {
					t.Log("refused", k, err)
				}
				return res, err
			}
		}
		client.SetTrialTransport(attach(demo.DemoHost), nil)
		pub.SetTrialTransport(attach(market.PublicHost), nil)
		inv, e := b.inventory(ctx, client, pub)
		if e != nil || !inv.Public || !inv.Funding || count != 2 {
			t.Fatal(inv, e, count, b.counts, b.history[len(b.history)-1])
		}
		bars, e := NewPublicBars(pub, "XAUUSDT", "15m", simulated)
		if e != nil {
			t.Fatal(e)
		}

		*n = base.Add(50 * time.Minute)
		store, err := NewRollbackFixtureStore(tx, ExtVersion)
		if err != nil {
			t.Fatal(err)
		}
		id, at := "EXT-N2-N2c-r5-aaaaaaaaaa", *n
		in := Intent{SessionID: id, IntentID: id + "-intent", ClientOrderID: id + "-client",
			Symbol: "XAUUSDT", Side: SideLong, BaseQty: .001, ReferencePx: 3734.86, StopPrice: 3697.51,
			TakeProfit: 3790.88, DecisionNote: "EXT-001 NO WIRE", CreatedUTC: at}
		store.db = &trialSQL{Conn: tx.Conn(), book: b}
		// Exercise the two normal no-wire settlements in the same rollback view.
		// No independent visibility or ambiguous commit is claimed.
		for j, label := range []string{"N2a", "N2b"} {
			*n = base.Add(time.Duration(40+j*5) * time.Minute)
			a := in
			a.SessionID = "EXT-N2-" + label + "-aaaaaaaaaa"
			a.IntentID = a.SessionID + "-intent"
			a.ClientOrderID = a.SessionID + "-client"
			a.CreatedUTC = *n
			must(store.OpenSession(ctx, a.SessionID, *n, ExtVersion))
			must(store.CommitIntent(ctx, a))
			if b.closeNoSend(ctx, store, a) == nil {
				t.Fatal("unresolved close")
			}
			_, err = rawEpisodeProof(ctx, store.db, a.SessionID)
			must(err)
			must(store.recordOrderEvent(ctx, a.IntentID, a.ClientOrderID, "ENTRY_ACK", "RESOLVED_ABSENT_NO_WIRE", nil, nil, *n))
			must(b.closeNoSend(ctx, store, a))
			t.Log(label, *n, "rollback only")
		}
		*n = at
		if err = store.OpenSession(ctx, id, at, ExtVersion); err != nil {
			t.Fatal(err)
		}
		if err = store.CommitIntent(ctx, in); err != nil {
			t.Fatal(err)
		}
		// N2c: the audit write is refused, so nothing is resolved and the
		// intent stays exactly as a restart would find it.

		faulted, ferr := NewPGStore(&trialSQL{Conn: tx.Conn(), book: b, failAudit: true}, ExtVersion)
		if ferr != nil {
			t.Fatal(ferr)
		}
		if aerr := faulted.RecordAudit(ctx, AuditRecord{SessionID: id, IntentID: in.IntentID,
			Kind: "EXT_N2C_AUDIT_FAULT", Detail: "rollback-only", AtUTC: at}); aerr == nil {
			t.Fatal("the armed audit fault did not refuse the write")
		}
		if state, rerr := store.Recover(ctx); rerr != nil || !extUnresolved(state, in.IntentID) {
			t.Fatalf("the refused audit write did not leave the intent unresolved: %v", rerr)
		}
		// The fault is removed. The refusal above stays in the history: it is
		// not retried into a different outcome.
		clean, cerr := NewPGStore(&trialSQL{Conn: tx.Conn(), book: b}, ExtVersion)
		if cerr != nil {
			t.Fatal(cerr)
		}
		if aerr := clean.RecordAudit(ctx, AuditRecord{SessionID: id, IntentID: in.IntentID,
			Kind: "EXT_N2C_AUDIT_FAULT_CLEARED", Detail: "rollback-only", AtUTC: at}); aerr != nil {
			t.Fatalf("the audit write still failed after the fault was removed: %v", aerr)
		}
		pre, perr := store.EntryTrail(ctx, in.ClientOrderID)
		if perr != nil || !pre.IntentCommitted || !pre.Unresolved {
			t.Fatalf("guard before the settlement: %+v %v", pre, perr)
		}
		attempts := b.wireAttemptsFor(in.ClientOrderID)
		ev := AbsentEntryEvidence{IntentID: in.IntentID, ClientOrderID: in.ClientOrderID,
			WireAttempts: attempts, BookProvenNoSend: attempts == 0,
			Source: "ext-n2c-store-only-book-zero-wire", AtUTC: at}
		if attempts != 0 {
			t.Fatalf("the package book recorded %d wire attempts for an identity that was never sent",
				attempts)
		}
		// A settlement of a DIFFERENT identity, or one without the evidence,
		// must be refused before anything is written.
		other := ev
		other.ClientOrderID = in.ClientOrderID + "-not-mine"
		if err = store.SettleAbsentEntry(ctx, other); err == nil {
			t.Fatal("an identity with no committed intent was settled")
		}
		unproven := ev
		unproven.BookProvenNoSend, unproven.WireAttempts = false, 1
		if err = store.SettleAbsentEntry(ctx, unproven); err == nil {
			t.Fatal("an identity with an unproven absence was settled")
		}
		if err = store.SettleAbsentEntry(ctx, ev); err != nil {
			t.Fatalf("the proven absence was not settled: %v", err)
		}
		post, qerr := store.EntryTrail(ctx, in.ClientOrderID)
		if qerr != nil || post.Unresolved || len(post.Kinds) != len(pre.Kinds)+1 {
			t.Fatalf("guard after the settlement: %+v %v", post, qerr)
		}
		for i := range pre.Kinds {
			if post.Kinds[i] != pre.Kinds[i] || post.Statuses[i] != pre.Statuses[i] {
				t.Fatal("the earlier history of the identity changed during its settlement")
			}
		}
		if !strings.HasPrefix(post.Statuses[len(post.Statuses)-1], "RESOLVED_ABSENT_NO_WIRE|") {
			t.Fatalf("the settlement did not use the production vocabulary: %v", post.Statuses)
		}
		if state, rerr := store.Recover(ctx); rerr != nil || extUnresolved(state, in.IntentID) {
			t.Fatalf("the production recovery guard still blocks a restart: %v", rerr)
		}

		must(b.closeNoSend(ctx, store, in))
		must(b.once("N2c-ok", 1))
		*n = base.Add(54 * time.Minute)
		var anchor time.Time
		sim := NewSimVenue()
		sim.beforeEntry = func(in Intent) error {
			side := "BUY"
			if in.Side == SideShort {
				side = "SELL"
			}
			return b.place(demo.OrderRequest{ClientOrderID: in.ClientOrderID, Type: "MARKET", Side: side, Quantity: fmt.Sprintf("%.8f", in.BaseQty)})
		}

		for _, phase := range []string{"long", "short", "recovery"} {
			t.Log("startup", phase, n.Sub(base))
			must(b.advance(phase))
			{
				g := b.guard
				b = resumeTrial(t, b)
				b.guard = g
				b.now = simulated
				epoch, wall := time.Now(), *n
				b.mono = func() time.Time { return epoch.Add(n.Sub(wall)) }
			}
			db, e := NewRollbackFixtureStore(tx, ExtVersion)
			must(e)
			db.db = &trialSQL{Conn: tx.Conn(), book: b}
			venue.advance(*n)
			svc, e := composeLoopbackRecorder(cfg, venue, simulated, db)
			must(e)
			p := svc.Process
			r := svc.Runtime
			r.eng.venue = sim
			must(b.bind(p))
			p.client.SetTrialTransport(attach(demo.DemoHost), nil)
			p.aux.src = pub
			if !p.aux.omitResearchFunding {
				t.Fatal("research mode")
			}
			if phase != "recovery" {
				res, e := (&ExtTrial{book: b}).StartStage(ctx, p)
				if e != nil {
					t.Fatal(res, e, r.Actions, r.eng.AuditIncomplete)
				}
			} else {
				must(p.Startup(ctx))
				if !r.episodeSettlementsKnown || r.episodeSettlements != 0 || anchor.IsZero() || !r.episode.FirstProvenFillUTC.Equal(anchor) {
					t.Fatal("restore", r.episode, anchor, r.Actions)
				}
			}
			must(b.reserve("ws"))
			fctx, cancel := context.WithCancel(ctx)
			defer cancel()
			done := make(chan struct{})
			go func() { defer close(done); _ = r.feed.Run(fctx, syntheticStreamDialer(), sleepCtx) }()
			h := &synthHarness{rt: r}
			for i := 0; !h.online() && i < 100; i++ {
				time.Sleep(time.Millisecond)
			}
			if !h.online() {
				t.Fatal("offline")
			}
			b.wsUntil = n.Add(17 * time.Minute)
			for i := 0; i < 34; i++ {
				venue.advance(*n)
				if n.Equal(n.Truncate(15 * time.Minute)) {
					bs, e := bars.ClosedBars(ctx, n.Add(-15*time.Minute), *n)
					must(e)
					if len(bs) != 1 {
						t.Fatal(len(bs))
					}
					msg := klinePayload(bs[0], "15m", true, true)
					must(b.frame(int64(len(msg))))
					_, e = r.feed.Apply(msg)
					must(e)
					r.feed.verifyStream(ctx, msg)
					if !b.wsMatched || b.wsInvalid {
						t.Fatal("latch")
					}
				}
				rep, e := r.Step(ctx)
				must(e)
				if done, why := b.terminal(); done {
					if stress && phase == "recovery" && strings.Contains(why, "funding budget") && b.slots(*n) == 10 && !b.guardAdmission() && b.counts["rate-halt"] == 0 {
						t.Log("INCOMPLETE", why, rep.Detail)
						break
					}
					t.Fatal(why)
				}
				if rep.Action == "OPEN_ENTRY" {
					if !b.wsMatched || b.slots(*n) > 4 || sim.position.BaseQty == 0 || phase == "long" && sim.position.Side != SideLong || phase == "short" && sim.position.Side != SideShort {
						t.Fatal("entry", rep.Detail)
					}
					in := r.eng.PersistedIntent()
					row, found, e := sim.OrderByClientID(ctx, in.ClientOrderID)
					must(e)
					if !found {
						t.Fatal(rep.Detail)
					}
					side := "BUY"
					if row.Side == SideShort {
						side = "SELL"
					}
					fills = append(fills, demo.UserTrade{ID: row.OrderID, OrderID: row.OrderID, Side: side, Symbol: in.Symbol, Price: fmt.Sprint(sim.position.EntryPrice), Qty: fmt.Sprint(row.FilledBaseQty), Commission: "0.001", CommissionAsset: "USDT", RealizedPnl: "0", Time: n.UnixMilli()})
					must(p.venue.recordTrades(ctx, db, in.SessionID, r.eng.Accounting().SessionStartUTC))
				}
				t.Logf("%s T+%v slots=%d %s %s pos=%v episode=%+v", phase, n.Sub(base), b.slots(*n), rep.Action, rep.Detail, sim.position.BaseQty, r.episode)
				if rep.Action == "MANAGE" {
					if phase != "recovery" || i > 0 {
						if r.run.Due() || !strings.Contains(rep.Detail, "holding a protected position") {
							t.Fatal("cadence", rep.Detail)
						}
					}
					if sim.position.BaseQty == 0 || !r.eng.Exposure().Protection.Covers(sim.position.BaseQty) || r.episode.FirstProvenFillUTC.IsZero() || !r.episodeSettlementsKnown {
						t.Fatal("management fail", r.Actions, fills)
					}
					var when, fill time.Time
					var settled int
					var known bool
					must(tx.QueryRow(ctx, "SELECT schedule_read_at_utc,first_proven_fill_utc,settlements_evidenced,settlement_evidence_known FROM demo_position_episodes WHERE episode_id=$1 AND closed_at_utc IS NULL", r.episode.EpisodeID).Scan(&when, &fill, &settled, &known))
					if !known || settled != 0 || !when.Equal(*n) || !fill.Equal(r.episode.FirstProvenFillUTC) || len(r.eng.AuditIncomplete) != 0 {
						t.Fatal(known, settled, when, fill, r.eng.AuditIncomplete)
					}
					t.Log("SQL receipt", when, "anchor", fill, "settlements", settled, "known", known)
					if phase == "recovery" && i == 0 && rep.Detail != "the management decision was HOLD" {
						t.Fatal(rep.Detail)
					}
					if stress && phase == "recovery" {
						*n = n.Add(30 * time.Second)
						continue
					}
					anchor = r.episode.FirstProvenFillUTC
					break
				}
				if i == 33 {
					t.Fatal(r.Actions, rep.Status, b.counts)
				}
				*n = n.Add(30 * time.Second)
			}
			cancel()
			<-done
			if phase != "short" {
				must(r.shutdownSafety(ctx))
				must(b.finish(ctx, r))
				end, e := db.Recover(ctx)
				must(e)
				if end.Episode.Active || end.OpenSessionID != "" {
					t.Fatal("not closed", end.Episode, end.OpenSessionID)
				}
				t.Log("closed", phase, "attempts", count, "slots", b.slots(*n), b.counts)
				if phase == "recovery" && ((stress && count != 15) || (!stress && count != 10)) {
					t.Fatal("attempt total", count)
				}
				if sim.position.BaseQty != 0 || len(sim.orders) != 0 {
					t.Fatal("close")
				}
				_, e = b.inventory(ctx, client, pub)
				must(e)
			}
			*n = n.Add(30 * time.Second)
		}
	})
	if readBaseline(ctx, t, pool) != before {
		t.Fatal("baseline")
	}
}
func mustMillis(s string) int64 { n, _ := strconv.ParseInt(s, 10, 64); return n }

func TestMechanicalFundingScope(t *testing.T) {
	b, _ := fundingBook(t)
	cfg := newDiscordHarness(t).cfg
	p := new(PublicBars)
	for _, phase := range []string{"long", "short", "recovery", "setup", "ai", "preflight"} {
		b.phase = phase
		p.mechanicalBudget(b, cfg)
		if p.omitResearchFunding != (phase == "long" || phase == "short" || phase == "recovery") {
			t.Fatal(phase)
		}
	}
	b.phase = "long"
	*cfg.Feed.RequireFunding = true
	p.mechanicalBudget(b, cfg)
	if p.omitResearchFunding {
		t.Fatal("required")
	}
	*cfg.Feed.RequireFunding = false
	b.guard.FundingAcceptance = ""
	p.mechanicalBudget(b, cfg)
	if p.omitResearchFunding {
		t.Fatal("no receipt")
	}
}
