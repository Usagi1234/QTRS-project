package intel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"sync/atomic"
	"testing"
)

// TestConcurrentDistinctSameEventIngest is the RV-P2-005 regression.
// Requires disposable write clearance (TEST_DATABASE_URL + approval env).
func TestConcurrentDistinctSameEventIngest(t *testing.T) {
	if os.Getenv("TEST_DATABASE_URL") == "" || os.Getenv("QTRS_TEST_DB_APPROVED_IDENTITY") == "" || os.Getenv("DATABASE_URL") == "" {
		t.Skip("disposable write clearance not configured; Phase 3 DB-write gate pending")
	}
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	repo := &Repository{Pool: pool, Assets: assets}
	base := readFixture(t, "openbot-report-v1-valid.json")
	var template map[string]any
	if err := json.Unmarshal(base, &template); err != nil {
		t.Fatal(err)
	}
	eventID := template["items"].([]any)[0].(map[string]any)["event_id"].(string)

	var wg sync.WaitGroup
	var http500 int64
	var otherErr int64
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			var report map[string]any
			_ = json.Unmarshal(base, &report)
			report["report_id"] = fmt.Sprintf("01HQTRS00NEWS0PQC0000000%02d", i+10)
			items := report["items"].([]any)
			item0 := items[0].(map[string]any)
			item0["event_id"] = eventID
			// Diversify content_sha256 without changing event_id inputs (title/url/source/published_at/asset).
			item0["impact_score"] = 0.10 + float64(i)*0.01
			item0["counter_evidence"] = fmt.Sprintf("concurrent distinct body %d", i)
			item0["ai_summary"] = fmt.Sprintf("summary variant %d", i)
			raw, _ := json.Marshal(report)
			_, err := repo.IngestAuthenticatedReport(context.Background(), Identity{AgentID: "p", Role: "chief_analyst"}, "application/json", bytes.Clone(raw))
			if err != nil {
				var ce *ContentionError
				if errors.As(err, &ce) {
					errs <- err
					return
				}
				atomic.AddInt64(&otherErr, 1)
				errs <- err
			}
		}(i)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Logf("concurrent err: %v", err)
	}
	_ = http500
	var itemCount int
	var maxRev int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(revision_no),0) FROM openbot_intel_items WHERE event_id=$1`, eventID).Scan(&itemCount, &maxRev); err != nil {
		t.Fatal(err)
	}
	if itemCount == 0 {
		t.Fatal("expected retained revisions")
	}
	if maxRev != itemCount {
		t.Fatalf("non-contiguous revisions count=%d max=%d", itemCount, maxRev)
	}
	if otherErr > 0 {
		t.Fatalf("unexpected non-contention errors=%d", otherErr)
	}
}

// TestConcurrentReviewerVersusIngestSameEvent races Reviewer revision against a distinct producer ingest.
func TestConcurrentReviewerVersusIngestSameEvent(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	repo := &Repository{Pool: pool, Assets: assets}
	base := readFixture(t, "openbot-report-v1-valid.json")
	producer := Identity{AgentID: "p", Role: "chief_analyst"}
	reviewer := Identity{AgentID: "rev-1", Role: "reviewer"}
	if _, err := repo.IngestAuthenticatedReport(ctx, producer, "application/json", base); err != nil {
		t.Fatalf("seed ingest: %v", err)
	}
	var template map[string]any
	if err := json.Unmarshal(base, &template); err != nil {
		t.Fatal(err)
	}
	eventID := template["items"].([]any)[0].(map[string]any)["event_id"].(string)

	var changed map[string]any
	_ = json.Unmarshal(base, &changed)
	changed["report_id"] = "01HQTRS00NEWS0PQC000000091"
	item0 := changed["items"].([]any)[0].(map[string]any)
	item0["impact_score"] = 0.42
	item0["counter_evidence"] = "reviewer-vs-ingest concurrent body"
	item0["ai_summary"] = "reviewer-vs-ingest concurrent summary"
	changedRaw, _ := json.Marshal(changed)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var unexpected int64
	errs := make(chan error, 2)

	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		_, err := repo.ApplyReviewerRevision(context.Background(), reviewer, eventID, RevisionRequest{
			VerificationStatus: "VERIFIED",
			ReviewedAt:         "2020-01-01T00:00:00Z",
			FeatureReady:       true,
		})
		if err != nil {
			var ce *ContentionError
			if errors.As(err, &ce) {
				errs <- err
				return
			}
			atomic.AddInt64(&unexpected, 1)
			errs <- err
		}
	}()
	go func() {
		defer wg.Done()
		<-start
		_, err := repo.IngestAuthenticatedReport(context.Background(), producer, "application/json", changedRaw)
		if err != nil {
			var ce *ContentionError
			if errors.As(err, &ce) {
				errs <- err
				return
			}
			atomic.AddInt64(&unexpected, 1)
			errs <- err
		}
	}()
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Logf("race err: %v", err)
	}
	if unexpected > 0 {
		t.Fatalf("unexpected non-contention errors=%d", unexpected)
	}

	var itemCount, maxRev int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(revision_no),0) FROM openbot_intel_items WHERE event_id=$1`, eventID).Scan(&itemCount, &maxRev); err != nil {
		t.Fatal(err)
	}
	if itemCount == 0 || maxRev != itemCount {
		t.Fatalf("non-contiguous or empty lineage count=%d max=%d", itemCount, maxRev)
	}
	var verifiedRows int
	if err := pool.QueryRow(ctx, `
SELECT COUNT(*) FROM openbot_intel_items
WHERE event_id=$1 AND verification_status='VERIFIED' AND feature_ready=true
`, eventID).Scan(&verifiedRows); err != nil {
		t.Fatal(err)
	}
	if verifiedRows < 1 {
		t.Fatal("expected at least one trusted Reviewer VERIFIED revision")
	}
	var reviewerID *string
	var reviewedAt *string
	if err := pool.QueryRow(ctx, `
SELECT reviewer, reviewed_at::text FROM openbot_intel_items
WHERE event_id=$1 AND verification_status='VERIFIED'
ORDER BY revision_no DESC LIMIT 1
`, eventID).Scan(&reviewerID, &reviewedAt); err != nil {
		t.Fatal(err)
	}
	if reviewerID == nil || *reviewerID == "" || reviewedAt == nil || *reviewedAt == "" {
		t.Fatal("trusted reviewer identity/time missing")
	}
}

