package notification

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/intel"
	"qtrs/internal/storage"
	"qtrs/internal/testdb"
)

// assertDiscordAPIWireAllowlist requires exactly content + allowed_mentions keys.
func assertDiscordAPIWireAllowlist(t *testing.T, body []byte) {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil {
		t.Fatalf("wire json: %v", err)
	}
	if len(m) != 2 {
		t.Fatalf("wire key count=%d want=2 keys=%v", len(m), m)
	}
	if _, ok := m["content"]; !ok {
		t.Fatal("wire missing content")
	}
	if _, ok := m["allowed_mentions"]; !ok {
		t.Fatal("wire missing allowed_mentions")
	}
	for _, banned := range []string{"qtrs_kind", "event_id", "revision_no", "verification"} {
		if _, ok := m[banned]; ok {
			t.Fatalf("wire must not include %s", banned)
		}
	}
	mentions, ok := m["allowed_mentions"].(map[string]any)
	if !ok {
		t.Fatalf("allowed_mentions type %T", m["allowed_mentions"])
	}
	parse, ok := mentions["parse"].([]any)
	if !ok || len(parse) != 0 {
		t.Fatalf("allowed_mentions.parse=%v", mentions["parse"])
	}
}

// outbox integration suites require disposable write clearance + migration 0003.
// Without TEST_DATABASE_URL / QTRS_TEST_DB_APPROVED_IDENTITY / DATABASE_URL they SKIP
// via testdb.MustOpenIsolatedPoolForTest (no connection attempted when unset).

func openOutboxTestPool(t *testing.T) (context.Context, context.CancelFunc, *pgxpool.Pool, testdb.Identity, testdb.DSNTarget) {
	t.Helper()
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel, pool := testdb.MustOpenIsolatedPoolForTest(t, 60*time.Second)
	cfg := testdb.FromEnv()
	approved, err := testdb.ParseIdentity(cfg.ApprovedIdentity)
	if err != nil {
		pool.Close()
		cancel()
		t.Fatal(err)
	}
	fallback, err := testdb.ParseDSNTarget(cfg.TestDatabaseURL)
	if err != nil {
		pool.Close()
		cancel()
		t.Fatal(err)
	}
	m := &storage.Migrator{Pool: pool, Dir: filepath.Join(root, "migrations", "sql")}
	if _, err := m.Up(ctx); err != nil {
		pool.Close()
		cancel()
		t.Fatalf("migrate: %v", err)
	}
	var regclass *string
	if err := pool.QueryRow(ctx, `SELECT to_regclass('public.notification_outbox')::text`).Scan(&regclass); err != nil {
		pool.Close()
		cancel()
		t.Fatal(err)
	}
	if regclass == nil || *regclass == "" {
		pool.Close()
		cancel()
		t.Fatal("notification_outbox missing after migrate; expected 0003 applied on disposable target")
	}
	return ctx, cancel, pool, approved, fallback
}

func truncateOutbox(t *testing.T, ctx context.Context, pool *pgxpool.Pool, approved testdb.Identity, fallback testdb.DSNTarget) {
	t.Helper()
	conn, err := pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Release()
	if err := testdb.AuthorizeConnected(ctx, conn.Conn(), approved, fallback); err != nil {
		t.Fatalf("refusing outbox truncate: %v", err)
	}
	if _, err := conn.Exec(ctx, `TRUNCATE notification_outbox RESTART IDENTITY`); err != nil {
		t.Fatalf("truncate notification_outbox: %v", err)
	}
}

func verifiedItem(eventID string) intel.Item {
	sum := "summary"
	src := "fixture"
	ce := "fact-line"
	pa := "judgment-line"
	return intel.Item{
		EventID:            eventID,
		VerificationStatus: "VERIFIED",
		FeatureReady:       true,
		Title:              "fixture title",
		AISummary:          &sum,
		Source:             &src,
		CounterEvidence:    &ce,
		PricedInAssessment: &pa,
	}
}

func TestEventKeyVerifiedStable(t *testing.T) {
	a := EventKeyVerified("evt-a", 1)
	b := EventKeyVerified("evt-a", 1)
	c := EventKeyVerified("evt-a", 2)
	if a != b || a == c {
		t.Fatalf("keys a=%s b=%s c=%s", a, b, c)
	}
}

