package intel

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"qtrs/internal/config"
	"qtrs/internal/storage"
	"qtrs/internal/testdb"
)

func openIntelTestPool(t *testing.T) (context.Context, context.CancelFunc, *pgxpool.Pool, *config.AssetRegistry, testdb.Identity, testdb.DSNTarget) {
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
	reg, err := config.LoadAssetRegistry(filepath.Join(root, "configs", "assets.yaml"))
	if err != nil {
		pool.Close()
		cancel()
		t.Fatal(err)
	}
	return ctx, cancel, pool, reg, approved, fallback
}

func cleanupIntel(t *testing.T, ctx context.Context, pool *pgxpool.Pool, approved testdb.Identity, fallback testdb.DSNTarget) {
	t.Helper()
	if err := testdb.TruncateIntelTables(ctx, pool, approved, fallback); err != nil {
		t.Fatalf("truncate: %v", err)
	}
}

func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	root, _ := filepath.Abs("../..")
	raw, err := os.ReadFile(filepath.Join(root, "fixtures", "news", name))
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func TestIngestIdempotentAndRevision(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	fixedNow := time.Date(2026, 12, 1, 3, 0, 0, 0, time.UTC)
	repo := &Repository{Pool: pool, Assets: assets, Now: func() time.Time { return fixedNow }}
	identity := Identity{AgentID: "prod-1", Role: "chief_analyst"}
	raw := readFixture(t, "openbot-report-v1-valid.json")

	first, err := repo.IngestAuthenticatedReport(ctx, identity, "application/json", raw)
	if err != nil {
		t.Fatalf("first ingest: %v", err)
	}
	if first.Idempotent || first.Quarantined || first.ParseStatus != ParseAccepted {
		t.Fatalf("first=%+v", first)
	}

	second, err := repo.IngestAuthenticatedReport(ctx, identity, "application/json", raw)
	if err != nil {
		t.Fatalf("second ingest: %v", err)
	}
	if !second.Idempotent || second.RawReportID != first.RawReportID {
		t.Fatalf("second=%+v first=%+v", second, first)
	}

	var itemCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_items`).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if itemCount != 1 {
		t.Fatalf("itemCount=%d", itemCount)
	}

	// Changed item content -> new revision
	var report map[string]any
	if err := json.Unmarshal(raw, &report); err != nil {
		t.Fatal(err)
	}
	report["report_id"] = "01HQTRS00NEWS0PQC000000002"
	items := report["items"].([]any)
	item0 := items[0].(map[string]any)
	item0["impact_score"] = 0.55
	changed, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	third, err := repo.IngestAuthenticatedReport(ctx, identity, "application/json", changed)
	if err != nil {
		t.Fatalf("changed ingest: %v", err)
	}
	if third.Quarantined {
		t.Fatalf("third quarantined: %+v", third)
	}
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_items`).Scan(&itemCount); err != nil {
		t.Fatal(err)
	}
	if itemCount != 2 {
		t.Fatalf("expected 2 revisions, got %d", itemCount)
	}

	rev, err := repo.ApplyReviewerRevision(ctx, Identity{AgentID: "rev-1", Role: "reviewer"}, item0["event_id"].(string), RevisionRequest{
		VerificationStatus: "VERIFIED",
		ReviewedAt:         "2020-01-01T00:00:00Z", // untrusted / backdated client claim
		FeatureReady:       true,
	})
	if err != nil {
		t.Fatalf("revision: %v", err)
	}
	if !rev.FeatureReady || rev.FeatureAvailableAt == nil {
		t.Fatalf("rev=%+v", rev)
	}
	if !strings.Contains(*rev.FeatureAvailableAt, "2026-12-01T03:00:00") {
		t.Fatalf("feature_available_at must use trusted backend time, got %s", *rev.FeatureAvailableAt)
	}
	if !strings.Contains(rev.ReviewedAt, "2026-12-01T03:00:00") {
		t.Fatalf("reviewed_at must be backend-owned, got %s", rev.ReviewedAt)
	}
	var ready bool
	var receivedAt *time.Time
	var featureAvail *time.Time
	var revAvail *time.Time
	var reviewedAt *time.Time
	if err := pool.QueryRow(ctx, `
SELECT feature_ready, received_at, feature_available_at, revision_available_at, reviewed_at
FROM openbot_intel_items
WHERE event_id=$1 ORDER BY revision_no DESC LIMIT 1
`, item0["event_id"]).Scan(&ready, &receivedAt, &featureAvail, &revAvail, &reviewedAt); err != nil {
		t.Fatal(err)
	}
	if !ready || receivedAt == nil || featureAvail == nil || revAvail == nil || reviewedAt == nil {
		t.Fatal("N1/timing columns missing")
	}
	if featureAvail.Before(*receivedAt) || featureAvail.Before(*revAvail) || featureAvail.Before(*reviewedAt) {
		t.Fatalf("feature_available_at lower bounds violated fa=%v recv=%v rev=%v reviewed=%v", featureAvail, receivedAt, revAvail, reviewedAt)
	}
}

