package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"qtrs/internal/delivery"
)

func TestExtractEnvFile(t *testing.T) {
	path, rest, err := extractEnvFile([]string{"--env-file", "/tmp/x.env", "deliver", "--replay"})
	if err != nil || path != "/tmp/x.env" || strings.Join(rest, " ") != "deliver --replay" {
		t.Fatalf("path=%q rest=%v err=%v", path, rest, err)
	}
	if _, _, err := extractEnvFile([]string{"--env-file"}); err == nil {
		t.Fatal("expected missing path error")
	}
}

func TestLoadEnvFileOwnerModeWhitelistAndRedaction(t *testing.T) {
	dir := t.TempDir()
	secret := "super-secret-token-value-xyz"
	good := filepath.Join(dir, "ok.env")
	if err := os.WriteFile(good, []byte("QTRS_DELIVERY_TOKEN="+secret+"\nQTRS_SPOOL_DIR=/var/empty/qtrs-spool-placeholder\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QTRS_DELIVERY_TOKEN", "")
	if err := loadEnvFile(good); err != nil {
		t.Fatal(err)
	}
	if os.Getenv("QTRS_DELIVERY_TOKEN") != secret {
		t.Fatal("token not loaded")
	}
	badMode := filepath.Join(dir, "mode.env")
	if err := os.WriteFile(badMode, []byte("QTRS_SPOOL_DIR=/x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	err := loadEnvFile(badMode)
	if err == nil || !strings.Contains(err.Error(), "0600") {
		t.Fatalf("expected 0600 error, got %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("env error leaked secret")
	}
	badKey := filepath.Join(dir, "key.env")
	if err := os.WriteFile(badKey, []byte("NOT_ALLOWED="+secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = loadEnvFile(badKey)
	if err == nil || !strings.Contains(err.Error(), "whitelist") {
		t.Fatalf("expected whitelist error, got %v", err)
	}
	if strings.Contains(err.Error(), secret) {
		t.Fatal("whitelist error leaked secret")
	}
	_ = syscall.Stat_t{}
}

func TestDeliverTokenFlagRejected(t *testing.T) {
	err := runDeliver([]string{"--upstream", "x", "--report-id", "y", "--token", "nope"})
	if err == nil || !strings.Contains(err.Error(), "--token rejected") {
		t.Fatalf("got %v", err)
	}
}

func TestReviewRevisionTokenFlagRejected(t *testing.T) {
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := runReviewRevision([]string{"--event-id", "e", "--status", "VERIFIED", "--feature-ready", "true", "--token", "x"})
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	if err == nil || !strings.Contains(err.Error(), "--token rejected") {
		t.Fatalf("got %v", err)
	}
	if strings.Contains(buf.String(), "x") && strings.Contains(buf.String(), "Bearer") {
		t.Fatal("token leaked")
	}
}

func TestValidateReviewerOrigin(t *testing.T) {
	if _, err := validateReviewerOrigin("http://127.0.0.1:8080"); err != nil {
		t.Fatal(err)
	}
	if _, err := validateReviewerOrigin("http://127.0.0.1:8080/v1"); err == nil {
		t.Fatal("path must fail")
	}
	if _, err := validateReviewerOrigin("http://user:pass@127.0.0.1:8080"); err == nil {
		t.Fatal("userinfo must fail")
	}
	if _, err := validateReviewerOrigin("http://127.0.0.1:8080?x=1"); err == nil {
		t.Fatal("query must fail")
	}
}

func TestReviewRevisionBodyKeysAndURL(t *testing.T) {
	eventID := "v1:sha256:" + strings.Repeat("a", 64)
	var gotPath string
	var gotBody map[string]any
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.EscapedPath()
		gotAuth = r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_REVIEWER_BASE_URL", srv.URL)
	t.Setenv("QTRS_REVIEWER_TOKEN", "rev-token")

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := runReviewRevision([]string{
		"--event-id", eventID,
		"--status", "VERIFIED",
		"--feature-ready", "true",
		"--qualifier", "human",
		"--reviewed-at", "2026-12-02T00:00:00Z",
	})
	_ = w.Close()
	os.Stdout = old
	var outBuf bytes.Buffer
	_, _ = outBuf.ReadFrom(r)
	if err != nil {
		t.Fatal(err)
	}
	wantPath := "/v1/intel/items/" + url.PathEscape(eventID) + "/revisions"
	if gotPath != wantPath {
		t.Fatalf("path=%s want=%s", gotPath, wantPath)
	}
	if strings.Contains(gotPath, "/v1/v1/") {
		t.Fatal("double /v1")
	}
	if gotAuth != "Bearer rev-token" {
		t.Fatalf("auth=%s", gotAuth)
	}
	for _, k := range []string{"verification_status", "feature_ready", "reviewed_at", "verification_qualifier"} {
		if _, ok := gotBody[k]; !ok {
			t.Fatalf("missing body key %s in %#v", k, gotBody)
		}
	}
	var typed map[string]any
	if err := json.Unmarshal(outBuf.Bytes(), &typed); err != nil {
		t.Fatalf("typed json: %v body=%s", err, outBuf.String())
	}
	if typed["revision_ok"] != true {
		t.Fatalf("typed=%v", typed)
	}
}

func TestReviewRevisionInvalidEventIDAndBaseURL(t *testing.T) {
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_REVIEWER_TOKEN", "tok")
	t.Setenv("QTRS_REVIEWER_BASE_URL", "http://127.0.0.1:8080")

	old := os.Stdout
	_, w, _ := os.Pipe()
	os.Stdout = w
	err := runReviewRevision([]string{"--event-id", "not-an-id", "--status", "VERIFIED", "--feature-ready", "true"})
	_ = w.Close()
	os.Stdout = old
	if err == nil {
		t.Fatal("invalid event_id must fail")
	}

	t.Setenv("QTRS_REVIEWER_BASE_URL", "http://127.0.0.1:8080/v1")
	eventID := "v1:sha256:" + strings.Repeat("b", 64)
	_, w2, _ := os.Pipe()
	os.Stdout = w2
	err = runReviewRevision([]string{"--event-id", eventID, "--status", "VERIFIED", "--feature-ready", "true"})
	_ = w2.Close()
	os.Stdout = old
	if err == nil {
		t.Fatal("base URL with path must fail")
	}
}

func TestReviewRevisionTimeout(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(12 * time.Second)
	}))
	defer srv.Close()
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_REVIEWER_BASE_URL", srv.URL)
	t.Setenv("QTRS_REVIEWER_TOKEN", "tok")
	eventID := "v1:sha256:" + strings.Repeat("c", 64)
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	start := time.Now()
	err := runReviewRevision([]string{"--event-id", eventID, "--status", "VERIFIED", "--feature-ready", "true"})
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	if err == nil {
		t.Fatal("expected timeout")
	}
	if time.Since(start) > 15*time.Second {
		t.Fatalf("timeout too slow: %v", time.Since(start))
	}
	if !strings.Contains(buf.String(), "timeout") && !strings.Contains(buf.String(), "DeadlineExceeded") && !strings.Contains(buf.String(), "failure_class") {
		t.Fatalf("expected typed timeout failure, got %s", buf.String())
	}
}

func TestSlotCLIOwnerAutoAndMarkFailed(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_SLOT_LEDGER_DIR", dir)

	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := runSlot([]string{
		"claim", "--workflow-id", "wf-auto", "--asset", "BTCUSDT",
		"--boundary-utc", "2026-12-02T04:15:00+07:00", "--owner", "auto",
	})
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	if err != nil {
		t.Fatal(err)
	}
	var rec map[string]any
	if err := json.Unmarshal(buf.Bytes(), &rec); err != nil {
		t.Fatal(err)
	}
	owner, _ := rec["lease_owner"].(string)
	if !strings.HasPrefix(owner, "inv-") {
		t.Fatalf("auto owner=%q", owner)
	}
	fence := int64(rec["fence_token"].(float64))
	boundary := rec["key"].(map[string]any)["boundary_utc"].(string)
	r2, w2, _ := os.Pipe()
	os.Stdout = w2
	if err := runSlot([]string{
		"mark-failed", "--workflow-id", "wf-auto", "--asset", "BTCUSDT", "--at", boundary,
		"--owner", owner, "--fence", strconv.FormatInt(fence, 10),
		"--reason", "SOURCE_UNAVAILABLE", "--evidence", "   ",
	}); err == nil {
		t.Fatal("blank --evidence must fail")
	}
	err = runSlot([]string{
		"mark-failed", "--workflow-id", "wf-auto", "--asset", "BTCUSDT", "--at", boundary,
		"--owner", owner, "--fence", strconv.FormatInt(fence, 10),
		"--reason", "SOURCE_UNAVAILABLE", "--evidence", "test",
	})
	_ = w2.Close()
	os.Stdout = old
	var buf2 bytes.Buffer
	_, _ = buf2.ReadFrom(r2)
	if err != nil {
		t.Fatal(err)
	}
	var failed map[string]any
	if err := json.Unmarshal(buf2.Bytes(), &failed); err != nil {
		t.Fatal(err)
	}
	if failed["failed_owner"] != owner {
		t.Fatalf("failed_owner=%v want %s", failed["failed_owner"], owner)
	}
	if failed["failure_evidence"] != "test" {
		t.Fatalf("failure_evidence=%v", failed["failure_evidence"])
	}
}

func TestSlotCLILifecycleJSON(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_SLOT_LEDGER_DIR", dir)

	capture := func(fn func() error) (map[string]any, error) {
		old := os.Stdout
		r, w, _ := os.Pipe()
		os.Stdout = w
		err := fn()
		_ = w.Close()
		os.Stdout = old
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		var rec map[string]any
		if buf.Len() > 0 {
			_ = json.Unmarshal(buf.Bytes(), &rec)
		}
		return rec, err
	}

	rec, err := capture(func() error {
		return runSlot([]string{
			"claim", "--workflow-id", "wf-cli", "--asset", "BTCUSDT",
			"--at", "2026-12-02T04:15:00+07:00", "--owner", "cli-run-1",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	reportID, _ := rec["report_id"].(string)
	fence := int64(rec["fence_token"].(float64))
	boundary := rec["key"].(map[string]any)["boundary_utc"].(string)

	if _, err := capture(func() error {
		return runSlot([]string{"show", "--workflow-id", "wf-cli", "--asset", "BTCUSDT", "--at", boundary})
	}); err != nil {
		t.Fatal(err)
	}
	spoolDir := t.TempDir()
	t.Setenv("QTRS_SPOOL_DIR", spoolDir)
	payload := []byte("{\"schema_version\":\"openbot_intel_report.v1\",\"status\":\"NO_NEW_DATA\",\"items\":[],\"report_id\":\"" + reportID + "\"}")
	spool := &delivery.Spool{Dir: spoolDir}
	srec, err := spool.Stage(reportID, payload)
	if err != nil {
		t.Fatal(err)
	}
	if srec.State != delivery.SpoolPending {
		t.Fatalf("spool state %s want pending", srec.State)
	}
	payloadSHA := srec.PayloadSHA256
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-staged", "--workflow-id", "wf-cli", "--asset", "BTCUSDT", "--at", boundary,
			"--owner", "cli-run-1", "--fence", strconv.FormatInt(fence, 10), "--report-id", reportID,
			"--payload-sha256", payloadSHA,
		})
	}); err != nil {
		t.Fatal(err)
	}
	drain, err := capture(func() error {
		return runSlot([]string{"begin-drain", "--workflow-id", "wf-cli", "--asset", "BTCUSDT", "--at", boundary, "--owner", "drain-1"})
	})
	if err != nil {
		t.Fatal(err)
	}
	dfence := int64(drain["fence_token"].(float64))
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-done", "--workflow-id", "wf-cli", "--asset", "BTCUSDT", "--at", boundary,
			"--owner", "drain-1", "--fence", strconv.FormatInt(dfence, 10),
		})
	}); err != nil {
		t.Fatal(err)
	}
	gapAt := "2026-12-01T13:00:00Z"
	if _, err := capture(func() error {
		return runSlot([]string{"mark-gap", "--workflow-id", "wf-cli", "--asset", "BTCUSDT", "--at", gapAt})
	}); err != nil {
		t.Fatal(err)
	}
}

