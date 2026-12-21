package mvp

import (
	"github.com/jackc/pgx/v5"
	"os"
	"testing"
	"time"
)

func TestGuardedXAUProofRollback(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		raw, err := os.ReadFile("../../migrations/drafts/0006_tradfi_asset_draft.sql")
		if err != nil {
			t.Fatal(err)
		}
		ops, err := marketDDL(raw)
		if err != nil {
			t.Fatal(err)
		}
		state, err := marketState(ctx, tx, false)
		if err != nil {
			t.Fatal(err)
		}
		if err := applyMarket(ctx, tx, ops, state); err != nil {
			t.Fatal(err)
		}
		if _, err = marketState(ctx, tx, false); err == nil {
			t.Fatal("old constraints reported after ALTER")
		}
		store, err := NewRollbackFixtureStore(tx, trialVersion)
		if err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC()
		id := "EXT-N2-rollback"
		if err := store.OpenSession(ctx, id, now, trialVersion); err != nil {
			t.Fatal(err)
		}
		if _, e := rawEpisodeProof(ctx, tx, id); e == nil {
			t.Fatal("missing")
		}
		if e := store.CommitIntent(ctx, Intent{SessionID: id, IntentID: id + "-intent", ClientOrderID: id + "-client", Symbol: "XAUUSDT", Side: SideLong, BaseQty: .001, ReferencePx: 3734.86, StopPrice: 3697.51, TakeProfit: 3790.88, CreatedUTC: now, DecisionNote: "EXT-001 NO WIRE"}); e != nil {
			t.Fatal(e)
		}
		if p, e := rawEpisodeProof(ctx, tx, id); e != nil {
			t.Fatalf("raw %+v %v", p, e)
		}
		for _, sql := range []string{
			"update demo_position_episodes set client_order_id='wrong'",
			"update demo_position_episodes set first_proven_fill_utc=opened_at_utc",
			"update demo_position_episodes set venue_order_id=12",
			"insert into demo_position_episodes(episode_id,session_id,symbol,contract_type,opened_at_utc) select 'other',session_id,symbol,contract_type,opened_at_utc from demo_position_episodes",
		} {
			if _, e := tx.Exec(ctx, "SAVEPOINT guard_case"); e != nil {
				t.Fatal(e)
			}
			if _, e := tx.Exec(ctx, sql); e != nil {
				t.Fatal(e)
			}
			if _, e := rawEpisodeProof(ctx, tx, id); e == nil {
				t.Fatal(sql)
			}
			if _, e := tx.Exec(ctx, "ROLLBACK TO SAVEPOINT guard_case"); e != nil {
				t.Fatal(e)
			}
		}
	})
	if readBaseline(ctx, t, pool) != before {
		t.Fatal("changed baseline")
	}
}
