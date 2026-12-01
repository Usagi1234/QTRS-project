package httpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"qtrs/internal/config"
	"qtrs/internal/intel"
	"qtrs/internal/storage"
	"qtrs/internal/testdb"
)

func TestIntelAuthAndLimits(t *testing.T) {
	auth := intel.NewAuthenticator([]config.AgentCredential{
		{AgentID: "prod", Role: "chief_analyst", Token: "prod-token"},
		{AgentID: "rev", Role: "reviewer", Token: "rev-token"},
	})
	srv := New(Options{
		Logger:       slog.Default(),
		Auth:         auth,
		MaxBodyBytes: 1024,
		Ready:        func(context.Context) error { return nil },
		Intel:        &intel.Repository{}, // unused for auth/limit failures
	})

	req := httptest.NewRequest(http.MethodPost, "/v1/intel/reports", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	rr := httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("missing auth status=%d", rr.Code)
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/intel/reports", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer prod-token")
	rr = httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusUnsupportedMediaType {
		t.Fatalf("media type status=%d", rr.Code)
	}

	big := bytes.Repeat([]byte("a"), 2048)
	req = httptest.NewRequest(http.MethodPost, "/v1/intel/reports", bytes.NewReader(big))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer prod-token")
	rr = httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("size status=%d body=%s", rr.Code, rr.Body.String())
	}

	req = httptest.NewRequest(http.MethodPost, "/v1/intel/items/v1:sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa/revisions", bytes.NewReader([]byte(`{}`)))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer prod-token")
	rr = httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusForbidden {
		t.Fatalf("producer revision status=%d", rr.Code)
	}
}

func TestIntelHTTPIntegration(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel, pool := testdb.MustOpenIsolatedPoolForTest(t, 60*time.Second)
	defer cancel()
	defer pool.Close()
	cfg := testdb.FromEnv()
	approved, err := testdb.ParseIdentity(cfg.ApprovedIdentity)
	if err != nil {
		t.Fatal(err)
	}
	fallback, err := testdb.ParseDSNTarget(cfg.TestDatabaseURL)
	if err != nil {
		t.Fatal(err)
	}
	m := &storage.Migrator{Pool: pool, Dir: filepath.Join(root, "migrations", "sql")}
	if _, err := m.Up(ctx); err != nil {
		t.Fatal(err)
	}
	if err := testdb.TruncateIntelTables(ctx, pool, approved, fallback); err != nil {
		t.Fatal(err)
	}

	reg, err := config.LoadAssetRegistry(filepath.Join(root, "configs", "assets.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	auth := intel.NewAuthenticator([]config.AgentCredential{
		{AgentID: "prod", Role: "chief_analyst", Token: "prod-token"},
		{AgentID: "rev", Role: "reviewer", Token: "rev-token"},
	})
	fixedNow := time.Date(2026, 12, 1, 2, 0, 0, 0, time.UTC)
	repo := &intel.Repository{Pool: pool, Assets: reg, Now: func() time.Time { return fixedNow }}
	srv := New(Options{
		Logger: slog.Default(),
		Auth:   auth,
		Intel:  repo,
		Ready:  func(context.Context) error { return nil },
	})

	raw, err := os.ReadFile(filepath.Join(root, "fixtures", "news", "openbot-report-v1-valid.json"))
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/v1/intel/reports", bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("Authorization", "Bearer prod-token")
	rr := httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusCreated {
		t.Fatalf("ingest status=%d body=%s", rr.Code, rr.Body.String())
	}
	body, _ := io.ReadAll(rr.Body)
	var ingest intel.IngestResult
	if err := json.Unmarshal(body, &ingest); err != nil {
		t.Fatal(err)
	}

	var eventID string
	if err := pool.QueryRow(ctx, `SELECT event_id FROM openbot_intel_items LIMIT 1`).Scan(&eventID); err != nil {
		t.Fatal(err)
	}
	// Client-supplied reviewed_at is untrusted; backend must own verification time.
	revBody := []byte(`{"verification_status":"VERIFIED","reviewed_at":"2020-01-01T00:00:00Z","feature_ready":true}`)
	req = httptest.NewRequest(http.MethodPost, "/v1/intel/items/"+eventID+"/revisions", bytes.NewReader(revBody))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer rev-token")
	rr = httptest.NewRecorder()
	srv.http.Handler.ServeHTTP(rr, req)
	if rr.Code != http.StatusOK {
		t.Fatalf("revision status=%d body=%s", rr.Code, rr.Body.String())
	}
	var rev intel.RevisionResult
	if err := json.Unmarshal(rr.Body.Bytes(), &rev); err != nil {
		t.Fatal(err)
	}
	if rev.ReviewedAt != fixedNow.Format(time.RFC3339Nano) && rev.ReviewedAt != fixedNow.Format(time.RFC3339) {
		if !bytes.Contains([]byte(rev.ReviewedAt), []byte("2026-12-01T02:00:00")) {
			t.Fatalf("expected backend-owned reviewed_at, got %s", rev.ReviewedAt)
		}
	}
	if rev.FeatureAvailableAt == nil || !bytes.Contains([]byte(*rev.FeatureAvailableAt), []byte("2026-12-01T02:00:00")) {
		t.Fatalf("expected feature_available_at bounded by trusted verification time, got %#v", rev.FeatureAvailableAt)
	}
}