func TestEnqueueRollbackAndDedup(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	item := verifiedItem("v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Rollback(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rollback must leave 0 rows, got %d", n)
	}

	tx, err = pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := o.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("dedup expected 1 row, got %d", n)
	}
}

func TestEnqueueSkipsWhenDisabledOrNotReady(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	disabled := &Outbox{Pool: pool, Enabled: false}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	item := verifiedItem("v1:sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb")
	if err := disabled.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	notReady := item
	notReady.FeatureReady = false
	enabled := &Outbox{Pool: pool, Enabled: true}
	if err := enabled.EnqueueEligibleRevision(ctx, tx, notReady, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("expected 0 rows, got %d", n)
	}
}

func TestClaimFenceLeaseExpiryAndStaleAck(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	now := time.Date(2026, 12, 2, 0, 0, 0, 0, time.UTC)
	o := &Outbox{Pool: pool, Enabled: true, Now: func() time.Time { return now }, LeaseTTL: time.Minute}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	item := verifiedItem("v1:sha256:cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc")
	if err := o.EnqueueEligibleRevision(ctx, tx, item, 3); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}

	batch, err := o.ClaimBatch(ctx, "owner-a", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 {
		t.Fatalf("claim got %d", len(batch))
	}
	row := batch[0]
	fence1 := row.FenceToken

	// Stale fence must fail finalize.
	if err := o.MarkSent(ctx, row.ID, fence1-1, "stale", "m0"); err == nil {
		t.Fatal("expected stale fence error")
	}

	// Lease expiry reclaim: advance clock past lease.
	o.Now = func() time.Time { return now.Add(2 * time.Minute) }
	batch2, err := o.ClaimBatch(ctx, "owner-b", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch2) != 1 {
		t.Fatalf("lease expiry reclaim got %d", len(batch2))
	}
	if batch2[0].FenceToken <= fence1 {
		t.Fatalf("expected fence bump after reclaim, old=%d new=%d", fence1, batch2[0].FenceToken)
	}
	// Original fence must no longer finalize.
	if err := o.MarkSent(ctx, row.ID, fence1, "old", "m-old"); err == nil {
		t.Fatal("expected stale fence after reclaim")
	}
	if err := o.MarkSent(ctx, batch2[0].ID, batch2[0].FenceToken, "ok", "m1"); err != nil {
		t.Fatal(err)
	}
}

