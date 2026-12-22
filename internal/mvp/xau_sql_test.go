package mvp

import (
	"context"
	"errors"
	"github.com/jackc/pgx/v5"
	"os"
	"qtrs/internal/market"
	"strings"
	"testing"
	"time"
)

func TestXAUForwardMarketDraftRollback(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if e := tx.Rollback(ctx); e != nil {
			t.Fatal(e)
		}
	}()
	raw, e := os.ReadFile("../../migrations/drafts/0006_tradfi_asset_draft.sql")
	if e != nil {
		t.Fatal(e)
	}
	var sql string
	for _, l := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			sql += l + " "
		}
	}
	n := 0
	for _, q := range strings.Split(sql, ";") {
		q = strings.TrimSpace(q)
		if q == "" {
			continue
		}
		if !strings.HasPrefix(q, "ALTER TABLE market_") {
			t.Fatal("unexpected statement")
		}
		n++
	}
	if n != 12 {
		t.Fatal(n)
	}
	if _, err = tx.Exec(ctx, string(raw)); err != nil {
		t.Fatal(err)
	}
	// Supply explicit negative keys. Sequence increments survive rollback.
	var tf string
	if e := tx.QueryRow(ctx, "select x from unnest(array['1m','5m','15m','1h','4h']) x where not exists(select 1 from market_series where series_kind='mark' and timeframe=x) limit 1").Scan(&tf); e != nil {
		t.Fatal(e)
	}
	for j, pair := range [][2]string{{"BTCUSDT", "PERPETUAL"}, {"XAUUSDT", "TRADIFI_PERPETUAL"}} {
		for _, q := range []string{
			"INSERT INTO market_series VALUES($1,'binance','futures_usdm',$2,$3,'mark','" + tf + "','production_public')",
			"INSERT INTO market_funding_events VALUES($1,'binance','futures_usdm',$2,$3,'production_public','rest_public','settled',now(),0,NULL,NULL,0,now(),now(),now(),now(),'fixture')",
			"INSERT INTO market_open_interest_observations VALUES($1,'binance','futures_usdm',$2,$3,'production_public','rest_public','5m',now(),1,NULL,'base_contracts',0,now(),now(),now(),now(),'fixture')",
			"INSERT INTO market_open_interest_aggregates VALUES($1,'binance','futures_usdm',$2,$3,'5m',now(),now()+interval '5 minute','base_contracts',1,1,1,1,1,'derived',now(),now(),now(),now())",
		} {
			for k := 0; k < 2; k++ {
				tag, e := tx.Exec(ctx, q+" ON CONFLICT DO NOTHING", -100-j-k*10, pair[0], pair[1])
				if e != nil {
					t.Fatal(e)
				}
				if tag.RowsAffected() != int64(1-k) {
					t.Fatalf("uniqueness %s %s %d", pair[0], q, tag.RowsAffected())
				}
			}
		}
	}
	rows, e := tx.Query(ctx, "SELECT symbol,contract_type FROM market_series WHERE series_id IN (-100,-101) ORDER BY symbol")
	if e != nil {
		t.Fatal(e)
	}
	got := ""
	for rows.Next() {
		var id market.SeriesIdentity
		if e = rows.Scan(&id.Symbol, &id.ContractType); e != nil {
			t.Fatal(e)
		}
		got += market.DefaultUnits(id).BaseVolume
	}
	if rows.Err() != nil || got != "BTCXAU" {
		t.Fatal(got, rows.Err())
	}
	var nBTC int
	if err = tx.QueryRow(ctx, "SELECT count(*) FROM market_series WHERE series_id>0 AND symbol='BTCUSDT' AND contract_type='PERPETUAL'").Scan(&nBTC); err != nil || nBTC != before.Identities {
		t.Fatal(nBTC, err)
	}
}