// TestConcurrentOppositeOrderMultiItemReports ingests two overlapping multi-item reports with reversed event order.
func TestConcurrentOppositeOrderMultiItemReports(t *testing.T) {
	ctx, cancel, pool, assets, approved, fallback := openIntelTestPool(t)
	defer cancel()
	defer pool.Close()
	cleanupIntel(t, ctx, pool, approved, fallback)

	repo := &Repository{Pool: pool, Assets: assets}
	base := readFixture(t, "openbot-report-v1-valid.json")
	var template map[string]any
	if err := json.Unmarshal(base, &template); err != nil {
		t.Fatal(err)
	}
	itemA := cloneJSONMap(t, template["items"].([]any)[0].(map[string]any))
	eventA := itemA["event_id"].(string)

	// Second overlapping event: distinct identity inputs, recomputed event_id.
	itemB := cloneJSONMap(t, itemA)
	itemB["title"] = "เหตุการณ์ทดสอบลำดับกลับสำหรับรายงานหลายรายการ QTRS"
	urlB := "https://www.theblock.co/news/ecosystems/2026-11-29-qtrs-opposite-order-fixture-event-b"
	itemB["url"] = urlB
	pubB := "2026-11-29T20:00:00Z"
	itemB["published_at"] = pubB
	src := itemB["source"].(string)
	itemB["event_id"] = ComputeEventID("BTCUSDT", DeriveSourceKey(&urlB, &src), urlB, PublishedAtOrDay(&pubB), NormalizeTitle(itemB["title"].(string)))
	eventB := itemB["event_id"].(string)
	if eventB == eventA {
		t.Fatal("event A and B must differ")
	}

	buildReport := func(reportID string, order []map[string]any, diversify int) []byte {
		var report map[string]any
		_ = json.Unmarshal(base, &report)
		report["report_id"] = reportID
		items := make([]any, 0, len(order))
		for i, srcItem := range order {
			cp := cloneJSONMap(t, srcItem)
			cp["impact_score"] = 0.11 + float64(diversify)*0.01 + float64(i)*0.001
			cp["counter_evidence"] = fmt.Sprintf("opposite-order body report=%d item=%d", diversify, i)
			cp["ai_summary"] = fmt.Sprintf("opposite-order summary report=%d item=%d", diversify, i)
			items = append(items, cp)
		}
		report["items"] = items
		raw, err := json.Marshal(report)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	rawAB := buildReport("01HQTRS00NEWS0PQC000000081", []map[string]any{itemA, itemB}, 1)
	rawBA := buildReport("01HQTRS00NEWS0PQC000000082", []map[string]any{itemB, itemA}, 2)

	start := make(chan struct{})
	var wg sync.WaitGroup
	var unexpected int64
	errs := make(chan error, 2)
	producer := Identity{AgentID: "p", Role: "chief_analyst"}

	run := func(raw []byte) {
		defer wg.Done()
		<-start
		_, err := repo.IngestAuthenticatedReport(context.Background(), producer, "application/json", raw)
		if err != nil {
			var ce *ContentionError
			if errors.As(err, &ce) {
				errs <- err
				return
			}
			atomic.AddInt64(&unexpected, 1)
			errs <- err
		}
	}
	wg.Add(2)
	go run(rawAB)
	go run(rawBA)
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Logf("opposite-order err: %v", err)
	}
	if unexpected > 0 {
		t.Fatalf("unexpected non-contention errors=%d", unexpected)
	}

	for _, eventID := range []string{eventA, eventB} {
		var itemCount, maxRev, linkCount int
		if err := pool.QueryRow(ctx, `SELECT COUNT(*), COALESCE(MAX(revision_no),0) FROM openbot_intel_items WHERE event_id=$1`, eventID).Scan(&itemCount, &maxRev); err != nil {
			t.Fatal(err)
		}
		if itemCount == 0 || maxRev != itemCount {
			t.Fatalf("event %s non-contiguous lineage count=%d max=%d", eventID, itemCount, maxRev)
		}
		if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_item_report_links WHERE event_id=$1`, eventID).Scan(&linkCount); err != nil {
			t.Fatal(err)
		}
		if linkCount == 0 {
			t.Fatalf("event %s missing report lineage links", eventID)
		}
	}
	var reportCount int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM openbot_intel_reports`).Scan(&reportCount); err != nil {
		t.Fatal(err)
	}
	if reportCount != 2 {
		t.Fatalf("expected both reports committed, got %d", reportCount)
	}
}

func cloneJSONMap(t *testing.T, in map[string]any) map[string]any {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