func TestClaimSkipsAcceptanceConsumed(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	key := CanonicalAcceptanceBudgetEventKey
	payload, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	if err := o.InsertAcceptancePending(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	row, err := o.ConsumeAcceptance(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if row.Status != StatusUnknown || row.FenceToken < 1 {
		t.Fatalf("unexpected consume row %+v", row)
	}
	batch, err := o.ClaimBatch(ctx, "owner", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 0 {
		t.Fatalf("consumed acceptance must not be reclaimable, got %d", len(batch))
	}
	// Second consume must fail (no pending).
	if _, err := o.ConsumeAcceptance(ctx, key); err == nil {
		t.Fatal("expected second consume to fail")
	}
}

func TestDispatcherFakeHTTPOutcomes(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()

	// Research wire allowlist via httptest (stored payload == POST body).
	truncateOutbox(t, ctx, pool, approved, fallback)
	{
		o := &Outbox{Pool: pool, Enabled: true}
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		item := verifiedItem("v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
		if err := o.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		var stored []byte
		if err := pool.QueryRow(ctx, `SELECT payload_redacted FROM notification_outbox LIMIT 1`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		assertDiscordAPIWireAllowlist(t, stored)
		var gotBody []byte
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotBody, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m-wire","channel_id":"c-wire"}`))
		}))
		defer srv.Close()
		tr := &HTTPDiscordTransport{WebhookURL: srv.URL, ExpectedChannelID: "c-wire", Client: srv.Client()}
		res := tr.Send(ctx, stored)
		if res.Kind != "sent" {
			t.Fatalf("research wire send kind=%s err=%v", res.Kind, res.Err)
		}
		assertDiscordAPIWireAllowlist(t, gotBody)
		if !reflect.DeepEqual(gotBody, stored) && string(gotBody) != string(stored) {
			// JSON object key order may differ after marshal; semantic check already done.
			var gotMap, storeMap map[string]any
			if err := json.Unmarshal(gotBody, &gotMap); err != nil {
				t.Fatal(err)
			}
			if err := json.Unmarshal(stored, &storeMap); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(gotMap, storeMap) {
				t.Fatalf("wire body != stored payload got=%v store=%v", gotMap, storeMap)
			}
		}
	}

	cases := []struct {
		name   string
		script SendResult
		want   string
	}{
		{"sent", SendResult{Kind: "sent", Status: 200, Ack: "fake-ok", MessageID: "m-ok", ChannelID: "c1"}, StatusSent},
		{"retryable_429", SendResult{Kind: "retryable", Status: 429, RetryAfter: time.Second, Err: fmt.Errorf("discord 429")}, StatusPending},
		{"retryable_5xx", SendResult{Kind: "retryable", Status: 503, Err: fmt.Errorf("discord 503")}, StatusPending},
		{"permanent_4xx", SendResult{Kind: "permanent", Status: 403, Err: fmt.Errorf("discord 403")}, StatusFailedPermanent},
		{"ambiguous", SendResult{Kind: "unknown", Status: 200, Err: fmt.Errorf("ambiguous discord ack")}, StatusUnknown},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			truncateOutbox(t, ctx, pool, approved, fallback)
			o := &Outbox{Pool: pool, Enabled: true}
			tx, err := pool.Begin(ctx)
			if err != nil {
				t.Fatal(err)
			}
			item := verifiedItem(fmt.Sprintf("v1:sha256:%064d", i+1))
			if err := o.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
				_ = tx.Rollback(ctx)
				t.Fatal(err)
			}
			if err := tx.Commit(ctx); err != nil {
				t.Fatal(err)
			}
			ft := &FakeTransport{Script: []SendResult{tc.script}}
			d := &Dispatcher{Outbox: o, Transport: ft, Owner: "test-dispatch", BatchSize: 1, Enabled: true}
			n, err := d.RunOnce(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if n != 1 {
				t.Fatalf("claimed %d", n)
			}
			var status string
			if err := pool.QueryRow(ctx, `SELECT status FROM notification_outbox LIMIT 1`).Scan(&status); err != nil {
				t.Fatal(err)
			}
			if status != tc.want {
				t.Fatalf("status=%s want=%s", status, tc.want)
			}
		})
	}
}

func TestAcceptanceSendOneAttemptNoRetry(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	key := CanonicalAcceptanceBudgetEventKey
	payload, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	assertDiscordAPIWireAllowlist(t, payload)
	if err := o.InsertAcceptancePending(ctx, key, payload); err != nil {
		t.Fatal(err)
	}
	var gotBody []byte
	posts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		posts++
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"message":"err"}`))
	}))
	defer srv.Close()
	tr := &HTTPDiscordTransport{WebhookURL: srv.URL, ExpectedChannelID: "c-accept", Client: srv.Client()}
	outcome, err := RunAcceptanceSend(ctx, o, tr, key)
	if outcome != "failed_permanent" {
		t.Fatalf("outcome=%s err=%v", outcome, err)
	}
	if posts != 1 {
		t.Fatalf("expected exactly one HTTP POST, got %d", posts)
	}
	assertDiscordAPIWireAllowlist(t, gotBody)
	var status, ack string
	if err := pool.QueryRow(ctx, `SELECT status, COALESCE(acknowledgment,'') FROM notification_outbox WHERE event_key=$1`, key).Scan(&status, &ack); err != nil {
		t.Fatal(err)
	}
	if status != StatusFailedPermanent {
		t.Fatalf("status=%s", status)
	}
	// acknowledgment may be overwritten on permanent finalize; ensure not reclaimable as pending.
	batch, err := o.ClaimBatch(ctx, "x", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 0 {
		t.Fatalf("must not reclaim after acceptance attempt, got %d", len(batch))
	}
}

func TestClaimBatchAllowKeyFilters(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	a := verifiedItem("v1:sha256:dddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddddd")
	b := verifiedItem("v1:sha256:eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee")
	if err := o.EnqueueEligibleRevision(ctx, tx, a, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := o.EnqueueEligibleRevision(ctx, tx, b, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	wantKey := EventKeyVerified(a.EventID, 1)
	batch, err := o.ClaimBatchAllowKey(ctx, "owner", wantKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || batch[0].EventKey != wantKey {
		t.Fatalf("got %+v", batch)
	}
	var pending int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox WHERE status='pending'`).Scan(&pending); err != nil {
		t.Fatal(err)
	}
	if pending != 1 {
		t.Fatalf("other key should remain pending, got %d", pending)
	}
}

