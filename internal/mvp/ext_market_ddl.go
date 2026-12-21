package mvp

import (
	"context"
	"fmt"
	"github.com/jackc/pgx/v5"
	"strings"
	"time"
)

const marketDDLHash = "b8a5d39a75555caed69d4e3e7a551af8f76980cde9bfe59aaeb4a6937ab05a04"

func marketDDL(raw []byte) ([]string, error) {
	if digest(raw) != marketDDLHash {
		return nil, errTrial
	}
	var body []string
	for _, l := range strings.Split(string(raw), "\n") {
		if !strings.HasPrefix(strings.TrimSpace(l), "--") {
			body = append(body, l)
		}
	}
	var ops []string
	for _, s := range strings.Split(strings.Join(body, "\n"), ";") {
		s = strings.TrimSpace(s)
		if s == "" {
			continue
		}
		if !strings.HasPrefix(s, "ALTER TABLE market_") {
			return nil, errTrial
		}
		ops = append(ops, s)
	}
	if len(ops) != 12 {
		return nil, errTrial
	}
	return ops, nil
}

type readOne interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}

var marketTables = []string{"market_series", "market_funding_events", "market_open_interest_observations", "market_open_interest_aggregates"}

// One read snapshot for the four immutable migration identities, validated
// constraints and data. Only the digest leaves this function.
func marketState(ctx context.Context, q readOne, paired bool) (string, error) {
	const check = `WITH checked AS (
 SELECT relname::text AS n,conname::text AS k,pg_get_constraintdef(c.oid) AS def
 FROM pg_constraint c JOIN pg_class r ON r.oid=c.conrelid
 WHERE r.relnamespace='public'::regnamespace AND contype='c' AND convalidated AND relname::text=ANY($1::text[])
 AND conname::text IN (relname||'_symbol_check',relname||'_contract_type_check',relname||'_asset_pair_check'))
 SELECT (SELECT count(*)=4 AND bool_and(checksum=CASE version
 WHEN '0001_phase0_init.sql' THEN 'c0fe44d601709ea6863c24caaa29f7f0166a515f17b1bf58edf2f195c73711c4'
 WHEN '0002_news_intelligence.sql' THEN '66b7634f9f800033c92f0b5ee291a1db8a06b2c3fbfd9b77f60f9c39ee953c00'
 WHEN '0003_notification_outbox.sql' THEN '808c33fd70967443aa6db8771536100bc38c22d750d1ca25ac0d85c3d5b2422c'
 WHEN '0004_market_data.sql' THEN 'fc6c4803dd361a097b7f6148c78109280f9a1db6144bb27237e5b3379475bdf0' ELSE 'INVALID' END) FROM public.schema_migrations),
 (SELECT count(*) FROM checked),
 (SELECT bool_and(CASE WHEN $2::bool THEN k=n||'_asset_pair_check' AND def = $$CHECK ((((symbol = 'BTCUSDT'::text) AND (contract_type = 'PERPETUAL'::text)) OR ((symbol = 'XAUUSDT'::text) AND (contract_type = 'TRADIFI_PERPETUAL'::text))))$$
 ELSE (k=n||'_symbol_check' AND def = $$CHECK ((symbol = 'BTCUSDT'::text))$$ OR k=n||'_contract_type_check' AND def = $$CHECK ((contract_type = 'PERPETUAL'::text))$$) AND def NOT LIKE '%XAUUSDT%' END) FROM checked)`
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	sql := check
	for _, table := range marketTables {
		sql += fmt.Sprintf(",(SELECT count(*)::text||':'||md5(coalesce(string_agg(h,'' ORDER BY h),'')) FROM (SELECT md5(to_jsonb(x)::text) h FROM public.%s x) rows)", table)
	}
	var history, valid bool
	var count int
	var v [4]string
	expected := 8
	if paired {
		expected = 4
	}
	if err := q.QueryRow(ctx, sql, marketTables, paired).Scan(&history, &count, &valid, &v[0], &v[1], &v[2], &v[3]); err != nil {
		return "", err
	}
	if !history || !valid || count != expected {
		return "", errTrial
	}
	return digest([]byte(strings.Join(v[:], "|"))), nil
}
func applyMarket(ctx context.Context, tx pgx.Tx, ops []string, before string) error {
	if _, err := tx.Exec(ctx, "SET LOCAL lock_timeout='2s'"); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, "SET LOCAL statement_timeout='5s'"); err != nil {
		return err
	}
	var locked bool
	if err := tx.QueryRow(ctx, "SELECT pg_try_advisory_xact_lock(6010006)").Scan(&locked); err != nil || !locked {
		return errTrial
	}
	if _, err := tx.Exec(ctx, "LOCK TABLE public.market_series, public.market_funding_events, public.market_open_interest_observations, public.market_open_interest_aggregates IN ACCESS EXCLUSIVE MODE"); err != nil {
		return err
	}
	if x, e := marketState(ctx, tx, false); e != nil || x != before {
		return errTrial
	}
	for _, op := range ops {
		if _, err := tx.Exec(ctx, op); err != nil {
			return err
		}
	}
	if x, e := marketState(ctx, tx, true); e != nil || x != before {
		return errTrial
	}
	return nil
}
func (t *ExtTrial) marketRead(ctx context.Context, target RecordingTarget, dsn string, paired, installed bool) (string, error) {
	c, e := target.ConnectCounted(ctx, dsn, t)
	if e != nil {
		return "", errTrial
	}
	defer c.Close(ctx)
	db := &trialSQL{Conn: c, book: t.book}
	if installed {
		s, e := NewPGStore(db, trialVersion)
		if e != nil || s.VerifySchema(ctx) != nil {
			return "", errTrial
		}
		var shape bool
		if e = db.QueryRow(ctx, `SELECT (SELECT count(*)=13 FROM pg_class WHERE relnamespace='public'::regnamespace AND left(relname,5)='demo_' AND relkind='r') AND (SELECT count(*)=11 FROM pg_indexes WHERE schemaname='public' AND left(tablename,5)='demo_' AND indexdef LIKE 'CREATE INDEX %') AND (SELECT count(*)=2 FROM information_schema.columns WHERE table_schema='public' AND table_name='demo_sessions' AND column_name IN ('symbol','contract_type')) AND to_regclass('public.demo_position_episodes') IS NOT NULL`).Scan(&shape); e != nil || !shape {
			return "", errTrial
		}
	}
	return marketState(ctx, db, paired)
}
func (t *ExtTrial) InstallMarket(ctx context.Context, target RecordingTarget, dsn string, raw []byte) error {
	b := t.book
	ops, e := marketDDL(raw)
	if e != nil || b.guard == nil || b.phase != "setup" || target != approvedTarget || b.counts["ddl-ok"] != 1 || b.once("market-attempt", 1) != nil {
		return errTrial
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	before, e := t.marketRead(ctx, target, dsn, false, true)
	if e != nil || before != b.tag("ddl-ok") || b.reserveN("sql", 29, false) != nil || b.reserveN("write", 12, false) != nil {
		return errTrial
	}
	c, e := target.ConnectCounted(ctx, dsn, t)
	if e != nil {
		return errTrial
	}
	defer c.Close(ctx)
	tx, e := c.Begin(ctx)
	if e != nil {
		return errTrial
	}
	if applyMarket(ctx, tx, ops, before) != nil || !b.now().Before(b.until) {
		if tx.Rollback(ctx) != nil {
			return ErrIntentUnknown
		}
		return errTrial
	}
	if tx.Commit(ctx) != nil {
		_, _ = t.marketRead(ctx, target, dsn, true, true) // observe only, never retry DDL
		return ErrIntentUnknown
	}
	after, e := t.marketRead(ctx, target, dsn, true, true)
	if e != nil || after != before {
		return ErrIntentUnknown
	}
	return b.mark("market-ok", after)
}
func (b *trialBook) tag(k string) string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.syncLocked() != nil {
		return ""
	}
	for _, e := range b.history {
		if e.Kind == k {
			return e.ID
		}
	}
	return ""
}
func (b *trialBook) mark(k, id string) error {
	return b.record(func() (trialEvent, bool) {
		return trialEvent{Kind: k, ID: id}, b.counts[k] == 0 && b.windowLocked() == trialOpen
	})
}