func TestQuarantineInvalidAuthenticated(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	repo := &Repository{Pool: pool, Assets: assets}
	raw := readFixture(t, "openbot-report-v1-valid.json")
	var report map[string]any
	_ = json.Unmarshal(raw, &report)
	report["schema_version"] = "nope"
	bad, _ := json.Marshal(report)

	result, err := repo.IngestAuthenticatedReport(ctx, Identity{AgentID: "p", Role: "chief_analyst"}, "application/json", bad)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if result == nil || !result.Quarantined {
		t.Fatalf("expected quarantine result, got %+v", result)
	}
	var norm int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_reports`).Scan(&norm)
	if norm != 0 {
		t.Fatalf("normalized rows=%d", norm)
	}
}

func TestReportIDConflict(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	repo := &Repository{Pool: pool, Assets: assets}
	raw := readFixture(t, "openbot-report-v1-valid.json")
	if _, err := repo.IngestAuthenticatedReport(ctx, Identity{AgentID: "p", Role: "chief_analyst"}, "application/json", raw); err != nil {
		t.Fatal(err)
	}
	var report map[string]any
	_ = json.Unmarshal(raw, &report)
	report["notes_ref"] = "changed"
	conflict, _ := json.Marshal(report)
	_, err := repo.IngestAuthenticatedReport(ctx, Identity{AgentID: "p", Role: "chief_analyst"}, "application/json", conflict)
	if err == nil {
		t.Fatal("expected conflict")
	}
	var ve *ValidationError
	if !strings.Contains(err.Error(), "report_id_conflict") {
		t.Fatalf("err=%v", err)
	}
	_ = ve
}

func TestConcurrentDuplicateSubmissions(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	repo := &Repository{Pool: pool, Assets: assets}
	raw := readFixture(t, "openbot-report-v1-valid.json")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := repo.IngestAuthenticatedReport(context.Background(), Identity{AgentID: "p", Role: "chief_analyst"}, "application/json", bytes.Clone(raw))
			if err != nil {
				errs <- err
			}
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		// unique violation on concurrent insert may surface; treat as acceptable if final state is single raw
		t.Logf("concurrent err: %v", err)
	}
	var rawCount, itemCount int
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_raw_reports`).Scan(&rawCount)
	_ = pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_items`).Scan(&itemCount)
	if rawCount != 1 || itemCount != 1 {
		t.Fatalf("raw=%d items=%d", rawCount, itemCount)
	}
}

func TestProducerCannotReview(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)
	repo := &Repository{Pool: pool, Assets: assets}
	raw := readFixture(t, "openbot-report-v1-valid.json")
	if _, err := repo.IngestAuthenticatedReport(ctx, Identity{AgentID: "p", Role: "chief_analyst"}, "application/json", raw); err != nil {
		t.Fatal(err)
	}
	var eventID string
	_ = pool.QueryRow(ctx, `SELECT event_id FROM openbot_intel_items LIMIT 1`).Scan(&eventID)
	_, err := repo.ApplyReviewerRevision(ctx, Identity{AgentID: "p", Role: "chief_analyst"}, eventID, RevisionRequest{
		VerificationStatus: "VERIFIED",
		ReviewedAt:         "2026-11-30T05:00:00Z",
		FeatureReady:       true,
	})
	if err == nil {
		t.Fatal("expected forbidden")
	}
}

func TestMigration0001ChecksumPreserved(t *testing.T) {
	ctx, cancel, pool, _, _, _ := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	root, _ := filepath.Abs("../..")
	raw, err := os.ReadFile(filepath.Join(root, "migrations", "sql", "0001_phase0_init.sql"))
	if err != nil {
		t.Fatal(err)
	}
	want := PayloadSHA256(raw)
	var got string
	if err := pool.QueryRow(ctx, `SELECT checksum FROM schema_migrations WHERE version='0001_phase0_init.sql'`).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("0001 checksum changed: got %s want %s", got, want)
	}
	second, err := (&storage.Migrator{Pool: pool, Dir: filepath.Join(root, "migrations", "sql")}).Up(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(second) != 0 {
		t.Fatalf("expected migration no-op, applied=%v", second)
	}
}