func TestAcceptanceBudgetCanonicalInsertSuccess(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	payload, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	if err := o.InsertAcceptancePending(ctx, CanonicalAcceptanceBudgetEventKey, payload); err != nil {
		t.Fatal(err)
	}
	var channel, status string
	var n int
	if err := pool.QueryRow(ctx, `
SELECT COUNT(*), MAX(channel), MAX(status) FROM notification_outbox`).Scan(&n, &channel, &status); err != nil {
		t.Fatal(err)
	}
	if n != 1 || channel != ChannelDiscordAcceptance || status != StatusPending {
		t.Fatalf("n=%d channel=%s status=%s", n, channel, status)
	}
	var gotPayload []byte
	if err := pool.QueryRow(ctx, `SELECT payload_redacted FROM notification_outbox WHERE event_key=$1`,
		CanonicalAcceptanceBudgetEventKey).Scan(&gotPayload); err != nil {
		t.Fatal(err)
	}
	var jsonbEq bool
	if err := pool.QueryRow(ctx, `
SELECT payload_redacted = $2::jsonb
FROM notification_outbox
WHERE event_key = $1`, CanonicalAcceptanceBudgetEventKey, payload).Scan(&jsonbEq); err != nil {
		t.Fatal(err)
	}
	if !jsonbEq {
		t.Fatal("payload_redacted must equal expected as jsonb")
	}
	var gotMap, wantMap map[string]any
	if err := json.Unmarshal(gotPayload, &gotMap); err != nil {
		t.Fatalf("unmarshal retrieved: %v", err)
	}
	if err := json.Unmarshal(payload, &wantMap); err != nil {
		t.Fatalf("unmarshal expected: %v", err)
	}
	if !reflect.DeepEqual(gotMap, wantMap) {
		t.Fatalf("DeepEqual mismatch got=%v want=%v", gotMap, wantMap)
	}
	if gotMap["content"] != FixedAcceptanceContent {
		t.Fatalf("content=%v", gotMap["content"])
	}
	assertDiscordAPIWireAllowlist(t, gotPayload)
	if _, ok := gotMap["qtrs_kind"]; ok {
		t.Fatal("qtrs_kind must be absent from stored acceptance payload")
	}
	mentions, ok := gotMap["allowed_mentions"].(map[string]any)
	if !ok {
		t.Fatalf("allowed_mentions type %T", gotMap["allowed_mentions"])
	}
	parse, ok := mentions["parse"].([]any)
	if !ok || len(parse) != 0 {
		t.Fatalf("allowed_mentions.parse=%v", mentions["parse"])
	}

	negMap := map[string]any{}
	for k, v := range wantMap {
		negMap[k] = v
	}
	negMap["content"] = FixedAcceptanceContent + "\nNEGATIVE_CONTROL"
	negBytes, err := json.Marshal(negMap)
	if err != nil {
		t.Fatal(err)
	}
	var negEq bool
	if err := pool.QueryRow(ctx, `
SELECT payload_redacted = $2::jsonb
FROM notification_outbox
WHERE event_key = $1`, CanonicalAcceptanceBudgetEventKey, negBytes).Scan(&negEq); err != nil {
		t.Fatal(err)
	}
	if negEq {
		t.Fatal("negative control must not equal stored jsonb")
	}
	if reflect.DeepEqual(gotMap, negMap) {
		t.Fatal("negative control must not DeepEqual retrieved map")
	}
	// Stored row must remain the original pending acceptance payload.
	var stillEq bool
	if err := pool.QueryRow(ctx, `
SELECT payload_redacted = $2::jsonb AND status = $3 AND channel = $4
FROM notification_outbox
WHERE event_key = $1`, CanonicalAcceptanceBudgetEventKey, payload, StatusPending, ChannelDiscordAcceptance).Scan(&stillEq); err != nil {
		t.Fatal(err)
	}
	if !stillEq {
		t.Fatal("stored row mutated during negative control")
	}
}

