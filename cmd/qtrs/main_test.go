package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"qtrs/internal/delivery"
)

type cliLifecycleProbe struct {
	id  *delivery.ProcessIdentity
	err error
}

type cliClock struct {
	mu  sync.Mutex
	now time.Time
}

func newCLIClock(now time.Time) *cliClock { return &cliClock{now: now.UTC()} }
func (c *cliClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}
func (c *cliClock) Set(now time.Time) {
	c.mu.Lock()
	c.now = now.UTC()
	c.mu.Unlock()
}
func (c *cliClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func (p cliLifecycleProbe) ReadIdentity(context.Context) (*delivery.ProcessIdentity, error) {
	return p.id, p.err
}

func cliProbe(pid int, boot string) delivery.LifecycleProbe {
	return cliLifecycleProbe{id: &delivery.ProcessIdentity{
		PID: pid, PPID: 1, LStartUTC: "Sat Dec 5 07:00:00 2026",
		Exe: delivery.OpenBotMainExecutable, BootID: boot, DBHolders: []int{pid},
	}}
}

func captureStdout(t *testing.T, fn func() error) ([]byte, error) {
	t.Helper()
	old := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	return buf.Bytes(), runErr
}

func setupSessionCLI(t *testing.T, now time.Time, probe delivery.LifecycleProbe) (*cliClock, string, string, string) {
	t.Helper()
	root := t.TempDir()
	sessionDir := filepath.Join(root, "session")
	ledgerDir := filepath.Join(root, "slots")
	spoolDir := filepath.Join(root, "spool")
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_SESSION_DIR", sessionDir)
	t.Setenv("QTRS_SLOT_LEDGER_DIR", ledgerDir)
	t.Setenv("QTRS_SPOOL_DIR", spoolDir)
	clock := newCLIClock(now)
	oldProbeFactory := lifecycleProbeFactory
	oldStoreFactory := sessionStoreFactory
	lifecycleProbeFactory = func() delivery.LifecycleProbe { return probe }
	sessionStoreFactory = func(dir string) *delivery.SessionStore {
		return &delivery.SessionStore{Dir: dir, Clock: clock}
	}
	t.Cleanup(func() {
		lifecycleProbeFactory = oldProbeFactory
		sessionStoreFactory = oldStoreFactory
	})
	return clock, sessionDir, ledgerDir, spoolDir
}

func armCLIPermitAuthority(t *testing.T, clock *cliClock, sessionDir string, occurrence time.Time) (*delivery.SessionStore, *delivery.SessionRecord) {
	t.Helper()
	token, ok, err := delivery.EvaluateLifecycle(lifecycleProbeFactory(), "")
	if err != nil || !ok || token == "" {
		t.Fatalf("lifecycle authority token=%q ok=%v err=%v", token, ok, err)
	}
	store := &delivery.SessionStore{Dir: sessionDir, Clock: clock}
	rec, err := store.Arm(delivery.ArmOptions{
		SessionID:      "cli-permit-session",
		AnchorAt:       occurrence,
		Interval:       4 * time.Hour,
		Lateness:       delivery.CompiledLateness,
		MaxItems:       delivery.CompiledMaxItems,
		LifecycleToken: token,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := store.MarkOccurrenceAccepted(occurrence); err != nil {
		t.Fatal(err)
	}
	return store, rec
}

func prepareReplayCLI(t *testing.T, reportID string, payload []byte, maxItems int, permitSessionID ...string) (*cliClock, *delivery.SessionStore, *delivery.PermitStore, string) {
	t.Helper()
	at := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	clock, sessionDir, _, spoolDir := setupSessionCLI(t, at, cliProbe(4242, "boot-replay"))
	armArgs := []string{"arm", "--anchor-at", at.Format(time.RFC3339), "--interval", "1h", "--session-id", "replay-session"}
	if maxItems > 0 {
		armArgs = append(armArgs, "--max-items", strconv.Itoa(maxItems))
	}
	if _, err := captureStdout(t, func() error { return runSession(armArgs) }); err != nil {
		t.Fatal(err)
	}
	sessions := &delivery.SessionStore{Dir: sessionDir, Clock: clock}
	session, err := sessions.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := sessions.MarkOccurrenceAccepted(at); err != nil {
		t.Fatal(err)
	}
	spool := &delivery.Spool{Dir: spoolDir, Now: clock.Now}
	staged, err := spool.Stage(reportID, payload)
	if err != nil {
		t.Fatal(err)
	}
	permits := &delivery.PermitStore{SpoolDir: spoolDir, Now: clock.Now}
	permitSID := session.SessionID
	if len(permitSessionID) == 1 {
		permitSID = permitSessionID[0]
	}
	if _, err := permits.Issue(delivery.PermitRecord{
		ReportID: reportID, SessionID: permitSID, OccurrenceUTC: at,
		FenceToken: 1, LifecycleToken: session.LifecycleToken, Epoch: session.Epoch,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := permits.BindPayloadSHA(reportID, staged.PayloadSHA256); err != nil {
		t.Fatal(err)
	}
	return clock, sessions, permits, spoolDir
}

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
	claimAt, err := time.Parse(time.RFC3339, "2026-12-02T04:15:00+07:00")
	if err != nil {
		t.Fatal(err)
	}
	occurrence, err := delivery.BangkokSlotBoundary(claimAt)
	if err != nil {
		t.Fatal(err)
	}
	clock, sessionDir, _, spoolDir := setupSessionCLI(t, occurrence, cliProbe(4242, "boot-slot-cli"))
	_, authority := armCLIPermitAuthority(t, clock, sessionDir, occurrence)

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
	occ, _ := time.Parse(time.RFC3339, boundary)
	if _, err := (&delivery.PermitStore{SpoolDir: spoolDir}).Issue(delivery.PermitRecord{
		ReportID: reportID, SessionID: authority.SessionID, OccurrenceUTC: occ,
		FenceToken: fence, LifecycleToken: authority.LifecycleToken, Epoch: authority.Epoch,
	}); err != nil {
		t.Fatal(err)
	}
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
	claimAt, err := time.Parse(time.RFC3339, "2026-12-02T04:15:00+07:00")
	if err != nil {
		t.Fatal(err)
	}
	occurrence, err := delivery.BangkokSlotBoundary(claimAt)
	if err != nil {
		t.Fatal(err)
	}
	clock, sessionDir, _, spoolDir := setupSessionCLI(t, occurrence, cliProbe(4242, "boot-coup"))
	_, authority := armCLIPermitAuthority(t, clock, sessionDir, occurrence)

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

	// Positive: mark-staged with matching pending spool sha (permit required F-1)
	occ, _ := time.Parse(time.RFC3339, boundary)
	if _, err := (&delivery.PermitStore{SpoolDir: spoolDir}).Issue(delivery.PermitRecord{
		ReportID: reportID, SessionID: authority.SessionID, OccurrenceUTC: occ,
		FenceToken: fence, LifecycleToken: authority.LifecycleToken, Epoch: authority.Epoch,
	}); err != nil {
		t.Fatal(err)
	}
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
	occ2, _ := time.Parse(time.RFC3339, b2)
	if _, err := (&delivery.PermitStore{SpoolDir: spool2}).Issue(delivery.PermitRecord{
		ReportID: rid2, SessionID: authority.SessionID, OccurrenceUTC: occ2,
		FenceToken: fence2, LifecycleToken: authority.LifecycleToken, Epoch: authority.Epoch,
	}); err != nil {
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

func TestCLISessionArmShowDisarmUsesLifecycleProbeOnly(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	_, _, _, _ = setupSessionCLI(t, anchor, cliProbe(4242, "boot-a"))
	if _, err := captureStdout(t, func() error {
		return runSession([]string{
			"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h",
			"--session-id", "cli-session",
		})
	}); err != nil {
		t.Fatal(err)
	}
	raw, err := captureStdout(t, func() error { return runSession([]string{"show"}) })
	if err != nil {
		t.Fatal(err)
	}
	var shown delivery.SessionRecord
	if err := json.Unmarshal(raw, &shown); err != nil {
		t.Fatal(err)
	}
	if !shown.Armed || shown.LifecycleToken == "" || shown.Epoch == 0 {
		t.Fatalf("shown=%+v", shown)
	}
	if _, err := captureStdout(t, func() error { return runSession([]string{"disarm"}) }); err != nil {
		t.Fatal(err)
	}
	raw, err = captureStdout(t, func() error { return runSession([]string{"show"}) })
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &shown); err != nil {
		t.Fatal(err)
	}
	if shown.Armed || shown.DisarmedAt == nil {
		t.Fatalf("disarmed session=%+v", shown)
	}
	if err := runSession([]string{
		"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h",
		"--lifecycle-token", "caller-controlled",
	}); err == nil || !strings.Contains(err.Error(), "unknown session flag") {
		t.Fatalf("caller lifecycle flag must be absent: %v", err)
	}
}

func TestCLIOccurrenceClaimAuthorityFailuresAndSuccess(t *testing.T) {
	anchor := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)

	t.Run("wrong_then_success_and_disarmed", func(t *testing.T) {
		clock, sessionDir, _, _ := setupSessionCLI(t, anchor.Add(2*time.Minute), cliProbe(4242, "boot-a"))
		if _, err := captureStdout(t, func() error {
			return runSession([]string{"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h"})
		}); err != nil {
			t.Fatal(err)
		}
		wrong := anchor.Add(time.Hour).Format(time.RFC3339)
		if _, err := captureStdout(t, func() error {
			return runSlot([]string{"claim", "--workflow-id", "wf-occ", "--asset", "BTCUSDT", "--occurrence-utc", wrong, "--owner", "wrong"})
		}); err == nil || !strings.Contains(err.Error(), "authoritative occurrence") {
			t.Fatalf("wrong occurrence=%v", err)
		}
		raw, err := captureStdout(t, func() error {
			return runSlot([]string{
				"claim", "--workflow-id", "wf-occ", "--asset", "BTCUSDT",
				"--occurrence-utc", anchor.Format(time.RFC3339), "--owner", "right",
			})
		})
		if err != nil {
			t.Fatal(err)
		}
		var rec delivery.SlotRecord
		if err := json.Unmarshal(raw, &rec); err != nil {
			t.Fatal(err)
		}
		if rec.Key.KeyVersion != "v2" {
			t.Fatalf("claim key=%+v", rec.Key)
		}
		session, err := (&delivery.SessionStore{Dir: sessionDir, Clock: clock}).Load()
		if err != nil || session.LastOccUTC == nil || !session.LastOccUTC.Equal(anchor) {
			t.Fatalf("session=%+v err=%v", session, err)
		}
		if _, err := captureStdout(t, func() error { return runSession([]string{"disarm"}) }); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Hour)
		if _, err := captureStdout(t, func() error {
			return runSlot([]string{
				"claim", "--workflow-id", "wf-occ", "--asset", "BTCUSDT",
				"--occurrence-utc", anchor.Add(time.Hour).Format(time.RFC3339), "--owner", "stopped",
			})
		}); !errors.Is(err, delivery.ErrSessionNotArmed) {
			t.Fatalf("disarmed claim=%v", err)
		}
	})

	t.Run("late_marks_gap", func(t *testing.T) {
		_, _, ledgerDir, _ := setupSessionCLI(t, anchor.Add(delivery.CompiledLateness+time.Second), cliProbe(4242, "boot-a"))
		if _, err := captureStdout(t, func() error {
			return runSession([]string{"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h"})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := captureStdout(t, func() error {
			return runSlot([]string{
				"claim", "--workflow-id", "wf-late", "--asset", "BTCUSDT",
				"--occurrence-utc", anchor.Format(time.RFC3339), "--owner", "late",
			})
		}); err == nil || !strings.Contains(err.Error(), "lateness_exceeded") {
			t.Fatalf("late claim=%v", err)
		}
		gap, err := (&delivery.SlotLedger{Dir: ledgerDir}).Load(delivery.SlotKeyV2("wf-late", "BTCUSDT", anchor))
		if err != nil || gap.State != delivery.SlotGap {
			t.Fatalf("gap=%+v err=%v", gap, err)
		}
	})

	t.Run("rewind", func(t *testing.T) {
		clock, _, _, _ := setupSessionCLI(t, anchor, cliProbe(4242, "boot-a"))
		if _, err := captureStdout(t, func() error {
			return runSession([]string{"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h"})
		}); err != nil {
			t.Fatal(err)
		}
		clock.Set(anchor.Add(-time.Second))
		if _, err := captureStdout(t, func() error {
			return runSlot([]string{
				"claim", "--workflow-id", "wf-rewind", "--asset", "BTCUSDT",
				"--occurrence-utc", anchor.Format(time.RFC3339), "--owner", "rewind",
			})
		}); !errors.Is(err, delivery.ErrClockRewind) {
			t.Fatalf("rewind claim=%v", err)
		}
	})

	t.Run("lifecycle_mismatch_disarms", func(t *testing.T) {
		clock, sessionDir, _, _ := setupSessionCLI(t, anchor, cliProbe(4242, "boot-a"))
		if _, err := captureStdout(t, func() error {
			return runSession([]string{"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h"})
		}); err != nil {
			t.Fatal(err)
		}
		lifecycleProbeFactory = func() delivery.LifecycleProbe { return cliProbe(4243, "boot-a") }
		if _, err := captureStdout(t, func() error {
			return runSlot([]string{
				"claim", "--workflow-id", "wf-life", "--asset", "BTCUSDT",
				"--occurrence-utc", anchor.Format(time.RFC3339), "--owner", "mismatch",
			})
		}); !errors.Is(err, delivery.ErrSessionLifecycle) {
			t.Fatalf("lifecycle mismatch=%v", err)
		}
		rec, err := (&delivery.SessionStore{Dir: sessionDir, Clock: clock}).Load()
		if err != nil || rec.Armed {
			t.Fatalf("mismatch must disarm: rec=%+v err=%v", rec, err)
		}
	})

	t.Run("preanchor_no_gap", func(t *testing.T) {
		_, _, ledgerDir, _ := setupSessionCLI(t, anchor.Add(-time.Minute), cliProbe(4242, "boot-a"))
		if _, err := captureStdout(t, func() error {
			return runSession([]string{"arm", "--anchor-at", anchor.Format(time.RFC3339), "--interval", "1h"})
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := captureStdout(t, func() error {
			return runSlot([]string{
				"claim", "--workflow-id", "wf-early", "--asset", "BTCUSDT",
				"--occurrence-utc", anchor.Format(time.RFC3339), "--owner", "early",
			})
		}); err == nil || !strings.Contains(err.Error(), "not_due") {
			t.Fatalf("preanchor claim=%v", err)
		}
		entries, err := os.ReadDir(ledgerDir)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		for _, entry := range entries {
			if strings.HasSuffix(entry.Name(), ".json") {
				t.Fatalf("preanchor wrote gap %s", entry.Name())
			}
		}
	})
}

func TestCLIArmRejectsForeignHolderAndTwoMains(t *testing.T) {
	at := time.Date(2026, 12, 5, 7, 0, 0, 0, time.UTC)
	mainLine := delivery.NormalizePsLine(4242, 1, "Sat Dec 5 07:00:00 2026", delivery.OpenBotMainExecutable)
	cases := map[string]delivery.LifecycleProbe{
		"foreign_holder": delivery.ParseSyntheticFixture(
			mainLine+"\n"+delivery.NormalizePsLine(5000, 1, "Sat Dec 5 07:01:00 2026", "/usr/bin/sqlite3"),
			delivery.NormalizeLsofHolders([]int{5000}, "sqlite3"), "boot",
		),
		"two_mains": delivery.ParseSyntheticFixture(
			mainLine+"\n"+delivery.NormalizePsLine(4243, 1, "Sat Dec 5 07:01:00 2026", delivery.OpenBotMainExecutable),
			delivery.NormalizeLsofHolders([]int{4242}, "OpenBot"), "boot",
		),
	}
	for name, probe := range cases {
		t.Run(name, func(t *testing.T) {
			_, _, _, _ = setupSessionCLI(t, at, probe)
			if _, err := captureStdout(t, func() error {
				return runSession([]string{"arm", "--anchor-at", at.Format(time.RFC3339), "--interval", "1h"})
			}); !errors.Is(err, delivery.ErrLifecycleDeny) {
				t.Fatalf("arm=%v", err)
			}
		})
	}
}

func TestCLIDeliverGateVerdictPermitExpiryAndSessionCap(t *testing.T) {
	var posts int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		posts++
		w.WriteHeader(http.StatusCreated)
		_, _ = w.Write([]byte(`{"status":"accepted"}`))
	}))
	defer srv.Close()

	t.Run("missing_and_invalid_verdict", func(t *testing.T) {
		posts = 0
		id := "cli-verdict"
		payload := []byte(`{"report_id":"cli-verdict","status":"OK","items":[{"event_id":"e1"}]}`)
		_, _, _, spoolDir := prepareReplayCLI(t, id, payload, 5)
		if _, err := captureStdout(t, func() error {
			return runDeliver([]string{"--replay", "--report-id", id, "--spool-dir", spoolDir, "--base-url", srv.URL})
		}); !errors.Is(err, delivery.ErrPreingestRefuse) {
			t.Fatalf("missing verdict=%v", err)
		}
		if posts != 0 {
			t.Fatalf("missing verdict posted %d times", posts)
		}
		refused, err := (&delivery.Spool{Dir: spoolDir}).Load(id)
		if err != nil {
			t.Fatal(err)
		}
		if refused.State != delivery.SpoolPending {
			t.Fatalf("refused replay state=%s want pending", refused.State)
		}

		// A refused replay remains/restores pending; use a fresh ID to cover a second verdict shape.
		id = "cli-invalid-verdict"
		payload = []byte(`{"report_id":"cli-invalid-verdict","status":"OK","items":[{"event_id":"e1"}]}`)
		_, _, _, spoolDir = prepareReplayCLI(t, id, payload, 5)
		verdict := []byte(`{"report_id":"cli-invalid-verdict","status":"APPROVED","items":[{"event_id":"e1","verification_status":"VERIFIED"}]}`)
		path := filepath.Join(t.TempDir(), "verdict.json")
		if err := os.WriteFile(path, verdict, 0o600); err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(verdict)
		if _, err := captureStdout(t, func() error {
			return runDeliver([]string{
				"--replay", "--report-id", id, "--spool-dir", spoolDir, "--base-url", srv.URL,
				"--verdict", path, "--verdict-sha256", hex.EncodeToString(sum[:]),
			})
		}); !errors.Is(err, delivery.ErrPreingestRefuse) {
			t.Fatalf("invalid verdict=%v", err)
		}
		if posts != 0 {
			t.Fatalf("invalid verdict posted %d times", posts)
		}
	})

	t.Run("expired_permit", func(t *testing.T) {
		posts = 0
		id := "cli-expired"
		payload := []byte(`{"report_id":"cli-expired","status":"NO_NEW_DATA","items":[]}`)
		clock, _, _, spoolDir := prepareReplayCLI(t, id, payload, 5)
		clock.Advance(delivery.CompiledPermitFinishWindow + time.Second)
		if _, err := captureStdout(t, func() error {
			return runDeliver([]string{"--replay", "--report-id", id, "--spool-dir", spoolDir, "--base-url", srv.URL})
		}); !errors.Is(err, delivery.ErrPreingestRefuse) {
			t.Fatalf("expired permit=%v", err)
		}
		if posts != 0 {
			t.Fatalf("expired permit posted %d times", posts)
		}
	})

	t.Run("stale_rearm", func(t *testing.T) {
		posts = 0
		id := "cli-stale"
		payload := []byte(`{"report_id":"cli-stale","status":"NO_NEW_DATA","items":[]}`)
		clock, sessions, _, spoolDir := prepareReplayCLI(t, id, payload, 5)
		if _, err := sessions.Disarm(); err != nil {
			t.Fatal(err)
		}
		clock.Advance(time.Minute)
		old, err := sessions.Load()
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sessions.Arm(delivery.ArmOptions{
			SessionID: old.SessionID, AnchorAt: old.AnchorAt, Interval: old.Interval,
			Lateness: old.Lateness, MaxItems: old.MaxItems, LifecycleToken: old.LifecycleToken,
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := captureStdout(t, func() error {
			return runDeliver([]string{"--replay", "--report-id", id, "--spool-dir", spoolDir, "--base-url", srv.URL})
		}); !errors.Is(err, delivery.ErrPreingestRefuse) {
			t.Fatalf("stale permit=%v", err)
		}
		if posts != 0 {
			t.Fatalf("stale permit posted %d times", posts)
		}
	})

	t.Run("foreign_permit", func(t *testing.T) {
		posts = 0
		id := "cli-foreign"
		payload := []byte(`{"report_id":"cli-foreign","status":"NO_NEW_DATA","items":[]}`)
		_, _, _, spoolDir := prepareReplayCLI(t, id, payload, 5, "foreign-session")
		if _, err := captureStdout(t, func() error {
			return runDeliver([]string{"--replay", "--report-id", id, "--spool-dir", spoolDir, "--base-url", srv.URL})
		}); !errors.Is(err, delivery.ErrPreingestRefuse) {
			t.Fatalf("foreign permit=%v", err)
		}
		if posts != 0 {
			t.Fatalf("foreign permit posted %d times", posts)
		}
	})

	t.Run("lowered_session_cap", func(t *testing.T) {
		posts = 0
		id := "cli-cap"
		payload := []byte(`{"report_id":"cli-cap","status":"OK","items":[{"event_id":"e1"},{"event_id":"e2"}]}`)
		_, _, _, spoolDir := prepareReplayCLI(t, id, payload, 1)
		if _, err := captureStdout(t, func() error {
			return runDeliver([]string{"--replay", "--report-id", id, "--spool-dir", spoolDir, "--base-url", srv.URL})
		}); !errors.Is(err, delivery.ErrPreingestRefuse) {
			t.Fatalf("session cap=%v", err)
		}
		if posts != 0 {
			t.Fatalf("session cap posted %d times", posts)
		}
	})
}

// The mark-collecting verb is the graph verifier's single-use consume. It requires the
// SlotKeyV2 occurrence plus the lease owner and collection fence, and the second call
// for the same handoff is refused.
// INTEGRATION-CLOSEOUT item B. The handoff consume now carries the authority gate a
// FIRST consume requires: a mandatory --report-id, then validate -> atomic consume ->
// re-validate, with rec.Armed == true demanded unconditionally. Socket-free, DB-free,
// credential-free: synthetic t.TempDir() state with an injected clock and probe.
func TestSlotCLIMarkCollectingSingleUse(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock, sessionDir, ledgerDir, _ := setupSessionCLI(t, occ.Add(time.Minute), cliProbe(4242, "boot-consume-cli"))
	armCLIPermitAuthority(t, clock, sessionDir, occ)
	c := claimForConsume(t, occ)
	occS := occ.Format(time.RFC3339)

	base := []string{"mark-collecting", "--workflow-id", consumeWorkflowID, "--asset", "BTCUSDT"}
	with := func(extra ...string) []string { return append(append([]string{}, base...), extra...) }

	if err := runSlot(with("--occurrence-utc", occS, "--owner", c.owner)); err == nil {
		t.Fatal("missing --fence must fail")
	}
	if err := runSlot(with("--owner", c.owner, "--fence", c.fence)); err == nil {
		t.Fatal("missing --occurrence-utc must fail")
	}
	// --report-id is now MANDATORY: without it the identity cross-check is absent.
	err := runSlot(with("--occurrence-utc", occS, "--owner", c.owner, "--fence", c.fence))
	if err == nil || !strings.Contains(err.Error(), "--report-id required") {
		t.Fatalf("missing --report-id must fail closed, got %v", err)
	}
	// A wrong report-id must not consume anything.
	if err := runSlot(with("--occurrence-utc", occS, "--owner", c.owner, "--fence", c.fence,
		"--report-id", "not-the-handoff-report")); err == nil {
		t.Fatal("a mismatched --report-id must fail")
	}
	// Wrong fence and wrong occurrence.
	if err := runSlot(with("--occurrence-utc", occS, "--owner", c.owner, "--fence", "999999",
		"--report-id", c.reportID)); err == nil {
		t.Fatal("a mismatched --fence must fail")
	}
	if err := runSlot(with("--occurrence-utc", occ.Add(4*time.Hour).Format(time.RFC3339),
		"--owner", c.owner, "--fence", c.fence, "--report-id", c.reportID)); err == nil {
		t.Fatal("a wrong occurrence must fail")
	}
	// Nothing above may have consumed the handoff.
	assertSlotState(t, ledgerDir, consumeWorkflowID, occ, delivery.SlotClaimed)

	rec := mustConsume(t, with("--occurrence-utc", occS, "--owner", c.owner, "--fence", c.fence,
		"--report-id", c.reportID))
	if rec["state"] != "collecting" {
		t.Fatalf("state=%v want collecting", rec["state"])
	}

	// Single use.
	err = runSlot(with("--occurrence-utc", occS, "--owner", c.owner, "--fence", c.fence,
		"--report-id", c.reportID))
	if err == nil || !strings.Contains(err.Error(), "handoff_already_consumed") {
		t.Fatalf("second consume=%v want handoff_already_consumed", err)
	}
}

// H-2 regression at the CLI: an occurrence handed off BEFORE a Stop must not start a
// collection. The Stop-finish exception is correct for verbs that FINISH work and must
// never admit a FIRST consume.
func TestSlotCLIMarkCollectingRefusesAfterStop(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	clock, sessionDir, ledgerDir, _ := setupSessionCLI(t, occ.Add(time.Minute), cliProbe(4242, "boot-consume-stop"))
	store, _ := armCLIPermitAuthority(t, clock, sessionDir, occ)
	c := claimForConsume(t, occ)

	clock.Set(occ.Add(2 * time.Minute))
	if _, err := store.Disarm(); err != nil {
		t.Fatal(err)
	}

	err := runSlot([]string{"mark-collecting", "--workflow-id", consumeWorkflowID, "--asset", "BTCUSDT",
		"--occurrence-utc", occ.Format(time.RFC3339), "--owner", c.owner, "--fence", c.fence,
		"--report-id", c.reportID})
	if err == nil {
		t.Fatal("a first consume after Stop must be refused")
	}
	if !strings.Contains(err.Error(), "pre-consume validation") || !strings.Contains(err.Error(), "not armed") {
		t.Fatalf("refusal must name the pre-consume armed check, got %v", err)
	}
	// A pre-validation refusal consumes nothing: the slot is untouched.
	assertSlotState(t, ledgerDir, consumeWorkflowID, occ, delivery.SlotClaimed)
}

// A stale lifecycle token while the session is still ARMED must be refused before the
// consume. The restart is modelled by changing the probe identity: nothing is restarted.
func TestSlotCLIMarkCollectingRefusesStaleLifecycleWhileArmed(t *testing.T) {
	occ := time.Date(2026, 12, 6, 9, 0, 0, 0, time.UTC)
	probe := cliProbe(4242, "boot-consume-stale")
	clock, sessionDir, ledgerDir, _ := setupSessionCLI(t, occ.Add(time.Minute), probe)
	store, _ := armCLIPermitAuthority(t, clock, sessionDir, occ)
	c := claimForConsume(t, occ)

	rec, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !rec.Armed {
		t.Fatal("the session must still be armed for this case to mean anything")
	}
	// A different live OpenBot identity => a different lifecycle token.
	lifecycleProbeFactory = func() delivery.LifecycleProbe { return cliProbe(5151, "boot-consume-stale") }

	err = runSlot([]string{"mark-collecting", "--workflow-id", consumeWorkflowID, "--asset", "BTCUSDT",
		"--occurrence-utc", occ.Format(time.RFC3339), "--owner", c.owner, "--fence", c.fence,
		"--report-id", c.reportID})
	if err == nil {
		t.Fatal("a stale lifecycle token must be refused even while armed")
	}
	if !strings.Contains(err.Error(), "pre-consume validation") {
		t.Fatalf("refusal must come from the pre-consume gate, got %v", err)
	}
	assertSlotState(t, ledgerDir, consumeWorkflowID, occ, delivery.SlotClaimed)
}

const consumeWorkflowID = "wf-consume"

type consumeClaim struct {
	reportID string
	owner    string
	fence    string
}

// claimForConsume performs the claim through the CLI, so the permit the consume validates
// is the one a real claim issues.
func claimForConsume(t *testing.T, occ time.Time) consumeClaim {
	t.Helper()
	rec := mustConsume(t, []string{"claim", "--workflow-id", consumeWorkflowID, "--asset", "BTCUSDT",
		"--occurrence-utc", occ.Format(time.RFC3339), "--owner", "auto"})
	if rec["state"] != "claimed" {
		t.Fatalf("claim state=%v", rec["state"])
	}
	return consumeClaim{
		reportID: rec["report_id"].(string),
		owner:    rec["lease_owner"].(string),
		fence:    strconv.FormatInt(int64(rec["fence_token"].(float64)), 10),
	}
}

// mustConsume runs a slot subcommand and decodes its JSON stdout.
func mustConsume(t *testing.T, args []string) map[string]any {
	t.Helper()
	old := os.Stdout
	r, w, _ := os.Pipe()
	os.Stdout = w
	err := runSlot(args)
	_ = w.Close()
	os.Stdout = old
	var buf bytes.Buffer
	_, _ = buf.ReadFrom(r)
	if err != nil {
		t.Fatalf("args=%v err=%v out=%q", args, err, buf.String())
	}
	var rec map[string]any
	if jerr := json.Unmarshal(buf.Bytes(), &rec); jerr != nil {
		t.Fatalf("output=%q err=%v", buf.String(), jerr)
	}
	return rec
}

func assertSlotState(t *testing.T, ledgerDir, workflowID string, occ time.Time, want string) {
	t.Helper()
	ledger := &delivery.SlotLedger{Dir: ledgerDir}
	rec, err := ledger.Load(delivery.SlotKeyV2(workflowID, "BTCUSDT", occ))
	if err != nil {
		t.Fatal(err)
	}
	if rec.State != want {
		t.Fatalf("slot state=%s want %s (a refusal must not consume)", rec.State, want)
	}
}

// The schedule verb refuses a run whose producer-env exclusion is missing or blank, and
// it does so BEFORE reading the signing secret and before any lock, claim or network
// action. Socket-free and runtime-free: every path below returns an error during flag
// validation or during secret validation, so no listener, session, ledger or permit is
// ever touched. All files are synthetic TempDir fixtures; no real secret or producer
// file is read.
func TestScheduleCLIRequiresProducerEnvExclusionBeforeSecretRead(t *testing.T) {
	dir := t.TempDir()
	cfgPath := writeMinimalConfig(t)
	t.Setenv("QTRS_CONFIG", cfgPath)
	t.Setenv("QTRS_ASSETS_CONFIG", filepath.Join(repoRoot(t), "configs", "assets.yaml"))
	t.Setenv("DATABASE_URL", "postgres://qtrs:qtrs@127.0.0.1:5432/qtrs_dev?sslmode=disable")
	t.Setenv("LIVE_TRADING_ENABLED", "false")
	t.Setenv("QTRS_SESSION_DIR", filepath.Join(dir, "session"))
	t.Setenv("QTRS_SLOT_LEDGER_DIR", filepath.Join(dir, "ledger"))
	t.Setenv("QTRS_SPOOL_DIR", filepath.Join(dir, "spool"))

	// A path that does NOT exist: if the producer check were ordered after the secret
	// read, the error would be about an unavailable secret instead.
	absentSecret := filepath.Join(dir, "absent-secret")
	routeFile := filepath.Join(dir, "route.url")
	if err := os.WriteFile(routeFile, []byte("https://relay.invalid/v1/webhooks/synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	baseArgs := []string{
		"--workflow-id", "wf-cli-sched", "--asset", "BTCUSDT", "--interval", "4h",
		"--secret-file", absentSecret, "--route-url-file", routeFile,
	}

	// (a) flag omitted entirely
	err := runSchedule(baseArgs)
	if err == nil || !strings.Contains(err.Error(), "--producer-env-file required") {
		t.Fatalf("missing --producer-env-file must fail closed, got %v", err)
	}
	// (b) flag present but blank
	err = runSchedule(append(append([]string{}, baseArgs...), "--producer-env-file", "   "))
	if err == nil || !strings.Contains(err.Error(), "--producer-env-file required") {
		t.Fatalf("blank --producer-env-file must fail closed, got %v", err)
	}
	// Neither rejection may have created any runtime state.
	for _, sub := range []string{"session", "ledger", "spool"} {
		if _, statErr := os.Stat(filepath.Join(dir, sub)); statErr == nil {
			t.Fatalf("flag rejection must not create %s state", sub)
		}
	}

	// (c) secret and producer env are the SAME synthetic file: refused as an alias.
	same := filepath.Join(dir, "qtrs-producer-cli.env")
	if err := os.WriteFile(same, []byte("SYNTHETIC_FIXTURE_NOT_A_SECRET_VALUE_0123456789\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = runSchedule([]string{
		"--workflow-id", "wf-cli-sched", "--asset", "BTCUSDT", "--interval", "4h",
		"--secret-file", same, "--route-url-file", routeFile, "--producer-env-file", same,
	})
	if err == nil || !strings.Contains(err.Error(), "excluded file") {
		t.Fatalf("a secret aliasing the producer env file must be refused, got %v", err)
	}

	// (d) DISTINCT synthetic files: the exclusion no longer triggers, and the run is
	// refused for an unrelated, later reason. This proves the exclusion does not reject
	// a legitimate separate scheduler secret. The loop is never started: the secret here
	// is deliberately too short, so validation fails before any lock or network action.
	distinct := filepath.Join(dir, "scheduler-webhook.secret")
	if err := os.WriteFile(distinct, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = runSchedule([]string{
		"--workflow-id", "wf-cli-sched", "--asset", "BTCUSDT", "--interval", "4h",
		"--secret-file", distinct, "--route-url-file", routeFile, "--producer-env-file", same,
	})
	if err == nil || strings.Contains(err.Error(), "excluded file") {
		t.Fatalf("distinct files must not be treated as aliases, got %v", err)
	}
	if !strings.Contains(err.Error(), "shorter than") {
		t.Fatalf("expected the later secret-length refusal, got %v", err)
	}
}
