package mvp

import (
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// THE HOLDING CLOCK, END TO END, INSIDE ONE ROLLED-BACK TRANSACTION.
//
// Same boundaries as the rest of this suite: the only target is the Owner's
// disposable local database, every statement including the draft DDL runs in
// one transaction that is ROLLED BACK, nothing is provisioned and nothing
// pre-existing is touched. The suite SKIPS when the isolation environment is
// not configured, so it can never silently run against something else.
//
// What is proven here is the property the deadline depends on: the anchor is
// the FIRST PROVEN FILL OF THIS EPISODE, taken from the fill row's own
// identity, and no later fill and no second episode can move it.
func TestTheEpisodeAnchorComesFromTheFirstProvenFillAndNeverMoves(t *testing.T) {
	ctx, pool := openDemoRepoDB(t)
	before := readBaseline(ctx, t, pool)
	if before.DemoTables != 0 {
		t.Fatalf("the test began with %d demo_* tables already present", before.DemoTables)
	}
	at := time.Date(2026, 12, 13, 9, 0, 0, 0, time.UTC)

	withDraftSchemaInRolledBackTx(ctx, t, pool, func(tx pgx.Tx) {
		store, err := NewRollbackFixtureStore(tx, "demo-mvp-xau-test")
		if err != nil {
			t.Fatalf("building the repository failed: %v", err)
		}
		if err := store.VerifySchema(ctx); err != nil {
			t.Fatalf("the draft schema is incomplete: %v", err)
		}
		if err := store.OpenSession(ctx, "xau-sess", at, "demo-mvp-xau-test"); err != nil {
			t.Fatalf("OpenSession: %v", err)
		}

		open := func(n string, when time.Time) {
			t.Helper()
			if err := store.CommitIntent(ctx, Intent{SessionID: "xau-sess", IntentID: "intent-" + n, ClientOrderID: "qtrs-xau-" + n, Symbol: "XAUUSDT", Side: SideLong, BaseQty: 0.014, ReferencePx: 3734.86, StopPrice: 3697.51, TakeProfit: 3790, CreatedUTC: when}); err != nil {
				t.Fatal(err)
			}
		}
		open("1", at)
		// An episode is opened BEFORE any fill is proven, so it starts
		// unanchored. No fill row yet is not an error: it is "not anchored".
		anchor, ok, err := store.AnchorEpisodeFromFills(ctx, "episode-intent-1", "xau-sess", 5001, at)
		if err != nil {
			t.Fatalf("anchoring with no fills must not error: %v", err)
		}
		if ok || !anchor.IsZero() {
			t.Fatalf("an episode with no proven fill must not be anchored, got %v (ok=%t)", anchor, ok)
		}

		if recovered, e := store.Recover(ctx); e != nil || !recovered.Episode.Active || recovered.Episode.Known {
			t.Fatalf("unproven: %+v %v", recovered.Episode, e)
		}
		if e := store.RecordEpisodeSettlements(ctx, "episode-intent-1", 0, true, []time.Time{at.Add(8 * time.Hour)}, at); e != nil {
			t.Fatal(e)
		}
		first := at.Add(2 * time.Minute)
		second := at.Add(9 * time.Minute)
		for _, f := range []VenueFill{
			{TradeID: 7001, OrderID: 5001, ClientOrderID: "qtrs-xau-1", Symbol: "XAUUSDT", Side: "BUY",
				Price: 3734.86, BaseQty: 0.008, CommissionAsset: "USDT", AtUTC: first},
			{TradeID: 7002, OrderID: 5001, ClientOrderID: "qtrs-xau-1", Symbol: "XAUUSDT", Side: "BUY",
				Price: 3735.12, BaseQty: 0.003, CommissionAsset: "USDT", AtUTC: second},
		} {
			if err := store.RecordFill(ctx, "xau-sess", f); err != nil {
				t.Fatalf("RecordFill %d: %v", f.TradeID, err)
			}
		}

		anchor, ok, err = store.AnchorEpisodeFromFills(ctx, "episode-intent-1", "xau-sess", 5001, at)
		if err != nil || !ok {
			t.Fatalf("the episode must anchor on its earliest proven fill: ok=%t err=%v", ok, err)
		}
		if !anchor.UTC().Equal(first) {
			t.Fatalf("the anchor must be the FIRST proven fill %s, got %s", first, anchor.UTC())
		}

		// A later fill — a top up, or a protective fill — must never move the
		// clock forward: a moved anchor is a silently extended deadline.
		again, ok2, err := store.AnchorEpisodeFromFills(ctx, "episode-intent-1", "xau-sess", 5001, at)
		if err != nil {
			t.Fatalf("re-anchoring errored: %v", err)
		}
		if ok2 {
			t.Fatal("an already-anchored episode must not be re-anchored")
		}
		_ = again
		var stored time.Time
		if err := tx.QueryRow(ctx,
			`SELECT first_proven_fill_utc FROM demo_position_episodes WHERE episode_id = 'episode-intent-1'`).
			Scan(&stored); err != nil {
			t.Fatalf("reading the anchor back failed: %v", err)
		}
		if !stored.UTC().Equal(first) {
			t.Fatalf("the stored anchor moved to %s", stored.UTC())
		}

		// Recovery reads the OPEN episode back as a known anchor, and the
		// holding window is computed from it — never from "now".
		rec, err := store.Recover(ctx)
		if err != nil {
			t.Fatalf("Recover: %v", err)
		}
		if !rec.Episode.Active || !rec.Episode.Known {
			t.Fatalf("the open episode must restore as active and known: %+v", rec.Episode)
		}
		if !rec.Episode.FirstProvenFillUTC.UTC().Equal(first) {
			t.Fatalf("recovery restored the anchor as %s, want %s",
				rec.Episode.FirstProvenFillUTC.UTC(), first)
		}
		if rec.Episode.Symbol != "XAUUSDT" {
			t.Fatalf("the episode must restore bound to its asset, got %q", rec.Episode.Symbol)
		}
		if rec.EpisodeSessionID != "xau-sess" {
			t.Fatalf("the episode's own session must restore, got %q", rec.EpisodeSessionID)
		}

		cfg := freshConfig(t)
		w, err := HoldingWindowFor(cfg, rec.Episode, at.Add(time.Hour))
		if err != nil {
			t.Fatalf("HoldingWindowFor: %v", err)
		}
		wantDeadline := first.Add(*cfg.Risk.Capital.MaxHoldingDuration)
		if !w.HoldingDeadlineUTC.Equal(wantDeadline) {
			t.Fatalf("the deadline must run from the proven fill: got %s want %s",
				w.HoldingDeadlineUTC, wantDeadline)
		}
		if w.CloseoutDue(wantDeadline.Add(-*cfg.Risk.Capital.CloseoutLead - time.Minute)) {
			t.Fatal("closeout must not be due before the lead begins")
		}
		if !w.CloseoutDue(wantDeadline.Add(-*cfg.Risk.Capital.CloseoutLead)) {
			t.Fatal("closeout must be due at the start of the lead")
		}

		// Settlement evidence is SEPARATE evidence, and unknown is recorded as
		// unknown rather than as zero.
		if err := store.RecordEpisodeSettlements(ctx, "episode-intent-1", 0, false,
			[]time.Time{at.Add(3 * time.Hour)}, at); err != nil {
			t.Fatalf("RecordEpisodeSettlements: %v", err)
		}
		rec, err = store.Recover(ctx)
		if err != nil {
			t.Fatalf("Recover after unknown evidence: %v", err)
		}
		if rec.Episode.Active && rec.Episode.Known {
			t.Fatal("an episode whose settlement evidence is UNKNOWN must not restore as fully known")
		}

		// A closed episode stays readable and must never anchor the next one.
		if err := store.RecordEpisodeSettlements(ctx, "episode-intent-1", 1, true, nil, at); err != nil {
			t.Fatalf("RecordEpisodeSettlements (known): %v", err)
		}
		if err := store.CloseEpisode(ctx, "episode-intent-1", at.Add(2*time.Hour), "FLAT_VERIFIED"); err != nil {
			t.Fatalf("CloseEpisode: %v", err)
		}
		rec, err = store.Recover(ctx)
		if err != nil {
			t.Fatalf("Recover after close: %v", err)
		}
		if rec.Episode.Active {
			t.Fatalf("a closed episode must not restore as an open one: %+v", rec.Episode)
		}
		var closed int
		if err := tx.QueryRow(ctx,
			`SELECT count(*) FROM demo_position_episodes WHERE episode_id='episode-intent-1'
			   AND closed_at_utc IS NOT NULL AND first_proven_fill_utc IS NOT NULL`).
			Scan(&closed); err != nil {
			t.Fatalf("reading the closed episode back failed: %v", err)
		}
		if closed != 1 {
			t.Fatal("the closed episode and its anchor must both stay readable")
		}

		// A second episode in the SAME session anchors on its own fills only.
		// This is exactly what a session-wide MIN(filled_at_utc) would get
		// wrong: it would hand the new position the dead one's clock.
		open("2", at.Add(3*time.Hour))
		third := at.Add(3*time.Hour + 4*time.Minute)
		if err := store.RecordFill(ctx, "xau-sess", VenueFill{TradeID: 7003, OrderID: 5002,
			ClientOrderID: "qtrs-xau-2", Symbol: "XAUUSDT", Side: "SELL", Price: 3740.00,
			BaseQty: 0.006, CommissionAsset: "USDT", AtUTC: third}); err != nil {
			t.Fatalf("RecordFill (second episode): %v", err)
		}
		anchor2, ok, err := store.AnchorEpisodeFromFills(ctx, "episode-intent-2", "xau-sess", 5002,
			at.Add(3*time.Hour))
		if err != nil || !ok {
			t.Fatalf("the second episode must anchor on its own fill: ok=%t err=%v", ok, err)
		}
		if !anchor2.UTC().Equal(third) {
			t.Fatalf("the second episode anchored on %s, want its own fill %s", anchor2.UTC(), third)
		}
	})

	// And the surrounding database is byte-for-byte what it was.
	after := readBaseline(ctx, t, pool)
	if after != before {
		t.Fatalf("the disposable database changed: before %+v after %+v", before, after)
	}
}