func TestAcceptanceBudgetConcurrentCanonicalInsertOneWinner(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	payload, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		successes int
		errs     []error
	)
	wg.Add(2)
	for i := 0; i < 2; i++ {
		go func() {
			defer wg.Done()
			err := o.InsertAcceptancePending(ctx, CanonicalAcceptanceBudgetEventKey, payload)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				successes++
				return
			}
			errs = append(errs, err)
		}()
	}
	wg.Wait()
	if successes != 1 || len(errs) != 1 {
		t.Fatalf("successes=%d errs=%d (%v)", successes, len(errs), errs)
	}
	err = errs[0]
	var pgErr *pgconn.PgError
	okUnique := errors.As(err, &pgErr) && pgErr.Code == "23505"
	okBudget := strings.Contains(err.Error(), "global acceptance budget exhausted")
	if !okUnique && !okBudget {
		t.Fatalf("loser error must be UNIQUE 23505 or budget exhausted, got %v", err)
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("want 1 row, got %d", n)
	}
}

func TestAcceptanceBudgetNonCanonicalRefusal(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	payload, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "different-key", "qtrs-p3-acceptance/fixture-1"} {
		if err := o.InsertAcceptancePending(ctx, key, payload); err == nil {
			t.Fatalf("expected refusal for key %q", key)
		}
		var n int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("key %q inserted row", key)
		}
	}
	// After canonical budget is used, different key still refuses and does not add a row.
	if err := o.InsertAcceptancePending(ctx, CanonicalAcceptanceBudgetEventKey, payload); err != nil {
		t.Fatal(err)
	}
	if err := o.InsertAcceptancePending(ctx, "another-different-key", payload); err == nil {
		t.Fatal("expected refusal after budget used")
	}
	var n int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM notification_outbox`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("want 1 canonical row only, got %d", n)
	}
}

func TestAcceptancePendingExcludedFromClaimBatchAndAllowKey(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	o := &Outbox{Pool: pool, Enabled: true}
	payload, err := AcceptancePayload()
	if err != nil {
		t.Fatal(err)
	}
	if err := o.InsertAcceptancePending(ctx, CanonicalAcceptanceBudgetEventKey, payload); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	control := verifiedItem("v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa")
	if err := o.EnqueueEligibleRevision(ctx, tx, control, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatal(err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	var beforeStatus string
	var beforeAttempts int
	if err := pool.QueryRow(ctx, `
SELECT status, attempts FROM notification_outbox WHERE event_key=$1`,
		CanonicalAcceptanceBudgetEventKey).Scan(&beforeStatus, &beforeAttempts); err != nil {
		t.Fatal(err)
	}

	batch, err := o.ClaimBatch(ctx, "owner-normal", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(batch) != 1 || batch[0].EventKey != EventKeyVerified(control.EventID, 1) {
		t.Fatalf("ClaimBatch got %+v", batch)
	}
	allow, err := o.ClaimBatchAllowKey(ctx, "owner-allow", CanonicalAcceptanceBudgetEventKey)
	if err != nil {
		t.Fatal(err)
	}
	if len(allow) != 0 {
		t.Fatalf("AllowKey must not claim pending acceptance, got %+v", allow)
	}
	var afterStatus string
	var afterAttempts int
	if err := pool.QueryRow(ctx, `
SELECT status, attempts FROM notification_outbox WHERE event_key=$1`,
		CanonicalAcceptanceBudgetEventKey).Scan(&afterStatus, &afterAttempts); err != nil {
		t.Fatal(err)
	}
	if afterStatus != beforeStatus || afterAttempts != beforeAttempts || afterStatus != StatusPending {
		t.Fatalf("acceptance mutated status=%s/%s attempts=%d/%d", beforeStatus, afterStatus, beforeAttempts, afterAttempts)
	}
}

// TestPersistedRetryDurabilityAndIdempotency drives the REAL Dispatcher and
// HTTPDiscordTransport against a LOCAL fault-injecting httptest endpoint over a
// real notification_outbox row, and asserts the persisted transitions plus
// idempotency under one controlled single retry.
//
// Deliberately local-only: no external service is contacted, no second remote
// message is sent, and no production row is touched. It runs under the existing
// Phase-2 isolated-pool guard (openOutboxTestPool) and SKIPS when the approved
// test-DB identity is absent. Time is injected through Outbox.Now, so backoff
// windows need no wall-clock wait; leg 3 is the one exception and sleeps ~400ms
// of real time inside its handler to force a client timeout.
//
// Scope note: this proves sender-plus-store behaviour. Remote delivery is
// at-least-once — leg 3 deliberately creates an uncertain HTTP outcome (the
// handler completes after the client gives up) and the production policy then
// retries that row, which against a real endpoint would be a second delivery.
// Terminal re-claim prevention and event_key dedupe are properties of OUR store
// and prove nothing about receiver-side dedup or exactly-once remote effects.
func TestPersistedRetryDurabilityAndIdempotency(t *testing.T) {
	ctx, cancel, pool, approved, fallback := openOutboxTestPool(t)
	defer cancel()
	defer pool.Close()
	truncateOutbox(t, ctx, pool, approved, fallback)

	clock := time.Date(2026, 12, 7, 0, 0, 0, 0, time.UTC)
	o := &Outbox{Pool: pool, Enabled: true, MaxAttempts: 4, Now: func() time.Time { return clock }}

	enqueue := func(eventID string) {
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := o.EnqueueEligibleRevision(ctx, tx, verifiedItem(eventID), 1); err != nil {
			_ = tx.Rollback(ctx)
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}

	type rowState struct {
		status    string
		attempts  int
		nextAt    time.Time
		lastErr   string
		messageID string
	}
	readRow := func() rowState {
		var st rowState
		var lastErr, msgID *string
		if err := pool.QueryRow(ctx, `