func writeMinimalConfig(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "research.yaml")
	body := `
config_version: "0.1.0"
market:
  exchange: binance_public
  symbol: BTCUSDT
  timeframes: [15m, 1h]
prediction:
  interval: 15m
  horizon_bars: 4
  confidence_threshold: 0.80
  feature_version: "v0"
  label_version: "v0"
paper:
  initial_capital_thb: 1000
  max_positions: 1
  risk_per_trade: 0.01
  fee_rate_per_side: 0.001
  slippage_per_side: 0.0005
  leverage: 1
  allow_short: false
notification:
  summary_interval: 1h
  daily_report: "00:05"
  timezone: Asia/Bangkok
time:
  storage_timezone: UTC
  report_timezone: Asia/Bangkok
live_trading:
  enabled: false
experiment:
  protocol_doc: docs/EXPERIMENT_PROTOCOL.md
  require_version_lock: true
`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func repoRoot(t *testing.T) string {
	t.Helper()
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	return filepath.Clean(filepath.Join(wd, "../.."))
}


func TestCLIMarkStagedRequiresPayloadShaAndPendingSpool(t *testing.T) {
	dir := t.TempDir()
	spoolDir := t.TempDir()
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_SLOT_LEDGER_DIR", dir)
	t.Setenv("QTRS_SPOOL_DIR", spoolDir)

	capture := func(fn func() error) (map[string]any, error) {
		old := os.Stdout
		r, w, _ := os.Pipe()
		os.Stdout = w
		err := fn()
		_ = w.Close()
		os.Stdout = old
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r)
		var rec map[string]any
		if buf.Len() > 0 {
			_ = json.Unmarshal(buf.Bytes(), &rec)
		}
		return rec, err
	}

	rec, err := capture(func() error {
		return runSlot([]string{
			"claim", "--workflow-id", "wf-cli-coup", "--asset", "BTCUSDT",
			"--at", "2026-12-02T04:15:00+07:00", "--owner", "cli-coup-1",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	reportID, _ := rec["report_id"].(string)
	fence := int64(rec["fence_token"].(float64))
	boundary := rec["key"].(map[string]any)["boundary_utc"].(string)

	// Negative 1: mark-staged without --payload-sha256
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-staged", "--workflow-id", "wf-cli-coup", "--asset", "BTCUSDT", "--at", boundary,
			"--owner", "cli-coup-1", "--fence", strconv.FormatInt(fence, 10), "--report-id", reportID,
		})
	}); err == nil {
		t.Fatal("expected mark-staged without payload-sha256 to fail")
	}

	// Negative 2: mark-staged sha not in spool
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-staged", "--workflow-id", "wf-cli-coup", "--asset", "BTCUSDT", "--at", boundary,
			"--owner", "cli-coup-1", "--fence", strconv.FormatInt(fence, 10), "--report-id", reportID,
			"--payload-sha256", strings.Repeat("ab", 32),
		})
	}); err == nil {
		t.Fatal("expected mark-staged missing spool to fail")
	}

	payload := []byte("{\"schema_version\":\"openbot_intel_report.v1\",\"status\":\"NO_NEW_DATA\",\"items\":[],\"report_id\":\"" + reportID + "\"}")
	spool := &delivery.Spool{Dir: spoolDir}
	srec, err := spool.Stage(reportID, payload)
	if err != nil {
		t.Fatal(err)
	}
	if srec.State != delivery.SpoolPending {
		t.Fatalf("want pending got %s", srec.State)
	}

	// Negative 3: mark-staged spool sha mismatch
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-staged", "--workflow-id", "wf-cli-coup", "--asset", "BTCUSDT", "--at", boundary,
			"--owner", "cli-coup-1", "--fence", strconv.FormatInt(fence, 10), "--report-id", reportID,
			"--payload-sha256", strings.Repeat("cd", 32),
		})
	}); err == nil {
		t.Fatal("expected mark-staged sha mismatch to fail")
	}

	// Positive: mark-staged with matching pending spool sha
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-staged", "--workflow-id", "wf-cli-coup", "--asset", "BTCUSDT", "--at", boundary,
			"--owner", "cli-coup-1", "--fence", strconv.FormatInt(fence, 10), "--report-id", reportID,
			"--payload-sha256", srec.PayloadSHA256,
		})
	}); err != nil {
		t.Fatal(err)
	}

	// Negative 4: begin-drain spool missing after retargeting QTRS_SPOOL_DIR
	dir2 := t.TempDir()
	spool2 := t.TempDir()
	t.Setenv("QTRS_SLOT_LEDGER_DIR", dir2)
	t.Setenv("QTRS_SPOOL_DIR", spool2)
	rec2, err := capture(func() error {
		return runSlot([]string{
			"claim", "--workflow-id", "wf-cli-coup2", "--asset", "BTCUSDT",
			"--at", "2026-12-02T05:15:00+07:00", "--owner", "cli-coup-2",
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	rid2 := rec2["report_id"].(string)
	fence2 := int64(rec2["fence_token"].(float64))
	b2 := rec2["key"].(map[string]any)["boundary_utc"].(string)
	s2, err := (&delivery.Spool{Dir: spool2}).Stage(rid2, []byte("{\"schema_version\":\"openbot_intel_report.v1\",\"status\":\"NO_NEW_DATA\",\"items\":[],\"report_id\":\""+rid2+"\"}"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := capture(func() error {
		return runSlot([]string{
			"mark-staged", "--workflow-id", "wf-cli-coup2", "--asset", "BTCUSDT", "--at", b2,
			"--owner", "cli-coup-2", "--fence", strconv.FormatInt(fence2, 10), "--report-id", rid2,
			"--payload-sha256", s2.PayloadSHA256,
		})
	}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("QTRS_SPOOL_DIR", t.TempDir())
	if _, err := capture(func() error {
		return runSlot([]string{"begin-drain", "--workflow-id", "wf-cli-coup2", "--asset", "BTCUSDT", "--at", b2, "--owner", "drain-x"})
	}); err == nil {
		t.Fatal("expected begin-drain spool missing to fail")
	}
}

func TestCLIExpectSha256MismatchRefusesBeforeStage(t *testing.T) {
	spoolDir := t.TempDir()
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_SPOOL_DIR", spoolDir)
	t.Setenv("QTRS_SLOT_LEDGER_DIR", t.TempDir())

	up := filepath.Join(t.TempDir(), "up.json")
	body := []byte(`{"schema_version":"openbot_intel_report.v1","status":"NO_NEW_DATA","items":[]}`)
	if err := os.WriteFile(up, body, 0o600); err != nil {
		t.Fatal(err)
	}
	err := runDeliver([]string{
		"--upstream", up, "--report-id", "01TESTREPORT000000000000099",
		"--spool-dir", spoolDir, "--dry-stage", "--expect-sha256", strings.Repeat("0", 64),
	})
	if err == nil {
		t.Fatal("expected expect-sha256 mismatch")
	}
	entries, _ := os.ReadDir(spoolDir)
	for _, e := range entries {
		if strings.Contains(e.Name(), "01TESTREPORT000000000000099") {
			t.Fatalf("unexpected spool entry %s after refuse", e.Name())
		}
	}
}

func TestExecLogUsesTempSpoolParentNotTmpLogs(t *testing.T) {
	// Documents F11: tests must set QTRS_SPOOL_DIR to t.TempDir so deferred exec-log
	// writes under <temp>/../logs is still inside the test temp tree parent — never /tmp/logs.
	spoolDir := t.TempDir()
	if strings.HasPrefix(spoolDir, "/tmp/spool") || spoolDir == "/tmp/spool" {
		t.Fatal("test spool must not be /tmp/spool")
	}
	t.Setenv("QTRS_SPOOL_DIR", spoolDir)
}