func TestXAUComposedSQLUnknownRestart(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	defer func() {
		if readBaseline(ctx, t, pool) != before {
			t.Fatal("fingerprint changed")
		}
	}()
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		db, e := NewRollbackFixtureStore(tx, "xau-test")
		if e != nil {
			t.Fatal(e)
		}
		h := synthWithSQL(t, ScenarioUnknownEntry, nil, nil)
		defer h.stop()
		h.command("/start")
		h.stepUntil(5, "protected", filledAndProtected)
		// Replay the loopback recorder into rollback SQL. A caller-owned
		// transaction must never authorize a DemoVenue send.
		mem := h.rt.eng.recorder.(*MemoryStore)
		if len(mem.Intents) != 1 || len(mem.UnknownAcks) != 1 {
			t.Fatal("missing unknown intent")
		}
		for _, in := range mem.Intents {
			must := func(err error) {
				if err != nil {
					t.Fatal(err)
				}
			}
			must(db.OpenSession(ctx, in.SessionID, in.CreatedUTC, "test"))
			must(db.CommitIntent(ctx, in))
			must(db.RecordSubmission(ctx, in.IntentID, in.ClientOrderID, in.CreatedUTC))
			must(db.RecordUnknownAcknowledgement(ctx, in.ClientOrderID, "transport error", in.CreatedUTC))
			var entry synOrder
			h.venue(func(v *SyntheticVenue) { entry = *v.orders[in.ClientOrderID] })
			must(db.RecordEpisodeSettlements(ctx, "episode-"+in.IntentID, 0, true, h.rt.episodeSchedule, in.CreatedUTC))
			unknown, err := db.Recover(ctx)
			must(err)
			if len(unknown.UnresolvedIntents) != 1 || unknown.Episode.Known {
				t.Fatal("lost UNKNOWN")
			}
			must(db.RecordFill(ctx, in.SessionID, VenueFill{TradeID: 77, OrderID: entry.ID, Symbol: in.Symbol, Side: entry.Side, Price: entry.AvgPx, BaseQty: h.status().FilledBaseQty, CommissionAsset: "USDT", AtUTC: in.CreatedUTC}))
			_, ok, err := db.AnchorEpisodeFromFills(ctx, "episode-"+in.IntentID, in.SessionID, entry.ID, in.CreatedUTC)
			must(err)
			if !ok {
				t.Fatal("no anchor")
			}
		}
		s, e := db.Recover(ctx)
		if e != nil || s.OpenSessionSymbol != "XAUUSDT" || !s.Episode.Active || !s.Episode.Known {
			t.Fatalf("episode %+v note %s err %v audit %v", s.Episode, s.EpisodeNote, e, h.rt.eng.AuditIncomplete)
		}
		h2 := synthWithSQL(t, ScenarioNominal, h, db)
		defer h2.stop()
		if !h2.rt.episode.FirstProvenFillUTC.Equal(s.Episode.FirstProvenFillUTC) || !h2.rt.episodeSettlementsKnown {
			t.Fatal("restart lost evidence")
		}
		h2.command("/stop")
		h2.step()
		if countPrefix(h2.svc.Venue.Mutations(), "SubmitEntry ") != 1 {
			t.Fatal(h2.svc.Venue.Mutations())
		}
		h2.assertSigned()
		h2.rt.schedule = func(_ context.Context, now time.Time, _ time.Duration) FundingSchedule {
			return FundingSchedule{ReadOK: true, SettlementHistory: []time.Time{now.Add(-8 * time.Hour)}, NextSettlementsUTC: []time.Time{now.Add(time.Hour), now.Add(2 * time.Hour), now.Add(8 * time.Hour)}}
		}
		h2.rt.refreshFunding(ctx, h2.now())
		if !h2.rt.fundingExit {
			t.Fatal("changed interval did not force closeout")
		}
		if due, _ := h2.rt.closeoutDue(h2.now()); !due {
			t.Fatal("missing early cutoff")
		}
		recovered, err := db.Recover(ctx)
		if err != nil || len(recovered.EpisodeSchedule) != 3 || !recovered.Episode.FirstProvenFillUTC.Equal(s.Episode.FirstProvenFillUTC) {
			t.Fatal("schedule not independently restored", err)
		}
	})
}
func TestXAURecoveryOrphanAndOperations(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		must := func(e error) {
			if e != nil {
				t.Fatal(e)
			}
		}
		db, e := NewRollbackFixtureStore(tx, "xau")
		must(e)
		must(db.OpenSession(ctx, "s", fixedNow, "xau"))
		must(db.CommitIntent(ctx, Intent{IntentID: "i", SessionID: "s", ClientOrderID: "entry", Symbol: "XAUUSDT", Side: SideLong, BaseQty: .014, ReferencePx: 3734.86, StopPrice: 3697.51, TakeProfit: 3790.88, CreatedUTC: fixedNow}))
		for _, op := range []string{OpProtection, OpCancel, OpExit} {
			must(db.recordOrderEvent(ctx, "i", op, op+"_ACK_UNKNOWN", "UNKNOWN", nil, nil, fixedNow))
		}
		state, e := db.Recover(ctx)
		must(e)
		families := map[string]bool{}
		for _, u := range state.UnresolvedIntents {
			families[u.Operation] = u.Symbol == "XAUUSDT" && u.SessionID == "s"
		}
		for _, op := range []string{OpEntry, OpProtection, OpCancel, OpExit} {
			if !families[op] {
				t.Fatal(op)
			}
		}
		must(db.recordOrderEvent(ctx, "", "orphan", "EXIT_ACK_UNKNOWN", "UNKNOWN", nil, nil, fixedNow))
		if _, e = db.Recover(ctx); !errors.Is(e, ErrConfigInvalid) {
			t.Fatal("orphan not refused", e)
		}
	})
}