SELECT status, attempts, next_attempt_at, last_error, message_id
FROM notification_outbox ORDER BY id LIMIT 1`).Scan(&st.status, &st.attempts, &st.nextAt, &lastErr, &msgID); err != nil {
			t.Fatal(err)
		}
		if lastErr != nil {
			st.lastErr = *lastErr
		}
		if msgID != nil {
			st.messageID = *msgID
		}
		return st
	}
	countRows := func() int {
		var n int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM notification_outbox`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// --- Fault-injecting LOCAL endpoint. mode is switched by the test only.
	var mu sync.Mutex
	mode := "429"
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		m := mode
		hits++
		mu.Unlock()
		switch m {
		case "429":
			w.Header().Set("Retry-After", "7")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = w.Write([]byte(`{"retry_after":7}`))
		case "500":
			w.WriteHeader(http.StatusInternalServerError)
		case "timeout":
			time.Sleep(400 * time.Millisecond)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"late","channel_id":"c-fault"}`))
		default: // "ok" — always the SAME delivery id, i.e. a duplicate-id responder
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"m-dup-1","channel_id":"c-fault"}`))
		}
	}))
	defer srv.Close()
	setMode := func(m string) {
		mu.Lock()
		mode = m
		mu.Unlock()
	}
	hitCount := func() int {
		mu.Lock()
		defer mu.Unlock()
		return hits
	}

	client := srv.Client()
	client.Timeout = 150 * time.Millisecond // makes the "timeout" mode deterministic
	tr := &HTTPDiscordTransport{WebhookURL: srv.URL, ExpectedChannelID: "c-fault", Client: client}
	d := &Dispatcher{Outbox: o, Transport: tr, Owner: "test-retry", BatchSize: 1, Enabled: true}

	// ---------- Leg 1: 429 classified retryable and durably rescheduled.
	// The injected Retry-After is parsed into SendResult.RetryAfter by
	// transport.go but intentionally discarded by dispatcher.go:52 (`_ =
	// res.RetryAfter`); MarkRetry schedules purely from NextBackoff. So this leg
	// neither asserts nor could assert that Retry-After is honoured.
	enqueue("v1:sha256:" + strings.Repeat("b", 64))
	if n, err := d.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("leg1 claimed=%d err=%v", n, err)
	}
	st := readRow()
	if st.status != StatusPending {
		t.Fatalf("leg1 status=%s want=%s", st.status, StatusPending)
	}
	if st.attempts != 1 {
		t.Fatalf("leg1 attempts=%d want=1", st.attempts)
	}
	if !st.nextAt.After(clock) {
		t.Fatalf("leg1 next_attempt_at=%v not after clock=%v", st.nextAt, clock)
	}
	// last_error must survive in the row so a failure stays diagnosable. No
	// redaction claim is made here: this endpoint is 127.0.0.1, so no
	// credential-shaped text can reach the column and such an assertion could
	// not fail. Redaction is proved against the real redactor by
	// TestLastErrorRedactionOnSecretBearingErrors (errString / truncateErr).
	if strings.TrimSpace(st.lastErr) == "" {
		t.Fatal("leg1 last_error empty; failures must be recorded")
	}
	firstNext := st.nextAt

	// Not re-claimable before next_attempt_at: the backoff is honoured by the claim query.
	if n, err := d.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("leg1 premature claim=%d err=%v (row must wait for next_attempt_at)", n, err)
	}
	if got := readRow().attempts; got != 1 {
		t.Fatalf("leg1 attempts changed to %d by a premature run", got)
	}

	// ---------- Leg 2: 5xx also retryable; backoff window advances again.
	setMode("500")
	clock = firstNext.Add(time.Second)
	if n, err := d.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("leg2 claimed=%d err=%v", n, err)
	}
	st = readRow()
	if st.status != StatusPending || st.attempts != 2 {
		t.Fatalf("leg2 status=%s attempts=%d want=pending/2", st.status, st.attempts)
	}
	if !st.nextAt.After(clock) || !st.nextAt.After(firstNext) {
		t.Fatalf("leg2 next_attempt_at=%v did not advance (clock=%v prev=%v)", st.nextAt, clock, firstNext)
	}

	// ---------- Leg 3: a transport timeout is retryable, not a silent drop.
	setMode("timeout")
	clock = st.nextAt.Add(time.Second)
	if n, err := d.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("leg3 claimed=%d err=%v", n, err)
	}
	st = readRow()
	if st.status != StatusPending || st.attempts != 3 {
		t.Fatalf("leg3 status=%s attempts=%d want=pending/3", st.status, st.attempts)
	}

	// ---------- Leg 4: at MaxAttempts the row stops retrying forever.
	setMode("500")
	clock = st.nextAt.Add(time.Second)
	if n, err := d.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("leg4 claimed=%d err=%v", n, err)
	}
	st = readRow()
	if st.attempts != 4 {
		t.Fatalf("leg4 attempts=%d want=4", st.attempts)
	}
	if st.status != StatusDead {
		t.Fatalf("leg4 status=%s want=%s at MaxAttempts", st.status, StatusDead)
	}
	clock = st.nextAt.Add(24 * time.Hour)
	if n, err := d.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("leg4 dead row reclaimed=%d err=%v", n, err)
	}
	if countRows() != 1 {
		t.Fatalf("retry legs created %d rows; one logical event must stay one row", countRows())
	}

	// ---------- Leg 5: success, then ONE controlled single retry — no duplicate effect.
	truncateOutbox(t, ctx, pool, approved, fallback)
	setMode("ok")
	clock = time.Date(2026, 12, 7, 1, 0, 0, 0, time.UTC)
	item := verifiedItem("v1:sha256:" + strings.Repeat("c", 64))
	enqueue(item.EventID)
	before := hitCount()
	if n, err := d.RunOnce(ctx); err != nil || n != 1 {
		t.Fatalf("leg5 claimed=%d err=%v", n, err)
	}
	st = readRow()
	if st.status != StatusSent {
		t.Fatalf("leg5 status=%s want=%s", st.status, StatusSent)
	}
	if st.messageID == "" {
		t.Fatal("leg5 sent row has empty message_id")
	}
	if got := hitCount() - before; got != 1 {
		t.Fatalf("leg5 made %d local POSTs, want exactly 1", got)
	}

	// The one controlled retry: a terminal row must not be claimed again, so the
	// duplicate-id responder cannot be reached a second time.
	clock = clock.Add(72 * time.Hour)
	if n, err := d.RunOnce(ctx); err != nil || n != 0 {
		t.Fatalf("leg5 terminal row reclaimed=%d err=%v", n, err)
	}
	if got := hitCount() - before; got != 1 {
		t.Fatalf("leg5 controlled retry produced %d POSTs, want 1", got)
	}

	// Idempotency by construction: re-enqueueing the SAME logical event is deduped
	// by notification_outbox_event_key_unique, so no second effect can be created.
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := o.EnqueueEligibleRevision(ctx, tx, item, 1); err != nil {
		_ = tx.Rollback(ctx)
		t.Fatalf("re-enqueue of the same event must be deduped, not error: %v", err)
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if countRows() != 1 {
		t.Fatalf("re-enqueue produced %d rows; want 1 (event_key dedup)", countRows())
	}
	if final := readRow(); final.status != StatusSent || final.messageID != st.messageID {
		t.Fatalf("re-enqueue disturbed the terminal row: status=%s message_id=%q", final.status, final.messageID)
	}
}
